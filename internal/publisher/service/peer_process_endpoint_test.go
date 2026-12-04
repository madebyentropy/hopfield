package service

import (
	"errors"
	"strings"
	"testing"
	"time"

	controlv1 "github.com/madebyentropy/tnl/pkg/api/control/public/v1"
)

func TestConnectorPeerUsesProcessEndpointsWithServiceAssignments(t *testing.T) {
	bound, _, _, _, control := connectorPeerFixture(t, "127.0.0.1:1")
	control.delivery.PairId = "cpp_" + strings.Repeat("Z", 22)
	for slot := range control.delivery.Relays {
		relay := &control.delivery.Relays[slot]
		relay.RelayAddress = []string{"192.0.2.10:443", "192.0.2.11:443"}[slot]
		relay.TlsServerName = []string{"process-a.example.test", "process-b.example.test"}[slot]
		if relay.RelayAddress == bound.connections[slot].RelayAddress ||
			relay.TlsServerName == bound.connections[slot].TlsServerName {
			t.Fatal("fixture must separate process endpoints from service addresses")
		}
	}
	binding, err := PreparePeerBinding(t.Context(), control, control.delivery.ServiceId,
		control.delivery.ServiceRunId, control.delivery.PairId, 1, "run-token")
	if err != nil {
		t.Fatal(err)
	}
	installed, err := bound.BindPeer(t.Context(), binding)
	if err != nil {
		t.Fatal("install exact process endpoints on existing publisher connections", err)
	}
	t.Cleanup(installed.Close)
	binding.observedAt = binding.observedAt.Add(time.Second)
	binding.authorityUntil = binding.authorityUntil.Add(time.Second)
	binding.until = binding.until.Add(time.Second)
	if err := installed.Renew(binding); err != nil {
		t.Fatal("renew process endpoint binding", err)
	}
	for _, test := range []struct {
		name   string
		change func(*controlv1.ConnectorPeerPairRelay)
	}{
		{"publisher connection", func(relay *controlv1.ConnectorPeerPairRelay) {
			relay.PublisherConnectionId = "pc_" + strings.Repeat("Y", 22)
		}},
		{"assignment revision", func(relay *controlv1.ConnectorPeerPairRelay) {
			relay.AssignmentRevision++
		}},
		{"relay service", func(relay *controlv1.ConnectorPeerPairRelay) {
			relay.RelayLease.RelayServiceId = "different-service"
		}},
	} {
		t.Run(test.name, func(t *testing.T) {
			wrong := binding
			wrong.pairID = "cpp_" + strings.Repeat("Y", 22)
			test.change(&wrong.relays[0])
			if _, err := bound.BindPeer(t.Context(), wrong); !errors.Is(err, ErrPrivateStream) {
				t.Fatalf("mismatched assignment admitted: %v", err)
			}
		})
	}
}
