package state

import (
	"context"
	"testing"
	"time"

	"github.com/madebyentropy/tnl/internal/control/state/controlstatedb"
	"github.com/madebyentropy/tnl/internal/naming/tcpport"
	controlv1 "github.com/madebyentropy/tnl/pkg/api/control/public/v1"
)

func TestIntegrationCommonServiceMutationWaitPreservesSiblingRenewal(t *testing.T) {
	for _, operation := range []string{"configure", "suspend", "delete", "grant", "revoke-grant", "http-grant", "revoke-http-grant", "invite", "revoke-invitation"} {
		t.Run(operation, func(t *testing.T) {
			sibling := newServicePublicationFixture(t)
			d, now, actor := sibling.database, sibling.now, sibling.actor(t)
			selected := sibling.sibling(t, "selected", now).service
			var grant ServiceGrant
			var invitation ServiceInvitation
			var httpGrant controlv1.VisitorCredential
			var err error
			if operation == "http-grant" || operation == "revoke-http-grant" {
				if err = d.PrepareVisitorSigningKeys(t.Context(), testVisitorIssuer, now); err != nil {
					t.Fatal(err)
				}
			}
			if operation == "revoke-http-grant" {
				httpGrant, err = d.CreateServiceHTTPGrant(t.Context(), selected.ID, actor,
					controlv1.CreateVisitorCredentialRequest{Kind: "token", ExpiresAt: now.Add(time.Hour)}, now)
			}
			if operation == "revoke-grant" {
				grant, err = d.CreateServiceGrant(t.Context(), selected.ID, actor, "revoked", "team", "", nil, now)
			}
			if operation == "revoke-invitation" {
				invitation, err = d.InviteServiceVisitor(t.Context(), selected.ID, actor, "revoked", "reviewer@example.test", now.Add(time.Hour), now)
			}
			if err != nil {
				t.Fatal(err)
			}
			ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
			defer cancel()
			gate, err := d.pool.Begin(ctx)
			if err != nil {
				t.Fatal(err)
			}
			defer rollbackTestTransaction(t, gate)
			// a real selected-service wait, not an artificial team writer.
			if _, err = controlstatedb.New(gate).LockService(ctx, selected.ID); err != nil {
				t.Fatal(err)
			}
			workers := newIntegrationWorkers(t, cancel)
			defer workers.stop()
			done := make(chan error, 1)
			workers.Go(func() {
				var err error
				switch operation {
				case "configure":
					metadata := selected.ServiceMetadata
					metadata.PublisherPool = true
					_, err = d.ConfigureService(ctx, selected.ID, actor, metadata, nil, ServiceUpdateConditions{}, now)
				case "suspend":
					_, err = d.SetServiceEnabled(ctx, selected.ID, actor, false, now)
				case "delete":
					err = d.DeleteService(ctx, selected.ID, actor, ServiceDeleteConditions{Revision: selected.ServiceRevision}, now)
				case "grant":
					_, err = d.CreateServiceGrant(ctx, selected.ID, actor, "created", "team", "", nil, now)
				case "revoke-grant":
					err = d.RevokeServiceGrant(ctx, selected.ID, actor, grant.ID, now)
				case "http-grant":
					_, err = d.CreateServiceHTTPGrant(ctx, selected.ID, actor,
						controlv1.CreateVisitorCredentialRequest{Kind: "token", ExpiresAt: now.Add(time.Hour)}, now)
				case "revoke-http-grant":
					err = d.RevokeServiceHTTPGrant(ctx, selected.ID, actor, httpGrant.GrantId, now)
				case "invite":
					_, err = d.InviteServiceVisitor(ctx, selected.ID, actor, "created", "reviewer@example.test", now.Add(time.Hour), now)
				case "revoke-invitation":
					err = d.RevokeServiceInvitation(ctx, selected.ID, actor, invitation.ID, now)
				}
				done <- err
			})
			waitForPostgresBlock(t, ctx, d, int32(gate.Conn().PgConn().PID()), done)
			assertCommonOperationSiblingRenewal(t, ctx, sibling)
			if err = gate.Commit(ctx); err != nil {
				t.Fatal(err)
			}
			if err = awaitIntegrationResult(t, ctx, done); err != nil {
				t.Fatal(operation, err)
			}
		})
	}
}

func TestIntegrationCommonServiceCreationRequestWaitPreservesSiblingRenewal(t *testing.T) {
	sibling := newServicePublicationFixture(t)
	d, actor := sibling.database, sibling.actor(t)
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	gate, err := d.pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer rollbackTestTransaction(t, gate)
	if err := lockCommonOperation(ctx, gate, "service-create-request", actor, "contended"); err != nil {
		t.Fatal(err)
	}
	workers := newIntegrationWorkers(t, cancel)
	defer workers.stop()
	done := make(chan error, 1)
	var created ServiceRecord
	workers.Go(func() {
		var err error
		created, err = d.CreateServiceAt(ctx, sibling.service.TeamID, actor, "created", "contended",
			ServicePlacement{}, sibling.now, ServiceMetadata{Protocol: "tcp"}, nil)
		done <- err
	})
	waitForPostgresBlock(t, ctx, d, int32(gate.Conn().PgConn().PID()), done)
	assertCommonOperationSiblingRenewal(t, ctx, sibling)
	if err = gate.Commit(ctx); err != nil {
		t.Fatal(err)
	}
	if err = awaitIntegrationResult(t, ctx, done); err != nil {
		t.Fatal(err)
	}
	recovered, err := d.CreateServiceAt(ctx, sibling.service.TeamID, actor, "created", "contended",
		ServicePlacement{}, sibling.now, ServiceMetadata{Protocol: "tcp"}, nil)
	if err != nil || !recovered.Recovered || recovered.ID != created.ID {
		t.Fatal("request retry lost its exact saved service", recovered, err)
	}
}

func TestIntegrationCommonServiceEndpointReleaseWaitPreservesSiblingRenewal(t *testing.T) {
	sibling := newServicePublicationFixture(t)
	d, actor, now := sibling.database, sibling.actor(t), sibling.now
	if err := d.ConfigureIngressServicePorts(t.Context(), PrimaryIngressPoolID, []tcpport.Range{{First: 25443, Last: 25444}}); err != nil {
		t.Fatal(err)
	}
	configuration := ProjectServiceConfiguration{Protocol: "tcp", Target: "localhost:3000", Public: new(true)}
	service, err := d.CreateServiceAt(t.Context(), sibling.service.TeamID, actor, "port-release", "port-release",
		ServicePlacement{}, now, ServiceMetadata{Protocol: "tcp"}, &configuration)
	if err != nil {
		t.Fatal(err)
	}
	port := service.Endpoint.Port
	configuration.Public = new(false)
	service, err = d.ConfigureService(t.Context(), service.ID, actor, service.ServiceMetadata, &configuration,
		ServiceUpdateConditions{UnconditionalConfiguration: true}, now)
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	gate, err := d.pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer rollbackTestTransaction(t, gate)
	if _, err := gate.Exec(ctx, `SELECT hostname FROM control.service_endpoints WHERE service_id=$1 FOR UPDATE`, service.ID); err != nil {
		t.Fatal(err)
	}
	workers := newIntegrationWorkers(t, cancel)
	defer workers.stop()
	done := make(chan error, 1)
	workers.Go(func() {
		_, err := d.ReleaseServiceEndpoint(ctx, service.ID, actor, service.EndpointRevision, port, now)
		done <- err
	})
	waitForPostgresBlock(t, ctx, d, int32(gate.Conn().PgConn().PID()), done)
	assertCommonOperationSiblingRenewal(t, ctx, sibling)
	if err := gate.Commit(ctx); err != nil {
		t.Fatal(err)
	}
	if err := awaitIntegrationResult(t, ctx, done); err != nil {
		t.Fatal(err)
	}
}

func assertCommonOperationSiblingRenewal(t *testing.T, ctx context.Context, sibling servicePublicationFixture) {
	t.Helper()
	progress, cancel := context.WithTimeout(ctx, 2*time.Second)
	defer cancel()
	renewed, err := sibling.database.HeartbeatServiceRun(progress, sibling.service.ID, sibling.run.RunID,
		sibling.run.Token, sibling.now.Add(time.Second), ServiceRunHealth{Healthy: true, StreamCapacity: 64})
	if err != nil || renewed.RunID != sibling.run.RunID || !renewed.ExpiresAt.After(sibling.run.ExpiresAt) {
		t.Fatal("selected work blocked an unrelated same-team renewal", renewed.RunID, err)
	}
}
