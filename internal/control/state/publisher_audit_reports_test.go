package state

import (
	"context"
	"errors"
	"slices"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgconn"
	"github.com/madebyentropy/tnl/internal/naming/opaqueid"
	"github.com/madebyentropy/tnl/internal/observability/serviceaudit"
	"github.com/madebyentropy/tnl/internal/security/credentials"
	"github.com/madebyentropy/tnl/pkg/protocol/tunnelv1"
)

func validPublisherObservationReport(t *testing.T, now time.Time) PublisherObservationReport {
	t.Helper()
	token, _, err := credentials.NewServiceRunToken()
	if err != nil {
		t.Fatal(err)
	}
	service, run := mustOpaqueID(t, opaqueid.ServicePrefix), mustOpaqueID(t, opaqueid.ServiceRunPrefix)
	return PublisherObservationReport{
		Context: t.Context(), ServiceID: service, RunID: run, RunNumber: 1, Token: token.String(), ReceivedAt: now,
		Batch: serviceaudit.Batch{Events: []serviceaudit.Observation{{
			EventID: serviceaudit.NewID(), ServiceID: service, ServiceKind: "service", RunID: run, RunNumber: 1,
			VisitorConnectionID: mustOpaqueID(t, opaqueid.VisitorConnectionPrefix),
			SourceIP:            "192.0.2.1", EventType: "http.decision", Outcome: "allowed", OccurredAt: now,
		}}},
	}
}

func TestPublisherObservationReportsValidateBeforeStorage(t *testing.T) {
	now := time.Now().UTC()
	for name, change := range map[string]func(*PublisherObservationReport){
		"missing context": func(r *PublisherObservationReport) { r.Context = nil },
		"missing receipt": func(r *PublisherObservationReport) { r.ReceivedAt = time.Time{} },
		"future receipt":  func(r *PublisherObservationReport) { r.ReceivedAt = now.Add(time.Second) },
		"missing events":  func(r *PublisherObservationReport) { r.Batch.Events = nil },
		"malformed event": func(r *PublisherObservationReport) { r.Batch.Events[0].EventID = "invalid" },
		"combined event bound": func(r *PublisherObservationReport) {
			r.Batch.Events = slices.Repeat(r.Batch.Events, serviceaudit.MaxBatch/2+1)
		},
		"combined payload bound": func(r *PublisherObservationReport) {
			event := r.Batch.Events[0]
			event.RunID, event.RunNumber, event.EventType = "", 0, "connection.open"
			event.Outcome, event.Reason = "denied", "ip_policy"
			event.RoutingAuthority = make([]byte, tunnelv1.MaxVisitorSourceAuthorityBytes)
			r.Batch.Events = slices.Repeat([]serviceaudit.Observation{event}, serviceaudit.MaxBatch/2)
		},
	} {
		t.Run(name, func(t *testing.T) {
			report := validPublisherObservationReport(t, now)
			change(&report)
			var d Database
			if results, err := d.IngestServiceRunObservationReports(t.Context(), []PublisherObservationReport{report, report}, now); !errors.Is(err, serviceaudit.ErrInvalid) || results != nil {
				t.Fatal("invalid combined report reached storage or returned counts", err)
			}
		})
	}
	for _, reports := range [][]PublisherObservationReport{nil, make([]PublisherObservationReport, serviceaudit.MaxBatch+1)} {
		var d Database
		if _, err := d.IngestServiceRunObservationReports(t.Context(), reports, now); !errors.Is(err, serviceaudit.ErrInvalid) {
			t.Fatal("report count reached storage", err)
		}
	}
	for name, change := range map[string]func(*PublisherObservationReport){
		"token":      func(r *PublisherObservationReport) { r.Token = "private-invalid-token" },
		"run number": func(r *PublisherObservationReport) { r.RunNumber = 0 },
	} {
		t.Run(name, func(t *testing.T) {
			report := validPublisherObservationReport(t, now)
			change(&report)
			var d Database
			if _, err := d.IngestServiceRunObservationReports(t.Context(), []PublisherObservationReport{report}, now); !errors.Is(err, ErrServiceAccess) {
				t.Fatal("invalid sender reached storage", err)
			}
		})
	}
}

func TestPublisherObservationReportsRetainEveryRequestContext(t *testing.T) {
	deadline := time.Now().Add(time.Hour)
	early, stopEarly := context.WithDeadline(t.Context(), deadline)
	defer stopEarly()
	sender, stopSender := context.WithCancelCause(t.Context())
	cause := errors.New("sender stopped")
	combined, stop := publisherReportsContext(t.Context(), []PublisherObservationReport{{Context: early}, {Context: sender}})
	defer stop()
	if got, ok := combined.Deadline(); !ok || !got.Equal(deadline) {
		t.Fatal("combined work replaced the original earliest deadline")
	}
	stopSender(cause)
	<-combined.Done()
	if !errors.Is(context.Cause(combined), cause) {
		t.Fatal("combined work lost a sender's cancellation cause")
	}
	alreadyCanceled, stopCanceled := context.WithCancelCause(t.Context())
	stopCanceled(cause)
	combined, join := publisherReportsContext(t.Context(), []PublisherObservationReport{{Context: alreadyCanceled}})
	defer join()
	if !errors.Is(context.Cause(combined), cause) {
		t.Fatal("an already-canceled sender could enter database admission")
	}
}

func TestPublisherObservationReportsRetryOnlyCleanKnownConflicts(t *testing.T) {
	duplicate := &pgconn.PgError{Code: "23505", TableName: "service_audit_events", ConstraintName: "service_audit_events_id_key"}
	if !retryPublisherAuditDuplicate(t.Context(), duplicate) {
		t.Fatal("known pre-commit conflict cannot be verified")
	}
	for _, err := range []error{
		errors.New("independent failure"), &pgconn.PgError{Code: "23505"},
		errors.Join(duplicate, errors.New("independent failure")),
		&RollbackFailure{OperationErr: duplicate, RollbackErr: errors.New("cleanup")},
		&PublisherObservationCommitError{cause: duplicate},
	} {
		if retryPublisherAuditDuplicate(t.Context(), err) {
			t.Fatal("unsafe retry", err)
		}
	}
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if retryPublisherAuditDuplicate(ctx, duplicate) {
		t.Fatal("canceled request was retried")
	}
	err := &PublisherObservationCommitError{cause: duplicate}
	if !errors.Is(err, duplicate) || err.Error() != "publisher observation commit failed" {
		t.Fatal("uncertain commit lost its cause or safe message")
	}
}

func TestPublisherAuditReportRunsKeepExactTuplesAndLockOrder(t *testing.T) {
	reports := []PublisherObservationReport{
		{ServiceID: "second", RunID: "z", RunNumber: 2},
		{ServiceID: "first", RunID: "a", RunNumber: 1},
		{ServiceID: "second", RunID: "z", RunNumber: 2},
	}
	digests := []credentials.SecretHash{{1}, {2}, {1}}
	runs, err := publisherAuditReportRuns(reports, digests)
	if err != nil || len(runs) != 2 || runs[0].run != "a" || runs[1].run != "z" ||
		runs[0].digest != digests[1] || runs[1].digest != digests[0] {
		t.Fatal("authority grouping lost a tuple or changed lock order", err)
	}
	for _, field := range []string{"service", "number", "digest"} {
		changed, keys := slices.Clone(reports), slices.Clone(digests)
		switch field {
		case "service":
			changed[2].ServiceID = "another"
		case "number":
			changed[2].RunNumber++
		case "digest":
			keys[2][0]++
		}
		if runs, err := publisherAuditReportRuns(changed, keys); !errors.Is(err, ErrServiceAccess) || runs != nil {
			t.Fatal("one report reused a different sender's authority", field, err)
		}
	}
}

func TestServiceAuditReportBatchBoundsBeforeStorage(t *testing.T) {
	event := serviceaudit.Event{}
	for _, tc := range []struct {
		reports  [][]serviceaudit.Event
		receipts []time.Time
	}{
		{}, {reports: [][]serviceaudit.Event{{event}}},
		{reports: [][]serviceaudit.Event{nil}, receipts: []time.Time{{}}},
		{reports: [][]serviceaudit.Event{make([]serviceaudit.Event, serviceaudit.MaxBatch), {event}}, receipts: []time.Time{{}, {}}},
	} {
		if results, err := insertServiceAuditReportBatches(t.Context(), nil, tc.reports, tc.receipts); !errors.Is(err, serviceaudit.ErrInvalid) || results != nil {
			t.Fatal("invalid report batches reached storage or returned counts", results, err)
		}
	}
}

func TestAuditInsertParamsKeepsPerEventReceiptOrder(t *testing.T) {
	now := time.Now().UTC().Truncate(time.Microsecond)
	receipts := []time.Time{now.Add(2 * time.Second), now, now.Add(time.Second)}
	events := []serviceaudit.Event{{ID: "first"}, {ID: "second"}, {ID: "third"}}
	params := auditInsertParams(events, receipts)
	for i, event := range events {
		if params.Ids[i] != event.ID || !params.ReceivedTimes[i].Valid || !params.ReceivedTimes[i].Time.Equal(receipts[i]) {
			t.Fatal("insert replaced report order with receipt-time order", i)
		}
	}
}
