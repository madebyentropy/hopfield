package state

import (
	"context"
	"slices"
	"strings"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/madebyentropy/tnl/internal/security/credentials"
)

type publisherAuditReportRun struct {
	service, run string
	number       int64
	digest       credentials.SecretHash
}

// only an identical service/run/number/token tuple can share an authority read.
// this grouping grants nothing: the transaction must still check every distinct
// tuple against PostgreSQL after acquiring its existing authority locks.
func publisherAuditReportRuns(reports []PublisherObservationReport, digests []credentials.SecretHash) ([]publisherAuditReportRun, error) {
	byRun := make(map[string]publisherAuditReportRun, len(reports))
	for i, report := range reports {
		request := publisherAuditReportRun{service: report.ServiceID, run: report.RunID, number: report.RunNumber, digest: digests[i]}
		if previous, exists := byRun[request.run]; exists && previous != request {
			return nil, ErrServiceAccess
		}
		byRun[request.run] = request
	}
	runs := make([]publisherAuditReportRun, 0, len(byRun))
	for _, run := range byRun {
		runs = append(runs, run)
	}
	slices.SortFunc(runs, func(a, b publisherAuditReportRun) int { return strings.Compare(a.run, b.run) })
	return runs, nil
}

// retain the parent -> service -> sorted run order used by existing writers.
// reports only read run authority, so their guard and row locks are shared;
// renewal, closure, and previous report writers keep their exclusive locks.
// an audit-only key retains same-run insertion exclusion across control processes.
// one lock batch precedes one read batch: the reads receive fresh statement
// snapshots after every lock wait, not snapshots taken while joining a guard.
// no result or credential outlives this bounded transaction.
func (d *Database) lockPublisherAuditReportRuns(ctx context.Context, tx pgx.Tx, reports []PublisherObservationReport, digests []credentials.SecretHash, services []string) ([]publisherAuditRun, error) {
	requests, err := publisherAuditReportRuns(reports, digests)
	if err != nil {
		return nil, err
	}
	facts := make(map[string]publisherAuditRun, len(requests))
	if len(requests) == 1 {
		request := requests[0]
		run, err := d.lockPublisherAuditRun(ctx, tx, request.service, request.run, request.number, request.digest[:])
		if err != nil {
			return nil, err
		}
		facts[request.run] = run
	} else {
		if err := d.lockPublisherAuditReportChildren(ctx, tx, requests, services); err != nil {
			return nil, err
		}
		if err := d.readPublisherAuditReportRuns(ctx, tx, requests, facts); err != nil {
			return nil, err
		}
	}
	runs := make([]publisherAuditRun, len(reports))
	for i, report := range reports {
		runs[i] = facts[report.RunID]
	}
	return runs, nil
}

func (d *Database) lockPublisherAuditReportChildren(ctx context.Context, tx pgx.Tx, requests []publisherAuditReportRun, services []string) error {
	locked := func(tag pgconn.CommandTag) error {
		if tag.RowsAffected() != 1 {
			return ErrServiceAccess
		}
		return nil
	}
	batch := new(pgx.Batch)
	for _, service := range services {
		batch.Queue(`SELECT id FROM control.services WHERE id=$1 FOR KEY SHARE`, service).Exec(locked)
	}
	type guardTrace struct {
		ctx  context.Context
		done bool
	}
	guards := make([]*guardTrace, 0, len(requests))
	for _, request := range requests {
		trace := &guardTrace{ctx: d.activity.TraceQueryStart(ctx, tx.Conn(), pgx.TraceQueryStartData{SQL: lockServiceRunAuditSQL})}
		guards = append(guards, trace)
		batch.Queue(lockServiceRunAuditSQL, request.run).Exec(func(tag pgconn.CommandTag) error {
			d.activity.TraceQueryEnd(trace.ctx, tx.Conn(), pgx.TraceQueryEndData{CommandTag: tag})
			trace.done = true
			return nil
		})
		batch.Queue(`SELECT id FROM control.service_runs WHERE service_id=$1 AND id=$2 FOR SHARE`, request.service, request.run).Exec(locked)
	}
	err := tx.SendBatch(ctx, batch).Close()
	for _, trace := range guards {
		if !trace.done {
			d.activity.TraceQueryEnd(trace.ctx, tx.Conn(), pgx.TraceQueryEndData{Err: err})
		}
	}
	return publisherLookupError(err, ErrServiceAccess)
}

func (d *Database) readPublisherAuditReportRuns(ctx context.Context, tx pgx.Tx, requests []publisherAuditReportRun, facts map[string]publisherAuditRun) error {
	batch := new(pgx.Batch)
	type readTrace struct {
		ctx  context.Context
		done bool
	}
	traces := make([]*readTrace, 0, len(requests))
	for _, request := range requests {
		trace := &readTrace{ctx: d.activity.TraceQueryStart(ctx, tx.Conn(), pgx.TraceQueryStartData{SQL: readPublisherAuditRunSQL})}
		traces = append(traces, trace)
		batch.Queue(readPublisherAuditRunSQL, request.service, request.run, request.number, request.digest[:]).QueryRow(func(row pgx.Row) error {
			var run publisherAuditRun
			err := row.Scan(&run.TeamID, &run.GuestID, &run.PublisherIdentityID, &run.Protocol, &run.CreatedAt, &run.Until)
			d.activity.TraceQueryEnd(trace.ctx, tx.Conn(), pgx.TraceQueryEndData{Err: err})
			trace.done = true
			if err == nil {
				facts[request.run] = run
			}
			return err
		})
	}
	err := tx.SendBatch(ctx, batch).Close()
	for _, trace := range traces {
		if !trace.done {
			d.activity.TraceQueryEnd(trace.ctx, tx.Conn(), pgx.TraceQueryEndData{Err: err})
		}
	}
	return publisherLookupError(err, ErrServiceAccess)
}
