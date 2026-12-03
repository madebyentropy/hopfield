-- +goose Up
SET LOCAL lock_timeout = '2s';

-- ingress and wildcard proofs use the same canonical address sets.
-- this is a coordinated control upgrade, not a rolling schema transition.
-- +goose StatementBegin
CREATE FUNCTION control.valid_ingress_addresses(addresses inet[], address_family integer)
RETURNS boolean LANGUAGE sql IMMUTABLE SET search_path=pg_catalog AS $$
    SELECT addresses IS NOT NULL
        AND COALESCE(array_ndims(addresses),1)=1 AND COALESCE(array_lower(addresses,1),1)=1
        AND cardinality(addresses)<=16
        AND NOT EXISTS (SELECT 1 FROM unnest(addresses) address
            WHERE address IS NULL OR family(address)<>address_family
                OR masklen(address)<>CASE address_family WHEN 4 THEN 32 ELSE 128 END
                OR address_family=6 AND address <<= '::ffff:0:0/96'::inet)
        AND addresses=ARRAY(SELECT DISTINCT address FROM unnest(addresses) address ORDER BY address);
$$;
-- +goose StatementEnd

ALTER TABLE control.ingress_pools
    ADD COLUMN ipv4_addresses inet[] NOT NULL DEFAULT '{}',
    ADD COLUMN ipv6_addresses inet[] NOT NULL DEFAULT '{}';
UPDATE control.ingress_pools SET
    ipv4_addresses=CASE WHEN ipv4_address IS NULL THEN '{}'::inet[] ELSE ARRAY[ipv4_address] END,
    ipv6_addresses=CASE WHEN ipv6_address IS NULL THEN '{}'::inet[] ELSE ARRAY[ipv6_address] END
WHERE ipv4_address IS NOT NULL OR ipv6_address IS NOT NULL;
ALTER TABLE control.ingress_pools
    DROP COLUMN ipv4_address, DROP COLUMN ipv6_address,
    ADD CONSTRAINT ingress_pool_ipv4_addresses CHECK (control.valid_ingress_addresses(ipv4_addresses,4)),
    ADD CONSTRAINT ingress_pool_ipv6_addresses CHECK (control.valid_ingress_addresses(ipv6_addresses,6)),
    ADD CONSTRAINT ingress_pool_addresses_required CHECK
        (state='disabled' OR cardinality(ipv4_addresses)+cardinality(ipv6_addresses)>0);

DROP TRIGGER invalidate_ingress_wildcard ON control.publisher_alias_wildcards;
ALTER TABLE control.publisher_alias_wildcards
    ADD COLUMN ipv4_addresses inet[] NOT NULL DEFAULT '{}',
    ADD COLUMN ipv6_addresses inet[] NOT NULL DEFAULT '{}';
UPDATE control.publisher_alias_wildcards SET
    ipv4_addresses=CASE WHEN ipv4_address IS NULL THEN '{}'::inet[] ELSE ARRAY[ipv4_address] END,
    ipv6_addresses=CASE WHEN ipv6_address IS NULL THEN '{}'::inet[] ELSE ARRAY[ipv6_address] END
WHERE ipv4_address IS NOT NULL OR ipv6_address IS NOT NULL;
ALTER TABLE control.publisher_alias_wildcards
    DROP COLUMN ipv4_address, DROP COLUMN ipv6_address,
    ADD CONSTRAINT publisher_alias_wildcard_ipv4_addresses CHECK (control.valid_ingress_addresses(ipv4_addresses,4)),
    ADD CONSTRAINT publisher_alias_wildcard_ipv6_addresses CHECK (control.valid_ingress_addresses(ipv6_addresses,6)),
    ADD CONSTRAINT publisher_alias_wildcard_addresses_required CHECK
        (verified_until IS NULL OR zone_id<>'' AND cardinality(ipv4_addresses)+cardinality(ipv6_addresses)>0);
CREATE TRIGGER invalidate_ingress_wildcard AFTER INSERT OR DELETE OR UPDATE OF parent,team_id,domain_id,domain_revision,
    ingress_pool_id,zone_id,ipv4_addresses,ipv6_addresses,shadowed_labels,verified_until ON control.publisher_alias_wildcards
    FOR EACH ROW EXECUTE FUNCTION control.invalidate_read_dependency('ingress','parent');

-- applying ingress addresses also withdraws obsolete wildcard proofs. roles
-- granted pool updates before wildcard storage existed need that operation too.
-- +goose StatementBegin
DO $$
DECLARE writer record;
BEGIN
    FOR writer IN SELECT DISTINCT acl.grantee FROM pg_class relation,
        LATERAL aclexplode(relation.relacl) acl
        WHERE relation.oid='control.ingress_pools'::regclass
          AND acl.privilege_type='UPDATE' AND acl.grantee<>relation.relowner
    LOOP
        EXECUTE format('GRANT SELECT,UPDATE ON control.publisher_alias_wildcards TO %s',
            CASE WHEN writer.grantee=0 THEN 'PUBLIC' ELSE quote_ident(pg_get_userbyid(writer.grantee)) END);
    END LOOP;
END;
$$;
-- +goose StatementEnd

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
            AND pool.ipv4_addresses=proof.ipv4_addresses AND pool.ipv6_addresses=proof.ipv6_addresses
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
