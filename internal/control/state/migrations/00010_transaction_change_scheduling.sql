-- +goose Up
SET LOCAL lock_timeout = '2s';

-- queue one publication callback per transaction, not one per pending event.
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
DECLARE change record; owner text;
BEGIN
    IF NEW.transaction_id<>pg_current_xact_id() THEN
        RAISE EXCEPTION 'change publication transaction does not match';
    END IF;
    IF NOT EXISTS(SELECT 1 FROM control.pending_change_publications WHERE transaction_id=NEW.transaction_id)
        OR EXISTS(SELECT 1 FROM control.pending_change_publications
            WHERE transaction_id=NEW.transaction_id AND kind='publishing' AND scope=ARRAY[]::text[]) THEN
        RETURN NULL;
    END IF;
    -- keep invalidations raised by an immediate flush inside that flush.
    PERFORM control.queue_change_publication('publishing',ARRAY[]::text[]);
    FOR owner IN SELECT DISTINCT scope[1] COLLATE "C" FROM control.pending_change_publications
        WHERE transaction_id=NEW.transaction_id AND kind='audit' ORDER BY 1 LOOP
        PERFORM pg_advisory_xact_lock(hashtextextended('tnl:service-audit:'||owner,0));
    END LOOP;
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
    -- retain the identity column's DEFAULT update and its explicit owner/insert
    -- order. scheduling batches do not change cursor allocation or pagination.
    FOR change IN SELECT event.id FROM control.pending_change_publications pending
        JOIN control.service_audit_events event ON event.id=pending.scope[2]
        WHERE pending.transaction_id=NEW.transaction_id AND pending.kind='audit'
        ORDER BY pending.scope[1] COLLATE "C",event.cursor LOOP
        UPDATE control.service_audit_events SET cursor=DEFAULT WHERE id=change.id;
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

-- audit inserts already arrive in batches. retain one pending row per event,
-- but enqueue the statement's rows together and schedule its transaction once.
DROP TRIGGER queue_service_audit_cursor ON control.service_audit_events;

-- +goose StatementBegin
CREATE OR REPLACE FUNCTION control.queue_service_audit_cursor() RETURNS trigger
LANGUAGE plpgsql SECURITY DEFINER SET search_path=pg_catalog AS $$
BEGIN
    INSERT INTO control.pending_change_publications(transaction_id,kind,scope)
    SELECT pg_current_xact_id(),'audit',ARRAY[COALESCE(team_id,'guest/'||guest_id),id]
    FROM inserted_audit_events
    ON CONFLICT DO NOTHING;
    RETURN NULL;
END;
$$;
-- +goose StatementEnd

CREATE TRIGGER queue_service_audit_cursor
AFTER INSERT ON control.service_audit_events
REFERENCING NEW TABLE AS inserted_audit_events
FOR EACH STATEMENT EXECUTE FUNCTION control.queue_service_audit_cursor();
