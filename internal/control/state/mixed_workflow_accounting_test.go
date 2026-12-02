package state

import (
	"context"
	"errors"
	"slices"
	"sync/atomic"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
)

type mixedStageResult struct {
	attempted    bool
	started      time.Time
	elapsed      time.Duration
	err          error
	observations int64
	retries      int64
	statements   int64
	exchanges    int64
	acquisitions int64
	acquireTime  time.Duration
	heldTime     time.Duration
}

type mixedWorkflowResult struct {
	stages  map[string]mixedStageResult
	stopped bool
	stopErr error
	started time.Time
	elapsed time.Duration
}

func (r *mixedWorkflowResult) stage(ctx context.Context, name string, deadline time.Duration, operation func(context.Context) error) bool {
	if r.stopped {
		return false
	}
	if r.stages == nil {
		r.stages = make(map[string]mixedStageResult)
	}
	if err := ctx.Err(); err != nil {
		r.stopped = true
		r.stopErr = err
		if !r.started.IsZero() {
			r.elapsed = time.Since(r.started)
		}
		return false
	}
	start := time.Now()
	if r.started.IsZero() {
		r.started = start
	}
	call, stop := context.WithTimeout(ctx, deadline)
	defer stop()
	var observations atomic.Int64
	stats := new(mixedQueryTrace)
	call = context.WithValue(call, mixedQueryTraceKey{}, stats)
	call = context.WithValue(call, mixedObservationTraceKey{}, &observations)
	err := operation(call)
	if err == nil {
		err = context.Cause(call)
	}
	r.elapsed = time.Since(r.started)
	count := observations.Load()
	r.stages[name] = mixedStageResult{attempted: true, started: start, elapsed: time.Since(start), err: err,
		observations: count, retries: max(0, count-1), statements: stats.statements.Load(), exchanges: stats.exchanges.Load(),
		acquisitions: stats.acquisitions.Load(), acquireTime: time.Duration(stats.acquireTime.Load()), heldTime: time.Duration(stats.heldTime.Load())}
	r.stopped = err != nil
	r.stopErr = err
	return err == nil
}

// errors.Is alone also matches a real failure joined with cancellation.
func mixedCancellationOnly(err error) bool {
	if err == context.Canceled || err == context.DeadlineExceeded {
		return true
	}
	if joined, ok := err.(interface{ Unwrap() []error }); ok {
		children := joined.Unwrap()
		return len(children) > 0 && !slices.ContainsFunc(children, func(child error) bool { return !mixedCancellationOnly(child) })
	}
	if wrapped, ok := err.(interface{ Unwrap() error }); ok {
		return mixedCancellationOnly(wrapped.Unwrap())
	}
	return false
}

type mixedStageTotals struct {
	offered, attempted, completed, failed, canceled, unattempted int
	latencies                                                    []time.Duration
	observations, retries                                        int64
	statements, exchanges, acquisitions                          int64
	acquireTime, heldTime                                        time.Duration
}

func summarizeMixedStage(results []mixedWorkflowResult, name string) mixedStageTotals {
	totals := mixedStageTotals{offered: len(results)}
	for _, result := range results {
		stage := result.stages[name]
		if !stage.attempted {
			totals.unattempted++
			continue
		}
		totals.attempted++
		totals.observations += stage.observations
		totals.retries += stage.retries
		totals.statements += stage.statements
		totals.exchanges += stage.exchanges
		totals.acquisitions += stage.acquisitions
		totals.acquireTime += stage.acquireTime
		totals.heldTime += stage.heldTime
		// failed and canceled calls remain in the latency denominator.
		totals.latencies = append(totals.latencies, stage.elapsed)
		switch {
		case stage.err == nil:
			totals.completed++
		case mixedCancellationOnly(stage.err):
			totals.canceled++
		default:
			totals.failed++
		}
	}
	slices.Sort(totals.latencies)
	return totals
}

func summarizeMixedWorkflow(results []mixedWorkflowResult, names []string) mixedStageTotals {
	workflows := make([]mixedWorkflowResult, len(results))
	for index, result := range results {
		combined := mixedStageResult{elapsed: result.elapsed}
		for _, name := range names {
			stage := result.stages[name]
			if !stage.attempted {
				if combined.attempted && combined.err == nil {
					combined.err = result.stopErr
					if combined.err == nil {
						combined.err = errors.New("workflow stopped before its next stage")
					}
				}
				break
			}
			combined.attempted = true
			combined.observations += stage.observations
			combined.retries += stage.retries
			combined.statements += stage.statements
			combined.exchanges += stage.exchanges
			combined.acquisitions += stage.acquisitions
			combined.acquireTime += stage.acquireTime
			combined.heldTime += stage.heldTime
			if stage.err != nil {
				combined.err = stage.err
				break
			}
		}
		workflows[index].stages = map[string]mixedStageResult{"workflow": combined}
	}
	return summarizeMixedStage(workflows, "workflow")
}

func TestMixedWorkflowAccountingRetainsFailuresAndUnattemptedStages(t *testing.T) {
	failure := errors.New("durable write failed")
	results := make([]mixedWorkflowResult, 4)
	for index, err := range []error{nil, failure, context.Canceled, errors.Join(context.Canceled, failure)} {
		results[index].stage(t.Context(), "start", time.Second, func(context.Context) error { return err })
		results[index].stage(t.Context(), "later", time.Second, func(context.Context) error { return nil })
	}
	start := summarizeMixedStage(results, "start")
	later := summarizeMixedStage(results, "later")
	whole := summarizeMixedWorkflow(results, []string{"start", "later"})
	if start.offered != 4 || start.attempted != 4 || start.completed != 1 || start.failed != 2 ||
		start.canceled != 1 || start.unattempted != 0 || len(start.latencies) != 4 ||
		later.completed != 1 || later.unattempted != 3 || len(later.latencies) != 1 ||
		whole.completed != 1 || whole.failed != 2 || whole.canceled != 1 || whole.attempted != 4 {
		t.Fatalf("workload accounting lost a failure or counted unattempted work: start=%+v later=%+v", start, later)
	}
	// cleanup gets its own result, so neither successful nor failed cleanup
	// can replace the workload's first failure.
	cleanup := mixedWorkflowResult{}
	cleanup.stage(t.Context(), "revoke", time.Second, func(context.Context) error { return nil })
	if !errors.Is(results[3].stages["start"].err, failure) || !results[3].stopped {
		t.Fatal("cleanup overwrote workload failure")
	}
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	canceled := mixedWorkflowResult{}
	canceled.stage(ctx, "start", time.Second, func(context.Context) error {
		t.Fatal("canceled offer attempted work")
		return nil
	})
	if totals := summarizeMixedStage([]mixedWorkflowResult{canceled}, "start"); totals.unattempted != 1 || totals.attempted != 0 {
		t.Fatal("pre-attempt cancellation became an attempted call", totals)
	}
}

func TestMixedWorkflowAccountingObservationsAndBetweenStageCancellation(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	result := mixedWorkflowResult{}
	for index, name := range []string{"policy", "watch"} {
		result.stage(ctx, name, time.Second, func(call context.Context) error {
			call.Value(mixedObservationTraceKey{}).(*atomic.Int64).Add(int64(index + 1))
			return nil
		})
	}
	cancel()
	result.stage(ctx, "stop", time.Second, func(context.Context) error {
		t.Fatal("cancellation between stages attempted work")
		return nil
	})
	whole := summarizeMixedWorkflow([]mixedWorkflowResult{result}, []string{"policy", "watch", "stop"})
	if whole.offered != 1 || whole.attempted != 1 || whole.canceled != 1 || whole.failed != 0 ||
		whole.completed != 0 || whole.observations != 3 || whole.retries != 1 || len(whole.latencies) != 1 {
		t.Fatalf("workflow lost observations or cancellation between stages: %+v", whole)
	}
	cleanup := mixedWorkflowResult{}
	failure := errors.New("cleanup failed independently")
	cleanup.stage(context.WithoutCancel(ctx), "revoke", time.Second, func(context.Context) error { return failure })
	if totals := summarizeMixedStage([]mixedWorkflowResult{cleanup}, "revoke"); totals.failed != 1 ||
		!errors.Is(result.stopErr, context.Canceled) {
		t.Fatal("cleanup failure replaced the workload outcome", totals)
	}
}

func TestMixedWorkflowAccountingRejectsSuccessAfterCancellation(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	result := mixedWorkflowResult{}
	if result.stage(ctx, "watch", time.Second, func(context.Context) error {
		cancel()
		return nil
	}) {
		t.Fatal("a response after cancellation became a successful request")
	}
	totals := summarizeMixedStage([]mixedWorkflowResult{result}, "watch")
	if totals.attempted != 1 || totals.canceled != 1 || totals.completed != 0 || len(totals.latencies) != 1 {
		t.Fatalf("post-attempt cancellation lost its outcome or latency: %+v", totals)
	}
}

func TestMixedWorkflowAccountsForBatchAndBorrowedConnectionWork(t *testing.T) {
	tracer := &mixedWorkflowTracer{queryDelayTracer: &queryDelayTracer{connectionTracer: new(connectionTracer)}}
	conn := new(pgx.Conn)
	result := mixedWorkflowResult{}
	result.stage(t.Context(), "audit", time.Second, func(ctx context.Context) error {
		acquire := tracer.TraceAcquireStart(ctx, nil, pgxpool.TraceAcquireStartData{})
		tracer.TraceAcquireEnd(acquire, nil, pgxpool.TraceAcquireEndData{Conn: conn})
		query := tracer.TraceQueryStart(ctx, conn, pgx.TraceQueryStartData{SQL: "begin"})
		tracer.TraceQueryEnd(query, conn, pgx.TraceQueryEndData{})
		batch := new(pgx.Batch)
		batch.Queue("insert")
		batch.Queue("commit")
		send := tracer.TraceBatchStart(ctx, conn, pgx.TraceBatchStartData{Batch: batch})
		tracer.TraceBatchEnd(send, conn, pgx.TraceBatchEndData{})
		tracer.TraceRelease(nil, pgxpool.TraceReleaseData{Conn: conn})
		return errors.New("failure after database work")
	})
	for _, totals := range []mixedStageTotals{
		summarizeMixedStage([]mixedWorkflowResult{result}, "audit"),
		summarizeMixedWorkflow([]mixedWorkflowResult{result}, []string{"audit"}),
	} {
		if totals.statements != 3 || totals.exchanges != 2 || totals.acquisitions != 1 ||
			totals.acquireTime <= 0 || totals.heldTime <= 0 || totals.failed != 1 || len(tracer.held) != 0 {
			t.Fatalf("failed operation lost its batch or connection cost: %+v", totals)
		}
	}
}
