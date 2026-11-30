package state

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/madebyentropy/tnl/internal/control/state/controlstatedb"
	"github.com/madebyentropy/tnl/internal/failure"
)

func TestIntegrationSiblingRunCloseDoesNotWaitForRenewal(t *testing.T) {
	f, _, _ := newRunAliasServiceFixture(t)
	departing := f.publish(t, f.service)
	sibling := f.publish(t, f.service)
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	workers := newIntegrationWorkers(t, cancel)
	defer workers.stop()
	gate, err := f.database.pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer rollbackTestTransaction(t, gate)
	if err := lockServiceForRun(ctx, gate, f.service.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := controlstatedb.New(gate).LockServiceRun(ctx, controlstatedb.LockServiceRunParams{
		ID: sibling.RunID, ServiceID: f.service.ID,
	}); err != nil {
		t.Fatal(err)
	}
	done := make(chan error, 1)
	workers.Go(func() {
		done <- f.database.CloseServiceRun(ctx, f.service.ID, departing.RunID, departing.Token, f.now)
	})
	if err := awaitIntegrationResult(t, ctx, done); err != nil {
		t.Fatal("sibling renewal excluded an independent close", err)
	}
	if err := gate.Commit(ctx); err != nil {
		t.Fatal(err)
	}
	workers.Wait()
	run, err := f.database.HeartbeatServiceRun(ctx, f.service.ID, sibling.RunID, sibling.Token, f.now,
		ServiceRunHealth{Healthy: true, StreamCapacity: 64})
	if err != nil || run.RunID != sibling.RunID || run.RunNumber != sibling.RunNumber || run.State != "ready" {
		t.Fatal("close disturbed the sibling's exact publication", err)
	}
	if err := f.database.AuthorizeConnectorPeerWatch(ctx, f.service.ID, sibling.RunID, sibling.RunNumber, sibling.Token, f.now); err != nil {
		t.Fatal("close disturbed sibling watch authority", err)
	}
	for _, expected := range []struct {
		run    ServiceRunState
		closed bool
	}{{departing, true}, {sibling, false}} {
		var matches bool
		if err := f.database.pool.QueryRow(ctx, `SELECT
			run.service_id=$2 AND run.run_number=$3 AND (run.closed_at IS NOT NULL)=$4 AND
			endpoint.service_run_id=run.id AND (endpoint.retired_at IS NOT NULL)=$4 AND endpoint.public<>$4
			FROM control.service_runs run JOIN control.service_endpoints endpoint
			  ON endpoint.hostname=run.run_hostname
			WHERE run.id=$1`, expected.run.RunID, f.service.ID, expected.run.RunNumber, expected.closed).Scan(&matches); err != nil || !matches {
			t.Fatal("close changed another run or alias binding", expected.closed, err)
		}
	}
	assertAssignmentTotals(t, f.database.pool, 2)
	// terminal cleanup remains idempotent even after a service tombstone.
	if _, err := f.database.pool.Exec(ctx, `UPDATE control.services SET enabled=false,deleted_at=$2 WHERE id=$1`,
		f.service.ID, f.now); err != nil {
		t.Fatal(err)
	}
	if err := f.database.CloseServiceRun(ctx, f.service.ID, departing.RunID, departing.Token, f.now); err != nil {
		t.Fatal("saved-service tombstone prevented exact terminal confirmation", err)
	}
	if err := f.database.CloseServiceRun(ctx, f.service.ID, departing.RunID, sibling.Token, f.now); !errors.Is(err, ErrServiceAccess) {
		t.Fatal("saved-service tombstone bypassed exact-token authentication", err)
	}
}

func TestIntegrationRunCloseRetainsConflictingExclusion(t *testing.T) {
	for _, boundary := range []string{"same run", "previous service writer", "service row writer"} {
		t.Run(boundary, func(t *testing.T) {
			f := newServicePublicationFixture(t)
			ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
			defer cancel()
			workers := newIntegrationWorkers(t, cancel)
			defer workers.stop()
			gate, err := f.database.pool.Begin(ctx)
			if err != nil {
				t.Fatal(err)
			}
			defer rollbackTestTransaction(t, gate)
			q := controlstatedb.New(gate)
			if boundary != "same run" {
				if boundary == "previous service writer" {
					if err := queueRunWriter(ctx, gate, f.service.ID); err != nil {
						t.Fatal(err)
					}
				}
				if _, err := q.LockService(ctx, f.service.ID); err != nil {
					t.Fatal(err)
				}
			} else {
				if err := lockServiceForRun(ctx, gate, f.service.ID); err != nil {
					t.Fatal(err)
				}
				if _, err := q.LockServiceRun(ctx, controlstatedb.LockServiceRunParams{
					ID: f.run.RunID, ServiceID: f.service.ID,
				}); err != nil {
					t.Fatal(err)
				}
			}
			call, stop := context.WithCancel(ctx)
			defer stop()
			done := make(chan error, 1)
			workers.Go(func() {
				done <- f.database.CloseServiceRun(call, f.service.ID, f.run.RunID, f.run.Token, f.now)
			})
			waitForPostgresBlock(t, ctx, f.database, int32(gate.Conn().PgConn().PID()), done)
			if boundary == "same run" {
				stop()
				err := awaitIntegrationResult(t, ctx, done)
				var cleanup *RollbackFailure
				if errors.As(err, &cleanup) {
					// canceling a prepared query can close its connection before
					// statement cleanup. retain that failure, not just cancellation.
					if !failure.Only(cleanup.OperationErr, context.Canceled) || cleanup.RollbackErr == nil {
						t.Fatal("canceled close changed its operation or rollback failure", err)
					}
					t.Logf("canceled close retained rollback failure: %v", cleanup.RollbackErr)
				} else if !failure.Only(err, context.Canceled) {
					t.Fatal("canceled close lost its operation or cleanup failure", err)
				}
				var closed bool
				if err := gate.QueryRow(ctx, `SELECT closed_at IS NOT NULL FROM control.service_runs WHERE id=$1`,
					f.run.RunID).Scan(&closed); err != nil || closed {
					t.Fatal("canceled close changed the guarded run", closed, err)
				}
			}
			if err := gate.Commit(ctx); err != nil {
				t.Fatal(err)
			}
			if boundary != "same run" {
				if err := awaitIntegrationResult(t, ctx, done); err != nil {
					t.Fatal("close did not resume after the previous writer", err)
				}
			}
			workers.Wait()
			if err := f.database.CloseServiceRun(ctx, f.service.ID, f.run.RunID, f.run.Token, f.now); err != nil {
				t.Fatal("exact close retry failed", err)
			}
		})
	}
}

func TestIntegrationRunCloseExcludesSameRunAndPreviousWriter(t *testing.T) {
	for _, boundary := range []string{"same run", "previous service writer", "service row writer"} {
		t.Run(boundary, func(t *testing.T) {
			f, _, _ := newRunAliasServiceFixture(t)
			departing, sibling := f.publish(t, f.service), f.publish(t, f.service)
			ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
			defer cancel()
			gate, key := newExpirationProgressCloseGate(t, ctx, f.database, departing.RunID)
			defer rollbackTestTransaction(t, gate)
			workers := newIntegrationWorkers(t, cancel)
			defer workers.stop()
			closed := make(chan error, 1)
			workers.Go(func() {
				closed <- f.database.CloseServiceRun(ctx, f.service.ID, departing.RunID, departing.Token, f.now)
			})
			pid := waitForExpirationProgressAdvisory(t, ctx, f.database, int32(gate.Conn().PgConn().PID()),
				"ExclusiveLock", "ExclusiveLock", key, "-- name: CloseServiceRun", closed)
			if _, err := f.database.HeartbeatServiceRun(ctx, f.service.ID, sibling.RunID, sibling.Token, f.now,
				ServiceRunHealth{Healthy: true, StreamCapacity: 64}); err != nil {
				t.Fatal("held close excluded sibling renewal", err)
			}
			conflict := make(chan error, 1)
			workers.Go(func() {
				if boundary == "same run" {
					_, err := f.database.HeartbeatServiceRun(ctx, f.service.ID, departing.RunID, departing.Token, f.now,
						ServiceRunHealth{Healthy: true, StreamCapacity: 64})
					conflict <- err
					return
				}
				conflict <- func() (retErr error) {
					previous, err := f.database.pool.Begin(ctx)
					if err != nil {
						return err
					}
					defer rollback(ctx, previous, "previous service writer", &retErr)()
					if boundary == "previous service writer" {
						// previous managed authority writers use the same team
						// queue, before their publication and service guards.
						if err := lockTestServiceMutation(ctx, previous, f.service.ID); err != nil {
							return err
						}
						if err := queueRunWriter(ctx, previous, f.service.ID); err != nil {
							return err
						}
					}
					if _, err := controlstatedb.New(previous).LockService(ctx, f.service.ID); err != nil {
						return err
					}
					return previous.Commit(ctx)
				}()
			})
			writerPID := waitForPostgresBlock(t, ctx, f.database, pid, conflict)
			var late chan error
			if boundary == "previous service writer" {
				// sibling readers still queue behind a waiting authority writer.
				late = make(chan error, 1)
				workers.Go(func() {
					_, err := f.database.HeartbeatServiceRun(ctx, f.service.ID, sibling.RunID, sibling.Token, f.now,
						ServiceRunHealth{Healthy: true, StreamCapacity: 64})
					late <- err
				})
				waitForPostgresBlock(t, ctx, f.database, writerPID, late)
			}
			if err := gate.Commit(ctx); err != nil {
				t.Fatal(err)
			}
			if err := awaitIntegrationResult(t, ctx, closed); err != nil {
				t.Fatal(err)
			}
			err := awaitIntegrationResult(t, ctx, conflict)
			if boundary == "same run" {
				if !errors.Is(err, ErrServiceAccess) {
					t.Fatal("same-run renewal missed committed closure", err)
				}
			} else if err != nil {
				t.Fatal("previous writer failed after close committed", err)
			}
			if late != nil {
				if err := awaitIntegrationResult(t, ctx, late); err != nil {
					t.Fatal("sibling renewal did not resume after the previous writer", err)
				}
			}
		})
	}
}
