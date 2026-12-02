package state

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/stdlib"
	"github.com/pressly/goose/v3"
)

func TestIntegrationChangePublicationMigrationWaitIsBounded(t *testing.T) {
	for _, prior := range []int64{9, 10} {
		t.Run(fmt.Sprintf("from-v%d", prior), func(t *testing.T) {
			checkChangePublicationMigrationWait(t, prior)
		})
	}
}

func checkChangePublicationMigrationWait(t *testing.T, prior int64) {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	directURL := newDisposableControlStateDatabaseURL(t, "publication_migration_wait")
	config, err := parseDirectConfig(directURL)
	if err != nil {
		t.Fatal(err)
	}
	owner := stdlib.OpenDB(*config)
	defer owner.Close()
	if err := ensureMigrationLock(ctx, owner); err != nil {
		t.Fatal(err)
	}
	files, err := fs.Sub(migrationFiles, "migrations")
	if err != nil {
		t.Fatal(err)
	}
	provider, err := goose.NewProvider(goose.DialectPostgres, owner, files,
		goose.WithTableName(versionTable), goose.WithDisableGlobalRegistry(true))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := provider.UpTo(ctx, prior); err != nil {
		t.Fatal(err)
	}
	previous, err := pgx.Connect(ctx, directURL)
	if err != nil {
		t.Fatal(err)
	}
	defer previous.Close(ctx)
	var initial int64
	if err := previous.QueryRow(ctx, `SELECT COALESCE((SELECT revision FROM control.read_dependency_versions
		WHERE topic=$1 AND bucket=-1),0)`, "ingress").Scan(&initial); err != nil {
		t.Fatal(err)
	}
	tx, err := previous.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer rollbackTestTransaction(t, tx)
	if _, err := tx.Exec(ctx, `SELECT control.queue_change_publication('read_dependency',ARRAY['ingress','-1'])`); err != nil {
		t.Fatal(err)
	}
	if prior == 10 {
		if _, err := tx.Exec(ctx, `LOCK TABLE control.service_audit_events IN ROW EXCLUSIVE MODE`); err != nil {
			t.Fatal(err)
		}
	}
	// an old writer holds the table while its deferred work is still pending.
	// migration must fail at its lock bound without disturbing that writer.
	err = Migrate(ctx, directURL)
	var blocked *pgconn.PgError
	if !errors.As(err, &blocked) || blocked.Code != "55P03" {
		t.Fatal("migration did not retain its bounded DDL lock wait", err)
	}
	// from v9, the independent index migration completes before the blocked
	// transactional migration. v11 must remain unapplied in both cases.
	if version, err := readSchemaVersion(ctx, previous); err != nil || version != 10 {
		t.Fatal("failed publication migration changed its applied prefix", version, err)
	}
	if err := tx.Commit(ctx); err != nil {
		t.Fatal("failed migration broke the waiting old writer", err)
	}
	var revision int64
	if err := previous.QueryRow(ctx, `SELECT revision FROM control.read_dependency_versions
		WHERE topic=$1 AND bucket=-1`, "ingress").Scan(&revision); err != nil || revision != initial+1 {
		t.Fatal("old writer lost or repeated its publication", revision, err)
	}
	if err := Migrate(ctx, directURL); err != nil {
		t.Fatal("migration did not recover after the old transaction completed", err)
	}
	if err := previous.QueryRow(ctx, `SELECT revision FROM control.read_dependency_versions
		WHERE topic=$1 AND bucket=-1`, "ingress").Scan(&revision); err != nil || revision != initial+1 {
		t.Fatal("old prepared read changed across the successful migration", revision, err)
	}
}
