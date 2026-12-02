package state

import (
	"testing"

	"github.com/madebyentropy/tnl/internal/failure"
)

func TestIntegrationDeploymentPublisherRevocationKeepsExactManagementScope(t *testing.T) {
	f := newDeploymentRevocationRunFixture(t, false)
	d, ctx := f.database, t.Context()
	project, err := d.GetDeployment(ctx, f.scope, f.replica.member.DeploymentID)
	if err != nil {
		t.Fatal(err)
	}
	request, private := managementRegistration(t, f.scope, f.now)
	request.AllDeployments, request.DeploymentIDs = false, []string{project.ID}
	credential, err := d.RegisterDeploymentCredential(ctx, request)
	if err != nil {
		t.Fatal(err)
	}
	access := managementAccess(t, d, credential, private, f.now)
	scope := f.scope
	scope.ActorID, scope.AccessToken = "untrusted-actor", access.Token
	enrollment, err := d.CreateDeploymentPublisherEnrollment(ctx, CreateDeploymentPublisherEnrollmentRequest{
		DeploymentScope: f.scope, Selector: project.ID, Services: []string{"db", "web"}, MaxMembers: 1,
		Lifetime: request.Lifetime, IdempotencyKey: "broader", Now: f.now,
	})
	if err != nil {
		t.Fatal(err)
	}
	// enroll through the exact saved project facts; no second apply or grant
	// rewrite is needed to give a sibling a broader immutable approval.
	source := ApplyProjectConfigurationRequest{TeamID: f.scope.TeamID, ProjectKey: f.scope.ProjectKey,
		ActorID: f.scope.ActorID}
	broader := enrollAppliedDeployment(t, d, source, enrollment, f.now)
	before := snapshotDeploymentRevocation(t, ctx, d, f.replica.member.PublisherIdentityID)
	broaderBefore := snapshotDeploymentRevocation(t, ctx, d, broader.member.PublisherIdentityID)
	for _, test := range []struct {
		name, project, selector, publisher string
		want                               error
	}{
		{"wrong deployment", scope.ProjectKey, "staging", f.replica.member.PublisherIdentityID, ErrDeploymentNotFound},
		{"wrong project", "missing", project.ID, f.replica.member.PublisherIdentityID, ErrDeploymentNotFound},
		{"broader approval", scope.ProjectKey, project.ID, broader.member.PublisherIdentityID, ErrDeploymentPublisherNotFound},
		{"not a member", scope.ProjectKey, project.ID, credential.ClientID, ErrDeploymentPublisherNotFound},
	} {
		t.Run(test.name, func(t *testing.T) {
			selected := scope
			selected.ProjectKey = test.project
			if err := d.RevokeDeploymentPublisher(ctx, selected, test.selector, test.publisher, f.now); !failure.Only(err, test.want) {
				t.Fatal("management revocation crossed its exact deployment or service approval", err)
			}
			if snapshotDeploymentRevocation(t, ctx, d, f.replica.member.PublisherIdentityID) != before ||
				snapshotDeploymentRevocation(t, ctx, d, broader.member.PublisherIdentityID) != broaderBefore {
				t.Fatal("unapproved revocation changed target or broader sibling state")
			}
		})
	}
	configuration, err := d.GetProjectConfiguration(ctx, f.scope.TeamID, f.scope.ProjectKey, f.scope.ActorID, "production")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := d.RenameDeployment(ctx, f.scope.TeamID, f.scope.ProjectKey, project.ID,
		"archived", f.scope.ActorID, configuration.Revision, f.now); err != nil {
		t.Fatal(err)
	}
	if _, err := d.CreateDeployment(ctx, CreateDeploymentRequest{
		DeploymentScope: f.scope, Name: "production", IdempotencyKey: "reused-name",
		Targets: map[string]DeploymentTarget{"db": {Address: "replacement.internal:5432"}}, Now: f.now,
	}); !failure.Only(err, ErrServiceConflict) {
		t.Fatal("historical deployment name allowed replacement identity", err)
	}
	historical, err := d.GetDeployment(ctx, scope, "production")
	if err != nil || historical.ID != project.ID {
		t.Fatal("historical selector lost its original approved deployment identity", historical.ID, err)
	}
	if err := d.RevokeDeploymentPublisher(ctx, scope, "production", f.replica.member.PublisherIdentityID,
		f.now); err != nil {
		t.Fatal("historical selector discarded its original exact approval", err)
	}
	if err := d.RevokeDeploymentPublisher(ctx, scope, project.ID, f.replica.member.PublisherIdentityID, f.now); err != nil {
		t.Fatal("renaming discarded exact approved management authority", err)
	}
	if _, err := d.GetDeploymentPublisherAssignments(ctx, broader.lease.AccessToken, f.now); err != nil {
		t.Fatal("narrow revocation discarded the broader sibling's authority", err)
	}
}
