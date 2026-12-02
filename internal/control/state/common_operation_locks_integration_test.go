package state

import (
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/stdlib"
	"github.com/madebyentropy/tnl/internal/control/state/controlstatedb"
	"github.com/madebyentropy/tnl/internal/naming"
	"github.com/madebyentropy/tnl/internal/testutil"
)

func commonOperationCallers(t *testing.T, owner *Database, ordinary bool) [2]*Database {
	t.Helper()
	direct := owner.pool.Config().ConnString()
	config := owner.pool.Config().ConnConfig.Copy()
	sqlDB := stdlib.OpenDB(*config)
	t.Cleanup(func() { _ = sqlDB.Close() })
	role := config.Database + "_runtime"
	url := rollingMigrationRuntimeURL(t, sqlDB, direct, role)
	if *workflowPooler {
		url = testutil.PooledPostgresDatabaseRoleURL(t, url)
	}
	var callers [2]*Database
	for index := range callers {
		d, err := (PoolConfig{URL: url, DisablePreparedStatements: ordinary}).Open(t.Context(),
			testStorageKey, "", naming.ManagedURLModeGenerated)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(d.Close)
		if err := d.ConfigureServiceRunLease(45 * time.Second); err != nil {
			t.Fatal(err)
		}
		var current string
		var canCreate bool
		if err := d.pool.QueryRow(t.Context(), `SELECT current_user,has_schema_privilege(current_user,'control','CREATE')`).
			Scan(&current, &canCreate); err != nil || current != role || canCreate {
			t.Fatal("common operation lost its runtime role or gained schema authority", current, canCreate, err)
		}
		callers[index] = d
	}
	return callers
}

func TestIntegrationPreviewAndGrantWaitsAllowSiblingRenewal(t *testing.T) {
	for _, ordinary := range []bool{false, true} {
		for _, label := range []string{"preview-create", "preview-add", "preview-access", "share-create", "share-revoke", "enrollment", "publisher-grant",
			"preview-create/signed", "preview-add/signed", "preview-access/signed", "share-create/signed", "share-revoke/signed"} {
			operation, signed := strings.CutSuffix(label, "/signed")
			t.Run(fmt.Sprintf("%s/ordinary=%t", label, ordinary), func(t *testing.T) {
				f := newServiceHTTPFixture(t)
				sibling := f.local(t, "sibling", nil)
				run := f.publish(t, sibling)
				callers := commonOperationCallers(t, f.database, ordinary)
				caller, renewal := callers[0], callers[1]
				preview := f.preview(t, "progress-preview", f.service)
				actor, team := f.project.ActorID, f.project.TeamID
				shareRequest := CreateShareRequest{TeamID: team, ActingIdentityID: actor,
					IdempotencyKey: "progress-share", SecretFingerprint: sha256.Sum256([]byte("progress-share")),
					ExpiresAt: f.now.Add(time.Hour), ServiceIDs: []string{f.service.ID}, EntryServiceID: f.service.ID}
				var share Share
				if operation == "share-revoke" {
					var err error
					share, err = f.database.CreateShare(t.Context(), shareRequest, f.now)
					if err != nil {
						t.Fatal(err)
					}
				}
				member, err := controlstatedb.New(f.database.pool).GetTeamActorContext(t.Context(),
					controlstatedb.GetTeamActorContextParams{TeamID: team, IdentityID: actor})
				if err != nil {
					t.Fatal(err)
				}
				var publisher string
				if err := f.database.pool.QueryRow(t.Context(), `SELECT publisher_identity_id FROM control.service_runs WHERE id=$1`, run.RunID).Scan(&publisher); err != nil {
					t.Fatal(err)
				}
				scope := PublisherScope{TeamID: team, Kind: "service", ServiceID: f.service.ID}
				var saved string
				proof := managementActorProof(t, f.database, actor, "common-progress-"+operation, f.now)
				change := func(ctx context.Context) error {
					if signed {
						ctx = WithServiceActorProof(ctx, proof, proof.Nonce)
					}
					switch operation {
					case "preview-create":
						got, err := caller.CreatePreview(ctx, team, actor, "progress-preview", f.now)
						if err == nil && got.ID != preview.ID {
							return errors.New("preview retry changed identity")
						}
						return err
					case "preview-add":
						got, err := caller.AddPreviewService(ctx, AddPreviewServiceRequest{
							PreviewID: preview.ID, TeamID: team, IdentityID: actor, ServiceID: f.service.ID}, f.now)
						if err == nil && !slices.Equal(got.ServiceIDs, []string{f.service.ID}) {
							return errors.New("preview retry changed its binding")
						}
						return err
					case "preview-access":
						got, err := caller.SetPreviewTeamAccess(ctx, SetPreviewTeamAccessRequest{
							PreviewID: preview.ID, TeamID: team, IdentityID: actor, Enabled: true}, f.now)
						if err == nil && !got.TeamAccessEnabled {
							return errors.New("preview access was not saved")
						}
						return err
					case "share-create":
						got, err := caller.CreateShare(ctx, shareRequest, f.now)
						if err == nil {
							saved = got.ID
						}
						return err
					case "share-revoke":
						got, err := caller.RevokeShare(ctx, share.ID, actor, f.now)
						if err == nil && got.RevokedAt == nil {
							return errors.New("share revocation was not saved")
						}
						return err
					case "enrollment":
						got, err := caller.IssuePublisherEnrollment(ctx, CreatePublisherEnrollmentRequest{
							Scope: scope, Name: "progress", Kind: "installed", EditorID: actor,
							EditorMembershipID: member.ActorMembershipID, PolicyRevision: uint64(member.PolicyRevision), Now: f.now})
						saved = got.ID
						return err
					case "publisher-grant":
						var err error
						saved, err = caller.CreatePublisherGrant(ctx, CreatePublisherGrantRequest{
							PublisherIdentityID: publisher, Scope: scope, EditorID: actor,
							EditorMembershipID: member.ActorMembershipID, PolicyRevision: uint64(member.PolicyRevision), Now: f.now})
						return err
					default:
						return errors.New("unknown progress operation")
					}
				}
				ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
				defer cancel()
				gate, err := f.database.pool.Begin(ctx)
				if err != nil {
					t.Fatal(err)
				}
				defer rollbackTestTransaction(t, gate)
				if operation == "preview-create" || operation == "preview-add" || operation == "preview-access" {
					_, err = controlstatedb.New(gate).LockPreviewForTeamAccess(ctx, preview.ID)
				} else {
					_, err = controlstatedb.New(gate).LockService(ctx, f.service.ID)
				}
				if err != nil {
					t.Fatal(err)
				}
				workers := newIntegrationWorkers(t, cancel)
				defer workers.stop()
				done := make(chan error, 1)
				workers.Go(func() { done <- change(ctx) })
				waitForPostgresBlock(t, ctx, f.database, int32(gate.Conn().PgConn().PID()), done)
				progress, stop := context.WithTimeout(ctx, time.Second)
				renewed, err := renewal.HeartbeatServiceRun(progress, sibling.ID, run.RunID, run.Token, f.now.Add(time.Second),
					ServiceRunHealth{Healthy: true, StreamCapacity: 64})
				stop()
				if err != nil || renewed.RunID != run.RunID || renewed.State != "ready" {
					t.Fatal("unrelated service renewal waited for common-operation work", renewed.State, err)
				}
				var durable bool
				if err := f.database.pool.QueryRow(ctx, `SELECT publisher_expires_at=$2 FROM control.service_runs WHERE id=$1`,
					run.RunID, renewed.ExpiresAt).Scan(&durable); err != nil || !durable {
					t.Fatal("renewal acknowledged without a durable deadline", durable, err)
				}
				select {
				case err := <-done:
					t.Fatal("held resource did not exclude its own mutation", err)
				default:
				}
				if err := gate.Rollback(ctx); err != nil {
					t.Fatal(err)
				}
				if err := awaitIntegrationResult(t, ctx, done); err != nil {
					t.Fatal("common operation failed after its resource became available", err)
				}
				workers.Wait()
				if signed {
					if err := change(ctx); !errors.Is(err, ErrOIDCAssertionReplay) {
						t.Fatal("successful common operation did not consume its signed assertion", err)
					}
				}
				table := map[string]string{"share-create": "shares", "enrollment": "publisher_enrollments", "publisher-grant": "publisher_grants"}[operation]
				if table != "" {
					if err := renewal.pool.QueryRow(ctx, `SELECT EXISTS(SELECT 1 FROM control.`+table+` WHERE id=$1)`, saved).Scan(&durable); err != nil || saved == "" || !durable {
						t.Fatal("mutation acknowledged without its durable record", saved, durable, err)
					}
				}
			})
		}
	}
}
