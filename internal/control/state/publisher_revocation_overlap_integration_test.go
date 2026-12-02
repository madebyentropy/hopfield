package state

import (
	"context"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/madebyentropy/tnl/internal/control/state/controlstatedb"
	"github.com/madebyentropy/tnl/internal/failure"
)

// reproduce #108's team-exclusive revocation protocol with its unchanged
// mutation helpers. this checks lock compatibility, not a previous binary.
func stagePreviousPublisherRevocation(ctx context.Context, d *Database, f servicePublicationFixture, kind, actor string) (_ pgx.Tx, retErr error) {
	tx, err := d.pool.Begin(ctx)
	if err != nil {
		return nil, err
	}
	defer func() {
		if retErr != nil {
			rollback(ctx, tx, "previous publisher revocation", &retErr)()
		}
	}()
	if err := SetServiceAuditActor(ctx, tx, actor); err != nil {
		return nil, err
	}
	q := controlstatedb.New(tx)
	if _, err := q.LockLocalTeamForMutation(ctx, f.service.TeamID); err != nil {
		return nil, err
	}
	grant := ""
	if kind == "grant" {
		grant = f.publisher.GrantID
	}
	if err := lockPublisherPublications(ctx, tx, f.service.TeamID, f.publisher.ID, grant); err != nil {
		return nil, err
	}
	if err := authorizePublisherManagement(ctx, q, f.service.TeamID, f.publisher.ID, actor); err != nil {
		return nil, err
	}
	if kind == "identity" {
		if err := revokePublisherIdentity(ctx, tx, q, f.service.TeamID, f.publisher.ID, actor, f.now); err != nil {
			return nil, err
		}
	} else {
		if _, err := q.GetPublisherGrant(ctx, controlstatedb.GetPublisherGrantParams{ID: grant, PublisherIdentityID: f.publisher.ID}); err != nil {
			return nil, err
		}
		if err := rejectProjectManagedGrant(ctx, tx, grant); err != nil {
			return nil, err
		}
		if err := closePublisherServiceRuns(ctx, tx, q, f.publisher.ID, grant, f.now); err != nil {
			return nil, err
		}
		n, err := q.RevokePublisherGrant(ctx, controlstatedb.RevokePublisherGrantParams{
			ID: grant, PublisherIdentityID: f.publisher.ID, Now: timestamptz(f.now),
		})
		if err != nil {
			return nil, err
		}
		if n != 1 {
			return nil, ErrPublisherIdentity
		}
	}
	return tx, nil
}

func TestIntegrationPublisherRevocationExcludesPreviousWriter(t *testing.T) {
	for _, kind := range []string{"identity", "grant"} {
		for _, order := range []string{"previous-commit", "previous-rollback", "current-first"} {
			t.Run(kind+"/"+order, func(t *testing.T) {
				f := newServicePublicationFixture(t)
				actor := f.actor(t)
				caller, trace := openAuditAuthorityReader(t, f)
				ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
				defer cancel()
				workers := newIntegrationWorkers(t, cancel)
				defer workers.stop()
				current := make(chan error, 1)
				startCurrent := func() {
					workers.Go(func() {
						if kind == "identity" {
							current <- caller.RevokePublisherIdentity(ctx, f.service.TeamID, f.publisher.ID, actor, f.now)
						} else {
							current <- caller.RevokePublisherGrant(ctx, f.service.TeamID, f.publisher.ID, f.publisher.GrantID, actor, f.now)
						}
					})
				}
				if order == "current-first" {
					gate, err := f.database.pool.Begin(ctx)
					if err != nil {
						t.Fatal(err)
					}
					defer rollbackTestTransaction(t, gate)
					if err := controlstatedb.New(gate).LockServiceAuditClock(ctx,
						controlstatedb.LockServiceAuditClockParams{TeamID: text(f.service.TeamID)}); err != nil {
						t.Fatal(err)
					}
					startCurrent()
					pid := waitForPostgresBlock(t, ctx, f.database, int32(gate.Conn().PgConn().PID()), current)
					previous := make(chan error, 1)
					workers.Go(func() {
						tx, err := stagePreviousPublisherRevocation(ctx, f.database, f, kind, actor)
						if err == nil {
							err = tx.Commit(ctx)
							if err != nil {
								rollback(ctx, tx, "previous publisher revocation commit", &err)()
							}
						}
						previous <- err
					})
					waitForPostgresBlock(t, ctx, f.database, pid, previous)
					if err := gate.Commit(ctx); err != nil {
						t.Fatal(err)
					}
					if err := awaitIntegrationResult(t, ctx, previous); err != nil {
						t.Fatal("previous writer did not resume after current revocation", err)
					}
				} else {
					previous, err := stagePreviousPublisherRevocation(ctx, f.database, f, kind, actor)
					if err != nil {
						t.Fatal(err)
					}
					defer rollbackTestTransaction(t, previous)
					startCurrent()
					waitForPostgresBlock(t, ctx, f.database, int32(previous.Conn().PgConn().PID()), current)
					if order == "previous-commit" {
						err = previous.Commit(ctx)
					} else {
						err = previous.Rollback(ctx)
					}
					if err != nil {
						t.Fatal(err)
					}
				}
				if err := awaitIntegrationResult(t, ctx, current); err != nil {
					t.Fatal("current revocation did not resume after previous writer", err)
				}
				if trace.begins.Load() != 1 {
					t.Fatal("ordinary authority waits consumed the inventory retry budget", trace.begins.Load())
				}
				if err := caller.AuthorizeConnectorPeerWatch(ctx, f.service.ID, f.run.RunID,
					f.run.RunNumber, f.run.Token, f.now); !failure.Only(err, ErrServiceAccess) {
					t.Fatal("overlapping revocations left the affected run authorized", err)
				}
				workers.Wait()
			})
		}
	}
}
