package ingress

import (
	"net/netip"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/madebyentropy/tnl/internal/policy/ippolicy"
	controlv1 "github.com/madebyentropy/tnl/pkg/api/control/public/v1"
)

func TestVisitorGroupsShareExpiryAndRemoveEmptyHeapEntries(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		lease, snapshot := serviceRoutingFixture(t)
		snapshot.Runs[0].RunHostname = new("run.example")
		snapshot.Runs[0].AliasDnsUntil = new(time.Now().Add(time.Second))
		r := NewServiceRouting()
		defer r.Close()
		if err := r.apply(time.Now(), lease, snapshot); err != nil {
			t.Fatal(err)
		}
		var canonical, alias atomic.Int32
		var releases []func()
		for i := range 1000 {
			host, stops := "route.example", &canonical
			if i%2 == 0 {
				host, stops = "run.example", &alias
			}
			route := r.lookup(host, 443, lease, time.Now())[0]
			release, err := r.bind(route, netip.MustParseAddr("192.0.2.4"), func() { stops.Add(1) })
			if err != nil {
				t.Fatal(err)
			}
			releases = append(releases, release)
		}
		r.mu.Lock()
		groups, entries, visitors := len(r.visitorGroups), len(r.expiries), r.visitorCount
		var aliasGroup *visitorGroup
		for key, group := range r.visitorGroups {
			if key.hostname == "run.example" {
				aliasGroup = group
			}
		}
		r.mu.Unlock()
		if groups != 2 || entries != 2 || visitors != 1000 {
			t.Fatal("visitor count multiplied expiry entries", groups, entries, visitors)
		}
		time.Sleep(time.Second)
		synctest.Wait()
		if alias.Load() != 500 || canonical.Load() != 0 {
			t.Fatal("alias expiry affected canonical visitors", alias.Load(), canonical.Load())
		}
		r.mu.Lock()
		retainedBatch := aliasGroup == nil || aliasGroup.index != -1 || aliasGroup.visitors != nil
		r.mu.Unlock()
		if retainedBatch {
			t.Fatal("a late release handle retained the detached visitor batch")
		}
		for _, release := range releases {
			release()
			release()
		}
		r.mu.Lock()
		defer r.mu.Unlock()
		if len(r.visitorGroups) != 0 || len(r.expiries) != 0 || r.visitorCount != 0 {
			t.Fatal("empty groups or heap entries survived release")
		}
	})
}

func TestVisitorGroupPolicyChangeChecksSourcesAndPreservesReplacement(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		lease, snapshot := serviceRoutingFixture(t)
		r := NewServiceRouting()
		defer r.Close()
		if err := r.apply(time.Now(), lease, snapshot); err != nil {
			t.Fatal(err)
		}
		route := r.lookup("route.example", 443, lease, time.Now())[0]
		var allowed, denied atomic.Int32
		releaseAllowed, err := r.bind(route, netip.MustParseAddr("192.0.2.4"), func() { allowed.Add(1) })
		if err != nil {
			t.Fatal(err)
		}
		defer releaseAllowed()
		releaseDenied, err := r.bind(route, netip.MustParseAddr("198.51.100.4"), func() { denied.Add(1) })
		if err != nil {
			t.Fatal(err)
		}
		defer releaseDenied()
		entry, _ := ippolicy.Hash([32]byte{1}, netip.MustParsePrefix("192.0.2.0/24"))
		snapshot.Runs[0].Ip = &controlv1.VisitorPolicyIP{Key: append([]byte{1}, make([]byte, 31)...),
			Prefixes: []controlv1.HashedIPPrefix{{Family: "ipv4", PrefixLength: entry.Bits, Digest: entry.Digest}}}
		time.Sleep(time.Millisecond)
		snapshot.ObservedAt = time.Now()
		if err := r.apply(time.Now(), lease, snapshot); err != nil {
			t.Fatal(err)
		}
		synctest.Wait()
		if allowed.Load() != 0 || denied.Load() != 1 {
			t.Fatal("changed policy did not check individual sources")
		}
		// detach the old instance before its deadline can be extended. a release
		// captured from that instance must not remove a newly admitted visitor.
		r.mu.Lock()
		r.refreshVisitorsLocked(time.Now().Add(time.Minute), false)
		r.wake()
		r.mu.Unlock()
		replacement, err := r.bind(r.lookup("route.example", 443, lease, time.Now())[0],
			netip.MustParseAddr("192.0.2.4"), func() { allowed.Add(1) })
		if err != nil {
			t.Fatal(err)
		}
		releaseAllowed()
		releaseDenied()
		synctest.Wait()
		if allowed.Load() != 1 {
			t.Fatal("expired instance was renewed or stopped more than once")
		}
		r.mu.Lock()
		count := r.visitorCount
		r.mu.Unlock()
		if count != 1 {
			t.Fatal("late release altered replacement group", count)
		}
		replacement()
	})
}

func TestVisitorGroupConcurrentReleaseExpiryAndClose(t *testing.T) {
	lease, snapshot := serviceRoutingFixture(t)
	r := NewServiceRouting()
	defer r.Close()
	if err := r.apply(time.Now(), lease, snapshot); err != nil {
		t.Fatal(err)
	}
	route := r.lookup("route.example", 443, lease, time.Now())[0]
	var workers sync.WaitGroup
	start := make(chan struct{})
	for range 1000 {
		var stops atomic.Int32
		release, err := r.bind(route, netip.MustParseAddr("192.0.2.4"), func() {
			if stops.Add(1) != 1 {
				t.Error("duplicate stop")
			}
		})
		if err != nil {
			t.Fatal(err)
		}
		workers.Go(func() { <-start; release(); release() })
	}
	workers.Go(func() { <-start; r.Close() })
	close(start)
	workers.Wait()
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.visitorCount != 0 || len(r.visitorGroups) != 0 || len(r.expiries) != 0 {
		t.Fatal("shutdown retained visitors")
	}
}

func TestVisitorHeapReordersRenewedDeadlinesWithoutStaleEntries(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		_, lease, snapshot := runAliasSnapshot(t, 2)
		snapshot.Runs[0].AliasDnsUntil = new(time.Now().Add(4 * time.Second))
		snapshot.Runs[1].AliasDnsUntil = new(time.Now().Add(3 * time.Second))
		r := NewServiceRouting()
		defer r.Close()
		if err := r.apply(time.Now(), lease, snapshot); err != nil {
			t.Fatal(err)
		}
		stops := [2]atomic.Int32{}
		for i := range 2 {
			route := r.lookup(*snapshot.Runs[i].RunHostname, 443, lease, time.Now())[0]
			release, err := r.bind(route, netip.MustParseAddr("192.0.2.4"), func() { stops[i].Add(1) })
			if err != nil {
				t.Fatal(err)
			}
			defer release()
		}
		time.Sleep(time.Millisecond)
		snapshot.ObservedAt = time.Now()
		snapshot.Runs[0].AliasDnsUntil = new(time.Now().Add(time.Second))
		snapshot.Runs[1].AliasDnsUntil = new(time.Now().Add(5 * time.Second))
		if err := r.apply(time.Now(), lease, snapshot); err != nil {
			t.Fatal(err)
		}
		time.Sleep(time.Second)
		synctest.Wait()
		if stops[0].Load() != 1 || stops[1].Load() != 0 {
			t.Fatal("heap did not follow shortened deadline")
		}
		route := r.lookup(*snapshot.Runs[1].RunHostname, 443, lease, time.Now())[0]
		for range 10000 {
			release, err := r.bind(route, netip.MustParseAddr("192.0.2.4"), func() {})
			if err != nil {
				t.Fatal(err)
			}
			release()
		}
		r.mu.Lock()
		entries, groups := len(r.expiries), len(r.visitorGroups)
		r.mu.Unlock()
		if entries != 1 || groups != 1 {
			t.Fatal("churn accumulated stale expiry entries", entries, groups)
		}
		time.Sleep(4 * time.Second)
		synctest.Wait()
		if stops[1].Load() != 1 {
			t.Fatal("extended deadline did not expire")
		}
	})
}
