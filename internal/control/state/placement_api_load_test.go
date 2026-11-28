package state_test

import (
	"net/http"
	"testing"

	controlpublic "github.com/madebyentropy/tnl/internal/control/api/public"
	controlstate "github.com/madebyentropy/tnl/internal/control/state"
	"github.com/madebyentropy/tnl/internal/observability"
)

func TestLoadPlacementWithHostnameLookup(t *testing.T) {
	controlstate.RunPlacementLoad(t, func(database *controlstate.Database, metrics *observability.Metrics) http.Handler {
		handler, err := controlpublic.NewHandler(controlpublic.Config{Metrics: metrics}, controlpublic.DatabaseStores(database), database, nil)
		if err != nil {
			t.Fatal(err)
		}
		return handler
	})
}
