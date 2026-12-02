package reporting

import (
	"context"
	"fmt"
	"sync"
	"testing"
	"time"

	controlstate "github.com/madebyentropy/tnl/internal/control/state"
	"github.com/madebyentropy/tnl/internal/observability"
	"github.com/madebyentropy/tnl/internal/observability/serviceaudit"
)

func TestQueueTwoWritersNeverOverlapAnOwnerAndBypassItsBacklog(t *testing.T) {
	a, b, c := testReport(t), testReport(t), testReport(t)
	for _, r := range []*controlstate.PublisherObservationReport{&a, &b, &c} {
		original := r.Batch.Events[0]
		r.Batch.Events = make([]serviceaudit.Observation, serviceaudit.MaxBatch)
		for i := range r.Batch.Events {
			r.Batch.Events[i] = original
		}
	}
	entered := make(chan string, 4)
	release := make(chan struct{})
	var once sync.Once
	unblock := func() { once.Do(func() { close(release) }) }
	var mu sync.Mutex
	active := make(map[string]bool)
	q := runQueue(t, fixtureStore{write: func(ctx context.Context, reports []controlstate.PublisherObservationReport, _ time.Time) ([]controlstate.ServiceObservationResult, error) {
		service := reports[0].ServiceID
		mu.Lock()
		if active[service] || len(active) == 2 {
			mu.Unlock()
			return nil, fmt.Errorf("writer or owner concurrency exceeded")
		}
		active[service] = true
		mu.Unlock()
		defer func() { mu.Lock(); delete(active, service); mu.Unlock() }()
		entered <- service
		select {
		case <-release:
			return []controlstate.ServiceObservationResult{{Accepted: serviceaudit.MaxBatch}}, nil
		case <-ctx.Done():
			return nil, context.Cause(ctx)
		}
	}}, TrialConfig())
	var calls sync.WaitGroup
	done := make(chan error, 4)
	t.Cleanup(func() { unblock(); calls.Wait() })
	submit := func(r controlstate.PublisherObservationReport) {
		calls.Go(func() { _, err := submitReport(q, r); done <- err })
	}
	await := func() string {
		t.Helper()
		select {
		case service := <-entered:
			return service
		case <-time.After(5 * time.Second):
			t.Fatal("independent report did not reach an eligible writer")
			return ""
		}
	}
	submit(a)
	if await() != a.ServiceID {
		t.Fatal("first owner did not enter")
	}
	submit(a)
	submit(b)
	submit(c)
	if next := await(); next == a.ServiceID {
		t.Fatal("active owner took the second writer")
	}
	awaitQueue(t, q, func(s observability.ControlReportingSnapshot) bool {
		return s.Active == 2 && s.Pending == 2 && s.Outstanding == 4
	})
	select {
	case service := <-entered:
		t.Fatal("queue dispatched a third writer", service)
	default:
	}
	unblock()
	for range 4 {
		if err := <-done; err != nil {
			t.Fatal(err)
		}
	}
}
