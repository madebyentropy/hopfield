package state

import (
	"context"
	"errors"
	"sync"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	controlv1 "github.com/madebyentropy/tnl/pkg/api/control/public/v1"
)

// pause after the first committed authorization, while the pass still borrows
// its connection. other writers must be able to revoke either run now.
type watchPassCommitTracer struct {
	*connectionTracer
	reached, release chan struct{}
	once             sync.Once
}

func (r *watchPassCommitTracer) TraceQueryEnd(ctx context.Context, conn *pgx.Conn, data pgx.TraceQueryEndData) {
	r.connectionTracer.TraceQueryEnd(ctx, conn, data)
	if data.CommandTag.String() == "COMMIT" && data.Err == nil {
		r.once.Do(func() {
			close(r.reached)
			select {
			case <-r.release:
			case <-ctx.Done():
			}
		})
	}
}

func TestIntegrationPublisherWatchPassReleasesLocksAndReadsFreshAuthority(t *testing.T) {
	for _, cancelPass := range []bool{false, true} {
		t.Run(map[bool]string{false: "revoked next run", true: "canceled between runs"}[cancelPass], func(t *testing.T) {
			d, now, _, leases := newConnectorPairPrerequisites(t)
			a := connectorPairFixtureInDatabase(t, d, now, leases, "pass-a")
			b := connectorPairFixtureInDatabase(t, d, now, leases, "pass-b")
			ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
			defer cancel()
			trace := &watchPassCommitTracer{connectionTracer: &connectionTracer{}, reached: make(chan struct{}), release: make(chan struct{})}
			config := d.pool.Config()
			config.ConnConfig.Tracer = trace
			config.MaxConns = 8
			pool, err := pgxpool.NewWithConfig(ctx, config)
			if err != nil {
				t.Fatal(err)
			}
			defer pool.Close()
			reader := &Database{pool: pool, storageKey: d.storageKey}
			watched := []controlv1.PublisherWatchRun{
				{ServiceId: a.run.ServiceID, ServiceRunId: a.run.RunID, RunNumber: a.run.RunNumber, RunToken: a.run.Token},
				{ServiceId: b.run.ServiceID, ServiceRunId: b.run.RunID, RunNumber: b.run.RunNumber, RunToken: b.run.Token},
			}
			call, stop := context.WithCancel(ctx)
			defer stop()
			workers := newIntegrationWorkers(t, cancel)
			defer workers.stop()
			done := make(chan error, 1)
			var results []error
			workers.Go(func() {
				var err error
				results, err = reader.AuthorizeConnectorPeerWatches(call, watched)
				done <- err
			})
			select {
			case <-trace.reached:
			case err := <-done:
				t.Fatal("pass never committed its first run", err)
			case <-ctx.Done():
				t.Fatal(ctx.Err())
			}
			// these updates would block if a pass retained the first run's locks.
			for _, run := range []ServiceRunState{a.run, b.run} {
				if err := d.CloseServiceRun(ctx, run.ServiceID, run.RunID, run.Token, time.Now()); err != nil {
					t.Fatal("pass blocked an independent close", err)
				}
			}
			if cancelPass {
				stop()
			}
			close(trace.release)
			err = awaitIntegrationResult(t, ctx, done)
			workers.Wait()
			if cancelPass {
				if !errors.Is(err, context.Canceled) || len(results) != 1 {
					t.Fatal("canceled pass entered the next run or lost cancellation", results, err)
				}
			} else if err != nil || len(results) != 2 || results[0] != nil || results[1] != ErrServiceAccess {
				t.Fatal("pass reused the first transaction's authority snapshot", results, err)
			}
			if pool.Stat().AcquiredConns() != 0 {
				t.Fatal("pass retained its connection after return")
			}
		})
	}
}
