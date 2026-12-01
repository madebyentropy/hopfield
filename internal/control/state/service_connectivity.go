package state

import (
	"context"
	"errors"
	"time"

	"github.com/jackc/pgx/v5/pgtype"
	"github.com/madebyentropy/tnl/internal/control/state/controlstatedb"
	"github.com/madebyentropy/tnl/internal/failure"
	"github.com/madebyentropy/tnl/internal/observability"
)

const maximumConnectivityRuns = 100_000

// RefreshServiceConnectivity samples committed relay connectivity without
// changing authorization, placement or the first-public-byte recovery episodes.
// only collectors lock the monitoring row. export callbacks never query SQL.
func (d *Database) RefreshServiceConnectivity(ctx context.Context, metrics *observability.Metrics, now time.Time) (retErr error) {
	tx, err := d.pool.Begin(ctx)
	if err != nil {
		return err
	}
	defer rollback(ctx, tx, "refresh service connectivity", &retErr)()
	q := controlstatedb.New(tx)
	last, err := q.LockServiceConnectivityCollection(ctx)
	if err != nil {
		return err
	}
	if now.IsZero() || last.Valid && now.Before(last.Time) {
		return failure.Wrap("refresh service connectivity", failure.ServerWorkerFailed, errors.New("connectivity observation clock moved backwards"))
	}
	rows, err := q.ServiceConnectivitySnapshot(ctx, controlstatedb.ServiceConnectivitySnapshotParams{
		ObservedAt: timestamptz(now), MaxRuns: maximumConnectivityRuns + 1,
	})
	if err != nil {
		return err
	}
	if len(rows) > maximumConnectivityRuns {
		return failure.Wrap("refresh service connectivity", failure.ServerDiagnosticsBusy, errors.New("connectivity inventory exceeded the observation limit"))
	}
	snapshot := observability.ServiceConnectivitySnapshot{ObservedAt: now}
	save := controlstatedb.SaveServiceConnectivityObservationsParams{
		RunIds: make([]string, 0, len(rows)), ReadyCounts: make([]int16, 0, len(rows)),
		ConnectivityLosses: make([]pgtype.Timestamptz, 0, len(rows)), RedundancyLosses: make([]pgtype.Timestamptz, 0, len(rows)),
	}
	type recovery struct {
		redundancy bool
		duration   time.Duration
	}
	var recovered []recovery
	for _, row := range rows {
		switch {
		case !row.ReadyAt.Valid:
			snapshot.Starting++
		case row.ReadyConnections == 2:
			snapshot.Redundant++
		case row.ReadyConnections == 1:
			snapshot.Degraded++
		default:
			snapshot.Disconnected++
		}
		connectivity, connectivityRecovered := connectivityLoss(row.ConnectivityLostAt, row.ReadyAt.Valid && row.ReadyConnections == 0, now)
		redundancy, redundancyRecovered := connectivityLoss(row.RedundancyLostAt, row.ReadyAt.Valid && row.ReadyConnections < 2, now)
		if connectivityRecovered {
			recovered = append(recovered, recovery{duration: now.Sub(row.ConnectivityLostAt.Time)})
		}
		if redundancyRecovered {
			recovered = append(recovered, recovery{redundancy: true, duration: now.Sub(row.RedundancyLostAt.Time)})
		}
		if connectivity.Valid {
			snapshot.ConnectivityPending++
			snapshot.OldestConnectivityLoss = earlierConnectivityLoss(snapshot.OldestConnectivityLoss, connectivity.Time)
		}
		if redundancy.Valid {
			snapshot.RedundancyPending++
			snapshot.OldestRedundancyLoss = earlierConnectivityLoss(snapshot.OldestRedundancyLoss, redundancy.Time)
		}
		if !row.PreviousReadyConnections.Valid || row.PreviousReadyConnections.Int16 != row.ReadyConnections ||
			!sameConnectivityLoss(row.ConnectivityLostAt, connectivity) || !sameConnectivityLoss(row.RedundancyLostAt, redundancy) {
			save.RunIds = append(save.RunIds, row.ID)
			save.ReadyCounts = append(save.ReadyCounts, row.ReadyConnections)
			save.ConnectivityLosses = append(save.ConnectivityLosses, connectivity)
			save.RedundancyLosses = append(save.RedundancyLosses, redundancy)
		}
	}
	if len(save.RunIds) != 0 {
		if err := q.SaveServiceConnectivityObservations(ctx, save); err != nil {
			return err
		}
	}
	ended, err := q.RetireServiceConnectivityObservations(ctx, timestamptz(now))
	if err != nil {
		return err
	}
	if err := q.CompleteServiceConnectivityCollection(ctx, timestamptz(now)); err != nil {
		return err
	}
	if err := tx.Commit(ctx); err != nil {
		return err
	}
	metrics.ReplaceServiceConnectivity(snapshot)
	for _, recovery := range recovered {
		metrics.ObserveServiceConnectivityRecovery(recovery.redundancy, recovery.duration)
	}
	for _, row := range ended {
		if row.ConnectivityLostAt.Valid {
			metrics.ObserveServiceConnectivityEnded(false)
		}
		if row.RedundancyLostAt.Valid {
			metrics.ObserveServiceConnectivityEnded(true)
		}
	}
	return nil
}

func sameConnectivityLoss(a, b pgtype.Timestamptz) bool {
	return a.Valid == b.Valid && (!a.Valid || a.Time.Equal(b.Time))
}

func connectivityLoss(previous pgtype.Timestamptz, missing bool, now time.Time) (pgtype.Timestamptz, bool) {
	if missing {
		if previous.Valid {
			return previous, false
		}
		return timestamptz(now), false
	}
	return pgtype.Timestamptz{}, previous.Valid
}

func earlierConnectivityLoss(previous, next time.Time) time.Time {
	if previous.IsZero() || next.Before(previous) {
		return next
	}
	return previous
}
