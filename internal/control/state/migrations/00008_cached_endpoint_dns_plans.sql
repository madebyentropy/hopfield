-- +goose Up
SET LOCAL lock_timeout = '2s';

-- exact endpoints need no wildcard authority query. plpgsql prepares the
-- wildcard branch only when used, then reuses its plan on that backend.
-- keep the signature, result, invoker permissions, and proof checks unchanged
-- so previous binaries and their prepared statements can continue serving.
-- +goose StatementBegin
CREATE OR REPLACE FUNCTION control.publisher_alias_dns_until(endpoint control.service_endpoints, observed_at timestamptz)
RETURNS timestamptz LANGUAGE plpgsql STABLE AS $$
BEGIN
    IF NOT endpoint.wildcard_dns THEN
        IF endpoint.dns_state='published' OR endpoint.dns_state='unmanaged' AND NOT endpoint.dns_automation THEN
            RETURN 'infinity'::timestamptz;
        END IF;
        RETURN NULL;
    END IF;
    RETURN (
        SELECT proof.verified_until FROM control.publisher_alias_wildcards proof
        JOIN control.services service ON service.id=endpoint.service_id AND service.team_id=proof.team_id
            AND service.certificate_scope=proof.parent AND service.run_alias_parent=proof.parent
        JOIN control.service_runs run ON run.id=endpoint.service_run_id
            AND ('*.'||proof.parent)=ANY(run.certificate_identifiers)
        JOIN control.domains domain ON domain.id=proof.domain_id AND domain.authority_revision=proof.domain_revision
        JOIN control.ingress_pools pool ON pool.id=proof.ingress_pool_id
            AND pool.ipv4_address IS NOT DISTINCT FROM proof.ipv4_address
            AND pool.ipv6_address IS NOT DISTINCT FROM proof.ipv6_address
        WHERE proof.parent=endpoint.publisher_alias_parent AND proof.domain_id=endpoint.domain_id
            AND proof.ingress_pool_id=endpoint.ingress_pool_id AND pool.state IN ('enabled','draining')
            AND proof.verified_until>observed_at AND split_part(endpoint.hostname,'.',1)<>ALL(proof.shadowed_labels)
            AND EXISTS (SELECT 1 FROM control.publisher_alias_wildcard_facts facts
                WHERE facts.service_id=endpoint.service_id
                  AND (facts.parent,facts.team_id,facts.domain_id,facts.domain_revision,facts.ingress_pool_id)=
                    (proof.parent,proof.team_id,proof.domain_id,proof.domain_revision,proof.ingress_pool_id))
            AND EXISTS (
                SELECT 1 FROM control.dns_authorities authority WHERE authority.authority_reference=domain.dns_authority_reference
                    AND authority.provider_zone_id=proof.zone_id)
    );
END;
$$;
-- +goose StatementEnd
