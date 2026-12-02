package clienthello

import (
	"bytes"
	"io"
	"testing"
)

func replayClientHelloFixture(records, wireBytes int) []byte {
	base := buildClientHello(sni("route.example"), extension{kind: 21})
	padding := wireBytes - records*5 - len(base)
	handshake := buildClientHello(sni("route.example"), extension{kind: 21, data: make([]byte, padding)})
	var cuts []int
	for i := 1; i < records; i++ {
		cuts = append(cuts, i*len(handshake)/records)
	}
	return tlsRecords(handshake, cuts...)
}

func TestClientHelloReplayOwnsPrefixAcrossFragmentationAndEmptyRecords(t *testing.T) {
	handshake := buildClientHello(sni("route.example"), alpnExtension("h2", "http/1.1"))
	for _, cuts := range [][]int{nil, {0, 1, 2, 4, 17, 33, 51}, {1, 2, 3, 4, 5, 6, 7}} {
		wire := tlsRecords(handshake, cuts...)
		wire = append(wire, []byte("unread TLS bytes")...)
		original := bytes.Clone(wire)
		hello, err := inspectClientHello(&shortReader{Reader: bytes.NewReader(wire)})
		if err != nil {
			t.Fatal(err)
		}
		single, err := inspectClientHello(bytes.NewReader(tlsRecords(handshake)))
		if err != nil || single.ID != hello.ID || single.ServerName != hello.ServerName {
			t.Fatal("fragmentation changed the parsed hostname or correlation hint", err)
		}
		other, err := inspectClientHello(bytes.NewReader(replayClientHelloFixture(4, MaxClientHelloBytes)))
		if err != nil || len(other.Prefix) != MaxClientHelloBytes {
			t.Fatal("second inspection failed", err)
		}
		got, err := io.ReadAll(hello.Replay())
		if err != nil || !bytes.Equal(got, original) {
			t.Fatal("replay changed after another inspection", err)
		}
		hello.Prefix[0] ^= 1
		if !bytes.Equal(wire, original) {
			t.Fatal("returned prefix aliases reader-owned input")
		}
	}
}

func TestClientHelloReplayPreservesTrailingBytesWithinFinalRecord(t *testing.T) {
	handshake := buildClientHello(sni("route.example"))
	final := append(bytes.Clone(handshake), []byte("following handshake message")...)
	input := append(tlsRecords(final, 1, 4, 17), []byte("next TLS record")...)
	hello, err := inspectClientHello(bytes.NewReader(input))
	if err != nil {
		t.Fatal(err)
	}
	got, err := io.ReadAll(hello.Replay())
	if err != nil || !bytes.Equal(got, input) {
		t.Fatal("inspection lost bytes following the ClientHello", err)
	}
}

func TestClientHelloReplayExactWireBudget(t *testing.T) {
	for _, records := range []int{4, 8} {
		for _, size := range []int{MaxClientHelloBytes, MaxClientHelloBytes + 1} {
			input := replayClientHelloFixture(records, size)
			if len(input) != size {
				t.Fatal("wire-budget fixture has wrong length")
			}
			hello, err := inspectClientHello(bytes.NewReader(input))
			if size > MaxClientHelloBytes {
				if failure, ok := err.(*ClientHelloError); !ok || failure.Code != ErrorClientHelloTooLarge {
					t.Fatal("oversized replay changed its bounded rejection", err)
				}
			} else if err != nil || !bytes.Equal(hello.Prefix, input) {
				t.Fatal("exact wire budget was rejected or changed", err)
			}
		}
	}
}
