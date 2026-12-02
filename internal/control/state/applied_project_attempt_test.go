package state

import (
	"context"
	"errors"
	"fmt"
	"testing"

	"github.com/jackc/pgx/v5/pgconn"
)

func TestWorkloadPolicyApplyRetriesOnlyItsSessionInventory(t *testing.T) {
	busy := &pgconn.PgError{Code: "55P03"}
	if workloadPolicySessionLockError(fmt.Errorf("session inventory: %w", busy)) != errWorkloadPolicySessionsBusy {
		t.Fatal("the session NOWAIT did not request a whole-transaction retry")
	}
	for _, err := range []error{
		busy, // an unclassified lock error from another statement is not retryable.
		&pgconn.PgError{Code: "42501"},
		&pgconn.PgError{Code: "23505"},
		context.DeadlineExceeded,
		errors.New("uncertain commit"),
	} {
		calls := 0
		_, got := retryWorkloadPolicyApply(t.Context(), func() (AppliedProjectConfiguration, error) {
			calls++
			return AppliedProjectConfiguration{}, err
		})
		if calls != 1 || got != err {
			t.Fatal("apply retried an unrelated failure", calls, got)
		}
	}
	other := errors.New("independent query failure")
	joined := errors.Join(busy, other)
	if workloadPolicySessionLockError(joined) != joined {
		t.Fatal("lock classification discarded an independent failure")
	}
}

func TestWorkloadPolicyApplyPreservesRollbackFailure(t *testing.T) {
	cleanup := errors.New("rollback failed")
	for _, err := range []error{
		&RollbackFailure{OperationErr: errWorkloadPolicySessionsBusy, RollbackErr: cleanup},
		errors.Join(errWorkloadPolicySessionsBusy, cleanup),
		errors.Join(errWorkloadPolicySessionsBusy, context.Canceled),
	} {
		calls := 0
		_, got := retryWorkloadPolicyApply(t.Context(), func() (AppliedProjectConfiguration, error) {
			calls++
			return AppliedProjectConfiguration{}, err
		})
		if calls != 1 || got != err {
			t.Fatal("apply treated failed cleanup as a clean retry", calls, got)
		}
		if IsUnavailable(got) {
			t.Fatal("apply hid an independent failure behind temporary contention", got)
		}
	}
}

func TestWorkloadPolicyApplyRetryBudgetAndCancellation(t *testing.T) {
	calls := 0
	_, err := retryWorkloadPolicyApply(t.Context(), func() (AppliedProjectConfiguration, error) {
		calls++
		return AppliedProjectConfiguration{}, errWorkloadPolicySessionsBusy
	})
	if calls != workloadPolicyApplyAttempts || err != errWorkloadPolicySessionsBusy {
		t.Fatal("apply exceeded its bounded session-conflict retry budget", calls, err)
	}
	if !IsUnavailable(err) {
		t.Fatal("known session contention did not retain its temporary outcome", err)
	}
	ctx, cancel := context.WithCancelCause(t.Context())
	cause := errors.New("original request stopped")
	calls = 0
	_, err = retryWorkloadPolicyApply(ctx, func() (AppliedProjectConfiguration, error) {
		calls++
		cancel(cause)
		return AppliedProjectConfiguration{}, errWorkloadPolicySessionsBusy
	})
	if calls != 1 || err != cause {
		t.Fatal("apply lost cancellation between clean attempts", calls, err)
	}
}

func TestWorkloadPolicyApplyDiscardsRolledBackResult(t *testing.T) {
	calls := 0
	result, err := retryWorkloadPolicyApply(t.Context(), func() (AppliedProjectConfiguration, error) {
		calls++
		if calls == 1 {
			return AppliedProjectConfiguration{Revision: 99}, errWorkloadPolicySessionsBusy
		}
		return AppliedProjectConfiguration{Revision: 2}, nil
	})
	if err != nil || calls != 2 || result.Revision != 2 {
		t.Fatal("apply acknowledged a result from a rolled-back attempt", calls, result.Revision, err)
	}
}
