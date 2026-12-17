package main

import (
	"encoding/json"
	"fmt"
	"io"
	"os"
	"path"
	"path/filepath"
	"regexp"
	"sort"
	"strings"

	"github.com/DeanStr/readyci-cli/pkg/preflightapi"
	"github.com/pelletier/go-toml/v2"
	"gopkg.in/yaml.v3"
)

const setupRuntimeDeclarationLimit = 1 << 20

var setupRuntimeValuePattern = regexp.MustCompile(`^[A-Za-z0-9.,!+_~^<>=|*/ @-]+$`)

// Keep the declaration origins, selected tools and package settings from
// the same pass over the check's command graph.
type setupRuntimeInspection struct {
	yarnLinkDirectories  []string
	yarnWorkspaces       map[string]bool
	npmWorkspaces        []string
	pnpmInstallManifests []string
	pnpmCatalogs         map[string]setupPnpmCatalogs
	npmPeerProjects      []string
	npmDevPolicy         setupNpmDevPolicy
	npmIgnoreScripts     bool
	npmScriptsOverride   bool
	skipDevHooks         bool
	localInstallTargets  []string
	yarnInstallManifests []string
	pnpmRequirement      string
	workspaceFiles       []string
	yarnRequirement      string
	lockOverride         bool
	hookOverride         bool
	uninspectableInputs  []string
	active               map[string]bool
	declarations         []setupRuntimeRequirement
	packageConfigs       []string
	yarnConfigDirs       [][]string
	yarnConfigOverride   bool
	individualLocks      bool
	sourcePaths          []string
}

type setupPackageManifest struct {
	nodePackageManagers
	Engines map[string]string `json:"engines"`
}

func setupRuntimeRequirements(root string, commands []string, selectedRuntimes ...string) ([]setupRuntimeRequirement, []string) {
	var inspection setupRuntimeInspection
	warnings := inspection.inspect(root, commands, nil, selectedRuntimes...)
	return inspection.declarations, warnings
}

func (inspection *setupRuntimeInspection) inspect(root string, commands []string, selected map[string]string, selectedRuntimes ...string) []string {
	active := map[string]bool{}
	inspection.active = active
	inspection.yarnRequirement = selected["yarn"]
	inspection.pnpmRequirement = selected["pnpm"]
	for runtime := range selected {
		active[runtime] = true
	}
	for _, runtime := range selectedRuntimes {
		active[runtime] = true
	}
	scopes, warnings := inspection.declarationScopes(root, commands, active)
	if inspection.hookOverride {
		warnings = append(warnings, "pnpm uses a custom hook file. Confirm the selected pnpmfile and its dependencies are included in the upload.")
	}
	if inspection.lockOverride {
		warnings = append(warnings, "pnpm overrides lockfile selection. Confirm the selected lockfiles are included in the upload.")
	}
	workspace, err := os.OpenRoot(root)
	if err != nil {
		return []string{"runtime declarations could not be inspected within the repository"}
	}
	defer workspace.Close()
	var requirements []setupRuntimeRequirement
	seen := map[setupRuntimeRequirement]bool{}
	add := func(runtime, value, source string) {
		value = strings.TrimSpace(value)
		if value == "" {
			return
		}
		if len(value) > 160 || !setupRuntimeValuePattern.MatchString(value) {
			warnings = append(warnings, "review the unsupported runtime declaration in "+source)
			return
		}
		requirement := setupRuntimeRequirement{Runtime: runtime, Value: value, Source: source}
		if !seen[requirement] {
			requirements = append(requirements, requirement)
			seen[requirement] = true
		}
	}
	for _, scope := range scopes {
		directory := scope.directory
		// A pnpm workspace can have no root package. Its boundary still
		// stops both package lookup and inheritance of manager pins.
		packageRoot := "."
		pnpmWorkspace := false
		if scope.runtimes["pnpm"] {
			if scope.ignoreWorkspace {
				packageRoot = filepath.Clean(directory)
			} else if file, err := setupRuntimeDeclarationPath(workspace, directory, "pnpm-workspace.yaml"); err == nil || !os.IsNotExist(err) {
				packageRoot = filepath.Dir(file)
				pnpmWorkspace = true
			}
		}
		sources := map[string]string{}
		readAt := func(directory, name string, nearest bool) ([]byte, bool) {
			// Version-manager files supply defaults. An explicit configured or
			// workflow selection takes precedence; package compatibility bounds
			// and package-manager integrity declarations remain mandatory.
			if runtime := setupDefaultRuntimeDeclaration(name); runtime != "" && selected[runtime] != "" && selected[runtime] != "installed" {
				return nil, false
			}
			family := map[string]string{".node-version": "node", ".nvmrc": "node", "package.json": "node", "pnpm-workspace.yaml": "node", "go.mod": "go", ".go-version": "go", ".python-version": "python", "pyproject.toml": "python", "rust-toolchain": "rust", "rust-toolchain.toml": "rust", "Cargo.toml": "rust", ".ruby-version": "ruby", ".java-version": "java", "global.json": "dotnet"}[name]
			if !scope.runtimes[family] {
				return nil, false
			}
			names, limit := []string{name}, "."
			if name == "package.json" && scope.runtimes["pnpm"] {
				names, limit = setupPnpmManifestNames, packageRoot
			}
			if !nearest {
				limit = filepath.Clean(directory)
			}
			path, err := setupDeclarationWithin(workspace, directory, limit, names...)
			// Compare every candidate consulted, including missing manifests
			// that could take precedence in the Git index.
			for dir := filepath.Clean(directory); filepath.IsLocal(dir); dir = filepath.Dir(dir) {
				for _, candidate := range names {
					file := filepath.Join(dir, candidate)
					inspection.sourcePaths = appendUniqueString(inspection.sourcePaths, filepath.ToSlash(file))
					if file == path && !os.IsNotExist(err) {
						break
					}
				}
				if dir == filepath.Dir(path) || dir == "." {
					break
				}
			}
			if err != nil {
				if !os.IsNotExist(err) {
					warnings = append(warnings, "runtime declaration could not be inspected within the repository: "+filepath.ToSlash(path))
				}
				return nil, false
			}
			sources[name] = filepath.ToSlash(path)
			// Do not inspect symlinked directories or declarations that are not
			// ordinary repository files. OpenRoot confines subsequent reads.
			if !importManifestExists(root, filepath.Dir(path), filepath.Base(path)) {
				if _, err := workspace.Lstat(path); err == nil || !os.IsNotExist(err) {
					warnings = append(warnings, "runtime declaration is not an inspectable ordinary repository file: "+filepath.ToSlash(path))
				}
				return nil, false
			}
			file, err := workspace.Open(path)
			if err != nil {
				warnings = append(warnings, "runtime declaration could not be read within the repository: "+filepath.ToSlash(path))
				return nil, false
			}
			defer file.Close()
			info, err := file.Stat()
			if err != nil || !info.Mode().IsRegular() {
				return nil, false
			}
			data, err := io.ReadAll(io.LimitReader(file, setupRuntimeDeclarationLimit+1))
			if err != nil || len(data) > setupRuntimeDeclarationLimit {
				warnings = append(warnings, "runtime declaration is unreadable or exceeds the inspection limit: "+filepath.ToSlash(path))
				return nil, false
			}
			return data, true
		}
		read := func(name string) ([]byte, bool) { return readAt(directory, name, true) }
		source := func(name string) string { return sources[name] }
		for _, declaration := range []struct{ path, runtime string }{
			{".go-version", "go"}, {".node-version", "node"}, {".nvmrc", "node"}, {".python-version", "python"},
			{".ruby-version", "ruby"}, {".java-version", "java"}, {"rust-toolchain", "rust"},
		} {
			if data, ok := read(declaration.path); ok {
				var declarations []string
				for _, line := range strings.Split(string(data), "\n") {
					value, _, _ := strings.Cut(line, "#")
					if strings.TrimSpace(value) != "" {
						declarations = append(declarations, value)
					}
				}
				if len(declarations) != 1 {
					warnings = append(warnings, "runtime declaration must contain exactly one value: "+source(declaration.path))
					continue
				}
				add(declaration.runtime, declarations[0], source(declaration.path))
			}
		}
		if data, ok := read("go.mod"); ok {
			for _, line := range strings.Split(string(data), "\n") {
				directive, _, _ := strings.Cut(line, "//")
				fields := strings.Fields(directive)
				if len(fields) > 0 && (fields[0] == "go" || fields[0] == "toolchain") {
					if fields[0] == "toolchain" && selected["go"] != "" && selected["go"] != "installed" {
						continue
					}
					if len(fields) != 2 {
						warnings = append(warnings, "invalid Go runtime declaration in "+source("go.mod"))
						continue
					}
					add("go", fields[1], source("go.mod")+" ("+fields[0]+")")
				}
			}
		}
		for _, declaration := range []struct {
			path, key, runtime string
			tables             []string
		}{
			{"rust-toolchain.toml", "channel", "rust", []string{"toolchain"}}, {"Cargo.toml", "rust-version", "rust", []string{"package", "workspace.package"}},
			{"pyproject.toml", "requires-python", "python", []string{"project"}},
		} {
			if data, ok := read(declaration.path); ok {
				values, err := setupTOMLRuntimeValues(string(data), declaration.tables, declaration.key)
				if err != nil {
					warnings = append(warnings, "runtime declaration requires explicit configuration: "+source(declaration.path)+" ("+declaration.key+")")
				}
				for _, value := range values {
					add(declaration.runtime, value, source(declaration.path)+" ("+declaration.key+")")
				}
			}
		}
		if data, ok := read("package.json"); ok {
			inspection.packageConfigs = appendUniqueString(inspection.packageConfigs, source("package.json"))
			// Development constraints can narrow the owning workspace's
			// explicit pin. Only a packageManager field replaces that pin.
			inheritedName := ""
			addManagers := func(pkg setupPackageManifest) bool {
				explicit := strings.TrimSpace(pkg.PackageManager)
				var manager nodeDevelopmentManager
				var problem string
				if scope.runtimes["npm"] || scope.runtimes["pnpm"] || scope.runtimes["yarn"] {
					manager, problem = pkg.developmentManager()
				}
				name := manager.Name
				if explicit != "" {
					name, _, _ = strings.Cut(explicit, "@")
				}
				if inheritedName != "" && name != inheritedName {
					warnings = append(warnings, "workspace package manager differs from the selected development manager: "+source("package.json"))
					return true
				}
				add("package_manager", explicit, source("package.json")+" (packageManager)")
				origin := source("package.json") + " (devEngines.packageManager)"
				switch {
				case problem != "":
					warnings = append(warnings, problem+": "+origin)
				case manager.Name == "":
					return explicit != ""
				case name != manager.Name:
					warnings = append(warnings, "development package manager differs from packageManager: "+origin)
				default:
					// Each invoked manager must agree, even when another
					// phase uses the declared one in this same directory.
					for _, invoked := range []string{"npm", "pnpm", "yarn"} {
						if scope.runtimes[invoked] && invoked != manager.Name {
							warnings = append(warnings, "development package manager differs from the command "+invoked+": "+origin)
							if !scope.runtimes[manager.Name] {
								return explicit != ""
							}
						}
					}
					// Only an applicable development manager can constrain
					// which workspace pin the selected command inherits.
					inheritedName = manager.Name
					// npm permits an installed version outside an advisory
					// devEngines range. Explicit packageManager pins still apply.
					if manager.Version != "" && !(manager.Name == "npm" && manager.advisory()) {
						add("package_manager", manager.Name+"@"+manager.Version, origin)
					}
				}
				return explicit != ""
			}
			var pkg setupPackageManifest
			if setupDecodePackageManifest(source("package.json"), data, &pkg) == nil {
				add("node", pkg.Engines["node"], source("package.json")+" (engines.node)")
				resolved := addManagers(pkg)
				// Workspace ownership and package engines are separate. Inherit
				// a manager pin only from an ancestor that owns this package.
				packageDir := filepath.Dir(source("package.json"))
				for current := packageDir; !scope.ignoreWorkspace && current != packageRoot && current != "."; {
					// pnpm only inherits from the nearest pnpm workspace.
					// Modern Yarn stops at a project's own lockfile.
					if scope.runtimes["pnpm"] {
						if !pnpmWorkspace {
							break
						}
						current = packageRoot
					} else {
						if scope.runtimes["yarn"] && !preflightapi.RuntimeRequirementImplies(inspection.yarnRequirement, "<2") && inspection.recordPackageInput(root, current, "yarn.lock") {
							break
						}
						current = filepath.Dir(current)
					}
					parentData, ok := readAt(current, "package.json", false)
					if !ok {
						continue
					}
					var parent struct {
						setupPackageManifest
						Workspaces workspacePatterns `json:"workspaces"`
					}
					if setupDecodePackageManifest(source("package.json"), parentData, &parent) != nil {
						warnings = append(warnings, "invalid package runtime declaration: "+source("package.json"))
						break
					}
					// An owning manifest affects package selection even
					// when neither package needs to inherit a manager.
					patterns := []string(parent.Workspaces)
					if scope.runtimes["npm"] {
						patterns = setupNpmWorkspacePatterns(cleanWorkspacePatterns(patterns))
					} else if scope.runtimes["yarn"] {
						version := inspection.yarnRequirement
						if version == "" || version == "installed" {
							version = parent.yarnVersion()
						}
						patterns = yarnWorkspacePatterns(cleanWorkspacePatterns(patterns), version)
					}
					// npm and Yarn resolve ownership from package.json. A
					// pnpm-only workspace cannot select their manager pins.
					if scope.runtimes["pnpm"] || !scope.runtimes["npm"] && !scope.runtimes["yarn"] {
						if workspaceData, ok := readAt(current, "pnpm-workspace.yaml", false); ok {
							pnpm, err := parsePnpmWorkspacePatterns(workspaceData)
							if err != nil {
								warnings = append(warnings, "invalid package-manager workspace declaration: "+source("pnpm-workspace.yaml"))
								break
							}
							if scope.runtimes["pnpm"] {
								patterns = pnpm
							} else {
								patterns = append(patterns, pnpm...)
							}
						}
					}
					patterns = cleanWorkspacePatterns(patterns)
					if !setupRuntimeWorkspacePatternsSupported(patterns) {
						warnings = append(warnings, "package-manager workspace patterns require explicit configuration: "+source("package.json")+" (workspaces) or pnpm-workspace.yaml")
						break
					}
					rel, err := filepath.Rel(current, packageDir)
					if err == nil && workspacePatternsInclude(patterns, filepath.ToSlash(rel), scope.runtimes["npm"]) {
						inspection.packageConfigs = appendUniqueString(inspection.packageConfigs, source("package.json"))
						if workspace := source("pnpm-workspace.yaml"); workspace == filepath.ToSlash(filepath.Join(current, "pnpm-workspace.yaml")) {
							inspection.packageConfigs = appendUniqueString(inspection.packageConfigs, workspace)
						}
						if !resolved && parent.hasManager() {
							resolved = addManagers(parent.setupPackageManifest)
						}
					}
				}
			} else {
				warnings = append(warnings, "invalid package runtime declaration: "+source("package.json"))
			}
		}
		if data, ok := read("global.json"); ok {
			var global struct {
				SDK struct {
					Version string `json:"version"`
				} `json:"sdk"`
			}
			if json.Unmarshal(data, &global) == nil {
				add("dotnet", global.SDK.Version, source("global.json")+" (sdk.version)")
			}
		}
	}
	sort.Slice(requirements, func(i, j int) bool {
		// Apply explicit pins before development constraints across all
		// command scopes, regardless of traversal order.
		left := strings.HasSuffix(requirements[i].Source, "(devEngines.packageManager)")
		right := strings.HasSuffix(requirements[j].Source, "(devEngines.packageManager)")
		if left != right {
			return !left
		}
		return fmt.Sprint(requirements[i]) < fmt.Sprint(requirements[j])
	})
	inspection.declarations = requirements
	return uniqueStrings(warnings)
}

// Keep the JSON field names and custom decoders for package manager pins.
func setupDecodePackageManifest(path string, data []byte, pkg any) error {
	if filepath.Ext(path) == ".yaml" {
		var values map[string]any
		if err := yaml.Unmarshal(data, &values); err != nil {
			return err
		}
		encoded, err := json.Marshal(values)
		if err != nil {
			return err
		}
		data = encoded
	}
	return json.Unmarshal(data, pkg)
}

func setupRuntimeWorkspacePatternsSupported(patterns []string) bool {
	for _, pattern := range patterns {
		// The repository matcher supports path globs, ** and exclusions. It
		// does not implement brace expansion, extglobs, escaped glob syntax
		// or POSIX classes such as [[:alpha:]] accepted by npm.
		if strings.ContainsAny(pattern, "{}()\\") || strings.Contains(pattern, "[:") {
			return false
		}
		if _, err := path.Match(strings.TrimPrefix(pattern, "!"), ""); err != nil {
			return false
		}
	}
	return true
}

func setupDefaultRuntimeDeclaration(name string) string {
	switch name {
	case ".nvmrc", ".node-version":
		return "node"
	case ".go-version":
		return "go"
	case ".python-version":
		return "python"
	case "rust-toolchain", "rust-toolchain.toml":
		return "rust"
	case ".ruby-version":
		return "ruby"
	case ".java-version":
		return "java"
	default:
		return ""
	}
}

// Parse only the supported declaration tables and string fields. Unrelated
// tool settings do not become runtime policy, and a recognized unsupported
// value is an explicit error rather than a disappearing requirement.
func setupTOMLRuntimeValues(data string, tables []string, key string) ([]string, error) {
	var document map[string]any
	if err := toml.Unmarshal([]byte(data), &document); err != nil {
		return nil, err
	}
	var values []string
	for _, table := range tables {
		current := document
		found := true
		for _, part := range strings.Split(table, ".") {
			nested, exists := current[part]
			if !exists {
				found = false
				break
			}
			var ok bool
			current, ok = nested.(map[string]any)
			if !ok {
				return nil, fmt.Errorf("runtime declaration table %s must be an object", table)
			}
		}
		if !found {
			continue
		}
		raw, exists := current[key]
		if !exists {
			continue
		}
		value, ok := raw.(string)
		if !ok {
			return nil, fmt.Errorf("runtime declaration %s.%s must be a literal string", table, key)
		}
		values = append(values, value)
	}
	return values, nil
}
