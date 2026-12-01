package state

import (
	"context"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/madebyentropy/tnl/internal/naming"
	"github.com/madebyentropy/tnl/internal/observability"
)

func connectivityMetricText(t *testing.T, metrics *observability.Metrics) string {
	t.Helper()
	response := httptest.NewRecorder()
	metrics.Handler().ServeHTTP(response, httptest.NewRequest("GET", "/metrics", nil))
	if response.Code != 200 {
		t.Fatal("could not gather connectivity metrics", response.Code)
	}
	return response.Body.String()
}

func TestIntegrationServiceConnectivityRecoverySurvivesCollectorRestart(t *testing.T) {
	f := newServicePublicationFixture(t)
	ctx, now := t.Context(), f.now
	metrics := observability.New("control")
	defer metrics.Shutdown(ctx)
	refresh := func(database *Database, at time.Time, want string) {
		t.Helper()
		if err := database.RefreshServiceConnectivity(ctx, metrics, at); err != nil {
			t.Fatal(err)
		}
		if !strings.Contains(connectivityMetricText(t, metrics), want) {
			t.Fatal("unexpected connectivity snapshot", want)
		}
	}
	refresh(f.database, now, `tnl_control_service_runs_connectivity{tnl_connectivity="starting"} 1`)
	if !strings.Contains(connectivityMetricText(t, metrics), `tnl_control_service_connectivity_recoveries_pending{tnl_recovery_kind="redundancy"} 0`) {
		t.Fatal("initial startup was counted as lost redundancy")
	}
	installPrivateTestCertificate(t, f.database, f.prepared, f.run, now)
	f.readyConnections(t, now)
	refresh(f.database, now.Add(time.Second), `tnl_control_service_runs_connectivity{tnl_connectivity="redundant"} 1`)
	disconnect := func(index int, at time.Time) {
		t.Helper()
		slot := f.run.Connections[index]
		_, err := f.database.DisconnectServicePublisherConnection(ctx, slot.PublisherConnectionID,
			f.run.RunID, f.run.RunNumber, slot.Revision, f.leases[slot.RelayServiceID].RelayLeaseIdentity, at, true)
		if err != nil {
			t.Fatal(err)
		}
	}
	disconnect(0, now.Add(2*time.Second))
	refresh(f.database, now.Add(2*time.Second), `tnl_control_service_runs_connectivity{tnl_connectivity="degraded"} 1`)
	disconnect(1, now.Add(3*time.Second))
	refresh(f.database, now.Add(3*time.Second), `tnl_control_service_runs_connectivity{tnl_connectivity="disconnected"} 1`)

	restarted, err := Open(ctx, f.database.pool.Config().ConnConfig.ConnString(), testStorageKey, "", naming.ManagedURLModeGenerated)
	if err != nil {
		t.Fatal(err)
	}
	defer restarted.Close()
	metrics = observability.New("control")
	defer metrics.Shutdown(ctx)
	refresh(restarted, now.Add(4*time.Second), `tnl_control_service_connectivity_recoveries_pending{tnl_recovery_kind="connectivity"} 1`)
	var lostAt time.Time
	if err := restarted.pool.QueryRow(ctx, `SELECT connectivity_lost_at FROM control.service_connectivity_observations WHERE service_run_id=$1`, f.run.RunID).Scan(&lostAt); err != nil || !lostAt.Equal(now.Add(3*time.Second)) {
		t.Fatal("collector restart reset the original detected loss", err)
	}
	f.run, err = f.database.HeartbeatServiceRun(ctx, f.service.ID, f.run.RunID, f.run.Token, now.Add(5*time.Second),
		ServiceRunHealth{Healthy: true, StreamCapacity: 64})
	if err != nil {
		t.Fatal(err)
	}
	f.readyConnection(t, 0, now.Add(6*time.Second))
	refresh(restarted, now.Add(6*time.Second), `tnl_control_service_runs_connectivity{tnl_connectivity="degraded"} 1`)
	f.readyConnection(t, 1, now.Add(9*time.Second))
	refresh(restarted, now.Add(9*time.Second), `tnl_control_service_runs_connectivity{tnl_connectivity="redundant"} 1`)
	refresh(restarted, now.Add(10*time.Second), `tnl_control_service_connectivity_recoveries_pending{tnl_recovery_kind="redundancy"} 0`)
	text := connectivityMetricText(t, metrics)
	for _, want := range []string{
		`tnl_control_service_connectivity_recovery_duration_seconds_count{tnl_recovery_kind="connectivity"} 1`,
		`tnl_control_service_connectivity_recovery_duration_seconds_sum{tnl_recovery_kind="connectivity"} 3`,
		`tnl_control_service_connectivity_recovery_duration_seconds_count{tnl_recovery_kind="redundancy"} 1`,
		`tnl_control_service_connectivity_recovery_duration_seconds_sum{tnl_recovery_kind="redundancy"} 7`,
	} {
		if !strings.Contains(text, want) {
			t.Fatal("recovery timing reset, duplicated, or conflated connectivity with redundancy", want)
		}
	}
	if strings.Contains(text, f.run.RunID) || strings.Contains(text, f.service.ID) {
		t.Fatal("connectivity metrics exposed a service identity")
	}
}

func TestIntegrationServiceConnectivityConcurrentCollectorsAndRollback(t *testing.T) {
	f := newServicePublicationFixture(t)
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	now := f.now
	metrics := observability.New("control")
	defer metrics.Shutdown(t.Context())
	installPrivateTestCertificate(t, f.database, f.prepared, f.run, now)
	f.readyConnections(t, now)
	if err := f.database.RefreshServiceConnectivity(ctx, metrics, now); err != nil {
		t.Fatal(err)
	}
	gate, err := f.database.pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer gate.Rollback(ctx)
	var holder int32
	if err := gate.QueryRow(ctx, `SELECT pg_backend_pid() FROM control.service_connectivity_collection WHERE singleton FOR UPDATE`).Scan(&holder); err != nil {
		t.Fatal(err)
	}
	attempt, stop := context.WithCancel(ctx)
	done := make(chan error, 1)
	go func() { done <- f.database.RefreshServiceConnectivity(attempt, metrics, now.Add(time.Second)) }()
	waitForPostgresBlock(t, ctx, f.database, holder, done)
	// monitoring serialization does not acquire publication authority locks.
	if _, err := f.database.HeartbeatServiceRun(ctx, f.service.ID, f.run.RunID, f.run.Token, now.Add(time.Second),
		ServiceRunHealth{Healthy: true, StreamCapacity: 64}); err != nil {
		t.Fatal("blocked monitoring stopped publisher renewal", err)
	}
	stop()
	if err := <-done; err == nil {
		t.Fatal("canceled blocked collection succeeded")
	}
	if err := gate.Rollback(ctx); err != nil {
		t.Fatal(err)
	}
	if _, err := f.database.pool.Exec(ctx, `UPDATE control.relay_leases SET draining=true`); err != nil {
		t.Fatal(err)
	}
	// fail after observation rows have changed, before collection commits.
	if _, err := f.database.pool.Exec(ctx, `CREATE FUNCTION control.reject_connectivity_test() RETURNS trigger
		LANGUAGE plpgsql AS $$ BEGIN RAISE EXCEPTION 'test collection rollback'; END $$;
		CREATE TRIGGER reject_connectivity_test BEFORE UPDATE ON control.service_connectivity_collection
		FOR EACH ROW EXECUTE FUNCTION control.reject_connectivity_test()`); err != nil {
		t.Fatal(err)
	}
	if err := f.database.RefreshServiceConnectivity(ctx, metrics, now.Add(2*time.Second)); err == nil {
		t.Fatal("failed final snapshot publication committed")
	}
	var pending bool
	if err := f.database.pool.QueryRow(ctx, `SELECT connectivity_lost_at IS NOT NULL FROM control.service_connectivity_observations WHERE service_run_id=$1`, f.run.RunID).Scan(&pending); err != nil || pending {
		t.Fatal("failed collection persisted a partial loss", err)
	}
	if !strings.Contains(connectivityMetricText(t, metrics), `tnl_control_service_runs_connectivity{tnl_connectivity="redundant"} 1`) {
		t.Fatal("failed collection exported uncommitted inventory")
	}
	if _, err := f.database.pool.Exec(ctx, `DROP TRIGGER reject_connectivity_test ON control.service_connectivity_collection`); err != nil {
		t.Fatal(err)
	}
	if err := f.database.RefreshServiceConnectivity(ctx, metrics, now.Add(3*time.Second)); err != nil {
		t.Fatal(err)
	}
	if _, err := f.database.pool.Exec(ctx, `UPDATE control.relay_leases SET draining=false`); err != nil {
		t.Fatal(err)
	}
	collectors := []*observability.Metrics{observability.New("control"), observability.New("control")}
	var workers sync.WaitGroup
	errors := make(chan error, len(collectors))
	for _, collector := range collectors {
		defer collector.Shutdown(t.Context())
		workers.Go(func() { errors <- f.database.RefreshServiceConnectivity(ctx, collector, now.Add(4*time.Second)) })
	}
	workers.Wait()
	for range collectors {
		if err := <-errors; err != nil {
			t.Fatal(err)
		}
	}
	var completions uint64
	for _, collector := range collectors {
		families, err := collector.Gather()
		if err != nil {
			t.Fatal(err)
		}
		for _, family := range families {
			if family.GetName() == "tnl_control_service_connectivity_recovery_duration_seconds" {
				for _, metric := range family.Metric {
					completions += metric.GetHistogram().GetSampleCount()
				}
			}
		}
	}
	if completions != 2 {
		t.Fatal("collectors duplicated or lost connectivity/redundancy completions", completions)
	}
}

func TestIntegrationServiceConnectivityRetiresExpiryAndRevocation(t *testing.T) {
	for _, ending := range []string{"expiry", "revocation"} {
		t.Run(ending, func(t *testing.T) {
			f := newServicePublicationFixture(t)
			ctx, now := t.Context(), f.now
			metrics := observability.New("control")
			defer metrics.Shutdown(ctx)
			installPrivateTestCertificate(t, f.database, f.prepared, f.run, now)
			f.readyConnections(t, now)
			if _, err := f.database.pool.Exec(ctx, `UPDATE control.relay_leases SET draining=true`); err != nil {
				t.Fatal(err)
			}
			if err := f.database.RefreshServiceConnectivity(ctx, metrics, now); err != nil {
				t.Fatal(err)
			}
			var until time.Time
			if err := f.database.pool.QueryRow(ctx, `SELECT serving_until FROM control.service_runs WHERE id=$1`, f.run.RunID).Scan(&until); err != nil {
				t.Fatal(err)
			}
			at := until.Add(time.Second)
			if ending == "revocation" {
				at = now.Add(time.Second)
				if err := f.database.RevokePublisherIdentity(ctx, f.service.TeamID, f.publisher.ID, f.actor(t), at); err != nil {
					t.Fatal(err)
				}
			}
			if err := f.database.RefreshServiceConnectivity(ctx, metrics, at); err != nil {
				t.Fatal(err)
			}
			if !strings.Contains(connectivityMetricText(t, metrics), `tnl_control_service_connectivity_recoveries_ended_total{tnl_recovery_kind="connectivity"} 1`) {
				t.Fatal("expired or revoked service run stayed active or became a recovery")
			}
		})
	}
}

func TestIntegrationServiceConnectivityExpiredLeasesAndEndedRuns(t *testing.T) {
	f := newServicePublicationFixture(t)
	ctx, now := t.Context(), f.now
	metrics := observability.New("control")
	defer metrics.Shutdown(ctx)
	installPrivateTestCertificate(t, f.database, f.prepared, f.run, now)
	f.readyConnections(t, now)
	if err := f.database.RefreshServiceConnectivity(ctx, metrics, now); err != nil {
		t.Fatal(err)
	}
	// a process can disappear without sending a disconnect; lease expiry must
	// count neither its stale ready slot nor a different relay's renewed lease.
	if _, err := f.database.pool.Exec(ctx, `UPDATE control.relay_leases SET lease_expires_at=$1`, now.Add(time.Second)); err != nil {
		t.Fatal(err)
	}
	if err := f.database.RefreshServiceConnectivity(ctx, metrics, now.Add(2*time.Second)); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(connectivityMetricText(t, metrics), `tnl_control_service_runs_connectivity{tnl_connectivity="disconnected"} 1`) {
		t.Fatal("expired relay leases remained connected")
	}
	if err := f.database.CloseServiceRun(ctx, f.service.ID, f.run.RunID, f.run.Token, now.Add(3*time.Second)); err != nil {
		t.Fatal(err)
	}
	if err := f.database.RefreshServiceConnectivity(ctx, metrics, now.Add(3*time.Second)); err != nil {
		t.Fatal(err)
	}
	text := connectivityMetricText(t, metrics)
	for _, want := range []string{
		`tnl_control_service_runs_connectivity{tnl_connectivity="disconnected"} 0`,
		`tnl_control_service_connectivity_recoveries_pending{tnl_recovery_kind="connectivity"} 0`,
		`tnl_control_service_connectivity_recoveries_ended_total{tnl_recovery_kind="connectivity"} 1`,
		`tnl_control_service_connectivity_recoveries_ended_total{tnl_recovery_kind="redundancy"} 1`,
	} {
		if !strings.Contains(text, want) {
			t.Fatal("ended service run remained outstanding or became a successful recovery", want)
		}
	}
	if strings.Contains(text, "tnl_control_service_connectivity_recovery_duration_seconds_count{") {
		t.Fatal("stopping the run was recorded as connectivity recovery")
	}
	canceled, cancel := context.WithCancel(ctx)
	cancel()
	if err := f.database.RefreshServiceConnectivity(canceled, metrics, now.Add(4*time.Second)); err == nil {
		t.Fatal("canceled collection succeeded")
	}
	var observed time.Time
	if err := f.database.pool.QueryRow(ctx, `SELECT observed_at FROM control.service_connectivity_collection WHERE singleton`).Scan(&observed); err != nil || !observed.Equal(now.Add(3*time.Second)) {
		t.Fatal("failed collection advanced the successful snapshot", err)
	}
}

func TestIntegrationServiceConnectivityRetiresDeletedRunObservation(t *testing.T) {
	database, now := newControlStateIntegrationDatabase(t, "connectivity_deleted")
	metrics := observability.New("control")
	defer metrics.Shutdown(t.Context())
	// retain a loss when its run has already been removed by the run owner.
	if _, err := database.pool.Exec(t.Context(), `INSERT INTO control.service_connectivity_observations
		(service_run_id,ready_connections,connectivity_lost_at,redundancy_lost_at) VALUES ($1,0,$2,$2)`,
		"deleted-private-run", now); err != nil {
		t.Fatal(err)
	}
	if err := database.RefreshServiceConnectivity(t.Context(), metrics, now.Add(time.Second)); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(connectivityMetricText(t, metrics), `tnl_control_service_connectivity_recoveries_ended_total{tnl_recovery_kind="connectivity"} 1`) {
		t.Fatal("deleting a run silently erased its unresolved loss")
	}
}
