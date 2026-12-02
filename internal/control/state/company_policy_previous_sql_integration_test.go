package state

import (
	"context"
	"crypto/sha256"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/stdlib"
	"github.com/madebyentropy/tnl/internal/control/state/controlstatedb"
)

type companyPolicySQLFixture struct {
	d               *Database
	now             time.Time
	team, service   string
	person, session string
	otherSession    string
	connection      controlstatedb.ControlIdentityConnection
}

func newCompanyPolicySQLFixture(t *testing.T) companyPolicySQLFixture {
	t.Helper()
	ownerDB, directURL, now := newControlStateIntegrationDatabaseWithURL(t, "company_previous_sql")
	owner := newOIDCSession(t, ownerDB, now)
	team, err := ownerDB.CreateTeam(t.Context(), authorityTeamRequest(owner.Identity.Identity.ID), now)
	if err != nil {
		t.Fatal(err)
	}
	service, err := ownerDB.CreateServiceAt(t.Context(), team.ID, owner.Identity.Identity.ID, "sql-policy", "sql-policy", ServicePlacement{}, now, ServiceMetadata{Protocol: "tcp"}, nil)
	if err != nil {
		t.Fatal(err)
	}
	identity := OIDCIdentity{Issuer: "https://company.example", Subject: "sql-policy-person", DisplayName: "SQL policy person",
		AssertionDigest: sha256.Sum256([]byte("sql-person-one")), AssertionExpiry: now.Add(time.Hour)}
	first, err := ownerDB.CreateOIDCControlSession(t.Context(), "tunnels.example.test", identity, time.Hour, 24*time.Hour, now)
	if err != nil {
		t.Fatal(err)
	}
	identity.AssertionDigest = sha256.Sum256([]byte("sql-person-two"))
	second, err := ownerDB.CreateOIDCControlSession(t.Context(), "tunnels.example.test", identity, time.Hour, 24*time.Hour, now)
	if err != nil {
		t.Fatal(err)
	}
	// this identity has an explicit grant, not a membership or a personal-account
	// exception. a first activated-source eligibility row can narrow its access.
	if _, err := ownerDB.CreateServiceGrant(t.Context(), service.ID, owner.Identity.Identity.ID, "sql-person-grant", "identity", first.Identity.Identity.ID, nil, now); err != nil {
		t.Fatal(err)
	}
	c := companyTestConnection(t, ownerDB, team.ID, companyTestPrincipal(t, ownerDB, owner, now), "approval", now)
	connection, err := controlstatedb.New(ownerDB.pool).GetCurrentIdentityConnection(t.Context(), team.ID)
	if err != nil || connection.ID != c.ID {
		t.Fatal("current company source", err)
	}
	cfg, err := parseDirectConfig(directURL)
	if err != nil {
		t.Fatal(err)
	}
	sqlDB := stdlib.OpenDB(*cfg)
	t.Cleanup(func() {
		if err := sqlDB.Close(); err != nil {
			t.Error(err)
		}
	})
	runtimeURL := rollingMigrationRuntimeURL(t, sqlDB, directURL, cfg.Database+"_company_sql")
	runtime, err := Open(t.Context(), runtimeURL, testStorageKey, "", ownerDB.managedURLMode)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(runtime.Close)
	var canCreate bool
	if err := runtime.pool.QueryRow(t.Context(), `SELECT has_schema_privilege(current_user,'control','CREATE')`).Scan(&canCreate); err != nil || canCreate {
		t.Fatal("company SQL fixture must use a nonowner runtime login", canCreate, err)
	}
	return companyPolicySQLFixture{d: runtime, now: now, team: team.ID, service: service.ID,
		person: first.Identity.Identity.ID, session: first.SessionID, otherSession: second.SessionID, connection: connection}
}

func (f companyPolicySQLFixture) policy(t *testing.T) int64 {
	t.Helper()
	var revision int64
	if err := f.d.pool.QueryRow(t.Context(), `SELECT revision FROM control.visitor_policies WHERE resource_id=$1`, f.service).Scan(&revision); err != nil {
		t.Fatal(err)
	}
	return revision
}

func (f companyPolicySQLFixture) allowed(t *testing.T, session string) bool {
	t.Helper()
	var allowed bool
	if err := f.d.pool.QueryRow(t.Context(), `SELECT control.company_subject_session_authorized($1,$2,$3,clock_timestamp())`, f.team, f.person, session).Scan(&allowed); err != nil {
		t.Fatal(err)
	}
	return allowed
}

func (f companyPolicySQLFixture) exec(t *testing.T, statement string, args ...any) {
	t.Helper()
	// the previous provisioning writer held exclusive team authority. retain that
	// old SQL discipline while checking new trigger semantics with its raw shapes.
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	tx, err := f.d.pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer rollbackTestTransaction(t, tx)
	if _, err := controlstatedb.New(tx).LockLocalTeamForMutation(ctx, f.team); err != nil {
		t.Fatal(err)
	}
	if _, err := tx.Exec(ctx, statement, args...); err != nil {
		t.Fatal(err)
	}
	if err := tx.Commit(ctx); err != nil {
		t.Fatal(err)
	}
}

func (f companyPolicySQLFixture) eligibility(t *testing.T, eligible bool, until time.Time) {
	t.Helper()
	f.exec(t, `INSERT INTO control.company_eligibility(identity_connection_id,team_id,identity_id,subject,connection_revision,revision,eligible,valid_until,request_digest,updated_at)
		VALUES($1,$2,$3,$4,$5,1,$6,$7,$8,$9)`, f.connection.ID, f.team, f.person, "directory/"+f.person, f.connection.Revision, eligible, until, make([]byte, 32), f.now)
}

func (f companyPolicySQLFixture) proof(t *testing.T, session string, until time.Time) {
	t.Helper()
	f.exec(t, `INSERT INTO control.company_session_contexts(session_id,team_id,identity_connection_id,connection_revision,subject,authenticated_at,expires_at)
		VALUES($1,$2,$3,$4,$5,$6,$7)`, session, f.team, f.connection.ID, f.connection.Revision, "directory/"+f.person, f.now.Add(-time.Hour), until)
}

func TestIntegrationCompanyPolicyPreviousSQLChanges(t *testing.T) {
	for _, change := range []string{
		"first negative eligibility", "first positive eligibility", "remove negative history",
		"eligibility reduction", "eligibility deadline reduction", "stale timestamp reactivation",
		"source revision", "source activation history", "retired source history",
	} {
		t.Run(change, func(t *testing.T) {
			f := newCompanyPolicySQLFixture(t)
			wantBefore, wantAfter := true, false
			switch change {
			case "remove negative history":
				f.eligibility(t, false, f.now.Add(time.Hour))
				wantBefore, wantAfter = false, true
			case "stale timestamp reactivation":
				f.eligibility(t, true, f.now.Add(-time.Minute))
				f.proof(t, f.session, f.now.Add(3*time.Hour))
				wantBefore, wantAfter = false, true
			case "source activation history":
				f.exec(t, `UPDATE control.identity_connections SET activated_at=NULL WHERE id=$1`, f.connection.ID)
				f.eligibility(t, false, f.now.Add(time.Hour))
			case "retired source history":
				f.exec(t, `UPDATE control.identity_connections SET state='retired',revision=revision+1 WHERE id=$1`, f.connection.ID)
			default:
				if change != "first negative eligibility" && change != "first positive eligibility" {
					f.eligibility(t, true, f.now.Add(time.Hour))
					f.proof(t, f.session, f.now.Add(3*time.Hour))
				}
			}
			if got := f.allowed(t, f.session); got != wantBefore {
				t.Fatal("wrong initial authority", got, wantBefore)
			}
			before := f.policy(t)
			switch change {
			case "first negative eligibility", "first positive eligibility", "retired source history":
				f.eligibility(t, change == "first positive eligibility", f.now.Add(time.Hour))
			case "remove negative history":
				f.exec(t, `DELETE FROM control.company_eligibility WHERE identity_connection_id=$1 AND identity_id=$2`, f.connection.ID, f.person)
			case "eligibility reduction":
				f.exec(t, `UPDATE control.company_eligibility SET eligible=false,revision=revision+1,updated_at=$3 WHERE identity_connection_id=$1 AND identity_id=$2`, f.connection.ID, f.person, f.now)
			case "eligibility deadline reduction":
				f.exec(t, `UPDATE control.company_eligibility SET valid_until=$3,revision=revision+1,updated_at=$4 WHERE identity_connection_id=$1 AND identity_id=$2`, f.connection.ID, f.person, f.now.Add(-time.Minute), f.now)
			case "stale timestamp reactivation":
				// a previous binary can carry request time through a row wait.
				// that stale time must not hide actual deadline reactivation.
				f.exec(t, `UPDATE control.company_eligibility SET valid_until=$3,revision=revision+1,updated_at=$4 WHERE identity_connection_id=$1 AND identity_id=$2`, f.connection.ID, f.person, f.now.Add(time.Hour), f.now.Add(-2*time.Hour))
			case "source revision":
				f.exec(t, `UPDATE control.identity_connections SET revision=revision+1,updated_at=$2 WHERE id=$1`, f.connection.ID, f.now)
			case "source activation history":
				f.exec(t, `UPDATE control.identity_connections SET activated_at=$2 WHERE id=$1`, f.connection.ID, f.now)
			}
			if after := f.policy(t); after <= before {
				t.Fatal("raw authority change did not invalidate service policy", before, after)
			}
			if got := f.allowed(t, f.session); got != wantAfter {
				t.Fatal("raw authority change has the wrong current access", got, wantAfter)
			}
		})
	}
}

func TestIntegrationCompanyPolicyPreviousSQLNonreducingWrites(t *testing.T) {
	f := newCompanyPolicySQLFixture(t)
	f.eligibility(t, true, f.now.Add(time.Hour))
	f.proof(t, f.session, f.now.Add(3*time.Hour))
	before := f.policy(t)
	// retain the previous query's ON CONFLICT update shape, not just a new
	// implementation's conditional UPDATE.
	f.exec(t, `INSERT INTO control.company_eligibility(identity_connection_id,team_id,identity_id,subject,connection_revision,revision,eligible,valid_until,request_digest,updated_at)
		VALUES($1,$2,$3,$4,$5,2,true,$6,$7,$8)
		ON CONFLICT(identity_connection_id,identity_id) DO UPDATE SET
		connection_revision=EXCLUDED.connection_revision,revision=EXCLUDED.revision,eligible=EXCLUDED.eligible,
		valid_until=EXCLUDED.valid_until,request_digest=EXCLUDED.request_digest,updated_at=EXCLUDED.updated_at,expiration_notified_at=NULL`,
		f.connection.ID, f.team, f.person, "directory/"+f.person, f.connection.Revision, f.now.Add(time.Hour), make([]byte, 32), f.now.Add(-time.Hour))
	f.exec(t, `UPDATE control.company_eligibility SET valid_until=$3,revision=revision+1,updated_at=$4 WHERE identity_connection_id=$1 AND identity_id=$2`, f.connection.ID, f.person, f.now.Add(2*time.Hour), f.now.Add(90*time.Minute))
	f.exec(t, `UPDATE control.identity_connections SET provisioning_digest=$2,updated_at=$3 WHERE id=$1`, f.connection.ID, make([]byte, 32), f.now)
	f.exec(t, `UPDATE control.identity_connections SET activated_at=$2 WHERE id=$1`, f.connection.ID, f.now.Add(-time.Hour))
	f.exec(t, `UPDATE control.company_session_contexts SET expires_at=$3 WHERE session_id=$1 AND team_id=$2`, f.session, f.team, f.now.Add(4*time.Hour))
	if after := f.policy(t); after != before || !f.allowed(t, f.session) {
		t.Fatal("routine raw writes rewrote existing authority", before, after)
	}
	if f.allowed(t, f.otherSession) {
		t.Fatal("company proof leaked into a sibling control session")
	}
	f.proof(t, f.otherSession, f.now.Add(3*time.Hour))
	if after := f.policy(t); after != before || !f.allowed(t, f.session) || !f.allowed(t, f.otherSession) {
		t.Fatal("new session proof changed sibling authority or failed its own session", before, after)
	}
}

func TestIntegrationCompanyPolicyPreviousSQLPendingEligibility(t *testing.T) {
	f := newCompanyPolicySQLFixture(t)
	before := f.policy(t)
	f.exec(t, `INSERT INTO control.identity_connections(id,team_id,issuer,source_id,admission,state,revision,provisioning_digest,setup_digest,setup_expires_at,created_by_identity_id,created_at,updated_at)
		SELECT 'icn_pending_eligibility',team_id,issuer,'pending-eligibility','approval','pending',1,provisioning_digest,setup_digest,setup_expires_at,created_by_identity_id,$2,$2
		FROM control.identity_connections WHERE id=$1`, f.connection.ID, f.now)
	f.connection.ID, f.connection.Revision = "icn_pending_eligibility", 1
	f.eligibility(t, false, f.now.Add(time.Hour))
	f.exec(t, `UPDATE control.company_eligibility SET eligible=true,revision=revision+1 WHERE identity_connection_id=$1 AND identity_id=$2`, f.connection.ID, f.person)
	f.exec(t, `DELETE FROM control.company_eligibility WHERE identity_connection_id=$1 AND identity_id=$2`, f.connection.ID, f.person)
	if after := f.policy(t); after != before || !f.allowed(t, f.session) {
		t.Fatal("never-activated pending facts changed current or historical authority", before, after)
	}
}

func TestIntegrationCompanyPolicyPreviousSQLSessionReductions(t *testing.T) {
	for _, change := range []string{"deadline reduction", "expired context reactivation", "future authentication reactivation", "delete"} {
		t.Run(change, func(t *testing.T) {
			f := newCompanyPolicySQLFixture(t)
			f.eligibility(t, true, f.now.Add(3*time.Hour))
			f.proof(t, f.session, f.now.Add(time.Hour))
			wantBefore, wantAfter := true, false
			if change == "expired context reactivation" {
				f.exec(t, `UPDATE control.company_session_contexts SET expires_at=$3 WHERE session_id=$1 AND team_id=$2`, f.session, f.team, f.now.Add(-time.Minute))
				wantBefore, wantAfter = false, true
			}
			if change == "future authentication reactivation" {
				f.exec(t, `UPDATE control.company_session_contexts SET authenticated_at=$3 WHERE session_id=$1 AND team_id=$2`, f.session, f.team, f.now.Add(time.Minute))
				wantBefore, wantAfter = false, true
			}
			if f.allowed(t, f.session) != wantBefore {
				t.Fatal("wrong initial session authority")
			}
			before := f.policy(t)
			switch change {
			case "deadline reduction":
				f.exec(t, `UPDATE control.company_session_contexts SET expires_at=$3 WHERE session_id=$1 AND team_id=$2`, f.session, f.team, f.now.Add(-time.Minute))
			case "expired context reactivation":
				f.exec(t, `UPDATE control.company_session_contexts SET expires_at=$3 WHERE session_id=$1 AND team_id=$2`, f.session, f.team, f.now.Add(time.Hour))
			case "future authentication reactivation":
				f.exec(t, `UPDATE control.company_session_contexts SET authenticated_at=$3 WHERE session_id=$1 AND team_id=$2`, f.session, f.team, f.now)
			case "delete":
				f.exec(t, `DELETE FROM control.company_session_contexts WHERE session_id=$1 AND team_id=$2`, f.session, f.team)
			}
			if after := f.policy(t); after <= before || f.allowed(t, f.session) != wantAfter {
				t.Fatal("raw session change did not invalidate current authority", before, after)
			}
			if f.allowed(t, f.otherSession) {
				t.Fatal("a sibling session gained company authority")
			}
		})
	}
}

func TestIntegrationCompanyPolicyPreviousSQLActiveSourceInsert(t *testing.T) {
	f := newCompanyPolicySQLFixture(t)
	f.exec(t, `UPDATE control.identity_connections SET state='retired',revision=revision+1 WHERE id=$1`, f.connection.ID)
	before := f.policy(t)
	// retain invalidation for active INSERT; do not rely on a proof that all
	// previous SQL writers create dependencies in one particular statement order.
	f.exec(t, `INSERT INTO control.identity_connections(id,team_id,issuer,source_id,admission,state,revision,provisioning_digest,setup_digest,setup_expires_at,activated_at,created_by_identity_id,created_at,updated_at)
		SELECT 'icn_raw_active_insert',team_id,issuer,'raw-active','managed','active',1,provisioning_digest,setup_digest,setup_expires_at,$2,created_by_identity_id,$2,$2
		FROM control.identity_connections WHERE id=$1`, f.connection.ID, f.now)
	if after := f.policy(t); after <= before {
		t.Fatal("active source INSERT lost conservative invalidation", before, after)
	}
	before = f.policy(t)
	f.exec(t, `INSERT INTO control.identity_connections(id,team_id,issuer,source_id,admission,state,revision,provisioning_digest,setup_digest,setup_expires_at,created_by_identity_id,created_at,updated_at)
		SELECT 'icn_raw_pending_insert',team_id,issuer,'raw-pending','managed','pending',1,provisioning_digest,setup_digest,setup_expires_at,created_by_identity_id,$2,$2
		FROM control.identity_connections WHERE id=$1`, f.connection.ID, f.now)
	if after := f.policy(t); after != before {
		t.Fatal("pending setup INSERT changed live authority", before, after)
	}
}
