package init

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"
)

func TestRunInitInstallPreservesCommandContextCancellation(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	go func() {
		time.Sleep(20 * time.Millisecond)
		cancel()
	}()
	err := runInitInstall(ctx, t.TempDir(), []string{"sh", "-c", "exec sleep 30"})
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("install error = %v", err)
	}
}

func TestInitDoesNotChooseAPackageManagerWhenLockfilesConflict(t *testing.T) {
	root := copyInitFixture(t, "next")
	if err := os.WriteFile(filepath.Join(root, "package-lock.json"), []byte("{}\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	plan, err := planInit(t.Context(), root)
	if err != nil {
		t.Fatal(err)
	}
	if !plan.InstallBlocked || len(plan.Actions) == 0 || !strings.Contains(plan.Actions[0], "run tnl init again") {
		t.Fatalf("plan = %#v", plan)
	}
}

func TestInitDetectsPackageManagerFromWorkspaceAncestor(t *testing.T) {
	workspace := t.TempDir()
	root := filepath.Join(workspace, "apps", "web")
	if err := os.MkdirAll(root, 0o700); err != nil {
		t.Fatal(err)
	}
	for path, data := range map[string]string{
		filepath.Join(workspace, "package.json"):   `{"packageManager":"pnpm@10","workspaces":["apps/*"]}`,
		filepath.Join(workspace, "pnpm-lock.yaml"): "lockfileVersion: '9.0'\n",
		filepath.Join(root, "package.json"):        `{"dependencies":{"vite":"8.2.2"}}`,
	} {
		if err := os.WriteFile(path, []byte(data), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	plan, err := planInit(t.Context(), root)
	if err != nil {
		t.Fatal(err)
	}
	if plan.PackageManager != "pnpm" || plan.Root != root {
		t.Fatalf("plan = %#v", plan)
	}
}

func TestInitExplicitPackageManagerDoesNotInheritUnrelatedParentLocks(t *testing.T) {
	workspace := t.TempDir()
	root := filepath.Join(workspace, "apps", "web")
	if err := os.MkdirAll(root, 0o700); err != nil {
		t.Fatal(err)
	}
	for path, source := range map[string]string{
		filepath.Join(workspace, "package.json"):   `{"packageManager":"pnpm@12","workspaces":["apps/*"]}`,
		filepath.Join(workspace, "pnpm-lock.yaml"): "lockfileVersion: '9.0'\n",
		filepath.Join(root, "package.json"):        `{"packageManager":"npm@11","scripts":{"dev":"vite"},"devDependencies":{"vite":"8"}}`,
	} {
		if err := os.WriteFile(path, []byte(source), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	plan, err := planInit(t.Context(), root)
	if err != nil || plan.InstallBlocked || plan.PackageManager != "npm" {
		t.Fatalf("explicit package manager = %+v, %v", plan, err)
	}
}

func TestInitRestoresDeclaredDependenciesWithoutReplacingTheirRanges(t *testing.T) {
	root := t.TempDir()
	const source = `{"packageManager":"pnpm@12","scripts":{"dev":"vite"},"devDependencies":{"vite":"^8.0.0","@madebyentropy/tnl":"~1.0.0"}}`
	if err := os.WriteFile(filepath.Join(root, "package.json"), []byte(source), 0o600); err != nil {
		t.Fatal(err)
	}
	plan, err := planInit(t.Context(), root)
	if err != nil || !plan.RestoreDependencies || len(plan.MissingPackages) != 0 {
		t.Fatalf("restore plan = %+v, %v", plan, err)
	}
	install := plan.PackageInstall(false)
	if install.Manual || !slices.Equal(install.args, []string{"pnpm", "install"}) {
		t.Fatalf("restore command = %+v", install)
	}
	if manual := plan.PackageInstall(true); !manual.Manual || manual.Command != "pnpm install" {
		t.Fatalf("no-install recovery = %+v", manual)
	}
	if data, err := os.ReadFile(filepath.Join(root, "package.json")); err != nil || string(data) != source {
		t.Fatalf("declared ranges changed: %s, %v", data, err)
	}
}

func TestInitDoesNotRequireNodeModulesForYarnPnP(t *testing.T) {
	root := t.TempDir()
	for name, source := range map[string]string{
		"package.json": `{"packageManager":"yarn@4","devDependencies":{"@madebyentropy/tnl":"~1.0.0"}}`,
		".pnp.cjs":     "// Yarn owns package resolution\n",
	} {
		if err := os.WriteFile(filepath.Join(root, name), []byte(source), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	plan, err := planInit(t.Context(), root)
	if err != nil || plan.RestoreDependencies || plan.PackageInstall(false).Command != "" {
		t.Fatalf("PnP plan = %+v, %v", plan, err)
	}
	if command := packageInstallCommand("yarn", []string{"@madebyentropy/tnl"}); !slices.Equal(command, []string{"yarn", "add", "--dev", "@madebyentropy/tnl"}) {
		t.Fatalf("Yarn command = %v", command)
	}
}
