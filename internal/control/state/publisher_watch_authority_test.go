package state

import (
	"errors"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/madebyentropy/tnl/internal/failure"
)

type watchBatchResults struct {
	pgx.BatchResults
	scanErr, closeErr error
	locked            int64
	closed            bool
}

func (b *watchBatchResults) Exec() (pgconn.CommandTag, error) {
	if b.locked == 0 {
		return pgconn.NewCommandTag("SELECT 0"), nil
	}
	return pgconn.NewCommandTag("SELECT 1"), nil
}

func (b *watchBatchResults) QueryRow() pgx.Row { return b }
func (b *watchBatchResults) Scan(...any) error { return b.scanErr }
func (b *watchBatchResults) Close() error {
	b.closed = true
	return b.closeErr
}

func TestPublisherWatchBatchDrainsAndPreservesIndependentFailure(t *testing.T) {
	cleanup := errors.New("independent batch close failure")
	conflict := &pgconn.PgError{Code: "40001"}
	for _, tc := range []struct {
		name              string
		scanErr, closeErr error
		locked            int64
		want              error
	}{
		{"authorized", nil, nil, 1, nil},
		{"missing owner", nil, nil, 0, ErrServiceAccess},
		{"missing run", pgx.ErrNoRows, nil, 1, ErrServiceAccess},
		{"missing run and close failure", pgx.ErrNoRows, cleanup, 1, ErrServiceAccess},
		{"conflict", conflict, conflict, 1, conflict},
		{"conflict and close failure", conflict, cleanup, 1, conflict},
	} {
		t.Run(tc.name, func(t *testing.T) {
			batch := &watchBatchResults{scanErr: tc.scanErr, closeErr: tc.closeErr, locked: tc.locked}
			row := &watchAuthorizationRow{results: batch}
			err := row.Scan()
			if !batch.closed || !errors.Is(err, tc.want) {
				t.Fatalf("batch did not drain or changed the operation result: closed=%t err=%v", batch.closed, err)
			}
			if tc.closeErr == cleanup {
				var detail *WatchBatchCloseFailure
				if !errors.As(err, &detail) || !errors.Is(err, cleanup) || failure.Only(err, tc.want) {
					t.Fatal("batch close failure was hidden by authorization or retry classification", err)
				}
				calls := 0
				_, retried := retryVisitorPreparation(t.Context(), time.Now(), func(time.Time) (struct{}, error) {
					calls++
					return struct{}{}, err
				})
				if calls != 1 || retried != err || classifyPublisherWatchError(err) != err {
					t.Fatal("batch close failure was discarded by a retry or contention classification")
				}
			} else if tc.want == ErrServiceAccess && err != ErrServiceAccess {
				t.Fatal("clean denial lost its stable sentinel", err)
			}
		})
	}
}
