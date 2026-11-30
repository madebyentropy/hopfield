package state

import (
	"bytes"
	"context"
	"encoding/base64"
	"reflect"
	"testing"
	"time"

	"github.com/madebyentropy/tnl/internal/policy/visitorscope"
)

func openRotationControl(t *testing.T, d *Database) *Database {
	t.Helper()
	key := base64.RawURLEncoding.EncodeToString(bytes.Repeat([]byte{23}, 32))
	rotating, err := Open(t.Context(), d.pool.Config().ConnString(), key, testStorageKey, d.managedURLMode)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(rotating.Close)
	return rotating
}

func rotateClaimableSecrets(t *testing.T, ctx context.Context, d *Database) {
	t.Helper()
	for range 100 {
		n, err := d.ReencryptStorageSecrets(ctx, 1)
		if err != nil || n > 1 {
			t.Fatalf("bounded rotation: count=%d error=%v", n, err)
		}
		if n == 0 {
			return
		}
	}
	t.Fatal("fixture rotation failed to exhaust its bounded inventory")
}

// service configuration and exact-run seeds have different lock footprints.
// retain both the plaintext and the service/watch triggers when rotating them.
// service KEY SHARE compatibility is an optimization, not a required conflict.
func TestIntegrationStorageRotationSkipsServiceAndRunReaders(t *testing.T) {
	for _, resource := range []string{"service", "run"} {
		modes := []string{"SHARE"}
		if resource == "run" {
			modes = append(modes, "KEY SHARE")
		}
		for _, mode := range modes {
			t.Run(resource+"/"+mode, func(t *testing.T) {
				f := newServicePublicationFixture(t)
				sibling := f.sibling(t, "rotation-sibling", f.now)
				sibling.start(t, "sibling", f.now)
				d := openRotationControl(t, f.database)
				ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
				defer cancel()
				before, digest, err := d.GetServiceConfiguration(ctx, f.service.ID, f.actor(t))
				if err != nil {
					t.Fatal(err)
				}
				var revision int64
				if err := d.pool.QueryRow(ctx, `SELECT service_revision FROM control.services WHERE id=$1`,
					f.service.ID).Scan(&revision); err != nil {
					t.Fatal(err)
				}
				gate, err := d.pool.Begin(ctx)
				if err != nil {
					t.Fatal(err)
				}
				defer rollbackTestTransaction(t, gate)
				table, id := "services", f.service.ID
				if resource == "run" {
					table, id = "service_runs", f.run.RunID
				}
				if _, err := gate.Exec(ctx, `SELECT id FROM control.`+table+` WHERE id=$1 FOR `+mode, id); err != nil {
					t.Fatal(err)
				}
				rotateClaimableSecrets(t, ctx, d)
				if remaining, err := d.countPreviousStorageSecrets(ctx); err != nil || remaining != 1 {
					t.Fatalf("rotation did not skip exactly the locked secret: remaining=%d error=%v", remaining, err)
				}
				var serviceOld, runOld, siblingCurrent bool
				var current int64
				err = d.pool.QueryRow(ctx, `SELECT s.storage_key_id=$3,r.assignment_seed_storage_key_id=$3,s.service_revision,
					(SELECT storage_key_id<>$3 FROM control.services WHERE id=$4)
					FROM control.services s JOIN control.service_runs r ON r.service_id=s.id WHERE s.id=$1 AND r.id=$2`,
					f.service.ID, f.run.RunID, d.storageKey.PreviousID(), sibling.service.ID).
					Scan(&serviceOld, &runOld, &current, &siblingCurrent)
				wantRevision := revision
				if resource == "run" {
					wantRevision++
				}
				if err != nil || serviceOld != (resource == "service") || runOld != (resource == "run") ||
					!siblingCurrent || current != wantRevision {
					t.Fatalf("rotation changed the wrong scope or lost its trigger: service_old=%t run_old=%t sibling_current=%t revision=%d want=%d error=%v",
						serviceOld, runOld, siblingCurrent, current, wantRevision, err)
				}
				if err := gate.Rollback(ctx); err != nil {
					t.Fatal(err)
				}
				if err := d.CompleteStorageKeyRotation(ctx); err != nil {
					t.Fatal(err)
				}
				replayed, err := d.StartServiceRun(ctx, f.service.ID, f.run.RunID, f.run.RunNumber, f.publisher, f.now)
				if err != nil || replayed.Token != f.run.Token || len(replayed.Connections) != len(f.run.Connections) {
					t.Fatal("rotation changed run credentials", err)
				}
				for index, connection := range replayed.Connections {
					if !sameLoadAssignment(connection, f.run.Connections[index]) {
						t.Fatal("rotation changed a connection credential or assignment")
					}
				}
				after, nextDigest, err := d.GetServiceConfiguration(ctx, f.service.ID, f.actor(t))
				if err != nil || digest != nextDigest || !reflect.DeepEqual(before, after) {
					t.Fatal("rotation changed plaintext configuration", err)
				}
				if err := d.pool.QueryRow(ctx, `SELECT service_revision FROM control.services WHERE id=$1`,
					f.service.ID).Scan(&current); err != nil || current != revision+1 {
					t.Fatal("service ciphertext rotation did not publish exactly one service revision", current, err)
				}
			})
		}
	}
}

func TestIntegrationStorageRotationPublishesAtCommit(t *testing.T) {
	f := newServicePublicationFixture(t)
	sibling := f.sibling(t, "rotation-progress", f.now)
	sibling.start(t, "sibling", f.now)
	if err := f.database.PrepareVisitorSigningKeys(t.Context(), testVisitorIssuer, f.now); err != nil {
		t.Fatal(err)
	}
	d := openRotationControl(t, f.database)
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	// leave only this service's ciphertext on the previous key, so exact-run
	// seed rotation cannot be mistaken for a service-row wait below.
	hold, err := d.pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer rollbackTestTransaction(t, hold)
	if _, err := hold.Exec(ctx, `SELECT id FROM control.services WHERE id=$1 FOR SHARE`, f.service.ID); err != nil {
		t.Fatal(err)
	}
	rotateClaimableSecrets(t, ctx, d)
	if n, err := d.countPreviousStorageSecrets(ctx); err != nil || n != 1 {
		t.Fatalf("service rotation was not isolated: remaining=%d error=%v", n, err)
	}
	if err := hold.Rollback(ctx); err != nil {
		t.Fatal(err)
	}
	before, digest, err := d.GetServiceConfiguration(ctx, f.service.ID, f.actor(t))
	if err != nil {
		t.Fatal(err)
	}
	watch, err := d.CompareConnectorPeerWatchVersions(ctx, []ConnectorPeerWatchVersion{{RunID: f.run.RunID, Revision: -1}})
	if err != nil || len(watch) != 1 {
		t.Fatal("read initial watch bookmark", err)
	}
	gate, err := d.pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer rollbackTestTransaction(t, gate)
	// the deferred trigger publishes at commit while retaining the service
	// lock. blocking its existing counter exposes that real lock lifetime.
	var counter int64
	if err := gate.QueryRow(ctx, `SELECT revision FROM control.read_dependency_versions
		WHERE topic='watch' AND bucket=(hashtext($1)&255) FOR UPDATE`, f.service.ID).Scan(&counter); err != nil {
		t.Fatal(err)
	}
	workers := newIntegrationWorkers(t, cancel)
	defer workers.stop()
	written, read := make(chan error, 1), make(chan error, 1)
	workers.Go(func() {
		_, err := d.ReencryptStorageSecrets(ctx, 1)
		written <- err
	})
	writer := waitForPostgresBlock(t, ctx, d, int32(gate.Conn().PgConn().PID()), written)
	workers.Go(func() {
		call, stop := context.WithTimeout(ctx, 2*time.Second)
		defer stop()
		_, err := d.ReadPublisherVisitorPolicy(call, visitorscope.Scope{Kind: visitorscope.Service, ID: f.service.ID},
			f.run.RunID, f.run.RunNumber, f.run.Token, 0, f.now)
		read <- err
	})
	// a service KEY SHARE policy reader may finish before rotation commits or
	// wait on its service lock. require success in either case, without making
	// today's stronger ciphertext lock a contract.
	policyCompleted := false
	tick := time.NewTicker(time.Millisecond)
	defer tick.Stop()
	for !policyCompleted {
		var waiting bool
		if err := d.pool.QueryRow(ctx, `SELECT EXISTS (
			SELECT 1 FROM pg_stat_activity
			WHERE datname=current_database() AND $1=ANY(pg_blocking_pids(pid))
		)`, writer).Scan(&waiting); err != nil {
			t.Fatal(err)
		}
		if waiting {
			break
		}
		select {
		case err := <-read:
			if err != nil {
				t.Fatal("policy failed before rotation commit", err)
			}
			policyCompleted = true
		case <-ctx.Done():
			t.Fatal("policy neither completed nor waited on rotation", ctx.Err())
		case <-tick.C:
		}
	}
	t.Logf("policy_completed_before_commit=%t (either completion or an observed wait is valid)", policyCompleted)
	call, stop := context.WithTimeout(ctx, time.Second)
	_, err = d.ReadPublisherVisitorPolicy(call, visitorscope.Scope{Kind: visitorscope.Service, ID: sibling.service.ID},
		sibling.run.RunID, sibling.run.RunNumber, sibling.run.Token, 0, f.now)
	stop()
	if err != nil {
		t.Fatal("service rotation excluded an independent policy", err)
	}
	uncommitted, err := d.CompareConnectorPeerWatchVersions(ctx, watch)
	if err != nil || len(uncommitted) != 0 {
		t.Fatal("rotation published a watch before commit", err)
	}
	if err := gate.Rollback(ctx); err != nil {
		t.Fatal(err)
	}
	if err := awaitIntegrationResult(t, ctx, written); err != nil {
		t.Fatal("rotation commit failed", err)
	}
	if !policyCompleted {
		if err := awaitIntegrationResult(t, ctx, read); err != nil {
			t.Fatal("policy did not recover from committed ciphertext rotation", err)
		}
	}
	if _, err := d.ReadPublisherVisitorPolicy(ctx, visitorscope.Scope{Kind: visitorscope.Service, ID: f.service.ID},
		f.run.RunID, f.run.RunNumber, f.run.Token, 0, f.now); err != nil {
		t.Fatal("committed ciphertext rotation denied current run authority", err)
	}
	after, nextDigest, err := d.GetServiceConfiguration(ctx, f.service.ID, f.actor(t))
	if err != nil || digest != nextDigest || !reflect.DeepEqual(before, after) {
		t.Fatal("rotation changed plaintext configuration", err)
	}
	changed, err := d.CompareConnectorPeerWatchVersions(ctx, watch)
	if err != nil || len(changed) != 1 || changed[0].PolicyBookmark == watch[0].PolicyBookmark {
		t.Fatal("committed ciphertext rotation lost its watch invalidation", err)
	}
}
