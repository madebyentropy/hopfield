-- +goose Up
SET LOCAL lock_timeout = '2s';

-- automatic measurements can rank every deployed region, not only a short
-- manually selected list. old inserts and prepared row shapes are unchanged.
ALTER TABLE control.service_runs DROP CONSTRAINT service_runs_preferred_regions_check;
ALTER TABLE control.service_runs ADD CONSTRAINT service_runs_preferred_regions_check
    CHECK (cardinality(preferred_regions)<=512 AND array_position(preferred_regions,NULL) IS NULL);
