-- +goose Up
SET LOCAL lock_timeout = '2s';

-- audit cursors are insertion bookmarks, not a committed-stream checkpoint.
-- keep existing cursor values and the identity sequence; independent services
-- no longer coordinate audit publication or rewrite every inserted event.
-- leave the unused function's identity, owner, and grants intact.
DROP TRIGGER queue_service_audit_cursor ON control.service_audit_events;

-- queue one publication callback per transaction, not one per pending change.
-- both markers use the existing private kind: ['scheduled'] requests a flush,
-- while [] fences recursive invalidation during that flush. neither survives
-- commit or rollback, and previous binaries keep their existing SQL contract.
DROP TRIGGER publish_pending_changes ON control.pending_change_publications;

-- +goose StatementBegin
CREATE FUNCTION control.schedule_change_publication() RETURNS trigger
LANGUAGE plpgsql SECURITY DEFINER SET search_path=pg_catalog AS $$
BEGIN
    -- even a zero-row INSERT fires statement triggers. stop before another
    -- INSERT when the transition contains only markers or no inserted rows.
    IF NOT EXISTS(SELECT 1 FROM queued_changes WHERE kind<>'publishing') THEN
        RETURN NULL;
    END IF;
    INSERT INTO control.pending_change_publications(transaction_id,kind,scope)
    SELECT DISTINCT transaction_id,'publishing',ARRAY['scheduled'] FROM queued_changes
    WHERE kind<>'publishing'
    ON CONFLICT DO NOTHING;
    RETURN NULL;
END;
$$;
-- +goose StatementEnd
REVOKE ALL ON FUNCTION control.schedule_change_publication() FROM PUBLIC;

CREATE TRIGGER schedule_change_publication
AFTER INSERT ON control.pending_change_publications
REFERENCING NEW TABLE AS queued_changes
FOR EACH STATEMENT EXECUTE FUNCTION control.schedule_change_publication();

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

CREATE CONSTRAINT TRIGGER publish_pending_changes
AFTER INSERT ON control.pending_change_publications
DEFERRABLE INITIALLY DEFERRED
FOR EACH ROW WHEN (NEW.kind='publishing' AND NEW.scope=ARRAY['scheduled'])
EXECUTE FUNCTION control.publish_pending_changes();
