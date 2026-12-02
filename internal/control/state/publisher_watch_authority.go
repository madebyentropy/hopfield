package state

import (
	"context"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/madebyentropy/tnl/internal/failure"
)

// WatchBatchCloseFailure separates a failed authorization from failure to drain
// its batch. a retry must not discard this independent cleanup failure.
type WatchBatchCloseFailure struct {
	OperationErr error
	CloseErr     error
}

func (*WatchBatchCloseFailure) Error() string { return "publisher watch batch cleanup failed" }
func (e *WatchBatchCloseFailure) Unwrap() []error {
	if e.OperationErr == nil {
		return []error{e.CloseErr}
	}
	return []error{e.OperationErr, e.CloseErr}
}

// watchAuthorizationReader pipelines owner -> service -> run -> credential.
// the locked run supplies its immutable credential tuple. permission and expiry
// are checked only after draining these waits, using the original clock.
// different runs and their commits never share a batch.
type watchAuthorizationReader struct {
	pgx.Tx
	activity  *queryActivity
	serviceID string
	runID     string
	pending   bool
}

func (r *watchAuthorizationReader) QueryRow(ctx context.Context, sql string, args ...any) pgx.Row {
	if !r.pending {
		return r.Tx.QueryRow(ctx, sql, args...)
	}
	r.pending = false
	batch := new(pgx.Batch)
	batch.Queue(lockServiceOwnerSQL, r.serviceID, false)
	batch.Queue(lockServiceRunAuthoritySQL, r.serviceID)
	batch.Queue(sql, args...)
	// guests retain their exclusive identity fence before grant and key locks.
	batch.Queue(`SELECT publisher.id FROM control.publisher_identities publisher
		JOIN control.service_runs run ON run.publisher_identity_id=publisher.id
		WHERE run.id=$1 AND run.service_id=$2 AND run.guest_id IS NOT NULL
		FOR UPDATE OF publisher`, r.runID, r.serviceID)
	batch.Queue(`SELECT publisher.id FROM control.publisher_identities publisher
		JOIN control.service_runs run ON run.publisher_identity_id=publisher.id
		WHERE run.id=$1 AND run.service_id=$2 FOR SHARE OF publisher`, r.runID, r.serviceID)
	batch.Queue(`SELECT grant_record.id FROM control.publisher_grants grant_record
		JOIN control.service_runs run ON run.publisher_grant_id=grant_record.id
			AND run.publisher_identity_id=grant_record.publisher_identity_id
		WHERE run.id=$1 AND run.service_id=$2 FOR SHARE OF grant_record`, r.runID, r.serviceID)
	batch.Queue(`SELECT signing.id FROM control.publisher_identity_keys signing
		JOIN control.service_runs run ON run.publisher_key_id=signing.id
			AND run.publisher_identity_id=signing.publisher_identity_id
		WHERE run.id=$1 AND run.service_id=$2 FOR SHARE OF signing`, r.runID, r.serviceID)
	// pgx batches have no individual query callbacks. the observed run-read
	// duration includes the locks and the whole exchange.
	query := ctx
	if r.activity != nil {
		query = r.activity.TraceQueryStart(ctx, r.Tx.Conn(), pgx.TraceQueryStartData{SQL: sql})
	}
	return &watchAuthorizationRow{
		results: r.Tx.SendBatch(ctx, batch), activity: r.activity, query: query, conn: r.Tx.Conn(),
	}
}

type watchAuthorizationRow struct {
	results  pgx.BatchResults
	activity *queryActivity
	query    context.Context
	conn     *pgx.Conn
}

func (r *watchAuthorizationRow) Scan(dest ...any) (retErr error) {
	defer func() {
		// drain before rollback or reuse, including failed row scans. keep an
		// independent close failure rather than turning it into access denial.
		if closeErr := r.results.Close(); closeErr != nil {
			if !repeatedWatchBatchError(retErr, closeErr) {
				retErr = &WatchBatchCloseFailure{OperationErr: retErr, CloseErr: closeErr}
			}
		}
		if r.activity != nil {
			var tag pgconn.CommandTag
			if retErr == nil {
				tag = pgconn.NewCommandTag("SELECT 1")
			}
			r.activity.TraceQueryEnd(r.query, r.conn, pgx.TraceQueryEndData{CommandTag: tag, Err: retErr})
		}
	}()
	for range 2 {
		tag, err := r.results.Exec()
		if err != nil {
			return err
		}
		if tag.RowsAffected() != 1 {
			return ErrServiceAccess
		}
	}
	// map a missing run before joining any independent batch-close error.
	if err := publisherLookupError(r.results.QueryRow().Scan(dest...), ErrServiceAccess); err != nil {
		return err
	}
	// zero rows is expected for the guest-only lock on a team-owned run.
	if _, err := r.results.Exec(); err != nil {
		return err
	}
	for range 3 {
		tag, err := r.results.Exec()
		if err != nil {
			return err
		}
		if tag.RowsAffected() != 1 {
			return ErrServiceAccess
		}
	}
	return nil
}

func repeatedWatchBatchError(operation, close error) bool {
	if failure.Only(close, operation) {
		return true
	}
	// ordinary-execution pgx decodes one server ErrorResponse separately for
	// the row and the batch. compare the complete PostgreSQL records, not
	// their addresses or just SQLSTATE. inspect only the outer errors so a
	// joined independent failure cannot disappear behind a matching cause.
	first, firstOK := operation.(*pgconn.PgError)
	last, lastOK := close.(*pgconn.PgError)
	return firstOK && lastOK && first != nil && last != nil && *first == *last
}
