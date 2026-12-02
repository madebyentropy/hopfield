package state

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"math"
	"slices"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/madebyentropy/tnl/internal/control/oidc"
	"github.com/madebyentropy/tnl/internal/control/state/controlstatedb"
	"github.com/madebyentropy/tnl/internal/naming/opaqueid"
	"github.com/madebyentropy/tnl/internal/observability"
	"github.com/madebyentropy/tnl/internal/security/visitortoken"
	"github.com/madebyentropy/tnl/internal/security/workloadproof"
	"github.com/madebyentropy/tnl/pkg/protocol/tunnelv1"
)

type VisitorSubject = tunnelv1.VisitorSubject

const WorkloadLease = visitortoken.WorkloadLeaseLifetime
const WorkloadRenewAfter = 30 * time.Second

type WorkloadSession struct {
	RenewalSequence    int64                    `json:"renewal_sequence,string"`
	ID                 string                   `json:"id"`
	Credential         string                   `json:"credential"`
	TeamID             string                   `json:"team_id"`
	ProjectKey         string                   `json:"project_key"`
	Workload           string                   `json:"workload"`
	Provider           string                   `json:"provider"`
	Subject            VisitorSubject           `json:"subject"`
	LeaseExpiresAt     time.Time                `json:"lease_expires_at"`
	IdentityExpiresAt  time.Time                `json:"identity_expires_at"`
	ExpiresAt          *time.Time               `json:"expires_at,omitempty"`
	RenewAfter         time.Time                `json:"renew_after"`
	ServiceIDs         []string                 `json:"service_ids"`
	Binding            string                   `json:"binding"`
	AssertionExpiresAt *time.Time               `json:"assertion_expires_at,omitempty"`
	GitHub             *WorkloadGitHubExecution `json:"github,omitempty"`
}

type WorkloadGitHubExecution struct {
	RepositoryID      string `json:"repository_id"`
	RepositoryOwnerID string `json:"repository_owner_id"`
	RunID             string `json:"run_id"`
	RunAttempt        string `json:"run_attempt"`
	CheckRunID        string `json:"check_run_id"`
}

type ExchangeWorkloadRequest struct {
	TeamID, ProjectKey, Workload, SourceFingerprint, Nonce string
	Execution                                              oidc.WorkloadExecution
	PublicKey                                              ed25519.PublicKey
	Signature                                              []byte
	Services                                               []string
}

func workloadSubject(id string) VisitorSubject {
	return VisitorSubject{Kind: tunnelv1.VisitorWorkloadSession, WorkloadSessionID: id}
}
func workloadCredentialContext(id string) string { return "workload-credential/" + id }

// exchange is called only after provider signature/issuer/audience verification.
// jobs cannot establish repository metadata or alter applied policy here.
func (d *Database) ExchangeWorkload(ctx context.Context, r ExchangeWorkloadRequest, now time.Time) (result WorkloadSession, retErr error) {
	clock := newAuthorizationClock(now)
	c := r.Execution
	if c.Validate(now) != nil || !workloadproof.ValidNonce(r.Nonce) || !fingerprintPattern.MatchString(r.SourceFingerprint) || len(r.PublicKey) != 32 || len(r.Signature) != 64 || !ed25519.Verify(r.PublicKey, workloadproof.Exchange(r.TeamID, r.ProjectKey, r.Workload, r.SourceFingerprint, r.Nonce, c.AssertionDigest, r.Services), r.Signature) {
		return result, ErrWorkloadDenied
	}
	team, err := d.workloadTeam(ctx, r.TeamID)
	if err != nil {
		return result, err
	}
	r.TeamID = team
	tx, err := d.pool.Begin(ctx)
	if err != nil {
		return result, err
	}
	defer rollback(ctx, tx, "exchange workload", &retErr)()
	q := controlstatedb.New(tx)
	if _, err = q.LockLocalTeamForSession(ctx, r.TeamID); err != nil {
		return result, publisherLookupError(err, ErrWorkloadDenied)
	}
	// share policy authority with other exchanges, excluding apply's project
	// writer. missing projects cannot authorize exchange.
	project, err := q.ObserveAppliedProject(ctx, controlstatedb.ObserveAppliedProjectParams{TeamID: r.TeamID, ProjectKey: r.ProjectKey})
	if err != nil {
		return result, publisherLookupError(err, ErrWorkloadDenied)
	}
	record, err := d.openAppliedProjectRecord(project)
	if err != nil {
		return result, err
	}
	policies, err := record.workloads(ctx, q, project)
	if err != nil {
		return result, err
	}
	p, found := policies[r.Workload]
	if !found || project.SourceFingerprint != r.SourceFingerprint || !p.matches(c) || c.Validate(clock.current()) != nil {
		return result, ErrWorkloadDenied
	}
	services := slices.Clone(r.Services)
	if services == nil {
		services = slices.Clone(p.Services)
	}
	if len(services) == 0 {
		return result, ErrWorkloadDenied
	}
	slices.Sort(services)
	for i, s := range services {
		if !slices.Contains(p.Services, s) || i > 0 && services[i-1] == s {
			return result, ErrWorkloadDenied
		}
	}
	requested := slices.Clone(r.Services)
	slices.Sort(requested)
	request, _ := json.Marshal([]any{r.Workload, r.SourceFingerprint, requested, c.IdentityDigest()})
	requestDigest := sha256.Sum256(request)
	var id string
	var public, previous []byte
	var repository, run, attempt, check string
	if c.GitHub != nil {
		g := c.GitHub
		repository, run, attempt, check = g.RepositoryID, g.RunID, g.RunAttempt, g.CheckRunID
	}
	for _, reservation := range workloadExchangeReservations(r) {
		if _, err = tx.Exec(ctx, `SELECT pg_advisory_xact_lock(hashtextextended($1,0))`, reservation); err != nil {
			return result, err
		}
	}
	// policy can name several services. lock the complete selected parent set
	// before any existing session; a retry must not invert apply's lock order.
	rows, err := tx.Query(ctx, `SELECT service.id FROM control.applied_project_services applied
		JOIN control.services service ON service.id=applied.service_id AND service.enabled AND service.deleted_at IS NULL
		JOIN control.deployments deployment ON deployment.id=applied.deployment_id AND deployment.deleted_at IS NULL
		WHERE applied.team_id=$1 AND applied.project_key=$2 AND applied.service=ANY($3::text[]) AND deployment.name=$4
		ORDER BY service.id COLLATE "C" FOR KEY SHARE OF service`, r.TeamID, r.ProjectKey, services, p.Deployment)
	if err != nil {
		return result, err
	}
	parents, err := pgx.CollectRows(rows, pgx.RowTo[string])
	if err != nil {
		return result, err
	}
	if len(parents) != len(services) {
		return result, ErrWorkloadDenied
	}
	err = tx.QueryRow(ctx, `SELECT id,public_key,request_digest FROM control.workload_sessions WHERE team_id=$1 AND project_key=$2 AND (session_nonce=$3 OR (provider='github' AND repository_id=$4 AND run_id=$5 AND run_attempt=$6 AND check_run_id=$7)) FOR UPDATE`, r.TeamID, r.ProjectKey, r.Nonce, repository, run, attempt, check).Scan(&id, &public, &previous)
	if err == nil {
		if !bytes.Equal(public, r.PublicKey) || !bytes.Equal(previous, requestDigest[:]) {
			return result, ErrWorkloadConflict
		}
	} else if errors.Is(err, pgx.ErrNoRows) {
		id, err = opaqueid.New("wls_")
		if err != nil {
			return result, err
		}
		secret, _, err := privateSecret()
		if err != nil {
			return result, err
		}
		credential := "wlc_" + secret
		// the namespace prefix is included in the digest and never accepted by
		// the human control-session parser.
		digestValue := sha256.Sum256([]byte(credential))
		sealed, err := d.storageKey.Seal(workloadCredentialContext(id), []byte(credential))
		if err != nil {
			return result, err
		}
		claims, _ := json.Marshal(c)
		identityExpiry := time.Unix(c.ExpiresAt, 0)
		var deadline *time.Time
		lease := minTime(now.Add(WorkloadLease), identityExpiry)
		if p.MaxDurationSeconds > 0 {
			deadline = new(now.Add(time.Duration(p.MaxDurationSeconds) * time.Second))
			lease = minTime(lease, *deadline)
		}
		_, err = tx.Exec(ctx, `INSERT INTO control.workload_sessions(id,team_id,project_key,workload_name,repository_id,run_id,run_attempt,check_run_id,public_key,request_digest,claims,credential_digest,credential_ciphertext,storage_key_id,created_at,renewed_at,lease_expires_at,expires_at,provider,session_nonce,binding,identity_expires_at) VALUES($1,$2,$3,$4,$5,$6,$7,$8,$9,$10,convert_from($11::bytea,'UTF8')::jsonb,$12,$13,$14,$15,$15,$16,$17,$18,$19,$20,$21)`, id, r.TeamID, r.ProjectKey, r.Workload, nullableText(repository), nullableText(run), nullableText(attempt), nullableText(check), []byte(r.PublicKey), requestDigest[:], claims, digestValue[:], sealed, d.storageKey.CurrentID(), now, lease, deadline, c.Provider, r.Nonce, workloadBinding(r.TeamID, r.ProjectKey, r.Workload, r.SourceFingerprint, c), identityExpiry)
		if err != nil {
			return result, err
		}
		for _, s := range services {
			tag, err := tx.Exec(ctx, `INSERT INTO control.workload_session_services(workload_session_id,service_id,service) SELECT $1,applied.service_id,applied.service FROM control.applied_project_services applied JOIN control.services service ON service.id=applied.service_id JOIN control.deployments deployment ON deployment.id=applied.deployment_id AND deployment.deleted_at IS NULL WHERE applied.team_id=$2 AND applied.project_key=$3 AND applied.service=$4 AND service.enabled AND service.deleted_at IS NULL AND deployment.name=$5`, id, r.TeamID, r.ProjectKey, s, p.Deployment)
			if err != nil {
				return result, err
			}
			if tag.RowsAffected() != 1 {
				return result, ErrWorkloadDenied
			}
		}
		if err = workloadAudit(ctx, tx, id, "start", "", now); err != nil {
			return result, err
		}
	} else {
		return result, err
	}
	// one signed jti may only resume its exact committed session/assertion.
	if c.GitHub != nil {
		var reused bool
		if err = tx.QueryRow(ctx, `SELECT EXISTS(SELECT 1 FROM control.workload_sessions WHERE team_id=$1 AND project_key=$2 AND session_nonce=$3 AND id<>$4)`, r.TeamID, r.ProjectKey, r.Nonce, id).Scan(&reused); err != nil {
			return result, err
		}
		if reused {
			return result, ErrWorkloadConflict
		}
		if err = consumeWorkloadAssertion(ctx, tx, id, c); err != nil {
			return result, err
		}
	}
	if err = q.FlushChangePublications(ctx); err != nil {
		return result, err
	}
	if _, err = tx.Exec(ctx, "SET CONSTRAINTS ALL IMMEDIATE"); err != nil {
		return result, err
	}
	if c.Validate(clock.current()) != nil {
		return result, ErrWorkloadDenied
	}
	result, err = d.workloadSession(ctx, tx, id, clock.current())
	if err != nil {
		return result, err
	}
	if c.Validate(clock.current()) != nil || !result.LeaseExpiresAt.After(clock.current()) {
		return WorkloadSession{}, ErrWorkloadDenied
	}
	return result, tx.Commit(ctx)
}

// both uniqueness domains can be absent. reserve them in a fixed order so
// different nonces for one GitHub execution converge on its committed session,
// while unrelated jobs in the same project keep progressing.
func workloadExchangeReservations(r ExchangeWorkloadRequest) []string {
	key := func(kind string, values ...string) string {
		encoded, _ := json.Marshal(append([]string{r.TeamID, r.ProjectKey}, values...))
		return "tnl:workload-exchange:" + kind + ":" + string(encoded)
	}
	keys := []string{key("nonce", r.Nonce)}
	if g := r.Execution.GitHub; g != nil {
		keys = append(keys, key("github", g.RepositoryID, g.RunID, g.RunAttempt, g.CheckRunID))
	}
	slices.Sort(keys)
	return keys
}

func workloadAudit(ctx context.Context, tx pgx.Tx, id, event, service string, now time.Time) error {
	_, err := tx.Exec(ctx, `INSERT INTO control.workload_audit(workload_session_id,event,service_id,occurred_at) VALUES($1,$2,$3,$4)`, id, event, nullableText(service), now)
	return err
}

func (d *Database) workloadSession(ctx context.Context, tx pgx.Tx, id string, now time.Time) (r WorkloadSession, err error) {
	q := controlstatedb.New(tx)
	row, err := q.GetWorkloadSession(ctx, id)
	if err != nil {
		return r, publisherLookupError(err, ErrWorkloadDenied)
	}
	r = WorkloadSession{ID: row.ID, TeamID: row.TeamID, ProjectKey: row.ProjectKey, Workload: row.WorkloadName, Provider: row.Provider, LeaseExpiresAt: row.LeaseExpiresAt.Time, RenewAfter: row.RenewedAt.Time.Add(WorkloadRenewAfter), RenewalSequence: row.RenewalSequence}
	if row.ExpiresAt.Valid {
		r.ExpiresAt = new(row.ExpiresAt.Time)
		r.RenewAfter = minTime(r.RenewAfter, *r.ExpiresAt)
	}
	r.Binding = row.Binding
	r.IdentityExpiresAt = row.IdentityExpiresAt.Time
	if row.Provider == "github" {
		var claims oidc.WorkloadExecution
		if err = json.Unmarshal(row.Claims, &claims); err != nil {
			return r, err
		}
		if claims.GitHub == nil {
			return r, ErrWorkloadDenied
		}
		g := claims.GitHub
		r.GitHub = &WorkloadGitHubExecution{RepositoryID: g.RepositoryID, RepositoryOwnerID: g.RepositoryOwnerID, RunID: row.RunID.String, RunAttempt: row.RunAttempt.String, CheckRunID: row.CheckRunID.String}
	}
	if row.RevokedAt.Valid {
		return r, ErrWorkloadDenied
	}
	if now.Before(row.CreatedAt.Time) || now.Before(row.RenewedAt.Time) || !r.LeaseExpiresAt.After(now) || r.ExpiresAt != nil && !r.ExpiresAt.After(now) || !r.IdentityExpiresAt.After(now) {
		return r, ErrWorkloadExpired
	}
	secret, _, err := d.storageKey.Open(row.StorageKeyID, workloadCredentialContext(id), row.CredentialCiphertext)
	if err != nil {
		return r, err
	}
	defer clear(secret)
	r.Credential = string(secret)
	r.Subject = workloadSubject(id)
	observability.WorkloadExecution(ctx, id, row.RunID.String, row.RunAttempt.String, row.CheckRunID.String)
	r.ServiceIDs = []string{}
	services, err := q.ListWorkloadSessionServices(ctx, id)
	if err != nil {
		return r, err
	}
	for _, service := range services {
		r.ServiceIDs = append(r.ServiceIDs, service.ServiceID)
	}
	slices.Sort(r.ServiceIDs)
	return r, nil
}

type WorkloadRenewal struct {
	Sequence  int64
	Signature []byte
}

func (d *Database) RenewWorkloadSession(ctx context.Context, id, credential string, proof WorkloadRenewal, now time.Time) (r WorkloadSession, retErr error) {
	if proof.Sequence <= 0 || len(proof.Signature) != ed25519.SignatureSize {
		return r, ErrWorkloadDenied
	}
	clock := newAuthorizationClock(now)
	tx, err := d.pool.Begin(ctx)
	if err != nil {
		return r, err
	}
	defer rollback(ctx, tx, "renew workload", &retErr)()
	current, err := lockWorkloadCredential(ctx, tx, credential, "", clock)
	if err != nil {
		return r, err
	}
	if current.ID != id || !ed25519.Verify(current.PublicKey, workloadproof.Renew(id, proof.Sequence), proof.Signature) {
		return r, ErrWorkloadDenied
	}
	var sequence int64
	if err = tx.QueryRow(ctx, `SELECT renewal_sequence FROM control.workload_sessions WHERE id=$1`, id).Scan(&sequence); err != nil {
		return r, err
	}
	// the current proof is an idempotent retry, not another lease extension.
	if proof.Sequence != sequence {
		if sequence == math.MaxInt64 || proof.Sequence != sequence+1 {
			return r, ErrWorkloadDenied
		}
		_, err = tx.Exec(ctx, `UPDATE control.workload_sessions SET renewal_sequence=$3,
		    lease_expires_at=CASE WHEN renewed_at<=$2::timestamptz-interval '30 seconds' THEN LEAST($2::timestamptz+interval '90 seconds',expires_at,identity_expires_at) ELSE lease_expires_at END,
		    renewed_at=CASE WHEN renewed_at<=$2::timestamptz-interval '30 seconds' THEN $2 ELSE renewed_at END
		    WHERE id=$1`, id, now, proof.Sequence)
		if err == nil {
			err = workloadAudit(ctx, tx, id, "renew", "", now)
		}
	}
	if err != nil {
		return r, err
	}
	if err = controlstatedb.New(tx).FlushChangePublications(ctx); err != nil {
		return r, err
	}
	if _, err = tx.Exec(ctx, "SET CONSTRAINTS ALL IMMEDIATE"); err != nil {
		return r, err
	}
	if !current.liveAt(clock.current()) {
		return r, ErrWorkloadDenied
	}
	r, err = d.workloadSession(ctx, tx, id, clock.current())
	if err != nil {
		return r, err
	}
	if !current.liveAt(clock.current()) || !r.LeaseExpiresAt.After(clock.current()) {
		return WorkloadSession{}, ErrWorkloadDenied
	}
	return r, tx.Commit(ctx)
}

func (d *Database) RevokeWorkloadSession(ctx context.Context, id, credential string, now time.Time) (retErr error) {
	return retryCredentialFence(ctx, func() (retErr error) {
		tx, err := d.pool.Begin(ctx)
		if err != nil {
			return err
		}
		defer rollback(ctx, tx, "revoke workload", &retErr)()
		digest := sha256.Sum256([]byte(credential))
		var team string
		if err = tx.QueryRow(ctx, `SELECT team_id FROM control.workload_sessions WHERE id=$1 AND credential_digest=$2`, id, digest[:]).Scan(&team); err != nil {
			return publisherLookupError(err, ErrWorkloadDenied)
		}
		if _, err = controlstatedb.New(tx).LockLocalTeamForSession(ctx, team); err != nil {
			return err
		}
		if err = lockWorkloadRevocationParents(ctx, tx, id); err != nil {
			return err
		}
		// admission holds this exact session FOR SHARE, after its service/run
		// parents. no publication parent is acquired after the revocation fence.
		// retention may have removed the proof during the authority wait.
		var authenticated string
		if err = tx.QueryRow(ctx, `SELECT id FROM control.workload_sessions WHERE id=$1 AND credential_digest=$2 FOR UPDATE NOWAIT`, id, digest[:]).Scan(&authenticated); err != nil {
			return publisherLookupError(credentialFenceWait(err), ErrWorkloadDenied)
		}
		tag, err := tx.Exec(ctx, `UPDATE control.workload_sessions SET revoked_at=$2 WHERE id=$1 AND revoked_at IS NULL`, id, now)
		if err != nil {
			return err
		}
		if tag.RowsAffected() != 0 {
			if err = workloadAudit(ctx, tx, id, "revoke", "", now); err != nil {
				return err
			}
		}
		return tx.Commit(ctx)
	})
}

type WorkloadServiceAuthorization struct {
	Subject        VisitorSubject `json:"subject"`
	ServiceID      string         `json:"service_id"`
	ValidUntil     time.Time      `json:"valid_until"`
	PolicyRevision int64          `json:"policy_revision,string"`
}

// VisitorSubjectAccess is shared by human and workload data-plane adapters.
// call while holding the service/team admission lock; it never grants access
// from human membership to a workload or expands the issued service snapshot.
func VisitorSubjectAccess(ctx context.Context, tx pgx.Tx, service string, subject VisitorSubject, now time.Time) (time.Time, int64, error) {
	if subject.Validate() != nil {
		return time.Time{}, 0, ErrServiceAccess
	}
	if subject.Kind == tunnelv1.VisitorRegisteredKey {
		facts, err := deploymentConnectAuthority(ctx, tx, subject.GrantID, subject.KeyID, service, now)
		return facts.ExpiresAt, facts.Revision, err
	}
	if subject.Kind == tunnelv1.VisitorHumanDevice {
		var found bool
		if err := tx.QueryRow(ctx, `SELECT EXISTS(SELECT 1 FROM control.visitor_devices WHERE id=$1 AND identity_id=$2 AND revoked_at IS NULL)`, subject.DeviceID, subject.IdentityID).Scan(&found); err != nil {
			return time.Time{}, 0, err
		}
		if !found {
			return time.Time{}, 0, ErrServiceAccess
		}
		return privateVisitorAccess(ctx, tx, service, subject.IdentityID, now)
	}
	clock := newAuthorizationClock(now)
	if err := lockWorkloadAdmission(ctx, tx, subject.WorkloadSessionID); err != nil {
		return time.Time{}, 0, publisherLookupError(err, ErrServiceAccess)
	}
	var until time.Time
	var revision int64
	var run, attempt, check string
	err := tx.QueryRow(ctx, `SELECT LEAST(w.lease_expires_at,w.expires_at,w.identity_expires_at,$3::timestamptz+interval '90 seconds'),p.revision,COALESCE(w.run_id,''),COALESCE(w.run_attempt,''),COALESCE(w.check_run_id,'') FROM control.workload_sessions w JOIN control.workload_session_services rights ON rights.workload_session_id=w.id AND rights.service_id=$2 JOIN control.services s ON s.id=rights.service_id AND s.team_id=w.team_id AND s.enabled AND s.deleted_at IS NULL JOIN control.teams t ON t.id=w.team_id AND t.deleted_at IS NULL JOIN control.applied_projects p ON p.team_id=w.team_id AND p.project_key=w.project_key WHERE w.id=$1 AND w.revoked_at IS NULL AND w.lease_expires_at>$3 AND w.identity_expires_at>$3 AND (w.expires_at IS NULL OR w.expires_at>$3)`, subject.WorkloadSessionID, service, clock.current()).Scan(&until, &revision, &run, &attempt, &check)
	until = minTime(until, now.Add(WorkloadLease))
	if err == nil {
		observability.WorkloadExecution(ctx, subject.WorkloadSessionID, run, attempt, check)
	}
	return until, revision, publisherLookupError(err, ErrServiceAccess)
}

func (d *Database) CheckWorkloadService(ctx context.Context, credential, service string, now time.Time) (r WorkloadServiceAuthorization, retErr error) {
	clock := newAuthorizationClock(now)
	tx, err := d.pool.Begin(ctx)
	if err != nil {
		return r, err
	}
	defer rollback(ctx, tx, "check workload service", &retErr)()
	if err = lockServiceForRun(ctx, tx, service); err != nil {
		return r, err
	}
	var team string
	if err = tx.QueryRow(ctx, `SELECT COALESCE(team_id,'') FROM control.services WHERE id=$1`, service).Scan(&team); err != nil {
		return r, publisherLookupError(err, ErrWorkloadDenied)
	}
	if team == "" {
		return r, ErrWorkloadDenied
	}
	source, err := lockWorkloadCredential(ctx, tx, credential, team, clock)
	if err != nil {
		return r, err
	}
	r.Subject = workloadSubject(source.ID)
	r.ServiceID = service
	r.ValidUntil, r.PolicyRevision, err = VisitorSubjectAccess(ctx, tx, service, r.Subject, clock.current())
	if err != nil {
		return r, err
	}
	r.ValidUntil = minTime(r.ValidUntil, now.Add(WorkloadLease))
	if !source.liveAt(clock.current()) || !r.ValidUntil.After(clock.current()) {
		return WorkloadServiceAuthorization{}, ErrWorkloadDenied
	}
	return r, tx.Commit(ctx)
}

// a trace-safe execution reference contains no JWT, credential or public key.
func (r WorkloadSession) ExecutionReference() string {
	if r.GitHub == nil {
		return ""
	}
	return r.GitHub.RunID + "/" + r.GitHub.RunAttempt + "/" + r.GitHub.CheckRunID
}
