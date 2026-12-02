package state

import (
	"context"
	"errors"
	"sync"
	"testing"
	"time"
)

// state actors retain every request, including failures followed by recovery.
// the HTTP composition suite separately checks batching and long-poll responses.
type mixedPublisherActivity struct {
	stopOnce sync.Once
	stop     chan struct{}
	workers  sync.WaitGroup
	watches  []mixedWorkflowResult
	renewals []mixedWorkflowResult
	watched  chan error
	renewed  chan error
	margins  []time.Duration
	audits   []mixedWorkflowResult
	reports  []mixedAuditReport
	reported chan error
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
			if current == seen && time.Now().Before(quiet) {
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
	result.stage(ctx, name, budget, operation)
	if _, ok := result.stages[name]; !ok {
		result.stages = map[string]mixedStageResult{name: {}}
	}
	*results = append(*results, result)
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
	a.workers.Wait()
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
									if stage.attempted && starting.attempted && stage.started.Before(starting.started.Add(starting.elapsed)) &&
										starting.started.Before(stage.started.Add(stage.elapsed)) {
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
