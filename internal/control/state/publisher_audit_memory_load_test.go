package state

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"runtime"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/madebyentropy/tnl/internal/observability/serviceaudit"
	"github.com/madebyentropy/tnl/internal/testutil"
)

type auditMemoryGate struct {
	*connectionTracer
	stage            string
	begins           int
	entered, release chan struct{}
	once             sync.Once
}

func (g *auditMemoryGate) TraceQueryStart(ctx context.Context, conn *pgx.Conn, data pgx.TraceQueryStartData) context.Context {
	if strings.EqualFold(data.SQL, "begin") {
		g.begins++
	}
	target := map[string]string{"privacy": "ReadServiceIPKey", "insert": "InsertServiceAuditEvents", "publication": "FlushChangePublications"}
	match := diagnosticQueryName(data.SQL) == target[g.stage] && target[g.stage] != "" ||
		g.stage == "commit" && strings.EqualFold(data.SQL, "commit") ||
		g.stage == "cleanup" && strings.EqualFold(data.SQL, "rollback") ||
		g.stage == "retry" && g.begins == 2 && strings.EqualFold(data.SQL, "begin")
	if match {
		g.once.Do(func() {
			close(g.entered)
			select {
			case <-g.release:
			case <-ctx.Done():
			}
			runtime.KeepAlive(data)
		})
	}
	return g.connectionTracer.TraceQueryStart(ctx, conn, data)
}

// heap snapshots stop a real bounded write before each owning phase proceeds.
// they measure Go live heap, not RSS, PostgreSQL memory, or a proven queue charge.
func TestLoadPublisherObservationMemoryStages(t *testing.T) {
	testutil.RequireTestTier(t, testutil.TestTierDatabaseLoad)
	for _, stage := range []string{"privacy", "insert", "publication", "commit", "retry", "cleanup"} {
		t.Run(stage, func(t *testing.T) {
			f := readyPublisherAuditFixture(t, newServicePublicationFixture(t))
			seed := publisherAuditReport(t, f, f.now)
			seed.Batch.Events = slices.Repeat(seed.Batch.Events, 16)
			encoded, err := json.Marshal(seed.Batch)
			if err != nil {
				t.Fatal(err)
			}
			reader, _ := openAuditAuthorityReader(t, f)
			config := reader.pool.Config()
			gate := &auditMemoryGate{connectionTracer: config.ConnConfig.Tracer.(*auditAuthorityTracer).connectionTracer,
				stage: stage, entered: make(chan struct{}), release: make(chan struct{})}
			config.ConnConfig.Tracer = gate
			pool, err := pgxpool.NewWithConfig(t.Context(), config)
			if err != nil {
				t.Fatal(err)
			}
			reader.pool.Close()
			reader.pool = pool
			// warm the connection before measuring request allocations.
			if err := reader.pool.Ping(t.Context()); err != nil {
				t.Fatal(err)
			}
			heap := func() runtime.MemStats {
				runtime.GC()
				runtime.GC()
				var stats runtime.MemStats
				runtime.ReadMemStats(&stats)
				return stats
			}
			before := heap()
			count := 16
			if stage == "retry" {
				count = 1
			}
			reports := make([]PublisherObservationReport, count)
			for i := range reports {
				reports[i] = seed
				reports[i].Batch = serviceaudit.Batch{}
				if err := json.NewDecoder(bytes.NewReader(encoded)).Decode(&reports[i].Batch); err != nil {
					t.Fatal(err)
				}
				for j := range reports[i].Batch.Events {
					reports[i].Batch.Events[j].EventID = serviceaudit.NewID()
				}
			}
			if stage == "retry" {
				reports[0].Batch.Events[1] = reports[0].Batch.Events[0]
			}
			decoded := heap()
			ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
			defer cancel()
			done := make(chan error, 1)
			workers := newIntegrationWorkers(t, cancel)
			defer workers.stop()
			var release sync.Once
			unblock := func() { release.Do(func() { close(gate.release) }) }
			defer unblock()
			if stage == "cleanup" {
				// reject a conflicting fact before commit so rollback, with
				// its independent cleanup context, is the measured live phase.
				reports[1].Batch.Events[0] = reports[0].Batch.Events[0]
				reports[1].Batch.Events[0].Outcome = "denied"
			}
			workers.Go(func() {
				_, err := reader.IngestServiceRunObservationReports(ctx, reports, f.now)
				done <- err
			})
			select {
			case <-gate.entered:
			case err := <-done:
				t.Fatal("memory phase completed without its gate", stage, err)
			case <-ctx.Done():
				t.Fatal("memory gate was not reached", stage, context.Cause(ctx))
			}
			active := heap()
			t.Logf("stage=%s reports=%d events_per_report=16 decoded_heap=%d active_heap=%d total_alloc=%d",
				stage, count, int64(decoded.HeapAlloc)-int64(before.HeapAlloc), int64(active.HeapAlloc)-int64(before.HeapAlloc), active.TotalAlloc-before.TotalAlloc)
			// release before joining; the deferred release covers failed assertions.
			unblock()
			err = awaitIntegrationResult(t, ctx, done)
			if stage == "cleanup" {
				if !errors.Is(err, ErrServiceAuditAccess) {
					t.Fatal("cleanup gate changed its independent operation failure", err)
				}
			} else if err != nil {
				t.Fatal("measured write failed", err)
			}
			runtime.KeepAlive(reports)
			runtime.KeepAlive(seed)
			runtime.KeepAlive(encoded)
			t.Logf("stage=%s joined=true", stage)
		})
	}
}
