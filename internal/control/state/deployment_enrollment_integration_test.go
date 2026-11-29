package state

import (
	"crypto/ed25519"
	"crypto/rand"
	"errors"
	"reflect"
	"testing"

	"github.com/madebyentropy/tnl/internal/control/state/controlstatedb"
	"github.com/madebyentropy/tnl/internal/observability"
)

func TestIntegrationDeploymentEnrollmentReusesOnlyValidatedBindings(t *testing.T) {
	d, now := newControlStateIntegrationDatabase(t, "enrollment_bindings")
	r, request := deploymentPublisherRequest(t, d, now)
	r.Configuration.Services["cache"] = ProjectServiceConfiguration{Protocol: "tcp", Target: "cache.internal:6379"}
	r.ServiceDeclarations["cache"] = "tcp"
	if _, err := d.ApplyProjectConfiguration(t.Context(), r); err != nil {
		t.Fatal(err)
	}
	request.Services, request.MaxMembers = []string{"db", "web"}, 1
	enrollment, err := d.CreateDeploymentPublisherEnrollment(t.Context(), request)
	if err != nil {
		t.Fatal(err)
	}
	public, _, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	metrics := observability.New("control")
	d.Instrument(metrics)
	member, err := d.RedeemDeploymentPublisherEnrollment(t.Context(), enrollment.Key, public, now)
	if err != nil {
		t.Fatal(err)
	}
	// each binding is listed once and only captured services need a current
	// protocol check. unrelated deployment services must not add grant lookups.
	families := exportedDurationMetrics(t, metrics)
	for operation, count := range map[string]uint64{
		"ListDeploymentPublisherServices": 1, "ListDeploymentPublisherEnrollmentServices": 1,
		"DeploymentPublisherServiceAllowed": 2, "InsertPublisherGrant": 2,
	} {
		assertDurationCount(t, families, "tnl_database_query_duration_seconds", operation, "success", count)
	}
	q := controlstatedb.New(d.pool)
	grants, err := q.ListPublisherGrants(t.Context(), member.PublisherIdentityID)
	if err != nil || len(grants) != 2 {
		t.Fatal("new member did not receive exactly its captured grants", len(grants), err)
	}
	var assignments int
	if err := d.pool.QueryRow(t.Context(), `SELECT count(*) FROM control.deployment_publisher_service_grants WHERE publisher_identity_id=$1`,
		member.PublisherIdentityID).Scan(&assignments); err != nil || assignments != len(grants) {
		t.Fatal("new member assignments did not match its grants", assignments, err)
	}
	for _, grant := range grants {
		var name, service, deployment, protocol string
		if err := d.pool.QueryRow(t.Context(), `SELECT assignment.service,g.service_id,assignment.deployment_id,scope.protocol
			FROM control.deployment_publisher_service_grants assignment
			JOIN control.publisher_grants g ON g.id=assignment.grant_id
			JOIN control.deployment_publisher_enrollment_services scope ON scope.enrollment_id=$2 AND scope.service=assignment.service AND scope.service_id=g.service_id
			WHERE assignment.publisher_identity_id=$1 AND assignment.grant_id=$3`,
			member.PublisherIdentityID, enrollment.ID, grant.ID).Scan(&name, &service, &deployment, &protocol); err != nil {
			t.Fatal(err)
		}
		if service != grant.ServiceID.String || deployment != enrollment.DeploymentID || enrollment.Services[name] != protocol ||
			grant.Kind != "service" || !reflect.DeepEqual(grant.Protocols, []string{protocol}) || grant.ExpiresAt.Valid || grant.RevokedAt.Valid {
			t.Fatal("new member grant lost its exact binding or captured protocol", name)
		}
	}
	// a full enrollment still recovers the original identity and every grant.
	replayed, err := d.RedeemDeploymentPublisherEnrollment(t.Context(), enrollment.Key, public, now)
	if err != nil || replayed != member {
		t.Fatal("full-budget retry changed the original member", err)
	}
	after, err := q.ListPublisherGrants(t.Context(), member.PublisherIdentityID)
	if err != nil || !reflect.DeepEqual(after, grants) {
		t.Fatal("retry replaced or duplicated the original grants", err)
	}
	fresh, _, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := d.RedeemDeploymentPublisherEnrollment(t.Context(), enrollment.Key, fresh, now); !errors.Is(err, ErrDeploymentPublisher) {
		t.Fatal("new member bypassed the captured max_members budget", err)
	}
}
