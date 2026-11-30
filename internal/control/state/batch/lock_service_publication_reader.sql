-- name: LockServicePublicationForRead :exec
-- retained for previous-writer diagnostics and compatibility proofs only.
SELECT pg_advisory_xact_lock_shared(hashtextextended('tnl:service-publication:' || $1::text,0))
