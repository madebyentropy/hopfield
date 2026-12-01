package state

import (
	"context"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/madebyentropy/tnl/internal/policy/visitorscope"
	controlv1 "github.com/madebyentropy/tnl/pkg/api/control/public/v1"
)

type observationWaitKey struct{}
type observationFinalQueryKey struct{}

type observationWaitTracer struct {
	*connectionTracer
	boundary string
	reached  chan struct{}
	release  chan struct{}
	once     sync.Once
}

func (r *observationWaitTracer) TraceAcquireStart(ctx context.Context, pool *pgxpool.Pool, data pgxpool.TraceAcquireStartData) context.Context {
	ctx = r.connectionTracer.TraceAcquireStart(ctx, pool, data)
	if r.boundary == "pool" && ctx.Value(observationWaitKey{}) != nil {
		r.once.Do(func() { close(r.reached) })
	}
	return ctx
}

func (r *observationWaitTracer) TraceQueryStart(ctx context.Context, conn *pgx.Conn, data pgx.TraceQueryStartData) context.Context {
	ctx = r.connectionTracer.TraceQueryStart(ctx, conn, data)
	if ctx.Value(observationWaitKey{}) != nil && strings.Contains(data.SQL, "FROM control.publisher_service_permission(") {
		ctx = context.WithValue(ctx, observationFinalQueryKey{}, true)
	}
	return ctx
}

func (r *observationWaitTracer) TraceQueryEnd(ctx context.Context, conn *pgx.Conn, data pgx.TraceQueryEndData) {
	r.connectionTracer.TraceQueryEnd(ctx, conn, data)
	if r.boundary == "final authorization" && ctx.Value(observationFinalQueryKey{}) != nil && data.Err == nil {
		r.once.Do(func() {
			close(r.reached)
			select {
			case <-r.release:
			case <-ctx.Done():
			}
		})
	}
}

func TestIntegrationPublisherObservationsIncludeAllWaitsInExpiry(t *testing.T) {
	for _, operation := range []string{"watch", "watch batch", "policy"} {
		for _, boundary := range []string{"pool", "owner", "service", "exact run", "final authorization"} {
			t.Run(operation+"/"+boundary, func(t *testing.T) {
				f := newServicePublicationFixture(t)
				d := f.database
				ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
				defer cancel()
				if err := d.PrepareVisitorSigningKeys(ctx, testVisitorIssuer, f.now); err != nil {
					t.Fatal(err)
				}
				control, err := Open(ctx, d.pool.Config().ConnString(), testStorageKey, "", d.managedURLMode)
				if err != nil {
					t.Fatal(err)
				}
				defer control.Close()
				config := control.pool.Config()
				trace := &observationWaitTracer{connectionTracer: config.ConnConfig.Tracer.(*connectionTracer),
					boundary: boundary, reached: make(chan struct{}), release: make(chan struct{})}
				config.ConnConfig.Tracer, config.MaxConns = trace, 1
				pool, err := pgxpool.NewWithConfig(ctx, config)
				if err != nil {
					t.Fatal(err)
				}
				control.pool.Close()
				control.pool = pool
				// the timer advances a real credential deadline, not fixture
				// readiness. release only after the wait is observable and expired.
				now := time.Now()
				expires := now.Add(time.Second)
				if _, err := d.pool.Exec(ctx, `UPDATE control.service_runs
					SET publisher_expires_at=$2,serving_until=$2 WHERE id=$1`, f.run.RunID, expires); err != nil {
					t.Fatal(err)
				}
				var release func()
				var blocker int32
				if boundary == "pool" {
					conn, err := pool.Acquire(ctx)
					if err != nil {
						t.Fatal(err)
					}
					defer conn.Release()
					release = conn.Release
				} else if boundary == "final authorization" {
					release = func() { close(trace.release) }
				} else {
					gate, err := d.pool.Begin(ctx)
					if err != nil {
						t.Fatal(err)
					}
					defer rollbackTestTransaction(t, gate)
					statement, id := `SELECT id FROM control.services WHERE id=$1 FOR UPDATE`, f.service.ID
					switch boundary {
					case "owner":
						statement, id = `SELECT id FROM control.teams WHERE id=$1 FOR UPDATE`, f.service.TeamID
					case "exact run":
						statement, id = `SELECT id FROM control.service_runs WHERE id=$1 FOR UPDATE`, f.run.RunID
					}
					if _, err := gate.Exec(ctx, statement, id); err != nil {
						t.Fatal(err)
					}
					blocker = int32(gate.Conn().PgConn().PID())
					release = func() {
						if err := gate.Commit(ctx); err != nil {
							t.Error(err)
						}
					}
				}
				workers := newIntegrationWorkers(t, cancel)
				defer workers.stop()
				done := make(chan error, 1)
				workers.Go(func() {
					call := context.WithValue(ctx, observationWaitKey{}, true)
					at := time.Now()
					if operation == "watch" {
						done <- control.AuthorizeConnectorPeerWatch(call, f.service.ID, f.run.RunID, f.run.RunNumber, f.run.Token, at)
					} else if operation == "watch batch" {
						results, err := control.AuthorizeConnectorPeerWatches(call, []controlv1.PublisherWatchRun{{
							ServiceId: f.service.ID, ServiceRunId: f.run.RunID, RunNumber: f.run.RunNumber, RunToken: f.run.Token,
						}})
						if err == nil && len(results) == 1 {
							err = results[0]
						}
						done <- err
					} else {
						_, err := control.ReadPublisherVisitorPolicy(call, visitorscope.Scope{Kind: visitorscope.Service, ID: f.service.ID},
							f.run.RunID, f.run.RunNumber, f.run.Token, 0, at)
						done <- err
					}
				})
				if blocker != 0 {
					waitForPostgresBlock(t, ctx, d, blocker, done)
				} else {
					select {
					case <-trace.reached:
					case err := <-done:
						t.Fatal("observation did not reach the held boundary", err)
					case <-ctx.Done():
						t.Fatal(ctx.Err())
					}
				}
				// do not test equality between PostgreSQL's microsecond storage
				// and separately sampled request/timer clocks. cross the deadline.
				timer := time.NewTimer(time.Until(expires.Add(10 * time.Millisecond)))
				defer timer.Stop()
				select {
				case <-timer.C:
				case <-ctx.Done():
					t.Fatal(ctx.Err())
				}
				release()
				if err := awaitIntegrationResult(t, ctx, done); err != ErrServiceAccess {
					t.Fatal("observation omitted elapsed wait time or lost its denial", err)
				}
			})
		}
	}
}
