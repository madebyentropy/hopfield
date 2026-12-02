package state

import (
	"context"
	"encoding/json"
	"slices"
	"strings"

	"github.com/jackc/pgx/v5"
)

// tuple encoding keeps caller-controlled separators from aliasing another key.
// these guards protect missing rows too; a unique constraint alone cannot make
// an earlier source or idempotency lookup see a concurrently committed owner.
func lockCommonOperation(ctx context.Context, tx pgx.Tx, kind string, parts ...string) error {
	key, err := json.Marshal(parts)
	if err != nil {
		return err
	}
	_, err = tx.Exec(ctx, `SELECT pg_advisory_xact_lock(hashtextextended($1,0))`, "tnl:"+kind+":"+string(key))
	return err
}

// apply and realization share the project/source invariant, including when no
// applied project or local binding exists yet. take this before reading either.
func lockProjectSource(ctx context.Context, tx pgx.Tx, team, project string) error {
	return lockCommonOperation(ctx, tx, "project-source", team, project)
}

// deployment edits lock only the publications they can change, in service-id
// order before closures, credentials, and final publication clocks.
func lockDeploymentPublications(ctx context.Context, tx pgx.Tx, deployment string, names []string) error {
	_, err := tx.Exec(ctx, `SELECT service.id FROM control.services service
	    WHERE service.id IN (
	      SELECT service_id FROM control.applied_project_services WHERE deployment_id=$1
	        AND ($2::text[] IS NULL OR service=ANY($2::text[]))
	      UNION SELECT service_id FROM control.publisher_namespace_allocations WHERE deployment_id=$1 AND $2::text[] IS NULL)
	    ORDER BY service.id COLLATE "C" FOR UPDATE OF service`, deployment, names)
	return err
}

// use migration 7's root-first hierarchy: siblings share ancestors, while the
// exact requested name excludes both ancestors and descendants. never acquire a
// descendant first and then upgrade an ancestor in the same claim operation.
// domain and nameserver writers already participate in this same fence.
func lockServiceClaimNames(ctx context.Context, tx pgx.Tx, names ...string) error {
	names = slices.Clone(names)
	slices.SortFunc(names, func(a, b string) int {
		if depth := strings.Count(a, ".") - strings.Count(b, "."); depth != 0 {
			return depth
		}
		return strings.Compare(a, b)
	})
	for i, name := range names {
		if name == "" || i > 0 && name == names[i-1] {
			continue
		}
		if _, err := tx.Exec(ctx, `SELECT control.lock_dns_claim_name($1,true)`, name); err != nil {
			return err
		}
	}
	return nil
}
