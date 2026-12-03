package state

import (
	"errors"
	"fmt"
	"net/netip"
	"testing"
	"time"
)

func TestIntegrationRelayProcessEndpointIsImmutableWithinRun(t *testing.T) {
	d, now := newControlStateIntegrationDatabase(t, "relay_process_endpoint")
	r := relayLifecycleRegistration("relay-a")
	r.ConnectorTLSServerName = "node-1." + r.TLSServerName
	r.ConnectorAddress = r.ConnectorTLSServerName + ":443"
	lease, err := d.RegisterRelay(t.Context(), r, now, time.Minute)
	if err != nil || lease.ConnectorAddress != r.ConnectorAddress || lease.ConnectorTLSServerName != r.ConnectorTLSServerName {
		t.Fatal("registration lost process endpoint", lease, err)
	}
	for _, mutation := range []func(*RelayRegistration){
		func(r *RelayRegistration) {
			r.ConnectorTLSServerName = "node-2." + r.TLSServerName
			r.ConnectorAddress = r.ConnectorTLSServerName + ":443"
		},
		func(r *RelayRegistration) { r.ConnectorAddress, r.ConnectorTLSServerName = "", "" },
		func(r *RelayRegistration) { r.InternalRelayAddress = "10.0.0.2:9445" },
	} {
		changed := r
		mutation(&changed)
		if _, err := d.RegisterRelay(t.Context(), changed, now, time.Minute); !errors.Is(err, ErrRelayRegistrationConflict) {
			t.Fatal("same run changed endpoint facts", err)
		}
	}
	renewed, err := d.RenewRelay(t.Context(), RelayRenewal{RelayLeaseIdentity: lease.RelayLeaseIdentity}, now.Add(time.Second), time.Minute)
	if err != nil || renewed.ConnectorAddress != r.ConnectorAddress {
		t.Fatal("renewal lost process endpoint", renewed, err)
	}
	drained, err := d.BeginRelayDrain(t.Context(), lease.RelayLeaseIdentity, now.Add(2*time.Second), now.Add(10*time.Second))
	if err != nil || drained.ConnectorAddress != r.ConnectorAddress {
		t.Fatal("drain lost process endpoint", drained, err)
	}
	r.RelayRunID += "-replacement"
	r.PeerSigningPublicKey = nil
	r.ConnectorTLSServerName = "replacement." + r.TLSServerName
	r.ConnectorAddress = r.ConnectorTLSServerName + ":443"
	replacement, err := d.RegisterRelay(t.Context(), r, drained.LeaseExpiresAt, time.Minute)
	if err != nil || replacement.ConnectorAddress != r.ConnectorAddress || replacement.RelayLeaseRevision != lease.RelayLeaseRevision+1 {
		t.Fatal("replacement did not fence old endpoint", replacement, err)
	}
}

func TestIntegrationConnectorPairSelectsOwningProcessEndpoint(t *testing.T) {
	d, now, _, leases := newConnectorPairPrerequisites(t)
	for serviceID, lease := range leases {
		address := "owner." + lease.TLSServerName + ":443"
		if _, err := d.pool.Exec(t.Context(), `UPDATE control.relay_process_endpoints
			SET connector_address=$2,connector_tls_server_name=$3 WHERE relay_id=$1`,
			lease.RelayID, address, "owner."+lease.TLSServerName); err != nil {
			t.Fatal(err)
		}
		lease.ConnectorAddress, lease.ConnectorTLSServerName = address, "owner."+lease.TLSServerName
		leases[serviceID] = lease
		// another ready process in the same service must not receive this
		// connector, even if its service-entry DNS is indistinguishable.
		other := relayLifecycleRegistration(serviceID)
		other.Region, other.RelayAddress, other.TLSServerName = lease.Region, lease.RelayAddress, lease.TLSServerName
		other.RelayID, other.RelayRunID = lease.RelayID+"-other", lease.RelayRunID+"-other"
		other.InternalRelayAddress = fmt.Sprintf("other-%s.internal:9445", serviceID)
		other.ConnectorTLSServerName = "other." + lease.TLSServerName
		other.ConnectorAddress = other.ConnectorTLSServerName + ":443"
		if _, err := d.RegisterRelay(t.Context(), other, now, time.Hour); err != nil {
			t.Fatal(err)
		}
	}
	f := connectorPairFixtureInDatabase(t, d, now, leases, "process-endpoints")
	pair := f.create(t)
	selection, err := connectorPairReadySelectionForTest(t, f)
	if err != nil || selection == nil || selection.Relays != pair.Relays {
		t.Fatal("selection did not return exact process endpoints", selection, err)
	}
	for i, relay := range pair.Relays {
		lease := leases[relay.RelayLease.RelayServiceID]
		if relay.RelayAddress != lease.ConnectorAddress || relay.TLSServerName != lease.ConnectorTLSServerName ||
			relay.RelayLease != lease.RelayLeaseIdentity {
			t.Fatal("connector received a shared or unrelated endpoint", relay)
		}
		proof := testConnectorLegProof(t, pair, i, now, f.key)
		if _, err := testClaimConnectorPeerPairLeg(t, d, t.Context(), relay.RelayLease, netip.MustParseAddr("192.0.2.2"), proof, now); err != nil {
			t.Fatal("owning process could not admit its connector", err)
		}
	}
}

func connectorPairReadySelectionForTest(t *testing.T, f connectorPairFixture) (*ConnectorPeerPairReady, error) {
	t.Helper()
	tx, err := f.d.pool.Begin(f.visitor)
	if err != nil {
		return nil, err
	}
	defer rollbackTestTransaction(t, tx)
	return connectorPairReadySelection(f.visitor, tx, f.run.RunID, f.request.ServiceID, f.run.RunNumber, f.now)
}
