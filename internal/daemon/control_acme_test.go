package daemon

import (
	"context"
	"errors"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"
)

func TestACMEAccountRetriesBeforeStartingCertificateWorkers(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		ready := make(chan struct{})
		accountDone := make(chan error, 1)
		var attempts atomic.Int32
		go func() {
			accountDone <- runACMEAccount(ctx, ready, func(attempt context.Context) error {
				count := attempts.Add(1)
				deadline, ok := attempt.Deadline()
				if !ok || time.Until(deadline) != 30*time.Second {
					t.Error("account reconciliation lacks its operation deadline")
				}
				if count == 1 {
					return errors.New("CA unavailable")
				}
				return nil
			})
		}()
		started := make(chan struct{}, 2)
		workersDone := make(chan error, 2)
		for range 2 {
			go func() {
				workersDone <- runAfterACMEAccount(ctx, ready, func() error {
					started <- struct{}{}
					<-ctx.Done()
					return nil
				})
			}()
		}
		synctest.Wait()
		if attempts.Load() != 1 || len(started) != 0 {
			t.Fatal("certificate workers ran before account reconciliation")
		}
		time.Sleep(5 * time.Second)
		synctest.Wait()
		if attempts.Load() != 2 || len(started) != 2 {
			t.Fatal("certificate workers did not start after account recovery")
		}
		select {
		case err := <-accountDone:
			t.Fatalf("account component exited after initialization: %v", err)
		default:
		}
		cancel()
		if err := <-accountDone; err != nil {
			t.Fatal(err)
		}
		for range 2 {
			if err := <-workersDone; err != nil {
				t.Fatal(err)
			}
		}
	})
}

func TestACMEAccountCancellationJoinsPendingReconciliation(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		ready := make(chan struct{})
		accountDone, workerDone := make(chan error, 1), make(chan error, 1)
		go func() {
			accountDone <- runACMEAccount(ctx, ready, func(attempt context.Context) error {
				<-attempt.Done()
				return attempt.Err()
			})
		}()
		go func() {
			workerDone <- runAfterACMEAccount(ctx, ready, func() error {
				t.Error("certificate worker started during account outage")
				return nil
			})
		}()
		synctest.Wait()
		cancel()
		if err := <-accountDone; err != nil {
			t.Fatal(err)
		}
		if err := <-workerDone; err != nil {
			t.Fatal(err)
		}
		select {
		case <-ready:
			t.Fatal("canceled reconciliation marked the account ready")
		default:
		}
	})
}

func TestACMEAccountRetriesTimedOutReconciliation(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		ready := make(chan struct{})
		done := make(chan error, 1)
		var attempts atomic.Int32
		go func() {
			done <- runACMEAccount(ctx, ready, func(attempt context.Context) error {
				if attempts.Add(1) == 1 {
					<-attempt.Done()
					return attempt.Err()
				}
				return nil
			})
		}()
		synctest.Wait()
		time.Sleep(34 * time.Second)
		synctest.Wait()
		if attempts.Load() != 1 {
			t.Fatal("timed-out account attempt bypassed retry backoff")
		}
		time.Sleep(time.Second)
		<-ready
		if attempts.Load() != 2 {
			t.Fatal("timed-out account attempt was not retried")
		}
		cancel()
		if err := <-done; err != nil {
			t.Fatal(err)
		}
	})
}
