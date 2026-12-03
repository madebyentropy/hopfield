package state

import (
	"errors"
	"slices"
	"testing"
	"time"
)

func TestIntegrationRelayWildcardCertificateGatesProcessReadiness(t *testing.T) {
	d, now := newControlStateIntegrationDatabase(t, "relay_wildcard")
	r := relayLifecycleRegistration("relay-a")
	r.ConnectorTLSServerName = "node-1." + r.TLSServerName
	r.ConnectorAddress = r.ConnectorTLSServerName + ":443"
	lease, err := d.RegisterRelay(t.Context(), r, now, time.Minute)
	if err != nil {
		t.Fatal(err)
	}
	certificate, key := testRelayCertificate(t, lease.TLSServerName, now)
	if _, err := d.StoreRelayTransportCertificate(t.Context(), lease.RelayServiceID, lease.TLSServerName, certificate, key, now); err != nil {
		t.Fatal(err)
	}
	if _, err := d.GetRelayTransportCertificate(t.Context(), lease.RelayLeaseIdentity, now); !errors.Is(err, ErrRelayTransportCertificateNotFound) {
		t.Fatal("exact-only certificate made process ready", err)
	}
	account, err := d.EnsureACMEAccount(t.Context(), "https://acme.example/directory", "operator@example.test", now)
	if err != nil {
		t.Fatal(err)
	}
	if created, err := d.PrepareRelayCertificateOrder(t.Context(), account.ID, now, time.Hour); err != nil || !created {
		t.Fatal("existing exact certificate prevented wildcard issuance", created, err)
	}
	work, found, err := d.ClaimRelayCertificateOrderWork(t.Context(), "wildcard-worker", now, time.Minute)
	if err != nil || !found {
		t.Fatal(err)
	}
	names, err := work.Identifiers()
	if err != nil || !slices.Equal(names, []string{"*." + lease.TLSServerName, lease.TLSServerName}) {
		t.Fatal("CSR did not contain exact service and wildcard", names, err)
	}
	pem, before, after := issueRelayOrderCertificate(t, work, now)
	renew := before.Add(after.Sub(before) * 2 / 3)
	work.State, work.CertificatePEM, work.NotBefore, work.NotAfter, work.RenewAt = "complete", pem, &before, &after, &renew
	work.AvailableAt = renew
	if _, err := d.SaveRelayCertificateOrderWork(t.Context(), work, now); err != nil {
		t.Fatal(err)
	}
	if _, err := d.GetRelayTransportCertificate(t.Context(), lease.RelayLeaseIdentity, now); err != nil {
		t.Fatal("wildcard did not enable exact-process access", err)
	}
	if created, err := d.PrepareRelayCertificateOrder(t.Context(), account.ID, now, time.Hour); err != nil || created {
		t.Fatal("installed wildcard was reissued before renewal", created, err)
	}
}
