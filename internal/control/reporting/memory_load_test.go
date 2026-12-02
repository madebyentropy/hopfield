package reporting

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"runtime"
	"sync"
	"testing"
	"time"

	controlstate "github.com/madebyentropy/tnl/internal/control/state"
	"github.com/madebyentropy/tnl/internal/observability"
	"github.com/madebyentropy/tnl/internal/observability/serviceaudit"
	"github.com/madebyentropy/tnl/internal/testutil"
)

func TestLoadReportingRetainedMemory(t *testing.T) {
	testutil.RequireTestTier(t, testutil.TestTierDatabaseLoad)
	for _, events := range []int{1, 16, 256} {
		t.Run(fmt.Sprintf("events=%d", events), func(t *testing.T) {
			lookupGate, writeGate, cleanupGate := make(chan struct{}), make(chan struct{}), make(chan struct{})
			var lookupOnce, writeOnce, cleanupOnce sync.Once
			releaseLookup := func() { lookupOnce.Do(func() { close(lookupGate) }) }
			releaseWrite := func() { writeOnce.Do(func() { close(writeGate) }) }
			releaseCleanup := func() { cleanupOnce.Do(func() { close(cleanupGate) }) }
			q := runQueue(t, fixtureStore{
				lookup: func(ctx context.Context, _ []string) ([]controlstate.ObservationOwner, error) {
					select {
					case <-lookupGate:
						return []controlstate.ObservationOwner{{1}}, nil
					case <-ctx.Done():
						return nil, context.Cause(ctx)
					}
				},
				write: func(ctx context.Context, reports []controlstate.PublisherObservationReport, _ time.Time) ([]controlstate.ServiceObservationResult, error) {
					select {
					case <-writeGate:
					case <-ctx.Done():
					}
					<-cleanupGate
					return nil, &controlstate.RollbackFailure{OperationErr: context.Canceled, RollbackErr: errors.New("diagnostic cleanup failure")}
				},
			}, TrialConfig())
			t.Cleanup(releaseLookup)
			t.Cleanup(releaseWrite)
			t.Cleanup(releaseCleanup)
			seed := testReport(t)
			seed.Batch.Events = make([]serviceaudit.Observation, events)
			event := testReport(t).Batch.Events[0]
			event.ServiceID, event.RunID = seed.ServiceID, seed.RunID
			for i := range seed.Batch.Events {
				event.EventID = serviceaudit.NewID()
				seed.Batch.Events[i] = event
			}
			encoded, err := json.Marshal(seed.Batch)
			if err != nil {
				t.Fatal(err)
			}
			var base runtime.MemStats
			runtime.GC()
			runtime.GC()
			runtime.ReadMemStats(&base)
			snapshot := func(stage string) {
				runtime.GC()
				runtime.GC()
				var current runtime.MemStats
				runtime.ReadMemStats(&current)
				t.Logf("events=%d reports=6 stage=%s heap_delta=%d total_alloc_delta=%d reserved=%d",
					events, stage, int64(current.HeapAlloc)-int64(base.HeapAlloc), current.TotalAlloc-base.TotalAlloc, q.Snapshot().ReservedBytes)
			}
			reports := make([]controlstate.PublisherObservationReport, 6)
			for i := range reports {
				reports[i] = seed
				reports[i].Batch = serviceaudit.Batch{}
				if err := json.NewDecoder(bytes.NewReader(encoded)).Decode(&reports[i].Batch); err != nil {
					t.Fatal(err)
				}
			}
			snapshot("decoded")
			ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
			defer cancel()
			done := make(chan error, len(reports))
			for _, report := range reports {
				report.Context = ctx
				go func() { _, err := submitReport(q, report); done <- err }()
			}
			awaitQueue(t, q, func(s observability.ControlReportingSnapshot) bool { return s.Resolving == len(reports) })
			snapshot("resolving")
			releaseLookup()
			awaitQueue(t, q, func(s observability.ControlReportingSnapshot) bool { return s.Active == 1 && s.Resolving == 0 })
			snapshot("pending_and_active")
			cancel()
			awaitQueue(t, q, func(s observability.ControlReportingSnapshot) bool { return s.Pending == 0 && s.Active == 1 })
			snapshot("canceled_cleanup_blocked")
			releaseCleanup()
			releaseWrite()
			for range reports {
				if err := <-done; err == nil {
					t.Fatal("diagnostic cancellation was acknowledged")
				}
			}
			snapshot("joined")
			t.Logf("events=%d payload=%d decoded_capacity=%d diagnosis=%+v", events, len(encoded), cap(reports[0].Batch.Events), q.AdmissionDiagnosis())
			runtime.KeepAlive(reports)
			runtime.KeepAlive(encoded)
			runtime.KeepAlive(seed)
			runtime.KeepAlive(event)
		})
	}
}
