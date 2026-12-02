package state

import (
	"context"
	"crypto/ed25519"
	"errors"
	"testing"
	"time"
)

func credentialFenceWorkloads(t *testing.T) (*Database, ExchangeWorkloadRequest, WorkloadSession, WorkloadSession, ed25519.PrivateKey, time.Time) {
	t.Helper()
	d, now := newControlStateIntegrationDatabase(t, "workload_credential_fences")
	r := appliedProjectRequest(t, d, now)
	r.Configuration = workloadConfiguration()
	r = selectedProjectRequest(r, "production")
	if _, err := d.ApplyProjectConfiguration(t.Context(), r); err != nil {
		t.Fatal(err)
	}
	first, _ := workloadExchange(t, r, now)
	session, err := d.ExchangeWorkload(t.Context(), first, now)
	if err != nil {
		t.Fatal(err)
	}
	second, key := workloadExchange(t, r, now)
	execution := *second.Execution.GitHub
	execution.RunID, execution.CheckRunID, execution.JTI = "333", "444", "second-assertion"
	second.Execution.GitHub = &execution
	signWorkloadRequest(&second, key)
	independent, err := d.ExchangeWorkload(t.Context(), second, now)
	if err != nil {
		t.Fatal(err)
	}
	return d, first, session, independent, key, now
}

func TestIntegrationWorkloadRevocationFencesPreviousAndCurrentAdmission(t *testing.T) {
	for _, current := range []bool{false, true} {
		name := "previous"
		if current {
			name = "current"
		}
		t.Run(name, func(t *testing.T) {
			d, _, session, independent, key, now := credentialFenceWorkloads(t)
			ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
			defer cancel()
			gate, err := d.pool.Begin(ctx)
			if err != nil {
				t.Fatal(err)
			}
			defer rollbackTestTransaction(t, gate)
			service := session.ServiceIDs[0]
			if err := lockServiceForRun(ctx, gate, service); err != nil {
				t.Fatal(err)
			}
			// previous readers held only service authority; current readers also
			// fence the exact session. revocation must exclude both during rollout.
			if current {
				if _, _, err := VisitorSubjectAccess(ctx, gate, service, session.Subject, now); err != nil {
					t.Fatal(err)
				}
			}
			workers := newIntegrationWorkers(t, cancel)
			defer workers.stop()
			done := make(chan error, 1)
			workers.Go(func() { done <- d.RevokeWorkloadSession(ctx, session.ID, session.Credential, now) })
			pid := waitForPostgresBlock(t, ctx, d, int32(gate.Conn().PgConn().PID()), done)
			progress := make(chan error, 1)
			workers.Go(func() {
				_, err := d.RenewWorkloadSession(ctx, independent.ID, independent.Credential, signWorkloadRenewal(independent, key), now.Add(31*time.Second))
				progress <- err
			})
			if blocked := observePublisherVisitorPolicyProgress(t, ctx, d, pid, progress); blocked != "" {
				t.Fatal("revocation queued an independent workload renewal", blocked)
			}
			if err := gate.Commit(ctx); err != nil {
				t.Fatal(err)
			}
			if err := awaitIntegrationResult(t, ctx, done); err != nil {
				t.Fatal(err)
			}
			if _, err := d.CheckWorkloadService(ctx, session.Credential, service, now); !errors.Is(err, ErrWorkloadDenied) {
				t.Fatal("committed revocation still admitted its session", err)
			}
			if _, err := d.CheckWorkloadService(ctx, independent.Credential, service, now.Add(31*time.Second)); err != nil {
				t.Fatal("revocation removed another job's captured rights", err)
			}
		})
	}
}
