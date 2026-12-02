package state

import (
	"bytes"
	"context"
	"crypto/sha256"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgconn"
	"github.com/madebyentropy/tnl/internal/control/oidc"
	"github.com/madebyentropy/tnl/internal/control/state/controlstatedb"
	"github.com/madebyentropy/tnl/internal/failure"
)

// pause before shared projection publication, while the real direct operation
// holds its exact subject fence. final counters deliberately serialize briefly;
// their locks must not masquerade as subject/source exclusion in this proof.
type companySubjectPublicationDB struct {
	controlstatedb.DBTX
	ready, resume chan struct{}
}

func (d companySubjectPublicationDB) Exec(ctx context.Context, statement string, args ...any) (pgconn.CommandTag, error) {
	if strings.Contains(statement, "-- name: FlushChangePublications") {
		close(d.ready)
		select {
		case <-d.resume:
		case <-ctx.Done():
			return pgconn.CommandTag{}, ctx.Err()
		}
	}
	return d.DBTX.Exec(ctx, statement, args...)
}

func TestIntegrationCompanyEligibilityDirectProvisioningExclusion(t *testing.T) {
	for _, first := range []string{"direct", "provisioning"} {
		t.Run(first, func(t *testing.T) {
			d, now, owner, team := newAuthorityTeam(t)
			ctx, cancel := context.WithTimeout(t.Context(), 20*time.Second)
			defer cancel()
			const issuer = "https://direct-fence.example.test"
			if err := d.ConfigureOIDCAdmissions(ctx, issuer, []oidc.AdmissionRule{{Team: team.DisplayName, SourceID: "direct-fence", Subjects: []string{"same-subject", "independent-subject"}}}, now); err != nil {
				t.Fatal(err)
			}
			identity := func(subject, assertion string) OIDCIdentity {
				t.Helper()
				intent, err := d.CreateCompanyLoginIntent(ctx, team.ID, issuer, "fence-client", "https://control.example/callback", now)
				if err != nil {
					t.Fatal(err)
				}
				return OIDCIdentity{Issuer: issuer, Subject: subject, DisplayName: subject, AuthenticatedAt: now,
					AssertionDigest: sha256.Sum256([]byte(assertion)), AssertionExpiry: now.Add(time.Hour),
					Nonce: intent.Nonce, ClientID: intent.ClientID,
					CompanyIntent: &CompanyIntentBinding{ID: intent.ID, BindingToken: intent.BindingToken, RedirectURI: intent.RedirectURI}}
			}
			login := func(i OIDCIdentity) ControlSession {
				t.Helper()
				s, err := d.CreateOIDCControlSession(ctx, "tunnels.example.test", i, time.Hour, 24*time.Hour, now)
				if err != nil {
					t.Fatal(err)
				}
				return s
			}
			same := login(identity("same-subject", "same-initial"))
			independent := login(identity("independent-subject", "independent-initial"))
			q := controlstatedb.New(d.pool)
			c, err := q.GetCurrentIdentityConnection(ctx, team.ID)
			if err != nil {
				t.Fatal(err)
			}
			// obtain a real provisioning credential through explicit owner recovery
			// and rotation. do not synthesize credentials or bypass actor checks.
			var ownerMember string
			if err := d.pool.QueryRow(ctx, `SELECT id FROM control.team_memberships WHERE team_id=$1 AND identity_id=$2`, team.ID, owner).Scan(&ownerMember); err != nil {
				t.Fatal(err)
			}
			ownerSession := newOIDCSession(t, d, now)
			p := companyTestPrincipal(t, d, ownerSession, now)
			if err := d.RecoverCompanyOwner(ctx, p, team.ID, ownerMember, now); err != nil {
				t.Fatal(err)
			}
			secret, err := d.RotateCompanyProvisioningToken(ctx, p, team.ID, c.ID, c.Revision, now)
			if err != nil {
				t.Fatal("authorized source credential rotation", err)
			}
			before, err := q.GetCompanyEligibility(ctx, controlstatedb.GetCompanyEligibilityParams{IdentityConnectionID: c.ID, IdentityID: same.Identity.Identity.ID})
			if err != nil {
				t.Fatal(err)
			}
			request := ProvisionCompanyEligibilityRequest{TeamID: team.ID, IdentityConnectionID: c.ID, ConnectionRevision: c.Revision,
				IdentityID: same.Identity.Identity.ID, Subject: "same-subject", Revision: before.Revision + 1, Eligible: true,
				ValidUntil: now.Add(90 * time.Minute)}
			var key string
			if err := d.pool.QueryRow(ctx, `SELECT 'tnl:company-eligibility:'||jsonb_build_array($1::text,$2::text)::text`, c.ID, request.IdentityID).Scan(&key); err != nil {
				t.Fatal(err)
			}
			next := identity("same-subject", "same-contending")
			workers := newIntegrationWorkers(t, cancel)
			defer workers.stop()
			directDone, provisioningDone := make(chan error, 1), make(chan error, 1)
			var logged ControlSession
			var release func()
			if first == "direct" {
				gate := companySubjectPublicationDB{ready: make(chan struct{}), resume: make(chan struct{})}
				holderPID := make(chan int32, 1)
				workers.Go(func() {
					directDone <- func() (retErr error) {
						tx, err := d.pool.Begin(ctx)
						if err != nil {
							return err
						}
						defer rollback(ctx, tx, "direct subject fixture", &retErr)()
						holderPID <- int32(tx.Conn().PgConn().PID())
						gate.DBTX = tx
						logged, err = d.createOIDCControlSession(ctx, controlstatedb.New(gate), "tunnels.example.test", next, time.Hour, 24*time.Hour, newAuthorizationClock(now))
						if err != nil {
							return err
						}
						return tx.Commit(ctx)
					}()
				})
				select {
				case <-gate.ready:
				case err := <-directDone:
					t.Fatal("direct operation failed before its final publication", err)
				case <-ctx.Done():
					t.Fatal(ctx.Err())
				}
				workers.Go(func() { provisioningDone <- d.ProvisionCompanyEligibility(ctx, secret.ProvisioningToken, request, now) })
				waitForExpirationProgressAdvisory(t, ctx, d, <-holderPID, "ExclusiveLock", "ExclusiveLock", key, "-- name: LockCompanyEligibilitySubject", provisioningDone)
				release = func() {
					close(gate.resume)
					if err := awaitIntegrationResult(t, ctx, directDone); err != nil {
						t.Fatal(err)
					}
				}
			} else {
				held, err := d.pool.Begin(ctx)
				if err != nil {
					t.Fatal(err)
				}
				defer rollbackTestTransaction(t, held)
				if _, err := held.Exec(ctx, `SELECT 1 FROM control.company_eligibility WHERE identity_connection_id=$1 AND identity_id=$2 FOR UPDATE`, c.ID, request.IdentityID); err != nil {
					t.Fatal(err)
				}
				workers.Go(func() { provisioningDone <- d.ProvisionCompanyEligibility(ctx, secret.ProvisioningToken, request, now) })
				holder := waitForPostgresBlock(t, ctx, d, int32(held.Conn().PgConn().PID()), provisioningDone)
				workers.Go(func() {
					var err error
					logged, err = d.CreateOIDCControlSession(ctx, "tunnels.example.test", next, time.Hour, 24*time.Hour, now)
					directDone <- err
				})
				waitForExpirationProgressAdvisory(t, ctx, d, holder, "ExclusiveLock", "ExclusiveLock", key, "-- name: LockCompanyEligibilitySubject", directDone)
				release = func() {
					if err := held.Commit(ctx); err != nil {
						t.Fatal(err)
					}
				}
			}
			other := request
			other.IdentityID, other.Subject = independent.Identity.Identity.ID, "independent-subject"
			otherBefore, err := q.GetCompanyEligibility(ctx, controlstatedb.GetCompanyEligibilityParams{IdentityConnectionID: c.ID, IdentityID: other.IdentityID})
			if err != nil {
				t.Fatal(err)
			}
			other.Revision = otherBefore.Revision + 1
			progress, stop := context.WithTimeout(ctx, 3*time.Second)
			err = d.ProvisionCompanyEligibility(progress, secret.ProvisioningToken, other, now)
			stop()
			if err != nil {
				t.Fatal("one subject's fence blocked another subject on the same source", err)
			}
			release()
			provisioningErr := awaitIntegrationResult(t, ctx, provisioningDone)
			wantRevision, wantUntil := before.Revision+1, before.ValidUntil.Time
			if first == "direct" {
				if !failure.Only(provisioningErr, ErrAuthorityIdempotency) {
					t.Fatal("stale provisioning revision overwrote the direct login", provisioningErr)
				}
			} else {
				if provisioningErr != nil {
					t.Fatal(provisioningErr)
				}
				if err := awaitIntegrationResult(t, ctx, directDone); err != nil {
					t.Fatal(err)
				}
				wantRevision, wantUntil = before.Revision+2, request.ValidUntil
			}
			after, err := q.GetCompanyEligibility(ctx, controlstatedb.GetCompanyEligibilityParams{IdentityConnectionID: c.ID, IdentityID: request.IdentityID})
			digest := sha256.Sum256([]byte(issuer + "\x00same-subject"))
			if err != nil || after.Revision != wantRevision || !after.ValidUntil.Time.Equal(wantUntil) || !bytes.Equal(after.RequestDigest, digest[:]) {
				t.Fatal("same-subject writes lost revision order or shortened eligibility", before, after, err)
			}
			wantAuthentication := time.Unix(next.AuthenticatedAt.Unix(), 0).Add(CompanyAuthenticationLifetime)
			if logged.CompanyAuthenticationExpiresAt == nil || !logged.CompanyAuthenticationExpiresAt.Equal(wantAuthentication) {
				t.Fatal("eligibility extension slid the original authentication deadline", logged.CompanyAuthenticationExpiresAt, wantAuthentication)
			}
		})
	}
}
