package state

import (
	"context"
	"encoding/json"
	"errors"
	"slices"
	"time"

	"github.com/jackc/pgx/v5/pgconn"
	"github.com/madebyentropy/tnl/internal/control/state/controlstatedb"
	"github.com/madebyentropy/tnl/internal/failure"
	"github.com/madebyentropy/tnl/internal/naming/opaqueid"
	"github.com/madebyentropy/tnl/internal/observability"
	"github.com/madebyentropy/tnl/internal/observability/serviceaudit"
	"github.com/madebyentropy/tnl/internal/security/credentials"
)

// a report carries its original request context and receipt, never an asserted
// owner. collecting reports cannot extend their delivery or request deadlines.
type PublisherObservationReport struct {
	Context                 context.Context
	ServiceID, RunID, Token string
	RunNumber               int64
	Batch                   serviceaudit.Batch
	ReceivedAt              time.Time
}

// a failed commit can be uncertain. it must not trigger splitting or replay as
// though the transaction were known to have rolled back.
type PublisherObservationCommitError struct{ cause error }

func (*PublisherObservationCommitError) Error() string   { return "publisher observation commit failed" }
func (e *PublisherObservationCommitError) Unwrap() error { return e.cause }

func retryPublisherAuditDuplicate(ctx context.Context, err error) bool {
	var cleanup *RollbackFailure
	var commit *PublisherObservationCommitError
	var duplicate *pgconn.PgError
	return ctx.Err() == nil && !errors.As(err, &cleanup) && !errors.As(err, &commit) &&
		errors.As(err, &duplicate) && duplicate.Code == "23505" &&
		duplicate.TableName == "service_audit_events" && duplicate.ConstraintName == "service_audit_events_id_key" &&
		failure.Only(err, duplicate)
}

// IngestServiceRunObservationReports commits one bounded set of compatible
// publisher reports. results retain input order and are returned only after
// commit. one invalid or canceled report aborts the whole transaction. callers
// decide whether to collect reports; the direct HTTP path remains unchanged.
func (d *Database) IngestServiceRunObservationReports(ctx context.Context, reports []PublisherObservationReport, now time.Time) ([]ServiceObservationResult, error) {
	clock := newAuthorizationClock(now)
	digests, err := validatePublisherObservationReports(reports, now)
	if err != nil {
		return nil, err
	}
	ctx, stop := publisherReportsContext(ctx, reports)
	defer stop()
	release, err := d.admitPublication(ctx, observability.ControlAdmissionAudit, "run", reports[0].RunID)
	if err != nil {
		return nil, err
	}
	defer release()
	if len(reports) == 1 {
		// keep singleton SQL identical to direct reporting, including the
		// optimistic insert and its one known-conflict retry.
		r := reports[0]
		result, err := d.publisherAuditAttemptReceived(ctx, r.ServiceID, r.RunID, digests[0][:], r.RunNumber, r.Batch, clock, r.ReceivedAt, true)
		if retryPublisherAuditDuplicate(ctx, err) {
			result, err = d.publisherAuditAttemptReceived(ctx, r.ServiceID, r.RunID, digests[0][:], r.RunNumber, r.Batch, clock, r.ReceivedAt, false)
		}
		if err != nil {
			return nil, err
		}
		return []ServiceObservationResult{result}, nil
	}
	return d.publisherAuditReportsAttempt(ctx, reports, digests, clock)
}

func (d *Database) publisherAuditReportsAttempt(ctx context.Context, reports []PublisherObservationReport, digests []credentials.SecretHash, clock authorizationClock) (results []ServiceObservationResult, retErr error) {
	tx, err := d.pool.Begin(ctx)
	if err != nil {
		return nil, err
	}
	defer rollback(ctx, tx, "ingest publisher audit reports", &retErr)()
	services := make([]string, 0, len(reports))
	for _, report := range reports {
		services = append(services, report.ServiceID)
	}
	slices.Sort(services)
	services = slices.Compact(services)
	owners, err := controlstatedb.New(tx).ListServiceAuditOwners(ctx, services)
	if err != nil {
		return nil, err
	}
	if len(owners) != len(services) {
		return nil, ErrServiceAccess
	}
	for _, owner := range owners {
		if owner.TeamID != owners[0].TeamID || owner.GuestID != owners[0].GuestID {
			return nil, ErrServiceAuditAccess
		}
	}
	// ownership is immutable. acquire that one parent before any service or
	// run, retaining the merged shared-authority locks rather than owner-wide
	// serialization. final publication still takes its existing counter locks.
	if err := lockServiceOwner(ctx, tx, services[0]); err != nil {
		return nil, err
	}
	runs, err := d.lockPublisherAuditReportRuns(ctx, tx, reports, digests, services)
	if err != nil {
		return nil, err
	}
	events := make([][]serviceaudit.Event, len(reports))
	count := 0
	for _, report := range reports {
		count += len(report.Batch.Events)
	}
	flat := make([]serviceaudit.Event, 0, count)
	receipts := make([]time.Time, len(reports))
	for i, report := range reports {
		run := runs[i]
		if run.TeamID != owners[0].TeamID || run.GuestID != owners[0].GuestID {
			return nil, ErrServiceAuditAccess
		}
		if clock.current().After(run.Until.Add(serviceObservationDeliveryGrace)) {
			return nil, ErrServiceAccess
		}
		events[i], err = d.publisherObservationEvents(ctx, tx, report.ServiceID, report.RunID, report.RunNumber, report.Batch, run)
		if err != nil {
			return nil, err
		}
		flat = append(flat, events[i]...)
		receipts[i] = report.ReceivedAt
	}
	checked, err := d.checkedObservationEvents(ctx, tx, flat)
	if err != nil {
		return nil, err
	}
	offset := 0
	for i, batch := range events {
		events[i] = checked[offset : offset+len(batch)]
		offset += len(batch)
	}
	results, err = insertServiceAuditReportBatches(ctx, tx, events, receipts)
	if err != nil {
		return nil, err
	}
	if err := controlstatedb.New(tx).FlushChangePublications(ctx); err != nil {
		return nil, err
	}
	for i, run := range runs {
		if reports[i].Context.Err() != nil {
			return nil, context.Cause(reports[i].Context)
		}
		if clock.current().After(run.Until.Add(serviceObservationDeliveryGrace)) {
			return nil, ErrServiceAccess
		}
	}
	if err := tx.Commit(ctx); err != nil {
		return nil, &PublisherObservationCommitError{cause: err}
	}
	for _, result := range results {
		d.activity.metrics.Load().ServiceAuditCount("accepted", uint64(result.Accepted))
		d.activity.metrics.Load().ServiceAuditCount("duplicate", uint64(result.Duplicates))
	}
	return results, nil
}

func validatePublisherObservationReports(reports []PublisherObservationReport, now time.Time) ([]credentials.SecretHash, error) {
	if len(reports) == 0 || len(reports) > serviceaudit.MaxBatch {
		return nil, serviceaudit.ErrInvalid
	}
	digests := make([]credentials.SecretHash, len(reports))
	count, bytes := 0, 0
	for i, report := range reports {
		count += len(report.Batch.Events)
		if count > serviceaudit.MaxBatch || report.Context == nil || report.ReceivedAt.IsZero() || report.ReceivedAt.After(now) {
			return nil, serviceaudit.ErrInvalid
		}
		if !serviceaudit.ValidService(report.ServiceID, "service") || !opaqueid.Valid(report.RunID, opaqueid.ServiceRunPrefix) {
			return nil, ErrServiceAuditAccess
		}
		if err := validateObservationBatch(report.Batch, report.ReceivedAt); err != nil {
			return nil, err
		}
		encoded, err := json.Marshal(report.Batch)
		bytes += len(encoded)
		if err != nil || bytes > serviceaudit.MaxPayloadBytes {
			return nil, serviceaudit.ErrInvalid
		}
		digests[i], err = credentials.ParseServiceRunToken(credentials.ServiceRunToken(report.Token))
		if err != nil || report.RunNumber < 1 {
			return nil, ErrServiceAccess
		}
	}
	return digests, nil
}

// cancellation callbacks are stopped or joined before returning. SQL and
// rollback errors remain the operation's result, not a race with a sender.
func publisherReportsContext(parent context.Context, reports []PublisherObservationReport) (context.Context, func()) {
	deadline, bounded := parent.Deadline()
	for _, report := range reports {
		if until, ok := report.Context.Deadline(); ok && (!bounded || until.Before(deadline)) {
			deadline, bounded = until, true
		}
	}
	var stopDeadline context.CancelFunc = func() {}
	if bounded {
		parent, stopDeadline = context.WithDeadline(parent, deadline)
	}
	ctx, cancel := context.WithCancelCause(parent)
	type callback struct {
		stop func() bool
		done chan struct{}
	}
	callbacks := make([]callback, 0, len(reports))
	for _, report := range reports {
		sender := report.Context
		done := make(chan struct{})
		stop := context.AfterFunc(sender, func() {
			defer close(done)
			cancel(context.Cause(sender))
		})
		callbacks = append(callbacks, callback{stop: stop, done: done})
		if sender.Err() != nil {
			cancel(context.Cause(sender))
		}
	}
	return ctx, func() {
		cancel(context.Canceled)
		stopDeadline()
		for _, callback := range callbacks {
			if !callback.stop() {
				<-callback.done
			}
		}
	}
}
