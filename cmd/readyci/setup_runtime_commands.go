package main

import (
	"os"
	"path/filepath"
	"slices"
	"strings"

	"github.com/DeanStr/readyci-cli/pkg/preflightapi"
)

const pnpmInstallationReview = "could not inspect pnpm workspace installation scripts or local dependencies"

type setupRuntimeCommand struct {
	shell         setupShell
	YarnDirectory string
	Origin        int // Index of the check entry whose environment the script inherits.
	Command       string
	InferRuntimes bool
	scriptArgs    []shellWord // Forwarded only to the main package script.
}

// Both runtime detection and declaration scoping use this static command graph
// of literal commands and invoked package scripts; Make recipes are opaque.
// Lifecycle hooks constrain already selected runtimes conservatively: manager
// versions and configuration determine whether those hooks actually execute.
func (inspection *setupRuntimeInspection) runtimeCommands(root string, commands []string) ([]setupRuntimeCommand, []string) {
	pending := make([]setupRuntimeCommand, 0, len(commands))
	for index, command := range commands {
		pending = append(pending, setupRuntimeCommand{Origin: index, Command: command, InferRuntimes: true, shell: inspectSetupShell(command)})
	}
	workspace, err := os.OpenRoot(root)
	if err != nil {
		return pending, []string{"runtime command sources could not be inspected within the repository"}
	}
	defer workspace.Close()
	// A repeated script can inherit a different environment in each step.
	type scriptKey struct {
		cdPath, production     bool
		origin                 int
		manifest, name, suffix string
	}
	seenScripts := map[scriptKey]bool{}
	var warnings []string
	for index := 0; index < len(pending); index++ {
		entry := pending[index]
		if entry.Command == setupPythonVenvPreparation {
			continue
		}
		for _, call := range entry.shell.calls {
			invocation := executableShellCommandFromCommand(call)
			args := invocation.Args
			if len(args) == 0 || args[0].Dynamic || invocation.DirDynamic {
				continue
			}
			manager := filepath.Base(normalizeCommandInvocationToken(args[0].Text))
			switch manager {
			case "npm", "pnpm", "yarn", "bun":
			default:
				continue
			}
			selection, ok := setupRuntimePackageSelection(manager, defaultString(invocation.Dir, "."), args[1:])
			if selection.GlobalInstall && selection.Directory == "" {
				continue // Registry packages installed globally have no local inputs.
			}
			scope := setupRuntimeInspection{yarnRequirement: inspection.yarnRequirement, pnpmRequirement: inspection.pnpmRequirement}
			if ok && manager == "yarn" {
				scope.yarnRequirement = setupYarnScriptRequirement(root, selection.Directory, scope.yarnRequirement)
			}
			if !ok || scope.packageSelectionUnknown(root, &selection, manager, entry.shell) || selection.missingNpmPrefix(root, manager) {
				continue // The declaration inspector reports this unresolved scope.
			}
			names := scope.invokedPackageScripts(manager, args[1:])
			dispatch := manager == "yarn" && selection.ReadsWorkspace && len(selection.InstallLocks) == 0
			if len(names) == 0 && !dispatch && !selection.PnpmImplicitInstall {
				continue
			}
			install, _, installAndTest := setupPackageInstall(manager, setupNodeInvocationArgs(manager, args[1:]))
			production := setupChildProduction(call, args)
			if manager == "npm" && install {
				scope.npmDevPolicy.applyArgs(args[1:])
				if !scope.npmDevPolicy.omitSet {
					scope.npmDevPolicy.omit = production
				}
			}
			var packages []setupScriptPackage
			scriptOnly := -1
			installHooks := selection.ReadsWorkspace && !dispatch && !scope.ignoresScripts(manager, args[1:])
			testManifest := ""
			// npm discards operands resolving to its own prefix before
			// deciding whether to run the full project lifecycle.
			hasInstallTargets := false
			for _, target := range selection.NpmInstallTargets {
				if len(scope.npmWorkspaces) != 1 || target != filepath.Dir(scope.npmWorkspaces[0]) {
					hasInstallTargets = true
					break
				}
			}
			if hasInstallTargets {
				if installAndTest {
					testManifest, err = setupRuntimeDeclarationPath(workspace, selection.Directory, "package.json")
					if err == nil {
						if pkg, ok := setupReadScriptPackage(root, testManifest); ok {
							packages = append(packages, pkg)
						} else {
							warnings = append(warnings, "could not inspect npm test scripts: "+filepath.ToSlash(testManifest))
						}
					}
				}
				// Explicit operands suppress the project lifecycle. New and
				// existing linked dependencies still run installation hooks.
				if installHooks {
					linked, ok := scope.workspaceScriptPackages(root, false)
					if !ok {
						warnings = append(warnings, "could not inspect local npm installation scripts")
					}
					packages = append(packages, linked...)
				}
			} else if manager == "pnpm" && (selection.ReadsWorkspace || len(scope.pnpmInstallManifests) > 0) {
				// Recursive pnpm installations can run member hooks even
				// when there is no package.json at the workspace root.
				packages, ok = scope.workspaceScriptPackages(root, true)
				if !ok {
					// Installation may be unresolved while the selected
					// script below is still directly inspectable.
					warnings = append(warnings, pnpmInstallationReview)
				}
				// An independent project can still run its own script after
				// pnpm installs a parent workspace that excludes the project.
				if manifest := selection.PnpmManifest; selection.PnpmImplicitInstall && manifest != "" && !slices.ContainsFunc(packages, func(pkg setupScriptPackage) bool { return pkg.manifest == manifest }) {
					if pkg, ok := setupReadScriptPackage(root, manifest); ok {
						scriptOnly = len(packages)
						packages = append(packages, pkg)
					} else {
						warnings = append(warnings, "package scripts require explicit runtime configuration: "+filepath.ToSlash(manifest))
					}
				}
			} else if dispatch {
				packages, names, ok = scope.yarnDispatch(root, setupNodeInvocationArgs(manager, args[1:]))
				if !ok {
					warnings = append(warnings, "could not determine a unique Yarn workspace script scope; review its runtime and package inputs")
					continue
				}
			} else {
				manifest := selection.PnpmManifest
				if manager != "pnpm" {
					manifest, err = setupRuntimeDeclarationPath(workspace, selection.Directory, "package.json")
					if err != nil {
						continue
					}
				}
				if manifest == "" {
					continue
				}
				pkg, ok := setupReadScriptPackage(root, manifest)
				if !ok {
					warnings = append(warnings, "package scripts require explicit runtime configuration: "+filepath.ToSlash(manifest))
					continue
				}
				if script := selection.YarnGlobalScript; script != "" && pkg.Scripts[script] == "" && len(scope.yarnWorkspaces) > 0 {
					all, _ := scope.workspaceScriptPackages(root, true)
					pkg, ok = globalYarnScript(all, script)
					if !ok {
						warnings = append(warnings, "could not determine a unique Yarn workspace for global script "+script)
						continue
					}
				}
				packages = []setupScriptPackage{pkg}
				if (manager == "npm" || manager == "yarn") && installHooks {
					// Installation runs lifecycle hooks in linked members.
					// An install-and-test command only tests its own package.
					members, ok := scope.workspaceScriptPackages(root, true)
					if !ok {
						warnings = append(warnings, "could not inspect "+manager+" workspace installation scripts")
					}
					for _, member := range members {
						if member.manifest != manifest {
							packages = append(packages, member)
						}
					}
				}
			}
			cdPath := setupChildHasCDPath(call, args)
			for index, pkg := range packages {
				manifest := pkg.manifest
				scripts := names
				member := index > 0
				if manager == "npm" && installHooks && len(scope.npmWorkspaces) > 0 {
					// npm runs the full installation lifecycle at its resolved
					// project root, even when invoked from a linked member.
					member = hasInstallTargets || manifest != scope.npmWorkspaces[0]
					scripts = setupInstallHooks(manager, true)
				}
				if manager == "pnpm" && selection.PnpmImplicitInstall {
					scripts = nil
					if index != scriptOnly && !scope.ignoresScripts(manager, args[1:]) {
						rootProject := len(scope.workspaceFiles) == 0 || filepath.Dir(manifest) == filepath.Dir(scope.workspaceFiles[0])
						scripts = setupInstallHooks(manager, rootProject)
					}
					if manifest == selection.PnpmManifest {
						scripts = append(scripts, names...)
					}
				} else if manager == "pnpm" && installHooks && len(scope.workspaceFiles) > 0 && filepath.Dir(manifest) != filepath.Dir(scope.workspaceFiles[0]) {
					scripts = setupInstallHooks(manager, false)
				}
				if manager == "yarn" && installHooks && preflightapi.RuntimeRequirementImplies(scope.yarnRequirement, ">=2") {
					member = true // Modern Yarn runs only the install phases.
				}
				if !dispatch && (manager == "npm" || manager == "yarn") && member {
					scripts = []setupRuntimeCommand{{Command: "preinstall"}, {Command: "install"}, {Command: "postinstall"}}
					if manager == "npm" {
						scripts = append(scripts, setupRuntimeCommand{Command: "prepare"})
					}
				}
				// Explicit targets receive only the dependency hooks. The
				// invoking package still owns the test phases.
				if hasInstallTargets && index == 0 && manifest == testManifest {
					scripts = setupPackageScriptPhases("test")
					if !installHooks {
						scripts = names
					}
				} else if !hasInstallTargets && manager == "npm" && installHooks && installAndTest && index == 0 {
					scripts = append(scripts, setupPackageScriptPhases("test")...)
				}
				for _, name := range scripts {
					body := pkg.Scripts[name.Command]
					if body == "" {
						continue
					}
					suffix, known := setupScriptSuffix(manager, scope.yarnRequirement, name.scriptArgs)
					if !known {
						warnings = append(warnings, "cannot determine arguments forwarded to script "+name.Command+": "+filepath.ToSlash(manifest))
						continue
					}
					key := scriptKey{cdPath, production, entry.Origin, manifest, name.Command, suffix}
					infer := entry.InferRuntimes && name.InferRuntimes
					inferred, seen := seenScripts[key]
					if seen && (inferred || !infer) {
						continue
					}
					if !seen && len(seenScripts) >= 64 {
						warnings = append(warnings, "package-script runtime scope exceeds the static inspection limit; configure its scope explicitly")
						continue
					}
					seenScripts[key] = infer
					body += suffix
					if production {
						body = "export NODE_ENV=production\n" + body
					}
					if cdPath {
						body = "export CDPATH=.\n" + body
					}
					next := setupRuntimeCommand{Origin: entry.Origin, Command: commandWithWorkingDirectory(body, filepath.Dir(manifest)), InferRuntimes: infer}
					if dispatch {
						next.YarnDirectory = filepath.Dir(manifest)
					}
					next.shell = inspectSetupShell(next.Command)
					pending = append(pending, next)
				}
			}
		}
	}
	return pending, uniqueStrings(warnings)
}

type setupScriptPackage struct {
	manifest string
	Name     string            `json:"name"`
	Scripts  map[string]string `json:"scripts"`
}

func setupReadScriptPackage(root, manifest string) (setupScriptPackage, bool) {
	pkg := setupScriptPackage{manifest: manifest}
	data, readable := setupReadRepositoryFile(root, manifest)
	if !readable || setupDecodePackageManifest(manifest, data, &pkg) != nil {
		return setupScriptPackage{}, false
	}
	return pkg, true
}

type setupNpmDevPolicy struct {
	environmentOverride    bool
	omitSet, omit, include bool
	onlyProd, alsoDev, dev bool
	production             string
}

func (policy setupNpmDevPolicy) skipsDev() bool {
	// Export tracking preserves names across phases, not values. Retain
	// possible hooks if the effective npm configuration is uncertain.
	if policy.environmentOverride {
		return false
	}
	prod := policy.onlyProd || policy.production == "true"
	include := policy.include || policy.alsoDev || policy.dev || !prod && policy.production == "false"
	return (policy.omit || prod) && !include
}

func (policy *setupNpmDevPolicy) set(option, value string) {
	switch option {
	case "omit":
		policy.omitSet = true
		policy.omit = policy.omit || value == "dev"
	case "include":
		policy.include = policy.include || value == "dev"
	case "also":
		policy.alsoDev = strings.HasPrefix(value, "dev")
	case "only":
		policy.onlyProd = value == "prod" || value == "production"
	case "prod", "production":
		policy.production = defaultString(value, "true")
	case "no-production":
		policy.production = "false"
	case "dev":
		policy.dev = value != "false"
	}
}

func (policy *setupNpmDevPolicy) applyArgs(args []shellWord) {
	// Each explicit CLI list replaces the corresponding lower-priority
	// list. Repeated flags at the same priority accumulate.
	var omit, include bool
	for i := 0; i < len(args); i++ {
		if args[i].Text == "--" {
			break
		}
		key, value, inline := strings.Cut(args[i].Text, "=")
		switch key {
		case "--omit", "--include", "--only", "--also":
			if !inline && i+1 < len(args) {
				i++
				value = args[i].Text
			}
		}
		if key == "--omit" && !omit {
			policy.omit, omit = false, true
		}
		if key == "--include" && !include {
			policy.include, include = false, true
		}
		if option, ok := strings.CutPrefix(key, "--"); ok {
			policy.set(option, value)
		}
	}
}

// Use the same recursive membership traversal as the upload review. Classic
// discovers only direct members. Modern Yarn can nest workspace declarations.
func (scope *setupRuntimeInspection) workspaceScriptPackages(root string, includeRoot bool) ([]setupScriptPackage, bool) {
	members := setupRuntimeInspection{pnpmInstallManifests: slices.Clone(scope.pnpmInstallManifests), yarnInstallManifests: slices.Clone(scope.yarnInstallManifests), npmPeerProjects: scope.npmPeerProjects, yarnWorkspaces: scope.yarnWorkspaces, npmWorkspaces: scope.npmWorkspaces, workspaceFiles: scope.workspaceFiles}
	// Only the lifecycle walk omits dev-only dependencies. Source
	// inspection still needs their manifests for dependency resolution.
	members.skipDevHooks = scope.npmDevPolicy.skipsDev()
	if len(scope.npmWorkspaces) > 0 || len(scope.yarnInstallManifests) > 0 || len(scope.pnpmInstallManifests) > 0 {
		for _, manifest := range scope.localInstallTargets {
			members.packageConfigs = appendUniqueString(members.packageConfigs, manifest)
		}
		if !members.recordLocalDependencies(root, nil, scope.localInstallTargets) {
			return nil, false
		}
	}
	if includeRoot {
		// --ignore-workspace skips membership, not the selected project
		// or the dependencies it installs.
		if len(members.workspaceFiles) == 0 {
			for _, manifest := range members.pnpmInstallManifests {
				members.packageConfigs = appendUniqueString(members.packageConfigs, manifest)
			}
		}
		for _, path := range members.workspaceFiles {
			if filepath.Base(path) == "pnpm-workspace.yaml" {
				members.selectPnpmManifest(root, filepath.Dir(path))
			} else {
				members.packageConfigs = appendUniqueString(members.packageConfigs, path)
			}
		}
	}
	for i := 0; i < len(members.workspaceFiles); i++ {
		if !members.recordWorkspaceInputs(root, members.workspaceFiles[i], false) || len(members.uninspectableInputs) > 0 {
			return nil, false
		}
	}
	if !members.recordLocalDependencies(root, members.yarnInstallManifests, nil) || !members.recordLocalDependencies(root, members.pnpmInstallManifests, nil) || len(members.uninspectableInputs) > 0 {
		return nil, false
	}
	var packages []setupScriptPackage
	for _, path := range members.packageConfigs {
		if !slices.Contains(setupPnpmManifestNames, filepath.Base(path)) {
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

// A local script wins. Otherwise modern Yarn requires exactly one workspace
// to define the requested global script.
func globalYarnScript(packages []setupScriptPackage, script string) (setupScriptPackage, bool) {
	var match setupScriptPackage
	for _, pkg := range packages {
		if candidate, exists := pkg.Scripts[script]; exists {
			if match.manifest != "" || candidate == "" {
				return setupScriptPackage{}, false
			}
			match = pkg
		}
	}
	return match, match.manifest != ""
}

func (scope *setupRuntimeInspection) yarnDispatch(root string, args []shellWord) ([]setupScriptPackage, []setupRuntimeCommand, bool) {
	if len(args) < 2 || args[1].Dynamic {
		return nil, nil, false
	}
	target := ""
	includeRoot := true
	switch {
	case args[0].Text == "workspace":
		target, args = args[1].Text, args[2:]
	case args[1].Text == "run":
		includeRoot, args = false, args[1:]
	case args[1].Text == "foreach" && len(args) > 2 && (args[2].Text == "-A" || args[2].Text == "--all"):
		args = args[3:]
	case args[1].Text == "list" || args[1].Text == "info":
		return nil, nil, true
	default:
		return nil, nil, false
	}
	names := scope.invokedPackageScripts("yarn", args)
	if len(names) == 0 {
		return nil, nil, false
	}
	packages, ok := scope.workspaceScriptPackages(root, includeRoot)
	if target != "" {
		var selected []setupScriptPackage
		for _, pkg := range packages {
			if pkg.Name == target {
				selected = append(selected, pkg)
			}
		}
		if !ok || len(selected) != 1 {
			return nil, nil, false
		}
		// A named workspace still uses modern Yarn's global dispatch
		// rule when it lacks the requested colon-named script.
		for _, name := range names {
			if name.InferRuntimes && strings.Contains(name.Command, ":") && selected[0].Scripts[name.Command] == "" && len(scope.yarnWorkspaces) > 0 {
				selected[0], ok = globalYarnScript(packages, name.Command)
				break
			}
		}
		packages = selected
	}
	return packages, names, ok
}

func (scope *setupRuntimeInspection) ignoresScripts(manager string, args []shellWord) bool {
	ignore := manager == "npm" && scope.npmIgnoreScripts && !scope.npmScriptsOverride
	if manager == "pnpm" || manager == "yarn" {
		command := setupNodeInvocationArgs(manager, args)
		if install, _, _ := setupPackageInstall(manager, command); !install {
			if manager == "yarn" {
				// Classic still runs both hooks around a named script.
				// Modern Yarn's lack of implicit hooks is handled separately.
				return false
			}
			// pnpm forwards options after the script name to the script.
			if len(command) > 0 && command[0].Text == "run" {
				command = setupNodeInvocationArgs(manager, command[1:])
			}
			args = args[:len(args)-len(command)]
		}
	}
	for i, arg := range args {
		if arg.Text == "--" {
			break
		}
		switch arg.Text {
		case "--mode=skip-build", "--mode=update-lockfile":
			if manager == "yarn" {
				return true
			}
		case "--ignore-scripts", "--ignore-scripts=true":
			ignore = true
			if manager == "npm" && arg.Text == "--ignore-scripts" && i+1 < len(args) {
				ignore = !args[i+1].Dynamic && args[i+1].Text != "false"
			}
		case "--no-ignore-scripts", "--ignore-scripts=false":
			ignore = false
		}
	}
	return ignore
}

func (scope *setupRuntimeInspection) invokedPackageScripts(manager string, args []shellWord) []setupRuntimeCommand {
	phases := setupPackageScriptCommands(manager, args)
	if manager == "yarn" && preflightapi.RuntimeRequirementImplies(scope.yarnRequirement, ">=2") {
		// Modern Yarn runs a named script without implicit pre/post phases.
		for _, phase := range phases {
			if phase.InferRuntimes {
				return []setupRuntimeCommand{phase}
			}
		}
	}
	if (manager == "npm" || manager == "pnpm" || manager == "yarn") && scope.ignoresScripts(manager, args) {
		// pnpm suppresses installation hooks but still runs pre/post
		// around a named script. npm runs only the named phase.
		for _, phase := range phases {
			if phase.InferRuntimes {
				if manager == "pnpm" {
					return phases
				}
				return []setupRuntimeCommand{phase}
			}
		}
		return nil
	}
	return phases
}

func setupInstallHooks(manager string, root bool) []setupRuntimeCommand {
	hooks := []setupRuntimeCommand{{Command: "preinstall"}, {Command: "install"}, {Command: "postinstall"}}
	switch manager {
	case "npm", "pnpm", "bun":
		if manager == "npm" {
			hooks = append(hooks, setupRuntimeCommand{Command: "prepublish"})
		} else if manager == "pnpm" && root {
			hooks = append(hooks, setupRuntimeCommand{Command: "pnpm:devPreinstall"})
		}
		hooks = append(hooks, setupRuntimeCommand{Command: "preprepare"}, setupRuntimeCommand{Command: "prepare"}, setupRuntimeCommand{Command: "postprepare"})
	case "yarn":
		// Classic may run both after postinstall.
		hooks = append(hooks, setupRuntimeCommand{Command: "prepublish"}, setupRuntimeCommand{Command: "prepare"})
	}
	return hooks
}

func setupPackageScriptCommands(manager string, args []shellWord) []setupRuntimeCommand {
	words := setupNodeInvocationArgs(manager, args)
	// Lifecycle hooks can constrain selected runtimes even when their
	// execution depends on the package manager's script policy.
	if install, _, test := setupPackageInstall(manager, words); install {
		hooks := setupInstallHooks(manager, true)
		if test {
			hooks = append(hooks, setupPackageScriptPhases("test")...)
		}
		return hooks
	}
	if len(words) == 0 || words[0].Dynamic {
		return nil
	}
	name := setupNodeSubcommandName(manager, words[0].Text)
	explicitRun := name == "run" || name == "run-script"
	if explicitRun {
		words = setupNodeInvocationArgs(manager, words[1:])
		if len(words) == 0 || words[0].Dynamic {
			return nil
		}
		name = words[0].Text
	} else {
		if manager == "npm" {
			switch name {
			case "test", "start", "stop", "restart":
			default:
				return nil
			}
		} else if setupPackageManagerBuiltin(manager, name) {
			return nil
		}
	}
	return setupPackageScriptPhases(name, words[1:]...)
}

func setupPackageScriptPhases(name string, args ...shellWord) []setupRuntimeCommand {
	return []setupRuntimeCommand{{Command: "pre" + name}, {Command: name, InferRuntimes: true, scriptArgs: args}, {Command: "post" + name}}
}

func setupPackageManagerBuiltin(manager, name string) bool {
	switch manager {
	case "yarn":
		switch name {
		case "node", "bin", "cache", "config", "create", "exec", "dlx", "help", "info", "init", "link", "pack", "remove", "unlink", "upgrade-interactive", "version", "why", "workspace", "workspaces":
			return true
		}
	case "pnpm":
		switch name {
		case "audit", "bin", "ci", "config", "create", "deploy", "dlx", "env", "exec", "fetch", "help", "import", "info", "init", "licenses", "link", "list", "ls", "outdated", "pack", "patch", "patch-commit", "prune", "publish", "rebuild", "remove", "rm", "root", "setup", "store", "unlink", "update", "up", "view", "why":
			return true
		}
	case "bun":
		switch name {
		case "test", "x", "build", "bun", "create", "init", "install", "link", "pm", "remove", "unlink", "update", "upgrade":
			return true
		}
	}
	return false
}

func setupPackageExecKeepsWorkingDirectory(manager string, args []shellWord) bool {
	if manager == "npx" {
		return true
	}
	if manager != "npm" {
		return false
	}
	words := setupNodeInvocationArgs(manager, args)
	return len(words) > 0 && !words[0].Dynamic && (words[0].Text == "exec" || words[0].Text == "x")
}
