package ingress

import (
	"context"
	"errors"
	"net"
	"net/netip"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	ingressv1 "github.com/madebyentropy/tnl/pkg/api/control/private/ingress/v1"
)

func trafficFixture(t testing.TB) *trafficAdmission {
	t.Helper()
	c, err := (TrafficConfig{}).Resolve()
	if err != nil {
		t.Fatal(err)
	}
	p, err := (PendingConfig{}).Resolve()
	if err != nil {
		t.Fatal(err)
	}
	return newTrafficAdmission(c, p)
}

// tests snapshot admission and byte state together; production never needs to
// nest inventory and direction locks.
func (a *trafficAdmission) lockSnapshot() {
	a.mu.Lock()
	a.uploadMu.Lock()
	a.downloadMu.Lock()
}

func (a *trafficAdmission) unlockSnapshot() {
	a.downloadMu.Unlock()
	a.uploadMu.Unlock()
	a.mu.Unlock()
}

func TestDefaultTrafficAdmits1024VisitorsFromOneSource(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		a := trafficFixture(t)
		key := trafficKey{service: "service", id: "run", run: 1}
		source := netip.MustParseAddr("192.0.2.1")
		for range 1024 {
			if !a.process() {
				t.Fatal("default process rate rejected the browser burst")
			}
			releaseSource, reason := a.source(source)
			if releaseSource == nil {
				t.Fatal("default source budget rejected the browser burst", reason)
			}
			defer releaseSource()
			release, reason := a.acquire(key, a.config.Default)
			if release == nil {
				t.Fatal("default service budget rejected the browser burst", reason)
			}
			defer release.release()
		}
		if release, reason := a.acquire(key, a.config.Default); release != nil || reason != "service_connections" {
			t.Fatal("raised service concurrency was not enforced", reason)
		}
	})
}

func TestDefaultTrafficRateBurstAndPendingSourceStillBoundWork(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		a := trafficFixture(t)
		key := trafficKey{service: "service", id: "run", run: 1}
		for range 2000 {
			release, reason := a.acquire(key, a.config.Default)
			if release == nil {
				t.Fatal("default burst stopped at an old threshold", reason)
			}
			release.release()
		}
		if release, reason := a.acquire(key, a.config.Default); release != nil || reason != "service_connection_rate" {
			t.Fatal("raised connection burst was not enforced", reason)
		}
		time.Sleep(time.Second)
		release, reason := a.acquire(key, a.config.Default)
		if release == nil {
			t.Fatal("rate did not refill", reason)
		}
		release.release()
		source := netip.MustParseAddr("192.0.2.1")
		for range 128 {
			release, reason := a.acquirePending(key, source)
			if release == nil {
				t.Fatal("default pending budget stopped at an old threshold", reason)
			}
			defer release()
		}
		if release, reason := a.acquirePending(key, source); release != nil || reason != "pending_source_connections" {
			t.Fatal("raised pending source capacity was not enforced", reason)
		}
	})
}

func TestRunBucketsSurviveRefreshAndSeparateRuns(t *testing.T) {
	a := trafficFixture(t)
	l := a.config.Default
	l.Burst = 1
	l.Rate = 1
	l.RatePer = time.Hour
	key := trafficKey{service: "service", id: "run", run: 1}
	release, reason := a.acquire(key, l)
	if release == nil {
		t.Fatal(reason)
	}
	release.release()
	if release, reason := a.acquire(key, l); release != nil || reason != "service_connection_rate" {
		t.Fatal("same run refilled", reason)
	}
	if release, reason := a.acquire(trafficKey{service: "service", id: "run-2", run: 2}, l); release == nil {
		t.Fatal(reason)
	} else {
		release.release()
	}
	if release, reason := a.acquire(trafficKey{service: "other", id: "run", run: 1}, l); release == nil {
		t.Fatal(reason)
	} else {
		release.release()
	}
	for _, independent := range []trafficKey{
		{service: key.service, id: "different-run-id", run: key.run},
		{service: key.service, id: key.id, run: key.run + 1},
	} {
		if release, reason := a.acquire(independent, l); release == nil {
			t.Fatal("different exact run reused another run's rate bucket", reason)
		} else {
			release.release()
		}
	}
}

func TestRunTrafficApprovalCannotChangeOrRefill(t *testing.T) {
	a := trafficFixture(t)
	key := trafficKey{service: "service", id: "run", run: 1}
	limits := a.config.Default
	limits.TotalConnections = 1
	release, _ := a.acquire(key, limits)
	release.release()
	changed := limits
	changed.TotalConnections = 0
	if release, reason := a.acquire(key, changed); release != nil || reason != "invalid_traffic_projection" {
		t.Fatal("changed projection replaced immutable approval", reason)
	}
	if release, reason := a.acquire(key, limits); release != nil || reason != "service_connection_total" {
		t.Fatal("rejected projection reset totals", reason)
	}
}

func TestRunConcurrencyAndTotalsAreAtomic(t *testing.T) {
	a := trafficFixture(t)
	l := a.config.Default
	l.Connections = 3
	l.Burst = 100
	l.TotalConnections = 3
	var group sync.WaitGroup
	var accepted atomic.Int32
	releases := make(chan func(), 50)
	for range 50 {
		group.Go(func() {
			if release, _ := a.acquire(trafficKey{service: "service", id: "run", run: 1}, l); release != nil {
				accepted.Add(1)
				releases <- release.release
			}
		})
	}
	group.Wait()
	close(releases)
	if accepted.Load() != 3 {
		t.Fatal(accepted.Load())
	}
	for release := range releases {
		release()
		release()
	}
	if release, reason := a.acquire(trafficKey{service: "service", id: "run", run: 1}, l); release != nil || reason != "service_connection_total" {
		t.Fatal(reason)
	}
}

func TestEncryptedBytesTotalsWaitAndCancellation(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		a := trafficFixture(t)
		l := a.config.Default
		l.UploadBytes = 64 << 10
		l.TotalDownloadBytes = 4
		key := trafficKey{service: "service", id: "run", run: 1}
		release, _ := a.acquire(key, l)
		defer release.release()
		if err := a.bytes(t.Context(), release, false, 4, nil); err != nil {
			t.Fatal(err)
		}
		if err := a.bytes(t.Context(), release, false, 1, nil); err == nil {
			t.Fatal("total exceeded")
		}
		if err := a.bytes(t.Context(), release, true, 64<<10, nil); err != nil {
			t.Fatal(err)
		}
		start := time.Now()
		if err := a.bytes(t.Context(), release, true, 32<<10, nil); err != nil {
			t.Fatal(err)
		}
		if time.Since(start) < 500*time.Millisecond {
			t.Fatal("upload did not wait")
		}
		ctx, cancel := context.WithCancel(t.Context())
		cancel()
		if err := a.bytes(ctx, release, true, 1, nil); err == nil {
			t.Fatal("cancellation ignored")
		}
		time.Sleep(3 * time.Minute)
		a.mu.Lock()
		a.prune(time.Now())
		a.mu.Unlock()
		if err := a.bytes(t.Context(), release, false, 1, nil); err == nil {
			t.Fatal("idle pruning reset total")
		}
	})
}

func TestSourceAndPendingBudgetsUseIPv6Networks(t *testing.T) {
	a := trafficFixture(t)
	a.pending.SourceConnections = 1
	key := trafficKey{service: "service", id: "run", run: 1}
	one := netip.MustParseAddr("2001:db8::1")
	two := netip.MustParseAddr("2001:db8::2")
	release, reason := a.acquirePending(key, one)
	if release == nil {
		t.Fatal(reason)
	}
	if r, reason := a.acquirePending(trafficKey{service: "other", id: "run", run: 1}, two); r != nil || reason != "pending_source_connections" {
		t.Fatal(reason)
	}
	release()
	release()
	if r, reason := a.acquirePending(key, two); r == nil {
		t.Fatal(reason)
	} else {
		r()
	}
	a.config.SourceBurst = 1
	r, reason := a.source(one)
	if r == nil {
		t.Fatal(reason)
	}
	defer r()
	if r, reason := a.source(two); r != nil || reason != "source_connection_rate" {
		t.Fatal(reason)
	}
}

func TestRunTotalsRetireOnlyAfterTrustedRunClosure(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		a := trafficFixture(t)
		key := trafficKey{service: "service", id: "run", run: 1}
		l := a.config.Default
		l.TotalConnections = 1
		release, _ := a.acquire(key, l)
		release.release()
		time.Sleep(3 * time.Minute)
		if release, reason := a.acquire(key, l); release != nil || reason != "service_connection_total" {
			t.Fatal("refresh reset live totals", reason)
		}
		a.retireTerminal([]ingressv1.ServiceRunReference{{ServiceId: key.service, ServiceRunId: key.id, RunNumber: int64(key.run)}})
		time.Sleep(31 * time.Second)
		a.mu.Lock()
		a.prune(time.Now())
		_, exists := a.runs[key]
		a.mu.Unlock()
		if exists {
			t.Fatal("retired run retained total state")
		}
	})
}

func TestConcurrentByteDebitsAreAtomicAndDirectional(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		a := trafficFixture(t)
		limits := a.config.Default
		limits.TotalUploadBytes, limits.TotalDownloadBytes = 17, 23
		budget, reason := a.acquire(trafficKey{service: "service", id: "run", run: 1}, limits)
		if budget == nil {
			t.Fatal(reason)
		}
		defer budget.release()
		var workers sync.WaitGroup
		var upload, download atomic.Int32
		for range 100 {
			for _, direction := range []bool{true, false} {
				workers.Go(func() {
					err := a.bytes(t.Context(), budget, direction, 1, nil)
					if err == nil {
						if direction {
							upload.Add(1)
						} else {
							download.Add(1)
						}
					} else if err != trafficError("service_byte_total") {
						t.Error(err)
					}
				})
			}
		}
		workers.Wait()
		a.lockSnapshot()
		defer a.unlockSnapshot()
		if upload.Load() != 17 || download.Load() != 23 || budget.run.upload != 17 || budget.run.download != 23 ||
			a.uploads.tokens != float64(a.config.ProcessUpload)-17 || a.downloads.tokens != float64(a.config.ProcessDownload)-23 {
			t.Fatal("joint process/run debit exceeded or charged a failed reservation")
		}
	})
}

func TestReleasedByteHandleWakesWaiterAndCannotChargeReplacement(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		a := trafficFixture(t)
		limits := a.config.Default
		limits.UploadBytes = 64 << 10
		key := trafficKey{service: "service", id: "run", run: 1}
		budget, _ := a.acquire(key, limits)
		other := trafficFixture(t)
		if err := other.bytes(t.Context(), budget, true, 1, nil); err != trafficError("service_traffic_missing") {
			t.Fatal("one process accepted another process's budget handle", err)
		}
		if err := a.bytes(t.Context(), budget, true, 64<<10, nil); err != nil {
			t.Fatal(err)
		}
		started := time.Now()
		done := make(chan error, 1)
		go func() { done <- a.bytes(t.Context(), budget, true, 32<<10, nil) }()
		synctest.Wait()
		budget.release()
		budget.release()
		if err := <-done; !errors.Is(err, net.ErrClosed) || !time.Now().Equal(started) {
			t.Fatal("release did not wake byte waiter immediately", err)
		}
		a.retireTerminal([]ingressv1.ServiceRunReference{{ServiceId: key.service, ServiceRunId: key.id, RunNumber: 1}})
		replacement, reason := a.acquire(key, limits)
		if replacement == nil {
			t.Fatal(reason)
		}
		defer replacement.release()
		if budget.run == replacement.run {
			t.Fatal("retirement fixture did not replace the budget")
		}
		if err := a.bytes(t.Context(), budget, false, 1, nil); !errors.Is(err, net.ErrClosed) {
			t.Fatal("stale handle charged after retirement", err)
		}
		if replacement.run.download != 0 || replacement.run.active != 1 {
			t.Fatal("stale release or debit altered replacement")
		}
	})
}

func TestThrottledRunDoesNotBlockOtherRunsOrDirections(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		a := trafficFixture(t)
		limits := a.config.Default
		limits.UploadBytes = 64 << 10
		first, _ := a.acquire(trafficKey{service: "service", id: "first", run: 1}, limits)
		defer first.release()
		second, _ := a.acquire(trafficKey{service: "service", id: "second", run: 2}, limits)
		defer second.release()
		if err := a.bytes(t.Context(), first, true, 64<<10, nil); err != nil {
			t.Fatal(err)
		}
		waiting := make(chan error, 1)
		go func() { waiting <- a.bytes(t.Context(), first, true, 32<<10, nil) }()
		synctest.Wait()
		now := time.Now()
		for _, check := range []struct {
			budget *runBudget
			upload bool
		}{{first, false}, {second, true}} {
			if err := a.bytes(t.Context(), check.budget, check.upload, 32<<10, nil); err != nil || !time.Now().Equal(now) {
				t.Fatal("throttled run blocked eligible work", err)
			}
		}
		first.release()
		if err := <-waiting; !errors.Is(err, net.ErrClosed) {
			t.Fatal(err)
		}
	})
}

func TestProcessByteRateIsSharedAcrossRuns(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		a := trafficFixture(t)
		a.config.ProcessUpload = 64 << 10
		first, _ := a.acquire(trafficKey{service: "service", id: "first", run: 1}, a.config.Default)
		defer first.release()
		second, _ := a.acquire(trafficKey{service: "service", id: "second", run: 2}, a.config.Default)
		defer second.release()
		var workers sync.WaitGroup
		var accepted atomic.Int64
		started := time.Now()
		for i := range 50 {
			budget := []*runBudget{first, second}[i%2]
			workers.Go(func() {
				err := a.bytes(t.Context(), budget, true, 32<<10, nil)
				if err == nil {
					accepted.Add(1)
				} else if err != trafficError("process_bandwidth") {
					t.Error(err)
				}
			})
		}
		workers.Wait()
		elapsed := time.Since(started)
		total := first.run.upload + second.run.upload
		maximum := int64(a.config.ProcessUpload) + int64(float64(a.config.ProcessUpload)*elapsed.Seconds())
		if total != accepted.Load()*(32<<10) || total > maximum || accepted.Load() != 6 || elapsed != maxTrafficWait {
			t.Fatal("runs exceeded the joint process rate or changed its wait bound", total, maximum, accepted.Load(), elapsed)
		}
	})
}

func TestEstablishedMeterDoesNotTakeVisitorOrInventoryMutex(t *testing.T) {
	server, admission := pendingHTTPCopyFixture(t)
	defer admission.close()
	if reason := admission.reserveForVisitor(); reason != "" {
		t.Fatal(reason)
	}
	admission.meterOrdinaryBytes()
	admission.mu.Lock()
	server.traffic.mu.Lock()
	done := make(chan error, 1)
	go func() { done <- admission.beforeWrite(t.Context(), true, 1) }()
	// unlock before reporting failure so cleanup can still join the caller.
	timer := time.NewTimer(time.Second)
	defer timer.Stop()
	select {
	case err := <-done:
		server.traffic.mu.Unlock()
		admission.mu.Unlock()
		if err != nil {
			t.Fatal(err)
		}
	case <-timer.C:
		server.traffic.mu.Unlock()
		admission.mu.Unlock()
		<-done
		t.Fatal("ordinary byte reservation took an admission mutex")
	}
}

func TestAdmissionCloseWakesPendingAndOrdinaryByteWaits(t *testing.T) {
	for _, ordinary := range []bool{false, true} {
		t.Run(map[bool]string{false: "pending", true: "ordinary"}[ordinary], func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				server, admission := pendingHTTPCopyFixture(t)
				if ordinary {
					if reason := admission.reserveForVisitor(); reason != "" {
						t.Fatal(reason)
					}
					admission.meterOrdinaryBytes()
				}
				server.traffic.config.ProcessUpload = 64 << 10
				server.traffic.uploads = tokenBucket{last: time.Now()}
				now := time.Now()
				done := make(chan error, 1)
				go func() { done <- admission.beforeWrite(t.Context(), true, 32<<10) }()
				synctest.Wait()
				admission.close()
				if err := <-done; !errors.Is(err, net.ErrClosed) || !time.Now().Equal(now) {
					t.Fatal("closure left a bandwidth waiter asleep", err)
				}
				if err := admission.beforeWrite(t.Context(), true, 1); !errors.Is(err, net.ErrClosed) {
					t.Fatal("closed admission resumed metering", err)
				}
			})
		})
	}
}
