package state

import (
	"context"
	"errors"
	"time"

	"github.com/jackc/pgx/v5/pgconn"
	"github.com/madebyentropy/tnl/internal/failure"
)

const workloadPolicyApplyAttempts = 8

var errWorkloadPolicySessionsBusy = errors.New("project workload sessions are busy")

// only the session inventory's NOWAIT can request another complete apply.
// the attempt owns rollback; its return proves that all prior writes and locks
// were discarded. a failed cleanup or uncertain commit is never retried.
// eight attempts bound this request's retry work; exhaustion returns unavailable
// without changing another session or restarting the original authorization clock.
func retryWorkloadPolicyApply(ctx context.Context, work func() (AppliedProjectConfiguration, error)) (AppliedProjectConfiguration, error) {
	for attempt := range workloadPolicyApplyAttempts {
		result, err := work()
		if !failure.Only(err, errWorkloadPolicySessionsBusy) || attempt+1 == workloadPolicyApplyAttempts {
			return result, err
		}
		timer := time.NewTimer(min(time.Duration(attempt+1)*5*time.Millisecond, 50*time.Millisecond))
		select {
		case <-ctx.Done():
			timer.Stop()
			return AppliedProjectConfiguration{}, context.Cause(ctx)
		case <-timer.C:
		}
	}
	panic("unreachable workload policy apply attempt")
}

// call only for errors from the workload-session locking statement, including
// its streamed rows. unrelated lock failures must keep their original meaning.
func workloadPolicySessionLockError(err error) error {
	var busy *pgconn.PgError
	if errors.As(err, &busy) && busy.Code == "55P03" && failure.Only(err, busy) {
		return errWorkloadPolicySessionsBusy
	}
	return err
}
