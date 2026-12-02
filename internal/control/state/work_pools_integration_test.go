package state

import (
	"context"
	"errors"
	"fmt"
	"net/url"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/jackc/pgx/v5/stdlib"
	"github.com/madebyentropy/tnl/internal/control/state/controlstatedb"
	"github.com/madebyentropy/tnl/internal/naming/opaqueid"
	"github.com/madebyentropy/tnl/internal/observability"
	"github.com/madebyentropy/tnl/internal/observability/serviceaudit"
	"github.com/madebyentropy/tnl/internal/policy/visitorscope"
	"github.com/madebyentropy/tnl/internal/testutil"
)

func TestIntegrationWorkPoolsProtectServingAndFinalization(t *testing.T) {
	for _, controls := range []int{1, 2} {
		for _, ordinary := range []bool{false, true} {
			t.Run(fmt.Sprintf("controls=%d/ordinary=%t", controls, ordinary), func(t *testing.T) {
				testWorkPoolIsolation(t, controls, ordinary, false)
			})
		}
	}
}

func TestIntegrationWorkPoolRuntimeRole(t *testing.T) {
	// the pooler fixture authenticates only its fixed user. exercise the same
	// four application pools through a non-owner login on the direct listener.
	testWorkPoolIsolation(t, 1, false, true)
}

func waitForAcquisitionCount(t *testing.T, ctx context.Context, pool *pgxpool.Pool, want int64, done <-chan error) {
	t.Helper()
	tick := time.NewTicker(time.Millisecond)
	defer tick.Stop()
	for pool.Stat().AcquireCount() < want {
		select {
		case err := <-done:
			t.Fatal("report finished before the reserved acquisition", err)
		case <-ctx.Done():
			t.Fatal("report did not acquire its reserved connection", ctx.Err())
		case <-tick.C:
		}
	}
}

func testWorkPoolIsolation(t *testing.T, controls int, ordinary, runtime bool) {
	t.Helper()
	f := newServicePublicationFixture(t)
	db, now := f.database, f.now
	audited := f.sibling(t, "audited", now)
	audited.start(t, "first", now)
	for _, source := range []servicePublicationFixture{f, audited} {
		installPrivateTestCertificate(t, db, source.prepared, source.run, now)
		source.readyConnections(t, now)
		if _, err := db.HeartbeatServiceRun(t.Context(), source.service.ID, source.run.RunID, source.run.Token, now,
			ServiceRunHealth{Healthy: true, StreamCapacity: 64}); err != nil {
			t.Fatal(err)
		}
	}
	live := f.sibling(t, "live", now)
	live.start(t, "first", now)
	installPrivateTestCertificate(t, db, live.prepared, live.run, now)
	live.readyConnections(t, now)
	retiring := newRestorationOtherTeamPublication(t, f, "retiring", now)
	retiring.start(t, "first", now)
	retiringActor := retiring.actor(t)
	ingress := registerTestIngress(t, db, now)
	if err := db.PrepareVisitorSigningKeys(t.Context(), testVisitorIssuer, now); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
	defer cancel()
	address := db.pool.Config().ConnString()
	if runtime {
		config := db.pool.Config().ConnConfig.Copy()
		owner := stdlib.OpenDB(*config)
		t.Cleanup(func() {
			if err := owner.Close(); err != nil {
				t.Error("close runtime-role fixture owner", err)
			}
		})
		role := config.Database + "_work_runtime"
		address = rollingMigrationRuntimeURL(t, owner, address, role)
		if _, err := owner.ExecContext(ctx, `REVOKE ALL ON control.pending_change_publications FROM `+pgx.Identifier{role}.Sanitize()); err != nil {
			t.Fatal(err)
		}
		if _, err := owner.ExecContext(ctx, `REVOKE INSERT,UPDATE,DELETE ON control.read_dependency_versions,control.registered_key_watch_versions FROM `+pgx.Identifier{role}.Sanitize()); err != nil {
			t.Fatal(err)
		}
	}
	if *workflowPooler && !runtime {
		address = testutil.PooledPostgresDatabaseURL(t, address)
	}
	u, err := url.Parse(address)
	if err != nil {
		t.Fatal(err)
	}
	params := u.Query()
	params.Set("pool_max_conns", "8")
	u.RawQuery = params.Encode()
	callers := make([]*Database, controls)
	for index := range callers {
		caller, err := (PoolConfig{URL: u.String(), DisablePreparedStatements: ordinary, WorkPools: testWorkPoolConfig()}).
			Open(ctx, testStorageKey, "", db.managedURLMode)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(caller.Close)
		callers[index] = caller
		if runtime {
			var private bool
			if err := caller.pool.QueryRow(ctx, `SELECT
				has_table_privilege(current_user,'control.pending_change_publications','SELECT,INSERT,UPDATE,DELETE')
				OR has_table_privilege(current_user,'control.read_dependency_versions','INSERT,UPDATE,DELETE')
				OR has_table_privilege(current_user,'control.registered_key_watch_versions','INSERT,UPDATE,DELETE')
				OR has_function_privilege(current_user,'control.schedule_change_publication()','EXECUTE')`).Scan(&private); err != nil || private {
				t.Fatal("runtime role retained private publication authority", private, err)
			}
			reports := []PublisherObservationReport{publisherAuditReport(t, f, now), publisherAuditReport(t, audited, now)}
			owners, err := caller.ServiceObservationOwners(ctx, []string{f.service.ID, audited.service.ID})
			if err != nil || len(owners) != 1 {
				t.Fatal("runtime role could not resolve saved reporting ownership", err)
			}
			results, err := caller.IngestServiceRunObservationReports(ctx, reports, now)
			if err != nil || len(results) != 2 || results[0].Accepted != 1 || results[1].Accepted != 1 {
				t.Fatal("runtime role could not commit combined publisher reports", results, err)
			}
		}
		if *workflowPooler && !runtime {
			settings := caller.poolerDiagnostics(ctx)
			if settings.Error != "" || settings.Settings["pool_mode"] != "transaction" ||
				settings.Settings["default_pool_size"] != "45" || settings.Settings["max_db_connections"] != "45" ||
				settings.Settings["reserve_pool_size"] != "0" {
				t.Fatal("work reservations did not use the shared 45-backend transaction pool", settings)
			}
		}
		var maximum int32
		for _, pool := range caller.WorkPoolStats() {
			maximum += pool.MaxConns()
		}
		if maximum != 8 || len(caller.WorkPoolStats()) != 4 {
			t.Fatal("work reservations multiplied the total pool budget", maximum)
		}
		// fill every general connection without taking authority locks. an
		// unrelated mutation backlog must not consume either reserved class.
		for range caller.pool.Config().MaxConns {
			conn, err := caller.pool.Acquire(ctx)
			if err != nil {
				t.Fatal(err)
			}
			defer conn.Release()
		}
	}
	gate, err := db.pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer rollbackTestTransaction(t, gate)
	if err := controlstatedb.New(gate).LockServiceAuditClock(ctx, controlstatedb.LockServiceAuditClockParams{TeamID: text(f.service.TeamID)}); err != nil {
		t.Fatal(err)
	}
	workers := newIntegrationWorkers(t, cancel)
	defer workers.stop()
	var ids []string
	completions := make([]chan error, 0, controls*2)
	for _, caller := range callers {
		for _, source := range []servicePublicationFixture{f, audited} {
			event := serviceaudit.Observation{
				EventID: serviceaudit.NewID(), ServiceKind: "service", ServiceID: source.service.ID,
				RunID: source.run.RunID, RunNumber: source.run.RunNumber,
				VisitorConnectionID: mustOpaqueID(t, opaqueid.VisitorConnectionPrefix),
				SourceIP:            "192.0.2.10", EventType: "http.decision", Outcome: "allowed", OccurredAt: now,
			}
			ids = append(ids, event.EventID)
			done := make(chan error, 1)
			completions = append(completions, done)
			before := caller.poolFor(reportingDatabaseWork).Stat().AcquireCount()
			workers.Go(func() {
				result, err := caller.IngestServiceRunObservations(ctx, source.service.ID, source.run.RunID,
					source.run.Token, source.run.RunNumber, serviceaudit.Batch{Events: []serviceaudit.Observation{event}}, now)
				if err == nil && result.Accepted != 1 {
					err = fmt.Errorf("audit acknowledged an incorrect count: %+v", result)
				}
				done <- err
			})
			// later controls may wait for a report's run lock rather than the
			// cursor clock. either is an observed, held reporting connection.
			waitForAcquisitionCount(t, ctx, caller.poolFor(reportingDatabaseWork), before+1, done)
		}
	}
	waitForPostgresBlock(t, ctx, db, int32(gate.Conn().PgConn().PID()), completions[0])
	for _, caller := range callers {
		if caller.pool.Stat().AcquiredConns() != 4 || caller.poolFor(reportingDatabaseWork).Stat().AcquiredConns() != 2 {
			t.Fatal("fixture did not exhaust general and reporting capacity")
		}
		metrics := observability.New("control")
		metrics.RegisterDatabase(caller.PrometheusMetrics)
		families := exportedDurationMetrics(t, metrics)
		for name, want := range map[string]float64{"tnl_database_pool_max_connections": 8, "tnl_database_pool_acquired_connections": 6} {
			found := false
			for _, family := range families {
				if family.GetName() == name && len(family.Metric) == 1 && family.Metric[0].GetGauge().GetValue() == want {
					found = true
				}
			}
			if !found {
				t.Fatal("passive metrics omitted or doubled reserved pool connections", name, want)
			}
		}
		if _, err := caller.HeartbeatServiceRun(ctx, live.service.ID, live.run.RunID, live.run.Token, now,
			ServiceRunHealth{Healthy: true, StreamCapacity: 64}); err != nil {
			t.Fatal("saturated general/reporting work excluded a sibling renewal", err)
		}
		if err := caller.AuthorizeConnectorPeerWatch(ctx, live.service.ID, live.run.RunID, live.run.RunNumber, live.run.Token, now); err != nil {
			t.Fatal("saturated general/reporting work excluded watch authorization", err)
		}
		if _, err := caller.CompareConnectorPeerWatchVersions(ctx, []ConnectorPeerWatchVersion{{RunID: live.run.RunID, Revision: -1}}); err != nil {
			t.Fatal("saturated general/reporting work excluded watch comparison", err)
		}
		if _, err := caller.ReadPublisherVisitorPolicy(ctx, visitorscope.Scope{Kind: visitorscope.Service, ID: live.service.ID},
			live.run.RunID, live.run.RunNumber, live.run.Token, 0, now); err != nil {
			t.Fatal("saturated general/reporting work excluded visitor policy", err)
		}
		if _, err := caller.RenewIngress(ctx, IngressRenewal{IngressLeaseIdentity: ingress.IngressLeaseIdentity}, now, time.Minute); err != nil {
			t.Fatal("saturated general/reporting work excluded ingress renewal", err)
		}
		if _, err := caller.ReadIngressServices(ctx, ingress.IngressLeaseIdentity, now); err != nil {
			t.Fatal("saturated general/reporting work excluded ingress routing", err)
		}
		for _, lease := range f.leases {
			if _, err := caller.RenewRelay(ctx, RelayRenewal{RelayLeaseIdentity: lease.RelayLeaseIdentity}, now, time.Minute); err != nil {
				t.Fatal("saturated general/reporting work excluded relay renewal", err)
			}
		}
		if err := caller.Readiness(ctx); err != nil {
			t.Fatal("saturated general/reporting work excluded readiness", err)
		}
	}
	if err := callers[0].CloseServiceRun(ctx, retiring.service.ID, retiring.run.RunID, retiring.run.Token, now); err != nil {
		t.Fatal("saturated general/reporting work excluded independent closure", err)
	}
	if err := callers[0].RevokePublisherIdentity(ctx, retiring.service.TeamID, retiring.publisher.ID, retiringActor, now); err != nil {
		t.Fatal("saturated general/reporting work excluded independent revocation", err)
	}
	// none of the reports is acknowledged while its durable clock is held.
	for _, done := range completions {
		select {
		case err := <-done:
			t.Fatal("blocked reporting acknowledged or failed before release", err)
		default:
		}
	}
	if err := gate.Commit(ctx); err != nil {
		t.Fatal(err)
	}
	for _, done := range completions {
		if err := awaitIntegrationResult(t, ctx, done); err != nil {
			t.Fatal("releasing the clock did not finish the accepted report", err)
		}
	}
	workers.Wait()
	var count int
	if err := db.pool.QueryRow(ctx, `SELECT count(*) FROM control.service_audit_events WHERE id=ANY($1::text[])`, ids).Scan(&count); err != nil || count != len(ids) {
		t.Fatal("reporting isolation lost acknowledged durable events", count, len(ids), err)
	}
}

func TestIntegrationWorkPoolsRenewalRetainsEntryDeadline(t *testing.T) {
	f := newServicePublicationFixture(t)
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	caller, err := (PoolConfig{URL: f.database.pool.Config().ConnString(), WorkPools: testWorkPoolConfig()}).
		Open(ctx, testStorageKey, "", f.database.managedURLMode)
	if err != nil {
		t.Fatal(err)
	}
	defer caller.Close()
	hold, err := caller.admitPublication(ctx, observability.ControlAdmissionRenew, "renewal", f.run.RunID)
	if err != nil {
		t.Fatal(err)
	}
	defer hold()
	workers := newIntegrationWorkers(t, cancel)
	defer workers.stop()
	done := make(chan error, 1)
	pool := caller.poolFor(servingDatabaseWork)
	before := pool.Stat().AcquireCount()
	workers.Go(func() {
		_, err := caller.HeartbeatServiceRun(ctx, f.service.ID, f.run.RunID, f.run.Token,
			f.run.ServingUntil.Add(-100*time.Millisecond), ServiceRunHealth{Healthy: true, StreamCapacity: 64})
		done <- err
	})
	waitForPublicationAdmissionPending(t, ctx, caller.admissionFor(servingDatabaseWork), 1)
	if pool.Stat().AcquireCount() != before {
		t.Fatal("queued renewal consumed its reserved connection")
	}
	waitPastAdmissionDeadline(t, ctx)
	hold()
	if err := awaitIntegrationResult(t, ctx, done); !errors.Is(err, ErrServiceAccess) {
		t.Fatal("separate serving admission reset the original run deadline", err)
	}
	var unchanged bool
	if err := f.database.pool.QueryRow(ctx, `SELECT publisher_expires_at=$2 FROM control.service_runs WHERE id=$1`,
		f.run.RunID, timestamptz(f.run.ExpiresAt)).Scan(&unchanged); err != nil || !unchanged {
		t.Fatal("an expired queued renewal changed durable authority", unchanged, err)
	}
}
