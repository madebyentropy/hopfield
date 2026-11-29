package state

import (
	"strings"
	"testing"

	"github.com/madebyentropy/tnl/internal/control/state/controlstatedb"
)

// use the generated production query and the shared-service topology from the
// publisher ramp. EXPLAIN output stays in test evidence, not operational logs.
func TestProfileServiceRunEndpointReadiness(t *testing.T) {
	f := newControlLoadFixtureLayout(t, true)
	if f.delay != 0 {
		t.Fatal("query profiles require DELAY=0ms")
	}
	sessions := readySteadyLoadSessions(t, f)
	registerTestIngress(t, f.database, f.now)
	if _, err := f.database.pool.Exec(t.Context(), `ANALYZE control.service_endpoints;
		ANALYZE control.service_runs; ANALYZE control.service_connection_slots;
		ANALYZE control.relay_leases; ANALYZE control.ingress_leases`); err != nil {
		t.Fatal(err)
	}
	session := sessions[len(sessions)-1]
	tx, err := f.database.pool.Begin(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	defer rollbackTestTransaction(t, tx)
	// mirror the caller's owner/service/run guards, without profiling the
	// acquisition as if it were part of endpoint SQL execution.
	if err = lockServiceForRun(t.Context(), tx, session.service.ID); err != nil {
		t.Fatal(err)
	}
	if _, err = controlstatedb.New(tx).LockServiceRun(t.Context(), controlstatedb.LockServiceRunParams{
		ID: session.run.RunID, ServiceID: session.service.ID,
	}); err != nil {
		t.Fatal(err)
	}
	plan := &loadQueryPlan{DBTX: tx}
	result, err := controlstatedb.New(plan).ServiceRunPublicEndpointReady(t.Context(), controlstatedb.ServiceRunPublicEndpointReadyParams{
		ServiceID: session.service.ID, Hostname: session.service.Endpoint.Hostname, AliasHostname: session.prepared.RunHostname,
		DomainID: session.service.DomainID, IngressPoolID: PrimaryIngressPoolID, PrimaryIngressPoolID: PrimaryIngressPoolID,
		ServiceRunID: session.run.RunID, Protocol: "http", ServicePort: 443, Now: timestamptz(f.now),
	})
	if err != nil || !result.Canonical || !result.Alias || session.prepared.RunHostname == "" {
		t.Fatal("profile lost the canonical endpoint or publisher alias", result, err)
	}
	installPreviousEndpointDNSFunction(t, tx)
	current := plan.sql
	t.Run("previous", func(t *testing.T) {
		plan.sql = strings.ReplaceAll(current, "control.publisher_alias_dns_until(", "pg_temp.previous_endpoint_dns_until(")
		plan.explain(t)
	})
	t.Run("cached", func(t *testing.T) {
		plan.sql = current
		plan.explain(t)
	})
}
