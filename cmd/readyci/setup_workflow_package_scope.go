package main

import (
	"bytes"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"github.com/DeanStr/readyci-cli/pkg/preflightapi"

	"gopkg.in/yaml.v3"
)

func (pkg nodePackageManagers) yarnVersion() string {
	if version, ok := strings.CutPrefix(pkg.PackageManager, "yarn@"); ok {
		version, _, _ = strings.Cut(version, "+")
		return version
	}
	if manager, problem := pkg.developmentManager(); problem == "" && manager.Name == "yarn" && !manager.advisory() {
		return manager.Version
	}
	return ""
}

func yarnWorkspacePatterns(patterns []string, version string) []string {
	if preflightapi.RuntimeRequirementImplies(version, "<2") {
		return classicYarnWorkspacePatterns(patterns)
	}
	return patterns
}

// During generation the plan may not yet have a Yarn pin. Consult
// declarations in the selected package and its owning workspace only.
func setupYarnScriptRequirement(root, dir, selected string) string {
	if selected != "" && selected != "installed" {
		return selected
	}
	project := filepath.Clean(dir)
	for current := project; filepath.IsLocal(current); current = filepath.Dir(current) {
		data, ok := setupReadRepositoryFile(root, filepath.Join(current, "package.json"))
		var pkg nodePackageJSON
		if ok && json.Unmarshal(data, &pkg) == nil {
			version := pkg.yarnVersion()
			rel, err := filepath.Rel(current, project)
			if version != "" && (current == project || err == nil && workspacePatternsInclude(yarnWorkspacePatterns(pkg.Workspaces, version), filepath.ToSlash(rel), false)) {
				return version
			}
		}
		if current == "." || importManifestExists(root, current, "yarn.lock") {
			break
		}
	}
	return selected
}

func (inspection *setupRuntimeInspection) recordPackageInput(root, directory, name string) bool {
	path := filepath.ToSlash(filepath.Join(directory, name))
	inspection.sourcePaths = appendUniqueString(inspection.sourcePaths, path)
	if err := setupRegularInput(root, directory, name); err != nil {
		if os.IsNotExist(err) {
			return false
		}
		inspection.uninspectableInputs = appendUniqueString(inspection.uninspectableInputs, path)
	} else {
		inspection.packageConfigs = appendUniqueString(inspection.packageConfigs, path)
	}
	return true
}

// Yarn can delegate to an executable relative to the declaring file.
func (inspection *setupRuntimeInspection) recordYarnConfig(root, dir, name string, modern bool) (exists, environmentConfigured bool) {
	if !inspection.recordPackageInput(root, dir, name) {
		return false, false
	}
	config := filepath.Join(dir, name)
	data, ok := setupReadRepositoryFile(root, config)
	if !ok {
		inspection.uninspectableInputs = appendUniqueString(inspection.uninspectableInputs, filepath.ToSlash(config))
		return true, environmentConfigured
	}
	var launcher string
	var inputs []string
	var optional []string
	if modern {
		var settings struct {
			Path        string   `yaml:"yarnPath"`
			Ignore      bool     `yaml:"ignorePath"`
			Plugins     []any    `yaml:"plugins"`
			Environment []string `yaml:"injectEnvironmentFiles"`
		}
		ok = yaml.Unmarshal(data, &settings) == nil
		environmentConfigured = settings.Environment != nil
		// Inspect paths only. Environment file contents are private.
		for _, file := range settings.Environment {
			path, mayBeAbsent := strings.CutSuffix(file, "?")
			if mayBeAbsent {
				optional = append(optional, path)
			} else {
				inputs = append(inputs, path)
			}
		}
		for _, plugin := range settings.Plugins {
			if obj, object := plugin.(map[string]any); object {
				plugin = obj["path"]
			}
			path, valid := plugin.(string)
			if !valid || path == "" {
				ok = false
				continue
			}
			inputs = append(inputs, path)
		}
		if !settings.Ignore {
			launcher = settings.Path
		}
	} else {
		for _, line := range strings.Split(string(data), "\n") {
			fields := strings.Fields(line)
			if len(fields) == 0 || strings.Trim(fields[0], "\"'") != "yarn-path" {
				continue
			}
			value := strings.TrimSpace(strings.TrimPrefix(strings.TrimSpace(line), fields[0]))
			ok = yaml.Unmarshal([]byte(value), &launcher) == nil && launcher != ""
			if !ok {
				break
			}
		}
	}
	if launcher != "" {
		inputs = append(inputs, launcher)
	}
	required := len(inputs)
	for index, input := range append(inputs, optional...) {
		path := filepath.Join(dir, input)
		if input == "" || filepath.IsAbs(input) || !filepath.IsLocal(path) || strings.Contains(input, "$") {
			ok = false
			continue
		}
		if !inspection.recordPackageInput(root, filepath.Dir(path), filepath.Base(path)) && index < required {
			inspection.uninspectableInputs = appendUniqueString(inspection.uninspectableInputs, filepath.ToSlash(path))
		}
	}
	if !ok {
		inspection.uninspectableInputs = appendUniqueString(inspection.uninspectableInputs, filepath.ToSlash(config))
	}
	return true, environmentConfigured
}

var setupPnpmManifestNames = []string{"package.json", "package.json5", "package.yaml"}

// Record the first available pnpm manifest plus all higher-priority
// candidates that might be present only in the Git index.
func (inspection *setupRuntimeInspection) selectPnpmManifest(root, directory string) string {
	for _, name := range setupPnpmManifestNames {
		if inspection.recordPackageInput(root, directory, name) {
			return filepath.Join(directory, name)
		}
	}
	return ""
}

func (inspection *setupRuntimeInspection) recordInstallLock(root, directory string, locks []string) {
	// Include missing higher-priority candidates in staged comparisons.
	for _, lock := range locks {
		if inspection.recordPackageInput(root, directory, lock) {
			break
		}
	}
}

func npmWorkspaceMembers(root, owner string) ([]setupScriptPackage, bool) {
	manifest := filepath.Join(owner, "package.json")
	members := setupRuntimeInspection{npmWorkspaces: []string{manifest}}
	paths, ok := members.collectWorkspaceMembers(root, manifest, false, true)
	if !ok || len(members.uninspectableInputs) != 0 {
		return nil, false
	}
	var packages []setupScriptPackage
	for _, path := range paths {
		if path == manifest {
			continue
		}
		pkg, ok := setupReadScriptPackage(root, path)
		if !ok {
			return nil, false
		}
		packages = append(packages, pkg)
	}
	return packages, true
}

// A single npm workspace selector changes the script directory while
// configuration still comes from the owning project.
func (inspection *setupRuntimeInspection) npmWorkspaceUnknown(root, owner string, selection *setupPackageSelection) bool {
	if selection.IgnoreWorkspace {
		return true
	}
	packages, known := npmWorkspaceMembers(root, owner)
	if !known {
		return true
	}
	var selected string
	target := filepath.Join(selection.Directory, selection.NpmWorkspace)
	for _, pkg := range packages {
		dir := filepath.Dir(pkg.manifest)
		name := pkg.Name
		if name == "" {
			name = filepath.Base(dir)
			if parent := filepath.Base(filepath.Dir(dir)); strings.HasPrefix(parent, "@") {
				name = parent + "/" + name
			}
		}
		if name == selection.NpmWorkspace || target == dir || filepath.Dir(dir) == target {
			if selected != "" {
				return true
			}
			selected = dir
		}
	}
	if selected == "" {
		return true
	}
	inspection.recordPackageInput(root, owner, "package.json")
	selection.Directory = selected
	selection.ExplicitDirectory = false
	return false
}

func setupPnpmManifestVersion(root, manifest string) string {
	var pkg nodePackageManagers
	data, ok := setupReadRepositoryFile(root, manifest)
	if !ok || setupDecodePackageManifest(manifest, data, &pkg) != nil {
		return ""
	}
	if version, ok := strings.CutPrefix(pkg.PackageManager, "pnpm@"); ok {
		version, _, _ = strings.Cut(version, "+")
		return version
	}
	if manager, problem := pkg.developmentManager(); problem == "" && manager.Name == "pnpm" && !manager.advisory() {
		return manager.Version
	}
	return ""
}

func (inspection *setupRuntimeInspection) packageSelectionUnknown(root string, requested *setupPackageSelection, manager string, shell setupShell) bool {
	if requested.AllNpmWorkspaces {
		return true
	}
	selection := *requested
	directory := selection.Directory
	targets := selection.LocalDependencies
	if selection.GlobalInstall {
		// Global installation of a local directory reads its manifest
		// without using the invoking project's installation lock.
		targets = []string{directory}
	}
	for _, dir := range targets {
		if setupLocalPackageArchive(dir) {
			if !inspection.recordPackageInput(root, filepath.Dir(dir), filepath.Base(dir)) {
				return true
			}
			continue
		}
		if !inspection.recordPackageInput(root, dir, "package.json") {
			return true
		}
		inspection.localInstallTargets = appendUniqueString(inspection.localInstallTargets, filepath.Join(dir, "package.json"))
	}
	if selection.GlobalInstall {
		return false
	}
	if manager == "yarn" {
		// Modern Yarn stops at the nearest lock. Classic follows the
		// owning workspace. If the check allows both, inspect both.
		if !preflightapi.RuntimeRequirementImplies(inspection.yarnRequirement, "<2") {
			// With no lockfile Yarn uses the highest manifest it encountered.
			owner := ""
			for dir := filepath.Clean(directory); filepath.IsLocal(dir); dir = filepath.Dir(dir) {
				if inspection.recordPackageInput(root, dir, "yarn.lock") {
					inspection.recordPackageInput(root, dir, "package.json")
					owner = dir
					break
				}
				if inspection.recordPackageInput(root, dir, "package.json") {
					owner = dir
				}
				if dir == "." {
					break
				}
			}
			// Modern Yarn can dispatch a unique colon-named script from any workspace.
			if (selection.ReadsWorkspace || selection.YarnGlobalScript != "") && owner != "" {
				manifest := filepath.Join(owner, "package.json")
				inspection.addYarnWorkspace(manifest)
				if len(selection.InstallLocks) > 0 {
					inspection.yarnInstallManifests = appendUniqueString(inspection.yarnInstallManifests, manifest)
				}
			}
		}
		if preflightapi.RuntimeRequirementImplies(inspection.yarnRequirement, ">=2") {
			return false
		}
		for _, path := range selection.YarnRCFiles {
			if exists, _ := inspection.recordYarnConfig(root, filepath.Dir(path), filepath.Base(path), false); !exists {
				inspection.uninspectableInputs = appendUniqueString(inspection.uninspectableInputs, filepath.ToSlash(path))
			}
		}
		if !selection.ReadsWorkspace {
			return false
		}
		workspace, err := os.OpenRoot(root)
		if err != nil {
			return true
		}
		defer workspace.Close()
		dirs, ok := inspection.packageConfigurationDirectories(root, workspace, manager, selection)
		if !ok {
			return true
		}
		owner := dirs[len(dirs)-1]
		manifest := filepath.Join(owner, "package.json")
		inspection.workspaceFiles = appendUniqueString(inspection.workspaceFiles, manifest)
		if len(selection.InstallLocks) > 0 {
			inspection.yarnInstallManifests = appendUniqueString(inspection.yarnInstallManifests, manifest)
		}
		inspection.recordInstallLock(root, owner, selection.InstallLocks)
		return false
	}
	if manager == "npx" {
		manager = "npm"
	}
	if manager != "npm" && manager != "pnpm" {
		return false
	}
	// Lockfile overrides do not change the project's runtime declarations.
	unknownKey := func(key string) bool {
		if strings.EqualFold(key, "npm_config_ignore_scripts") {
			// Environment tracking retains names only. An override may
			// re-enable scripts disabled by the project's .npmrc.
			inspection.npmScriptsOverride = true
			return false
		}
		if setupNpmDevEnvironmentKey(key) {
			// Overrides can enable hooks without changing the package directory.
			inspection.npmDevPolicy.environmentOverride = manager == "npm"
			return false
		}
		if manager == "pnpm" && setupPnpmHookEnvironmentKey(key) {
			selection.HookOverride = true
			return false
		}
		if setupLockfileEnvironmentKey(key) {
			selection.LockOverride = true
			return false
		}
		return setupPackageSelectionEnvironmentKey(key)
	}
	if shell.incomplete || slices.ContainsFunc(shell.environment, unknownKey) {
		return true
	}
	workspace, err := os.OpenRoot(root)
	if err != nil {
		return true
	}
	defer workspace.Close()
	directories, ok := inspection.packageConfigurationDirectories(root, workspace, manager, selection)
	if !ok {
		return true
	}
	if manager == "pnpm" {
		// Directory discovery has already stopped at the nearest workspace.
		// Keep script inspection inside that boundary as well.
		requested.PnpmManifest = inspection.selectPnpmManifest(root, directories[0])
		// Generation visits commands before merging their declarations.
		// Keep an inferred pin local to generation. A saved "installed"
		// requirement can run a different manager from the manifest.
		selected := inspection.pnpmRequirement
		if selected == "" {
			defer func() { inspection.pnpmRequirement = selected }()
			inspection.pnpmRequirement = setupPnpmManifestVersion(root, requested.PnpmManifest)
		}
	}
	if manager == "pnpm" && len(directories) > 1 {
		member, owner := directories[0], directories[1]
		manifest := filepath.Join(owner, "pnpm-workspace.yaml")
		data, readable := setupReadRepositoryFile(root, manifest)
		patterns, err := parsePnpmWorkspacePatterns(data)
		if !readable || err != nil || !setupRuntimeWorkspacePatternsSupported(patterns) {
			return true
		}
		rel, err := filepath.Rel(owner, member)
		if err != nil {
			return true
		}
		if workspacePatternsInclude(patterns, filepath.ToSlash(rel), false) {
			if inspection.pnpmRequirement == "" {
				inspection.pnpmRequirement = setupPnpmManifestVersion(root, inspection.selectPnpmManifest(root, owner))
			}
		} else {
			// pnpm 11.29 treats nonmembers independently. Earlier
			// versions can still use the ancestor's lock and hooks.
			if preflightapi.RuntimeRequirementImplies(inspection.pnpmRequirement, ">=11.29.0") {
				inspection.packageConfigs = appendUniqueString(inspection.packageConfigs, filepath.ToSlash(manifest))
				directories = directories[:1]
			} else if !preflightapi.RuntimeRequirementImplies(inspection.pnpmRequirement, "<=11.20.0") {
				// Inspect the whole independent project as well. This
				// explicit selection cannot recurse into another workspace.
				independent := selection
				independent.Directory = member
				independent.IgnoreWorkspace = true
				if inspection.packageSelectionUnknown(root, &independent, manager, shell) {
					return true
				}
			}
		}
	}
	lockDir := directories[len(directories)-1]
	if selection.PnpmImplicitInstall {
		// pnpm 11 verifies dependencies before running scripts and exec.
		// A fresh checkout can trigger the entire installation lifecycle.
		enabled := !preflightapi.RuntimeRequirementImplies(inspection.pnpmRequirement, "<11")
		if data, ok := setupReadRepositoryFile(root, filepath.Join(lockDir, "pnpm-workspace.yaml")); ok {
			var config struct {
				Verify any `yaml:"verifyDepsBeforeRun"`
			}
			if yaml.Unmarshal(data, &config) != nil {
				return true
			}
			switch config.Verify {
			case false, "false", "warn", "error", "prompt":
				enabled = false
			case true, "install":
				enabled = true
			}
		}
		requested.PnpmImplicitInstall = enabled
		selection.PnpmImplicitInstall = enabled
		if enabled {
			selection.ReadsWorkspace = !selection.IgnoreWorkspace
			selection.InstallLocks = nodeLockfileNames("pnpm")
			requested.ReadsWorkspace = selection.ReadsWorkspace
		}
	}
	if selection.NpmWorkspace != "" && inspection.npmWorkspaceUnknown(root, lockDir, requested) {
		return true
	}
	if selection.ReadsWorkspace {
		manifest := "package.json"
		if manager == "pnpm" {
			manifest = "pnpm-workspace.yaml"
		}
		path := filepath.Join(lockDir, manifest)
		inspection.workspaceFiles = appendUniqueString(inspection.workspaceFiles, path)
		if manager == "npm" {
			inspection.npmWorkspaces = appendUniqueString(inspection.npmWorkspaces, path)
		}
	}
	// pnpm 11 keeps registry settings in .npmrc but reads installation
	// policy from the workspace. A range spanning both versions needs
	// both source views, each with its own hook and lock selection.
	if manager == "pnpm" {
		if !preflightapi.RuntimeRequirementImplies(inspection.pnpmRequirement, "<11") && inspection.packageConfigUnknown(root, workspace, directories, selection, manager, true) {
			return true
		}
		if preflightapi.RuntimeRequirementImplies(inspection.pnpmRequirement, ">=11") {
			return false
		}
	}
	return inspection.packageConfigUnknown(root, workspace, directories, selection, manager, false)
}

func (inspection *setupRuntimeInspection) packageConfigUnknown(root string, workspace *os.Root, directories []string, selection setupPackageSelection, manager string, modernPnpm bool) bool {
	lockDir := directories[len(directories)-1]
	// A pnpm workspace may opt out of the shared lock. Treat custom
	// lockfile locations as uncertain instead of reviewing the wrong file.
	unknownSetting := func(key, value string) bool {
		if manager == "npm" {
			inspection.npmDevPolicy.set(strings.TrimSuffix(strings.TrimSpace(key), "[]"), strings.TrimSpace(value))
			if strings.TrimSpace(key) == "ignore-scripts" {
				inspection.npmIgnoreScripts = strings.TrimSpace(value) == "true"
			}
		}
		if manager == "npm" && selection.LegacyPeers == "" && strings.TrimSpace(key) == "legacy-peer-deps" {
			selection.LegacyPeers = strings.TrimSpace(value)
		}
		if manager == "pnpm" {
			setting := strings.ToLower(strings.ReplaceAll(strings.TrimSpace(key), "-", ""))
			switch setting {
			case "pnpmfile", "pnpmfile[]", "globalpnpmfile":
				selection.HookOverride = true
			case "ignorepnpmfile":
				if !selection.IgnoreHooksSet {
					selection.IgnoreHooks = strings.TrimSpace(value) == "true"
				}
			case "lockfiledir":
				selection.LockOverride = true
			case "gitbranchlockfile":
				if strings.TrimSpace(value) != "false" {
					selection.LockOverride = true
				}
			case "sharedworkspacelockfile":
				switch strings.TrimSpace(value) {
				case "false":
					// A recursive install can need sibling projects' locks too.
					if len(selection.InstallLocks) > 0 {
						inspection.individualLocks = true
					}
					lockDir = directories[0]
				case "true":
					lockDir = directories[len(directories)-1]
				default:
					return true
				}
			}
		}
		return setupPackageSelectionConfigKey(key)
	}
	configFiles := []string{".npmrc"}
	if manager == "pnpm" {
		configFiles = append(configFiles, "pnpm-workspace.yaml")
	}
	for _, dir := range directories {
		workspacePatches, workspaceOverrides := true, true
		if manager == "pnpm" {
			manifest := inspection.selectPnpmManifest(root, dir)
			// Through pnpm 10 a root manifest's patch map takes
			// precedence over workspace YAML. pnpm 11 ignores that field.
			if dir == lockDir && manifest != "" && len(selection.InstallLocks) > 0 && !modernPnpm {
				var pkg struct {
					Pnpm struct {
						Patches   any               `json:"patchedDependencies"`
						Overrides map[string]string `json:"overrides"`
					} `json:"pnpm"`
				}
				data, ok := setupReadRepositoryFile(root, manifest)
				if !ok || setupDecodePackageManifest(manifest, data, &pkg) != nil {
					return true
				}
				if pkg.Pnpm.Overrides != nil {
					if !inspection.recordDependencyGroup(root, dir, pkg.Pnpm.Overrides, &inspection.localInstallTargets) {
						return true
					}
					workspaceOverrides = false
				}
				if pkg.Pnpm.Patches != nil {
					if !inspection.recordPnpmPatches(root, dir, pkg.Pnpm.Patches) {
						return true
					}
					workspacePatches = false
				}
			}
			if manifest != "" && len(selection.InstallLocks) > 0 && (selection.ReadsWorkspace || selection.IgnoreWorkspace) {
				inspection.pnpmInstallManifests = appendUniqueString(inspection.pnpmInstallManifests, manifest)
			}
		}
		for _, configFile := range configFiles {
			name := filepath.Join(dir, configFile)
			inspection.sourcePaths = appendUniqueString(inspection.sourcePaths, filepath.ToSlash(name))
			data, readable := setupReadRepositoryFile(root, name)
			if !readable {
				if _, err := workspace.Lstat(name); !os.IsNotExist(err) {
					return true
				}
				continue
			}
			inspection.packageConfigs = appendUniqueString(inspection.packageConfigs, filepath.ToSlash(name))
			if configFile == "pnpm-workspace.yaml" {
				var values map[string]any
				if yaml.Unmarshal(data, &values) != nil {
					return true
				}
				if patches, exists := values["patchedDependencies"]; exists && workspacePatches && dir == lockDir && len(selection.InstallLocks) > 0 {
					if !inspection.recordPnpmPatches(root, dir, patches) {
						return true
					}
				}
				if raw, exists := values["overrides"]; exists && workspaceOverrides && dir == lockDir && len(selection.InstallLocks) > 0 {
					entries, ok := raw.(map[string]any)
					if !ok {
						return true
					}
					deps := map[string]string{}
					for key, v := range entries {
						if value, ok := v.(string); ok {
							deps[key] = value
						}
					}
					if !inspection.recordDependencyGroup(root, dir, deps, &inspection.localInstallTargets) {
						return true
					}
				}
				for key, value := range values {
					if unknownSetting(key, fmt.Sprint(value)) {
						return true
					}
				}
				continue
			}
			if modernPnpm {
				continue
			}
			for _, line := range strings.Split(string(data), "\n") {
				key, value, _ := strings.Cut(strings.TrimSpace(line), "=")
				if unknownSetting(key, value) {
					return true
				}
			}
		}
	}
	if manager == "npm" && selection.ReadsWorkspace && selection.LegacyPeers != "true" {
		inspection.npmPeerProjects = appendUniqueString(inspection.npmPeerProjects, filepath.Join(lockDir, "package.json"))
		for _, target := range selection.LocalDependencies {
			inspection.npmPeerProjects = appendUniqueString(inspection.npmPeerProjects, filepath.Join(target, "package.json"))
		}
	}
	if manager == "pnpm" && !selection.IgnoreHooks {
		// pnpm loads the project hook even for script commands. Newer
		// releases prefer the ES module when both formats are present.
		if selection.HookOverride {
			inspection.hookOverride = true
		} else {
			hookDirs := []string{lockDir}
			// Older recursive installs also load the workspace hook when
			// the invoking member has its own lockfile.
			if selection.ReadsWorkspace && !selection.PnpmImplicitInstall && !preflightapi.RuntimeRequirementImplies(inspection.pnpmRequirement, ">=11.29.0") {
				hookDirs = appendUniqueString(hookDirs, directories[len(directories)-1])
			}
			for _, dir := range hookDirs {
				if !modernPnpm || !inspection.recordPackageInput(root, dir, ".pnpmfile.mjs") {
					inspection.recordPackageInput(root, dir, ".pnpmfile.cjs")
				}
			}
		}
	}
	if manager == "pnpm" && selection.LockOverride && len(selection.InstallLocks) > 0 {
		inspection.lockOverride = true
	} else {
		inspection.recordInstallLock(root, lockDir, selection.InstallLocks)
	}
	return false
}

// Patch paths are relative to the workspace configuration, independent
// of the directory where the install was started.
func (inspection *setupRuntimeInspection) recordPnpmPatches(root, dir string, raw any) bool {
	patches, ok := raw.(map[string]any)
	if !ok {
		return false
	}
	paths := map[string]string{}
	for dep, value := range patches {
		path, ok := value.(string)
		if !ok || path == "" || filepath.IsAbs(path) {
			return false
		}
		paths[dep] = filepath.Join(dir, path)
	}
	for _, dep := range sortedStringMapKeys(paths) {
		path := paths[dep]
		if !filepath.IsLocal(path) || !inspection.recordPackageInput(root, filepath.Dir(path), filepath.Base(path)) {
			return false
		}
	}
	return true
}

// An explicit npm prefix selects its project config directly. Otherwise npm
// uses the nearest project or its owning workspace, while pnpm also loads its
// nearest workspace's config. Independent ancestor configs do not apply.
func (inspection *setupRuntimeInspection) packageConfigurationDirectories(root string, workspace *os.Root, manager string, selection setupPackageSelection) ([]string, bool) {
	project := filepath.Clean(defaultString(selection.Directory, "."))
	if !filepath.IsLocal(project) {
		return nil, false
	}
	if manager == "npm" && selection.ExplicitDirectory || manager == "pnpm" && selection.IgnoreWorkspace {
		return []string{project}, true
	}
	if manager == "pnpm" {
		// pnpm finds the workspace from the invocation directory. A
		// package.json above that workspace cannot select its configuration.
		member := ""
		for current := project; ; current = filepath.Dir(current) {
			if member == "" && inspection.selectPnpmManifest(root, current) != "" {
				member = current
			}
			name := filepath.Join(current, "pnpm-workspace.yaml")
			inspection.sourcePaths = appendUniqueString(inspection.sourcePaths, filepath.ToSlash(name))
			if _, err := workspace.Lstat(name); err == nil {
				return appendUniqueString([]string{defaultString(member, current)}, current), true
			} else if !os.IsNotExist(err) {
				return nil, false
			}
			if current == "." {
				return []string{defaultString(member, project)}, true
			}
		}
	}
	manifest, err := setupRuntimeDeclarationPath(workspace, project, "package.json")
	if err == nil {
		if !importManifestExists(root, filepath.Dir(manifest), "package.json") {
			return nil, false
		}
		project = filepath.Dir(manifest)
	} else if !os.IsNotExist(err) {
		return nil, false
	}
	directories := []string{project}
	if selection.IgnoreWorkspace {
		return directories, true
	}
	for current := project; ; current = filepath.Dir(current) {
		if current != project {
			name := filepath.Join(current, "package.json")
			data, readable := setupReadRepositoryFile(root, name)
			if !readable {
				if _, err := workspace.Lstat(name); !os.IsNotExist(err) {
					return nil, false
				}
			} else {
				var parent struct {
					Workspaces json.RawMessage `json:"workspaces"`
				}
				if json.Unmarshal(data, &parent) != nil {
					return nil, false
				}
				patterns, ok := setupPackageWorkspacePatterns(parent.Workspaces)
				if !ok || !setupRuntimeWorkspacePatternsSupported(patterns) {
					return nil, false
				}
				if manager == "npm" {
					patterns = setupNpmWorkspacePatterns(patterns)
				} else if manager == "yarn" {
					patterns = classicYarnWorkspacePatterns(patterns)
				}
				rel, err := filepath.Rel(current, project)
				if err != nil {
					return nil, false
				}
				if workspacePatternsInclude(patterns, filepath.ToSlash(rel), manager == "npm") {
					inspection.packageConfigs = appendUniqueString(inspection.packageConfigs, filepath.ToSlash(name))
					return []string{current}, true
				}
			}
		}
		if current == "." {
			return directories, true
		}
	}
}

// npm compares literal inclusion patterns before it expands directories.
// A trailing /** consumes at least one segment unless the inclusion ends
// with a slash. Directory matching itself still permits zero segments.
func npmExclusionMatchesPattern(exclusion, inclusion string) bool {
	pattern := strings.TrimPrefix(exclusion, "!")
	if strings.HasSuffix(pattern, "/**") && !strings.HasSuffix(inclusion, "/") {
		pattern += "/*"
	}
	return workspacePatternMatches(pattern, inclusion, true)
}

// npm discards a preceding exclusion when a later positive pattern
// matches it. This can restore siblings covered by a broader include.
func setupNpmWorkspacePatterns(patterns []string) []string {
	var includes, excludes []string
	for _, pattern := range patterns {
		body := strings.TrimLeft(pattern, "!")
		negate := (len(pattern)-len(body))%2 == 1
		pattern = strings.TrimLeft(strings.TrimPrefix(body, "./"), "/")
		if negate {
			excludes = append(excludes, "!"+pattern)
			continue
		}
		kept := excludes[:0]
		for _, exclusion := range excludes {
			if !npmExclusionMatchesPattern(exclusion, pattern) {
				kept = append(kept, exclusion)
			}
		}
		excludes = kept
		includes = append(includes, pattern)
	}
	// npm also filters the inclusion patterns themselves before
	// expanding them. An exclusion can remove a broader glob entirely.
	for _, exclusion := range excludes {
		includes = slices.DeleteFunc(includes, func(pattern string) bool {
			return npmExclusionMatchesPattern(exclusion, pattern)
		})
	}
	return append(includes, excludes...)
}

func setupPackageWorkspacePatterns(value json.RawMessage) ([]string, bool) {
	value = bytes.TrimSpace(value)
	if len(value) == 0 || bytes.Equal(value, []byte("null")) {
		return nil, true
	}
	if value[0] == '{' {
		var object struct {
			Packages json.RawMessage `json:"packages"`
		}
		if json.Unmarshal(value, &object) != nil {
			return nil, false
		}
		value = bytes.TrimSpace(object.Packages)
	}
	if len(value) == 0 || value[0] != '[' {
		return nil, false
	}
	var patterns []string
	if json.Unmarshal(value, &patterns) != nil {
		return nil, false
	}
	return cleanWorkspacePatterns(patterns), true
}

// Matrix settings can change package selection for individual variants.
func setupPackageEnvironmentReview(plan checkRunPlan) []setupUnresolvedItem {
	for _, variant := range plan.Variants {
		for _, key := range sortedStringMapKeys(variant.Env) {
			if setupPackageSelectionEnvironmentKey(key) {
				return []setupUnresolvedItem{setupInspectionReview("package selection depends on the matrix environment: " + key)}
			}
		}
	}

	return nil
}

func setupLockfileEnvironmentKey(key string) bool {
	switch strings.ToLower(key) {
	case "npm_config_git_branch_lockfile", "pnpm_config_git_branch_lockfile", "npm_config_lockfile_dir", "npm_config_shared_workspace_lockfile", "pnpm_config_lockfile_dir", "pnpm_config_shared_workspace_lockfile":
		return true
	}
	return false
}

func setupPnpmHookEnvironmentKey(key string) bool {
	switch strings.ToLower(key) {
	case "npm_config_pnpmfile", "pnpm_config_pnpmfile", "npm_config_global_pnpmfile", "pnpm_config_global_pnpmfile":
		return true
	}
	return false
}

func setupNpmDevEnvironmentKey(key string) bool {
	switch strings.ToLower(key) {
	case "npm_config_include", "npm_config_omit", "npm_config_only", "npm_config_also", "npm_config_dev", "npm_config_production":
		return true
	}
	return false
}

func setupPackageSelectionEnvironmentKey(key string) bool {
	if setupNpmDevEnvironmentKey(key) || strings.EqualFold(key, "npm_config_ignore_scripts") {
		return true
	}
	key = strings.ToLower(key)
	for _, prefix := range []string{"npm_config_", "pnpm_config_"} {
		if suffix, ok := strings.CutPrefix(key, prefix); ok {
			return setupLockfileEnvironmentKey(key) || setupPnpmHookEnvironmentKey(key) || setupPackageSelectionConfigKey(suffix)
		}
	}
	return false
}

func setupPackageSelectionConfigKey(key string) bool {
	key = strings.TrimSpace(strings.TrimSuffix(strings.ToLower(strings.TrimSpace(key)), "[]"))
	switch strings.NewReplacer("_", "", "-", "").Replace(key) {
	case "workspace", "workspaces", "includeworkspaceroot", "prefix", "localprefix", "global", "location", "userconfig", "globalconfig", "filter", "filterprod", "recursive", "dir", "workspaceroot":
		return true
	default:
		return false
	}
}
