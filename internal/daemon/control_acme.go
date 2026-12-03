package daemon

import (
	"context"
	"time"

	"github.com/madebyentropy/tnl/internal/failure"
	"github.com/madebyentropy/tnl/internal/workerloop"
)

// account reconciliation must not hold control api startup behind the ca.
// certificate workers wait for a persisted registration; all other work can serve.
func runACMEAccount(ctx context.Context, ready chan<- struct{}, reconcile func(context.Context) error) error {
	attempts, stop := context.WithCancel(ctx)
	defer stop()
	err := workerloop.Run(attempts, workerloop.Config{
		OperationTimeout: 30 * time.Second,
		IdleInterval:     5 * time.Second,
		Process: func(attempt context.Context) (bool, error) {
			if err := reconcile(attempt); err != nil {
				return false, err
			}
			close(ready)
			stop()
			return false, nil
		},
		OnError: func(err error) {
			if ctx.Err() == nil {
				logOperationalError(ctx, "reconcile ACME account", failure.ServerCertificateFailed, err)
			}
		},
	})
	if err != nil {
		return err
	}
	// a successfully initialized component must not end the serving process.
	<-ctx.Done()
	return nil
}

func runAfterACMEAccount(ctx context.Context, ready <-chan struct{}, run func() error) error {
	select {
	case <-ctx.Done():
		return nil
	case <-ready:
	}
	if ctx.Err() != nil {
		return nil
	}
	return run()
}
