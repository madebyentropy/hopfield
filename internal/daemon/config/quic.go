package config

import (
	"github.com/madebyentropy/tnl/internal/transport/muxsession"
	quic "github.com/quic-go/quic-go"
)

// RelayQUICConfig resolves a validated server configuration into listener
// mechanics shared by relay and standalone. client packet defaults are separate.
func (c Config) RelayQUICConfig() muxsession.QUICConfig {
	return muxsession.QUICConfig{
		UDPNetwork: "udp",
		Config: &quic.Config{
			MaxIdleTimeout: c.QUICIdleTimeout, MaxIncomingStreams: c.PublisherConnectionStreamLimit,
			EnableDatagrams: true,
		},
	}
}
