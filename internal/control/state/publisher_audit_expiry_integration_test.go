package state

import (
	"context"
	"slices"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/madebyentropy/tnl/internal/control/state/controlstatedb"
	"github.com/madebyentropy/tnl/internal/naming"
	"github.com/madebyentropy/tnl/internal/naming/opaqueid"
	"github.com/madebyentropy/tnl/internal/observability"
	"github.com/madebyentropy/tnl/internal/observability/serviceaudit"
)

func publisherAuditExpiryFixture(t *testing.T) (servicePublicationFixture, serviceaudit.Batch, *Database) {
	t.Helper()
	f := newServicePublicationFixture(t)
	installPrivateTestCertificate(t, f.database, f.prepared, f.run, f.now)
	f.readyConnections(t, f.now)
	if _, err := f.database.HeartbeatServiceRun(t.Context(), f.service.ID, f.run.RunID, f.run.Token, f.now,
		ServiceRunHealth{Healthy: true, StreamCapacity: 64}); err != nil {
		t.Fatal(err)
	}
	batch := serviceaudit.Batch{Events: []serviceaudit.Observation{{
		EventID: serviceaudit.NewID(), ServiceID: f.service.ID, ServiceKind: "service",
		RunID: f.run.RunID, RunNumber: f.run.RunNumber, VisitorConnectionID: mustOpaqueID(t, opaqueid.VisitorConnectionPrefix),
		SourceIP: "192.0.2.10", EventType: "http.decision", Outcome: "allowed", OccurredAt: f.now,
	}}}
	caller, err := Open(t.Context(), f.database.pool.Config().ConnString(), testStorageKey, "", naming.ManagedURLModeGenerated)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(caller.Close)
	return f, batch, caller
}

func TestIntegrationPublisherAuditDeliveryExpiryAfterWait(t *testing.T) {
	for _, stage := range []string{"admission", "run", "publication"} {
		for _, replay := range []bool{false, true} {
			name := stage + "/fresh"
			if replay {
				name = stage + "/replay"
			}
			t.Run(name, func(t *testing.T) {
				testPublisherAuditDeliveryExpiryAfterWait(t, stage, replay)
			})
		}
	}
}

func testPublisherAuditDeliveryExpiryAfterWait(t *testing.T, stage string, replay bool) {
	t.Helper()
	f, batch, caller := publisherAuditExpiryFixture(t)
	freshID := batch.Events[0].EventID
	if replay {
		if _, err := f.database.IngestServiceRunObservations(t.Context(), f.service.ID, f.run.RunID, f.run.Token,
			f.run.RunNumber, batch, f.now); err != nil {
			t.Fatal(err)
		}
		batch.Events = slices.Clone(batch.Events)
		neighbor := batch.Events[0]
		neighbor.EventID = serviceaudit.NewID()
		freshID = neighbor.EventID
		batch.Events = append(batch.Events, neighbor)
	}
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	var until time.Time
	if err := f.database.pool.QueryRow(ctx, `SELECT publisher_expires_at FROM control.service_runs WHERE id=$1`,
		f.run.RunID).Scan(&until); err != nil {
		t.Fatal(err)
	}
	var gate pgx.Tx
	var release func()
	if stage == "admission" {
		var err error
		release, err = caller.admitPublication(ctx, observability.ControlAdmissionAudit, "run", f.run.RunID)
		if err != nil {
			t.Fatal(err)
		}
		defer func() {
			if release != nil {
				release()
			}
		}()
	} else {
		var err error
		gate, err = f.database.pool.Begin(ctx)
		if err != nil {
			t.Fatal(err)
		}
		defer rollbackTestTransaction(t, gate)
		if stage == "run" {
			if err := lockServiceOwner(ctx, gate, f.service.ID); err != nil {
				t.Fatal(err)
			}
			_, err = controlstatedb.New(gate).LockServiceRun(ctx, controlstatedb.LockServiceRunParams{
				ID: f.run.RunID, ServiceID: f.service.ID,
			})
		} else {
			err = controlstatedb.New(gate).LockServiceAuditClock(ctx, controlstatedb.LockServiceAuditClockParams{TeamID: text(f.service.TeamID)})
		}
		if err != nil {
			t.Fatal(err)
		}
	}
	// initialize synchronization before starting the worker. count the expiry
	// interval only after observing its admission or database wait.
	expired := time.NewTimer(time.Hour)
	expired.Stop()
	defer expired.Stop()
	done := make(chan error, 1)
	var result ServiceObservationResult
	workers := newIntegrationWorkers(t, cancel)
	defer workers.stop()
	workers.Go(func() {
		var err error
		result, err = caller.IngestServiceRunObservations(ctx, f.service.ID, f.run.RunID, f.run.Token,
			f.run.RunNumber, batch, until.Add(serviceObservationDeliveryGrace-2*time.Second))
		done <- err
	})
	if stage == "admission" {
		waitForPublicationAdmissionPending(t, ctx, caller.publicationAdmission, 1)
	} else {
		waitForPostgresBlock(t, ctx, f.database, int32(gate.Conn().PgConn().PID()), done)
	}
	expired.Reset(2 * time.Second)
	<-expired.C
	if release != nil {
		release()
		release = nil
	} else if err := gate.Rollback(ctx); err != nil {
		t.Fatal(err)
	}
	err := awaitIntegrationResult(t, ctx, done)
	workers.Wait()
	if err != ErrServiceAccess || result != (ServiceObservationResult{}) {
		t.Fatal("waiting extended publisher audit delivery authority", result, err)
	}
	var count int
	if err := f.database.pool.QueryRow(ctx, `SELECT count(*) FROM control.service_audit_events WHERE id=$1`,
		freshID).Scan(&count); err != nil || count != 0 {
		t.Fatal("expired direct report committed a fresh event", count, err)
	}
	if replay {
		if err := f.database.pool.QueryRow(ctx, `SELECT count(*) FROM control.service_audit_events WHERE id=$1`,
			batch.Events[0].EventID).Scan(&count); err != nil || count != 1 {
			t.Fatal("expired replay changed its previously committed event", count, err)
		}
	}
}

func TestIntegrationPublisherAuditDuplicateRetryKeepsDeliveryClock(t *testing.T) {
	f, batch, caller := publisherAuditExpiryFixture(t)
	if _, err := f.database.IngestServiceRunObservations(t.Context(), f.service.ID, f.run.RunID, f.run.Token,
		f.run.RunNumber, batch, f.now); err != nil {
		t.Fatal(err)
	}
	batch.Events = slices.Clone(batch.Events)
	neighbor := batch.Events[0]
	neighbor.EventID = serviceaudit.NewID()
	batch.Events = append(batch.Events, neighbor)
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	var until time.Time
	if err := f.database.pool.QueryRow(ctx, `SELECT publisher_expires_at FROM control.service_runs WHERE id=$1`,
		f.run.RunID).Scan(&until); err != nil {
		t.Fatal(err)
	}
	runGate, err := f.database.pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer rollbackTestTransaction(t, runGate)
	if err := lockServiceOwner(ctx, runGate, f.service.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := controlstatedb.New(runGate).LockServiceRun(ctx, controlstatedb.LockServiceRunParams{
		ID: f.run.RunID, ServiceID: f.service.ID,
	}); err != nil {
		t.Fatal(err)
	}
	publicationGate, err := f.database.pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer rollbackTestTransaction(t, publicationGate)
	if err := controlstatedb.New(publicationGate).LockServiceAuditClock(ctx,
		controlstatedb.LockServiceAuditClockParams{TeamID: text(f.service.TeamID)}); err != nil {
		t.Fatal(err)
	}
	waited := time.NewTimer(time.Hour)
	waited.Stop()
	defer waited.Stop()
	done := make(chan error, 1)
	var result ServiceObservationResult
	workers := newIntegrationWorkers(t, cancel)
	defer workers.stop()
	workers.Go(func() {
		var err error
		result, err = caller.IngestServiceRunObservations(ctx, f.service.ID, f.run.RunID, f.run.Token,
			f.run.RunNumber, batch, until.Add(serviceObservationDeliveryGrace-3*time.Second))
		done <- err
	})
	// each wait is shorter than the original remaining grace, but together
	// they exceed it. the known-duplicate retry cannot start another clock.
	waitForPostgresBlock(t, ctx, f.database, int32(runGate.Conn().PgConn().PID()), done)
	waited.Reset(2 * time.Second)
	<-waited.C
	if err := runGate.Rollback(ctx); err != nil {
		t.Fatal(err)
	}
	waitForPostgresBlock(t, ctx, f.database, int32(publicationGate.Conn().PgConn().PID()), done)
	waited.Reset(2 * time.Second)
	<-waited.C
	if err := publicationGate.Rollback(ctx); err != nil {
		t.Fatal(err)
	}
	err = awaitIntegrationResult(t, ctx, done)
	workers.Wait()
	if err != ErrServiceAccess || result != (ServiceObservationResult{}) {
		t.Fatal("duplicate retry reset the publisher delivery clock", result, err)
	}
	var original, fresh int
	if err := f.database.pool.QueryRow(ctx, `SELECT count(*) FILTER (WHERE id=$1),count(*) FILTER (WHERE id=$2)
		FROM control.service_audit_events WHERE id=ANY($3)`, batch.Events[0].EventID, neighbor.EventID,
		[]string{batch.Events[0].EventID, neighbor.EventID}).Scan(&original, &fresh); err != nil || original != 1 || fresh != 0 {
		t.Fatal("expired duplicate retry changed durable neighbors", original, fresh, err)
	}
}
