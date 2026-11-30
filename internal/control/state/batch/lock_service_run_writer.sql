-- name: LockServiceRunForAudit :exec
SELECT pg_advisory_xact_lock(hashtextextended('tnl:service-run:' || $1::text,0))
