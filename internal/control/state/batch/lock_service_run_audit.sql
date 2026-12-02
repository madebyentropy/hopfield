-- name: LockServiceRunForAudit :exec
-- share authority with policy reads, but serialize report inserts for this run.
-- the materialized dependency takes authority before the audit-only write key.
WITH authority AS MATERIALIZED (
    SELECT pg_advisory_xact_lock_shared(hashtextextended('tnl:service-run:' || $1::text,0))
)
SELECT pg_advisory_xact_lock(hashtextextended('tnl:service-run-audit:' || $1::text,0))
FROM authority
