package state

import (
	"context"
	"errors"
	"slices"
	"testing"
	"time"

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
	reports := []PublisherObservationReport{{Context: early}, {Context: sender}}
	combined, stop := publisherReportsContext(t.Context(), reports)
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

func TestPublisherObservationReportsCommitErrorRetainsUncertaintyAndCause(t *testing.T) {
	cause := errors.New("private driver failure")
	err := &PublisherObservationCommitError{cause: cause}
	var commit *PublisherObservationCommitError
	if !errors.Is(err, cause) || !errors.As(err, &commit) || err.Error() != "publisher observation commit failed" {
		t.Fatal("uncertain commit lost its classification, cause, or safe message")
	}
}
