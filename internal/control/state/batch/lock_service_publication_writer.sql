-- name: LockServicePublicationForMutation :exec
SELECT pg_advisory_xact_lock(hashtextextended('tnl:service-publication:' || $1::text,0))
