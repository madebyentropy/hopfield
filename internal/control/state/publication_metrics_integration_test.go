package state

import (
	"crypto/ed25519"
	"crypto/rand"
	"testing"

	"github.com/madebyentropy/tnl/internal/control/state/controlstatedb"
	"github.com/madebyentropy/tnl/internal/observability"
)

func TestIntegrationPublicationGuardMetrics(t *testing.T) {
	f := newServicePublicationFixture(t)
	for _, test := range []struct {
		name, statement string
		operation       observability.ServerOperation
		argument        any
	}{
		{"LockServicePublicationForRead", previousPublicationReaderSQL, observability.OpHeartbeatServiceRun, f.service.ID},
		{"LockServicePublicationForMutation", queueRunWriterSQL, observability.OpCloseServiceRun, f.service.ID},
		{"LockBrowserCredentialForRead", lockBrowserCredentialReaderSQL, observability.OpHeartbeatServiceRun, make([]byte, 32)},
		{"LockBrowserCredentialForMutation", lockBrowserCredentialWriterSQL, observability.OpCloseServiceRun, make([]byte, 32)},
	} {
		t.Run(test.name, func(t *testing.T) {
			metrics := observability.New("control")
			f.database.Instrument(metrics)
			ctx, finish := f.database.observeOperation(t.Context(), test.operation)
			defer finish(nil)
			tx, err := f.database.pool.Begin(ctx)
			if err != nil {
				t.Fatal(err)
			}
			defer rollbackTestTransaction(t, tx)
			if _, err = tx.Exec(ctx, test.statement, test.argument); err != nil {
				t.Fatal(err)
			}
			// duplicate acquisition belongs to the same guard-held interval.
			if _, err = tx.Exec(ctx, test.statement, test.argument); err != nil {
				t.Fatal(err)
			}
			if err = tx.Commit(ctx); err != nil {
				t.Fatal(err)
			}
			families := exportedDurationMetrics(t, metrics)
			query := assertDurationCount(t, families, "tnl_database_query_duration_seconds", test.name, "success", 2)
			guard := assertDurationCount(t, families, "tnl_database_guard_held_duration_seconds", test.name, "success", 1)
			transaction := assertDurationCount(t, families, "tnl_database_transaction_duration_seconds", test.operation.String(), "success", 1)
			if transaction.GetSampleSum() < query.GetSampleSum() || transaction.GetSampleSum() < guard.GetSampleSum() {
				t.Fatal("transaction omitted query or guard-held time")
			}
		})
	}
}

func TestIntegrationDeploymentLifecycleMetrics(t *testing.T) {
	d, now, _, _ := newPublishRunPrerequisites(t)
	_, request := deploymentPublisherRequest(t, d, now)
	enrollment, err := d.CreateDeploymentPublisherEnrollment(t.Context(), request)
	if err != nil {
		t.Fatal(err)
	}
	public, _, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	metrics := observability.New("control")
	d.Instrument(metrics)
	member, err := d.RedeemDeploymentPublisherEnrollment(t.Context(), enrollment.Key, public, now)
	if err != nil {
		t.Fatal(err)
	}
	if err = d.RevokeDeploymentPublisher(t.Context(), request.DeploymentScope, enrollment.DeploymentID, member.PublisherIdentityID, now); err != nil {
		t.Fatal(err)
	}
	families := exportedDurationMetrics(t, metrics)
	for _, operation := range []string{"RedeemDeploymentPublisherEnrollment", "RevokeDeploymentPublisher"} {
		assertDurationCount(t, families, "tnl_control_operation_duration_seconds", operation, "success", 1)
		assertDurationCount(t, families, "tnl_database_transaction_duration_seconds", operation, "success", 1)
	}
	for _, operation := range []string{"LockLocalTeamForSession", "LockLocalTeamForMutation", "LockDeploymentPublisherEnrollment"} {
		assertDurationCount(t, families, "tnl_database_guard_held_duration_seconds", operation, "success", 1)
	}
}

func TestIntegrationTransactionMetricsRollbackAndReuse(t *testing.T) {
	f := newServicePublicationFixture(t)
	metrics := observability.New("control")
	f.database.Instrument(metrics)
	connection, err := f.database.pool.Acquire(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	defer connection.Release()
	for range 2 {
		tx, err := connection.Begin(t.Context())
		if err != nil {
			t.Fatal(err)
		}
		if _, err = controlstatedb.New(tx).LockLocalTeamForSession(t.Context(), f.service.TeamID); err != nil {
			t.Fatal(err)
		}
		if _, err = tx.Exec(t.Context(), "SELECT 1/0"); err == nil {
			t.Fatal("expected aborted transaction")
		}
		if err = tx.Rollback(t.Context()); err != nil {
			t.Fatal(err)
		}
	}
	families := exportedDurationMetrics(t, metrics)
	assertDurationCount(t, families, "tnl_database_transaction_duration_seconds", "unknown", "success", 2)
	assertDurationCount(t, families, "tnl_database_guard_held_duration_seconds", "LockLocalTeamForSession", "success", 2)
	f.database.activity.mu.Lock()
	defer f.database.activity.mu.Unlock()
	if len(f.database.activity.guards) != 0 {
		t.Fatal("finished transaction survived connection reuse")
	}
}
