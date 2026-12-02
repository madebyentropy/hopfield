package state

import (
	"context"
	"fmt"
	"slices"
	"testing"

	"github.com/jackc/pgx/v5"
	"github.com/madebyentropy/tnl/internal/control/state/controlstatedb"
	"github.com/madebyentropy/tnl/internal/observability/serviceaudit"
)

func TestIntegrationChangePublicationSchedulingMigration(t *testing.T) {
	for _, prior := range []int64{8, 9} {
		t.Run(fmt.Sprintf("from-v%d", prior), func(t *testing.T) {
			// the shared populated-upgrade proof keeps the previous prepared
			// pool open, uses a separate runtime role, and exercises old writes.
			checkPopulatedDNSSchemaUpgrade(t, prior)
		})
	}
}

func TestIntegrationChangePublicationSchedulesBatchesOnce(t *testing.T) {
	f := newServicePublicationFixture(t)
	ctx := t.Context()
	tx, err := f.database.pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer rollbackTestTransaction(t, tx)
	if _, err := tx.Exec(ctx, `SET LOCAL track_functions='all'`); err != nil {
		t.Fatal(err)
	}
	insert := func(count int) []string {
		t.Helper()
		events := make([]serviceaudit.Event, count)
		ids := make([]string, count)
		for i := range events {
			ids[i] = serviceaudit.NewID()
			events[i] = serviceaudit.Event{ID: ids[i], TeamID: f.service.TeamID, ServiceID: f.service.ID,
				ServiceKind: "service", EventType: "apply", OccurredAt: f.now}
		}
		result, err := insertServiceAuditBatch(ctx, tx, events, f.now)
		if err != nil || result.Accepted != count {
			t.Fatal("audit batch did not insert every event", result, err)
		}
		return ids
	}
	ids := insert(256)
	calls := func(function string, want int64) {
		t.Helper()
		var got int64
		if err := tx.QueryRow(ctx, `SELECT COALESCE((SELECT calls FROM pg_stat_xact_user_functions
			WHERE funcid=to_regprocedure('control.'||$1||'()')),0)`, function).Scan(&got); err != nil || got != want {
			t.Fatal("publication did per-event callback work", function, got, want, err)
		}
	}
	calls("queue_service_audit_cursor", 0)
	assertScheduledChanges(t, ctx, tx, 0, 0)
	calls("publish_pending_changes", 0)
	for range 2 {
		if _, err := tx.Exec(ctx, `SELECT control.queue_change_publication('read_dependency',ARRAY['ingress','-1'])`); err != nil {
			t.Fatal("repeated invalidation failed", err)
		}
	}
	assertScheduledChanges(t, ctx, tx, 0, 1)
	if err := controlstatedb.New(tx).FlushChangePublications(ctx); err != nil {
		t.Fatal(err)
	}
	assertScheduledChanges(t, ctx, tx, 0, 0)
	calls("publish_pending_changes", 1)
	// constraints remain immediate. audit batches need no publication work;
	// registered-key changes must still publish their recursive invalidations.
	ids = append(ids, insert(3)...)
	assertScheduledChanges(t, ctx, tx, 0, 0)
	calls("publish_pending_changes", 1)
	if _, err := tx.Exec(ctx, `SELECT control.queue_change_publication('registered_key',ARRAY[$1,'',''])`, f.service.TeamID); err != nil {
		t.Fatal(err)
	}
	calls("publish_pending_changes", 2)
	assertScheduledChanges(t, ctx, tx, 0, 0)
	// a no-op statement must not recurse while trying to schedule an empty batch.
	if _, err := tx.Exec(ctx, `INSERT INTO control.pending_change_publications
		SELECT * FROM control.pending_change_publications WHERE false`); err != nil {
		t.Fatal(err)
	}
	calls("publish_pending_changes", 2)
	if _, err := tx.Exec(ctx, `SET CONSTRAINTS ALL DEFERRED`); err != nil {
		t.Fatal(err)
	}
	ids = append(ids, insert(2)...)
	assertScheduledChanges(t, ctx, tx, 0, 0)
	var before int64
	if err := tx.QueryRow(ctx, `SELECT COALESCE(sum(revision),0) FROM control.read_dependency_versions
		WHERE topic='watch'`).Scan(&before); err != nil {
		t.Fatal(err)
	}
	// after returning to deferred mode, a whole batch of watch changes must
	// schedule one callback again, and every bucket must survive that flush.
	if _, err := tx.Exec(ctx, `INSERT INTO control.pending_change_publications(transaction_id,kind,scope)
		SELECT pg_current_xact_id(),'read_dependency',ARRAY['watch',n::text]
		FROM generate_series(0,255) n`); err != nil {
		t.Fatal(err)
	}
	assertScheduledChanges(t, ctx, tx, 0, 1)
	calls("publish_pending_changes", 2)
	if err := tx.Commit(ctx); err != nil {
		t.Fatal(err)
	}
	var after int64
	if err := f.database.pool.QueryRow(ctx, `SELECT COALESCE(sum(revision),0) FROM control.read_dependency_versions
		WHERE topic='watch'`).Scan(&after); err != nil || after != before+256 {
		t.Fatal("deferred flush lost or repeated watch invalidations", before, after, err)
	}
	var stored []string
	if err := f.database.pool.QueryRow(ctx, `SELECT array_agg(id ORDER BY cursor)
		FROM control.service_audit_events WHERE id=ANY($1::text[])`, ids).Scan(&stored); err != nil || !slices.Equal(stored, ids) {
		t.Fatal("flushes changed batch order or lost committed events", err)
	}
	assertScheduledChanges(t, ctx, f.database.pool, 0, 0)
}

func TestIntegrationChangePublicationSavepoints(t *testing.T) {
	for _, parentFirst := range []bool{false, true} {
		for _, flushChild := range []bool{false, true} {
			t.Run(map[bool]string{false: "child-first", true: "parent-first"}[parentFirst]+"/"+
				map[bool]string{false: "deferred", true: "flushed"}[flushChild], func(t *testing.T) {
				f := newServicePublicationFixture(t)
				ctx := t.Context()
				tx, err := f.database.pool.Begin(ctx)
				if err != nil {
					t.Fatal(err)
				}
				defer rollbackTestTransaction(t, tx)
				var before int64
				if err := tx.QueryRow(ctx, `SELECT COALESCE((SELECT revision FROM control.read_dependency_versions
					WHERE topic='watch' AND bucket=0),0)`).Scan(&before); err != nil {
					t.Fatal(err)
				}
				insert := func(target pgx.Tx) string {
					t.Helper()
					id := serviceaudit.NewID()
					if err := insertServiceAudit(ctx, target, serviceaudit.Event{ID: id, TeamID: f.service.TeamID,
						ServiceID: f.service.ID, ServiceKind: "service", EventType: "apply", OccurredAt: f.now}, f.now); err != nil {
						t.Fatal(err)
					}
					if _, err := target.Exec(ctx, `SELECT control.queue_change_publication('read_dependency',ARRAY['watch','0'])`); err != nil {
						t.Fatal(err)
					}
					return id
				}
				var want []string
				if parentFirst {
					want = append(want, insert(tx))
				}
				child, err := tx.Begin(ctx)
				if err != nil {
					t.Fatal(err)
				}
				discarded := insert(child)
				if flushChild {
					if err := controlstatedb.New(child).FlushChangePublications(ctx); err != nil {
						t.Fatal(err)
					}
				}
				if err := child.Rollback(ctx); err != nil {
					t.Fatal(err)
				}
				if parentFirst {
					assertScheduledChanges(t, ctx, tx, 0, 1)
				} else {
					assertScheduledChanges(t, ctx, tx, 0, 0)
				}
				want = append(want, insert(tx))
				if err := controlstatedb.New(tx).FlushChangePublications(ctx); err != nil {
					t.Fatal(err)
				}
				assertScheduledChanges(t, ctx, tx, 0, 0)
				if err := tx.Commit(ctx); err != nil {
					t.Fatal(err)
				}
				var after int64
				if err := f.database.pool.QueryRow(ctx, `SELECT revision FROM control.read_dependency_versions
					WHERE topic='watch' AND bucket=0`).Scan(&after); err != nil || after != before+1 {
					t.Fatal("savepoint rollback lost or repeated a watch invalidation", before, after, err)
				}
				var got []string
				if err := f.database.pool.QueryRow(ctx, `SELECT array_agg(id ORDER BY cursor)
					FROM control.service_audit_events WHERE id=ANY($1::text[]) OR id=$2`, want, discarded).
					Scan(&got); err != nil || !slices.Equal(got, want) {
					t.Fatal("savepoint rollback lost or retained publication work", got, want, err)
				}
				assertScheduledChanges(t, ctx, f.database.pool, 0, 0)
			})
		}
	}
}

func assertScheduledChanges(t *testing.T, ctx context.Context, database controlstatedb.DBTX, audit, scheduled int) {
	t.Helper()
	var gotAudit, gotScheduled, total int
	if err := database.QueryRow(ctx, `SELECT count(*) FILTER (WHERE kind='audit'),
		count(*) FILTER (WHERE kind='publishing' AND scope=ARRAY['scheduled']), count(*)
		FROM control.pending_change_publications`).
		Scan(&gotAudit, &gotScheduled, &total); err != nil || gotAudit != audit || gotScheduled != scheduled ||
		audit == 0 && scheduled == 0 && total != 0 {
		t.Fatal("incorrect pending audit or scheduled transaction count", gotAudit, audit, gotScheduled, scheduled, total, err)
	}
}
