package reporting

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"testing"
	"time"

	controlstate "github.com/madebyentropy/tnl/internal/control/state"
	"github.com/madebyentropy/tnl/internal/observability/serviceaudit"
)

func TestQueueCollectionKeepsHalfEarlierDeadlineForWriting(t *testing.T) {
	q, err := New(fixtureStore{}, TrialConfig())
	if err != nil {
		t.Fatal(err)
	}
	now := time.Now()
	ctx, cancel := context.WithDeadline(t.Context(), now.Add(40*time.Millisecond))
	defer cancel()
	a := controlstate.ObservationOwner{1}
	first := &request{ctx: t.Context(), publisher: &controlstate.PublisherObservationReport{},
		owners: []controlstate.ObservationOwner{a}, queued: now,
		batch: serviceaudit.Batch{Events: make([]serviceaudit.Observation, 1)}, payload: 100}
	second := *first
	second.ctx = ctx
	q.pending = []*request{first, &second}
	if picked, wake := q.nextLocked(now); len(picked) != 0 || !wake.Equal(now.Add(20*time.Millisecond)) {
		t.Fatal("collection did not preserve the earlier sender's write budget", wake)
	}
	if picked, _ := q.nextLocked(now.Add(20 * time.Millisecond)); !slices.Equal(picked, []*request{first, &second}) {
		t.Fatal("early collection changed publisher arrival order")
	}
}

func TestQueueSchedulerBoundsBatchesAndExcludesEveryIngressOwner(t *testing.T) {
	q, err := New(fixtureStore{}, TrialConfig())
	if err != nil {
		t.Fatal(err)
	}
	now := time.Now().Add(-time.Second)
	a, b, c := controlstate.ObservationOwner{1}, controlstate.ObservationOwner{2}, controlstate.ObservationOwner{3}
	ingress := &request{owners: []controlstate.ObservationOwner{a, b}, queued: now,
		batch: serviceaudit.Batch{Events: make([]serviceaudit.Observation, 1)}, payload: 100}
	publisher := func(owner controlstate.ObservationOwner, count, payload int) *request {
		return &request{publisher: &controlstate.PublisherObservationReport{}, owners: []controlstate.ObservationOwner{owner},
			queued: now, batch: serviceaudit.Batch{Events: make([]serviceaudit.Observation, count)}, payload: payload}
	}
	q.activeOwners[b] = true
	independent := publisher(c, 1, 100)
	q.pending = []*request{ingress, independent}
	if picked, _ := q.nextLocked(time.Now()); !slices.Equal(picked, []*request{independent}) {
		t.Fatal("overlapping ingress ownership blocked an unrelated eligible owner")
	}
	delete(q.activeOwners, b)
	if picked, _ := q.nextLocked(time.Now()); !slices.Equal(picked, []*request{ingress}) {
		t.Fatal("multi-owner ingress did not become eligible")
	}
	for _, tc := range []struct{ events, payload, want int }{
		{1, 100, maximumReportsPerFlush},
		{16, 100, 16},
		{1, serviceaudit.MaxPayloadBytes / 3, 3},
	} {
		q.pending = nil
		for range 20 {
			q.pending = append(q.pending, publisher(a, tc.events, tc.payload))
		}
		original := slices.Clone(q.pending)
		picked, _ := q.nextLocked(time.Now())
		if !slices.Equal(picked, original[:tc.want]) || !slices.Equal(q.pending, original[tc.want:]) {
			t.Fatal("flush exceeded a report/event/byte bound or reordered remaining work", tc, len(picked))
		}
	}
}

func TestQueueGroupingCacheEvictsAndNeverReplacesAuthorization(t *testing.T) {
	lookups := 0
	store := fixtureStore{lookup: func(_ context.Context, _ []string) ([]controlstate.ObservationOwner, error) {
		lookups++
		return []controlstate.ObservationOwner{{1}}, nil
	}}
	q, err := New(store, TrialConfig())
	if err != nil {
		t.Fatal(err)
	}
	for index := range maximumOwnerCacheEntries + 1 {
		if _, err := q.resolveOwners(t.Context(), []string{fmt.Sprintf("service-%d", index)}); err != nil {
			t.Fatal(err)
		}
	}
	if len(q.ownerCache) != maximumOwnerCacheEntries || len(q.cacheKeys) != maximumOwnerCacheEntries {
		t.Fatal("immutable grouping cache grew beyond its reservation")
	}
	if _, err := q.resolveOwners(t.Context(), []string{"service-1"}); err != nil || lookups != maximumOwnerCacheEntries+1 {
		t.Fatal("warm grouping acquired SQL", lookups, err)
	}
	if _, err := q.resolveOwners(t.Context(), []string{"service-0"}); err != nil || lookups != maximumOwnerCacheEntries+2 {
		t.Fatal("grouping cache retained its evicted key", lookups, err)
	}
	if q.Snapshot().ReservedBytes != ownerCacheReservation {
		t.Fatal("grouping cache lost its fixed memory reservation")
	}
}

func TestQueueKnownRejectionSplitsOnlyOnceAndRetainsIndividualResults(t *testing.T) {
	reports := []controlstate.PublisherObservationReport{testReport(t), testReport(t), testReport(t)}
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	reports[1].Context = ctx
	attempts := 0
	q, err := New(fixtureStore{write: func(_ context.Context, batch []controlstate.PublisherObservationReport, _ time.Time) ([]controlstate.ServiceObservationResult, error) {
		attempts++
		if len(batch) > 1 {
			return nil, controlstate.ErrServiceAuditAccess
		}
		if batch[0].ServiceID == reports[0].ServiceID {
			return []controlstate.ServiceObservationResult{{Duplicates: 1}}, nil
		}
		return nil, controlstate.ErrServiceAccess
	}}, TrialConfig())
	if err != nil {
		t.Fatal(err)
	}
	requests := make([]*request, len(reports))
	for i := range reports {
		requests[i] = &request{publisher: &reports[i], ctx: reports[i].Context}
	}
	replies := q.write(requests)
	if attempts != 3 || replies[0].err != nil || replies[0].result.Duplicates != 1 ||
		!errors.Is(replies[1].err, context.Canceled) || !errors.Is(replies[2].err, controlstate.ErrServiceAccess) ||
		replies[1].result != (controlstate.ServiceObservationResult{}) || replies[2].result != (controlstate.ServiceObservationResult{}) {
		t.Fatal("split retried a canceled sender, lost results, or recursively retried", attempts, replies)
	}
	if snapshot := q.Snapshot(); snapshot.Splits != 1 || snapshot.Attempts != 3 {
		t.Fatal("bounded split attempts disappeared from passive metrics", snapshot)
	}
}
