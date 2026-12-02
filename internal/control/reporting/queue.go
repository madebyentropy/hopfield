// package reporting owns control's bounded observation queue and joined batch
// writers. daemon composition runs and drains it; APIs wait for committed
// results. state owns immutable grouping facts, authorization, and transactions.
// the publisher-side serviceaudit.Queue cannot replace this owner: it drops
// best-effort source observations rather than acknowledging durable reports.
package reporting

import (
	"context"
	"encoding/json"
	"errors"
	"slices"
	"strings"
	"sync"
	"time"

	controlstate "github.com/madebyentropy/tnl/internal/control/state"
	"github.com/madebyentropy/tnl/internal/failure"
	"github.com/madebyentropy/tnl/internal/naming/opaqueid"
	"github.com/madebyentropy/tnl/internal/observability"
	"github.com/madebyentropy/tnl/internal/observability/serviceaudit"
	"github.com/madebyentropy/tnl/internal/security/credentials"
)

var (
	ErrFull    = errors.New("control reporting capacity is full")
	ErrClosed  = errors.New("control reporting is not accepting reports")
	ErrResults = errors.New("control reporting returned incomplete results")
)

const (
	maximumOwnerCacheEntries = 128
	ownerCacheReservation    = 64 << 10
)

type Store interface {
	ServiceObservationOwners(context.Context, []string) ([]controlstate.ObservationOwner, error)
	IngestServiceRunObservationReports(context.Context, []controlstate.PublisherObservationReport, time.Time) ([]controlstate.ServiceObservationResult, error)
	IngestIngressObservationReport(context.Context, controlstate.IngressLeaseIdentity, serviceaudit.Batch, time.Time, time.Time) (controlstate.ServiceObservationResult, error)
}

// limits include resolving, queued, and active requests. per-owner reservations
// use half the process budget so one owner cannot fill it. batch bounds and
// writer count are independent of database connection capacity.
type Config struct {
	Bytes, Events, Requests int
	Writers                 int
	FlushInterval           time.Duration
}

func TrialConfig() Config {
	return Config{Bytes: 16 << 20, Events: 8192, Requests: 512, Writers: 2, FlushInterval: 100 * time.Millisecond}
}

type reservation struct{ bytes, events, requests int }

type response struct {
	result controlstate.ServiceObservationResult
	err    error
}

type request struct {
	ctx       context.Context
	publisher *controlstate.PublisherObservationReport
	ingress   controlstate.IngressLeaseIdentity
	batch     serviceaudit.Batch
	receipt   time.Time
	queued    time.Time
	owners    []controlstate.ObservationOwner
	payload   int
	reserved  reservation
	active    bool
	done      chan response
}

type Queue struct {
	diagnosis            AdmissionDiagnosis
	store                Store
	cfg                  Config
	mu                   sync.Mutex
	stats                observability.ControlReportingSnapshot
	used                 reservation
	ownerUse             map[controlstate.ObservationOwner]reservation
	activeOwners         map[controlstate.ObservationOwner]bool
	pending              []*request
	running, closing     bool
	active               int
	wake                 chan struct{}
	started              chan struct{}
	done                 chan struct{}
	workContext          context.Context
	cancel               context.CancelCauseFunc
	ownerCache           map[string]controlstate.ObservationOwner
	cacheKeys            []string
	cacheNext            int
	shutdownError        error
	retainedFailureBytes int
}

// diagnostic counters distinguish the historical trial's admission limits.
// no credentials, owner keys, or event contents are retained.
type AdmissionDiagnosis struct {
	ProcessBytes, ProcessEvents, ProcessRequests int
	OwnerBytes, OwnerEvents, OwnerRequests       int
	MaxPayload, MaxCapacity, MaxCharge           int
}

func (q *Queue) AdmissionDiagnosis() AdmissionDiagnosis {
	q.mu.Lock()
	defer q.mu.Unlock()
	return q.diagnosis
}

func New(store Store, cfg Config) (*Queue, error) {
	if store == nil || cfg.Bytes < 2*(serviceaudit.MaxPayloadBytes+4096)+ownerCacheReservation || cfg.Events < 2*serviceaudit.MaxBatch ||
		cfg.Requests < 2 || cfg.Writers < 1 || cfg.Writers > 2 || cfg.FlushInterval <= 0 || cfg.FlushInterval > time.Second {
		return nil, errors.New("control reporting requires bounded bytes, events, requests, one or two writers, and a flush interval up to one second")
	}
	ctx, cancel := context.WithCancelCause(context.Background())
	return &Queue{store: store, cfg: cfg, ownerUse: make(map[controlstate.ObservationOwner]reservation),
		activeOwners: make(map[controlstate.ObservationOwner]bool), wake: make(chan struct{}, 1),
		done: make(chan struct{}), started: make(chan struct{}), workContext: ctx, cancel: cancel,
		ownerCache: make(map[string]controlstate.ObservationOwner), used: reservation{bytes: ownerCacheReservation}}, nil
}

func (q *Queue) Started() <-chan struct{} { return q.started }

func (q *Queue) Snapshot() observability.ControlReportingSnapshot {
	q.mu.Lock()
	defer q.mu.Unlock()
	result := q.stats
	result.ReservedBytes, result.ReservedEvents, result.Outstanding = q.used.bytes, q.used.events, q.used.requests
	result.Active = q.active
	result.Pending = len(q.pending)
	result.ActiveRequests = q.used.requests - q.stats.Resolving - len(q.pending)
	result.LimitBytes, result.LimitEvents, result.LimitRequests, result.LimitWriters = q.cfg.Bytes, q.cfg.Events, q.cfg.Requests, q.cfg.Writers
	if len(q.pending) != 0 {
		result.OldestWaitSeconds = max(0, time.Since(q.pending[0].queued).Seconds())
	}
	result.Accepting = q.running && !q.closing
	return result
}

func (q *Queue) notify() {
	select {
	case q.wake <- struct{}{}:
	default:
	}
}

func (q *Queue) IngestServiceRunObservations(ctx context.Context, service, run, token string, number int64, batch serviceaudit.Batch, receipt time.Time) (controlstate.ServiceObservationResult, error) {
	report := &controlstate.PublisherObservationReport{Context: ctx, ServiceID: service, RunID: run, Token: token,
		RunNumber: number, Batch: batch, ReceivedAt: receipt}
	return q.submit(&request{ctx: ctx, publisher: report, batch: batch, receipt: receipt})
}

func (q *Queue) IngestIngressServiceObservations(ctx context.Context, lease controlstate.IngressLeaseIdentity, batch serviceaudit.Batch, receipt time.Time) (controlstate.ServiceObservationResult, error) {
	return q.submit(&request{ctx: ctx, ingress: lease, batch: batch, receipt: receipt})
}

func (q *Queue) submit(r *request) (controlstate.ServiceObservationResult, error) {
	if err := r.ctx.Err(); err != nil {
		return controlstate.ServiceObservationResult{}, context.Cause(r.ctx)
	}
	if len(r.batch.Events) == 0 || len(r.batch.Events) > serviceaudit.MaxBatch || cap(r.batch.Events) > 2*serviceaudit.MaxBatch || r.receipt.IsZero() {
		return controlstate.ServiceObservationResult{}, serviceaudit.ErrInvalid
	}
	if r.publisher != nil {
		if _, err := credentials.ParseServiceRunToken(credentials.ServiceRunToken(r.publisher.Token)); err != nil ||
			r.publisher.RunNumber < 1 || !serviceaudit.ValidService(r.publisher.ServiceID, "service") ||
			!opaqueid.Valid(r.publisher.RunID, opaqueid.ServiceRunPrefix) {
			return controlstate.ServiceObservationResult{}, controlstate.ErrServiceAccess
		}
	} else if len(r.ingress.IngressID) > 256 || len(r.ingress.IngressRunID) > 256 {
		return controlstate.ServiceObservationResult{}, serviceaudit.ErrInvalid
	}
	services := make([]string, 0, len(r.batch.Events))
	for _, event := range r.batch.Events {
		if event.Validate() != nil || event.OccurredAt.Before(r.receipt.Add(-24*time.Hour)) || event.OccurredAt.After(r.receipt.Add(time.Minute)) {
			return controlstate.ServiceObservationResult{}, serviceaudit.ErrInvalid
		}
		if r.publisher != nil && (event.ServiceID != r.publisher.ServiceID || event.RunID != r.publisher.RunID || event.RunNumber != r.publisher.RunNumber) {
			return controlstate.ServiceObservationResult{}, controlstate.ErrServiceAuditAccess
		}
		services = append(services, event.ServiceID)
	}
	encoded, err := json.Marshal(r.batch)
	if err != nil || len(encoded) > serviceaudit.MaxPayloadBytes {
		return controlstate.ServiceObservationResult{}, serviceaudit.ErrInvalid
	}
	r.payload = len(encoded)
	// reserve decoded input, retained/copy storage, cancellation and response
	// state, and transaction scratch. this is a conservative admission charge,
	// not a claim about RSS; active writers retain the same reservation.
	r.reserved = reservation{bytes: 2*r.payload + 4096*cap(r.batch.Events) + 16384, events: len(r.batch.Events), requests: 1}
	q.mu.Lock()
	q.diagnosis.MaxPayload = max(q.diagnosis.MaxPayload, r.payload)
	q.diagnosis.MaxCapacity = max(q.diagnosis.MaxCapacity, cap(r.batch.Events))
	q.diagnosis.MaxCharge = max(q.diagnosis.MaxCharge, r.reserved.bytes)
	if !q.running || q.closing {
		q.mu.Unlock()
		return controlstate.ServiceObservationResult{}, ErrClosed
	}
	if !q.fits(q.used, r.reserved, false) {
		q.recordLimit(q.used, r.reserved, false)
		q.stats.Rejected++
		q.mu.Unlock()
		return controlstate.ServiceObservationResult{}, ErrFull
	}
	q.add(r.reserved)
	q.stats.Resolving++
	q.stats.Submitted++
	q.mu.Unlock()
	lookup, stop := joinContext(q.workContext, r.ctx)
	owners, err := q.resolveOwners(lookup, services)
	stop()
	q.mu.Lock()
	q.stats.Resolving--
	if err == nil && (len(owners) == 0 || r.publisher != nil && len(owners) != 1) {
		err = controlstate.ErrServiceAuditAccess
	}
	if err == nil && (q.workContext.Err() != nil || r.ctx.Err() != nil) {
		err = errors.Join(context.Cause(q.workContext), context.Cause(r.ctx))
	}
	if err == nil {
		for _, owner := range owners {
			if !q.fits(q.ownerUse[owner], r.reserved, true) {
				q.recordLimit(q.ownerUse[owner], r.reserved, true)
				err = ErrFull
				q.stats.Rejected++
				break
			}
		}
	}
	if err != nil {
		q.subtract(r.reserved)
		q.retainShutdownFailureLocked(r, err)
		q.observeFailureLocked(r, err)
		q.mu.Unlock()
		q.notify()
		return controlstate.ServiceObservationResult{}, err
	}
	r.owners = slices.Clone(owners)
	for _, owner := range owners {
		q.ownerUse[owner] = addReservation(q.ownerUse[owner], r.reserved)
	}
	r.queued, r.done = time.Now(), make(chan response, 1)
	q.pending = append(q.pending, r)
	q.mu.Unlock()
	q.notify()
	select {
	case reply := <-r.done:
		return reply.result, reply.err
	case <-r.ctx.Done():
		q.mu.Lock()
		if !r.active {
			if index := slices.Index(q.pending, r); index >= 0 {
				q.pending = slices.Delete(q.pending, index, index+1)
				q.finishLocked(r, response{err: context.Cause(r.ctx)})
			}
		}
		q.mu.Unlock()
		q.notify()
		// active cancellation must retain the writer's independent operation
		// and rollback errors, not return before its cleanup has joined.
		reply := <-r.done
		return reply.result, reply.err
	}
}

func (q *Queue) recordLimit(used, next reservation, owner bool) {
	factor := 1
	if owner {
		factor = 2
	}
	if next.bytes > q.cfg.Bytes/factor-used.bytes {
		if owner {
			q.diagnosis.OwnerBytes++
		} else {
			q.diagnosis.ProcessBytes++
		}
	}
	if next.events > q.cfg.Events/factor-used.events {
		if owner {
			q.diagnosis.OwnerEvents++
		} else {
			q.diagnosis.ProcessEvents++
		}
	}
	if next.requests > q.cfg.Requests/factor-used.requests {
		if owner {
			q.diagnosis.OwnerRequests++
		} else {
			q.diagnosis.ProcessRequests++
		}
	}
}

// saved ownership is immutable. this bounded grouping cache never authorizes
// a sender: state rechecks the exact run or ingress lease on every write.
// multi-service ingress reports still resolve their complete owner set.
func (q *Queue) resolveOwners(ctx context.Context, services []string) ([]controlstate.ObservationOwner, error) {
	slices.Sort(services)
	services = slices.Compact(services)
	if len(services) == 1 {
		q.mu.Lock()
		owner, found := q.ownerCache[services[0]]
		if found {
			q.stats.OwnerCacheHits++
		}
		q.mu.Unlock()
		if found {
			return []controlstate.ObservationOwner{owner}, nil
		}
	}
	q.mu.Lock()
	q.stats.OwnerLookups++
	q.mu.Unlock()
	owners, err := q.store.ServiceObservationOwners(ctx, services)
	if err == nil && len(services) == 1 && len(owners) == 1 {
		q.mu.Lock()
		key := strings.Clone(services[0])
		if _, found := q.ownerCache[key]; !found {
			if len(q.cacheKeys) == maximumOwnerCacheEntries {
				delete(q.ownerCache, q.cacheKeys[q.cacheNext])
				q.cacheKeys[q.cacheNext] = key
				q.cacheNext = (q.cacheNext + 1) % maximumOwnerCacheEntries
			} else {
				q.cacheKeys = append(q.cacheKeys, key)
			}
			q.ownerCache[key] = owners[0]
		}
		q.mu.Unlock()
	}
	return owners, err
}

func (q *Queue) fits(used, next reservation, owner bool) bool {
	factor := 1
	if owner {
		factor = 2
	}
	return next.bytes <= q.cfg.Bytes/factor-used.bytes && next.events <= q.cfg.Events/factor-used.events &&
		next.requests <= q.cfg.Requests/factor-used.requests
}

func addReservation(a, b reservation) reservation {
	return reservation{bytes: a.bytes + b.bytes, events: a.events + b.events, requests: a.requests + b.requests}
}

func (q *Queue) add(r reservation) { q.used = addReservation(q.used, r) }
func (q *Queue) subtract(r reservation) {
	q.used = addReservation(q.used, reservation{bytes: -r.bytes, events: -r.events, requests: -r.requests})
}

func (q *Queue) finishLocked(r *request, reply response) {
	q.subtract(r.reserved)
	q.retainShutdownFailureLocked(r, reply.err)
	for _, owner := range r.owners {
		used := q.ownerUse[owner]
		used = addReservation(used, reservation{bytes: -r.reserved.bytes, events: -r.reserved.events, requests: -1})
		if used.requests == 0 {
			delete(q.ownerUse, owner)
		} else {
			q.ownerUse[owner] = used
		}
	}
	if reply.err == nil {
		q.stats.Committed++
	} else {
		q.observeFailureLocked(r, reply.err)
	}
	r.done <- reply
}

func (q *Queue) observeFailureLocked(r *request, err error) {
	if r.ctx.Err() != nil || errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
		q.stats.Canceled++
	}
	if !failure.Only(err, context.Canceled) && !failure.Only(err, context.DeadlineExceeded) && !failure.Only(err, ErrFull) {
		q.stats.Failed++
	}
}

// retained shutdown causes keep their original memory reservation until Run
// joins. admission is already closed, so aggregation cannot exceed the work
// accepted at drain start or silently replace independent cleanup failures.
func (q *Queue) retainShutdownFailureLocked(r *request, err error) {
	if !q.closing || err == nil || failure.Only(err, context.Canceled) || failure.Only(err, context.DeadlineExceeded) ||
		failure.Only(err, ErrFull) || failure.Only(err, ErrClosed) ||
		failure.Only(err, controlstate.ErrServiceAccess) || failure.Only(err, controlstate.ErrServiceAuditAccess) ||
		failure.Only(err, serviceaudit.ErrInvalid) {
		return
	}
	q.shutdownError = errors.Join(q.shutdownError, err)
	q.retainedFailureBytes += r.reserved.bytes
	q.used.bytes += r.reserved.bytes
}
