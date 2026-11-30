package state

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
)

func TestIntegrationPublisherWatchAuthorizationTiming(t *testing.T) {
	f := newServicePublicationFixture(t)
	d := f.database
	for _, phase := range []string{"acquire", "ObserveServiceRun"} {
		t.Run(phase, func(t *testing.T) {
			config := d.pool.Config()
			config.MinConns, config.MaxConns = 0, 1
			reader := &Database{storageKey: d.storageKey, activity: &queryActivity{}, connections: &connectionActivity{}}
			config.ConnConfig.Tracer = &connectionTracer{queries: reader.activity, connections: reader.connections}
			pool, err := pgxpool.NewWithConfig(t.Context(), config)
			if err != nil {
				t.Fatal(err)
			}
			reader.pool = pool
			defer reader.Close()
			ctx, detail := WithWatchAuthorizationDiagnostics(t.Context())
			authorize := func(call context.Context) error {
				return reader.AuthorizeConnectorPeerWatch(call, f.service.ID, f.run.RunID, f.run.RunNumber, f.run.Token, time.Now())
			}
			if err := authorize(ctx); err != nil {
				t.Fatal(err)
			}
			before := detail.Snapshot()
			if before.Attempts != 1 || before.Acquires != 1 || before.Queries == 0 || before.Retries != 0 {
				t.Fatal("successful scope timing missing", before)
			}
			if phase == "acquire" {
				held, err := pool.Acquire(t.Context())
				if err != nil {
					t.Fatal(err)
				}
				defer held.Release()
			} else {
				gate, err := d.pool.Begin(t.Context())
				if err != nil {
					t.Fatal(err)
				}
				defer rollbackTestTransaction(t, gate)
				if _, err := gate.Exec(t.Context(), `SELECT id FROM control.service_runs WHERE id=$1 FOR UPDATE`, f.run.RunID); err != nil {
					t.Fatal(err)
				}
			}
			call, stop := context.WithTimeout(ctx, 200*time.Millisecond)
			defer stop()
			err = authorize(call)
			after := detail.Snapshot()
			if !errors.Is(err, context.DeadlineExceeded) || after.Phase != phase ||
				after.Attempts != 2 || after.FailedAttempts != 1 || after.Acquires != 2 {
				t.Fatalf("stalled scope lost cumulative timing or failure: %+v err=%v", after, err)
			}
			if phase == "acquire" && (after.Acquire-before.Acquire < 150*time.Millisecond || after.Queries != before.Queries) ||
				phase == "ObserveServiceRun" && after.Query-before.Query < 150*time.Millisecond {
				t.Fatalf("wait was attributed to the wrong phase: before=%+v after=%+v", before, after)
			}
		})
	}
}
