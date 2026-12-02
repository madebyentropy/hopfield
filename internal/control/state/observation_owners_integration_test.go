package state

import (
	"context"
	"errors"
	"slices"
	"testing"
	"time"

	"github.com/madebyentropy/tnl/internal/observability"
)

func TestIntegrationObservationOwnersUseImmutableSavedScope(t *testing.T) {
	f := newServicePublicationFixture(t)
	sibling := f.sibling(t, "same-owner", f.now)
	other := newRestorationOtherTeamPublication(t, f, "different-owner", f.now)
	one, err := f.database.ServiceObservationOwners(t.Context(), []string{f.service.ID})
	if err != nil || len(one) != 1 {
		t.Fatal("missing saved owner", err)
	}
	same, err := f.database.ServiceObservationOwners(t.Context(), []string{sibling.service.ID, f.service.ID, f.service.ID})
	if err != nil || !slices.Equal(one, same) {
		t.Fatal("duplicate services or shared ownership changed queue scope", err)
	}
	different, err := f.database.ServiceObservationOwners(t.Context(), []string{f.service.ID, other.service.ID})
	if err != nil || len(different) != 2 {
		t.Fatal("unrelated teams collapsed into one reporting owner", err)
	}
}

func TestIntegrationObservationOwnersWaitBeforeConnectionAcquisition(t *testing.T) {
	f := newServicePublicationFixture(t)
	db := f.database
	db.work.admission[reportingDatabaseWork] = newPublicationAdmission(1)
	release, err := db.admitPublication(t.Context(), observability.ControlAdmissionAudit, "blocked", "writer")
	if err != nil {
		t.Fatal(err)
	}
	defer release()
	before := db.poolFor(reportingDatabaseWork).Stat().AcquireCount()
	ctx, cancel := context.WithTimeout(t.Context(), 25*time.Millisecond)
	defer cancel()
	if _, err := db.ServiceObservationOwners(ctx, []string{f.service.ID}); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatal("owner lookup bypassed bounded reporting admission", err)
	}
	if db.poolFor(reportingDatabaseWork).Stat().AcquireCount() != before {
		t.Fatal("waiting owner lookup acquired a database connection")
	}
}
