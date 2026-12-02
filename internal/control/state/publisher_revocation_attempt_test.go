package state

import (
	"context"
	"errors"
	"fmt"
	"testing"

	"github.com/jackc/pgx/v5/pgconn"
)

func TestPublisherRevocationRetriesOnlyChangedInventory(t *testing.T) {
	busy := errPublisherRevocationInventoryChanged
	independent := errors.New("independent rollback failure")
	for _, test := range []struct {
		name     string
		err      error
		attempts int
	}{
		{"success", nil, 1},
		{"changed inventory", busy, publisherRevocationAttempts},
		{"wrapped inventory change", fmt.Errorf("inventory: %w", busy), publisherRevocationAttempts},
		{"independent joined failure", errors.Join(busy, independent), 1},
		{"independent rollback failure", &RollbackFailure{OperationErr: busy, RollbackErr: independent}, 1},
		{"independent inner failure", fmt.Errorf("inventory: %w", errors.Join(busy, independent)), 1},
		{"malformed PostgreSQL error", (*pgconn.PgError)(nil), 1},
		{"unowned lock failure", &pgconn.PgError{Code: "55P03"}, 1},
		{"unknown failure", independent, 1},
	} {
		t.Run(test.name, func(t *testing.T) {
			attempts := 0
			err := retryPublisherRevocation(t.Context(), func() error {
				attempts++
				return test.err
			})
			if err != test.err || attempts != test.attempts {
				t.Fatal("revocation changed an error or exceeded its retry authority", err, attempts)
			}
		})
	}
	if !IsUnavailable(busy) || IsUnavailable(errors.Join(busy, independent)) {
		t.Fatal("inventory exhaustion hid an independent failure as temporary overload")
	}
}

func TestPublisherRevocationRetriesKeepCancellation(t *testing.T) {
	ctx, cancel := context.WithCancelCause(t.Context())
	defer cancel(nil)
	cause := errors.New("original caller stopped")
	attempts := 0
	err := retryPublisherRevocation(ctx, func() error {
		attempts++
		cancel(cause)
		return errPublisherRevocationInventoryChanged
	})
	if !errors.Is(err, cause) || attempts != 1 {
		t.Fatal("revocation replaced its caller's cancellation or started another attempt", err, attempts)
	}
}

func TestPublisherRevocationCanRetryACleanAttempt(t *testing.T) {
	attempts := 0
	err := retryPublisherRevocation(t.Context(), func() error {
		attempts++
		if attempts < 3 {
			return errPublisherRevocationInventoryChanged
		}
		return nil
	})
	if err != nil || attempts != 3 {
		t.Fatal("clean whole-attempt retry did not finish", err, attempts)
	}
}
