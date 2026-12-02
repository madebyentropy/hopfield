package state

import (
	"errors"
	"testing"
	"time"

	"github.com/madebyentropy/tnl/internal/observability/serviceaudit"
)

func TestServiceAuditReportBatchBoundsBeforeStorage(t *testing.T) {
	event := serviceaudit.Event{}
	for _, tc := range []struct {
		reports  [][]serviceaudit.Event
		receipts []time.Time
	}{
		{},
		{reports: [][]serviceaudit.Event{{event}}},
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
