package state

import (
	"errors"
	"testing"

	"github.com/madebyentropy/tnl/internal/security/credentials"
)

func TestPublisherAuditReportRunsKeepExactTuplesAndLockOrder(t *testing.T) {
	reports := []PublisherObservationReport{
		{ServiceID: "second", RunID: "z", RunNumber: 2},
		{ServiceID: "first", RunID: "a", RunNumber: 1},
		{ServiceID: "second", RunID: "z", RunNumber: 2},
	}
	digests := []credentials.SecretHash{{1}, {2}, {1}}
	runs, err := publisherAuditReportRuns(reports, digests)
	if err != nil || len(runs) != 2 || runs[0].run != "a" || runs[1].run != "z" ||
		runs[0].digest != digests[1] || runs[1].digest != digests[0] {
		t.Fatal("authority grouping lost a tuple or changed lock order", err)
	}
	for _, field := range []string{"service", "number", "digest"} {
		t.Run(field, func(t *testing.T) {
			changed := append([]PublisherObservationReport(nil), reports...)
			keys := append([]credentials.SecretHash(nil), digests...)
			switch field {
			case "service":
				changed[2].ServiceID = "another"
			case "number":
				changed[2].RunNumber++
			case "digest":
				keys[2][0]++
			}
			if runs, err := publisherAuditReportRuns(changed, keys); !errors.Is(err, ErrServiceAccess) || runs != nil {
				t.Fatal("one report reused a different sender's authority", err)
			}
		})
	}
}
