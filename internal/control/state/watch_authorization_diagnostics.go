package state

import (
	"context"
	"sync"
	"time"
)

// WatchAuthorizationTiming contains request-local counts and driver timings.
// query time includes round trips and lock waits; it is not server execution
// time. rollback time is separate, including cleanup after cancellation.
type WatchAuthorizationTiming struct {
	Attempts, Retries, FailedAttempts int
	Acquires, Queries, Rollbacks      int
	Acquire, Query, Rollback          time.Duration
	Phase                             string
}

// WatchAuthorizationDiagnostics retains no SQL, arguments, credentials, or
// errors. the HTTP owner takes a snapshot after its sequential checks return.
type WatchAuthorizationDiagnostics struct {
	mu     sync.Mutex
	timing WatchAuthorizationTiming
}

type watchAuthorizationDiagnosticsKey struct{}

func WithWatchAuthorizationDiagnostics(ctx context.Context) (context.Context, *WatchAuthorizationDiagnostics) {
	detail := &WatchAuthorizationDiagnostics{}
	return context.WithValue(ctx, watchAuthorizationDiagnosticsKey{}, detail), detail
}

func watchAuthorizationDiagnostics(ctx context.Context) *WatchAuthorizationDiagnostics {
	detail, _ := ctx.Value(watchAuthorizationDiagnosticsKey{}).(*WatchAuthorizationDiagnostics)
	return detail
}

func (d *WatchAuthorizationDiagnostics) Snapshot() WatchAuthorizationTiming {
	d.mu.Lock()
	defer d.mu.Unlock()
	return d.timing
}

func (d *WatchAuthorizationDiagnostics) attempt(retry bool) {
	if d == nil {
		return
	}
	d.mu.Lock()
	defer d.mu.Unlock()
	d.timing.Attempts++
	if retry {
		d.timing.Retries++
	}
}

func (d *WatchAuthorizationDiagnostics) failedAttempt() {
	if d == nil {
		return
	}
	d.mu.Lock()
	defer d.mu.Unlock()
	d.timing.FailedAttempts++
}

func (d *WatchAuthorizationDiagnostics) phase(phase string) {
	if d == nil || phase == "rollback" {
		return
	}
	d.mu.Lock()
	defer d.mu.Unlock()
	d.timing.Phase = phase
}

func (d *WatchAuthorizationDiagnostics) acquired(elapsed time.Duration) {
	if d == nil {
		return
	}
	d.mu.Lock()
	defer d.mu.Unlock()
	d.timing.Acquires++
	d.timing.Acquire += elapsed
}

func (d *WatchAuthorizationDiagnostics) queried(operation string, elapsed time.Duration) {
	if d == nil {
		return
	}
	d.mu.Lock()
	defer d.mu.Unlock()
	if operation == "rollback" {
		d.timing.Rollbacks++
		d.timing.Rollback += elapsed
		return
	}
	d.timing.Queries++
	d.timing.Query += elapsed
}
