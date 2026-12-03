package config

import (
	"testing"
	"time"
)

func TestRelayQUICConfig(t *testing.T) {
	for _, role := range []Role{RoleRelay, RoleStandalone} {
		t.Run(string(role), func(t *testing.T) {
			cfg := validCertificateConfig(t, role)
			cfg.QUICIdleTimeout, cfg.PublisherConnectionStreamLimit = 17*time.Second, 123
			for _, address := range []string{":443", "0.0.0.0:443", "[::]:443", "127.0.0.1:443", "relay.internal:443"} {
				cfg.RelayUDPListen = address
				config := cfg.RelayQUICConfig()
				if config.UDPNetwork != "udp" || config.Config.InitialPacketSize != 0 || config.Config.DisablePathMTUDiscovery {
					t.Fatalf("listen address %q changed QUIC mechanics: %#v", address, config)
				}
				if config.Config.MaxIdleTimeout != 17*time.Second || config.Config.MaxIncomingStreams != 123 || !config.Config.EnableDatagrams {
					t.Fatal("listener lost stream limits, idle timeout, or DATAGRAM support")
				}
				config.Config.InitialPacketSize = 1400
				if cfg.RelayQUICConfig().Config.InitialPacketSize != 0 {
					t.Fatal("resolved listeners share mutable QUIC configuration")
				}
				for _, validate := range []func() error{cfg.Validate, func() error { _, err := Resolve(cfg); return err }} {
					if err := validate(); err != nil {
						t.Fatalf("listen address %q: %v", address, err)
					}
				}
			}
		})
	}
}
