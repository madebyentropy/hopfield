package state

import (
	"context"
	_ "embed"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgtype"

	"github.com/madebyentropy/tnl/internal/observability/serviceaudit"
)

//go:embed batch/append_fresh_publisher_audit.sql
var appendFreshAuditSQL string

//go:embed queries/change_publications.sql
var flushChangePublicationsSQL string

// the caller has locked the service and checked each event against this run.
// new events need no duplicate lookup. pipeline insertion and final publication,
// then leave commit to the caller after its last delivery-expiry check. a
// duplicate aborts this attempt, including every fresh neighbor.
func (d *Database) appendFreshPublisherAudit(ctx context.Context, tx pgx.Tx, events []serviceaudit.Event, now time.Time, team, guest pgtype.Text) error {
	n := len(events)
	ids, kinds, actors, devices := make([]string, n), make([]string, n), make([]string, n), make([]string, n)
	times := make([]pgtype.Timestamptz, n)
	visitors, sources, outcomes, reasons := make([]string, n), make([]string, n), make([]string, n), make([]string, n)
	for i, e := range events {
		ids[i], kinds[i], actors[i], devices[i] = e.ID, e.EventType, e.ActorIdentityID, e.DeviceID
		times[i] = timestamptz(e.OccurredAt)
		visitors[i], sources[i], outcomes[i], reasons[i] = e.VisitorConnectionID, e.SourceDigest, e.Outcome, e.Reason
	}
	// track each pending phase just as for an ordinary pgx query. the caller's
	// eventual commit or rollback closes the transaction's guard measurements.
	query := d.activity.TraceQueryStart(ctx, tx.Conn(), pgx.TraceQueryStartData{SQL: appendFreshAuditSQL})
	b := new(pgx.Batch)
	b.Queue(appendFreshAuditSQL, team, guest, events[0].ServiceID, timestamptz(now), events[0].PublisherIdentityID, events[0].RunID,
		ids, kinds, times, actors, devices, visitors, sources, outcomes, reasons).Exec(func(tag pgconn.CommandTag) error {
		d.activity.TraceQueryEnd(query, tx.Conn(), pgx.TraceQueryEndData{CommandTag: tag})
		query = d.activity.TraceQueryStart(ctx, tx.Conn(), pgx.TraceQueryStartData{SQL: flushChangePublicationsSQL})
		return nil
	})
	b.Queue(flushChangePublicationsSQL)
	err := tx.SendBatch(ctx, b).Close()
	d.activity.TraceQueryEnd(query, tx.Conn(), pgx.TraceQueryEndData{Err: err})
	return err
}
