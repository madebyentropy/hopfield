package relay

import (
	"fmt"
	"net"
	"sync/atomic"
	"testing"

	"github.com/madebyentropy/tnl/internal/testutil"
)

// this measures tracking and release, not socket I/O or forwarding throughput.
type benchmarkLifetimeConn struct{ net.Conn }

func (*benchmarkLifetimeConn) Close() error { return nil }

func BenchmarkRelayStreamLifetime(b *testing.B) {
	testutil.RequireTestTier(b, testutil.TestTierRuntimeLoad)
	for _, lifetimes := range []int{1, 64} {
		b.Run(fmt.Sprintf("publisher_connections=%d", lifetimes), func(b *testing.B) {
			owners := make([]*streamLifetime, lifetimes)
			for i := range owners {
				owners[i] = newStreamLifetime(nil)
			}
			var workers atomic.Uint64
			base := &benchmarkLifetimeConn{}
			b.ReportAllocs()
			b.ResetTimer()
			b.RunParallel(func(pb *testing.PB) {
				owner := owners[(workers.Add(1)-1)%uint64(len(owners))]
				for pb.Next() {
					if err := owner.beginOpen(); err != nil {
						b.Error(err)
						return
					}
					tracked, err := owner.finishOpen(base, nil)
					if err != nil {
						b.Error(err)
						return
					}
					if err := tracked.Close(); err != nil {
						b.Error(err)
						return
					}
				}
			})
			b.StopTimer()
			for _, owner := range owners {
				if owner.opening != 0 || len(owner.streams) != 0 {
					b.Fatal("tracking benchmark retained a stream reservation")
				}
			}
		})
	}
}
