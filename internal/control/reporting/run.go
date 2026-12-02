package reporting

import (
	"context"
	"errors"
	"slices"
	"sync"
	"time"

	controlstate "github.com/madebyentropy/tnl/internal/control/state"
	"github.com/madebyentropy/tnl/internal/failure"
	"github.com/madebyentropy/tnl/internal/observability/serviceaudit"
)

const maximumReportsPerFlush = 16

type completion struct {
	requests []*request
	replies  []response
}

// run owns all writers and does not return until they stop. shutdown first
// stops admission, flushes accepted work, then cancels it at the drain deadline.
func (q *Queue) Run(ctx context.Context) error {
	q.mu.Lock()
	if q.running || q.closing {
		q.mu.Unlock()
		return ErrClosed
	}
	q.running = true
	q.mu.Unlock()
	close(q.started)
	q.notify()
	jobs := make(chan []*request, q.cfg.Writers)
	finished := make(chan completion, q.cfg.Writers)
	var workers sync.WaitGroup
	for range q.cfg.Writers {
		workers.Go(func() {
			for requests := range jobs {
				finished <- completion{requests: requests, replies: q.write(requests)}
			}
		})
	}
	defer func() {
		close(jobs)
		workers.Wait()
		q.cancel(ErrClosed)
		q.mu.Lock()
		q.running = false
		q.closing = true
		q.ownerCache, q.cacheKeys = nil, nil
		q.used.bytes -= ownerCacheReservation + q.retainedFailureBytes
		q.mu.Unlock()
		close(q.done)
	}()
	timer := time.NewTimer(time.Hour)
	defer timer.Stop()
	parentDone := ctx.Done()
	for {
		q.mu.Lock()
		if q.workContext.Err() != nil {
			q.closing = true
			for _, r := range q.pending {
				q.finishLocked(r, response{err: context.Cause(q.workContext)})
			}
			q.pending = nil
		}
		var next time.Time
		for q.active < q.cfg.Writers && q.workContext.Err() == nil {
			requests, wake := q.nextLocked(time.Now())
			if len(requests) == 0 {
				next = wake
				break
			}
			q.active++
			for _, r := range requests {
				r.active = true
				for _, owner := range r.owners {
					q.activeOwners[owner] = true
				}
			}
			jobs <- requests
		}
		drained := (q.closing || q.workContext.Err() != nil) && len(q.pending) == 0 && q.active == 0 && q.stats.Resolving == 0
		if drained {
			q.closing = true
		}
		q.mu.Unlock()
		if drained {
			return nil
		}
		var tick <-chan time.Time
		if !next.IsZero() {
			timer.Reset(max(0, time.Until(next)))
			tick = timer.C
		}
		select {
		case result := <-finished:
			q.mu.Lock()
			if ctx.Err() != nil {
				q.closing = true
				q.cancel(context.Cause(ctx))
			}
			q.active--
			for i, r := range result.requests {
				for _, owner := range r.owners {
					delete(q.activeOwners, owner)
				}
				q.finishLocked(r, result.replies[i])
			}
			q.mu.Unlock()
		case <-parentDone:
			q.cancel(context.Cause(ctx))
			parentDone = nil
		case <-q.wake:
		case <-tick:
		}
	}
}

// scan in arrival order, bypassing active owners. gathering preserves each
// owner's report order and never holds a database connection while waiting.
func (q *Queue) nextLocked(now time.Time) ([]*request, time.Time) {
	var next time.Time
	for _, first := range q.pending {
		busy := false
		for _, owner := range first.owners {
			busy = busy || q.activeOwners[owner]
		}
		if busy {
			continue
		}
		requests := []*request{first}
		events, payload := len(first.batch.Events), first.payload
		full := events == serviceaudit.MaxBatch
		if first.publisher != nil {
			for _, candidate := range q.pending {
				if candidate == first || candidate.publisher == nil || candidate.owners[0] != first.owners[0] {
					continue
				}
				if len(requests) == maximumReportsPerFlush || events+len(candidate.batch.Events) > serviceaudit.MaxBatch ||
					payload+candidate.payload > serviceaudit.MaxPayloadBytes {
					full = true
					break
				}
				requests = append(requests, candidate)
				events += len(candidate.batch.Events)
				payload += candidate.payload
			}
			full = full || len(requests) == maximumReportsPerFlush || events == serviceaudit.MaxBatch
		}
		due := q.requestDue(first)
		for _, r := range requests[1:] {
			due = minTime(due, q.requestDue(r))
		}
		if !q.closing && !full && now.Before(due) {
			if next.IsZero() || due.Before(next) {
				next = due
			}
			continue
		}
		q.pending = slices.DeleteFunc(q.pending, func(r *request) bool { return slices.Contains(requests, r) })
		return requests, next
	}
	return nil, next
}

func (q *Queue) requestDue(r *request) time.Time {
	due := r.queued.Add(q.cfg.FlushInterval)
	if r.ctx != nil {
		if deadline, ok := r.ctx.Deadline(); ok {
			// leave half the caller's remaining budget for writing. this is a
			// collection bound, not a promise that a busy writer can meet it.
			due = minTime(due, r.queued.Add(max(0, deadline.Sub(r.queued)/2)))
		}
	}
	return due
}

func minTime(a, b time.Time) time.Time {
	if b.Before(a) {
		return b
	}
	return a
}

func (q *Queue) write(requests []*request) []response {
	result := make([]response, len(requests))
	if requests[0].publisher == nil {
		r := requests[0]
		ctx, stop := joinContext(q.workContext, r.ctx)
		defer stop()
		q.attempt()
		result[0].result, result[0].err = q.store.IngestIngressObservationReport(ctx, r.ingress, r.batch, r.receipt, time.Now().UTC())
		return result
	}
	reports := make([]controlstate.PublisherObservationReport, len(requests))
	for i, r := range requests {
		reports[i] = *r.publisher
	}
	q.attempt()
	counts, err := q.store.IngestServiceRunObservationReports(q.workContext, reports, time.Now().UTC())
	if err == nil && len(counts) != len(requests) {
		err = ErrResults
	}
	var uncertain *controlstate.PublisherObservationCommitError
	var cleanup *controlstate.RollbackFailure
	// split at most once, and only after a known rollback/rejection. never
	// replay an uncertain commit, rollback failure, or arbitrary database error.
	split := len(requests) > 1 && err != nil && !errors.As(err, &uncertain) && !errors.As(err, &cleanup) &&
		(failure.Only(err, context.Canceled) || failure.Only(err, context.DeadlineExceeded) || failure.Only(err, controlstate.ErrServiceAccess) ||
			failure.Only(err, controlstate.ErrServiceAuditAccess) || failure.Only(err, serviceaudit.ErrInvalid))
	if split {
		q.mu.Lock()
		q.stats.Splits++
		q.mu.Unlock()
		for i, r := range requests {
			if r.ctx.Err() != nil {
				result[i].err = context.Cause(r.ctx)
				continue
			}
			q.attempt()
			single, individual := q.store.IngestServiceRunObservationReports(q.workContext, reports[i:i+1], time.Now().UTC())
			if individual == nil && len(single) != 1 {
				individual = ErrResults
			}
			result[i].err = individual
			if individual == nil {
				result[i].result = single[0]
			}
		}
		return result
	}
	for i := range result {
		result[i].err = err
		if err == nil {
			result[i].result = counts[i]
		}
	}
	return result
}

func (q *Queue) attempt() {
	q.mu.Lock()
	q.stats.Attempts++
	q.mu.Unlock()
}

func (q *Queue) Close(ctx context.Context) error {
	q.mu.Lock()
	q.closing = true
	running := q.running
	q.mu.Unlock()
	q.notify()
	if !running {
		return q.closeResult()
	}
	select {
	case <-q.done:
		return q.closeResult()
	case <-ctx.Done():
		q.cancel(context.Cause(ctx))
		q.notify()
		<-q.done
		return errors.Join(context.Cause(ctx), q.closeResult())
	}
}

func (q *Queue) closeResult() error {
	q.mu.Lock()
	defer q.mu.Unlock()
	return q.shutdownError
}
