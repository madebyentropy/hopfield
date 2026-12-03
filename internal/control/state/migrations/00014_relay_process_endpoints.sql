-- +goose Up
SET LOCAL lock_timeout = '5s';

-- publisher entry remains a service address. connectors dial the process that
-- actually holds the publisher connection; older registrations retain their
-- service address until a process advertises its own endpoint.
-- keep relay_leases' row shape unchanged for serving pools opened before this
-- migration. an endpoint is current only with its exact process run.
CREATE TABLE control.relay_process_endpoints (
    relay_id text PRIMARY KEY REFERENCES control.relay_leases(relay_id) ON DELETE CASCADE,
    relay_run_id text NOT NULL,
    connector_address text NOT NULL CHECK (length(connector_address) BETWEEN 1 AND 256),
    connector_tls_server_name text NOT NULL CHECK (length(connector_tls_server_name) BETWEEN 1 AND 253)
);

CREATE TABLE control.relay_wildcard_certificates (
    relay_service_id text PRIMARY KEY REFERENCES control.relay_services(relay_service_id) ON DELETE CASCADE,
    certificate_serial text NOT NULL
);

ALTER TABLE control.relay_certificate_orders DROP CONSTRAINT relay_certificate_orders_state_check;
ALTER TABLE control.relay_certificate_orders ADD CONSTRAINT relay_certificate_orders_state_check CHECK (state IN (
    'pending', 'authorizing', 'presenting', 'presented', 'validating', 'authorization_cleaning',
    'ready_to_finalize', 'finalizing', 'cleaning', 'failed_cleaning', 'complete', 'failed'
));

-- carry forward only the runtime grants needed to register and read endpoints.
-- +goose StatementBegin
DO $$
DECLARE writer record;
BEGIN
    FOR writer IN SELECT DISTINCT acl.grantee FROM pg_class relation,
        LATERAL aclexplode(relation.relacl) acl
        WHERE relation.oid='control.relay_leases'::regclass
          AND acl.privilege_type='UPDATE' AND acl.grantee<>relation.relowner
    LOOP
        EXECUTE format('GRANT SELECT,INSERT,UPDATE ON control.relay_process_endpoints TO %s',
            CASE WHEN writer.grantee=0 THEN 'PUBLIC' ELSE quote_ident(pg_get_userbyid(writer.grantee)) END);
        EXECUTE format('GRANT SELECT,INSERT,UPDATE ON control.relay_wildcard_certificates TO %s',
            CASE WHEN writer.grantee=0 THEN 'PUBLIC' ELSE quote_ident(pg_get_userbyid(writer.grantee)) END);
    END LOOP;
END;
$$;
-- +goose StatementEnd
