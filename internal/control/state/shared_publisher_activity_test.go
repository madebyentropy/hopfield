package state

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"testing"
	"time"
)

// state actors retain every request, including failures followed by recovery.
// the HTTP composition suite separately checks batching and long-poll responses.
type mixedPublisherActivity struct {
	stopOnce  sync.Once
	stop      chan struct{}
	workers   sync.WaitGroup
	watches   []mixedWorkflowResult
	renewals  []mixedWorkflowResult
	watched   chan error
	renewed   chan error
	margins   []time.Duration
	audits    []mixedWorkflowResult
	reports   []mixedAuditReport
	reported  chan error
	overlapMu sync.Mutex
	overlap   *mixedStartupOverlap
}

type mixedActivityContextKey struct{}
type mixedOverlapContextKey struct{}

type mixedOverlapCall struct {
	barrier *mixedStartupOverlap
	kind    string
}

// rendezvous after successful BEGIN, before any authority lock. only one
// selected sibling pair is coordinated; the remaining burst/cohort workers
// keep their original scheduling. no extra pool connections are added.
// the original request deadlines include the rendezvous.
type mixedStartupOverlap struct {
	publisher, sibling      int
	stage                   string
	activity                *mixedPublisherActivity
	mu                      sync.Mutex
	begun                   map[string]time.Time
	required                []string
	renewal, ready, release chan struct{}
	released                bool
	err                     error
}

func (a *mixedPublisherActivity) armOverlap(publisher, sibling int, stage string, reporting bool) *mixedStartupOverlap {
	b := &mixedStartupOverlap{publisher: publisher, sibling: sibling, stage: stage, activity: a,
		begun: make(map[string]time.Time), required: []string{"renewal", "watch-recheck"},
		renewal: make(chan struct{}), ready: make(chan struct{}), release: make(chan struct{})}
	if reporting {
		b.required = append(b.required, "audit")
	}
	a.overlapMu.Lock()
	defer a.overlapMu.Unlock()
	if a.overlap != nil {
		panic("publisher activity already has a pending startup overlap")
	}
	a.overlap = b
	return b
}

func (a *mixedPublisherActivity) overlapCall(name string) mixedOverlapCall {
	a.overlapMu.Lock()
	defer a.overlapMu.Unlock()
	return mixedOverlapCall{barrier: a.overlap, kind: name}
}

func (a *mixedPublisherActivity) overlapWatchPending() bool {
	call := a.overlapCall("watch-recheck")
	if call.barrier == nil {
		return false
	}
	b := call.barrier
	b.mu.Lock()
	defer b.mu.Unlock()
	return !b.released && !b.begun["renewal"].IsZero() && b.begun["watch-recheck"].IsZero()
}

func (b *mixedStartupOverlap) begin(ctx context.Context, kind string) {
	b.mu.Lock()
	if b.released {
		b.mu.Unlock()
		return
	}
	if kind == "startup" {
		if len(b.begun) != len(b.required) {
			b.abortLocked(errors.New("sibling began before continuous transactions reached the barrier"))
		} else {
			b.begun[kind] = time.Now()
			b.released = true
			close(b.release)
		}
		b.mu.Unlock()
		return
	}
	required := false
	for _, name := range b.required {
		required = required || name == kind
	}
	// reports and watches continue normally until a scheduled renewal begins.
	// otherwise their shorter deadlines would be spent waiting for its timer.
	if !required || (kind != "renewal" && b.begun["renewal"].IsZero()) || !b.begun[kind].IsZero() {
		b.mu.Unlock()
		return
	}
	b.begun[kind] = time.Now()
	if kind == "renewal" {
		close(b.renewal)
	}
	if len(b.begun) == len(b.required) {
		close(b.ready)
	}
	b.mu.Unlock()
	select {
	case <-b.release:
	case <-ctx.Done():
		b.abort(context.Cause(ctx))
	}
}

func (b *mixedStartupOverlap) abortLocked(err error) {
	if b.released {
		return
	}
	b.err, b.released = err, true
	if len(b.begun) != len(b.required) {
		close(b.ready)
	}
	close(b.release)
}

func (b *mixedStartupOverlap) abort(err error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.abortLocked(err)
}

func (b *mixedStartupOverlap) await(ctx context.Context) error {
	select {
	case <-b.ready:
		b.mu.Lock()
		defer b.mu.Unlock()
		return b.err
	case <-ctx.Done():
		b.abort(context.Cause(ctx))
		return context.Cause(ctx)
	}
}

func (b *mixedStartupOverlap) disarm() {
	b.abort(errors.New("sibling stopped before opening its startup transaction"))
	b.activity.overlapMu.Lock()
	defer b.activity.overlapMu.Unlock()
	if b.activity.overlap == b {
		b.activity.overlap = nil
	}
}

func mixedOverlapTransaction(ctx context.Context) {
	if call, ok := ctx.Value(mixedOverlapContextKey{}).(mixedOverlapCall); ok && call.barrier != nil {
		call.barrier.begin(ctx, call.kind)
	}
}

// comparisons belong to a control, not to each publisher. share its one-second
// pass and 512-run chunks as the HTTP owner does, without importing handlers
// into state or implementing another HTTP lifecycle here.
type mixedPublisherWatches struct {
	control *Database
	mu      sync.Mutex
	runs    map[string]struct{ seen, current ConnectorPeerWatchVersion }
	results []mixedWorkflowResult
	stop    chan struct{}
	done    chan struct{}
	once    sync.Once
}

func startMixedPublisherWatches(ctx context.Context, control *Database) *mixedPublisherWatches {
	w := &mixedPublisherWatches{control: control,
		runs: make(map[string]struct{ seen, current ConnectorPeerWatchVersion }),
		stop: make(chan struct{}), done: make(chan struct{})}
	go func() {
		defer close(w.done)
		tick := time.NewTicker(250 * time.Millisecond)
		defer tick.Stop()
		for mixedActivityWait(ctx, w.stop, tick.C) {
			w.mu.Lock()
			batch := make([]ConnectorPeerWatchVersion, 0, len(w.runs))
			for _, run := range w.runs {
				batch = append(batch, run.seen)
			}
			w.mu.Unlock()
			if len(batch) == 0 {
				continue
			}
			var changes []ConnectorPeerWatchVersion
			err := mixedActivityCall(ctx, &w.results, "watch-compare", time.Second, func(call context.Context) error {
				for len(batch) != 0 {
					n := min(len(batch), MaxConnectorPeerWatchBatch)
					current, err := control.CompareConnectorPeerWatchVersions(call, batch[:n])
					if err != nil {
						return err
					}
					changes = append(changes, current...)
					batch = batch[n:]
				}
				return nil
			})
			if err != nil {
				continue // the failed pass stays in results even after recovery.
			}
			w.mu.Lock()
			for _, change := range changes {
				if run, live := w.runs[change.RunID]; live {
					run.current = change
					w.runs[change.RunID] = run
				}
			}
			w.mu.Unlock()
		}
	}()
	return w
}

func (w *mixedPublisherWatches) register(seen ConnectorPeerWatchVersion) {
	w.mu.Lock()
	defer w.mu.Unlock()
	w.runs[seen.RunID] = struct{ seen, current ConnectorPeerWatchVersion }{seen, seen}
}

func (w *mixedPublisherWatches) current(id string) ConnectorPeerWatchVersion {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.runs[id].current
}

func (w *mixedPublisherWatches) acknowledge(seen ConnectorPeerWatchVersion) {
	w.mu.Lock()
	defer w.mu.Unlock()
	run := w.runs[seen.RunID]
	run.seen = seen
	w.runs[seen.RunID] = run
}

func (w *mixedPublisherWatches) unregister(id string) {
	w.mu.Lock()
	defer w.mu.Unlock()
	delete(w.runs, id)
}

func (w *mixedPublisherWatches) join() {
	w.once.Do(func() { close(w.stop) })
	<-w.done
}

func reportMixedWatchComparisons(t *testing.T, watches []*mixedPublisherWatches) {
	t.Helper()
	var results []mixedWorkflowResult
	for control, watch := range watches {
		if len(watch.runs) != 0 {
			t.Errorf("control=%d shutdown retained %d watched runs", control, len(watch.runs))
		}
		results = append(results, watch.results...)
		for _, result := range watch.results {
			if err := result.stopErr; err != nil {
				var detail *WatchComparisonFailure
				if errors.As(err, &detail) {
					t.Errorf("control=%d continuous comparison: phase=%s acquire=%s work=%s deadline=%t error=%v",
						control, detail.Phase, detail.Acquire, detail.Work, errors.Is(err, context.DeadlineExceeded), err)
				} else {
					t.Errorf("control=%d continuous comparison: %v", control, err)
				}
			}
		}
	}
	if len(results) == 0 {
		t.Error("continuous workload completed without a shared watch comparison")
	}
	logMixedStage(t, "continuous-watch-compare", summarizeMixedStage(results, "watch-compare"))
}

func startMixedPublisherActivity(ctx context.Context, watches *mixedPublisherWatches, run ServiceRunState) *mixedPublisherActivity {
	a := &mixedPublisherActivity{stop: make(chan struct{}), watched: make(chan error, 1), renewed: make(chan error, 1)}
	ctx = context.WithValue(ctx, mixedActivityContextKey{}, a)
	a.workers.Go(func() {
		seen := ConnectorPeerWatchVersion{RunID: run.RunID, Revision: -1}
		authorize := func(name string) error {
			return mixedActivityCall(ctx, &a.watches, name, 3*time.Second, func(call context.Context) error {
				return watches.control.AuthorizeConnectorPeerWatch(call, run.ServiceID, run.RunID, run.RunNumber, run.Token, time.Now())
			})
		}
		err := authorize("watch-initial")
		a.watched <- err
		if err != nil {
			return
		}
		watches.register(seen)
		defer watches.unregister(run.RunID)
		tick := time.NewTicker(250 * time.Millisecond)
		defer tick.Stop()
		quiet := time.Now().Add(15 * time.Second)
		for mixedActivityWait(ctx, a.stop, tick.C) {
			current := watches.current(run.RunID)
			if current == seen && time.Now().Before(quiet) && !a.overlapWatchPending() {
				continue
			}
			if err := authorize("watch-recheck"); err != nil {
				continue
			}
			seen = current
			watches.acknowledge(seen)
			quiet = time.Now().Add(15 * time.Second)
		}
	})
	return a
}

func mixedActivityCall(ctx context.Context, results *[]mixedWorkflowResult, name string, budget time.Duration, operation func(context.Context) error) error {
	result := mixedWorkflowResult{}
	var overlap mixedOverlapCall
	if activity, ok := ctx.Value(mixedActivityContextKey{}).(*mixedPublisherActivity); ok {
		overlap = activity.overlapCall(name)
		ctx = context.WithValue(ctx, mixedOverlapContextKey{}, overlap)
	}
	result.stage(ctx, name, budget, operation)
	if _, ok := result.stages[name]; !ok {
		result.stages = map[string]mixedStageResult{name: {}}
	}
	*results = append(*results, result)
	if overlap.barrier != nil && result.stopErr != nil {
		overlap.barrier.abort(result.stopErr)
	}
	return result.stopErr
}

func mixedActivityWait(ctx context.Context, stop <-chan struct{}, tick <-chan time.Time) bool {
	select {
	case <-ctx.Done():
		return false
	case <-stop:
		return false
	case <-tick:
		// shutdown never cancels an in-flight transaction or hides its result.
		select {
		case <-stop:
			return false
		default:
			return ctx.Err() == nil
		}
	}
}

func (a *mixedPublisherActivity) renew(ctx context.Context, control *Database, run ServiceRunState, ready ServiceRunState) {
	ctx = context.WithValue(ctx, mixedActivityContextKey{}, a)
	a.workers.Go(func() {
		state := ready
		first := true
		for {
			delay := time.Until(state.ObservedAt.Add(state.RenewAfter))
			timer := time.NewTimer(max(0, delay))
			wait := mixedActivityWait(ctx, a.stop, timer.C)
			timer.Stop()
			if !wait {
				return
			}
			err := mixedActivityCall(ctx, &a.renewals, "renewal", 2*time.Second, func(call context.Context) error {
				previous := minTime(state.ExpiresAt, state.ServingUntil)
				var err error
				state, err = control.HeartbeatServiceRun(call, run.ServiceID, run.RunID, run.Token, time.Now(),
					ServiceRunHealth{Healthy: true, StreamCapacity: 64})
				if err == nil && (state.State != "ready" || state.RunID != run.RunID || state.RunNumber != run.RunNumber ||
					state.RenewAfter <= 0 || !minTime(state.ExpiresAt, state.ServingUntil).After(time.Now())) {
					err = errors.New("renewal lost the ready run or its deadline")
				}
				a.margins = append(a.margins, time.Until(previous))
				return err
			})
			if first {
				a.renewed <- err
				first = false
			}
			if err != nil {
				return
			}
		}
	})
}

func (a *mixedPublisherActivity) join() {
	a.stopOnce.Do(func() { close(a.stop) })
	if call := a.overlapCall(""); call.barrier != nil {
		call.barrier.abort(errors.New("continuous activity stopped before sibling startup"))
	}
	a.workers.Wait()
}

func mixedStagesOverlap(a, b mixedStageResult) bool {
	return a.attempted && b.attempted && a.started.Before(b.started.Add(b.elapsed)) && b.started.Before(a.started.Add(a.elapsed))
}

func (b *mixedStartupOverlap) verify(workflows []mixedWorkflowResult) error {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.err != nil {
		return b.err
	}
	startup := workflows[b.sibling].stages[b.stage]
	began := b.begun["startup"]
	if began.IsZero() || !startup.attempted || startup.err != nil ||
		began.Before(startup.started) || !began.Before(startup.started.Add(startup.elapsed)) {
		return errors.New("sibling startup did not complete its coordinated transaction")
	}
	for _, kind := range b.required {
		var calls []mixedWorkflowResult
		switch kind {
		case "renewal":
			calls = b.activity.renewals
		case "audit":
			calls = b.activity.audits
		default:
			calls = b.activity.watches
		}
		found := false
		for _, call := range calls {
			stage := call.stages[kind]
			observed := b.begun[kind]
			if !observed.IsZero() && stage.err == nil && mixedStagesOverlap(stage, startup) &&
				!observed.Before(stage.started) && observed.Before(began) && began.Before(stage.started.Add(stage.elapsed)) {
				found = true
			}
		}
		if !found {
			return fmt.Errorf("no successful %s transaction overlapped sibling %s", kind, b.stage)
		}
	}
	return nil
}

func (a *mixedPublisherActivity) await(ctx context.Context) error {
	for _, done := range []<-chan error{a.watched, a.renewed} {
		select {
		case err := <-done:
			if err != nil {
				return err
			}
		case <-ctx.Done():
			return ctx.Err()
		}
	}
	return nil
}

func reportMixedActivities(t *testing.T, activities [][]*mixedPublisherActivity, workflows []mixedWorkflowResult) {
	t.Helper()
	var watchOverlap, renewalOverlap int
	var minimumMargin time.Duration
	for _, name := range []string{"watch-initial", "watch-recheck", "renewal"} {
		var results []mixedWorkflowResult
		for publisher, phases := range activities {
			for phase, activity := range phases {
				for _, calls := range [][]mixedWorkflowResult{activity.watches, activity.renewals} {
					for _, call := range calls {
						if stage, ok := call.stages[name]; ok {
							results = append(results, call)
							for sibling, workflow := range workflows {
								if sibling == publisher {
									continue
								}
								overlapped := false
								for _, start := range []string{"initial-prepare", "initial-start", "recovery-prepare", "recovery-start"} {
									starting := workflow.stages[start]
									if mixedStagesOverlap(stage, starting) {
										overlapped = true
									}
								}
								if overlapped {
									if name == "renewal" {
										renewalOverlap++
									} else {
										watchOverlap++
									}
									break
								}
							}
							if stage.err != nil {
								t.Errorf("publisher=%d phase=%d continuous=%s error=%v", publisher, phase, name, stage.err)
							}
						}
					}
				}
				for _, margin := range activity.margins {
					if name != "renewal" {
						continue
					}
					if minimumMargin == 0 || margin < minimumMargin {
						minimumMargin = margin
					}
					if margin <= 0 {
						t.Errorf("publisher=%d phase=%d renewal crossed its previous deadline: margin=%s", publisher, phase, margin)
					}
				}
			}
		}
		logMixedStage(t, "continuous-"+name, summarizeMixedStage(results, name))
	}
	t.Logf("continuous_overlap_with_sibling_start: watch_requests=%d renewal_requests=%d minimum_renewal_deadline_margin=%s", watchOverlap, renewalOverlap, minimumMargin)
	if watchOverlap == 0 {
		t.Error("no continuous watch request overlapped a sibling startup or replacement")
	}
	if renewalOverlap == 0 {
		t.Error("no continuous renewal request overlapped a sibling startup or replacement")
	}
}

func TestMixedContinuousActivityRetainsEarlierFailure(t *testing.T) {
	var results []mixedWorkflowResult
	failure := errors.New("first observation failed")
	for _, err := range []error{failure, nil, errors.Join(context.Canceled, failure)} {
		mixedActivityCall(t.Context(), &results, "watch", time.Second, func(context.Context) error { return err })
	}
	totals := summarizeMixedStage(results, "watch")
	if totals.offered != 3 || totals.completed != 1 || totals.failed != 2 || totals.canceled != 0 || len(totals.latencies) != 3 {
		t.Fatalf("continuous requests lost failures: %+v", totals)
	}
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	mixedActivityCall(ctx, &results, "watch", time.Second, func(context.Context) error {
		t.Fatal("canceled continuous offer attempted a request")
		return nil
	})
	if totals := summarizeMixedStage(results, "watch"); totals.offered != 4 || totals.unattempted != 1 || totals.failed != 2 {
		t.Fatalf("continuous requests lost a canceled offer: %+v", totals)
	}
}
