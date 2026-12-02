package state

import (
	"context"
	"crypto/sha256"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/madebyentropy/tnl/internal/control/oidc"
	"github.com/madebyentropy/tnl/internal/control/state/controlstatedb"
	"github.com/madebyentropy/tnl/internal/failure"
)

// hold the acknowledgement of final publication or its subsequent proof check,
// not an earlier statement. the original deadline must survive the entire wait.
type oidcPublicationGateDB struct {
	controlstatedb.DBTX
	published chan struct{}
	release   chan struct{}
	query     string
}

func (d oidcPublicationGateDB) Exec(ctx context.Context, query string, args ...any) (pgconn.CommandTag, error) {
	tag, err := d.DBTX.Exec(ctx, query, args...)
	if err != nil || !strings.Contains(query, d.query) {
		return tag, err
	}
	return tag, d.wait(ctx)
}

func (d oidcPublicationGateDB) QueryRow(ctx context.Context, query string, args ...any) pgx.Row {
	row := d.DBTX.QueryRow(ctx, query, args...)
	if !strings.Contains(query, d.query) {
		return row
	}
	return oidcPublicationGateRow{Row: row, wait: func() error { return d.wait(ctx) }}
}

func (d oidcPublicationGateDB) wait(ctx context.Context) error {
	close(d.published)
	select {
	case <-d.release:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

type oidcPublicationGateRow struct {
	pgx.Row
	wait func() error
}

func (r oidcPublicationGateRow) Scan(dest ...any) error {
	if err := r.Row.Scan(dest...); err != nil {
		return err
	}
	return r.wait()
}

func TestIntegrationOIDCSessionPublicationRetainsOriginalDeadlines(t *testing.T) {
	for _, boundary := range []string{"assertion", "intent", "authentication", "eligibility", "direct-refresh eligibility", "intent proof-validation wait"} {
		t.Run(boundary, func(t *testing.T) {
			d, now, _, team := newAuthorityTeam(t)
			ctx, cancel := context.WithTimeout(t.Context(), 20*time.Second)
			defer cancel()
			q := controlstatedb.New(d.pool)
			const issuer, subject = "https://company.example", "publication-deadline"
			identity := OIDCIdentity{Issuer: issuer, Subject: subject, DisplayName: "Publication deadline",
				AssertionDigest: sha256.Sum256([]byte("deadline-initial")), AssertionExpiry: now.Add(time.Hour)}
			var connection controlstatedb.ControlIdentityConnection
			if boundary == "direct-refresh eligibility" {
				if err := d.ConfigureOIDCAdmissions(ctx, issuer, []oidc.AdmissionRule{{Team: team.DisplayName, SourceID: "direct", Subjects: []string{subject}}}, now); err != nil {
					t.Fatal(err)
				}
				var err error
				connection, err = q.GetCurrentIdentityConnection(ctx, team.ID)
				if err != nil {
					t.Fatal(err)
				}
				intent, err := d.CreateCompanyLoginIntent(ctx, team.ID, issuer, "deadline-client", "https://control.example/callback", now)
				if err != nil {
					t.Fatal(err)
				}
				identity.AuthenticatedAt, identity.Nonce, identity.ClientID = now, intent.Nonce, intent.ClientID
				identity.CompanyIntent = &CompanyIntentBinding{ID: intent.ID, BindingToken: intent.BindingToken, RedirectURI: intent.RedirectURI}
			} else {
				owner := companyTestPrincipal(t, d, newOIDCSession(t, d, now), now)
				c := companyTestConnection(t, d, team.ID, owner, "approval", now)
				var err error
				connection, err = q.GetCurrentIdentityConnection(ctx, c.TeamID)
				if err != nil {
					t.Fatal(err)
				}
			}
			initial, err := d.CreateOIDCControlSession(ctx, "tunnels.example.test", identity, time.Hour, 24*time.Hour, now)
			if err != nil {
				t.Fatal(err)
			}
			person := initial.Identity.Identity.ID
			if boundary != "direct-refresh eligibility" {
				// the source credential is not needed for fixture-owned facts.
				// use the same eligibility shape the provisioning operation writes.
				digest := sha256.Sum256([]byte("deadline-eligibility"))
				err := q.PutCompanyEligibility(ctx, controlstatedb.PutCompanyEligibilityParams{
					IdentityConnectionID: connection.ID, TeamID: team.ID, IdentityID: person,
					Subject: "directory/" + person, ConnectionRevision: connection.Revision, Revision: 1,
					Eligible: true, ValidUntil: timestamptz(now.Add(4 * time.Hour)),
					RequestDigest: digest[:], Now: timestamptz(now),
				})
				if err != nil {
					t.Fatal(err)
				}
				identity.TeamContexts = []oidc.TeamContext{{TeamID: team.ID, IdentityConnectionID: connection.ID, ConnectionRevision: connection.Revision, SourceID: connection.SourceID, Subject: "directory/" + person, AuthenticatedAt: now.Unix()}}
			}
			intent, err := d.CreateCompanyLoginIntent(ctx, team.ID, issuer, "deadline-client", "https://control.example/callback", now)
			if err != nil {
				t.Fatal(err)
			}
			identity.Nonce, identity.ClientID = intent.Nonce, intent.ClientID
			identity.CompanyIntent = &CompanyIntentBinding{ID: intent.ID, BindingToken: intent.BindingToken, RedirectURI: intent.RedirectURI}
			identity.AssertionDigest = sha256.Sum256([]byte("deadline-waiting"))
			until := now.Add(2 * time.Second)
			switch boundary {
			case "assertion":
				identity.AssertionExpiry = until
			case "intent", "intent proof-validation wait":
				if _, err := d.pool.Exec(ctx, `UPDATE control.company_login_intents SET expires_at=$2 WHERE id=$1`, intent.ID, until); err != nil {
					t.Fatal(err)
				}
			case "authentication":
				at := now.Add(-CompanyAuthenticationLifetime + 3*time.Second).Unix()
				identity.TeamContexts[0].AuthenticatedAt = at
				until = time.Unix(at, 0).Add(CompanyAuthenticationLifetime)
			case "eligibility", "direct-refresh eligibility":
				if _, err := d.pool.Exec(ctx, `UPDATE control.company_eligibility SET valid_until=$3 WHERE identity_connection_id=$1 AND identity_id=$2`, connection.ID, person, until); err != nil {
					t.Fatal(err)
				}
			}
			before, err := q.GetCompanyEligibility(ctx, controlstatedb.GetCompanyEligibilityParams{IdentityConnectionID: connection.ID, IdentityID: person})
			if err != nil {
				t.Fatal(err)
			}
			var sessionsBefore int
			if err := d.pool.QueryRow(ctx, `SELECT count(*) FROM control.control_sessions WHERE identity_id=$1`, person).Scan(&sessionsBefore); err != nil {
				t.Fatal(err)
			}
			gate := oidcPublicationGateDB{published: make(chan struct{}), release: make(chan struct{}), query: "-- name: FlushChangePublications"}
			if boundary == "intent proof-validation wait" {
				gate.query = "-- name: CompanySessionRefreshValid"
			}
			done := make(chan error, 1)
			workers := newIntegrationWorkers(t, cancel)
			defer workers.stop()
			clock := newAuthorizationClock(now)
			workers.Go(func() {
				done <- func() (retErr error) {
					tx, err := d.pool.Begin(ctx)
					if err != nil {
						return err
					}
					defer rollback(ctx, tx, "OIDC deadline fixture", &retErr)()
					publication := gate
					publication.DBTX = tx
					if _, err := d.createOIDCControlSession(ctx, controlstatedb.New(publication), "tunnels.example.test", identity, time.Hour, 24*time.Hour, clock); err != nil {
						return err
					}
					return tx.Commit(ctx)
				}()
			})
			select {
			case <-gate.published:
			case err := <-done:
				t.Fatal("login failed before final publication", err)
			case <-ctx.Done():
				t.Fatal(ctx.Err())
			}
			remaining := until.Sub(clock.current())
			if remaining <= 0 {
				t.Fatal("login did not reach publication before its deadline")
			}
			timer := time.NewTimer(remaining)
			defer timer.Stop()
			select {
			case <-timer.C:
			case <-ctx.Done():
				t.Fatal(ctx.Err())
			}
			close(gate.release)
			if err := awaitIntegrationResult(t, ctx, done); !failure.Only(err, ErrControlAuthentication) {
				t.Fatal("publication wait issued a session after its original deadline", err)
			}
			after, err := q.GetCompanyEligibility(ctx, controlstatedb.GetCompanyEligibilityParams{IdentityConnectionID: connection.ID, IdentityID: person})
			if err != nil || !reflect.DeepEqual(before, after) {
				t.Fatal("rejected login committed eligibility changes", before, after, err)
			}
			var sessionsAfter int
			var consumed, assertionSaved bool
			if err := d.pool.QueryRow(ctx, `SELECT count(*) FROM control.control_sessions WHERE identity_id=$1`, person).Scan(&sessionsAfter); err != nil {
				t.Fatal(err)
			}
			if err := d.pool.QueryRow(ctx, `SELECT consumed_at IS NOT NULL FROM control.company_login_intents WHERE id=$1`, intent.ID).Scan(&consumed); err != nil {
				t.Fatal(err)
			}
			if err := d.pool.QueryRow(ctx, `SELECT EXISTS(SELECT 1 FROM control.oidc_assertion_exchanges WHERE assertion_digest=$1)`, identity.AssertionDigest[:]).Scan(&assertionSaved); err != nil {
				t.Fatal(err)
			}
			if sessionsAfter != sessionsBefore || consumed || assertionSaved {
				t.Fatal("rejected login committed credentials or consumed its proof", sessionsBefore, sessionsAfter, consumed, assertionSaved)
			}
		})
	}
}
