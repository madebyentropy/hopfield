package tunnel

import "testing"

func TestConnectorQUICResourcesReserveControlCreditWithinByteBudget(t *testing.T) {
	for _, streams := range []int{1, 64, 256, 4096} {
		config, err := (ConnectorResources{Streams: streams, ReceiveBytes: 128 << 20}).QUICConfig()
		if err != nil {
			t.Fatal(err)
		}
		if config.MaxIncomingStreams != int64(streams)+1 || config.MaxIncomingUniStreams != 2 {
			t.Fatal("application selection lost permission or signaling capacity")
		}
		if config.InitialConnectionReceiveWindow != 128<<20 || config.MaxConnectionReceiveWindow != 128<<20 {
			t.Fatal("raising stream count raised the receive-byte budget")
		}
		unreadPayload := uint64(streams+3) * config.MaxStreamReceiveWindow
		if unreadPayload > 64<<20 || config.InitialStreamReceiveWindow > config.MaxStreamReceiveWindow {
			t.Fatal("unread payload exceeds its budget")
		}
		// pinned quic-go replenishes connection credit after 25% is consumed.
		if config.InitialConnectionReceiveWindow*3/4 <= unreadPayload {
			t.Fatal("stalled application streams can withhold control credit")
		}
	}
	for _, invalid := range []ConnectorResources{
		{Streams: -1}, {ReceiveBytes: -1}, {ReceiveBytes: 1 << 62}, {Streams: 4096, ReceiveBytes: 1 << 20},
		{Streams: int(^uint(0) >> 1), ReceiveBytes: 1<<63 - 1},
	} {
		if _, err := invalid.QUICConfig(); err == nil {
			t.Fatal("accepted invalid resource budget", invalid)
		}
	}
}
