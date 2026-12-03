package naming

import "testing"

func TestRelayConnectorEndpointScope(t *testing.T) {
	t.Parallel()
	for _, test := range []struct {
		address, name string
		valid         bool
	}{
		{"", "", false},
		{"relay.example.test:443", "relay.example.test", true},
		{"node-1.relay.example.test:443", "node-1.relay.example.test", true},
		{"node-1.relay.example.test:8443", "node-1.relay.example.test", true},
		{"relay.example.test:443", "", false},
		{"", "relay.example.test", false},
		{"node-1.relay.example.test:443", "node-2.relay.example.test", false},
		{"node-1.other.example.test:443", "node-1.other.example.test", false},
		{"deep.node-1.relay.example.test:443", "deep.node-1.relay.example.test", false},
		{"node-1.relay.example.test:0", "node-1.relay.example.test", false},
		{"node-1.relay.example.test:0443", "node-1.relay.example.test", false},
		{"node-1.relay.example.test:65536", "node-1.relay.example.test", false},
		{"node-1.relay.example.test:https", "node-1.relay.example.test", false},
		{"node-1.relay.example.test.:443", "node-1.relay.example.test.", false},
	} {
		t.Run(test.address+"/"+test.name, func(t *testing.T) {
			if err := ValidateRelayConnectorEndpoint(test.address, test.name, "relay.example.test"); (err == nil) != test.valid {
				t.Fatalf("valid=%v: %v", test.valid, err)
			}
		})
	}
}
