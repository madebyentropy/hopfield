package app

import (
	clientstate "github.com/madebyentropy/tnl/internal/client/state"
	"github.com/madebyentropy/tnl/internal/observability/inspection"
)

// SummaryObservation records body-free summaries using the saved inspection shape.
func SummaryObservation(recorder *clientstate.InspectionRecorder) inspection.Observer {
	if recorder == nil {
		return nil
	}
	return func(summary inspection.Summary) {
		recorder.Observe(clientstate.InspectionRecordFromSummary(summary))
	}
}
