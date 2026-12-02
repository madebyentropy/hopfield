package state

import (
	"bytes"
	"context"
	"crypto/sha256"
	"slices"

	"github.com/madebyentropy/tnl/internal/control/state/controlstatedb"
	"github.com/madebyentropy/tnl/internal/observability"
	"github.com/madebyentropy/tnl/internal/observability/serviceaudit"
)

// an owner key groups bounded reporting work without retaining customer
// identifiers in queue indexes. it never authorizes a report or leaves control.
type ObservationOwner [sha256.Size]byte

// resolve immutable saved ownership without retaining a connection or lock.
// callers reserve bounded memory before this lookup and reauthorize each
// exact sender inside the write transaction. missing services grant no scope.
func (d *Database) ServiceObservationOwners(ctx context.Context, services []string) ([]ObservationOwner, error) {
	if len(services) == 0 || len(services) > serviceaudit.MaxBatch {
		return nil, serviceaudit.ErrInvalid
	}
	for _, service := range services {
		if !serviceaudit.ValidService(service, "service") {
			return nil, serviceaudit.ErrInvalid
		}
	}
	services = slices.Clone(services)
	slices.Sort(services)
	services = slices.Compact(services)
	release, err := d.admitPublication(ctx, observability.ControlAdmissionAudit, "observation-owner", services[0])
	if err != nil {
		return nil, err
	}
	defer release()
	rows, err := controlstatedb.New(d.poolFor(reportingDatabaseWork)).ListServiceAuditOwners(ctx, services)
	if err != nil {
		return nil, err
	}
	if len(rows) != len(services) {
		return nil, ErrServiceAuditAccess
	}
	owners := make([]ObservationOwner, 0, len(rows))
	for _, row := range rows {
		if row.TeamID.Valid == row.GuestID.Valid {
			return nil, ErrServiceAuditAccess
		}
		owners = append(owners, sha256.Sum256([]byte("team\x00"+row.TeamID.String+"\x00guest\x00"+row.GuestID.String)))
	}
	slices.SortFunc(owners, func(a, b ObservationOwner) int {
		return bytes.Compare(a[:], b[:])
	})
	return slices.Compact(owners), nil
}
