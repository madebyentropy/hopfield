package state

import (
	"context"
	"crypto/sha256"
	"encoding/base64"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/madebyentropy/tnl/internal/control/state/controlstatedb"
)

type teamActorKey struct{}
type teamActorAuthorization struct {
	actor          string
	team           string
	sourceRequired bool
}

// TeamActorNonce separates team management from service sharing.
func TeamActorNonce(method, target string, body []byte) string {
	digest := sha256.Sum256(body)
	bound := sha256.Sum256([]byte("tnl.team.actor.v1\n" + method + "\n" + target + "\n" + base64.RawURLEncoding.EncodeToString(digest[:])))
	return base64.RawURLEncoding.EncodeToString(bound[:])
}

// WithTeamActorProof accepts only a verified, operation-bound website assertion.
// the shared human-proof machinery does not create a control principal.
func WithTeamActorProof(ctx context.Context, identity OIDCIdentity, nonce string) context.Context {
	return context.WithValue(WithServiceActorProof(ctx, identity, nonce), teamActorKey{}, &teamActorAuthorization{})
}

func isTeamActor(ctx context.Context) bool {
	_, signed := ctx.Value(teamActorKey{}).(*teamActorAuthorization)
	return signed
}

func authorizeTeamActor(ctx context.Context, q *controlstatedb.Queries, actor, team string) error {
	identity, err := consumeServiceActor(ctx, q, actor, time.Now())
	if err != nil {
		return err
	}
	if err = serviceActorRecipientSource(ctx, q, team, actor, identity, time.Now()); err != nil {
		return err
	}
	allowed, err := q.CompanySubjectSessionAuthorized(ctx, controlstatedb.CompanySubjectSessionAuthorizedParams{
		TeamID: team, IdentityID: actor, SessionID: "", Now: timestamptz(time.Now()),
	})
	if err != nil {
		return err
	}
	authorization := ctx.Value(teamActorKey{}).(*teamActorAuthorization)
	authorization.actor, authorization.team, authorization.sourceRequired = actor, team, !allowed
	return nil
}

// commitTeamOperation repeats deadlines after all operation waits. the team lock
// protects role/source changes; the source proof can still expire while waiting.
func commitTeamOperation(ctx context.Context, tx pgx.Tx) error {
	if isTeamActor(ctx) {
		proof, _ := serviceActor(ctx)
		now := time.Now()
		if err := validateServiceActorProof(proof, now); err != nil {
			return err
		}
		authorization := ctx.Value(teamActorKey{}).(*teamActorAuthorization)
		if authorization.sourceRequired {
			valid := false
			for _, c := range proof.identity.TeamContexts {
				if c.TeamID != authorization.team {
					continue
				}
				ok, err := verifiedCompanyProof(ctx, controlstatedb.New(tx), authorization.actor, proof.identity.Issuer, c, now)
				if err != nil {
					return err
				}
				valid = valid || ok
			}
			if !valid {
				return ErrServiceSourceSignInRequired
			}
		}
	}
	return tx.Commit(ctx)
}
