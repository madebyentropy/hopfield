package state

import (
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"errors"
	"net/netip"
	"testing"
	"time"

	"github.com/madebyentropy/tnl/internal/control/state/controlstatedb"
	"github.com/madebyentropy/tnl/internal/naming/opaqueid"
)

// keep the new publisher blocked through every existing visitor operation.
// releasing preparation before the request completes would hide this dependency.
func TestIntegrationPublicVisitorsProgressDuringSiblingPreparation(t *testing.T) {
	f, project := newNativeServiceAdmissionProjectFixture(t)
	d := f.database
	ctx, cancel := context.WithTimeout(t.Context(), 20*time.Second)
	defer cancel()
	if _, err := d.pool.Exec(ctx, `UPDATE control.services SET publisher_pool=true WHERE id=$1`, f.service.ID); err != nil {
		t.Fatal(err)
	}
	f.service.PublisherPool = true
	certificate := newServiceAdmissionCertificate(t, f)
	ingress := registerNativeServiceAdmissionIngress(t, ctx, f, "startup-visitors")
	source := netip.MustParseAddr("192.0.2.30")
	visitor := mustOpaqueID(t, opaqueid.VisitorConnectionPrefix)
	if _, err := d.AdmitPublicServiceVisitor(ctx, ingress.IngressLeaseIdentity, PrimaryIngressPoolID, visitor,
		f.service.Endpoint.Port, source, time.Now()); err != nil {
		t.Fatal(err)
	}
	publisher := serviceReleasePublisher(t, d, project, time.Now())
	gate, err := d.pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer rollbackTestTransaction(t, gate)
	if _, err := controlstatedb.New(gate).LockPublisherIdentity(ctx, publisher.ID); err != nil {
		t.Fatal(err)
	}
	workers := newIntegrationWorkers(t, cancel)
	defer workers.stop()
	prepared := make(chan error, 1)
	workers.Go(func() {
		_, err := d.PrepareServiceRun(ctx, f.service.ID, publisher, "blocked-sibling",
			time.Now(), ServiceRunRequest{Metadata: f.service.ServiceMetadata})
		prepared <- err
	})
	writer := waitForPostgresBlock(t, ctx, d, int32(gate.Conn().PgConn().PID()), prepared)
	assertServiceHTTPAdmissionBlockedQuery(t, ctx, d, writer, "-- name: PrepareServiceRun")
	for _, operation := range []string{"admission", "authorization", "status"} {
		t.Run(operation, func(t *testing.T) {
			call, stop := context.WithTimeout(ctx, 2*time.Second)
			defer stop()
			at := time.Now()
			switch operation {
			case "admission":
				id := mustOpaqueID(t, opaqueid.VisitorConnectionPrefix)
				_, err := d.AdmitPublicServiceVisitor(call, ingress.IngressLeaseIdentity, PrimaryIngressPoolID,
					id, f.service.Endpoint.Port, source, at)
				if err != nil {
					t.Fatal("sibling preparation excluded a new visitor to the existing run", err)
				}
				if err := d.ClosePublicServiceVisitor(call, ingress.IngressLeaseIdentity, id, at); err != nil {
					t.Fatal(err)
				}
			case "authorization":
				validity, err := d.AuthorizeServiceClientCertificate(call, f.service.ID, f.run.RunID, f.run.Token,
					visitor, f.run.RunNumber, source, f.service.Endpoint.Port, certificate, at)
				if err != nil || !validity.Allowed {
					t.Fatal("sibling preparation excluded visitor certificate authorization", err)
				}
			case "status":
				status, err := d.PublicServiceVisitorStatus(call, ingress.IngressLeaseIdentity, visitor, source, at)
				if err != nil || status.State == PublicServiceVisitorDenied {
					t.Fatal("sibling preparation excluded visitor status", status.State, err)
				}
			}
		})
	}
	select {
	case err := <-prepared:
		t.Fatal("preparation escaped the held publisher", err)
	default:
	}
	if err := gate.Commit(ctx); err != nil {
		t.Fatal(err)
	}
	if err := awaitIntegrationResult(t, ctx, prepared); err != nil {
		t.Fatal(err)
	}
	if err := d.ClosePublicServiceVisitor(ctx, ingress.IngressLeaseIdentity, visitor, time.Now()); err != nil {
		t.Error(err)
	}
	for _, id := range []string{publisher.ID, f.publisher.ID} {
		if err := d.RevokePublisherIdentity(ctx, f.service.TeamID, id, f.actor(t), time.Now()); err != nil {
			t.Error(err)
		}
	}
	assertAssignmentTotals(t, d.pool, 0)
}

func TestIntegrationServiceReadersProgressDuringSiblingPreparation(t *testing.T) {
	f, _, _ := newRunAliasServiceFixture(t)
	f.run = f.publish(t, f.service)
	d := f.database
	preview := f.preview(t, "startup-readers", f.service)
	session := browserTestControlSession(t, d, f.project.ActorID, f.now)
	ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
	defer cancel()
	enrollment := publisherEnrollment(t, d, serviceTestAuthority{TeamID: f.service.TeamID, ActingIdentityID: f.project.ActorID},
		PublisherScope{TeamID: f.service.TeamID, Kind: "service", ServiceID: f.service.ID}, time.Now())
	public, _, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	publisher, err := d.RedeemPublisherEnrollment(ctx, enrollment.Key, public, time.Now())
	if err != nil {
		t.Fatal(err)
	}
	gate, err := d.pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer rollbackTestTransaction(t, gate)
	if _, err := controlstatedb.New(gate).LockPublisherIdentity(ctx, publisher.ID); err != nil {
		t.Fatal(err)
	}
	workers := newIntegrationWorkers(t, cancel)
	defer workers.stop()
	prepared := make(chan error, 1)
	workers.Go(func() {
		_, err := d.PrepareServiceRun(ctx, f.service.ID, publisher, "blocked-sibling", time.Now(),
			ServiceRunRequest{Metadata: f.service.ServiceMetadata})
		prepared <- err
	})
	waitForPostgresBlock(t, ctx, d, int32(gate.Conn().PgConn().PID()), prepared)
	for _, operation := range []string{"management", "feedback"} {
		t.Run(operation, func(t *testing.T) {
			call, stop := context.WithTimeout(ctx, 2*time.Second)
			defer stop()
			if operation == "management" {
				proof := managementActorProof(t, d, f.project.ActorID, "startup-management", time.Now())
				call = WithServiceActorProof(call, proof, proof.Nonce)
				if _, err := d.GetService(call, f.service.ID, f.project.ActorID); err != nil {
					t.Fatal("preparation excluded service inspection", err)
				}
			} else {
				call = WithControlPrincipal(call, ControlPrincipal{IdentityID: f.project.ActorID, SessionID: session.SessionID})
				_, err := d.AuthorizeImplementerFeedback(call, f.project.ActorID, f.service.ID, preview.ID, "read", time.Now())
				if err != nil {
					t.Fatal("preparation excluded feedback authorization", err)
				}
			}
		})
	}
	if err := gate.Commit(ctx); err != nil {
		t.Fatal(err)
	}
	if err := awaitIntegrationResult(t, ctx, prepared); err != nil {
		t.Fatal(err)
	}
	if err := d.RevokePublisherIdentity(ctx, f.service.TeamID, publisher.ID, f.project.ActorID, time.Now()); err != nil {
		t.Error(err)
	}
	if err := d.CloseServiceRun(ctx, f.service.ID, f.run.RunID, f.run.Token, time.Now()); err != nil && !errors.Is(err, ErrServiceAccess) {
		t.Error(err)
	}
	assertAssignmentTotals(t, d.pool, 0)
}
