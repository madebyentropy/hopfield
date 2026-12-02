package state

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/madebyentropy/tnl/internal/control/state/controlstatedb"
	"github.com/madebyentropy/tnl/internal/failure"
	"github.com/madebyentropy/tnl/internal/naming/opaqueid"
	"github.com/madebyentropy/tnl/internal/observability"
	controlv1 "github.com/madebyentropy/tnl/pkg/api/control/public/v1"
)

const MaxConnectorPeerWatchBatch = 512
const MaxPublisherWatchRuns = 64

// WatchComparisonFailure separates pool acquisition from work performed with
// a connection. it never formats database errors or includes watched scopes.
type WatchComparisonFailure struct {
	Phase         string
	Acquire, Work time.Duration
	cause         error
}

func (*WatchComparisonFailure) Error() string   { return "publisher watch comparison failed" }
func (e *WatchComparisonFailure) Unwrap() error { return e.cause }

var ErrPublisherWatchContended = errors.New("publisher watch authorization database contention")

// ConnectorPeerWatchVersion is a hint for an exact service run. -1 means there
// is no bookmark (in a request) or no current run (in a response).
type ConnectorPeerWatchVersion struct {
	RunID          string
	Revision       int64
	PolicyBookmark string
}

// entries are hints for the database comparison, never publisher input.
// eviction or a control restart just recomputes the bookmark on the next poll.
type watchBookmarkCache struct {
	sync.Mutex
	byRun map[string]watchBookmark
}

type watchBookmark struct {
	version                  ConnectorPeerWatchVersion
	runBucket, serviceBucket int32
	global, run, service     int64
}

// AuthorizeConnectorPeerWatch verifies subscription authority. the version
// reader does not confer it, and using a hint always requires another checked
// operation. the caller owns the lifetime and rechecks of open subscriptions.
func (d *Database) AuthorizeConnectorPeerWatch(ctx context.Context, serviceID, runID string, number int64, token string, now time.Time) (retErr error) {
	return d.authorizeConnectorPeerWatchWith(ctx, d.pool.BeginTx, serviceID, runID, number, token, now)
}

// AuthorizeConnectorPeerWatches borrows one connection for a bounded sequential
// pass. each run and each retry gets a separate transaction and fresh authority
// observation. results contain one entry per attempted scope, including any
// failed scope; an error aborts the pass without authorizing a partial wait.
func (d *Database) AuthorizeConnectorPeerWatches(ctx context.Context, runs []controlv1.PublisherWatchRun) ([]error, error) {
	if len(runs) > MaxPublisherWatchRuns {
		return nil, ErrServiceAccess
	}
	if len(runs) == 0 {
		return nil, nil
	}
	conn, err := d.pool.Acquire(ctx)
	if err != nil {
		return nil, err
	}
	defer conn.Release()
	results := make([]error, 0, len(runs))
	for _, run := range runs {
		if err := ctx.Err(); err != nil {
			return results, err
		}
		err := d.authorizeConnectorPeerWatchWith(ctx, conn.BeginTx, run.ServiceId, run.ServiceRunId, run.RunNumber, run.RunToken, time.Now())
		if err == nil {
			err = ctx.Err()
		}
		results = append(results, err)
		if err != nil && err != ErrServiceAccess && err != ErrPublisherIdentity && err != ErrGuestTrialSpent {
			return results, err
		}
	}
	return results, nil
}

func (d *Database) authorizeConnectorPeerWatchWith(ctx context.Context, begin func(context.Context, pgx.TxOptions) (pgx.Tx, error), serviceID, runID string, number int64, token string, now time.Time) (retErr error) {
	if _, err := checkedServiceRunBinding(serviceID, runID, number); err != nil || now.IsZero() {
		return ErrServiceAccess
	}
	// a watch can span multiple publisher identities. label the individual
	// authorization span, not the shared HTTP request.
	ctx, finish := observability.Start(ctx, "publisher.watch.authorize")
	defer func() { finish(retErr) }()
	diagnostics := watchAuthorizationDiagnostics(ctx)
	retry := false
	_, err := retryVisitorPreparation(ctx, now, func(at time.Time) (struct{}, error) {
		diagnostics.attempt(retry)
		retry = true
		err := d.authorizeConnectorPeerWatch(ctx, begin, serviceID, runID, number, token, at)
		if err != nil {
			diagnostics.failedAttempt()
		}
		return struct{}{}, err
	})
	return classifyPublisherWatchError(err)
}

func classifyPublisherWatchError(err error) error {
	var batchCleanup *WatchBatchCloseFailure
	if errors.As(err, &batchCleanup) {
		return err
	}
	var pgErr *pgconn.PgError
	if errors.As(err, &pgErr) && pgErr != nil && failure.Only(err, pgErr) {
		switch pgErr.Code {
		case "40001", "40P01", "55P03":
			return fmt.Errorf("%w: %w", ErrPublisherWatchContended, err)
		}
	}
	return err
}

func (d *Database) authorizeConnectorPeerWatch(ctx context.Context, begin func(context.Context, pgx.TxOptions) (pgx.Tx, error), serviceID, runID string, number int64, token string, now time.Time) (retErr error) {
	clock := newAuthorizationClock(now)
	digest, err := serviceRunCredentialDigest(runID, token)
	if err != nil {
		return err
	}
	tx, err := begin(ctx, pgx.TxOptions{IsoLevel: pgx.RepeatableRead})
	if err != nil {
		return err
	}
	defer rollback(ctx, tx, "authorize connector peer watch", &retErr)()
	reader := &watchAuthorizationReader{Tx: tx, activity: d.activity, serviceID: serviceID, runID: runID, pending: true}
	q := controlstatedb.New(reader)
	run, err := q.ObserveServiceRun(ctx, controlstatedb.ObserveServiceRunParams{ID: runID, ServiceID: serviceID})
	if err != nil {
		return err
	}
	if run.RunNumber != number {
		return ErrServiceAccess
	}
	if err := validateServiceRunCredential(serviceID, runID, run, digest, clock); err != nil {
		return err
	}
	permission, err := serviceRunPublisherPermissionSnapshot(ctx, tx, run, clock.current())
	if err != nil {
		return err
	}
	if _, err := d.validateServiceRunPermission(ctx, q, run, permission, clock); err != nil {
		return err
	}
	return tx.Commit(ctx)
}

// CompareConnectorPeerWatchVersions batches already authorized subscriptions.
// it does not read permissions, extend deadlines, or hold a connection after
// the comparison returns. only the operation that applies a snapshot can
// advance a publisher's bookmark.
func (d *Database) CompareConnectorPeerWatchVersions(ctx context.Context, watched []ConnectorPeerWatchVersion) (_ []ConnectorPeerWatchVersion, retErr error) {
	if len(watched) > MaxConnectorPeerWatchBatch {
		return nil, ErrServiceAccess
	}
	if len(watched) == 0 {
		return nil, nil
	}
	seen := make(map[string]ConnectorPeerWatchVersion, len(watched))
	for _, scope := range watched {
		if _, duplicate := seen[scope.RunID]; duplicate || !opaqueid.Valid(scope.RunID, opaqueid.ServiceRunPrefix) || scope.Revision < -1 {
			return nil, ErrServiceAccess
		}
		seen[scope.RunID] = scope
	}
	cache := &d.watchBookmarks
	compare := func(q *controlstatedb.Queries) (changed []ConnectorPeerWatchVersion, dirty []string, versions [257]int64, err error) {
		rows, err := q.ListReadDependencyVersions(ctx, "watch")
		if err != nil {
			return nil, nil, versions, err
		}
		for _, row := range rows {
			versions[row.Bucket+1] = row.Revision
		}
		cache.Lock()
		defer cache.Unlock()
		for id, previous := range seen {
			b, ok := cache.byRun[id]
			if !ok || b.global != versions[0] || b.run != versions[1+b.runBucket] || b.service != versions[1+b.serviceBucket] {
				dirty = append(dirty, id)
			} else if b.version.Revision < 0 || b.version != previous {
				changed = append(changed, b.version)
			}
		}
		return
	}
	started := time.Now()
	var detail WatchComparisonFailure
	acquire := func(phase string) (*pgxpool.Conn, error) {
		detail.Phase = phase
		begin := time.Now()
		conn, err := d.pool.Acquire(ctx)
		detail.Acquire += time.Since(begin)
		return conn, err
	}
	defer func() {
		if retErr != nil {
			detail.Work = time.Since(started) - detail.Acquire
			detail.cause, retErr = retErr, &detail
		}
	}()
	changed, dirty, _, err := func() ([]ConnectorPeerWatchVersion, []string, [257]int64, error) {
		conn, err := acquire("acquire_counters")
		if err != nil {
			return nil, nil, [257]int64{}, err
		}
		defer conn.Release()
		detail.Phase = "read_counters"
		return compare(controlstatedb.New(conn))
	}()
	if err != nil || len(dirty) == 0 {
		return changed, err
	}
	// pair fresh bookmarks with their exact revisions, including concurrent
	// commits from other controls. the idle path needs only the first read.
	conn, err := acquire("acquire_snapshot")
	if err != nil {
		return nil, err
	}
	defer conn.Release()
	detail.Phase = "begin_snapshot"
	tx, err := conn.BeginTx(ctx, pgx.TxOptions{IsoLevel: pgx.RepeatableRead, AccessMode: pgx.ReadOnly})
	if err != nil {
		return nil, err
	}
	defer rollback(ctx, tx, "read publisher watch changes", &retErr)()
	q := controlstatedb.New(tx)
	detail.Phase = "snapshot_counters"
	changed, dirty, versions, err := compare(q)
	if err != nil {
		return nil, err
	}
	detail.Phase = "read_versions"
	rows, err := q.ReadConnectorPeerWatchVersions(ctx, dirty)
	if err != nil {
		return nil, err
	}
	detail.Phase = "commit"
	if err := tx.Commit(ctx); err != nil {
		return nil, err
	}
	cache.Lock()
	defer cache.Unlock()
	if cache.byRun == nil || len(cache.byRun)+len(rows) > 8*MaxConnectorPeerWatchBatch {
		cache.byRun = make(map[string]watchBookmark)
	}
	for _, row := range rows {
		version := ConnectorPeerWatchVersion{RunID: row.RunID, Revision: row.Revision, PolicyBookmark: row.PolicyBookmark}
		cache.byRun[row.RunID] = watchBookmark{version: version, runBucket: row.RunBucket, serviceBucket: row.ServiceBucket,
			global: versions[0], run: versions[1+row.RunBucket], service: versions[1+row.ServiceBucket]}
		if version.Revision < 0 || version != seen[row.RunID] {
			changed = append(changed, version)
		}
	}
	return changed, nil
}
