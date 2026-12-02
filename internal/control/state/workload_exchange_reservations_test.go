package state

import (
	"slices"
	"testing"

	"github.com/madebyentropy/tnl/internal/control/oidc"
)

func TestWorkloadExchangeReservationsKeepExactUniquenessDomains(t *testing.T) {
	r := ExchangeWorkloadRequest{TeamID: "team", ProjectKey: "project", Nonce: "nonce",
		Execution: oidc.WorkloadExecution{GitHub: &oidc.GitHubExecution{RepositoryID: "1", RunID: "2", RunAttempt: "3", CheckRunID: "4"}}}
	first := workloadExchangeReservations(r)
	if len(first) != 2 || !slices.IsSorted(first) {
		t.Fatal("exchange reservations lack deterministic ordering", first)
	}
	other := r
	other.Nonce = "different"
	second := workloadExchangeReservations(other)
	if first[0] != second[0] || first[1] == second[1] {
		t.Fatal("one execution did not share its fence across different nonces")
	}
	other.ProjectKey = "other"
	for _, key := range workloadExchangeReservations(other) {
		if slices.Contains(first, key) {
			t.Fatal("an unrelated project shared an exchange reservation")
		}
	}
	r.Execution.GitHub = nil
	if len(workloadExchangeReservations(r)) != 1 {
		t.Fatal("a reusable provider acquired an execution-wide fence")
	}
}
