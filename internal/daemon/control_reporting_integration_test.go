package daemon

import (
	"context"
	"flag"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	controlpublic "github.com/madebyentropy/tnl/internal/control/api/public"
	"github.com/madebyentropy/tnl/internal/control/reporting"
	controlstate "github.com/madebyentropy/tnl/internal/control/state"
	"github.com/madebyentropy/tnl/internal/naming/opaqueid"
	"github.com/madebyentropy/tnl/internal/observability/serviceaudit"
	publisherservice "github.com/madebyentropy/tnl/internal/publisher/service"
	"github.com/madebyentropy/tnl/internal/testutil"
	controlv1 "github.com/madebyentropy/tnl/pkg/api/control/public/v1"
)

var reportingPooler = flag.Bool("tnl-reporting-pooler", false, "use disposable transaction-pooled PostgreSQL for reporting API checks")

func TestIntegrationControlReportingHTTP(t *testing.T) {
	testutil.RequireTestTier(t, testutil.TestTierIntegration)
	f := newServiceRuntimeFixtureTiming(t, false, nil, true)
	service, err := f.identity.routes.CreateService(t.Context(), f.identity.teamID, "reporting", "reporting",
		controlv1.ServiceMetadata{Protocol: controlv1.ServiceProtocolHTTP, PublisherPool: true}, nil)
	if err != nil {
		t.Fatal(err)
	}
	target := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusNoContent) }))
	cleanupIntegrationHTTPServer(t, target, f.owner)
	runs := make([]controlv1.ServiceRunPreparation, 16)
	for i := range runs {
		var prepared controlv1.ServiceRunPreparation
		startPrivateHTTPPublisher(t, f, service, strings.TrimPrefix(target.URL, "http://"), func(cfg *publisherservice.RunConfig) {
			cfg.Prepared = func(run controlv1.ServiceRunPreparation) error { prepared = run; return nil }
		})
		runs[i] = prepared
	}
	// the same saved runs, HTTP decoding, writer limits, connection totals,
	// and 16 independent publishers are used for direct and queued requests.
	// audit history grows between cases: these diagnostic timings are not a
	// matched capacity comparison or a visitor/turnover qualification.
	for _, controls := range []int{1, 2} {
		for _, ordinary := range []bool{false, true} {
			for _, reserved := range []bool{false, true} {
				t.Run(fmt.Sprintf("controls=%d/ordinary=%t/reserved=%t", controls, ordinary, reserved), func(t *testing.T) {
					address := f.databaseURL
					if *reportingPooler {
						address = testutil.PooledPostgresDatabaseURL(t, address)
					}
					u, err := url.Parse(address)
					if err != nil {
						t.Fatal(err)
					}
					params := u.Query()
					params.Set("pool_max_conns", "8")
					u.RawQuery = params.Encode()
					address = u.String()
					databases := make([]*controlstate.Database, controls)
					for i := range databases {
						db, err := (controlstate.PoolConfig{URL: address, DisablePreparedStatements: ordinary,
							PublicationAdmission: controlstate.PublicationAdmissionConfig{Active: 6, Outstanding: 512},
							WorkPools: controlstate.WorkPoolConfig{
								Serving:            controlstate.WorkPoolLimit{Connections: 2, Outstanding: 512},
								Reporting:          controlstate.WorkPoolLimit{Connections: 2, Outstanding: 512},
								Finalization:       controlstate.WorkPoolLimit{Connections: 1, Outstanding: 512},
								ReserveConnections: reserved,
							}}).Open(t.Context(), serviceRuntimeStorageKey, "", f.controlConfig.ManagedURLMode)
						if err != nil {
							t.Fatal(err)
						}
						t.Cleanup(db.Close)
						databases[i] = db
					}
					for _, queued := range []bool{false, true} {
						t.Run(fmt.Sprintf("queued=%t", queued), func(t *testing.T) {
							testControlReportingHTTP(t, f, databases, runs, queued)
						})
					}
				})
			}
		}
	}
}

func testControlReportingHTTP(t *testing.T, f *privateSeparatedFixture, databases []*controlstate.Database, runs []controlv1.ServiceRunPreparation, queued bool) {
	t.Helper()
	type client struct {
		api   *controlv1.ClientWithResponses
		queue *reporting.Queue
	}
	clients := make([]client, len(databases))
	for i, db := range databases {
		stores := controlpublic.DatabaseStores(db)
		if queued {
			q, err := reporting.New(db, reporting.TrialConfig())
			if err != nil {
				t.Fatal(err)
			}
			ctx, cancel := context.WithCancel(t.Context())
			done := make(chan error, 1)
			go func() { done <- q.Run(ctx) }()
			<-q.Started()
			t.Cleanup(func() {
				ctx, stop := context.WithTimeout(context.WithoutCancel(t.Context()), 5*time.Second)
				defer stop()
				if err := q.Close(ctx); err != nil {
					t.Error("drain HTTP reporting fixture", err)
				}
				cancel()
				if err := <-done; err != nil {
					t.Error("join HTTP reporting fixture", err)
				}
			})
			stores.ServiceObservations, clients[i].queue = q, q
		}
		handler, err := controlpublic.NewHandler(controlAPIConfigFrom(f.controlConfig, f.publicHTTP), stores, db, db.Readiness)
		if err != nil {
			t.Fatal(err)
		}
		server := httptest.NewServer(handler)
		t.Cleanup(server.Close)
		clients[i].api, err = controlv1.NewClientWithResponses(server.URL)
		if err != nil {
			t.Fatal(err)
		}
	}
	for _, events := range []int{1, 16, 256} {
		for round := range 2 {
			batches := make([]serviceaudit.Batch, len(runs))
			for i, run := range runs {
				batches[i] = reportingHTTPBatch(t, run, events)
			}
			// persist the exact batch for the fresh/replay pair below.
			var elapsed []time.Duration
			acknowledged := make([]bool, len(runs))
			successes, rejected := 0, 0
			before := reportingAcquisitions(databases)
			for range 2 {
				durations := make([]time.Duration, len(runs))
				errs := make([]error, len(runs))
				overloaded := make([]bool, len(runs))
				start := make(chan struct{})
				var calls sync.WaitGroup
				for i, run := range runs {
					calls.Go(func() {
						<-start
						ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
						defer cancel()
						at := time.Now()
						apiEvents, err := serviceaudit.APIObservations(batches[i])
						if err == nil {
							response, requestErr := clients[i%len(clients)].api.ReportServiceRunObservationsWithResponse(ctx, run.ServiceId, run.ServiceRunId,
								controlv1.ServiceRunObservations{RunNumber: run.RunNumber, Events: apiEvents},
								func(_ context.Context, r *http.Request) error {
									r.Header.Set("Authorization", "Bearer "+run.RunToken)
									return nil
								})
							err = requestErr
							if err == nil {
								if queued && events == 256 && response.StatusCode() == http.StatusServiceUnavailable {
									overloaded[i] = true
									if response.HTTPResponse.Header.Get("Retry-After") != "1" {
										err = fmt.Errorf("report overload lost its retry indication")
									}
								} else if response.JSON200 == nil || response.JSON200.Accepted+response.JSON200.Duplicates != events ||
									!acknowledged[i] && response.JSON200.Accepted != events || acknowledged[i] && response.JSON200.Duplicates != events {
									err = fmt.Errorf("report HTTP status=%d lost committed counts", response.StatusCode())
								} else {
									acknowledged[i] = true
								}
							}
						}
						errs[i], durations[i] = err, time.Since(at)
					})
				}
				close(start)
				calls.Wait()
				elapsed = append(elapsed, durations...)
				for i, err := range errs {
					if err != nil {
						t.Error("HTTP reporting failed at original deadline", err)
					} else if overloaded[i] {
						rejected++
					} else {
						successes++
					}
				}
			}
			slices.Sort(elapsed)
			t.Logf("events_per_report=%d queued=%t round=%d reports=%d acknowledged=%d rejected=%d pool_acquisitions=%d p50=%s p95=%s max=%s",
				events, queued, round, len(elapsed), successes, rejected, reportingAcquisitions(databases)-before,
				elapsed[len(elapsed)/2], elapsed[(len(elapsed)-1)*95/100], elapsed[len(elapsed)-1])
			for i, batch := range batches {
				ids := make([]string, len(batch.Events))
				for i, event := range batch.Events {
					ids[i] = event.EventID
				}
				var count int
				want := 0
				if acknowledged[i] {
					want = len(ids)
				}
				if err := f.inspect.QueryRowContext(t.Context(), `SELECT count(*) FROM control.service_audit_events WHERE id=ANY($1)`, ids).Scan(&count); err != nil || count != want {
					t.Fatal("HTTP acknowledgement or rejection disagreed with durable events", count, want, err)
				}
			}
		}
	}
	for _, c := range clients {
		if c.queue != nil {
			snapshot := c.queue.Snapshot()
			if snapshot.Failed != 0 || snapshot.Canceled != 0 || snapshot.Outstanding != 0 {
				t.Fatal("reporting matrix lost an outcome", snapshot)
			}
			t.Logf("reporting_snapshot=%+v", snapshot)
			t.Logf("admission_diagnosis=%+v", c.queue.AdmissionDiagnosis())
		}
	}
}

func reportingAcquisitions(databases []*controlstate.Database) int64 {
	var count int64
	for _, db := range databases {
		for _, pool := range db.WorkPoolStats() {
			count += pool.AcquireCount()
		}
	}
	return count
}

func reportingHTTPBatch(t *testing.T, run controlv1.ServiceRunPreparation, events int) serviceaudit.Batch {
	t.Helper()
	now := time.Now().UTC().Truncate(time.Microsecond)
	visitor, err := opaqueid.New(opaqueid.VisitorConnectionPrefix)
	if err != nil {
		t.Fatal(err)
	}
	batch := serviceaudit.Batch{Events: make([]serviceaudit.Observation, events)}
	for i := range batch.Events {
		batch.Events[i] = serviceaudit.Observation{EventID: serviceaudit.NewID(), ServiceKind: "service",
			ServiceID: run.ServiceId, RunID: run.ServiceRunId, RunNumber: run.RunNumber,
			VisitorConnectionID: visitor, SourceIP: "192.0.2.10", EventType: "http.decision", Outcome: "allowed", OccurredAt: now}
	}
	return batch
}
