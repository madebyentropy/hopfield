package clienthello

import (
	"bytes"
	"os"
	"testing"

	"github.com/madebyentropy/tnl/internal/testutil"
)

// parsing only: the reader has no socket, deadlines, TLS handshake or forwarding.
func BenchmarkIngressClientHello(b *testing.B) {
	testutil.RequireTestTier(b, testutil.TestTierRuntimeLoad)
	inputs := []struct {
		name string
		wire []byte
	}{
		{"small-one-record", replayClientHelloFixture(1, 512)},
		{"large-one-record", replayClientHelloFixture(1, 1536)},
		{"large-eight-records", replayClientHelloFixture(8, 1536)},
		{"maximum-four-records", replayClientHelloFixture(4, MaxClientHelloBytes)},
	}
	for _, name := range []string{"chromium-ech-grease.bin", "firefox-ech-grease.bin"} {
		wire, err := os.ReadFile("testdata/" + name)
		if err != nil {
			b.Fatal(err)
		}
		inputs = append(inputs, struct {
			name string
			wire []byte
		}{name, wire})
	}
	for _, input := range inputs {
		b.Run(input.name, func(b *testing.B) {
			initial, err := inspectClientHello(bytes.NewReader(input.wire))
			if err != nil || initial.ServerName != "route.example" {
				b.Fatal("invalid parsing fixture", err)
			}
			prefixBytes := len(initial.Prefix)
			reader := bytes.NewReader(input.wire)
			b.ReportAllocs()
			for b.Loop() {
				reader.Reset(input.wire)
				hello, err := inspectClientHello(reader)
				if err != nil || hello.ServerName != "route.example" || len(hello.Prefix) != prefixBytes {
					b.Fatal("parsing benchmark changed ClientHello inspection", err)
				}
			}
		})
	}
}
