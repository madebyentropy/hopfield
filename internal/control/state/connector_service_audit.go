package state

import (
	"context"
	_ "embed"
	"errors"
	"net/netip"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgtype"
	"github.com/madebyentropy/tnl/internal/control/state/controlstatedb"
	"github.com/madebyentropy/tnl/internal/observability"
	"github.com/madebyentropy/tnl/internal/observability/serviceaudit"
	"github.com/madebyentropy/tnl/internal/security/credentials"
)

// saveConnectorPeerAuditBinding records only checked installation facts. it cannot
// hold delivery keys, authorize a visitor, or transfer authority to a replacement.
func (d *Database) saveConnectorPeerAuditBinding(ctx context.Context, tx pgx.Tx, pair controlstatedb.ControlConnectorPeerPair, binding connectorPeerBinding, until time.Time) error {
	if !connectorPeerPairUnretired(pair) {
		return ErrServiceAuditAccess
	}
	q := controlstatedb.New(tx)
	source, err := d.serviceIPDigest(ctx, q, pair.ServiceID, "connector-audit-binding", binding.source)
	if err != nil {
		return err
	}
	count, err := q.SaveConnectorPeerAuditBinding(ctx, controlstatedb.SaveConnectorPeerAuditBindingParams{
		PairID: pair.ID, ServiceID: pair.ServiceID, ServiceRunID: pair.ServiceRunID, RunNumber: pair.RunNumber,
		PublisherIdentityID: pair.PublisherIdentityID, IdentityID: nullableText(binding.subject.IdentityID),
		DeviceID: nullableText(binding.subject.DeviceID), SourceDigest: source, CreatedAt: pair.CreatedAt,
		ExpiresAt: timestamptz(until), DeliveryGeneration: pair.DeliveryGeneration,
	})
	if err != nil {
		return err
	}
	if count != 1 {
		return ErrServiceAuditAccess
	}
	return nil
}

// IngestServiceRunObservations accepts facts from the owning publisher, not a
// connector or relay. connector identity and source come from control's installed
// pair; HTTP observations carry no actor identity. reports never renew authority.
func (d *Database) IngestServiceRunObservations(ctx context.Context, serviceID, runID, token string, number int64, batch serviceaudit.Batch, now time.Time) (result ServiceObservationResult, retErr error) {
	clock := newAuthorizationClock(now)
	if err := validateObservationBatch(batch, now); err != nil {
		return result, err
	}
	digest, err := credentials.ParseServiceRunToken(credentials.ServiceRunToken(token))
	if err != nil || number < 1 {
		return result, ErrServiceAccess
	}
	release, err := d.admitPublication(ctx, observability.ControlAdmissionAudit, "run", runID)
	if err != nil {
		return result, err
	}
	defer release()
	// a conflicting insert is rolled back as a whole. recheck the original
	// run and batch before comparing stored IDs; never retry an ambiguous commit.
	result, err = d.publisherAuditAttempt(ctx, serviceID, runID, digest[:], number, batch, clock, true)
	var cleanup *RollbackFailure
	var duplicate *pgconn.PgError
	if !errors.As(err, &cleanup) && errors.As(err, &duplicate) && duplicate.Code == "23505" && duplicate.TableName == "service_audit_events" && duplicate.ConstraintName == "service_audit_events_id_key" && ctx.Err() == nil {
		return d.publisherAuditAttempt(ctx, serviceID, runID, digest[:], number, batch, clock, false)
	}
	return result, err
}

func (d *Database) publisherAuditAttempt(ctx context.Context, serviceID, runID string, digest []byte, number int64, batch serviceaudit.Batch, clock authorizationClock, fresh bool) (result ServiceObservationResult, retErr error) {
	// receipt time stays fixed across the known-duplicate retry. admission,
	// connection, lock, and rollback waits all spend the original delivery grace.
	now := clock.entered
	conn, err := d.poolFor(reportingDatabaseWork).Acquire(ctx)
	if err != nil {
		return result, err
	}
	defer conn.Release()
	tx, err := conn.Begin(ctx)
	if err != nil {
		return result, err
	}
	committed := false
	defer func() {
		if !committed {
			rollback(ctx, tx, "ingest native service audit", &retErr)()
		}
	}()
	// audit inserts retain foreign keys to the owner. take that parent before
	// the run, as heartbeat and closure do, even for a report after service deletion.
	if err := lockServiceOwner(ctx, tx, serviceID); err != nil {
		return result, err
	}
	run, err := d.lockPublisherAuditRun(ctx, tx, serviceID, runID, number, digest)
	if err != nil {
		return result, err
	}
	until := run.Until
	if clock.current().After(until.Add(serviceObservationDeliveryGrace)) {
		return result, ErrServiceAccess
	}
	events, err := d.publisherObservationEvents(ctx, tx, serviceID, runID, number, batch, run)
	if err != nil {
		return result, err
	}
	if fresh {
		checked, err := d.checkedObservationEvents(ctx, tx, events)
		if err != nil {
			return result, err
		}
		if err := d.appendFreshPublisherAudit(ctx, tx, checked, now, run.TeamID, run.GuestID); err != nil {
			return result, err
		}
		result.Accepted = len(events)
	} else {
		result, err = d.insertServiceObservationBatch(ctx, tx, events, now)
		if err != nil {
			return result, err
		}
		if err := controlstatedb.New(tx).FlushChangePublications(ctx); err != nil {
			return ServiceObservationResult{}, err
		}
	}
	// inserts and final publications can wait after the first authority read.
	// neither a fresh write nor duplicate verification extends delivery grace.
	if clock.current().After(until.Add(serviceObservationDeliveryGrace)) {
		return ServiceObservationResult{}, ErrServiceAccess
	}
	if err := tx.Commit(ctx); err != nil {
		return ServiceObservationResult{}, err
	}
	committed = true
	d.activity.metrics.Load().ServiceAuditCount("accepted", uint64(result.Accepted))
	d.activity.metrics.Load().ServiceAuditCount("duplicate", uint64(result.Duplicates))
	return result, nil
}

// the caller holds the immutable owner and exact run authority. both single
// reports and combined transactions derive connector and HTTP facts here.
func (d *Database) publisherObservationEvents(ctx context.Context, tx pgx.Tx, serviceID, runID string, number int64, batch serviceaudit.Batch, run publisherAuditRun) ([]serviceaudit.Event, error) {
	until := run.Until
	q := controlstatedb.New(tx)
	events := make([]serviceaudit.Event, 0, len(batch.Events))
	for _, o := range batch.Events {
		if o.ServiceKind != "service" || o.ServiceID != serviceID || o.RunID != runID || o.RunNumber != number {
			return nil, ErrServiceAuditAccess
		}
		e := observationEvent(o)
		e.TeamID, e.PublisherIdentityID = run.TeamID.String, run.PublisherIdentityID
		if run.Protocol == "http" && o.PairID == "" {
			// the HTTP frontend reports requests and public connection lifetime
			// under its exact run credential. it supplies no actor identity.
			deadline := until
			if o.EventType == "connection.close" || o.EventType == "connection.open" && o.Outcome != "allowed" {
				deadline = deadline.Add(serviceObservationDeliveryGrace)
			}
			if o.DeliveryGeneration != 0 || o.OccurredAt.Before(run.CreatedAt.Add(-time.Second)) || o.OccurredAt.After(deadline) {
				return nil, ErrServiceAuditAccess
			}
			events = append(events, e)
			continue
		}
		if o.EventType == "http.decision" {
			return nil, ErrServiceAuditAccess
		}
		if o.PairID == "" || o.EventType != "connection.open" && o.EventType != "connection.close" {
			return nil, ErrServiceAuditAccess
		}
		var created, expires time.Time
		var retired pgtype.Timestamptz
		source, err := netip.ParseAddr(o.SourceIP)
		if err != nil {
			return nil, ErrServiceAuditAccess
		}
		sourceDigest, err := d.serviceIPDigest(ctx, q, serviceID, "connector-audit-binding", source)
		if err != nil {
			return nil, err
		}
		// installation checked both claims and their immutable source agreement.
		// its credential-free audit scope survives replacing or removing the pair.
		err = tx.QueryRow(ctx, `SELECT created_at,expires_at,identity_id,device_id,retired_at
			FROM control.connector_peer_audit_bindings
			WHERE pair_id=$1 AND service_id=$2 AND service_run_id=$3 AND run_number=$4
			AND publisher_identity_id=$5 AND source_digest=$6 AND delivery_generation=$7`,
			o.PairID, serviceID, runID, number, run.PublisherIdentityID, sourceDigest, o.DeliveryGeneration).
			Scan(&created, &expires, (*nullableAuditString)(&e.ActorIdentityID), (*nullableAuditString)(&e.DeviceID), &retired)
		if errors.Is(err, pgx.ErrNoRows) {
			return nil, ErrServiceAuditAccess
		}
		if err != nil {
			return nil, err
		}
		deadline := minTime(until, expires)
		if retired.Valid && o.EventType == "connection.open" && o.Outcome == "allowed" {
			deadline = minTime(deadline, retired.Time)
		}
		if o.EventType == "connection.close" || o.Outcome != "allowed" {
			if retired.Valid {
				deadline = until
			}
			// physical cleanup and denial can follow the authority deadline;
			// neither event claims permission to send application bytes.
			deadline = deadline.Add(serviceObservationDeliveryGrace)
		}
		if o.OccurredAt.Before(created.Add(-time.Second)) || o.OccurredAt.After(deadline) {
			return nil, ErrServiceAuditAccess
		}
		events = append(events, e)
	}
	return events, nil
}

//go:embed batch/read_publisher_audit_run.sql
var readPublisherAuditRunSQL string

//go:embed batch/lock_service_run_audit.sql
var lockServiceRunAuditSQL string

type publisherAuditRun struct {
	TeamID, GuestID     pgtype.Text
	PublisherIdentityID string
	Protocol            string
	CreatedAt, Until    time.Time
}

// the caller already holds the owner. audit reads share the exact run's guard
// and row with policy observations; writers retain their exclusive guard and
// priority over later readers. an audit-only key keeps same-run reports serial.
// pipeline locks in order, then read fresh facts
// after waits; joining grant facts to a lock could read pre-wait authority.
func (d *Database) lockPublisherAuditRun(ctx context.Context, tx pgx.Tx, service, run string, number int64, digest []byte) (publisherAuditRun, error) {
	var facts publisherAuditRun
	locked := func(tag pgconn.CommandTag) error {
		if tag.RowsAffected() != 1 {
			return ErrServiceAccess
		}
		return nil
	}
	b := new(pgx.Batch)
	b.Queue(`SELECT id FROM control.services WHERE id=$1 FOR KEY SHARE`, service).Exec(locked)
	// batch statements have no driver query callbacks. observe the guard at its
	// result callback so its transaction-held window survives pipelined commit.
	guard := d.activity.TraceQueryStart(ctx, tx.Conn(), pgx.TraceQueryStartData{SQL: lockServiceRunAuditSQL})
	guardObserved := false
	b.Queue(lockServiceRunAuditSQL, run).Exec(func(tag pgconn.CommandTag) error {
		d.activity.TraceQueryEnd(guard, tx.Conn(), pgx.TraceQueryEndData{CommandTag: tag})
		guardObserved = true
		return nil
	})
	b.Queue(`SELECT id FROM control.service_runs WHERE service_id=$1 AND id=$2 FOR SHARE`, service, run).Exec(locked)
	b.Queue(readPublisherAuditRunSQL, service, run, number, digest).QueryRow(func(row pgx.Row) error {
		return row.Scan(&facts.TeamID, &facts.GuestID, &facts.PublisherIdentityID, &facts.Protocol, &facts.CreatedAt, &facts.Until)
	})
	// pgx does not send individual query traces for a batch. measure the
	// complete read, including any wait to acquire its locks.
	query := d.activity.TraceQueryStart(ctx, tx.Conn(), pgx.TraceQueryStartData{SQL: readPublisherAuditRunSQL})
	err := tx.SendBatch(ctx, b).Close()
	if !guardObserved {
		d.activity.TraceQueryEnd(guard, tx.Conn(), pgx.TraceQueryEndData{Err: err})
	}
	d.activity.TraceQueryEnd(query, tx.Conn(), pgx.TraceQueryEndData{Err: err})
	return facts, publisherLookupError(err, ErrServiceAccess)
}
