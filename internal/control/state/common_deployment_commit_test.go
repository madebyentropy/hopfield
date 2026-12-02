package state

import (
	"context"
	"crypto/sha256"
	"errors"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
)

type deploymentCommitRow func(...any) error

func (row deploymentCommitRow) Scan(values ...any) error { return row(values...) }

type deploymentCommitTransaction struct {
	pgx.Tx
	events []string
}

func (tx *deploymentCommitTransaction) Exec(_ context.Context, query string, _ ...any) (pgconn.CommandTag, error) {
	if query != "SET CONSTRAINTS ALL IMMEDIATE" {
		return pgconn.CommandTag{}, errors.New("unexpected write during final deployment check")
	}
	tx.events = append(tx.events, "deferred")
	return pgconn.CommandTag{}, nil
}

func (tx *deploymentCommitTransaction) QueryRow(_ context.Context, query string, _ ...any) pgx.Row {
	return deploymentCommitRow(func(values ...any) error {
		if !strings.Contains(query, "SELECT m.id,m.role") || !strings.Contains(query, "FOR SHARE OF t,m") {
			return errors.New("signed final check lost its membership context or consumed the assertion again")
		}
		tx.events = append(tx.events, "membership")
		*values[0].(*string), *values[1].(*string) = "membership", "owner"
		*values[2].(*bool), *values[3].(*bool), *values[4].(*bool) = false, false, true
		return nil
	})
}

func (tx *deploymentCommitTransaction) Commit(context.Context) error {
	tx.events = append(tx.events, "commit")
	return nil
}

func TestCommonDeploymentCommitRechecksSignedProofAfterDeferredWait(t *testing.T) {
	now := time.Now()
	proof := OIDCIdentity{
		Nonce: "deployment-commit", AssertionID: "deployment-commit", IssuedAt: now,
		AssertionDigest: sha256.Sum256([]byte("deployment-commit")), AssertionExpiry: now.Add(time.Minute),
	}
	ctx := WithServiceActorProof(t.Context(), proof, proof.Nonce)
	for _, test := range []struct {
		name    string
		elapsed time.Duration
		wantErr error
		events  []string
	}{
		{"current", 0, nil, []string{"deferred", "membership", "commit"}},
		{"expired", 2 * time.Minute, ErrControlAuthentication, []string{"deferred"}},
	} {
		t.Run(test.name, func(t *testing.T) {
			tx := &deploymentCommitTransaction{}
			clock := authorizationClock{entered: now, started: time.Now().Add(-test.elapsed)}
			err := commitDeployment(ctx, tx, DeploymentScope{TeamID: "team", ActorID: "actor"}, clock)
			if !errors.Is(err, test.wantErr) || !reflect.DeepEqual(tx.events, test.events) {
				t.Fatal("final signed deployment check", err, tx.events)
			}
		})
	}
}

func TestCommonDeploymentCommitKeepsOriginalGrantDeadlineAfterDeferredWait(t *testing.T) {
	now := time.Now()
	proof := OIDCIdentity{
		Nonce: "deployment-deadline", AssertionID: "deployment-deadline", IssuedAt: now,
		AssertionDigest: sha256.Sum256([]byte("deployment-deadline")), AssertionExpiry: now.Add(5 * time.Minute),
	}
	ctx := WithServiceActorProof(t.Context(), proof, proof.Nonce)
	tx := &deploymentCommitTransaction{}
	clock := authorizationClock{entered: now, started: time.Now().Add(-2 * time.Minute)}
	err := commitDeployment(ctx, tx, DeploymentScope{TeamID: "team", ActorID: "actor"}, clock, now.Add(time.Minute))
	if !errors.Is(err, ErrDeploymentCredentialUnavailable) ||
		!reflect.DeepEqual(tx.events, []string{"deferred", "membership"}) {
		t.Fatal("deferred wait restarted the original grant deadline", err, tx.events)
	}
}
