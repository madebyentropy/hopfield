package ingress

import (
	"container/heap"
	"net/netip"
	"sync"
	"time"

	"github.com/madebyentropy/tnl/internal/policy/ippolicy"
)

type visitorGroupKey struct {
	service, run, hostname string
	number, endpoint       int64
}

type routedVisitor struct {
	source netip.Addr
	stop   func()
}

type visitorStops map[*routedVisitor]struct{}

type visitorGroup struct {
	key      visitorGroupKey
	until    time.Time
	ip       *ippolicy.Policy
	visitors visitorStops
	index    int // -1 after detachment; release must not touch transferred visitors.
}

type visitorExpiryHeap []*visitorGroup

func (h visitorExpiryHeap) Len() int           { return len(h) }
func (h visitorExpiryHeap) Less(i, j int) bool { return h[i].until.Before(h[j].until) }
func (h visitorExpiryHeap) Swap(i, j int) {
	h[i], h[j] = h[j], h[i]
	h[i].index, h[j].index = i, j
}
func (h *visitorExpiryHeap) Push(value any) {
	group := value.(*visitorGroup)
	group.index = len(*h)
	*h = append(*h, group)
}
func (h *visitorExpiryHeap) Pop() any {
	old := *h
	group := old[len(old)-1]
	old[len(old)-1] = nil
	*h = old[:len(old)-1]
	group.index = -1
	return group
}

func (r *ServiceRouting) bind(route *serviceRoute, source netip.Addr, stop func()) (func(), error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	now := time.Now()
	current := r.runs[route.run.ServiceRunId]
	if r.closed || current == nil || current.run.ServiceId != route.run.ServiceId || current.run.RunNumber != route.run.RunNumber ||
		current.run.EndpointRevision != route.run.EndpointRevision || stop == nil ||
		!current.servesHostname(route.selectedHostname) ||
		!route.hostnameUntil(route.selectedHostname).After(now) || !current.hostnameUntil(route.selectedHostname).After(now) ||
		current.ip != nil && !current.ip.Allows(source) {
		return nil, ErrServiceAdmission
	}
	key := visitorGroupKey{service: route.run.ServiceId, run: route.run.ServiceRunId, number: route.run.RunNumber,
		endpoint: route.run.EndpointRevision, hostname: route.selectedHostname}
	group := r.visitorGroups[key]
	if group == nil {
		group = &visitorGroup{key: key, until: current.hostnameUntil(key.hostname), ip: current.ip, visitors: make(visitorStops)}
		r.visitorGroups[key] = group
		heap.Push(&r.expiries, group)
		if group.index == 0 {
			r.wake()
		}
	}
	visitor := &routedVisitor{source: source, stop: stop}
	group.visitors[visitor] = struct{}{}
	r.visitorCount++
	return sync.OnceFunc(func() {
		r.mu.Lock()
		defer r.mu.Unlock()
		if group.index < 0 {
			return
		}
		if _, present := group.visitors[visitor]; !present {
			return
		}
		delete(group.visitors, visitor)
		r.visitorCount--
		if len(group.visitors) == 0 {
			first := group.index == 0
			heap.Remove(&r.expiries, group.index)
			delete(r.visitorGroups, key)
			if first {
				r.wake()
			}
		}
	}), nil
}

// detach transfers the map to the sole stop worker without walking its visitors.
// callers remove or rebuild the heap separately while holding r.mu.
func (r *ServiceRouting) detachVisitorsLocked(group *visitorGroup) {
	delete(r.visitorGroups, group.key)
	group.index = -1
	r.visitorCount -= len(group.visitors)
	r.stopping = append(r.stopping, group.visitors)
	// late release closures may retain this group, but must not retain every
	// other visitor from its detached batch.
	group.visitors = nil
}

// ordinary renewal touches groups, not visitors. only a changed policy requires
// individual source checks. compare the old deadline before applying an extension.
func (r *ServiceRouting) refreshVisitorsLocked(now time.Time, replacedLease bool) {
	clear(r.expiries)
	r.expiries = r.expiries[:0]
	for key, group := range r.visitorGroups {
		current := r.runs[key.run]
		if replacedLease || !group.until.After(now) || current == nil ||
			current.run.ServiceId != key.service || current.run.RunNumber != key.number ||
			current.run.EndpointRevision != key.endpoint || !current.servesHostname(key.hostname) ||
			!current.hostnameUntil(key.hostname).After(now) {
			r.detachVisitorsLocked(group)
			continue
		}
		if !group.ip.Equal(current.ip) && current.ip != nil {
			var denied visitorStops
			for visitor := range group.visitors {
				if !current.ip.Allows(visitor.source) {
					if denied == nil {
						denied = make(visitorStops)
					}
					delete(group.visitors, visitor)
					denied[visitor] = struct{}{}
					r.visitorCount--
				}
			}
			if len(denied) != 0 {
				r.stopping = append(r.stopping, denied)
			}
		}
		if len(group.visitors) == 0 {
			delete(r.visitorGroups, key)
			group.index = -1
			continue
		}
		group.until, group.ip = current.hostnameUntil(key.hostname), current.ip
		group.index = len(r.expiries)
		r.expiries = append(r.expiries, group)
	}
	heap.Init(&r.expiries)
}

// one worker owns expiry and connection stops. Close wakes and joins it; no
// timer callback or stop can outlive the routing owner.
func (r *ServiceRouting) expireVisitors() {
	defer close(r.done)
	timer := time.NewTimer(0)
	defer timer.Stop()
	for {
		r.mu.Lock()
		now := time.Now()
		closed := r.closed
		for len(r.expiries) != 0 && (closed || !r.expiries[0].until.After(now)) {
			r.detachVisitorsLocked(heap.Pop(&r.expiries).(*visitorGroup))
		}
		stopped := r.stopping
		r.stopping = nil
		var next time.Time
		if len(r.expiries) != 0 {
			next = r.expiries[0].until
		}
		r.mu.Unlock()
		for _, visitors := range stopped {
			for visitor := range visitors {
				visitor.stop()
			}
		}
		if closed {
			return
		}
		var expiry <-chan time.Time
		if !next.IsZero() {
			timer.Reset(time.Until(next))
			expiry = timer.C
		}
		select {
		case <-r.changed:
			timer.Stop()
		case <-expiry:
		}
	}
}
