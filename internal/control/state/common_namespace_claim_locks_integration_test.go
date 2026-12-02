package state

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/madebyentropy/tnl/internal/control/state/controlstatedb"
)

func TestIntegrationCommonNamespaceOverlapsExcludeWithoutSiblingQueue(t *testing.T) {
	for _, held := range []string{"parent", "child"} {
		for _, commit := range []bool{false, true} {
			name := held + "/rollback"
			if commit {
				name = held + "/commit"
			}
			t.Run(name, func(t *testing.T) {
				sibling := newServicePublicationFixture(t)
				d, now := sibling.database, sibling.now
				ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
				defer cancel()
				var membership, domain, suffix string
				if err := d.pool.QueryRow(ctx, `SELECT membership.id,domain.id,domain.canonical_domain
				    FROM control.team_memberships membership JOIN control.domains domain ON domain.id=$3
				    WHERE membership.team_id=$1 AND membership.identity_id=$2`, sibling.service.TeamID, sibling.actor(t), sibling.service.DomainID).
					Scan(&membership, &domain, &suffix); err != nil {
					t.Fatal(err)
				}
				first, second := "parent.claims."+suffix, "child.parent.claims."+suffix
				if held == "child" {
					first, second = second, first
				}
				owner := func(key string) serviceSourceOwner {
					return serviceSourceOwner{scope: NamespaceScopeMember, membership: membership, key: key}
				}
				gate, err := d.pool.Begin(ctx)
				if err != nil {
					t.Fatal(err)
				}
				defer rollbackTestTransaction(t, gate)
				if _, err := controlstatedb.New(gate).LockLocalTeamForSession(ctx, sibling.service.TeamID); err != nil {
					t.Fatal(err)
				}
				if err := claimServiceSourceHostname(ctx, gate, first, domain, owner("held"), now); err != nil {
					t.Fatal(err)
				}
				workers := newIntegrationWorkers(t, cancel)
				defer workers.stop()
				done := make(chan error, 1)
				workers.Go(func() {
					tx, err := d.pool.Begin(ctx)
					if err == nil {
						defer rollbackTestTransaction(t, tx)
						_, err = controlstatedb.New(tx).LockLocalTeamForSession(ctx, sibling.service.TeamID)
						if err == nil {
							err = claimServiceSourceHostname(ctx, tx, second, domain, owner("contender"), now)
						}
						if err == nil {
							err = tx.Commit(ctx)
						}
					}
					done <- err
				})
				waitForPostgresBlock(t, ctx, d, int32(gate.Conn().PgConn().PID()), done)
				assertCommonOperationSiblingRenewal(t, ctx, sibling)
				unrelated, err := d.pool.Begin(ctx)
				if err != nil {
					t.Fatal(err)
				}
				defer rollbackTestTransaction(t, unrelated)
				if err := claimServiceSourceHostname(ctx, unrelated, "sibling.claims."+suffix, domain, owner("independent"), now); err != nil {
					t.Fatal("disjoint names shared an exclusive suffix", err)
				}
				if err := unrelated.Commit(ctx); err != nil {
					t.Fatal(err)
				}
				if commit {
					err = gate.Commit(ctx)
				} else {
					err = gate.Rollback(ctx)
				}
				if err != nil {
					t.Fatal(err)
				}
				err = awaitIntegrationResult(t, ctx, done)
				if commit && !errors.Is(err, ErrServiceConflict) || !commit && err != nil {
					t.Fatal("overlap did not recheck the waited-for claim", err)
				}
			})
		}
	}
}

func TestIntegrationCommonNamespacePreviousAliasWriterJoinsHierarchy(t *testing.T) {
	for _, previous := range []string{"holder", "waiter"} {
		t.Run(previous, func(t *testing.T) {
			sibling := newServicePublicationFixture(t)
			d, now := sibling.database, sibling.now
			ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
			defer cancel()
			var membership, domain, suffix string
			if err := d.pool.QueryRow(ctx, `SELECT membership.id,domain.id,domain.canonical_domain
			    FROM control.team_memberships membership JOIN control.domains domain ON domain.id=$3
			    WHERE membership.team_id=$1 AND membership.identity_id=$2`, sibling.service.TeamID, sibling.actor(t), sibling.service.DomainID).
				Scan(&membership, &domain, &suffix); err != nil {
				t.Fatal(err)
			}
			claim := func(tx pgx.Tx, old bool, hostname, source string) error {
				if !old {
					return claimServiceSourceHostname(ctx, tx, hostname, domain,
						serviceSourceOwner{scope: NamespaceScopeMember, membership: membership, key: source}, now)
				}
				// previous alias writers insert directly under shared team authority.
				// their trigger must fence the name before the endpoint is inserted.
				_, err := tx.Exec(ctx, `INSERT INTO control.service_namespace_claims
				    (namespace,local_source_key,membership_id,domain_id,created_at) VALUES($1,$2,$3,$4,$5)`,
					hostname, source, membership, domain, now)
				return projectConstraintError(err)
			}
			gate, err := d.pool.Begin(ctx)
			if err != nil {
				t.Fatal(err)
			}
			defer rollbackTestTransaction(t, gate)
			if _, err := controlstatedb.New(gate).LockLocalTeamForSession(ctx, sibling.service.TeamID); err != nil {
				t.Fatal(err)
			}
			if err := claim(gate, previous == "holder", "parent.previous."+suffix, "held"); err != nil {
				t.Fatal(err)
			}
			workers := newIntegrationWorkers(t, cancel)
			defer workers.stop()
			done := make(chan error, 1)
			workers.Go(func() {
				tx, err := d.pool.Begin(ctx)
				if err == nil {
					defer rollbackTestTransaction(t, tx)
					_, err = controlstatedb.New(tx).LockLocalTeamForSession(ctx, sibling.service.TeamID)
					if err == nil {
						err = claim(tx, previous == "waiter", "child.parent.previous."+suffix, "contender")
					}
					if err == nil {
						err = tx.Commit(ctx)
					}
				}
				done <- err
			})
			waitForPostgresBlock(t, ctx, d, int32(gate.Conn().PgConn().PID()), done)
			assertCommonOperationSiblingRenewal(t, ctx, sibling)
			if err := gate.Commit(ctx); err != nil {
				t.Fatal(err)
			}
			if err := awaitIntegrationResult(t, ctx, done); !errors.Is(err, ErrServiceConflict) {
				t.Fatal("old/new claims both retained conflicting namespace authority", err)
			}
		})
	}
}
