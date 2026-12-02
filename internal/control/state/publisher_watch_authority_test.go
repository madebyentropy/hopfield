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
	executed, failAt  int
	execErr           error
}

func (b *watchBatchResults) Exec() (pgconn.CommandTag, error) {
	b.executed++
	if b.executed == b.failAt {
		return pgconn.NewCommandTag("SELECT 0"), b.execErr
	}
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
	conflict := &pgconn.PgError{Code: "40001", Routine: "ExecLockRows"}
	repeated := *conflict
	different := *conflict
	different.Routine = "other"
	for _, tc := range []struct {
		name              string
		scanErr, closeErr error
		locked            int64
		want              error
		independent       bool
	}{
		{"authorized", nil, nil, 1, nil, false},
		{"missing owner", nil, nil, 0, ErrServiceAccess, false},
		{"missing run", pgx.ErrNoRows, nil, 1, ErrServiceAccess, false},
		{"missing run and close failure", pgx.ErrNoRows, cleanup, 1, ErrServiceAccess, true},
		{"conflict", conflict, conflict, 1, conflict, false},
		{"conflict decoded twice", conflict, &repeated, 1, conflict, false},
		{"different conflict on close", conflict, &different, 1, conflict, true},
		{"conflict and close failure", conflict, cleanup, 1, conflict, true},
		{"repeated conflict joined with close failure", conflict, errors.Join(&repeated, cleanup), 1, conflict, true},
		{"same conflict joined with close failure", conflict, errors.Join(conflict, cleanup), 1, conflict, true},
		{"successful read and close failure", nil, cleanup, 1, cleanup, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			batch := &watchBatchResults{scanErr: tc.scanErr, closeErr: tc.closeErr, locked: tc.locked}
			row := &watchAuthorizationRow{results: batch}
			err := row.Scan()
			if !batch.closed || !errors.Is(err, tc.want) {
				t.Fatalf("batch did not drain or changed the operation result: closed=%t err=%v", batch.closed, err)
			}
			var detail *WatchBatchCloseFailure
			if tc.independent {
				if !errors.As(err, &detail) || !errors.Is(err, tc.closeErr) ||
					tc.scanErr != nil && failure.Only(err, tc.want) {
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
			} else if errors.As(err, &detail) {
				t.Fatal("one server error was misclassified as an independent batch failure", err)
			} else if tc.want == ErrServiceAccess && err != ErrServiceAccess {
				t.Fatal("clean denial lost its stable sentinel", err)
			}
		})
	}
}

func TestPublisherWatchBatchCredentialFailuresDrainBeforeReturn(t *testing.T) {
	conflict := &pgconn.PgError{Code: "40001", Routine: "ExecLockRows"}
	cleanup := errors.New("credential batch close failed")
	for _, lock := range []struct {
		name string
		step int
	}{{"guest identity", 3}, {"identity", 4}, {"grant", 5}, {"key", 6}} {
		t.Run(lock.name, func(t *testing.T) {
			for _, closeErr := range []error{conflict, errors.Join(conflict, cleanup)} {
				batch := &watchBatchResults{locked: 1, failAt: lock.step, execErr: conflict, closeErr: closeErr}
				err := (&watchAuthorizationRow{results: batch}).Scan()
				if !batch.closed || !errors.Is(err, conflict) {
					t.Fatal("credential failure was lost or batch was not drained", err)
				}
				var independent *WatchBatchCloseFailure
				if errors.Is(closeErr, cleanup) != errors.As(err, &independent) {
					t.Fatal("credential cleanup failure was misclassified", err)
				}
			}
			missing := &watchBatchResults{locked: 1, failAt: lock.step}
			err := (&watchAuthorizationRow{results: missing}).Scan()
			if !missing.closed || lock.step == 3 && err != nil || lock.step != 3 && err != ErrServiceAccess {
				t.Fatal("missing credential was authorized or optional guest lock denied a team run", err)
			}
		})
	}
}
