package stream

import (
	"testing"

	"github.com/madebyentropy/tnl/internal/transport/tunnel"
)

func TestConnectorResourceSelectionUsesOneAdmissionBudget(t *testing.T) {
	env := map[string]string{"TNL_CONNECTOR_STREAMS": "8192", "TNL_CONNECTOR_RECEIVE_BYTES": "134217728"}
	lookup := func(key string) (string, bool) { value, ok := env[key]; return value, ok }
	config := Config{}
	if err := config.resolveResources(lookup); err != nil {
		t.Fatal(err)
	}
	if config.MaxConnections != 8192 || config.Resources.Streams != 8192 || config.Resources.ReceiveBytes != 128<<20 {
		t.Fatal("local admission and QUIC selected different budgets", config.MaxConnections, config.Resources)
	}
	config = Config{MaxConnections: 5000}
	if err := config.resolveResources(lookup); err != nil || config.Resources.Streams != 5000 {
		t.Fatal("explicit connection capacity did not override the process default", config.Resources, err)
	}
	for _, config := range []Config{
		{MaxConnections: -1},
		{MaxConnections: 8, Resources: tunnel.ConnectorResources{Streams: 4}},
		{Resources: tunnel.ConnectorResources{Streams: 8192, ReceiveBytes: 1024}},
	} {
		if err := config.resolveResources(nil); err == nil {
			t.Fatal("accepted inconsistent admission or receive-credit budget")
		}
	}
}
