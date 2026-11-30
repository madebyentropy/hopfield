-- name: LockBrowserCredentialForMutation :exec
SELECT pg_advisory_xact_lock(hashtextextended('tnl:browser-credential:' || encode($1::bytea,'hex'),0))
