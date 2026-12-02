package state

import (
	"context"
	"encoding/json"
	"slices"
	"strings"
	"time"

	"github.com/madebyentropy/tnl/internal/control/state/controlstatedb"
	"github.com/madebyentropy/tnl/internal/naming/opaqueid"
	"github.com/madebyentropy/tnl/internal/observability"
	"github.com/madebyentropy/tnl/internal/observability/serviceaudit"
	"github.com/madebyentropy/tnl/internal/security/credentials"
)

// a report retains its original receipt time and exact sender. it cannot carry
// an asserted owner: the transaction derives and compares saved service owners.
type PublisherObservationReport struct {
	Context                 context.Context
	ServiceID, RunID, Token string
	RunNumber               int64
	Batch                   serviceaudit.Batch
	ReceivedAt              time.Time
}

// a failed commit can be uncertain even when every row is present. callers must
// not split or automatically retry it as a known pre-commit rejection.
type PublisherObservationCommitError struct{ cause error }

func (*PublisherObservationCommitError) Error() string   { return "publisher observation commit failed" }
func (e *PublisherObservationCommitError) Unwrap() error { return e.cause }

// commit compatible reports together, returning results in input order only
// after commit. errors return no partial counts; a commit failure may be uncertain.
// each report retains its original request context; canceling one aborts the
// whole atomic attempt, without replacing a request's deadline. now is the
// write attempt's authorization time. ReceivedAt remains the original receipt
// time, including any earlier queue wait.
// this does not start workers or change the single-report HTTP path.
func (d *Database) IngestServiceRunObservationReports(ctx context.Context, reports []PublisherObservationReport, now time.Time) (results []ServiceObservationResult, retErr error) {
	clock := newAuthorizationClock(now)
	digests, err := validatePublisherObservationReports(reports, now)
	if err != nil {
		return nil, err
	}
	ctx, cancel := publisherReportsContext(ctx, reports)
	defer cancel()
	release, err := d.admitPublication(ctx, observability.ControlAdmissionAudit, "run", reports[0].RunID)
	if err != nil {
		return nil, err
	}
	defer release()
	tx, err := d.poolFor(reportingDatabaseWork).Begin(ctx)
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
	// ownership is immutable. take that one parent before any child, including
	// for late reports after deletion. no raw caller key selects this authority.
	if err := lockServiceOwner(ctx, tx, services[0]); err != nil {
		return nil, err
	}
	order := make([]int, len(reports))
	for i := range order {
		order[i] = i
	}
	slices.SortStableFunc(order, func(a, b int) int {
		return strings.Compare(reports[a].RunID, reports[b].RunID)
	})
	runs := make([]publisherAuditRun, len(reports))
	events := make([][]serviceaudit.Event, len(reports))
	// run-ID order matches other combined writers. single-run writers retain
	// their existing guards. every report still checks its own token and number.
	for _, i := range order {
		report := reports[i]
		run, err := d.lockPublisherAuditRun(ctx, tx, report.ServiceID, report.RunID, report.RunNumber, digests[i][:])
		if err != nil {
			return nil, err
		}
		if run.TeamID != owners[0].TeamID || run.GuestID != owners[0].GuestID {
			return nil, ErrServiceAuditAccess
		}
		if clock.current().After(run.Until.Add(serviceObservationDeliveryGrace)) {
			return nil, ErrServiceAccess
		}
		runs[i] = run
		events[i], err = d.publisherObservationEvents(ctx, tx, report.ServiceID, report.RunID, report.RunNumber, report.Batch, run)
		if err != nil {
			return nil, err
		}
	}
	// normalize privacy facts once per service, then insert compatible reports
	// together. each report keeps its own receipt and input-order result.
	count := 0
	for _, batch := range events {
		count += len(batch)
	}
	flat := make([]serviceaudit.Event, 0, count)
	receipts := make([]time.Time, len(reports))
	for i, report := range reports {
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
	for _, run := range runs {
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

// one canceled sender aborts only this bounded transaction. stop and join all
// cancellation callbacks before returning, even when SQL fails independently.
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
