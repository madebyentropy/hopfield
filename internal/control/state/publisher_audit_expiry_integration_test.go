package state

import (
	"context"
	"errors"
	"slices"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/madebyentropy/tnl/internal/control/state/controlstatedb"
	"github.com/madebyentropy/tnl/internal/observability"
	"github.com/madebyentropy/tnl/internal/observability/serviceaudit"
)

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
	f := readyPublisherAuditFixture(t, newServicePublicationFixture(t))
	report := publisherAuditReport(t, f, f.now)
	freshID := report.Batch.Events[0].EventID
	if replay {
		if _, err := f.database.IngestServiceRunObservations(t.Context(), report.ServiceID, report.RunID, report.Token,
			report.RunNumber, report.Batch, f.now); err != nil {
			t.Fatal(err)
		}
		report.Batch.Events = slices.Clone(report.Batch.Events)
		neighbor := report.Batch.Events[0]
		neighbor.EventID = serviceaudit.NewID()
		freshID = neighbor.EventID
		report.Batch.Events = append(report.Batch.Events, neighbor)
	}
	caller, _ := openAuditAuthorityReader(t, f)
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
		release, err = caller.admitPublication(ctx, observability.ControlAdmissionAudit, "run", report.RunID)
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
			if err := lockServiceOwner(ctx, gate, report.ServiceID); err != nil {
				t.Fatal(err)
			}
			_, err = controlstatedb.New(gate).LockServiceRun(ctx, controlstatedb.LockServiceRunParams{
				ID: report.RunID, ServiceID: report.ServiceID,
			})
		} else {
			err = controlstatedb.New(gate).LockServiceAuditClock(ctx, controlstatedb.LockServiceAuditClockParams{TeamID: text(f.service.TeamID)})
		}
		if err != nil {
			t.Fatal(err)
		}
	}
	// initialize the timer and result channel before starting the worker.
	// start elapsed expiry only after its admission/SQL wait is observed.
	expired := time.NewTimer(time.Hour)
	expired.Stop()
	defer expired.Stop()
	done := make(chan error, 1)
	var result ServiceObservationResult
	workers := newIntegrationWorkers(t, cancel)
	defer workers.stop()
	workers.Go(func() {
		var err error
		result, err = caller.IngestServiceRunObservations(ctx, report.ServiceID, report.RunID, report.Token,
			report.RunNumber, report.Batch, until.Add(serviceObservationDeliveryGrace-2*time.Second))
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
	if !errors.Is(err, ErrServiceAccess) || result != (ServiceObservationResult{}) {
		t.Fatal("waiting extended publisher audit delivery authority", result, err)
	}
	var count int
	if err := f.database.pool.QueryRow(ctx, `SELECT count(*) FROM control.service_audit_events WHERE id=$1`,
		freshID).Scan(&count); err != nil || count != 0 {
		t.Fatal("expired direct report committed a fresh event", count, err)
	}
	if replay {
		if err := f.database.pool.QueryRow(ctx, `SELECT count(*) FROM control.service_audit_events WHERE id=$1`,
			report.Batch.Events[0].EventID).Scan(&count); err != nil || count != 1 {
			t.Fatal("expired replay changed its previously committed event", count, err)
		}
	}
}

func TestIntegrationPublisherAuditDuplicateRetryKeepsDeliveryClock(t *testing.T) {
	f := readyPublisherAuditFixture(t, newServicePublicationFixture(t))
	report := publisherAuditReport(t, f, f.now)
	if _, err := f.database.IngestServiceRunObservations(t.Context(), report.ServiceID, report.RunID, report.Token,
		report.RunNumber, report.Batch, f.now); err != nil {
		t.Fatal(err)
	}
	report.Batch.Events = slices.Clone(report.Batch.Events)
	neighbor := report.Batch.Events[0]
	neighbor.EventID = serviceaudit.NewID()
	report.Batch.Events = append(report.Batch.Events, neighbor)
	caller, _ := openAuditAuthorityReader(t, f)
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
	if err := lockServiceOwner(ctx, runGate, report.ServiceID); err != nil {
		t.Fatal(err)
	}
	if _, err := controlstatedb.New(runGate).LockServiceRun(ctx, controlstatedb.LockServiceRunParams{
		ID: report.RunID, ServiceID: report.ServiceID,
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
		result, err = caller.IngestServiceRunObservations(ctx, report.ServiceID, report.RunID, report.Token,
			report.RunNumber, report.Batch, until.Add(serviceObservationDeliveryGrace-3*time.Second))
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
	if !errors.Is(err, ErrServiceAccess) || result != (ServiceObservationResult{}) {
		t.Fatal("duplicate retry reset the publisher delivery clock", result, err)
	}
	var original, fresh int
	if err := f.database.pool.QueryRow(ctx, `SELECT count(*) FILTER (WHERE id=$1),count(*) FILTER (WHERE id=$2)
		FROM control.service_audit_events WHERE id=ANY($3)`, report.Batch.Events[0].EventID, neighbor.EventID,
		[]string{report.Batch.Events[0].EventID, neighbor.EventID}).Scan(&original, &fresh); err != nil || original != 1 || fresh != 0 {
		t.Fatal("expired duplicate retry changed durable neighbors", original, fresh, err)
	}
}
