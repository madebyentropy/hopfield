package config

import (
	"errors"
	"slices"
	"testing"

	"github.com/madebyentropy/tnl/internal/region"
)

func TestProjectRelayRegionPreferences(t *testing.T) {
	project := deploymentProjectFixture()
	project.PreferredRegions = []string{"AWS:US-WEST-1", "aws:us-east-1"}
	local, err := ResolveDeployment(project, "local")
	if err != nil || !slices.Equal(local.PreferredRegions, []string{"aws:us-west-1", "aws:us-east-1"}) {
		t.Fatal("local selection lost ordered provider preferences", local.PreferredRegions, err)
	}
	local.PreferredRegions[0] = "fly:lax"
	if project.PreferredRegions[0] != "AWS:US-WEST-1" {
		t.Fatal("resolved preferences alias the source")
	}
	remote, err := ResolveDeployment(project, "production")
	if err != nil || len(remote.PreferredRegions) != 0 {
		t.Fatal("local publisher preferences leaked into remote deployment settings", err)
	}
	for _, preferences := range [][]string{{"lax"}, {"aws:not-a-region"}, {"aws:us-west-1", "AWS:US-WEST-1"}, make([]string, 9)} {
		project.PreferredRegions = preferences
		if err := ValidateProject(project); !errors.Is(err, region.ErrPreference) {
			t.Fatal("invalid project preferences lost their cause", preferences, err)
		}
	}
}
