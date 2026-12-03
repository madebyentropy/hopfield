package relay

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"encoding/base64"
	"encoding/json"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	controlstate "github.com/madebyentropy/tnl/internal/control/state"
	relayv1 "github.com/madebyentropy/tnl/pkg/api/control/private/relay/v1"
)

const enrollmentToken = "test-service-enrollment-authority-abcdef0123456789"

func TestEnrollmentIssuesOnlyExactProcessAuthority(t *testing.T) {
	slots, err := ParseSlots([]byte(`[{"enrollment":true,"service_id":"relay-a","region":"local",
		"hostname":"relay-a.example.test","relay_address":"relay-a.example.test:443",
		"credential":"`+enrollmentToken+`"}]`), testRelaySecrets(t))
	if err != nil {
		t.Fatal(err)
	}
	var registrations []controlstate.RelayRegistration
	var renewals int
	store := &relayStoreStub{
		registerRelay: func(_ context.Context, r controlstate.RelayRegistration, _ time.Time, _ time.Duration) (controlstate.RelayLease, error) {
			registrations = append(registrations, r)
			return controlstate.RelayLease{}, nil
		},
		renewRelay: func(context.Context, controlstate.RelayRenewal, time.Time, time.Duration) (controlstate.RelayLease, error) {
			renewals++
			return controlstate.RelayLease{}, nil
		},
	}
	h, err := NewHandler(Config{Store: store, Slots: slots, LeaseDuration: time.Minute})
	if err != nil {
		t.Fatal(err)
	}
	call := func(token, path string, body any, status int) []byte {
		t.Helper()
		encoded, err := json.Marshal(body)
		if err != nil {
			t.Fatal(err)
		}
		r := httptest.NewRequest("POST", path, bytes.NewReader(encoded))
		r.Header.Set("Authorization", "Bearer "+token)
		r.Header.Set("Content-Type", "application/json")
		w := httptest.NewRecorder()
		h.ServeHTTP(w, r)
		if w.Code != status {
			t.Fatalf("%s: status %d, want %d", path, w.Code, status)
		}
		if status != 200 && strings.Contains(w.Body.String(), token) {
			t.Fatal("denial exposed a credential")
		}
		return w.Body.Bytes()
	}
	address, name := "node-1.relay-a.example.test:443", "node-1.relay-a.example.test"
	key := base64.RawURLEncoding.EncodeToString(make([]byte, ed25519.PublicKeySize))
	registration := relayv1.RelayRegistration{
		Region: "local", RelayServiceId: "relay-a", RelayId: "node-1", RelayRunId: "run-1",
		RelayAddress: "relay-a.example.test:443", TlsServerName: "relay-a.example.test",
		InternalRelayAddress: "10.0.0.1:9445", ConnectorAddress: &address, ConnectorTlsServerName: &name,
		PeerSigningPublicKey: &key, ProtocolVersion: 1, ConnectionCapacity: 8, StreamCapacity: 32, InternalNetworks: []string{},
	}
	const enroll = "/internal/v1/relay-services/relay-a/enroll"
	const register = "/internal/v1/relays/register"
	response := call(enrollmentToken, enroll, registration, 200)
	var enrollment relayv1.RelayEnrollment
	if err := json.Unmarshal(response, &enrollment); err != nil || enrollment.Credential == "" {
		t.Fatal("missing process credential", err)
	}
	// a retry returns the same authority; neither the service credential nor
	// the process credential can be used at the other's boundary.
	if !bytes.Equal(response, call(enrollmentToken, enroll, registration, 200)) {
		t.Fatal("uncertain enrollment retry changed process authority")
	}
	call(enrollmentToken, register, registration, 401)
	call(enrollment.Credential, enroll, registration, 401)
	call(slotToken, enroll, registration, 401)
	call(enrollment.Credential, register, registration, 200)
	for _, change := range []func(*relayv1.RelayRegistration){
		func(r *relayv1.RelayRegistration) { r.RelayRunId = "run-2" },
		func(r *relayv1.RelayRegistration) { r.RelayId = "node-2" },
		func(r *relayv1.RelayRegistration) { r.Region = "aws:us-west-2" },
		func(r *relayv1.RelayRegistration) { r.InternalRelayAddress = "10.0.0.2:9445" },
		func(r *relayv1.RelayRegistration) { r.ConnectionCapacity++ },
		func(r *relayv1.RelayRegistration) { r.PeerSigningPublicKey = nil },
		func(r *relayv1.RelayRegistration) {
			value := "node-2.relay-a.example.test:443"
			r.ConnectorAddress = &value
		},
	} {
		other := registration
		change(&other)
		call(enrollment.Credential, register, other, 403)
	}
	renew := relayv1.RelayRenewal{RelayServiceId: "relay-a", RelayId: "node-1", RelayRunId: "run-1", RelayLeaseRevision: 1}
	call(enrollment.Credential, "/internal/v1/relays/node-1/renew", renew, 200)
	renew.RelayRunId = "run-2"
	call(enrollment.Credential, "/internal/v1/relays/node-1/renew", renew, 403)
	// changing even a validly encoded payload cannot preserve its signature.
	for _, token := range []string{enrollment.Credential + "A", strings.Replace(enrollment.Credential, "rpc1.", "rpc2.", 1), "rpc1." + strings.Repeat("x", 12001)} {
		call(token, register, registration, 401)
	}
	other := registration
	other.RelayServiceId = "relay-b"
	call(enrollmentToken, enroll, other, 403)
	if len(registrations) != 3 || renewals != 1 {
		t.Fatal("denied operations reached the store", len(registrations), renewals)
	}
}
