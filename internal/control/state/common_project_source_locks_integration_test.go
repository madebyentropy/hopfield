package state

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"
)

func TestIntegrationCommonProjectAbsentSourceFencesApplyAndRealization(t *testing.T) {
	for _, first := range []string{"apply", "realize"} {
		t.Run(first, func(t *testing.T) {
			sibling := newServicePublicationFixture(t)
			d, now, actor := sibling.database, sibling.now, sibling.actor(t)
			ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
			defer cancel()
			// pause the first real writer after it has checked an absent project
			// and source. the competing writer uses another source and binding.
			if _, err := d.pool.Exec(ctx, `CREATE FUNCTION control.pause_common_source() RETURNS trigger LANGUAGE plpgsql AS $$
			    BEGIN
			      IF NEW.project_key='contended' AND NEW.source_fingerprint=repeat('a',64) THEN
			        PERFORM pg_advisory_xact_lock(hashtextextended('tnl:test:common-source',0));
			      END IF;
			      RETURN NEW;
			    END $$;
			    CREATE TRIGGER pause_common_applied BEFORE INSERT ON control.applied_projects
			      FOR EACH ROW EXECUTE FUNCTION control.pause_common_source();
			    CREATE TRIGGER pause_common_local BEFORE INSERT ON control.local_project_services
			      FOR EACH ROW EXECUTE FUNCTION control.pause_common_source()`); err != nil {
				t.Fatal(err)
			}
			gate, err := d.pool.Begin(ctx)
			if err != nil {
				t.Fatal(err)
			}
			defer rollbackTestTransaction(t, gate)
			if _, err := gate.Exec(ctx, `SELECT pg_advisory_xact_lock(hashtextextended('tnl:test:common-source',0))`); err != nil {
				t.Fatal(err)
			}
			apply := func(source string) error {
				_, err := d.ApplyProjectConfiguration(ctx, ApplyProjectConfigurationRequest{
					TeamID: sibling.service.TeamID, ActorID: actor, ProjectKey: "contended", Deployment: "local",
					SourceFingerprint: source, ServiceDeclarations: map[string]string{"web": "http"},
					Configuration: ProjectConfiguration{Services: map[string]ProjectServiceConfiguration{"web": {Target: "app"}}}, Now: now,
				})
				return err
			}
			realize := func(source string) error {
				_, err := d.RealizeLocalProjectService(ctx, RealizeLocalProjectServiceRequest{
					TeamID: sibling.service.TeamID, ActorID: actor, ProjectKey: "contended",
					SourceFingerprint: source, Service: "api", WorktreeKey: "different-binding",
					Configuration: ProjectServiceConfiguration{Target: "app"}, Now: now,
				})
				return err
			}
			leading, following := apply, realize
			if first == "realize" {
				leading, following = realize, apply
			}
			workers := newIntegrationWorkers(t, cancel)
			defer workers.stop()
			one, two := make(chan error, 1), make(chan error, 1)
			workers.Go(func() { one <- leading(strings.Repeat("a", 64)) })
			pid := waitForPostgresBlock(t, ctx, d, int32(gate.Conn().PgConn().PID()), one)
			workers.Go(func() { two <- following(strings.Repeat("b", 64)) })
			waitForPostgresBlock(t, ctx, d, pid, two)
			assertCommonOperationSiblingRenewal(t, ctx, sibling)
			if err := gate.Commit(ctx); err != nil {
				t.Fatal(err)
			}
			if err := awaitIntegrationResult(t, ctx, one); err != nil {
				t.Fatal("first source was not saved", err)
			}
			if err := awaitIntegrationResult(t, ctx, two); !errors.Is(err, ErrProjectSourceConflict) {
				t.Fatal("absent source was checked before the competing commit", err)
			}
			var sources int
			if err := d.pool.QueryRow(ctx, `SELECT count(DISTINCT source_fingerprint) FROM (
			    SELECT source_fingerprint FROM control.applied_projects WHERE team_id=$1 AND project_key='contended'
			    UNION ALL SELECT source_fingerprint FROM control.local_project_services WHERE team_id=$1 AND project_key='contended') sources`,
				sibling.service.TeamID).Scan(&sources); err != nil || sources != 1 {
				t.Fatal("project acquired conflicting sources", sources, err)
			}
		})
	}
}
