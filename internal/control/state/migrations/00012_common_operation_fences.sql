-- +goose Up
SET LOCAL lock_timeout = '2s';

-- previous run preparations share team authority. join the name hierarchy
-- before inserting alias claims, not only when inserting their endpoints.
-- +goose StatementBegin
CREATE FUNCTION control.guard_service_namespace_claim() RETURNS trigger
LANGUAGE plpgsql SET search_path=pg_catalog AS $$
BEGIN
    PERFORM control.lock_dns_claim_name(NEW.namespace,true);
    IF EXISTS(SELECT 1 FROM control.service_namespace_claims claim
        WHERE (claim.namespace=NEW.namespace
            OR right(claim.namespace,length(NEW.namespace)+1)='.'||NEW.namespace
            OR right(NEW.namespace,length(claim.namespace)+1)='.'||claim.namespace)
          AND (claim.deployment_id IS DISTINCT FROM NEW.deployment_id
            OR claim.local_source_key<>NEW.local_source_key
            OR claim.membership_id IS DISTINCT FROM NEW.membership_id
            OR claim.owner_team_id IS DISTINCT FROM NEW.owner_team_id
            OR claim.domain_id<>NEW.domain_id)
          AND NOT control.service_namespace_reusable(claim.namespace,NEW.created_at))
        OR EXISTS(SELECT 1 FROM control.service_endpoints endpoint
          WHERE (endpoint.hostname=NEW.namespace
            OR right(endpoint.hostname,length(NEW.namespace)+1)='.'||NEW.namespace
            OR right(NEW.namespace,length(endpoint.hostname)+1)='.'||endpoint.hostname)
            AND (endpoint.deployment_id IS DISTINCT FROM NEW.deployment_id
              OR endpoint.local_source_key<>NEW.local_source_key OR endpoint.domain_id<>NEW.domain_id)
            AND (endpoint.retired_at IS NULL OR endpoint.reusable_after>NEW.created_at OR endpoint.dns_state<>'removed'))
    THEN
        RAISE EXCEPTION 'service namespace overlaps another retained owner' USING ERRCODE='23505';
    END IF;
    RETURN NEW;
END;
$$;
-- +goose StatementEnd
CREATE TRIGGER guard_service_namespace_claim
BEFORE INSERT OR UPDATE OF namespace,deployment_id,local_source_key,membership_id,owner_team_id,domain_id
ON control.service_namespace_claims
FOR EACH ROW EXECUTE FUNCTION control.guard_service_namespace_claim();

-- read after the advisory wait so older endpoint writers see committed claims
-- even when their INSERT snapshot predates the wait.
-- +goose StatementBegin
CREATE OR REPLACE FUNCTION control.guard_endpoint_nameserver_name() RETURNS trigger
LANGUAGE plpgsql SET search_path=pg_catalog AS $$
BEGIN
    PERFORM control.lock_dns_claim_name(NEW.hostname,true);
    IF EXISTS(SELECT 1 FROM control.operator_nameserver_hostnames WHERE hostname=NEW.hostname) THEN
        RAISE EXCEPTION 'service endpoint conflicts with an operator nameserver' USING ERRCODE='23505';
    END IF;
    IF EXISTS(SELECT 1 FROM control.service_namespace_claims claim
        WHERE (claim.namespace=NEW.hostname
            OR right(claim.namespace,length(NEW.hostname)+1)='.'||NEW.hostname
            OR right(NEW.hostname,length(claim.namespace)+1)='.'||claim.namespace)
          AND (claim.deployment_id IS DISTINCT FROM NEW.deployment_id
            OR claim.local_source_key<>NEW.local_source_key OR claim.domain_id<>NEW.domain_id)
          AND NOT control.service_namespace_reusable(claim.namespace,NEW.created_at))
    THEN
        RAISE EXCEPTION 'service endpoint overlaps another retained namespace owner' USING ERRCODE='23505';
    END IF;
    RETURN NEW;
END;
$$;
-- +goose StatementEnd

-- credential bookkeeping does not change every service's visitor policy.
-- actual source activation, replacement, retirement, and deletion still do.
DROP TRIGGER visitor_policy_company_connection ON control.identity_connections;
CREATE TRIGGER visitor_policy_company_connection_created AFTER INSERT ON control.identity_connections FOR EACH ROW
    WHEN (NEW.state='active' OR NEW.activated_at IS NOT NULL)
    EXECUTE FUNCTION control.visitor_policy_fact_changed('team');
CREATE TRIGGER visitor_policy_company_connection AFTER UPDATE ON control.identity_connections FOR EACH ROW
    WHEN (((OLD.state='active' OR NEW.state='active')
      AND (OLD.team_id,OLD.issuer,OLD.source_id,OLD.state,OLD.revision)
        IS DISTINCT FROM (NEW.team_id,NEW.issuer,NEW.source_id,NEW.state,NEW.revision))
      OR (OLD.activated_at IS NULL) IS DISTINCT FROM (NEW.activated_at IS NULL)
      OR OLD.team_id IS DISTINCT FROM NEW.team_id AND (OLD.activated_at IS NOT NULL OR NEW.activated_at IS NOT NULL))
    EXECUTE FUNCTION control.visitor_policy_fact_changed('team');
CREATE TRIGGER visitor_policy_company_connection_removed AFTER DELETE ON control.identity_connections FOR EACH ROW
    WHEN (OLD.state='active' OR OLD.activated_at IS NOT NULL)
    EXECUTE FUNCTION control.visitor_policy_fact_changed('team');

DROP TRIGGER visitor_policy_company_eligibility ON control.company_eligibility;
-- activated sources leave authority history even when eligibility is negative.
-- a never-activated pending source has neither current authority nor history.
-- replace the existing function to retain its identity and effective grants.
-- +goose StatementBegin
CREATE OR REPLACE FUNCTION control.visitor_policy_fact_changed() RETURNS trigger LANGUAGE plpgsql AS $$
DECLARE facts jsonb; versions jsonb[]; resource record; mode text:=TG_ARGV[0];
BEGIN
    IF TG_OP='INSERT' THEN versions:=ARRAY[to_jsonb(NEW)];
    ELSIF TG_OP='DELETE' THEN versions:=ARRAY[to_jsonb(OLD)];
    ELSE versions:=ARRAY[to_jsonb(OLD),to_jsonb(NEW)]; END IF;
    FOREACH facts IN ARRAY versions LOOP
        IF TG_TABLE_NAME='company_eligibility' AND NOT EXISTS (
            SELECT 1 FROM control.identity_connections c
            WHERE c.id=facts->>'identity_connection_id' AND c.team_id=facts->>'team_id'
              AND (c.state='active' OR c.activated_at IS NOT NULL)) THEN
            CONTINUE;
        END IF;
        CASE mode
        WHEN 'service_resource' THEN PERFORM control.touch_visitor_policy(facts->>'id');
        WHEN 'service' THEN PERFORM control.touch_visitor_policy(facts->>'service_id');
        WHEN 'team' THEN PERFORM control.touch_team_visitor_policies(CASE WHEN TG_TABLE_NAME='teams' THEN facts->>'id' ELSE facts->>'team_id' END);
        WHEN 'person' THEN PERFORM control.touch_person_visitor_policies(CASE WHEN TG_TABLE_NAME='identities' THEN facts->>'id' ELSE facts->>'identity_id' END);
        WHEN 'share' THEN
            FOR resource IN SELECT service_id AS id FROM control.share_services WHERE share_id=facts->>'id' ORDER BY service_id LOOP
                PERFORM control.touch_visitor_policy(resource.id);
            END LOOP;
        WHEN 'preview' THEN
            FOR resource IN SELECT service_id AS id FROM control.preview_services WHERE preview_id=facts->>'id' ORDER BY service_id LOOP
                PERFORM control.touch_visitor_policy(resource.id);
            END LOOP;
        WHEN 'workload' THEN
            FOR resource IN SELECT service_id AS id FROM control.workload_session_services WHERE workload_session_id=facts->>'id' ORDER BY service_id LOOP
                PERFORM control.touch_visitor_policy(resource.id);
            END LOOP;
        WHEN 'browser' THEN
            FOR resource IN SELECT DISTINCT service_id AS id FROM control.service_http_browser_handoffs WHERE session_digest=(facts->>'token_digest')::bytea ORDER BY service_id LOOP
                PERFORM control.touch_visitor_policy(resource.id);
            END LOOP;
        WHEN 'guest' THEN
            FOR resource IN SELECT id FROM control.services WHERE guest_id=facts->>'id' ORDER BY id LOOP
                PERFORM control.touch_visitor_policy(resource.id);
            END LOOP;
        ELSE RAISE EXCEPTION 'unknown visitor policy fact';
        END CASE;
    END LOOP;
    RETURN NULL;
END;
$$;
-- +goose StatementEnd
CREATE TRIGGER visitor_policy_company_eligibility_created AFTER INSERT ON control.company_eligibility FOR EACH ROW
    EXECUTE FUNCTION control.visitor_policy_fact_changed('team');
CREATE TRIGGER visitor_policy_company_eligibility AFTER UPDATE ON control.company_eligibility FOR EACH ROW
    WHEN ((OLD.identity_connection_id,OLD.team_id,OLD.identity_id,OLD.subject,OLD.connection_revision,OLD.eligible)
        IS DISTINCT FROM (NEW.identity_connection_id,NEW.team_id,NEW.identity_id,NEW.subject,NEW.connection_revision,NEW.eligible)
      OR NEW.eligible AND (NEW.valid_until<OLD.valid_until
        OR OLD.valid_until<=clock_timestamp() AND NEW.valid_until>clock_timestamp()))
    EXECUTE FUNCTION control.visitor_policy_fact_changed('team');
CREATE TRIGGER visitor_policy_company_eligibility_removed AFTER DELETE ON control.company_eligibility FOR EACH ROW
    EXECUTE FUNCTION control.visitor_policy_fact_changed('team');

-- adding a valid proof grants only that exact session company access. retain
-- replacement, reductions, and reactivation of an existing context. observe the
-- database clock after waits, not the previous writer's request timestamp.
DROP TRIGGER visitor_policy_company_session ON control.company_session_contexts;
CREATE TRIGGER visitor_policy_company_session AFTER UPDATE ON control.company_session_contexts FOR EACH ROW
    WHEN ((OLD.session_id,OLD.team_id,OLD.identity_connection_id,OLD.connection_revision,OLD.subject)
        IS DISTINCT FROM (NEW.session_id,NEW.team_id,NEW.identity_connection_id,NEW.connection_revision,NEW.subject)
      OR NEW.authenticated_at>OLD.authenticated_at OR NEW.expires_at<OLD.expires_at
      OR OLD.authenticated_at>clock_timestamp() AND NEW.authenticated_at<=clock_timestamp()
      OR OLD.expires_at<=clock_timestamp() AND NEW.expires_at>clock_timestamp())
    EXECUTE FUNCTION control.visitor_policy_fact_changed('team');
CREATE TRIGGER visitor_policy_company_session_removed AFTER DELETE ON control.company_session_contexts
    FOR EACH ROW EXECUTE FUNCTION control.visitor_policy_fact_changed('team');
