-- name: GetDeploymentForService :one
SELECT deployment.* FROM control.deployments deployment
JOIN control.applied_project_services applied ON applied.deployment_id=deployment.id
WHERE applied.service_id=sqlc.arg(service_id) AND deployment.deleted_at IS NULL;
