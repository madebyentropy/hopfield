-- name: LockBrowserCredentialForRead :exec
SELECT pg_advisory_xact_lock_shared(hashtextextended('tnl:browser-credential:' || encode($1::bytea,'hex'),0))
