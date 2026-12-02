-- name: LockServiceOwner :one
WITH owner AS MATERIALIZED (
    SELECT team_id, guest_id FROM control.services WHERE id=$1
), team_guard AS MATERIALIZED (
    SELECT owner.team_id,
        pg_advisory_xact_lock_shared(hashtextextended('tnl:local-team:' || owner.team_id, 0))
    FROM owner WHERE owner.team_id IS NOT NULL AND owner.guest_id IS NULL
), team_reader AS MATERIALIZED (
    SELECT team.id FROM control.teams team JOIN team_guard ON team_guard.team_id=team.id
    WHERE team.deleted_at IS NULL
    FOR SHARE OF team
), trial AS MATERIALIZED (
    SELECT trial.id FROM control.guest_trials trial JOIN owner ON owner.guest_id=trial.id
    WHERE owner.team_id IS NULL AND owner.guest_id IS NOT NULL
    FOR UPDATE OF trial
)
SELECT id FROM team_reader
UNION ALL SELECT id FROM trial
