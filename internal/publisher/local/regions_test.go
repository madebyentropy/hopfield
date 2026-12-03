package local

import (
	"net/http"
	"net/http/httptest"
	"slices"
	"testing"
	"time"

	"github.com/madebyentropy/tnl/internal/config"
	"github.com/madebyentropy/tnl/internal/testutil"
)

func TestConfiguredSDKWorkerUsesProjectRelayRegions(t *testing.T) {
	if !testutil.IsolatedPublishingTest(t) {
		return
	}
	target := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusNoContent)
	}))
	t.Cleanup(target.Close)
	a, _, captured := restoredConfiguredWorkers(t, config.Services{"web": {Public: new(true)}}, nil, nil)
	a.project.Config.PreferredRegions = []string{"aws:us-west-1", "aws:us-east-1"}
	registration := restoredRegisterApp(t, a, "web", target.URL, false)
	publication := restoredWorkerReceive(t, captured, 2*time.Second)
	if !slices.Equal(publication.config.PreferredRegions, a.project.Config.PreferredRegions) {
		t.Fatal("configured SDK publication lost relay preferences", publication.config.PreferredRegions)
	}
	restoredUnregister(t, a, registration)
}
