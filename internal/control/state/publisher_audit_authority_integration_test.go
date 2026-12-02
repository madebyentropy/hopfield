package state

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/madebyentropy/tnl/internal/control/state/controlstatedb"
	"github.com/madebyentropy/tnl/internal/observability"
	"github.com/madebyentropy/tnl/internal/security/credentials"
	"github.com/madebyentropy/tnl/internal/testutil"
)

type auditAuthorityTracer struct {
	*connectionTracer
	batches, guards, reads, begins atomic.Int64
}

func (r *auditAuthorityTracer) TraceQueryStart(ctx context.Context, conn *pgx.Conn, data pgx.TraceQueryStartData) context.Context {
	if strings.EqualFold(strings.TrimSpace(data.SQL), "begin") {
		r.begins.Add(1)
	}
	return r.connectionTracer.TraceQueryStart(ctx, conn, data)
}

func (r *auditAuthorityTracer) TraceBatchStart(ctx context.Context, _ *pgx.Conn, _ pgx.TraceBatchStartData) context.Context {
	r.batches.Add(1)
	return ctx
}

func (r *auditAuthorityTracer) TraceBatchQuery(_ context.Context, _ *pgx.Conn, data pgx.TraceBatchQueryData) {
	if data.Err == nil && strings.HasPrefix(data.SQL, "-- name: LockServiceRunForAudit ") {
		r.guards.Add(1)
	}
	if data.Err == nil && strings.HasPrefix(data.SQL, "-- name: ReadPublisherAuditRun ") {
		r.reads.Add(1)
	}
}

func (*auditAuthorityTracer) TraceBatchEnd(context.Context, *pgx.Conn, pgx.TraceBatchEndData) {}

func openAuditAuthorityReader(t *testing.T, f servicePublicationFixture) (*Database, *auditAuthorityTracer) {
	t.Helper()
	reader := &Database{storageKey: f.database.storageKey, activity: &queryActivity{}, connections: &connectionActivity{},
		publicationAdmission: newPublicationAdmission(8)}
	config := f.database.pool.Config()
	if *workflowPooler {
		var err error
		config, err = pgxpool.ParseConfig(testutil.PooledPostgresDatabaseURL(t, config.ConnString()))
		if err != nil {
			t.Fatal(err)
		}
	}
	config.MinConns, config.MaxConns = 0, 8
	tracer := &auditAuthorityTracer{connectionTracer: &connectionTracer{queries: reader.activity, connections: reader.connections}}
	config.ConnConfig.Tracer = tracer
	var err error
	reader.pool, err = pgxpool.NewWithConfig(t.Context(), config)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(reader.Close)
	return reader, tracer
}

func TestIntegrationPublisherAuditAuthorityBatches(t *testing.T) {
	for _, distinct := range []int{1, 2, 16} {
		t.Run(fmt.Sprintf("runs=%d", distinct), func(t *testing.T) {
			f := readyPublisherAuditFixture(t, newServicePublicationFixture(t))
			senders := []servicePublicationFixture{f}
			for i := 1; i < distinct; i++ {
				other := f.sibling(t, fmt.Sprintf("other-authority-%d", i), f.now)
				other.start(t, "other-authority", f.now)
				senders = append(senders, readyPublisherAuditFixture(t, other))
			}
			reader, tracer := openAuditAuthorityReader(t, f)
			metrics := observability.New("control")
			reader.Instrument(metrics)
			reports := make([]PublisherObservationReport, 16)
			for i := range reports {
				reports[i] = publisherAuditReport(t, senders[i%distinct], f.now)
			}
			batchCalls := min(distinct, 2)
			for pass := range 2 {
				batches, guards, reads := tracer.batches.Load(), tracer.guards.Load(), tracer.reads.Load()
				results, err := reader.IngestServiceRunObservationReports(t.Context(), reports, f.now)
				if err != nil || len(results) != len(reports) {
					t.Fatal("pipelined authority lost reports", err)
				}
				for _, result := range results {
					if pass == 0 && result != (ServiceObservationResult{Accepted: 1}) ||
						pass == 1 && result != (ServiceObservationResult{Duplicates: 1}) {
						t.Fatal("shared authority lost a fresh or replay result", result)
					}
				}
				if tracer.batches.Load()-batches != int64(batchCalls) || tracer.guards.Load()-guards != int64(distinct) ||
					tracer.reads.Load()-reads != int64(distinct) {
					t.Fatal("reports repeated an exact authority tuple or acquired it outside the bounded pipeline")
				}
				t.Logf("reports=16 distinct_runs=%d pass=%d authority_batches=%d guard_statements=%d authority_reads=%d", distinct, pass, batchCalls, distinct, distinct)
			}
			families := exportedDurationMetrics(t, metrics)
			assertDurationCount(t, families, "tnl_database_query_duration_seconds", "LockServiceRunForAudit", "success", 2*uint64(distinct))
			assertDurationCount(t, families, "tnl_database_query_duration_seconds", "ReadPublisherAuditRun", "success", 2*uint64(distinct))
			assertDurationCount(t, families, "tnl_database_guard_held_duration_seconds", "LockServiceRunForAudit", "success", 2)
			assertAuditAuthorityIdle(t, reader)
		})
	}
}

func TestIntegrationPublisherAuditAuthorityChecksAfterLockWait(t *testing.T) {
	for _, completion := range []string{"changed_token", "canceled_sender"} {
		t.Run(completion, func(t *testing.T) {
			f := readyPublisherAuditFixture(t, newServicePublicationFixture(t))
			other := f.sibling(t, "after-authority-wait", f.now)
			other.start(t, "after-authority-wait", f.now)
			other = readyPublisherAuditFixture(t, other)
			reader, tracer := openAuditAuthorityReader(t, f)
			reader.Instrument(observability.New("control"))
			ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
			defer cancel()
			gate, err := f.database.pool.Begin(ctx)
			if err != nil {
				t.Fatal(err)
			}
			defer rollbackTestTransaction(t, gate)
			if err := lockServiceOwner(ctx, gate, f.service.ID); err != nil {
				t.Fatal(err)
			}
			if _, err := controlstatedb.New(gate).LockServiceRun(ctx, controlstatedb.LockServiceRunParams{
				ID: f.run.RunID, ServiceID: f.service.ID,
			}); err != nil {
				t.Fatal(err)
			}
			sender, stopSender := context.WithCancel(ctx)
			defer stopSender()
			reports := []PublisherObservationReport{publisherAuditReport(t, other, f.now), publisherAuditReport(t, f, f.now)}
			reports[0].Context = sender
			workers := newIntegrationWorkers(t, cancel)
			defer workers.stop()
			done := make(chan error, 1)
			workers.Go(func() {
				results, err := reader.IngestServiceRunObservationReports(ctx, reports, f.now)
				if results != nil {
					err = errors.New("waited authority returned counts for rejected reports")
				}
				done <- err
			})
			waitForPostgresBlock(t, ctx, f.database, int32(gate.Conn().PgConn().PID()), done)
			if tracer.reads.Load() != 0 {
				t.Fatal("authority was read before every lock wait finished")
			}
			if completion == "changed_token" {
				_, digest, err := credentials.NewServiceRunToken()
				if err != nil {
					t.Fatal(err)
				}
				// emulate a previous writer under the unchanged exclusive run
				// guard; its committed credential must win the waiting read.
				if _, err := gate.Exec(ctx, `UPDATE control.service_runs SET run_token_digest=$2 WHERE id=$1`, f.run.RunID, digest[:]); err != nil {
					t.Fatal(err)
				}
				if err := gate.Commit(ctx); err != nil {
					t.Fatal(err)
				}
				if err := awaitIntegrationResult(t, ctx, done); !errors.Is(err, ErrServiceAccess) {
					t.Fatal("batched authority reused a pre-wait credential", err)
				}
			} else {
				stopSender()
				if err := awaitIntegrationResult(t, ctx, done); !errors.Is(err, context.Canceled) {
					t.Fatal("a lock wait lost another report's cancellation", err)
				}
				if err := gate.Rollback(ctx); err != nil {
					t.Fatal(err)
				}
				if tracer.reads.Load() != 0 {
					t.Fatal("canceled lock work attempted its authority reads")
				}
			}
			workers.Wait()
			var count int
			if err := f.database.pool.QueryRow(ctx, `SELECT count(*) FROM control.service_audit_events WHERE id=ANY($1)`,
				[]string{reports[0].Batch.Events[0].EventID, reports[1].Batch.Events[0].EventID}).Scan(&count); err != nil || count != 0 {
				t.Fatal("rejected authority committed a neighboring report", count, err)
			}
			assertAuditAuthorityIdle(t, reader)
		})
	}
}

func assertAuditAuthorityIdle(t *testing.T, database *Database) {
	t.Helper()
	database.activity.mu.Lock()
	defer database.activity.mu.Unlock()
	database.activity.reapGuards()
	if len(database.activity.active) != 0 || len(database.activity.guards) != 0 || database.activity.omitted != 0 {
		t.Fatal("authority batch retained a finished query or guard")
	}
}
