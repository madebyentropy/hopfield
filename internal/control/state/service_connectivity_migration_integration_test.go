package state

import (
	"fmt"
	"io/fs"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/jackc/pgx/v5/stdlib"
	"github.com/madebyentropy/tnl/internal/naming"
	"github.com/madebyentropy/tnl/internal/observability"
	"github.com/pressly/goose/v3"
)

func TestIntegrationServiceConnectivityMigrationPreservesRuntimeGrants(t *testing.T) {
	for _, version := range []int64{1, 8} {
		t.Run(fmt.Sprintf("from-v%d", version), func(t *testing.T) {
			testServiceConnectivityMigrationRuntimeGrants(t, version)
		})
	}
}

func testServiceConnectivityMigrationRuntimeGrants(t *testing.T, version int64) {
	ctx := t.Context()
	directURL := newDisposableControlStateDatabaseURL(t, "connectivity_migration")
	config, err := parseDirectConfig(directURL)
	if err != nil {
		t.Fatal(err)
	}
	owner := stdlib.OpenDB(*config)
	t.Cleanup(func() { _ = owner.Close() })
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
	if _, err := provider.UpTo(ctx, version); err != nil {
		t.Fatal(err)
	}
	if _, err := owner.ExecContext(ctx, `INSERT INTO control.identities
		(id,kind,display_name,created_at,updated_at) VALUES ('connectivity-upgrade','authority','before',now(),now())`); err != nil {
		t.Fatal(err)
	}
	runtimeURL := rollingMigrationRuntimeURL(t, owner, directURL, config.Database+"_runtime")
	oldPool, err := pgxpool.New(ctx, runtimeURL)
	if err != nil {
		t.Fatal(err)
	}
	defer oldPool.Close()
	read := func(pool *pgxpool.Pool, want string) {
		t.Helper()
		var name string
		if err := pool.QueryRow(ctx, `SELECT display_name FROM control.identities WHERE id=$1`, "connectivity-upgrade").Scan(&name); err != nil || name != want {
			t.Fatal("populated old-schema row changed or old prepared read failed", err, name)
		}
	}
	read(oldPool, "before")
	if err := Migrate(ctx, directURL); err != nil {
		t.Fatal(err)
	}
	read(oldPool, "before")
	if _, err := oldPool.Exec(ctx, `UPDATE control.identities SET display_name='after',updated_at=now() WHERE id=$1`, "connectivity-upgrade"); err != nil {
		t.Fatal("old writer failed after migration", err)
	}
	database, err := Open(ctx, runtimeURL, testStorageKey, "", naming.ManagedURLModeGenerated)
	if err != nil {
		t.Fatal(err)
	}
	defer database.Close()
	read(database.pool, "after")
	metrics := observability.New("control")
	defer metrics.Shutdown(ctx)
	now := time.Now().UTC().Truncate(time.Second)
	fixture := servicePublicationFixtureWithDatabase(t, database, now)
	installPrivateTestCertificate(t, database, fixture.prepared, fixture.run, now)
	fixture.readyConnections(t, now)
	if err := database.RefreshServiceConnectivity(ctx, metrics, now); err != nil {
		t.Fatal("migrated runtime role cannot collect connectivity", err)
	}
	if err := database.CloseServiceRun(ctx, fixture.service.ID, fixture.run.RunID, fixture.run.Token, now.Add(time.Second)); err != nil {
		t.Fatal(err)
	}
	if err := database.RefreshServiceConnectivity(ctx, metrics, now.Add(time.Second)); err != nil {
		t.Fatal("runtime cannot retire ended connectivity observations", err)
	}
	if err := database.Readiness(ctx); err != nil {
		t.Fatal(err)
	}
	var owns bool
	if err := database.pool.QueryRow(ctx, `SELECT tableowner=current_user FROM pg_tables
		WHERE schemaname='control' AND tablename='service_connectivity_collection'`).Scan(&owns); err != nil || owns {
		t.Fatal("runtime unexpectedly owns the monitoring table", err)
	}
	var excess bool
	if err := database.pool.QueryRow(ctx, `SELECT has_table_privilege(current_user,
		'control.service_connectivity_collection','INSERT,DELETE')`).Scan(&excess); err != nil || excess {
		t.Fatal("collector can insert or delete the singleton", err)
	}
}
