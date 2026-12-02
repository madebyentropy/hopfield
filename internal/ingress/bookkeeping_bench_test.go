package ingress

import (
	"fmt"
	"net"
	"net/netip"
	"sync/atomic"
	"testing"
	"time"

	"github.com/madebyentropy/tnl/internal/naming/opaqueid"
	"github.com/madebyentropy/tnl/internal/policy/ippolicy"
	"github.com/madebyentropy/tnl/internal/security/visitortoken"
	"github.com/madebyentropy/tnl/internal/testutil"
	ingressv1 "github.com/madebyentropy/tnl/pkg/api/control/private/ingress/v1"
	controlv1 "github.com/madebyentropy/tnl/pkg/api/control/public/v1"
	"github.com/madebyentropy/tnl/pkg/protocol/tunnelv1"
)

// exercise real snapshot validation while varying visitors independently of runs.
func benchmarkRouting(b *testing.B, visitors, runs int, policy bool) (*ServiceRouting, ingressv1.IngressLease, ingressv1.IngressServices) {
	b.Helper()
	lease, snapshot := serviceRoutingFixture(b)
	first := snapshot.Runs[0]
	snapshot.Runs = nil
	for i := range runs {
		run := first
		run.ServiceId = publicServiceTestID(b, opaqueid.ServicePrefix)
		run.ServiceRunId = publicServiceTestID(b, opaqueid.ServiceRunPrefix)
		run.Hostname = fmt.Sprintf("service-%d.example", i)
		if policy {
			entry, err := ippolicy.Hash([32]byte{1}, netip.MustParsePrefix("192.0.2.0/24"))
			if err != nil {
				b.Fatal(err)
			}
			run.Ip = &controlv1.VisitorPolicyIP{Key: append([]byte{1}, make([]byte, 31)...), Prefixes: []controlv1.HashedIPPrefix{
				{Family: "ipv4", PrefixLength: entry.Bits, Digest: entry.Digest},
			}}
		}
		authority, key, err := visitortoken.IssueVisitorSourceAuthority([32]byte{1}, tunnelv1.VisitorSourceAuthority{
			ServiceID: run.ServiceId, ServiceRunID: run.ServiceRunId, RunNumber: 1, EndpointRevision: 1,
			IngressID: lease.IngressId, IngressRunID: lease.IngressRunId, IngressLeaseRevision: 1,
			VisitorPolicyRevision: 1, ValidUntil: run.ValidUntil.Unix(),
		}, snapshot.ObservedAt)
		if err != nil {
			b.Fatal(err)
		}
		run.SourceAuthority, err = authority.MarshalBinary()
		if err != nil {
			b.Fatal(err)
		}
		run.SourceKey = key[:]
		snapshot.Runs = append(snapshot.Runs, run)
	}
	routing := NewServiceRouting()
	b.Cleanup(routing.Close)
	if err := routing.apply(time.Now(), lease, snapshot); err != nil {
		b.Fatal(err)
	}
	for i := range visitors {
		run := snapshot.Runs[i%runs]
		route := routing.lookup(run.Hostname, 443, lease, time.Now())[0]
		if _, err := routing.bind(route, netip.MustParseAddr("192.0.2.4"), func() {}); err != nil {
			b.Fatal(err)
		}
	}
	return routing, lease, snapshot
}

func BenchmarkIngressRouting(b *testing.B) {
	testutil.RequireTestTier(b, testutil.TestTierRuntimeLoad)
	for _, visitors := range []int{100, 1000, 10000} {
		for _, runs := range []int{1, 100} {
			for _, policy := range []bool{false, true} {
				name := fmt.Sprintf("visitors=%d/runs=%d/ip=%t", visitors, runs, policy)
				b.Run(name+"/bind", func(b *testing.B) {
					routing, lease, snapshot := benchmarkRouting(b, visitors, runs, policy)
					route := routing.lookup(snapshot.Runs[0].Hostname, 443, lease, time.Now())[0]
					source := netip.MustParseAddr("192.0.2.4")
					b.ResetTimer()
					for b.Loop() {
						release, err := routing.bind(route, source, func() {})
						if err != nil {
							b.Fatal(err)
						}
						release()
					}
				})
				b.Run(name+"/refresh", func(b *testing.B) {
					routing, lease, snapshot := benchmarkRouting(b, visitors, runs, policy)
					b.ResetTimer()
					for b.Loop() {
						snapshot.ObservedAt = time.Now()
						if err := routing.apply(snapshot.ObservedAt, lease, snapshot); err != nil {
							b.Fatal(err)
						}
					}
				})
			}
		}
	}
}

type benchmarkWriteConn struct{ net.Conn }

func (benchmarkWriteConn) Write(p []byte) (int, error) { return len(p), nil }

func BenchmarkIngressAccounting(b *testing.B) {
	testutil.RequireTestTier(b, testutil.TestTierRuntimeLoad)
	for _, runs := range []int{1, 100} {
		for _, size := range []int{256, 32 << 10} {
			for _, direction := range []string{"upload", "download", "both"} {
				b.Run(fmt.Sprintf("runs=%d/bytes=%d/%s", runs, size, direction), func(b *testing.B) {
					a := trafficFixture(b)
					// keep these benchmarks below rate limits, measuring reservation cost.
					a.config.ProcessUpload, a.config.ProcessDownload = 1<<40, 1<<40
					limits := a.config.Default
					limits.UploadBytes, limits.DownloadBytes = 1<<40, 1<<40
					admissions := make([]*visitorAdmission, runs)
					for i := range runs {
						key := trafficKey{service: "service", id: fmt.Sprint(i), run: 1}
						release, reason := a.acquire(key, limits)
						if release == nil {
							b.Fatal(reason)
						}
						b.Cleanup(release.release)
						admissions[i] = &visitorAdmission{server: &Server{traffic: a}, key: key, state: reservedCapacity, metered: true, budget: release}
						admissions[i].meter.Store(release)
					}
					var next atomic.Uint64
					b.SetParallelism(100)
					b.SetBytes(int64(size))
					b.ResetTimer()
					b.RunParallel(func(pb *testing.PB) {
						index := next.Add(1) - 1
						template := admissions[index%uint64(runs)]
						// each worker owns visitor state; only run budgets are shared.
						admission := &visitorAdmission{server: template.server, key: template.key, state: reservedCapacity, metered: true, budget: template.budget}
						admission.meter.Store(template.budget)
						upload := direction == "upload" || direction == "both" && index%2 == 0
						connection := budgetConn{Conn: benchmarkWriteConn{}, reserveWrite: func(size int) (int, error) {
							return admission.reserveHTTPCopy(b.Context(), upload, size)
						}}
						payload := make([]byte, size)
						for pb.Next() {
							if _, err := connection.Write(payload); err != nil {
								b.Error(err)
								return
							}
						}
					})
				})
			}
		}
	}
}
