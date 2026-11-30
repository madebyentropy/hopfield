package state

import (
	"context"
	"errors"
	"net/netip"
	"testing"
	"time"

	"github.com/madebyentropy/tnl/internal/control/state/controlstatedb"
	"github.com/madebyentropy/tnl/internal/naming/opaqueid"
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

func TestIntegrationNativeStatusObservesQueuedRunClosure(t *testing.T) {
	f := newNativeServiceAdmissionFixture(t)
	d := f.database
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	ingress := registerNativeServiceAdmissionIngress(t, ctx, f, "status-run-queue")
	visitor := mustOpaqueID(t, opaqueid.VisitorConnectionPrefix)
	source := netip.MustParseAddr("192.0.2.30")
	admission, err := d.AdmitPublicServiceVisitor(ctx, ingress.IngressLeaseIdentity, PrimaryIngressPoolID,
		visitor, f.service.Endpoint.Port, source, time.Now())
	if err != nil {
		t.Fatal(err)
	}
	gate, err := d.pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer rollbackTestTransaction(t, gate)
	if _, err := controlstatedb.New(gate).ObserveServiceRun(ctx,
		controlstatedb.ObserveServiceRunParams{ID: f.run.RunID, ServiceID: f.service.ID}); err != nil {
		t.Fatal(err)
	}
	workers := newIntegrationWorkers(t, cancel)
	defer workers.stop()
	closed := make(chan error, 1)
	workers.Go(func() { closed <- d.CloseServiceRun(ctx, f.service.ID, f.run.RunID, f.run.Token, time.Now()) })
	writer := waitForPostgresBlock(t, ctx, d, int32(gate.Conn().PgConn().PID()), closed)
	late := make(chan error, 1)
	var status PublicServiceVisitorStatus
	workers.Go(func() {
		var err error
		status, err = d.PublicServiceVisitorStatus(ctx, ingress.IngressLeaseIdentity, visitor, source, time.Now())
		late <- err
	})
	if blocked := observePublisherVisitorPolicyProgress(t, ctx, d, writer, late); blocked == "" {
		t.Fatal("late native status bypassed the queued closure")
	}
	if err := gate.Commit(ctx); err != nil {
		t.Fatal(err)
	}
	if err := awaitIntegrationResult(t, ctx, closed); err != nil {
		t.Fatal(err)
	}
	if err := awaitIntegrationResult(t, ctx, late); err != nil || status.State != PublicServiceVisitorDenied {
		t.Fatal("native status ignored the committed closure", status.State, err)
	}
	var until time.Time
	if err := d.pool.QueryRow(ctx, `SELECT valid_until FROM control.public_service_visitors WHERE visitor_connection_id=$1`, visitor).Scan(&until); err != nil || !until.Equal(admission.ExpiresAt) {
		t.Fatal("late status changed the closed run's visitor validity", until, err)
	}
	assertAssignmentTotals(t, d.pool, 0)
}
