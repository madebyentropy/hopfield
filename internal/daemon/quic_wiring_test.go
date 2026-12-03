package daemon

import (
	"reflect"
	"testing"
	"time"

	daemonconfig "github.com/madebyentropy/tnl/internal/daemon/config"
)

func TestRelayQUICRoleWiring(t *testing.T) {
	for _, address := range []string{":443", "127.0.0.1:443"} {
		t.Run(address, func(t *testing.T) {
			cfg := daemonconfig.Config{RelayUDPListen: address,
				QUICIdleTimeout: 17 * time.Second, PublisherConnectionStreamLimit: 123}
			want := cfg.RelayQUICConfig()
			relay, standalone := relayProcessSettingsFrom(cfg), standaloneSettingsFrom(cfg)
			if !reflect.DeepEqual(relay.quic, want) || !reflect.DeepEqual(standalone.quic, want) {
				t.Fatal("relay and standalone must carry the resolved socket and QUIC settings")
			}
			if relay.udpListen != cfg.RelayUDPListen || standalone.relayUDPListen != cfg.RelayUDPListen {
				t.Fatal("relay and standalone lost the configured listen address")
			}
		})
	}
}
