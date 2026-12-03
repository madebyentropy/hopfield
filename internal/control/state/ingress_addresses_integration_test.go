package state

import (
	"errors"
	"slices"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgconn"
	ingresspool "github.com/madebyentropy/tnl/internal/naming/ingresspool"
	"github.com/madebyentropy/tnl/internal/naming/tcpport"
)

func TestIntegrationIngressAddressApplyRequeuesDNSAndFencesWorkers(t *testing.T) {
	d, now := newControlStateIntegrationDatabase(t, "ingress_addresses")
	ctx := t.Context()
	ports := []tcpport.Range{{First: 25000, Last: 25001}}
	if err := d.ApplyPrimaryIngressPool(ctx, []string{"192.0.2.10"}, nil, ports, now); err != nil {
		t.Fatal(err)
	}
	actor := oidcRouteRequest(t, d, now)
	service, err := d.CreateServiceAt(ctx, actor.TeamID, actor.ActingIdentityID, "anycast", "anycast",
		ServicePlacement{DNSAutomation: true}, now, ServiceMetadata{},
		&ProjectServiceConfiguration{Target: "localhost:3000", Hostname: actor.CanonicalHostname, Public: new(true)})
	if err != nil {
		t.Fatal(err)
	}
	work := ServiceEndpointDNSWork{Hostname: service.Endpoint.Hostname, ServiceID: service.ID, Worker: "old-worker", Epoch: 1, ExpiresAt: now.Add(time.Minute)}
	if err := d.pool.QueryRow(ctx, `UPDATE control.service_endpoints SET dns_state='published',
	    dns_available_at=NULL,dns_work_owner=$2,dns_work_epoch=1,dns_work_expires_at=$3
	    WHERE hostname=$1 RETURNING dns_revision`, work.Hostname, work.Worker, now.Add(time.Minute)).Scan(&work.Revision); err != nil {
		t.Fatal(err)
	}
	ipv4, ipv6 := []string{"192.0.2.20", "192.0.2.21"}, []string{"2001:db8::20", "2001:db8::21"}
	if err := d.ApplyPrimaryIngressPool(ctx, ipv4, ipv6, ports, now.Add(time.Second)); err != nil {
		t.Fatal(err)
	}
	pool, err := d.GetIngressPool(ctx, PrimaryIngressPoolID)
	if err != nil || !slices.Equal(ingresspool.AddressStrings(pool.IPv4Addresses), ipv4) ||
		!slices.Equal(ingresspool.AddressStrings(pool.IPv6Addresses), ipv6) {
		t.Fatal("apply did not replace the full address set", pool, err)
	}
	var queued bool
	var revision int64
	if err := d.pool.QueryRow(ctx, `SELECT dns_state='pending' AND dns_work_owner IS NULL
	    AND dns_consecutive_errors=0 AND dns_last_error IS NULL AND dns_available_at=$2,
	    dns_revision FROM control.service_endpoints WHERE hostname=$1`, work.Hostname, now.Add(time.Second)).Scan(&queued, &revision); err != nil || !queued || revision != work.Revision+1 {
		t.Fatal("published endpoint was not requeued", queued, revision, err)
	}
	work.State = ServiceEndpointDNSPublished
	if _, err := d.SaveServiceEndpointDNSWork(ctx, work, now.Add(time.Second)); !errors.Is(err, ErrServiceEndpointDNSWorkStale) {
		t.Fatal("pre-cutover DNS worker retained authority", err)
	}
	if err := d.EnsurePrimaryIngressPool(ctx, []string{"192.0.2.10"}, nil, now.Add(time.Second)); !errors.Is(err, ErrIngressPoolAddressMismatch) {
		t.Fatal("address verification undid a replacement", err)
	}
	// a reordered set is a no-op: do not withdraw a settled record again.
	if _, err := d.pool.Exec(ctx, `UPDATE control.service_endpoints SET dns_state='published',dns_available_at=NULL WHERE hostname=$1`, work.Hostname); err != nil {
		t.Fatal(err)
	}
	var before, after string
	if err := d.pool.QueryRow(ctx, `SELECT xmin::text FROM control.ingress_pools WHERE id=$1`, PrimaryIngressPoolID).Scan(&before); err != nil {
		t.Fatal(err)
	}
	if err := d.ApplyPrimaryIngressPool(ctx, []string{ipv4[1], ipv4[0]}, []string{ipv6[1], ipv6[0]}, ports, now.Add(2*time.Second)); err != nil {
		t.Fatal(err)
	}
	if err := d.pool.QueryRow(ctx, `SELECT dns_state='published' AND dns_revision=$2 FROM control.service_endpoints WHERE hostname=$1`, work.Hostname, revision).Scan(&queued); err != nil || !queued {
		t.Fatal("idempotent apply requeued unchanged DNS", err)
	}
	if err := d.pool.QueryRow(ctx, `SELECT xmin::text FROM control.ingress_pools WHERE id=$1`, PrimaryIngressPoolID).Scan(&after); err != nil || after != before {
		t.Fatal("idempotent apply rewrote unchanged inventory", before, after, err)
	}
	if _, err := d.pool.Exec(ctx, `UPDATE control.ingress_pools SET state='draining' WHERE id=$1`, PrimaryIngressPoolID); err != nil {
		t.Fatal(err)
	}
	if err := d.ApplyPrimaryIngressPool(ctx, []string{"192.0.2.30"}, nil, nil, now.Add(3*time.Second)); !errors.Is(err, ErrIngressPoolAddressMismatch) {
		t.Fatal("apply changed a draining pool", err)
	}
	savedPorts, err := d.ReadIngressServicePorts(ctx, PrimaryIngressPoolID)
	if err != nil || !slices.Equal(savedPorts, ports) {
		t.Fatal("failed address apply partially changed port inventory", savedPorts, err)
	}
}

func TestIntegrationIngressAddressConstraints(t *testing.T) {
	d, now := newControlStateIntegrationDatabase(t, "ingress_address_constraints")
	for _, addresses := range []string{
		`NULL`, `ARRAY[NULL]::inet[]`, `ARRAY['2001:db8::1']::inet[]`,
		`ARRAY['192.0.2.1/24']::inet[]`, `ARRAY['192.0.2.1','192.0.2.1']::inet[]`,
		`ARRAY['192.0.2.2','192.0.2.1']::inet[]`,
		`ARRAY(SELECT ('192.0.2.'||i)::inet FROM generate_series(1,17) i)`,
	} {
		_, err := d.pool.Exec(t.Context(), `UPDATE control.ingress_pools SET ipv4_addresses=`+addresses+`,updated_at=$1 WHERE id='ingress-a'`, now)
		var constraint *pgconn.PgError
		if !errors.As(err, &constraint) || constraint.Code != "23514" && constraint.Code != "23502" {
			t.Fatal("database accepted an invalid address set", addresses, err)
		}
	}
}
