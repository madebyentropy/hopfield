package init

import (
	"bytes"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestInitFrameworkEditsPreserveSourceAndAreIdempotent(t *testing.T) {
	for _, test := range []struct {
		name, framework, source, want string
	}{
		{"vite_object", "vite", `import { defineConfig } from "vite";
import react from "@vitejs/plugin-react";
// keep the app configuration
export default defineConfig({ plugins: [react()], server: { port: 5174 } });
`, `plugins: [react(), tnl()]`},
		{"vite_factory", "vite", `import { defineConfig as configure } from 'vite'
export default configure(({ mode }) => ({ plugins: [], define: { mode } }))
`, `plugins: [tnl()]`},
		{"vite_async", "vite", `import { defineConfig } from "vite";
export default defineConfig(async () => {
  const enabled = true;
  return { plugins: [], server: { strictPort: enabled } };
});
`, `plugins: [tnl()]`},
		{"vite_function", "vite", `import { defineConfig } from "vite";
export default defineConfig(function config() { return { plugins: [] }; });
`, `plugins: [tnl()]`},
		{"vite_variable", "vite", `import type { UserConfig } from "vite";
const config = { server: { port: 5555 } } satisfies UserConfig;
export default config;
`, `plugins: [tnl()]`},
		{"vite_variable_factory", "vite", `import tnl from "@madebyentropy/tnl/vite";
import { defineConfig } from "vite";
const config = defineConfig(({ mode }) => ({ plugins: [], define: { mode } }));
export default config;
`, `plugins: [tnl()]`},
		{"vite_multiline", "vite", "export default {\r\n  plugins: [\r\n    react(), // keep this comment\r\n  ],\r\n  server: { port: 5200 },\r\n};\r\n", "    tnl(),\r\n"},
		{"vite_collision", "vite", `const tnl = "unrelated"; export default { plugins: [] };`, `plugins: [tnl1()]`},
		{"vite_regex", "vite", `export default { plugins: [], resolve: { alias: [{ find: /^\/api/, replacement: "/v1" }] } };`, `plugins: [tnl()]`},
		{"next_object", "next", `import type { NextConfig } from "next";
const config: NextConfig = { reactStrictMode: true };
export default config;
`, `export default withTnl(config);`},
		{"next_wrappers", "next", `import { withSentryConfig } from "@sentry/nextjs";
export default withSentryConfig({ reactStrictMode: true }, { silent: true });
`, `export default withTnl(withSentryConfig({ reactStrictMode: true }, { silent: true }));`},
		{"next_factory", "next", `export default async function config(phase) { return { env: { phase } }; }`, `export default withTnl(async function config(phase) { return { env: { phase } }; })`},
	} {
		t.Run(test.name, func(t *testing.T) {
			after, action := editFrameworkConfig([]byte(test.source), test.framework+".config.ts", test.framework, "")
			if action != "" || !bytes.Contains(after, []byte(test.want)) {
				t.Fatalf("edit = %s\nmanual = %q; want %q", after, action, test.want)
			}
			if strings.Contains(test.source, "\r\n") && strings.Contains(strings.ReplaceAll(string(after), "\r\n", ""), "\n") {
				t.Fatal("added LF to CRLF config")
			}
			again, action := editFrameworkConfig(after, test.framework+".config.ts", test.framework, "")
			if again != nil || action != "" {
				t.Fatalf("repeat = %s, %q", again, action)
			}
			// removing only inserted bytes recovers every original byte.
			position := 0
			for _, value := range after {
				if position < len(test.source) && value == test.source[position] {
					position++
				}
			}
			if position != len(test.source) {
				t.Fatal("changed or removed original source")
			}
		})
	}
}

func TestInitFrameworkRecognizesAliasesOptionsAndUnusedImports(t *testing.T) {
	for _, test := range []struct {
		framework, source string
		configured        bool
	}{
		{"vite", `import preview from "@madebyentropy/tnl/vite"; export default { plugins: [react(), preview({ service: "web", preview: false })] };`, true},
		{"vite", `import preview from "@madebyentropy/tnl/vite"; export default { plugins: [react()] };`, false},
		{"next", `import { withTnl as preview } from "@madebyentropy/tnl/next"; export default withSentryConfig(preview({}), {});`, true},
		{"next", `import { withTnl } from "@madebyentropy/tnl/next"; export default {};`, false},
		{"vite", `import preview from "@tnldotdev/tnl/vite"; export default { plugins: [preview()] };`, true},
		{"next", `import { withTnl } from "@tnldotdev/tnl/next"; export default withTnl({});`, true},
	} {
		t.Run(test.source, func(t *testing.T) {
			after, action := editFrameworkConfig([]byte(test.source), test.framework+".config.mjs", test.framework, "")
			if action != "" || (after == nil) != test.configured || bytes.Count(after, []byte("@madebyentropy/tnl/")) > 1 {
				t.Fatalf("edit = %s, %q", after, action)
			}
		})
	}
}

func TestInitFrameworkRefusesAmbiguousSyntaxWithoutPartialEdits(t *testing.T) {
	for _, source := range []string{
		`export default defineConfig({ plugins: []`,
		`export { default } from "./shared";`,
		`module.exports = { plugins: [] };`,
		`export default { ...shared, plugins: [] };`,
		`export default { plugins: [], ...shared };`,
		`export default { plugins: makePlugins() };`,
		`export default { plugins: [...shared] };`,
		`export default { ["plugins"]: [] };`,
		`export default { plugins: [], plugins: [] };`,
		`import tnl from "@madebyentropy/tnl/vite"; export default { plugins: [enabled && tnl()] };`,
		`import { defineConfig } from "vite"; export default defineConfig(() => { if (enabled) return {}; return {}; });`,
		`export default defineConfig({ plugins: [] });`,
		`const config = { plugins: [] }; config.plugins = other; export default config;`,
		`import tnl from "@madebyentropy/tnl/vite"; import { defineConfig } from "vite"; export default defineConfig((tnl) => ({ plugins: [tnl()] }));`,
		`import tnl from "@madebyentropy/tnl/vite"; export default { plugins: [tnl] };`,
		`import * as preview from "@madebyentropy/tnl/vite"; export default { plugins: [preview.default()] };`,
	} {
		after, action := editFrameworkConfig([]byte(source), "vite.config.ts", "vite", "")
		if after != nil || action == "" {
			t.Fatalf("unsafe config edited = %s, %q; source %s", after, action, source)
		}
	}
}

func TestInitFrameworkKeepsIndirectVitePluginsUnchanged(t *testing.T) {
	for _, source := range []string{
		`import tnl from "@madebyentropy/tnl/vite"; const preview = tnl({ preview: false }); export default { plugins: [preview] };`,
		`import preview from "@madebyentropy/tnl/vite"; const plugin = preview({ service: "web", preview: false }); export default { plugins: [plugin] };`,
		`import tnl from "@tnldotdev/tnl/vite"; const preview = tnl({ preview: false }); export default { plugins: [preview] };`,
		`import tnl from "@madebyentropy/tnl/vite"; const createPreview = tnl; const preview = createPreview({ preview: false }); export default { plugins: [preview] };`,
		`import tnl from "@madebyentropy/tnl/vite"; const preview = tnl({ preview: false }); export default {};`,
	} {
		for _, explicit := range []bool{false, true} {
			after, action := editFrameworkConfig([]byte(source), "vite.config.ts", "vite", "web", explicit)
			if after != nil || action == "" {
				t.Fatalf("indirect plugin edited = %s, %q; explicit %t; source %s", after, action, explicit, source)
			}
		}
	}
}

func TestInitFrameworkKeepsShadowedViteFactoryBindingsUnchanged(t *testing.T) {
	for _, source := range []string{
		`import tnl from "@madebyentropy/tnl/vite"; import { defineConfig } from "vite"; const config = defineConfig((tnl) => ({ plugins: [] })); export default config;`,
		`import preview from "@madebyentropy/tnl/vite"; import { defineConfig } from "vite"; const config = defineConfig(async (preview) => ({ plugins: [] })); export default config;`,
		`import tnl from "@madebyentropy/tnl/vite"; import { defineConfig } from "vite"; const config = defineConfig(function(tnl) { return {}; }); export default config;`,
		`import tnl from "@madebyentropy/tnl/vite"; import { defineConfig } from "vite"; const config = defineConfig((tnl) => ({ plugins: [tnl()] })); export default config;`,
	} {
		for _, explicit := range []bool{false, true} {
			after, action := editFrameworkConfig([]byte(source), "vite.config.ts", "vite", "web", explicit)
			if after != nil || action == "" {
				t.Fatalf("shadowed factory edited = %s, %q; explicit %t; source %s", after, action, explicit, source)
			}
		}
	}
}

func TestInitFrameworkKeepsReferencedNextFunctionDeclarationsUnchanged(t *testing.T) {
	for _, source := range []string{
		`const checked = nextConfig("phase-production-build"); export default function nextConfig() { return {}; };`,
		`export default function nextConfig() { return {}; }; const checked = nextConfig("phase-production-build");`,
		`const checked = nextConfig("phase-production-build"); export default async function nextConfig(phase: string) { return { env: { phase } }; };`,
		`import { withTnl } from "@madebyentropy/tnl/next"; const checked = nextConfig("phase-production-build"); export default function nextConfig() { return {}; };`,
	} {
		after, action := editFrameworkConfig([]byte(source), "next.config.ts", "next", "web")
		if after != nil || action == "" {
			t.Fatalf("referenced function edited = %s, %q; source %s", after, action, source)
		}
	}
}

func TestInitFrameworkSelectsAServiceWithoutReplacingOptions(t *testing.T) {
	for _, test := range []struct{ framework, source, want string }{
		{"vite", `import tnl from "@madebyentropy/tnl/vite"; export default { plugins: [tnl()] };`, `tnl({ service: "web" })`},
		{"vite", `import tnl from "@madebyentropy/tnl/vite"; export default { plugins: [tnl({ preview: false })] };`, `preview: false, service: "web"`},
		{"next", `import { withTnl } from "@madebyentropy/tnl/next"; export default withTnl({});`, `withTnl({}, { service: "web" })`},
		{"next", `import { withTnl } from "@madebyentropy/tnl/next"; export default withTnl();`, `withTnl({}, { service: "web" })`},
		{"next", `import { withTnl } from "@madebyentropy/tnl/next"; export default withTnl({},);`, `service: "web"`},
	} {
		after, action := editFrameworkConfig([]byte(test.source), test.framework+".config.ts", test.framework, "web", true)
		if action != "" || !bytes.Contains(after, []byte(test.want)) {
			t.Fatalf("selection = %s, %q", after, action)
		}
		again, action := editFrameworkConfig(after, test.framework+".config.ts", test.framework, "web", true)
		if again != nil || action != "" {
			t.Fatalf("repeat selection = %s, %q", again, action)
		}
	}
}

func FuzzInitFrameworkEdits(f *testing.F) {
	f.Add(`export default { plugins: [] };`, false)
	f.Add(`import { defineConfig } from "vite"; export default defineConfig(() => ({plugins: []}));`, false)
	f.Add(`const config = {}; export default config;`, true)
	f.Add(`export default async (phase) => ({ env: { phase } });`, true)
	f.Add(`import tnl from "@madebyentropy/tnl/vite"; const preview = tnl({ preview: false }); export default { plugins: [preview] };`, false)
	f.Add(`import tnl from "@madebyentropy/tnl/vite"; import { defineConfig } from "vite"; const config = defineConfig((tnl) => ({ plugins: [] })); export default config;`, false)
	f.Add(`const checked = nextConfig(); export default function nextConfig() { return {}; };`, true)
	f.Fuzz(func(t *testing.T, source string, next bool) {
		if len(source) > 8192 {
			t.Skip()
		}
		framework := "vite"
		if next {
			framework = "next"
		}
		path := framework + ".config.ts"
		after, action := editFrameworkConfig([]byte(source), path, framework, "")
		if after == nil {
			return
		}
		if action != "" {
			t.Fatal("partial edit with manual action")
		}
		if _, valid := parseConfigSyntax(after, path); !valid {
			t.Fatal("invalid edited source")
		}
		if again, action := editFrameworkConfig(after, path, framework, ""); again != nil || action != "" {
			t.Fatalf("non-idempotent edit = %s, %q", again, action)
		}
	})
}

func TestInitApplyRefusesFrameworkChangedAfterPlanning(t *testing.T) {
	root := copyInitFixture(t, "vite")
	plan, err := planInit(t.Context(), root)
	if err != nil {
		t.Fatal(err)
	}
	changed := append([]byte("// developer edit\n"), plan.FrameworkSource...)
	if err := os.WriteFile(plan.FrameworkPath, changed, 0o640); err != nil {
		t.Fatal(err)
	}
	result, err := plan.Apply(t.Context(), Options{NoInstall: true})
	if err == nil || !strings.Contains(err.Error(), "changed during initialization") {
		t.Fatalf("result = %+v, err = %v", result, err)
	}
	after, err := os.ReadFile(filepath.Join(root, "vite.config.ts"))
	if err != nil || !bytes.Equal(changed, after) {
		t.Fatalf("developer edit changed: %s, %v", after, err)
	}
}

func TestInitDoesNotReadOrReplaceFrameworkSymlinks(t *testing.T) {
	root := t.TempDir()
	path := filepath.Join(root, "vite.config.ts")
	if err := os.Symlink(filepath.Join(t.TempDir(), "missing-config.ts"), path); err != nil {
		t.Fatal(err)
	}
	plan := Plan{Root: root, Framework: "vite"}
	if err := planFrameworkConfig(&plan, root); err != nil {
		t.Fatal(err)
	}
	if plan.NewFrameworkConfig != nil || len(plan.Actions) == 0 || !strings.Contains(plan.Actions[0], "not a regular file") {
		t.Fatalf("symlink plan = %+v", plan)
	}
	if info, err := os.Lstat(path); err != nil || info.Mode()&os.ModeSymlink == 0 {
		t.Fatalf("symlink changed: %v", err)
	}
}
