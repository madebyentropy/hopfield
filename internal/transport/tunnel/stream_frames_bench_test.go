package tunnel

import (
	"bytes"
	"fmt"
	"io"
	"testing"

	"github.com/madebyentropy/tnl/internal/testutil"
	"github.com/madebyentropy/tnl/internal/transport/muxsession"
	"github.com/madebyentropy/tnl/pkg/protocol/tunnelv1"
)

// this excludes sockets, transport allocation, TLS and application work. each
// operation creates one visitor's framing owner; workers have separate streams.
type benchmarkReturnStream struct {
	muxsession.Stream
	reader bytes.Reader
	writes int
}

func (s *benchmarkReturnStream) Read(p []byte) (int, error) { return s.reader.Read(p) }
func (s *benchmarkReturnStream) Write(p []byte) (int, error) {
	s.writes++
	return len(p), nil
}
func (*benchmarkReturnStream) CloseWrite() error { return nil }

func BenchmarkTunnelReturnFrames(b *testing.B) {
	testutil.RequireTestTier(b, testutil.TestTierRuntimeLoad)
	for _, size := range []int{5, 256, 16 << 10, 32 << 10, tunnelv1.MaxStreamDataBytes} {
		for _, frames := range []int{1, 32} {
			data := bytes.Repeat([]byte{0x80}, size)
			var wire bytes.Buffer
			if err := tunnelv1.WriteReturnFrame(&wire, tunnelv1.ReturnFrame{Kind: tunnelv1.ReturnAccepted}); err != nil {
				b.Fatal(err)
			}
			for range frames {
				if err := tunnelv1.WriteReturnFrame(&wire, tunnelv1.ReturnFrame{Kind: tunnelv1.ReturnData, Data: data}); err != nil {
					b.Fatal(err)
				}
			}
			if err := tunnelv1.WriteReturnFrame(&wire, tunnelv1.ReturnFrame{Kind: tunnelv1.ReturnEnded}); err != nil {
				b.Fatal(err)
			}
			for _, direction := range []string{"read", "write"} {
				b.Run(fmt.Sprintf("%s/bytes=%d/frames=%d", direction, size, frames), func(b *testing.B) {
					b.ReportAllocs()
					b.SetBytes(int64(size * frames))
					b.RunParallel(func(pb *testing.PB) {
						underlying := &benchmarkReturnStream{}
						output := make([]byte, size)
						for pb.Next() {
							if direction == "write" {
								underlying.writes = 0
								stream := &replyStream{Stream: underlying, accepted: true}
								for range frames {
									if n, err := stream.Write(data); err != nil || n != size {
										b.Errorf("write: bytes=%d err=%v", n, err)
										return
									}
								}
								if err := stream.CloseWrite(); err != nil || underlying.writes != frames+2 {
									b.Errorf("end: writes=%d err=%v", underlying.writes, err)
									return
								}
								continue
							}
							underlying.reader.Reset(wire.Bytes())
							stream := &returnStream{Stream: underlying}
							if err := stream.accept(); err != nil {
								b.Error(err)
								return
							}
							for range frames {
								if _, err := io.ReadFull(stream, output); err != nil || !bytes.Equal(output, data) {
									b.Errorf("read: %v", err)
									return
								}
							}
							if n, err := stream.Read(output); n != 0 || err != io.EOF {
								b.Errorf("end: bytes=%d err=%v", n, err)
								return
							}
						}
					})
				})
			}
		}
	}
}
