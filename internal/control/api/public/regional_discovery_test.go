package public

import (
	"slices"
	"testing"

	controlv1 "github.com/madebyentropy/tnl/pkg/api/control/public/v1"
)

func TestRegionalDiscoveryIsDeploymentDriven(t *testing.T) {
	facts := controlDiscovery(Config{RegionalRelays: map[string]string{
		"aws:us-west-1": "relay-west.example.test:443",
		"aws:us-east-1": "relay-east.example.test:8443",
	}})
	want := []controlv1.RegionalRelay{
		{Region: "aws:us-east-1", RelayAddress: "relay-east.example.test:8443", TlsServerName: "relay-east.example.test"},
		{Region: "aws:us-west-1", RelayAddress: "relay-west.example.test:443", TlsServerName: "relay-west.example.test"},
	}
	if facts.RegionalRelays == nil || !slices.Equal(*facts.RegionalRelays, want) {
		t.Fatal("discovery lost configured endpoint identity or stable ordering", facts.RegionalRelays)
	}
	if controlDiscovery(Config{}).RegionalRelays != nil {
		t.Fatal("unconfigured discovery invented deployed regions")
	}
}
