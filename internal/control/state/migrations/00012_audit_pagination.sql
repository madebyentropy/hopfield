-- +goose Up
SET LOCAL lock_timeout = '2s';

-- audit cursors are insertion bookmarks, not a committed-stream checkpoint.
-- keep existing cursor values and the identity sequence; independent services
-- no longer coordinate audit publication or rewrite every inserted event.
DROP TRIGGER queue_service_audit_cursor ON control.service_audit_events;

-- +goose StatementBegin
CREATE OR REPLACE FUNCTION control.publish_pending_changes() RETURNS trigger
LANGUAGE plpgsql SECURITY DEFINER SET search_path=pg_catalog AS $$
DECLARE change record;
BEGIN
    IF NEW.transaction_id<>pg_current_xact_id() THEN
        RAISE EXCEPTION 'change publication transaction does not match';
    END IF;
    IF NOT EXISTS(SELECT 1 FROM control.pending_change_publications WHERE transaction_id=NEW.transaction_id)
        OR EXISTS(SELECT 1 FROM control.pending_change_publications
            WHERE transaction_id=NEW.transaction_id AND kind='publishing' AND scope=ARRAY[]::text[]) THEN
        RETURN NULL;
    END IF;
    -- watch and routing invalidations still publish in their original order.
    PERFORM control.queue_change_publication('publishing',ARRAY[]::text[]);
    FOR change IN SELECT scope FROM control.pending_change_publications
        WHERE transaction_id=NEW.transaction_id AND kind='registered_key' ORDER BY scope COLLATE "C" LOOP
        INSERT INTO control.registered_key_watch_versions AS v(team_id,project_key,service_id,revision)
        VALUES(change.scope[1],change.scope[2],change.scope[3],1)
        ON CONFLICT ON CONSTRAINT registered_key_watch_versions_pkey DO UPDATE SET revision=v.revision+1;
    END LOOP;
    FOR change IN SELECT scope FROM control.pending_change_publications
        WHERE transaction_id=NEW.transaction_id AND kind='read_dependency'
        ORDER BY scope[1] COLLATE "C",scope[2]::integer LOOP
        INSERT INTO control.read_dependency_versions AS v(topic,bucket)
        VALUES(change.scope[1],change.scope[2]::integer)
        ON CONFLICT(topic,bucket) DO UPDATE SET revision=v.revision+1;
    END LOOP;
    DELETE FROM control.pending_change_publications WHERE transaction_id=NEW.transaction_id;
    RETURN NULL;
END;
$$;
-- +goose StatementEnd
