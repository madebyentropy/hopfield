package ingress

import (
	"fmt"
	"net/netip"
	"sync"
	"testing"
	"time"

	"github.com/madebyentropy/tnl/internal/policy/ippolicy"
	"github.com/madebyentropy/tnl/internal/security/visitortoken"
	"github.com/madebyentropy/tnl/internal/testutil"
	ingressv1 "github.com/madebyentropy/tnl/pkg/api/control/private/ingress/v1"
	controlv1 "github.com/madebyentropy/tnl/pkg/api/control/public/v1"
)

func BenchmarkIngressPolicyChange(b *testing.B) {
	testutil.RequireTestTier(b, testutil.TestTierRuntimeLoad)
	entry, err := ippolicy.Hash([32]byte{1}, netip.MustParsePrefix("192.0.2.0/25"))
	if err != nil {
		b.Fatal(err)
	}
	for _, visitors := range []int{100, 1000, 10000} {
		for _, runs := range []int{1, 100} {
			b.Run(fmt.Sprintf("visitors=%d/runs=%d", visitors, runs), func(b *testing.B) {
				routing, lease, snapshot := benchmarkRouting(b, visitors, runs, true)
				first := snapshot.Runs[0].Ip.Prefixes[0]
				second := controlv1.HashedIPPrefix{Family: "ipv4", PrefixLength: entry.Bits, Digest: entry.Digest}
				b.ResetTimer()
				for b.Loop() {
					first, second = second, first
					snapshot.Runs[0].Ip.Prefixes = []controlv1.HashedIPPrefix{first}
					snapshot.ObservedAt = time.Now()
					if err := routing.apply(snapshot.ObservedAt, lease, snapshot); err != nil {
						b.Fatal(err)
					}
				}
			})
		}
	}
}

// separate setup from the timed full-snapshot withdrawal and joined stops.
func BenchmarkIngressWithdrawal(b *testing.B) {
	testutil.RequireTestTier(b, testutil.TestTierRuntimeLoad)
	for _, visitors := range []int{100, 1000, 10000} {
		b.Run(fmt.Sprintf("visitors=%d", visitors), func(b *testing.B) {
			lease, snapshot := serviceRoutingFixture(b)
			lease.ServingUntil = time.Now().Add(time.Hour)
			routing := NewServiceRouting()
			defer routing.Close()
			route := &serviceRoute{run: snapshot.Runs[0], selectedHostname: "route.example", until: lease.ServingUntil}
			source := netip.MustParseAddr("192.0.2.4")
			for range b.N {
				b.StopTimer()
				routing.mu.Lock()
				routing.runs[route.run.ServiceRunId] = route
				routing.mu.Unlock()
				var stopped sync.WaitGroup
				stopped.Add(visitors)
				for range visitors {
					if _, err := routing.bind(route, source, stopped.Done); err != nil {
						b.Fatal(err)
					}
				}
				now := time.Now()
				empty := ingressv1.IngressServices{ObservedAt: now, ValidUntil: now.Add(visitortoken.PolicyLifetime)}
				b.StartTimer()
				if err := routing.apply(now, lease, empty); err != nil {
					b.Fatal(err)
				}
				stopped.Wait()
			}
		})
	}
}
