package state

import (
	"database/sql"
	"errors"
	"io/fs"
	"path/filepath"
	"sync"
	"sync/atomic"
	"testing"
	"testing/fstest"
	"time"
)

func TestReportingNoticeIsSharedAcrossProcessesAndRestarts(t *testing.T) {
	root := filepath.Join(t.TempDir(), "state")
	first, second := openFileDatabase(t, root), openFileDatabase(t, root)
	var notices atomic.Int64
	show := func() error { notices.Add(1); return nil }
	var workers sync.WaitGroup
	for i := range 20 {
		workers.Go(func() {
			db := first
			if i%2 == 0 {
				db = second
			}
			if err := db.ShowTelemetryNotice(t.Context(), show); err != nil {
				t.Error(err)
			}
		})
	}
	workers.Wait()
	reopened := openFileDatabase(t, root)
	if err := reopened.ShowTelemetryNotice(t.Context(), show); err != nil {
		t.Fatal(err)
	}
	if notices.Load() != 1 {
		t.Fatalf("notices = %d", notices.Load())
	}
	var receipts int
	if err := reopened.db.QueryRow("SELECT count(*) FROM telemetry_notices WHERE version=1").Scan(&receipts); err != nil || receipts != 2 {
		t.Fatal("disclosure did not cover both reporting paths", receipts, err)
	}
}

func TestReportingNoticeCompletesOldReceiptsAndRetriesFailedOutput(t *testing.T) {
	for _, previous := range []string{"none", "minimal", "usage", "both"} {
		t.Run(previous, func(t *testing.T) {
			db := openFileDatabase(t, filepath.Join(t.TempDir(), "state"))
			for _, mode := range []string{"minimal", "usage"} {
				if previous == mode || previous == "both" {
					if _, err := db.db.Exec("INSERT INTO telemetry_notices(mode,version) VALUES(?,1)", mode); err != nil {
						t.Fatal(err)
					}
				}
			}
			failed := errors.New("output closed")
			err := db.ShowTelemetryNotice(t.Context(), func() error { return failed })
			if previous == "both" {
				if err != nil {
					t.Fatal("already disclosed policy printed again", err)
				}
				return
			}
			if !errors.Is(err, failed) {
				t.Fatal("lost failed disclosure", err)
			}
			notices := 0
			for range 2 {
				if err := db.ShowTelemetryNotice(t.Context(), func() error { notices++; return nil }); err != nil {
					t.Fatal(err)
				}
			}
			if notices != 1 {
				t.Fatal("failed notice was not retried exactly once", notices)
			}
		})
	}
}

func TestReportingClaimsAreAtomicAcrossDatabaseHandles(t *testing.T) {
	root := filepath.Join(t.TempDir(), "state")
	first := openFileDatabase(t, root)
	second := openFileDatabase(t, root)
	var claims atomic.Int64
	var workers sync.WaitGroup
	for i := range 20 {
		workers.Go(func() {
			db := first
			if i%2 == 0 {
				db = second
			}
			ok, err := db.ClaimTelemetryActivity(t.Context(), "self_hosted", false, time.Now(), 0)
			if err != nil {
				t.Error(err)
			}
			if ok {
				claims.Add(1)
			}
		})
	}
	workers.Wait()
	if claims.Load() != 1 {
		t.Fatal("daily claims", claims.Load())
	}
	for _, category := range []struct {
		kind string
		ci   bool
	}{{"hosted", false}, {"hosted", true}, {"self_hosted", true}} {
		if ok, err := second.ClaimTelemetryActivity(t.Context(), category.kind, category.ci, time.Now(), 0); err != nil || !ok {
			t.Fatal("independent reporting context lost its daily attempt", category, ok, err)
		}
	}
	if ok, err := first.ClaimTelemetryActivity(t.Context(), "self_hosted", false, time.Now().Add(-24*time.Hour), 0); err != nil || ok {
		t.Fatal("clock rollback reopened a daily attempt", ok, err)
	}
	if err := first.SetTelemetryEnabled(t.Context(), false); err != nil {
		t.Fatal(err)
	}
	if ok, err := first.ClaimTelemetryActivity(t.Context(), "hosted", true, time.Now(), 0); err != nil || ok {
		t.Fatal("old preference admitted activity", ok, err)
	}
}

func TestReportingMigrationPreservesIdentityPreferenceAndCredentials(t *testing.T) {
	db, err := sql.Open("sqlite", ":memory:")
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	db.SetMaxOpenConns(1)
	baseline, err := migrationFiles.ReadFile("migrations/00001_schema.sql")
	if err != nil {
		t.Fatal(err)
	}
	if err := migrateClientSQLite(t.Context(), db, fstest.MapFS{"00001_schema.sql": &fstest.MapFile{Data: baseline}}, 1); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(`UPDATE installation_settings SET installation_id='inst_0123456789abcdefghijkl',telemetry_enabled=0;
		INSERT INTO telemetry_outbox(event_id,created_at,event_json,telemetry_epoch) VALUES('tev_0123456789abcdefghijkl',1,'{}',0);
		INSERT INTO publisher_job_registry(id,jobs_ciphertext,updated_at) VALUES(1,x'010203',1);`); err != nil {
		t.Fatal(err)
	}
	all, err := fs.Sub(migrationFiles, "migrations")
	if err != nil {
		t.Fatal(err)
	}
	if err := migrateClientSQLite(t.Context(), db, all, schemaVersion); err != nil {
		t.Fatal(err)
	}
	var id string
	var enabled, events int
	var credential []byte
	if err := db.QueryRow(`SELECT installation_id,telemetry_enabled FROM installation_settings`).Scan(&id, &enabled); err != nil {
		t.Fatal(err)
	}
	if err := db.QueryRow(`SELECT jobs_ciphertext FROM publisher_job_registry`).Scan(&credential); err != nil {
		t.Fatal(err)
	}
	if err := db.QueryRow(`SELECT count(*) FROM telemetry_outbox`).Scan(&events); err != nil {
		t.Fatal(err)
	}
	if id != "inst_0123456789abcdefghijkl" || enabled != 0 || string(credential) != "\x01\x02\x03" || events != 0 {
		t.Fatal("migration changed protected state or kept unclassified events")
	}
}
