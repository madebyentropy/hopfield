package state

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/madebyentropy/tnl/internal/control/state/controlstatedb"
)

// a waiting exact-run writer must precede later readers. progress after stopping
// the readers would not prove that ongoing observation cannot starve a renewal.
func TestIntegrationExactRunWriterPrecedesLateObservations(t *testing.T) {
	for _, operation := range []string{"renewal", "closure"} {
		t.Run(operation, func(t *testing.T) {
			f := newServicePublicationFixture(t)
			d := f.database
			ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
			defer cancel()
			control, err := Open(ctx, d.pool.Config().ConnString(), testStorageKey, "", d.managedURLMode)
			if err != nil {
				t.Fatal(err)
			}
			defer control.Close()
			gate, err := d.pool.Begin(ctx)
			if err != nil {
				t.Fatal(err)
			}
			defer rollbackTestTransaction(t, gate)
			if err := lockServiceForRun(ctx, gate, f.service.ID); err != nil {
				t.Fatal(err)
			}
			if _, err := controlstatedb.New(gate).ObserveServiceRun(ctx,
				controlstatedb.ObserveServiceRunParams{ID: f.run.RunID, ServiceID: f.service.ID}); err != nil {
				t.Fatal(err)
			}
			workers := newIntegrationWorkers(t, cancel)
			defer workers.stop()
			written := make(chan error, 1)
			workers.Go(func() {
				if operation == "closure" {
					written <- control.CloseServiceRun(ctx, f.service.ID, f.run.RunID, f.run.Token, time.Now())
				} else {
					_, err := control.HeartbeatServiceRun(ctx, f.service.ID, f.run.RunID, f.run.Token,
						time.Now(), ServiceRunHealth{Healthy: true, StreamCapacity: 64})
					written <- err
				}
			})
			writer := waitForPostgresBlock(t, ctx, d, int32(gate.Conn().PgConn().PID()), written)
			late := make(chan error, 1)
			workers.Go(func() {
				late <- control.AuthorizeConnectorPeerWatch(ctx, f.service.ID, f.run.RunID, f.run.RunNumber, f.run.Token, time.Now())
			})
			// observe either an actual dependency or completion, not a scheduling
			// delay. a late successful reader proves it bypassed the queued writer.
			blocked := observePublisherVisitorPolicyProgress(t, ctx, d, writer, late)
			if blocked == "" {
				t.Error("late observation bypassed the queued exact-run writer")
			}
			if err := gate.Commit(ctx); err != nil {
				t.Fatal(err)
			}
			if err := awaitIntegrationResult(t, ctx, written); err != nil {
				t.Fatal(err)
			}
			if blocked != "" {
				err := awaitIntegrationResult(t, ctx, late)
				if operation == "closure" && !errors.Is(err, ErrServiceAccess) ||
					operation == "renewal" && err != nil {
					t.Fatal("late observation lost the committed run decision", err)
				}
			}
			if err := control.CloseServiceRun(ctx, f.service.ID, f.run.RunID, f.run.Token, time.Now()); err != nil {
				t.Fatal(err)
			}
			assertAssignmentTotals(t, d.pool, 0)
		})
	}
}
