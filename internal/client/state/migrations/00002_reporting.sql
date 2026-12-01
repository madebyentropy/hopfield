-- +goose Up
-- old events do not establish the hosted development policy required for delivery.
DELETE FROM telemetry_outbox;
ALTER TABLE telemetry_outbox ADD COLUMN reporting_policy INTEGER NOT NULL DEFAULT 0;
CREATE TABLE telemetry_activity_attempts (
    server_kind TEXT NOT NULL CHECK (server_kind IN ('hosted', 'self_hosted')),
    ci INTEGER NOT NULL CHECK (ci IN (0, 1)),
    day TEXT NOT NULL,
    PRIMARY KEY (server_kind, ci)
) STRICT;
CREATE TABLE telemetry_notices (
    mode TEXT PRIMARY KEY CHECK (mode IN ('minimal', 'usage')),
    version INTEGER NOT NULL
) STRICT;
