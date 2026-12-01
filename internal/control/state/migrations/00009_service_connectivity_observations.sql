-- +goose Up
SET LOCAL lock_timeout = '2s';

-- monitoring state is separate from authorization and the first-public-byte
-- recovery episodes. previous binaries do not read or write these tables.
CREATE TABLE control.service_connectivity_observations (
    -- no foreign key: run deletion must not erase an unreported ended loss or
    -- make monitoring writes acquire publication row locks.
    service_run_id text PRIMARY KEY CHECK (service_run_id <> ''),
    ready_connections smallint NOT NULL CHECK (ready_connections BETWEEN 0 AND 2),
    connectivity_lost_at timestamptz,
    redundancy_lost_at timestamptz,
    CHECK (connectivity_lost_at IS NULL OR ready_connections=0),
    CHECK (redundancy_lost_at IS NULL OR ready_connections<2)
);

CREATE TABLE control.service_connectivity_collection (
    singleton boolean PRIMARY KEY CHECK (singleton),
    observed_at timestamptz
);
INSERT INTO control.service_connectivity_collection(singleton) VALUES (true);

-- preserve the existing runtime roles' effective table grants. migrations may
-- run as a separate owner; readiness must not hide a missing runtime grant.
-- +goose StatementBegin
DO $$
DECLARE permission record; recipient text;
BEGIN
    FOR permission IN
        SELECT grantee, privilege_type FROM information_schema.role_table_grants
        WHERE table_schema='control' AND table_name='service_runs'
            AND privilege_type IN ('SELECT','INSERT','UPDATE','DELETE')
    LOOP
        recipient := CASE WHEN permission.grantee='PUBLIC' THEN 'PUBLIC' ELSE quote_ident(permission.grantee) END;
        EXECUTE format('GRANT %s ON control.service_connectivity_observations TO %s',
            permission.privilege_type, recipient);
        IF permission.privilege_type IN ('SELECT','UPDATE') THEN
            EXECUTE format('GRANT %s ON control.service_connectivity_collection TO %s',
                permission.privilege_type, recipient);
        END IF;
    END LOOP;
END;
$$;
-- +goose StatementEnd
