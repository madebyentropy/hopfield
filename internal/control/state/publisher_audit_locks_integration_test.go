package state

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/madebyentropy/tnl/internal/control/state/controlstatedb"
	"github.com/madebyentropy/tnl/internal/observability/serviceaudit"
)

// a report waiting for persistence must not exclude current policy reads.
func TestIntegrationPublisherAuditAllowsRunObservations(t *testing.T) {
	for _, mode := range []string{"direct", "replay"} {
		t.Run(mode, func(t *testing.T) {
			f := readyPublisherAuditFixture(t, newServicePublicationFixture(t))
			batch := publisherAuditFixtureBatch(t, f)
			caller, _ := openAuditAuthorityReader(t, f)
			want := ServiceObservationResult{Accepted: 1}
			if mode == "replay" {
				if _, err := caller.IngestServiceRunObservations(t.Context(), f.service.ID, f.run.RunID,
					f.run.Token, f.run.RunNumber, batch, f.now); err != nil {
					t.Fatal(err)
				}
				neighbor := batch.Events[0]
				neighbor.EventID = serviceaudit.NewID()
				batch.Events = append(batch.Events, neighbor)
				want.Duplicates = 1
			}
			ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
			defer cancel()
			gate, err := f.database.pool.Begin(ctx)
			if err != nil {
				t.Fatal(err)
			}
			defer rollbackTestTransaction(t, gate)
			if err := holdAuditWrites(ctx, gate, auditWriteOwner{TeamID: text(f.service.TeamID)}); err != nil {
				t.Fatal(err)
			}
			workers := newIntegrationWorkers(t, cancel)
			defer workers.stop()
			done := make(chan error, 1)
			var result ServiceObservationResult
			workers.Go(func() {
				var err error
				result, err = caller.IngestServiceRunObservations(ctx, f.service.ID, f.run.RunID,
					f.run.Token, f.run.RunNumber, batch, f.now)
				done <- err
			})
			auditPID := waitForPostgresBlock(t, ctx, f.database, int32(gate.Conn().PgConn().PID()), done)
			read := make(chan error, 1)
			workers.Go(func() {
				read <- caller.AuthorizeConnectorPeerWatch(ctx, f.service.ID, f.run.RunID,
					f.run.RunNumber, f.run.Token, f.now)
			})
			if blocked := observePublisherVisitorPolicyProgress(t, ctx, f.database, auditPID, read); blocked != "" {
				t.Fatal("audit excluded a read of unchanged run authority", blocked)
			}
			select {
			case err := <-done:
				t.Fatal("audit acknowledged before its final publication", err)
			default:
			}
			if err := gate.Commit(ctx); err != nil {
				t.Fatal(err)
			}
			if err := awaitIntegrationResult(t, ctx, done); err != nil || result != want {
				t.Fatal("shared authority lost committed report counts", result, err)
			}
			workers.Wait()
			for _, event := range batch.Events {
				var count int
				if err := f.database.pool.QueryRow(ctx, `SELECT count(*) FROM control.service_audit_events
					WHERE id=$1 AND cursor IS NOT NULL`, event.EventID).Scan(&count); err != nil || count != 1 {
					t.Fatal("acknowledged audit lacks its durable cursor", count, err)
				}
			}
		})
	}
}

func TestIntegrationPublisherAuditPreservesRunWriterOrder(t *testing.T) {
	for _, completion := range []string{"commit", "rollback"} {
		t.Run("combined=false/"+completion, func(t *testing.T) {
			f := readyPublisherAuditFixture(t, newServicePublicationFixture(t))
			received := f.now.Add(2 * time.Second)
			batch := publisherAuditFixtureBatch(t, f)
			batch.Events[0].OccurredAt = received
			caller, _ := openAuditAuthorityReader(t, f)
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
			digest, err := serviceRunCredentialDigest(f.run.RunID, f.run.Token)
			if err != nil {
				t.Fatal(err)
			}
			if _, err := caller.lockPublisherAuditRun(ctx, gate, f.service.ID, f.run.RunID, f.run.RunNumber, digest[:]); err != nil {
				t.Fatal(err)
			}
			// an existing exact-run writer queues behind the active report.
			// a later report must queue behind that writer, even though the
			// active report holds compatible shared authority.
			writer, err := f.database.pool.Begin(ctx)
			if err != nil {
				t.Fatal(err)
			}
			defer rollbackTestTransaction(t, writer)
			workers := newIntegrationWorkers(t, cancel)
			defer workers.stop()
			written := make(chan error, 1)
			workers.Go(func() {
				if err := lockServiceForRun(ctx, writer, f.service.ID); err != nil {
					written <- err
					return
				}
				q := controlstatedb.New(writer)
				run, err := q.LockServiceRun(ctx,
					controlstatedb.LockServiceRunParams{ID: f.run.RunID, ServiceID: f.service.ID})
				if err == nil {
					_, err = closeServiceRun(ctx, q, run, f.now.Add(time.Second))
				}
				if err == nil {
					if completion == "commit" {
						err = writer.Commit(ctx)
					} else {
						err = writer.Rollback(ctx)
					}
				}
				written <- err
			})
			writerPID := waitForPostgresBlock(t, ctx, f.database, int32(gate.Conn().PgConn().PID()), written)
			late := make(chan error, 1)
			var result ServiceObservationResult
			workers.Go(func() {
				var err error
				result, err = caller.IngestServiceRunObservations(ctx, f.service.ID, f.run.RunID,
					f.run.Token, f.run.RunNumber, batch, received)
				late <- err
			})
			waitForPostgresBlock(t, ctx, f.database, writerPID, late)
			if err := gate.Commit(ctx); err != nil {
				t.Fatal(err)
			}
			if err := awaitIntegrationResult(t, ctx, written); err != nil {
				t.Fatal(err)
			}
			err = awaitIntegrationResult(t, ctx, late)
			want := 0
			if completion == "commit" {
				if !errors.Is(err, ErrServiceAuditAccess) || result != (ServiceObservationResult{}) {
					t.Fatal("late report ignored the committed run cutoff", result, err)
				}
			} else {
				want = 1
				if err != nil || result != (ServiceObservationResult{Accepted: 1}) {
					t.Fatal("rolled-back writer prevented an authorized report", result, err)
				}
			}
			workers.Wait()
			var count int
			if err := f.database.pool.QueryRow(ctx, `SELECT count(*) FROM control.service_audit_events WHERE id=$1`,
				batch.Events[0].EventID).Scan(&count); err != nil || count != want {
				t.Fatal("run writer order lost audit atomicity", count, err)
			}
		})
	}
}

// changing the authority lock must not remove same-run report serialization.
func TestIntegrationPublisherAuditSerializesSameRunWrites(t *testing.T) {
	t.Run("combined=false", func(t *testing.T) {
		f := readyPublisherAuditFixture(t, newServicePublicationFixture(t))
		caller, _ := openAuditAuthorityReader(t, f)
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
		digest, err := serviceRunCredentialDigest(f.run.RunID, f.run.Token)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := caller.lockPublisherAuditRun(ctx, gate, f.service.ID, f.run.RunID, f.run.RunNumber, digest[:]); err != nil {
			t.Fatal(err)
		}
		batch := publisherAuditFixtureBatch(t, f)
		workers := newIntegrationWorkers(t, cancel)
		defer workers.stop()
		done := make(chan error, 1)
		var result ServiceObservationResult
		workers.Go(func() {
			var err error
			result, err = caller.IngestServiceRunObservations(ctx, f.service.ID, f.run.RunID,
				f.run.Token, f.run.RunNumber, batch, f.now)
			done <- err
		})
		waitForPostgresBlock(t, ctx, f.database, int32(gate.Conn().PgConn().PID()), done)
		if err := gate.Rollback(ctx); err != nil {
			t.Fatal(err)
		}
		if err := awaitIntegrationResult(t, ctx, done); err != nil || result != (ServiceObservationResult{Accepted: 1}) {
			t.Fatal("serialized report lost its commit", result, err)
		}
		workers.Wait()
	})
}
