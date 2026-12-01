package init

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
)

// the installed SDK's peerDependencies own its supported framework versions.
// inspect only exact installed versions and simple minimums; do not guess what
// a package-manager range, catalog, workspace, or PnP installation resolves to.
func frameworkVersionAction(root, framework string) (string, error) {
	sdk, found, err := installedPackage(root, "@madebyentropy/tnl")
	if err != nil || !found {
		return "", err
	}
	minimum := sdk.PeerDependencies[framework]
	if !strings.HasPrefix(minimum, ">=") {
		return "", nil
	}
	floor, prerelease, ok := exactFrameworkVersion(strings.TrimPrefix(minimum, ">="))
	if !ok || prerelease {
		return "", nil
	}
	installed, found, err := installedPackage(root, framework)
	if err != nil || !found {
		return "", err
	}
	version, prerelease, ok := exactFrameworkVersion(installed.Version)
	if !ok {
		return "", nil
	}
	for i := range version {
		if version[i] > floor[i] {
			return "", nil
		}
		if version[i] < floor[i] {
			break
		}
		if i == len(version)-1 && !prerelease {
			return "", nil
		}
	}
	name := "Vite"
	if framework == "next" {
		name = "Next.js"
	}
	return fmt.Sprintf("The installed %s %d.%d.%d does not meet this SDK's minimum %d.%d.%d. Upgrade the framework deliberately, or start your app normally and use tnl publish PORT.",
		name, version[0], version[1], version[2], floor[0], floor[1], floor[2]), nil
}

func exactFrameworkVersion(value string) ([3]int, bool, bool) {
	core, _, _ := strings.Cut(value, "+")
	core, suffix, _ := strings.Cut(core, "-")
	parts := strings.Split(core, ".")
	var version [3]int
	if len(parts) != len(version) {
		return version, false, false
	}
	for i, part := range parts {
		number, err := strconv.Atoi(part)
		if err != nil || number < 0 || strconv.Itoa(number) != part {
			return version, false, false
		}
		version[i] = number
	}
	return version, suffix != "", true
}

func installedPackage(root, name string) (packageDocument, bool, error) {
	for directory := root; ; directory = filepath.Dir(directory) {
		data, err := readInitFile(filepath.Join(directory, "node_modules", filepath.FromSlash(name), "package.json"))
		if err == nil {
			var document packageDocument
			if err := json.Unmarshal(data, &document); err != nil {
				return packageDocument{}, false, &DetectionError{Message: "Installed package metadata is invalid. Check the app's dependencies, then run tnl init again.", Cause: err}
			}
			return document, true, nil
		}
		if !os.IsNotExist(err) {
			return packageDocument{}, false, err
		}
		if filepath.Dir(directory) == directory {
			return packageDocument{}, false, nil
		}
	}
}

func usesYarnPnP(root string) bool {
	for directory := root; ; directory = filepath.Dir(directory) {
		for _, name := range []string{".pnp.cjs", ".pnp.loader.mjs"} {
			if info, err := os.Stat(filepath.Join(directory, name)); err == nil && !info.IsDir() {
				return true
			}
		}
		if filepath.Dir(directory) == directory {
			return false
		}
	}
}
