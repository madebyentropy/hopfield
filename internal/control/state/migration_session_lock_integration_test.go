package state

import (
	"context"
	"database/sql"
	"errors"
	"testing"
	"time"
)

func TestIntegrationMigrationSessionGuardCancellation(t *testing.T) {
	for _, guard := range []string{"session", "previous-row"} {
		t.Run(guard, func(t *testing.T) {
			owner, directURL, _, previous := publisherHistoryMigrationFixture(t, 8)
			ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
			defer cancel()
			workers := newIntegrationWorkers(t, cancel)
			defer workers.stop()
			held, err := previous.Begin(ctx)
			if err != nil {
				t.Fatal(err)
			}
			defer rollbackTestTransaction(t, held)
			query := `SELECT id FROM control.schema_migration_lock WHERE id=1 FOR UPDATE`
			if guard == "session" {
				query = `SELECT pg_advisory_lock(hashtextextended('tnl:schema-migration',0))`
			}
			if _, err := held.Exec(ctx, query); err != nil {
				t.Fatal(err)
			}
			released := false
			if guard == "session" {
				defer func() {
					if released {
						return
					}
					cleanup, stop := context.WithTimeout(context.Background(), 5*time.Second)
					defer stop()
					if _, err := held.Exec(cleanup, `SELECT pg_advisory_unlock(hashtextextended('tnl:schema-migration',0))`); err != nil {
						t.Error("release fixture session lock", err)
					}
				}()
			}
			calling, stop := context.WithCancel(ctx)
			defer stop()
			done := make(chan error, 1)
			workers.Go(func() { done <- Migrate(calling, directURL) })
			if guard == "session" {
				waitForMigrationQuery(t, ctx, owner, migrationSessionTryLockSQL, done)
			} else {
				waitForPostgresBlock(t, ctx, &Database{pool: previous},
					int32(held.Conn().PgConn().PID()), done)
			}
			if version, err := readSchemaVersion(ctx, previous); err != nil || version != 8 {
				t.Fatal("migration changed schema before owning both guards", version, err)
			}
			stop()
			if err := awaitIntegrationResult(t, ctx, done); !errors.Is(err, context.Canceled) {
				t.Fatal("migration lost cancellation while waiting for its guard", err)
			}
			if guard == "session" {
				if _, err := held.Exec(ctx, `SELECT pg_advisory_unlock(hashtextextended('tnl:schema-migration',0))`); err != nil {
					t.Fatal(err)
				}
				released = true
			}
			if err := held.Rollback(ctx); err != nil {
				t.Fatal(err)
			}
			if err := Migrate(ctx, directURL); err != nil {
				t.Fatal("canceled migrator leaked its session or row guard", err)
			}
			assertPublisherHistoryIndexes(t, previous)
		})
	}
}

func TestIntegrationMigrationSessionGuardSerializesConcurrentBuilds(t *testing.T) {
	owner, directURL, _, previous := publisherHistoryMigrationFixture(t, 10)
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	workers := newIntegrationWorkers(t, cancel)
	defer workers.stop()
	held, err := previous.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer rollbackTestTransaction(t, held)
	if _, err := held.Exec(ctx, `LOCK TABLE control.publisher_identity_keys IN ROW EXCLUSIVE MODE`); err != nil {
		t.Fatal(err)
	}
	first, second := make(chan error, 1), make(chan error, 1)
	workers.Go(func() { first <- Migrate(ctx, directURL) })
	waitForMigrationQuery(t, ctx, owner, "CREATE INDEX CONCURRENTLY publisher_identity_keys_public_key_lookup%", first)
	workers.Go(func() { second <- Migrate(ctx, directURL) })
	waitForMigrationQuery(t, ctx, owner, migrationSessionTryLockSQL, second)
	checkPreviousPublisherHistoryLookups(t, previous)
	// both migration attempts leave the old writer usable.
	if _, err := held.Exec(ctx, `UPDATE control.publisher_identity_keys SET retired_at=retired_at WHERE id='old-key'`); err != nil {
		t.Fatal("concurrent migration blocked the old writer", err)
	}
	if err := held.Commit(ctx); err != nil {
		t.Fatal(err)
	}
	for _, done := range []<-chan error{first, second} {
		if err := awaitIntegrationResult(t, ctx, done); err != nil {
			t.Fatal("serialized concurrent migration failed", err)
		}
	}
	assertPublisherHistoryIndexes(t, previous)
	var applied int
	if err := previous.QueryRow(ctx, `SELECT count(*) FROM control.goose_db_version WHERE version_id=11 AND is_applied`).Scan(&applied); err != nil || applied != 1 {
		t.Fatal("competing migrators changed migration history", applied, err)
	}
}

func waitForMigrationQuery(t *testing.T, ctx context.Context, owner *sql.DB, query string, done <-chan error) int32 {
	t.Helper()
	tick := time.NewTicker(time.Millisecond)
	defer tick.Stop()
	for {
		var pid int32
		err := owner.QueryRowContext(ctx, `SELECT pid FROM pg_stat_activity
			WHERE datname=current_database() AND query LIKE $1 AND
				(wait_event_type='Lock' OR query=$2 AND state='idle'
					AND backend_xmin IS NULL AND xact_start IS NULL)`,
			query, migrationSessionTryLockSQL).Scan(&pid)
		if err == nil {
			return pid
		}
		if !errors.Is(err, sql.ErrNoRows) {
			t.Fatal(err)
		}
		select {
		case err := <-done:
			t.Fatal("migration returned before its expected lock wait", query, err)
		case <-ctx.Done():
			t.Fatal(ctx.Err())
		case <-tick.C:
		}
	}
}
