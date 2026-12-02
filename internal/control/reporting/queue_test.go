package reporting

import (
	"context"
	"crypto/sha256"
	"errors"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	controlstate "github.com/madebyentropy/tnl/internal/control/state"
	"github.com/madebyentropy/tnl/internal/naming/opaqueid"
	"github.com/madebyentropy/tnl/internal/observability"
	"github.com/madebyentropy/tnl/internal/observability/serviceaudit"
	"github.com/madebyentropy/tnl/internal/security/credentials"
)

type fixtureStore struct {
	lookup func(context.Context, []string) ([]controlstate.ObservationOwner, error)
	write  func(context.Context, []controlstate.PublisherObservationReport, time.Time) ([]controlstate.ServiceObservationResult, error)
}

func (s fixtureStore) ServiceObservationOwners(ctx context.Context, services []string) ([]controlstate.ObservationOwner, error) {
	if s.lookup != nil {
		return s.lookup(ctx, services)
	}
	return []controlstate.ObservationOwner{sha256.Sum256([]byte(services[0]))}, nil
}
func (s fixtureStore) IngestServiceRunObservationReports(ctx context.Context, reports []controlstate.PublisherObservationReport, now time.Time) ([]controlstate.ServiceObservationResult, error) {
	return s.write(ctx, reports, now)
}
func (fixtureStore) IngestIngressObservationReport(context.Context, controlstate.IngressLeaseIdentity, serviceaudit.Batch, time.Time, time.Time) (controlstate.ServiceObservationResult, error) {
	return controlstate.ServiceObservationResult{}, errors.New("unexpected ingress write")
}

func testReport(t *testing.T) controlstate.PublisherObservationReport {
	t.Helper()
	id := func(prefix string) string {
		value, err := opaqueid.New(prefix)
		if err != nil {
			t.Fatal(err)
		}
		return value
	}
	token, _, err := credentials.NewServiceRunToken()
	if err != nil {
		t.Fatal(err)
	}
	now := time.Now().UTC()
	service, run := id(opaqueid.ServicePrefix), id(opaqueid.ServiceRunPrefix)
	return controlstate.PublisherObservationReport{
		Context: t.Context(), ServiceID: service, RunID: run, Token: token.String(), RunNumber: 1, ReceivedAt: now,
		Batch: serviceaudit.Batch{Events: []serviceaudit.Observation{{
			EventID: serviceaudit.NewID(), ServiceID: service, ServiceKind: "service", RunID: run, RunNumber: 1,
			VisitorConnectionID: id(opaqueid.VisitorConnectionPrefix), SourceIP: "192.0.2.1",
			EventType: "http.decision", Outcome: "allowed", OccurredAt: now,
		}}},
	}
}

func submitReport(q *Queue, r controlstate.PublisherObservationReport) (controlstate.ServiceObservationResult, error) {
	return q.IngestServiceRunObservations(r.Context, r.ServiceID, r.RunID, r.Token, r.RunNumber, r.Batch, r.ReceivedAt)
}

func awaitQueue(t *testing.T, q *Queue, ready func(observability.ControlReportingSnapshot) bool) {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	tick := time.NewTicker(time.Millisecond)
	defer tick.Stop()
	for !ready(q.Snapshot()) {
		select {
		case <-tick.C:
		case <-ctx.Done():
			t.Fatal("queue did not reach the observed state", q.Snapshot())
		}
	}
}

func runQueue(t *testing.T, store Store, cfg Config) *Queue {
	t.Helper()
	q, err := New(store, cfg)
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(t.Context())
	done := make(chan error, 1)
	go func() { done <- q.Run(ctx) }()
	t.Cleanup(func() {
		cleanup, stop := context.WithTimeout(context.WithoutCancel(t.Context()), 5*time.Second)
		defer stop()
		if err := q.Close(cleanup); err != nil {
			t.Error("drain reporting fixture", err)
		}
		cancel()
		if err := <-done; err != nil {
			t.Error("join reporting fixture", err)
		}
	})
	awaitQueue(t, q, func(s observability.ControlReportingSnapshot) bool { return s.Accepting })
	return q
}

func TestQueueBatchesOnlyAfterCommitAndRetainsActiveBudget(t *testing.T) {
	entered := make(chan []controlstate.PublisherObservationReport, 1)
	release := make(chan struct{})
	var releaseOnce sync.Once
	unblock := func() { releaseOnce.Do(func() { close(release) }) }
	q := runQueue(t, fixtureStore{write: func(ctx context.Context, reports []controlstate.PublisherObservationReport, now time.Time) ([]controlstate.ServiceObservationResult, error) {
		entered <- reports
		select {
		case <-release:
		case <-ctx.Done():
			return nil, context.Cause(ctx)
		}
		results := make([]controlstate.ServiceObservationResult, len(reports))
		for i := range results {
			results[i].Accepted = len(reports[i].Batch.Events)
		}
		return results, nil
	}}, TrialConfig())
	base := testReport(t)
	done := make(chan error, maximumReportsPerFlush)
	var calls sync.WaitGroup
	t.Cleanup(func() { unblock(); calls.Wait() })
	for range maximumReportsPerFlush {
		calls.Go(func() {
			result, err := submitReport(q, base)
			if err == nil && result.Accepted != 1 {
				err = errors.New("lost committed count")
			}
			done <- err
		})
	}
	var reports []controlstate.PublisherObservationReport
	select {
	case reports = <-entered:
	case <-time.After(5 * time.Second):
		t.Fatal("full batch did not reach the writer")
	}
	if len(reports) != maximumReportsPerFlush || reports[0].ReceivedAt != base.ReceivedAt {
		t.Fatal("flush did not combine reports or retained the wrong receipt time")
	}
	snapshot := q.Snapshot()
	if snapshot.Outstanding != maximumReportsPerFlush || snapshot.ReservedBytes == 0 || snapshot.Active != 1 {
		t.Fatal("active writes escaped the queue budget", snapshot)
	}
	select {
	case err := <-done:
		t.Fatal("report acknowledged before durable write completion", err)
	default:
	}
	unblock()
	for range maximumReportsPerFlush {
		if err := <-done; err != nil {
			t.Fatal(err)
		}
	}
	awaitQueue(t, q, func(s observability.ControlReportingSnapshot) bool { return s.Outstanding == 0 })
}

func TestQueueSchedulingUsesOldestReceiptAndBypassesBusyOwners(t *testing.T) {
	q, err := New(fixtureStore{}, TrialConfig())
	if err != nil {
		t.Fatal(err)
	}
	now := time.Now()
	a, b := controlstate.ObservationOwner{1}, controlstate.ObservationOwner{2}
	one := &request{publisher: &controlstate.PublisherObservationReport{}, owners: []controlstate.ObservationOwner{a},
		queued: now, batch: serviceaudit.Batch{Events: make([]serviceaudit.Observation, 1)}, payload: 100}
	two := &request{publisher: &controlstate.PublisherObservationReport{}, owners: []controlstate.ObservationOwner{b},
		queued: now, batch: one.batch, payload: 100}
	q.pending = []*request{one, two}
	if picked, wake := q.nextLocked(now); len(picked) != 0 || !wake.Equal(now.Add(q.cfg.FlushInterval)) {
		t.Fatal("queue extended its oldest flush interval or wrote early")
	}
	q.activeOwners[a] = true
	if picked, _ := q.nextLocked(now.Add(q.cfg.FlushInterval)); len(picked) != 1 || picked[0] != two {
		t.Fatal("one active owner excluded unrelated reports")
	}
}

func TestQueueNeverSplitsUncertainCommitsOrCleanupFailures(t *testing.T) {
	cause := errors.New("independent failure")
	for _, err := range []error{&controlstate.PublisherObservationCommitError{}, &controlstate.RollbackFailure{
		OperationErr: controlstate.ErrServiceAuditAccess, RollbackErr: cause,
	}, errors.Join(context.Canceled, cause), errors.Join(controlstate.ErrServiceAuditAccess, cause)} {
		attempts := 0
		q, failure := New(fixtureStore{write: func(context.Context, []controlstate.PublisherObservationReport, time.Time) ([]controlstate.ServiceObservationResult, error) {
			attempts++
			return nil, err
		}}, TrialConfig())
		if failure != nil {
			t.Fatal(failure)
		}
		report := testReport(t)
		replies := q.write([]*request{{publisher: &report, ctx: report.Context}, {publisher: &report, ctx: report.Context}})
		if attempts != 1 || len(replies) != 2 || !errors.Is(replies[0].err, err) || !errors.Is(replies[1].err, err) {
			t.Fatal("queue retried uncertain/cleanup failure or lost its cause", attempts)
		}
	}
}

func TestQueueBoundsResolvingWorkBeforeOwnerSQL(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	entered := make(chan struct{}, 2)
	var lookups atomic.Int32
	q, err := New(fixtureStore{lookup: func(ctx context.Context, _ []string) ([]controlstate.ObservationOwner, error) {
		lookups.Add(1)
		entered <- struct{}{}
		<-ctx.Done()
		return nil, context.Cause(ctx)
	}}, TrialConfig())
	if err != nil {
		t.Fatal(err)
	}
	q.cfg.Requests, q.running = 2, true
	var calls sync.WaitGroup
	t.Cleanup(func() { cancel(); calls.Wait(); q.cancel(context.Canceled) })
	for range 2 {
		report := testReport(t)
		report.Context = ctx
		calls.Go(func() { _, _ = submitReport(q, report) })
	}
	for range 2 {
		select {
		case <-entered:
		case <-time.After(5 * time.Second):
			t.Fatal("reserved lookup did not start")
		}
	}
	if snapshot := q.Snapshot(); snapshot.Outstanding != 2 || snapshot.Resolving != 2 || snapshot.ReservedBytes <= ownerCacheReservation {
		t.Fatal("owner resolution escaped memory/request accounting", snapshot)
	}
	if _, err := submitReport(q, testReport(t)); !errors.Is(err, ErrFull) || lookups.Load() != 2 {
		t.Fatal("full reporting admission acquired another owner lookup", err, lookups.Load())
	}
	cancel()
	calls.Wait()
	if snapshot := q.Snapshot(); snapshot.Outstanding != 0 || snapshot.ReservedBytes != ownerCacheReservation {
		t.Fatal("canceled resolution retained a request reservation", snapshot)
	}
}

func TestQueueOwnerQuotaLeavesRoomForUnrelatedWorkAndCachesOnlyGrouping(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	q, err := New(fixtureStore{}, TrialConfig())
	if err != nil {
		t.Fatal(err)
	}
	q.cfg.Requests, q.running = 4, true
	var calls sync.WaitGroup
	t.Cleanup(func() { cancel(); calls.Wait(); q.cancel(context.Canceled) })
	submit := func(report controlstate.PublisherObservationReport) {
		report.Context = ctx
		calls.Go(func() { _, _ = submitReport(q, report) })
	}
	a, b := testReport(t), testReport(t)
	submit(a)
	submit(a)
	awaitQueue(t, q, func(s observability.ControlReportingSnapshot) bool { return s.Pending == 2 })
	if _, err := submitReport(q, a); !errors.Is(err, ErrFull) {
		t.Fatal("one saved owner filled the process queue", err)
	}
	submit(b)
	submit(b)
	awaitQueue(t, q, func(s observability.ControlReportingSnapshot) bool { return s.Pending == 4 })
	if snapshot := q.Snapshot(); snapshot.OwnerCacheHits == 0 || snapshot.Attempts != 0 {
		t.Fatal("grouping cache authorized or wrote queued reports", snapshot)
	}
	cancel()
	calls.Wait()
}

func TestQueueCancellationJoinsActiveCleanupAndRetainsIndependentFailures(t *testing.T) {
	entered, canceled, release := make(chan struct{}), make(chan struct{}), make(chan struct{})
	var once sync.Once
	unblock := func() { once.Do(func() { close(release) }) }
	cause := errors.New("independent rollback failure")
	q := runQueue(t, fixtureStore{write: func(_ context.Context, reports []controlstate.PublisherObservationReport, _ time.Time) ([]controlstate.ServiceObservationResult, error) {
		close(entered)
		<-reports[0].Context.Done()
		close(canceled)
		<-release
		return nil, errors.Join(context.Canceled, cause)
	}}, TrialConfig())
	report := testReport(t)
	ctx, cancel := context.WithCancel(t.Context())
	report.Context = ctx
	done := make(chan error, 1)
	t.Cleanup(func() { cancel(); unblock(); <-done })
	go func() { _, err := submitReport(q, report); done <- err }()
	select {
	case <-entered:
	case <-time.After(5 * time.Second):
		t.Fatal("report writer did not start")
	}
	before := q.Snapshot()
	cancel()
	<-canceled
	if after := q.Snapshot(); after.ReservedBytes != before.ReservedBytes || after.Outstanding != 1 {
		t.Fatal("active cancellation released memory before cleanup", after)
	}
	select {
	case err := <-done:
		done <- err
		t.Fatal("active report returned before independent cleanup", err)
	default:
	}
	unblock()
	err := <-done
	done <- err
	if !errors.Is(err, cause) || !errors.Is(err, context.Canceled) {
		t.Fatal("active cancellation hid an independent failure", err)
	}
	if snapshot := q.Snapshot(); snapshot.Canceled != 1 || snapshot.Failed != 1 {
		t.Fatal("cancellation replaced the independent failure counter", snapshot)
	}
}

func TestQueueDrainDeadlineJoinsAndReturnsIndependentCleanup(t *testing.T) {
	entered, canceled, release := make(chan struct{}), make(chan struct{}), make(chan struct{})
	var once sync.Once
	unblock := func() { once.Do(func() { close(release) }) }
	fault := errors.New("independent shutdown rollback failure")
	q, err := New(fixtureStore{write: func(ctx context.Context, _ []controlstate.PublisherObservationReport, _ time.Time) ([]controlstate.ServiceObservationResult, error) {
		close(entered)
		<-ctx.Done()
		close(canceled)
		<-release
		return nil, &controlstate.RollbackFailure{OperationErr: context.Cause(ctx), RollbackErr: fault}
	}}, TrialConfig())
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(t.Context())
	runDone, requestDone, closeDone := make(chan error, 1), make(chan error, 1), make(chan error, 1)
	report := testReport(t)
	var submissions sync.WaitGroup
	submissions.Add(1)
	t.Cleanup(func() { cancel(); unblock(); submissions.Wait(); <-runDone })
	go func() { runDone <- q.Run(ctx) }()
	<-q.Started()
	go func() {
		defer submissions.Done()
		_, err := submitReport(q, report)
		requestDone <- err
	}()
	select {
	case <-entered:
	case <-time.After(5 * time.Second):
		t.Fatal("shutdown fixture did not enter its write")
	}
	drain, stopDrain := context.WithCancel(t.Context())
	stopDrain()
	go func() { closeDone <- q.Close(drain) }()
	<-canceled
	select {
	case err := <-closeDone:
		closeDone <- err
		t.Fatal("drain returned before joining rollback", err)
	default:
	}
	unblock()
	if err := <-requestDone; !errors.Is(err, fault) || !errors.Is(err, context.Canceled) {
		t.Fatal("request lost independent shutdown cleanup", err)
	}
	if err := <-closeDone; !errors.Is(err, fault) || !errors.Is(err, context.Canceled) {
		t.Fatal("daemon shutdown lost independent reporting cleanup", err)
	}
	if snapshot := q.Snapshot(); snapshot.Outstanding != 0 || snapshot.ReservedBytes != 0 || snapshot.Active != 0 {
		t.Fatal("joined shutdown retained reporting reservations", snapshot)
	} else if snapshot.Canceled != 1 || snapshot.Failed != 1 {
		t.Fatal("shutdown lost canceled work or its independent failure", snapshot)
	}
}
