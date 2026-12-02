package state

import (
	"context"
	"errors"
	"fmt"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/stdlib"
	"github.com/madebyentropy/tnl/internal/naming"
	"github.com/madebyentropy/tnl/internal/testutil"
)

func TestIntegrationPublisherRevocationRuntimeRole(t *testing.T) {
	for _, ordinary := range []bool{false, true} {
		for _, controls := range []int{1, 2} {
			t.Run(fmt.Sprintf("ordinary=%t/controls=%d", ordinary, controls), func(t *testing.T) {
				owner, directURL, now := newControlStateIntegrationDatabaseWithURL(t, "publisher_revocation_role")
				first := servicePublicationFixtureWithDatabase(t, owner, now)
				second := first.sibling(t, "runtime-role-grant", now)
				second.start(t, "runtime-role-grant", now)
				actor := first.actor(t)
				config, err := parseDirectConfig(directURL)
				if err != nil {
					t.Fatal(err)
				}
				sqlDB := stdlib.OpenDB(*config)
				t.Cleanup(func() { _ = sqlDB.Close() })
				role := config.Database + "_runtime"
				runtimeURL := rollingMigrationRuntimeURL(t, sqlDB, directURL, role)
				if *workflowPooler {
					runtimeURL = testutil.PooledPostgresDatabaseRoleURL(t, runtimeURL)
				}
				ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
				defer cancel()
				invalid, err := pgx.ParseConfig(runtimeURL)
				if err != nil {
					t.Fatal(err)
				}
				invalid.Password = "incorrect-runtime-role-password"
				connection, err := pgx.ConnectConfig(ctx, invalid)
				if connection != nil {
					_ = connection.Close(ctx)
				}
				var denied *pgconn.PgError
				wantDenial := "28P01"
				if *workflowPooler {
					// the pinned pooler reports failed client SASL as a
					// protocol rejection, not PostgreSQL's password code.
					wantDenial = "08P01"
				}
				if connection != nil || !errors.As(err, &denied) || denied.Code != wantDenial {
					t.Fatal("runtime role login did not reject an incorrect password", err)
				}
				databases := make([]*Database, controls)
				for index := range databases {
					d, err := (PoolConfig{URL: runtimeURL, DisablePreparedStatements: ordinary}).Open(ctx,
						testStorageKey, "", naming.ManagedURLModeGenerated)
					if err != nil {
						t.Fatal(err)
					}
					t.Cleanup(d.Close)
					databases[index] = d
					var current string
					var canCreate bool
					if err := d.pool.QueryRow(ctx,
						`SELECT current_user,has_schema_privilege(current_user,'control','CREATE')`).Scan(&current, &canCreate); err != nil || current != role || canCreate {
						t.Fatal("serving connection lost its explicit runtime role or gained schema authority", err)
					}
				}
				workers := newIntegrationWorkers(t, cancel)
				defer workers.stop()
				identity, grant := make(chan error, 1), make(chan error, 1)
				workers.Go(func() {
					identity <- databases[0].RevokePublisherIdentity(ctx, first.service.TeamID,
						first.publisher.ID, actor, now)
				})
				workers.Go(func() {
					grant <- databases[controls-1].RevokePublisherGrant(ctx, second.service.TeamID,
						second.publisher.ID, second.publisher.GrantID, actor, now)
				})
				for _, done := range []<-chan error{identity, grant} {
					if err := awaitIntegrationResult(t, ctx, done); err != nil {
						t.Fatal("runtime role could not commit publisher revocation", err)
					}
				}
				for _, fixture := range []servicePublicationFixture{first, second} {
					if err := databases[0].AuthorizeConnectorPeerWatch(ctx, fixture.service.ID, fixture.run.RunID,
						fixture.run.RunNumber, fixture.run.Token, now); !errors.Is(err, ErrServiceAccess) {
						t.Fatal("runtime role revocation left a run authorized", err)
					}
					var count int
					if err := databases[0].pool.QueryRow(ctx, `SELECT count(*) FROM control.service_audit_events
						WHERE publisher_identity_id=$1 AND event_type='publisher.revoke' AND cursor IS NOT NULL`,
						fixture.publisher.ID).Scan(&count); err != nil || count == 0 {
						t.Fatal("runtime role acknowledged without durable revocation audit", count, err)
					}
				}
				t.Logf("runtime_role_verified=true schema_create_allowed=false controls=%d ordinary=%t transaction_pooler=%t wrong_password_sqlstate=%s",
					controls, ordinary, *workflowPooler, wantDenial)
				workers.Wait()
			})
		}
	}
}
