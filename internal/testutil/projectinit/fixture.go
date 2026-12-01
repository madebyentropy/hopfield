// package projectinittest supplies project fixtures for init operation and
// command presentation tests. product code must not import it.
package projectinittest

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"testing"
)

func CopyFixture(t testing.TB, directory string) string {
	t.Helper()
	root := t.TempDir()
	entries, err := os.ReadDir(directory)
	if err != nil {
		t.Fatal(err)
	}
	for _, entry := range entries {
		data, err := os.ReadFile(filepath.Join(directory, entry.Name()))
		if err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(root, entry.Name()), data, 0o600); err != nil {
			t.Fatal(err)
		}
	}
	data, err := os.ReadFile(filepath.Join(root, "package.json"))
	if err != nil {
		t.Fatal(err)
	}
	var document map[string]json.RawMessage
	if err := json.Unmarshal(data, &document); err != nil {
		t.Fatal(err)
	}
	for _, field := range []string{"dependencies", "devDependencies", "optionalDependencies"} {
		var dependencies map[string]string
		if json.Unmarshal(document[field], &dependencies) == nil && dependencies["@madebyentropy/tnl"] != "" {
			installedSDK(t, root)
			break
		}
	}
	return root
}

func GenericFixture(t testing.TB, script, manager string) string {
	t.Helper()
	root := t.TempDir()
	scripts := ""
	if script != "" {
		scripts = fmt.Sprintf(`"scripts":{"dev":%q},`, script)
	}
	data := fmt.Sprintf(`{"packageManager":%q,%s"devDependencies":{"@madebyentropy/tnl":"1.0.0"}}`, manager+"@1", scripts)
	if err := os.WriteFile(filepath.Join(root, "package.json"), []byte(data), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, "tsconfig.json"), []byte(`{"include":[".tnl/generated/project.d.ts"]}`), 0o600); err != nil {
		t.Fatal(err)
	}
	installedSDK(t, root)
	return root
}

func APIFixture(t testing.TB, dependency, script, moduleType, source string) string {
	t.Helper()
	root := t.TempDir()
	entry := filepath.Join(root, "src", "index.ts")
	if err := os.MkdirAll(filepath.Dir(entry), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(entry, []byte(source), 0o600); err != nil {
		t.Fatal(err)
	}
	packageJSON := fmt.Sprintf(`{"packageManager":"pnpm@11.25.0","type":%q,"scripts":{"dev":%q},"dependencies":{%q:"1.0.0","@madebyentropy/tnl":"1.0.0"}}`, moduleType, script, dependency)
	if err := os.WriteFile(filepath.Join(root, "package.json"), []byte(packageJSON), 0o600); err != nil {
		t.Fatal(err)
	}
	installedSDK(t, root)
	return root
}

// routine fixtures need only installation metadata: configuration evaluation
// stubs defineConfig. framework integration suites install the real built SDK.
func installedSDK(t testing.TB, root string) {
	t.Helper()
	directory := filepath.Join(root, "node_modules", "@madebyentropy", "tnl")
	if err := os.MkdirAll(directory, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(directory, "package.json"), []byte(`{"name":"@madebyentropy/tnl","version":"1.0.0"}`), 0o600); err != nil {
		t.Fatal(err)
	}
}
