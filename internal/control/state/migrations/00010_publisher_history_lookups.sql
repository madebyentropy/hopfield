-- +goose NO TRANSACTION
-- +goose Up
SET lock_timeout = '2s';

-- concurrent builds keep old writes serving. a failed build can leave an
-- invalid index without recording this migration; retry rebuilds only these
-- two new non-unique indexes, including a valid first index after partial work.
DROP INDEX CONCURRENTLY IF EXISTS control.publisher_identity_keys_public_key_lookup;
CREATE INDEX CONCURRENTLY publisher_identity_keys_public_key_lookup
    ON control.publisher_identity_keys(public_key);

DROP INDEX CONCURRENTLY IF EXISTS control.deployment_publisher_members_enrollment_lookup;
CREATE INDEX CONCURRENTLY deployment_publisher_members_enrollment_lookup
    ON control.deployment_publisher_members(enrollment_id);

RESET lock_timeout;
