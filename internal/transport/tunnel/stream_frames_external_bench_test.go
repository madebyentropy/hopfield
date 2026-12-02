package tunnel_test

import (
	"testing"

	"github.com/madebyentropy/tnl/internal/testutil"
	"github.com/madebyentropy/tnl/internal/transport/tunnel"
)

func BenchmarkTunnelReturnFrames(b *testing.B) {
	testutil.RequireTestTier(b, testutil.TestTierRuntimeLoad)
	tunnel.RunReturnFramingBenchmark(b)
}
