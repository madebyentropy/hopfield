package state

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgconn"
)

func TestCredentialFenceRetryPreservesIndependentCleanupFailure(t *testing.T) {
	cleanup := errors.New("rollback failed")
	calls := 0
	err := retryCredentialFence(t.Context(), func() error {
		calls++
		return errors.Join(errCredentialFenceChanged, cleanup)
	})
	if calls != 1 || !errors.Is(err, cleanup) || !errors.Is(err, errCredentialFenceChanged) {
		t.Fatal("retry discarded an independent rollback failure", calls, err)
	}
}

func TestCredentialFenceRetryKeepsCancellationAndBudget(t *testing.T) {
	ctx, cancel := context.WithCancelCause(t.Context())
	cause := errors.New("request stopped")
	calls := 0
	err := retryCredentialFence(ctx, func() error {
		calls++
		cancel(cause)
		return errCredentialFenceChanged
	})
	if calls != 1 || !errors.Is(err, cause) {
		t.Fatal("retry continued after request cancellation", calls, err)
	}
	calls = 0
	err = retryCredentialFence(t.Context(), func() error {
		calls++
		return errCredentialFenceChanged
	})
	if calls != 8 || !errors.Is(err, errCredentialFenceChanged) {
		t.Fatal("retry exceeded its whole-transaction budget", calls, err)
	}
	wait := &pgconn.PgError{Code: "55P03"}
	if credentialFenceWait(wait) != errCredentialFenceChanged {
		t.Fatal("NOWAIT exclusion did not restart the whole transaction")
	}
	cleanup := errors.New("independent failure")
	joined := errors.Join(wait, cleanup)
	if credentialFenceWait(joined) != joined {
		t.Fatal("NOWAIT classification discarded an independent failure")
	}
	broken := &pgconn.PgError{Code: "42501"}
	if credentialFenceWait(broken) != broken {
		t.Fatal("permission error became a retryable lock wait")
	}
}

func TestWorkloadCredentialRetainsOriginalDeadlines(t *testing.T) {
	now := time.Unix(1_800_000_000, 0)
	maximum := now.Add(time.Hour)
	source := workloadAuthority{LeaseExpiresAt: now.Add(time.Second), IdentityExpiresAt: now.Add(time.Minute), ExpiresAt: &maximum}
	if !source.liveAt(now) || source.liveAt(source.LeaseExpiresAt) {
		t.Fatal("a wait renewed the original source lease")
	}
	source.LeaseExpiresAt = maximum
	if source.liveAt(source.IdentityExpiresAt) {
		t.Fatal("a wait outlived the original identity proof")
	}
	source.IdentityExpiresAt = maximum.Add(time.Hour)
	if source.liveAt(maximum) {
		t.Fatal("a wait outlived the fixed workload deadline")
	}
}
