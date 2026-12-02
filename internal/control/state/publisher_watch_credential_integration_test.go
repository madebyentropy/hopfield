package state

import (
	"context"
	"crypto/rand"
	"database/sql"
	"fmt"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/stdlib"
	"github.com/madebyentropy/tnl/internal/testutil"
)

func TestIntegrationPublisherWatchCredentialWaitPreservesDeadlineAndCleanup(t *testing.T) {
	for _, ordinary := range []bool{false, true} {
		for _, credential := range []string{"identity", "grant", "key"} {
			for _, completion := range []string{"expire", "cancel"} {
				t.Run(fmt.Sprintf("ordinary=%t/%s/%s", ordinary, credential, completion), func(t *testing.T) {
					f := newServicePublicationFixture(t)
					owner := f.database
					ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
					defer cancel()
					config := owner.pool.Config().ConnConfig.Copy()
					sqlDB := stdlib.OpenDB(*config)
					t.Cleanup(func() { _ = sqlDB.Close() })
					role := "watch_runtime_" + rand.Text()
					url := rollingMigrationRuntimeURL(t, sqlDB, owner.pool.Config().ConnString(), role)
					if *workflowPooler {
						url = testutil.PooledPostgresDatabaseRoleURL(t, url)
					}
					reader, err := (PoolConfig{URL: url, DisablePreparedStatements: ordinary}).Open(ctx, testStorageKey, "", owner.managedURLMode)
					if err != nil {
						t.Fatal(err)
					}
					defer reader.Close()
					var user string
					var schemaWriter bool
					if err := reader.pool.QueryRow(ctx, `SELECT current_user,has_schema_privilege(current_user,'control','CREATE')`).Scan(&user, &schemaWriter); err != nil || user != role || schemaWriter {
						t.Fatal("watch did not use the restricted runtime login", user, schemaWriter, err)
					}
					watch := func(call context.Context) error {
						return reader.AuthorizeConnectorPeerWatch(call, f.service.ID, f.run.RunID, f.run.RunNumber, f.run.Token, time.Now())
					}
					if err := watch(ctx); err != nil {
						t.Fatal("runtime role could not authorize before the credential wait", err)
					}
					var previous sql.NullTime
					if err := owner.pool.QueryRow(ctx, `SELECT expires_at FROM control.publisher_grants WHERE id=$1`, f.publisher.GrantID).Scan(&previous); err != nil {
						t.Fatal(err)
					}
					until := time.Now().Add(time.Second)
					if completion == "expire" {
						if _, err := owner.pool.Exec(ctx, `UPDATE control.publisher_grants SET expires_at=$2 WHERE id=$1`, f.publisher.GrantID, until); err != nil {
							t.Fatal(err)
						}
					}
					gate, err := owner.pool.Begin(ctx)
					if err != nil {
						t.Fatal(err)
					}
					defer rollbackTestTransaction(t, gate)
					table, id := "publisher_identities", f.publisher.ID
					if credential == "grant" {
						table, id = "publisher_grants", f.publisher.GrantID
					} else if credential == "key" {
						table, id = "publisher_identity_keys", f.publisher.KeyID
					}
					if _, err := gate.Exec(ctx, `SELECT id FROM control.`+table+` WHERE id=$1 FOR UPDATE`, id); err != nil {
						t.Fatal(err)
					}
					call, stop := context.WithCancel(ctx)
					defer stop()
					workers := newIntegrationWorkers(t, cancel)
					defer workers.stop()
					done := make(chan error, 1)
					workers.Go(func() { done <- watch(call) })
					waitForPostgresBlock(t, ctx, owner, int32(gate.Conn().PgConn().PID()), done)
					if completion == "cancel" {
						stop()
					} else {
						timer := time.NewTimer(time.Until(until.Add(50 * time.Millisecond)))
						defer timer.Stop()
						select {
						case <-timer.C:
						case <-ctx.Done():
							t.Fatal(ctx.Err())
						}
						if err := gate.Commit(ctx); err != nil {
							t.Fatal(err)
						}
					}
					err = awaitIntegrationResult(t, ctx, done)
					if completion == "cancel" {
						assertPublisherRevocationInterruption(t, err, context.Canceled)
						if err := gate.Rollback(ctx); err != nil {
							t.Fatal(err)
						}
					} else {
						requireRestoredOnlyError(t, err, ErrServiceAccess)
					}
					// restoring only the fixture deadline proves that the failed
					// authorization left no lock or partial credential mutation.
					if _, err := owner.pool.Exec(ctx, `UPDATE control.publisher_grants SET expires_at=$2 WHERE id=$1`, f.publisher.GrantID, previous); err != nil {
						t.Fatal(err)
					}
					if err := watch(ctx); err != nil {
						t.Fatal("watch could not recover after the failed attempt", err)
					}
					// pgx destroys canceled connections asynchronously. joining
					// the pool proves cleanup instead of racing its counters.
					reader.Close()
					if reader.pool.Stat().AcquiredConns() != 0 {
						t.Fatal("failed watch retained its database connection")
					}
				})
			}
		}
	}
}
