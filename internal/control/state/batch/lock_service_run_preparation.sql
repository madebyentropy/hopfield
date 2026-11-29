-- name: LockServiceForRunPreparation :one
SELECT id FROM control.services WHERE id=$1 AND enabled AND deleted_at IS NULL FOR NO KEY UPDATE
