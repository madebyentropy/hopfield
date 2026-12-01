-- name: LockServiceConnectivityCollection :one
SELECT observed_at FROM control.service_connectivity_collection WHERE singleton FOR UPDATE;

-- name: ServiceConnectivitySnapshot :many
SELECT run.id, run.ready_at,
    (SELECT count(*)::smallint FROM control.service_connection_slots slot
        JOIN control.relay_leases lease ON lease.relay_id=slot.relay_id
            AND lease.relay_run_id=slot.relay_run_id AND lease.relay_lease_revision=slot.relay_lease_revision
            AND lease.relay_service_id=slot.relay_service_id
        WHERE slot.service_run_id=run.id AND slot.state='ready' AND slot.session_open
            AND lease.lease_expires_at>sqlc.arg(observed_at) AND NOT lease.draining) AS ready_connections,
    previous.ready_connections AS previous_ready_connections,
    previous.connectivity_lost_at, previous.redundancy_lost_at
FROM control.service_runs run
LEFT JOIN control.service_connectivity_observations previous ON previous.service_run_id=run.id
WHERE run.closed_at IS NULL AND run.state IN ('starting','ready') AND run.serving_until>sqlc.arg(observed_at)
ORDER BY run.id
LIMIT sqlc.arg(max_runs);

-- name: SaveServiceConnectivityObservations :exec
INSERT INTO control.service_connectivity_observations
    (service_run_id, ready_connections, connectivity_lost_at, redundancy_lost_at)
SELECT unnest(sqlc.arg(run_ids)::text[]), unnest(sqlc.arg(ready_counts)::smallint[]),
    unnest(sqlc.arg(connectivity_losses)::timestamptz[]), unnest(sqlc.arg(redundancy_losses)::timestamptz[])
ON CONFLICT (service_run_id) DO UPDATE SET
    ready_connections=excluded.ready_connections,
    connectivity_lost_at=excluded.connectivity_lost_at,
    redundancy_lost_at=excluded.redundancy_lost_at
WHERE (control.service_connectivity_observations.ready_connections,
       control.service_connectivity_observations.connectivity_lost_at,
       control.service_connectivity_observations.redundancy_lost_at)
    IS DISTINCT FROM (excluded.ready_connections, excluded.connectivity_lost_at, excluded.redundancy_lost_at);

-- name: RetireServiceConnectivityObservations :many
DELETE FROM control.service_connectivity_observations previous
WHERE NOT EXISTS (SELECT 1 FROM control.service_runs run WHERE run.id=previous.service_run_id
    AND run.closed_at IS NULL AND run.state IN ('starting','ready') AND run.serving_until>sqlc.arg(observed_at))
RETURNING connectivity_lost_at, redundancy_lost_at;

-- name: CompleteServiceConnectivityCollection :exec
UPDATE control.service_connectivity_collection SET observed_at=sqlc.arg(observed_at) WHERE singleton;
