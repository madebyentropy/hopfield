package benchworkload

import (
	"os"
	"testing"

	clientstate "github.com/madebyentropy/tnl/internal/client/state"
)

func TestMain(m *testing.M) {
	clientstate.UseMemoryKeychainForTesting()
	os.Exit(m.Run())
}
