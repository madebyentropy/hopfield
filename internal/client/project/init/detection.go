package init

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"slices"
	"strings"

	clientproject "github.com/madebyentropy/tnl/internal/client/project"
)

func initProjectRoot(ctx context.Context, cwd string) (string, error) {
	absolute, err := filepath.Abs(cwd)
	if err != nil {
		return "", err
	}
	worktree, err := clientproject.ResolveWorktree(ctx, absolute)
	if err != nil {
		return "", err
	}
	boundary := absolute
	if worktree.IsGit {
		// compare the starting directory with Git's canonical worktree root.
		if canonical, err := filepath.EvalSymlinks(absolute); err == nil {
			absolute = canonical
		}
		boundary = worktree.Root
	}
	for directory := absolute; ; directory = filepath.Dir(directory) {
		for _, marker := range []string{"package.json", "pyproject.toml"} {
			if info, statErr := os.Stat(filepath.Join(directory, marker)); statErr == nil && !info.IsDir() {
				return directory, nil
			}
		}
		if directory == boundary {
			break
		}
		parent := filepath.Dir(directory)
		if parent == directory || !pathInside(parent, boundary) {
			break
		}
	}
	return absolute, nil
}

func pathInside(path, root string) bool {
	relative, err := filepath.Rel(root, path)
	return err == nil && relative != ".." && !strings.HasPrefix(relative, ".."+string(filepath.Separator))
}

func existingInitConfigs(root string) []string {
	var paths []string
	for _, name := range clientproject.ConfigNames() {
		path := filepath.Join(root, name)
		if info, err := os.Stat(path); err == nil && !info.IsDir() {
			paths = append(paths, path)
		}
	}
	slices.Sort(paths)
	return paths
}

func detectPackageManager(ctx context.Context, root, declared string) (string, error) {
	locks := []struct{ file, manager string }{
		{"pnpm-lock.yaml", "pnpm"}, {"yarn.lock", "yarn"}, {"package-lock.json", "npm"},
		{"npm-shrinkwrap.json", "npm"}, {"bun.lock", "bun"}, {"bun.lockb", "bun"},
	}
	worktree, err := clientproject.ResolveWorktree(ctx, root)
	if err != nil {
		return "", err
	}
	boundary := root
	if worktree.IsGit {
		boundary = worktree.Root
	} else {
		boundary = packageWorkspaceBoundary(root)
	}
	var managers []string
	var sources []string
	for directory := root; ; directory = filepath.Dir(directory) {
		packageManager := ""
		if directory == root {
			packageManager = declared
		} else if data, readErr := readInitFile(filepath.Join(directory, "package.json")); readErr == nil {
			var document packageDocument
			if json.Unmarshal(data, &document) == nil {
				packageManager = document.PackageManager
			}
		}
		if packageManager != "" {
			name, _, _ := strings.Cut(packageManager, "@")
			if !slices.Contains([]string{"pnpm", "npm", "yarn", "bun"}, name) {
				return "", &DetectionError{Message: "Set packageManager in " + RelativePath(root, filepath.Join(directory, "package.json")) + " to pnpm, npm, yarn, or bun, then run tnl init again."}
			}
			sources = append(sources, RelativePath(root, filepath.Join(directory, "package.json"))+" ("+name+")")
			if !slices.Contains(managers, name) {
				managers = append(managers, name)
			}
		}
		for _, lock := range locks {
			if info, statErr := os.Stat(filepath.Join(directory, lock.file)); statErr == nil && !info.IsDir() {
				sources = append(sources, RelativePath(root, filepath.Join(directory, lock.file))+" ("+lock.manager+")")
				if !slices.Contains(managers, lock.manager) {
					managers = append(managers, lock.manager)
				}
			}
		}
		// an explicit declaration owns this package's installer selection.
		// parent lockfiles may belong to unrelated tooling in the same repo.
		if directory == boundary || packageManager != "" {
			break
		}
		parent := filepath.Dir(directory)
		if parent == directory || !pathInside(parent, boundary) {
			break
		}
	}
	if len(managers) == 1 {
		return managers[0], nil
	}
	if len(managers) > 1 {
		return "", &DetectionError{Message: "Conflicting package-manager settings: " + strings.Join(sources, ", ") + ". Keep the intended packageManager and matching lockfile, then run tnl init again."}
	}
	return "", nil
}

func packageWorkspaceBoundary(root string) string {
	boundary := root
	for directory := filepath.Dir(root); ; directory = filepath.Dir(directory) {
		workspace := false
		if info, err := os.Stat(filepath.Join(directory, "pnpm-workspace.yaml")); err == nil && !info.IsDir() {
			workspace = true
		}
		if data, err := readInitFile(filepath.Join(directory, "package.json")); err == nil {
			var document packageDocument
			if json.Unmarshal(data, &document) == nil && len(document.Workspaces) != 0 && string(document.Workspaces) != "null" {
				workspace = true
			}
		}
		if workspace {
			boundary = directory
		}
		parent := filepath.Dir(directory)
		if parent == directory {
			break
		}
	}
	return boundary
}

func detectFramework(root string, config packageDocument) (string, error) {
	// the development command identifies the serving framework even when a
	// different framework is installed for tests or another workspace tool.
	command := strings.Fields(config.Scripts["dev"])
	if len(command) != 0 {
		switch command[0] {
		case "next":
			return "next", nil
		case "vite":
			return "vite", nil
		case "nuxt", "nuxi", "astro":
			return "", &DetectionError{Message: "Automatic setup for " + command[0] + " is not supported yet. Keep its normal development command and publish its listening port with tnl publish PORT."}
		}
	}
	next := hasPackageDependency(config, "next")
	vite := hasPackageDependency(config, "vite")
	if next && vite {
		nextConfigs := frameworkConfigPaths(root, "next")
		viteConfigs := frameworkConfigPaths(root, "vite")
		if len(nextConfigs) != 0 && len(viteConfigs) == 0 {
			return "next", nil
		}
		if len(viteConfigs) != 0 && len(nextConfigs) == 0 {
			return "vite", nil
		}
		return "", &DetectionError{Message: "Both Next.js and Vite were detected. Set the dev script to the framework that serves this app, or add the intended integration manually."}
	}
	if next {
		return "next", nil
	}
	if vite {
		return "vite", nil
	}
	return "", nil
}

func hasPackageDependency(config packageDocument, name string) bool {
	for _, dependencies := range []map[string]string{config.Dependencies, config.DevDependencies, config.OptionalDependencies} {
		if _, found := dependencies[name]; found {
			return true
		}
	}
	return false
}

func initDependencies() []string {
	return []string{"@madebyentropy/tnl"}
}

func packageTypeConfigExists(root string) bool {
	info, err := os.Stat(filepath.Join(root, "tsconfig.json"))
	return err == nil && !info.IsDir()
}
