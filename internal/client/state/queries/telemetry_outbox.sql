-- name: InsertTelemetryEvent :exec
INSERT INTO telemetry_outbox (event_id, created_at, event_json, telemetry_epoch, reporting_policy)
SELECT sqlc.arg(event_id), sqlc.arg(created_at), sqlc.arg(event_json), sqlc.arg(telemetry_epoch), 1
FROM installation_settings WHERE id = 1 AND telemetry_enabled = 1 AND telemetry_epoch = sqlc.arg(telemetry_epoch);

-- name: DeleteExpiredTelemetryEvents :exec
DELETE FROM telemetry_outbox WHERE created_at < sqlc.arg(before);

-- name: PruneTelemetryEventsToLimit :exec
DELETE FROM telemetry_outbox WHERE event_id NOT IN
    (SELECT event_id FROM telemetry_outbox ORDER BY created_at DESC, event_id DESC LIMIT sqlc.arg(max_events));

-- name: SelectPendingTelemetryEvents :many
SELECT event_id, event_json, telemetry_epoch FROM telemetry_outbox
WHERE reporting_policy = 1 AND telemetry_epoch = (SELECT telemetry_epoch FROM installation_settings WHERE id = 1 AND telemetry_enabled = 1)
ORDER BY created_at, event_id LIMIT sqlc.arg(max_events);

-- name: DeleteAcknowledgedTelemetryEvents :exec
DELETE FROM telemetry_outbox WHERE event_id IN
    (SELECT value FROM json_each(CAST(sqlc.arg(event_ids) AS TEXT)));

-- name: ClearTelemetryEvents :exec
DELETE FROM telemetry_outbox;

-- name: ClaimTelemetryActivity :execrows
INSERT INTO telemetry_activity_attempts (server_kind, ci, day)
SELECT sqlc.arg(server_kind), sqlc.arg(ci), sqlc.arg(day)
FROM installation_settings
WHERE id = 1 AND telemetry_enabled = 1 AND telemetry_epoch = sqlc.arg(epoch)
ON CONFLICT (server_kind, ci) DO UPDATE SET day = excluded.day
WHERE telemetry_activity_attempts.day < excluded.day;

-- name: ClaimTelemetryNotice :execrows
INSERT INTO telemetry_notices (mode, version)
VALUES (sqlc.arg(mode), sqlc.arg(version))
ON CONFLICT (mode) DO UPDATE SET version = excluded.version
WHERE telemetry_notices.version < excluded.version;
