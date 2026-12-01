package init

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestInitFrameworkVersionUsesTheInstalledSDKMinimum(t *testing.T) {
	for _, test := range []struct {
		framework, minimum, installed string
		blocked                       bool
	}{
		{"next", ">=16.4.5", "15.5.0", true},
		{"next", ">=16.4.5", "16.4.5-canary.1", true},
		{"next", ">=16.4.5", "16.4.5", false},
		{"next", ">=16.4.5", "17.0.0", false},
		{"vite", ">=6.0.9", "6.0.8", true},
		{"vite", ">=6.0.9", "6.0.9", false},
		{"vite", "^6.0.9 || ^7", "6.0.8", false},
	} {
		t.Run(test.framework+"-"+test.installed, func(t *testing.T) {
			root := t.TempDir()
			files := map[string]string{
				"package.json": fmt.Sprintf(`{"packageManager":"npm@11","scripts":{"dev":%q},"devDependencies":{%q:"*","@madebyentropy/tnl":"*"}}`, test.framework+" dev", test.framework),
				"node_modules/@madebyentropy/tnl/package.json":     fmt.Sprintf(`{"peerDependencies":{%q:%q}}`, test.framework, test.minimum),
				"node_modules/" + test.framework + "/package.json": fmt.Sprintf(`{"version":%q}`, test.installed),
				test.framework + ".config.ts":                      "export default {};\n",
			}
			for name, source := range files {
				path := filepath.Join(root, name)
				if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(path, []byte(source), 0o600); err != nil {
					t.Fatal(err)
				}
			}
			plan, err := planInit(t.Context(), root)
			if err != nil || plan.Deferred != test.blocked {
				t.Fatalf("version plan = %+v, %v", plan, err)
			}
			if !test.blocked {
				return
			}
			if !strings.Contains(strings.Join(plan.Actions, "\n"), "minimum") || !strings.Contains(strings.Join(plan.Actions, "\n"), "tnl publish PORT") {
				t.Fatalf("version guidance = %v", plan.Actions)
			}
			result, err := plan.Apply(t.Context(), Options{})
			if err != nil || result.Changed || len(result.Report.Files) != 0 {
				t.Fatalf("unsupported framework changed files: %+v, %v", result, err)
			}
			if _, err := os.Stat(filepath.Join(root, "tnl.config.ts")); !os.IsNotExist(err) {
				t.Fatal("created configuration for an unsupported framework", err)
			}
		})
	}
}
