package state

import (
	"context"
	"crypto/sha256"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/madebyentropy/tnl/internal/control/state/controlstatedb"
	"github.com/madebyentropy/tnl/internal/failure"
)

func appliedWorkloadRetryFixture(t *testing.T) (*Database, ApplyProjectConfigurationRequest, WorkloadSession) {
	t.Helper()
	d, now := newControlStateIntegrationDatabase(t, "applied_workload_retry")
	r := appliedProjectRequest(t, d, now)
	r.Configuration = workloadConfiguration()
	r = selectedProjectRequest(r, "production")
	applied, err := d.ApplyProjectConfiguration(t.Context(), r)
	if err != nil {
		t.Fatal(err)
	}
	exchange, _ := workloadExchange(t, r, now)
	session, err := d.ExchangeWorkload(t.Context(), exchange, now)
	if err != nil {
		t.Fatal(err)
	}
	exchange, key := workloadExchange(t, r, now)
	github := *exchange.Execution.GitHub
	github.RunID, github.CheckRunID, github.JTI = "333", "444", "apply-second-assertion"
	exchange.Execution.GitHub = &github
	signWorkloadRequest(&exchange, key)
	second, err := d.ExchangeWorkload(t.Context(), exchange, now)
	if err != nil {
		t.Fatal(err)
	}
	if second.ID > session.ID {
		session = second
	}
	r.ExpectedRevision = applied.Revision
	policy := r.Configuration.Workloads["test"]
	policy.Services, policy.MaxDurationSeconds = []string{"api"}, 60
	r.Configuration.Workloads["test"] = policy
	service := r.Configuration.Services["api"]
	service.Target = "api-next.internal:3000"
	r.Configuration.Services["api"] = service
	return d, r, session
}

func appliedWorkloadRetrySnapshot(t *testing.T, d *Database, r ApplyProjectConfigurationRequest) string {
	t.Helper()
	var saved string
	if err := d.pool.QueryRow(t.Context(), `WITH bindings AS (
		SELECT * FROM control.applied_project_services WHERE team_id=$1 AND project_key=$2
	) SELECT jsonb_build_array(
		(SELECT to_jsonb(project) FROM control.applied_projects project WHERE team_id=$1 AND project_key=$2),
		(SELECT jsonb_agg(binding ORDER BY service_id) FROM bindings binding),
		(SELECT jsonb_agg(service ORDER BY id) FROM control.services service WHERE id IN (SELECT service_id FROM bindings)),
		(SELECT jsonb_agg(deployment ORDER BY id) FROM control.deployments deployment WHERE team_id=$1 AND project_key=$2),
		(SELECT jsonb_agg(session ORDER BY id) FROM control.workload_sessions session WHERE team_id=$1 AND project_key=$2),
		(SELECT jsonb_agg(rights ORDER BY workload_session_id,service_id) FROM control.workload_session_services rights WHERE workload_session_id IN (SELECT id FROM control.workload_sessions WHERE team_id=$1 AND project_key=$2)),
		(SELECT jsonb_agg(event ORDER BY id) FROM control.service_audit_events event WHERE service_id IN (SELECT service_id FROM bindings)))::text`, r.TeamID, r.ProjectKey).Scan(&saved); err != nil {
		t.Fatal(err)
	}
	return saved
}

func appliedWorkloadRetryCaller(t *testing.T, ctx context.Context, d *Database) (*Database, *workloadFenceRollbackTracer) {
	t.Helper()
	control, err := Open(ctx, d.pool.Config().ConnString(), testStorageKey, "", d.managedURLMode)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(control.Close)
	config := control.pool.Config()
	trace := &workloadFenceRollbackTracer{connectionTracer: config.ConnConfig.Tracer.(*connectionTracer), ctx: ctx, rolled: make(chan struct{}, 1), continueRetry: make(chan struct{})}
	config.ConnConfig.Tracer = trace
	pool, err := pgxpool.NewWithConfig(ctx, config)
	if err != nil {
		t.Fatal(err)
	}
	control.pool.Close()
	control.pool = pool
	return control, trace
}

func appliedWorkloadProofCount(t *testing.T, d *Database, proof OIDCIdentity) int {
	t.Helper()
	jti := sha256.Sum256([]byte("tnl.service.actor.jti.v1\n" + proof.Issuer + "\n" + proof.AssertionID))
	var count int
	if err := d.pool.QueryRow(t.Context(), `SELECT count(*) FROM control.oidc_assertion_exchanges WHERE assertion_digest=$1 OR assertion_digest=$2`, proof.AssertionDigest[:], jti[:]).Scan(&count); err != nil {
		t.Fatal(err)
	}
	return count
}

func TestIntegrationAppliedProjectWorkloadRetryReleasesPreviousWriterParents(t *testing.T) {
	for _, parent := range []string{"project", "service"} {
		t.Run(parent, func(t *testing.T) {
			d, request, session := appliedWorkloadRetryFixture(t)
			ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
			defer cancel()
			control, trace := appliedWorkloadRetryCaller(t, ctx, d)
			gate, err := d.pool.Begin(ctx)
			if err != nil {
				t.Fatal(err)
			}
			defer rollbackTestTransaction(t, gate)
			if _, err := controlstatedb.New(gate).LockLocalTeamForSession(ctx, request.TeamID); err != nil {
				t.Fatal(err)
			}
			if _, err := gate.Exec(ctx, `SELECT id FROM control.workload_sessions WHERE id=$1 FOR UPDATE`, session.ID); err != nil {
				t.Fatal(err)
			}
			before := appliedWorkloadRetrySnapshot(t, d, request)
			proof := managementActorProof(t, d, request.ActorID, "apply-session-retry-"+parent, request.Now)
			call := WithServiceActorProof(ctx, proof, proof.Nonce)
			workers := newIntegrationWorkers(t, cancel)
			defer workers.stop()
			done := make(chan error, 1)
			var result AppliedProjectConfiguration
			workers.Go(func() {
				var err error
				result, err = control.ApplyProjectConfiguration(call, request)
				done <- err
			})
			select {
			case <-trace.rolled:
			case err := <-done:
				t.Fatal("apply did not roll back its exact session conflict", err)
			case <-ctx.Done():
				t.Fatal(ctx.Err())
			}
			if appliedWorkloadRetrySnapshot(t, d, request) != before || appliedWorkloadProofCount(t, d, proof) != 0 {
				t.Fatal("the failed apply leaked writes or consumed its signed actor")
			}
			var released string
			if err := gate.QueryRow(ctx, `SELECT id FROM control.workload_sessions
				WHERE team_id=$1 AND project_key=$2 AND id<>$3 FOR UPDATE NOWAIT`,
				request.TeamID, request.ProjectKey, session.ID).Scan(&released); err != nil {
				t.Fatal("partial inventory locks survived the failed apply", err)
			}
			// previous writers own the session first. they must acquire the
			// project/service after rollback, before the next complete attempt.
			if parent == "project" {
				_, err = controlstatedb.New(gate).ObserveAppliedProject(ctx, controlstatedb.ObserveAppliedProjectParams{TeamID: request.TeamID, ProjectKey: request.ProjectKey})
			} else {
				err = lockServiceForRun(ctx, gate, session.ServiceIDs[0])
			}
			if err != nil {
				t.Fatal("apply retained a parent across its retry", err)
			}
			if err := gate.Commit(ctx); err != nil {
				t.Fatal(err)
			}
			close(trace.continueRetry)
			if err := awaitIntegrationResult(t, ctx, done); err != nil {
				t.Fatal(err)
			}
			if result.Revision != request.ExpectedRevision+1 || appliedWorkloadProofCount(t, d, proof) != 2 {
				t.Fatal("retry duplicated its revision or failed to consume the actor exactly once")
			}
			var updated, deadline time.Time
			var rights int
			if err := d.pool.QueryRow(ctx, `SELECT project.updated_at,session.expires_at,
				(SELECT count(*) FROM control.workload_session_services WHERE workload_session_id=session.id)
				FROM control.applied_projects project JOIN control.workload_sessions session USING(team_id,project_key)
				WHERE session.id=$1`, session.ID).Scan(&updated, &deadline, &rights); err != nil || !updated.Equal(request.Now) || !deadline.Equal(request.Now.Add(time.Minute)) || rights != 1 {
				t.Fatal("retry changed the original mutation time or fixed workload cap", updated, deadline, rights, err)
			}
		})
	}
}

func TestIntegrationAppliedProjectWorkloadRetryKeepsOriginalActorAuthority(t *testing.T) {
	for _, completion := range []string{"expire", "remove", "cancel"} {
		t.Run(completion, func(t *testing.T) {
			d, request, session := appliedWorkloadRetryFixture(t)
			ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
			defer cancel()
			control, trace := appliedWorkloadRetryCaller(t, ctx, d)
			gate, err := d.pool.Begin(ctx)
			if err != nil {
				t.Fatal(err)
			}
			defer rollbackTestTransaction(t, gate)
			if _, err := controlstatedb.New(gate).LockLocalTeamForSession(ctx, request.TeamID); err != nil {
				t.Fatal(err)
			}
			if _, err := gate.Exec(ctx, `SELECT id FROM control.workload_sessions WHERE id=$1 FOR UPDATE`, session.ID); err != nil {
				t.Fatal(err)
			}
			proof := managementActorProof(t, d, request.ActorID, "apply-session-authority-"+completion, request.Now)
			proof.AssertionExpiry = request.Now.Add(2 * time.Second)
			call, stop := context.WithCancel(WithServiceActorProof(ctx, proof, proof.Nonce))
			defer stop()
			before := appliedWorkloadRetrySnapshot(t, d, request)
			workers := newIntegrationWorkers(t, cancel)
			defer workers.stop()
			entered := make(chan time.Time, 1)
			done := make(chan error, 1)
			workers.Go(func() {
				entered <- time.Now()
				_, err := control.ApplyProjectConfiguration(call, request)
				done <- err
			})
			select {
			case <-trace.rolled:
			case err := <-done:
				t.Fatal("apply did not reach its clean session rollback", err)
			case <-ctx.Done():
				t.Fatal(ctx.Err())
			}
			switch completion {
			case "expire":
				started := awaitIntegrationResult(t, ctx, entered)
				timer := time.NewTimer(time.Until(started.Add(2*time.Second + 50*time.Millisecond)))
				defer timer.Stop()
				select {
				case <-timer.C:
				case <-ctx.Done():
					t.Fatal(ctx.Err())
				}
			case "remove":
				if _, err := d.pool.Exec(ctx, `UPDATE control.identities SET disabled_at=$2 WHERE id=$1`, request.ActorID, request.Now); err != nil {
					t.Fatal(err)
				}
			case "cancel":
				stop()
			}
			if err := gate.Commit(ctx); err != nil {
				t.Fatal(err)
			}
			close(trace.continueRetry)
			expected := ErrControlAuthentication
			if completion == "cancel" {
				expected = context.Canceled
			}
			if err := awaitIntegrationResult(t, ctx, done); !failure.Only(err, expected) {
				t.Fatal("apply reset its original actor clock or lost cancellation", err)
			}
			if appliedWorkloadRetrySnapshot(t, d, request) != before || appliedWorkloadProofCount(t, d, proof) != 0 {
				t.Fatal("denied retry committed project/workload edits or consumed the actor")
			}
		})
	}
}
