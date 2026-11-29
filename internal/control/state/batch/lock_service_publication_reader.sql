-- name: LockServicePublicationForRead :exec
SELECT pg_advisory_xact_lock_shared(hashtextextended('tnl:service-publication:' || $1::text,0))
