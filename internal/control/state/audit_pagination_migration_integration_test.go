package state

import (
	"fmt"
	"testing"
)

func TestIntegrationAuditPaginationMigration(t *testing.T) {
	for _, prior := range []int64{10, 11} {
		t.Run(fmt.Sprintf("from-v%d", prior), func(t *testing.T) {
			// retain the old prepared connection and runtime role while
			// preserving history and exercising audit and projection writes.
			checkPopulatedDNSSchemaUpgrade(t, prior)
		})
	}
}
