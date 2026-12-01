package meta

import (
	"os"
	"path/filepath"
	"slices"
	"testing"

	clientproject "github.com/madebyentropy/tnl/internal/client/project"
	"github.com/madebyentropy/tnl/internal/config"
)

func TestGenerateRetainsArtifactOutcomesWhenCompletionFails(t *testing.T) {
	root := t.TempDir()
	if err := os.Mkdir(filepath.Join(root, ".tnl"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, ".tnl", "local"), []byte("not a directory"), 0o600); err != nil {
		t.Fatal(err)
	}
	project := clientproject.Project{
		Root: root, Selection: clientproject.Selection{Path: filepath.Join(root, "tnl.yml")},
		Declared: &config.Project{},
	}
	outcomes, err := GenerateWithOutcomes(t.Context(), project)
	if err == nil || !slices.Contains(outcomes, ArtifactOutcome{Path: ".tnl/generated/project.d.ts", Status: "created"}) {
		t.Fatalf("partial generation = %+v, %v", outcomes, err)
	}
	if _, err := os.Stat(filepath.Join(root, ".tnl", "generated", "project.d.ts")); err != nil {
		t.Fatal("reported artifact was not written", err)
	}
}
