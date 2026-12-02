package state

import (
	"fmt"
	"testing"

	"github.com/madebyentropy/tnl/internal/observability"
)

func TestIntegrationPublisherObservationReportsAmortizeQueries(t *testing.T) {
	for _, reportsPerWrite := range []int{1, 16} {
		for _, combined := range []bool{false, true} {
			t.Run(fmt.Sprintf("reports=%d/combined=%t", reportsPerWrite, combined), func(t *testing.T) {
				f := readyPublisherAuditFixture(t, newServicePublicationFixture(t))
				seed := publisherAuditReport(t, f, f.now)
				if _, err := f.database.IngestServiceRunObservations(t.Context(), seed.ServiceID, seed.RunID, seed.Token, seed.RunNumber, seed.Batch, f.now); err != nil {
					t.Fatal(err)
				}
				reader, tracer := openAuditAuthorityReader(t, f)
				reports := make([]PublisherObservationReport, reportsPerWrite)
				for i := range reports {
					reports[i] = publisherAuditReport(t, f, f.now)
				}
				before := reader.pool.Stat().AcquireCount()
				if combined {
					results, err := reader.IngestServiceRunObservationReports(t.Context(), reports, f.now)
					if err != nil || len(results) != len(reports) {
						t.Fatal("combined write lost results", err)
					}
					for _, result := range results {
						if result != (ServiceObservationResult{Accepted: 1}) {
							t.Fatal("combined write lost fresh counts", result)
						}
					}
				} else {
					for _, report := range reports {
						result, err := reader.IngestServiceRunObservations(t.Context(), report.ServiceID, report.RunID, report.Token, report.RunNumber, report.Batch, report.ReceivedAt)
						if err != nil || result != (ServiceObservationResult{Accepted: 1}) {
							t.Fatal("direct write lost fresh counts", result, err)
						}
					}
				}
				want := int64(reportsPerWrite)
				owners := int64(0)
				if combined {
					want = 1
					if reportsPerWrite > 1 {
						owners = 2
					}
				}
				if reader.pool.Stat().AcquireCount()-before != want || tracer.inserts.Load() != want ||
					tracer.reads.Load() != want || tracer.guards.Load() != want || tracer.privacyReads.Load() != want ||
					tracer.owners.Load() != owners {
					t.Fatalf("acquisitions=%d inserts=%d reads=%d guards=%d privacy=%d owners=%d want=%d owner_reads=%d",
						reader.pool.Stat().AcquireCount()-before, tracer.inserts.Load(), tracer.reads.Load(), tracer.guards.Load(), tracer.privacyReads.Load(), tracer.owners.Load(), want, owners)
				}
				t.Logf("reports=%d combined=%t acquisitions=%d insert_statements=%d authority_reads=%d privacy_reads=%d owner_reads=%d",
					reportsPerWrite, combined, want, want, want, want, owners)
				assertAuditAuthorityIdle(t, reader)
			})
		}
	}
}

func TestIntegrationPublisherAuditAuthorityBatches(t *testing.T) {
	for _, distinct := range []int{1, 2, 16} {
		t.Run(fmt.Sprintf("runs=%d", distinct), func(t *testing.T) {
			f := readyPublisherAuditFixture(t, newServicePublicationFixture(t))
			senders := []servicePublicationFixture{f}
			for i := 1; i < distinct; i++ {
				other := f.sibling(t, fmt.Sprintf("other-authority-%d", i), f.now)
				other.start(t, "other-authority", f.now)
				senders = append(senders, readyPublisherAuditFixture(t, other))
			}
			reader, tracer := openAuditAuthorityReader(t, f)
			metrics := observability.New("control")
			reader.Instrument(metrics)
			reports := make([]PublisherObservationReport, 16)
			for i := range reports {
				reports[i] = publisherAuditReport(t, senders[i%distinct], f.now)
			}
			for pass := range 2 {
				batches, guards, reads, inserts := tracer.batches.Load(), tracer.guards.Load(), tracer.reads.Load(), tracer.inserts.Load()
				results, err := reader.IngestServiceRunObservationReports(t.Context(), reports, f.now)
				if err != nil || len(results) != len(reports) {
					t.Fatal("pipelined authority lost reports", err)
				}
				for _, result := range results {
					if pass == 0 && result != (ServiceObservationResult{Accepted: 1}) || pass == 1 && result != (ServiceObservationResult{Duplicates: 1}) {
						t.Fatal("shared authority lost fresh/replay counts", result)
					}
				}
				if tracer.batches.Load()-batches != int64(min(distinct, 2)) ||
					tracer.guards.Load()-guards != int64(distinct) || tracer.reads.Load()-reads != int64(distinct) ||
					tracer.inserts.Load()-inserts != 1 {
					t.Fatal("reports repeated an authority tuple or insertion")
				}
			}
			families := exportedDurationMetrics(t, metrics)
			assertDurationCount(t, families, "tnl_database_query_duration_seconds", "LockServiceRunForAudit", "success", 2*uint64(distinct))
			assertDurationCount(t, families, "tnl_database_query_duration_seconds", "ReadPublisherAuditRun", "success", 2*uint64(distinct))
			assertDurationCount(t, families, "tnl_database_guard_held_duration_seconds", "LockServiceRunForAudit", "success", 2)
			assertAuditAuthorityIdle(t, reader)
		})
	}
}
