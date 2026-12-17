package main

import (
	"os"
	"path/filepath"
	"sort"
	"strings"

	"github.com/DeanStr/readyci-cli/pkg/preflightapi"
)

type setupRuntimeDeclarationScope struct {
	manager         string
	directory       string
	ignoreWorkspace bool
	runtimes        map[string]bool
}

// Associate declarations with the invocation that uses them. Shell wrappers,
// log messages and another language's preparation do not select a root package.
func (inspection *setupRuntimeInspection) declarationScopes(root string, commands []string, active map[string]bool) ([]setupRuntimeDeclarationScope, []string) {
	var scopes []setupRuntimeDeclarationScope
	pending, warnings := inspection.runtimeCommands(root, commands)
	var opaqueDirectories []string
	for _, entry := range pending {
		if strings.Contains(entry.Command, "YARN_RC_FILENAME") {
			inspection.yarnConfigOverride = true
		}
		if entry.InferRuntimes && entry.Command != setupPythonVenvPreparation {
			for _, runtime := range entry.shell.runtimes() {
				active[runtime] = true
			}
		}
	}
	if active["npm"] || active["pnpm"] || active["yarn"] {
		active["node"] = true
	}
	if active["cargo"] {
		active["rust"] = true
	}
	scopeFor := func(directory, manager string) *setupRuntimeDeclarationScope {
		directory = filepath.Clean(defaultString(directory, "."))
		if !filepath.IsLocal(directory) {
			warnings = append(warnings, "runtime working directory must stay inside the repository; configure its scope explicitly")
			return nil
		}
		index := 0
		for index < len(scopes) && (scopes[index].directory != directory || manager != "" && scopes[index].manager != "" && scopes[index].manager != manager) {
			index++
		}
		if index == len(scopes) {
			scopes = append(scopes, setupRuntimeDeclarationScope{directory: directory, runtimes: map[string]bool{}})
		}
		if manager != "" {
			scopes[index].manager = manager
		}
		return &scopes[index]
	}
	add := func(directory string, runtimes []string, ignoreWorkspace bool) {
		// A pnpm workspace boundary cannot constrain an npm or Yarn
		// invocation in the very same directory.
		manager := ""
		for _, runtime := range runtimes {
			if runtime == "npm" || runtime == "pnpm" || runtime == "yarn" {
				manager = runtime
				break
			}
		}
		scope := scopeFor(directory, manager)
		if scope == nil {
			return
		}
		for _, runtime := range runtimes {
			// A normal manager invocation in the same directory still
			// consumes the workspace pin. Node script bodies don't select it.
			if runtime == "pnpm" || runtime == "npm" || runtime == "yarn" {
				first := !scope.runtimes["pnpm"] && !scope.runtimes["npm"] && !scope.runtimes["yarn"]
				scope.ignoreWorkspace = ignoreWorkspace && (first || scope.ignoreWorkspace)
			}
			scope.runtimes[runtime] = true
		}
	}
	recordYarnDirectory := func(origin int, directory string) {
		if inspection.yarnConfigDirs == nil {
			inspection.yarnConfigDirs = make([][]string, len(commands))
		}
		if dir := filepath.Clean(directory); filepath.IsLocal(dir) {
			inspection.yarnConfigDirs[origin] = appendUniqueString(inspection.yarnConfigDirs[origin], dir)
		}
	}
	for _, entry := range pending {
		if entry.YarnDirectory != "" {
			recordYarnDirectory(entry.Origin, entry.YarnDirectory)
		}
		command := entry.Command
		if command == setupPythonVenvPreparation {
			// This generated bootstrap uses the already selected Python; it does
			// not make the repository root an additional Python project.
			continue
		}
		for _, call := range entry.shell.calls {
			invocation := executableShellCommandFromCommand(call)
			args := invocation.Args
			if len(args) == 0 || setupRuntimeProjectIndependentInvocation(args) {
				continue
			}
			// A shell contributes only its payload. npm and npx also
			// read project settings before launching their command string.
			if name := filepath.Base(args[0].Text); name != "npm" && name != "npx" {
				if _, _, wrapper := setupLiteralBashPayload(call); wrapper {
					continue
				}
			}
			if invocation.DirDynamic {
				warnings = append(warnings, "runtime working directory is dynamic; configure its scope explicitly")
				continue
			}
			directory := defaultString(invocation.Dir, ".")
			if args[0].Dynamic {
				opaqueDirectories = appendUniqueString(opaqueDirectories, directory)
				continue
			}
			name := filepath.Base(normalizeCommandInvocationToken(args[0].Text))
			ignoreWorkspace := false
			switch name {
			case "corepack":
				// Manager archives are provisioned separately from Corepack's
				// offline cache. A manager capability does not verify its shim.
				if len(args) > 1 && len(setupExecutorArgs(name, args[1:])) > 0 {
					manager, _, pinned := strings.Cut(args[1].Text, "@")
					if pinned || manager != "yarn" && manager != "yarnpkg" {
						selector := manager
						if !args[1].Dynamic && len(args[1].Text) <= 160 && setupRuntimeValuePattern.MatchString(args[1].Text) {
							selector = args[1].Text
						}
						warnings = append(warnings, "corepack "+selector+" requires a separate offline Corepack cache entry that runtime selection cannot confirm. Use the provisioned manager directly.")
					}
					continue
				}
			case "make", "gmake":
				// Recipes are not evaluated. Active runtimes may run anywhere
				// below Make's working directory.
				if makeDirectory, ok := setupMakeWorkingDirectory(directory, args[1:]); ok {
					opaqueDirectories = appendUniqueString(opaqueDirectories, makeDirectory)
				} else {
					warnings = append(warnings, "Make working directory is dynamic or outside the repository; runtime declarations for its recipes were not inspected")
				}
				continue
			case "npm", "npx", "pnpm", "yarn", "bun", "bunx":
				selection, ok := setupRuntimePackageSelection(name, directory, args[1:])
				if selection.GlobalInstall && selection.Directory == "" {
					continue // Registry packages installed globally have no local inputs.
				}
				if !ok || inspection.packageSelectionUnknown(root, &selection, name, entry.shell) {
					warnings = append(warnings, "package-manager runtime directory cannot be determined inside the repository. Configure the package directory and workspace selection explicitly.")
					continue
				}
				if selection.missingNpmPrefix(root, name) {
					manifest := filepath.Join(selection.Directory, "package.json")
					warnings = append(warnings, "cannot inspect the explicitly selected npm package: "+filepath.ToSlash(manifest))
					continue
				}
				if setupPackageExecKeepsWorkingDirectory(name, args[1:]) {
					add(directory, setupExecutableRuntimes(name), false)
					opaqueDirectories = appendUniqueString(opaqueDirectories, directory)
				}
				// Classic resolves yarn-path from the launch directory
				// before applying --cwd to select the project.
				if name == "yarn" && selection.Directory != directory && !preflightapi.RuntimeRequirementImplies(inspection.yarnRequirement, ">=2") {
					for dir := filepath.Clean(directory); filepath.IsLocal(dir); dir = filepath.Dir(dir) {
						inspection.recordYarnConfig(root, dir, ".yarnrc", false)
						if dir == "." {
							break
						}
					}
				}
				directory = selection.Directory
				ignoreWorkspace = selection.IgnoreWorkspace || name == "npm" && selection.ExplicitDirectory
				if name == "yarn" {
					recordYarnDirectory(entry.Origin, directory)
				}
			}
			if runtimes := setupExecutableRuntimes(args[0].Text); len(runtimes) > 0 {
				if !entry.InferRuntimes {
					var selected []string
					for _, runtime := range runtimes {
						if active[runtime] {
							selected = append(selected, runtime)
						}
					}
					runtimes = selected
				}
				add(directory, runtimes, ignoreWorkspace)
			} else {
				opaqueDirectories = appendUniqueString(opaqueDirectories, directory)
			}
		}
	}
	// Each opaque harness can use the active runtimes even when another
	// invocation of the same runtime was located in a different directory.
	var runtimes []string
	for runtime := range active {
		runtimes = append(runtimes, runtime)
	}
	sort.Strings(runtimes)
	if len(runtimes) > 0 {
		for _, directory := range opaqueDirectories {
			// A possible runtime inside an opaque harness cannot override
			// the workspace choice of a concrete package invocation.
			for _, runtime := range runtimes {
				manager := ""
				if runtime == "npm" || runtime == "pnpm" || runtime == "yarn" {
					manager = runtime
				}
				if scope := scopeFor(directory, manager); scope != nil {
					scope.runtimes[runtime] = true
					if manager != "" {
						scope.runtimes["node"] = true
					}
				}
			}
		}
	}
	return scopes, uniqueStrings(warnings)
}

// Preserve package-selection environment for static inspection only. Other
// values cannot affect package directory selection and need no projection.
func setupRuntimeCommandWithEnvironment(command string, environments ...map[string]string) string {
	if command == "" || command == setupPythonVenvPreparation {
		return command
	}
	values := map[string]string{}
	for _, environment := range environments {
		for key, value := range environment {
			if setupPackageSelectionEnvironmentKey(key) || key == "NODE_ENV" || key == "CDPATH" {
				values[key] = value
			}
		}
	}
	keys := make([]string, 0, len(values))
	for key := range values {
		keys = append(keys, key)
	}
	if len(keys) == 0 {
		return command
	}
	sort.Strings(keys)
	var assignments []string
	for _, key := range keys {
		assignments = append(assignments, key+"="+shellQuoteArg(values[key]))
	}
	return "export " + strings.Join(assignments, " ") + "\n" + command
}

func setupRuntimeProjectIndependentInvocation(args []shellWord) bool {
	if args[0].Dynamic {
		return false
	}
	name := normalizeCommandInvocationToken(args[0].Text)
	switch name {
	case "echo", "printf", "set", "exit", "return", "test", "[", "true", "false", ":",
		"mkdir", "rmdir", "rm", "cp", "mv", "ln", "chmod", "chown", "touch", "pwd", "ls", "grep":
		return true
	}
	switch filepath.Base(name) {
	case "npm", "npx", "pnpm", "yarn", "bun":
		return len(args) == 2 && !args[1].Dynamic && (args[1].Text == "--version" || args[1].Text == "-v")
	}
	return false
}

// Use the nearest declaration for each filename, retaining ancestor defaults
// when absent locally without merging an independent root package's manifest.
// The caller still requires ordinary files and rejects symlinked parents.
func setupRuntimeDeclarationPath(workspace *os.Root, directory string, names ...string) (string, error) {
	return setupDeclarationWithin(workspace, directory, ".", names...)
}

func setupDeclarationWithin(workspace *os.Root, directory, limit string, names ...string) (string, error) {
	for directory = filepath.Clean(directory); ; directory = filepath.Dir(directory) {
		for _, name := range names {
			path := filepath.Join(directory, name)
			if _, err := workspace.Lstat(path); err == nil || !os.IsNotExist(err) {
				return path, err
			}
		}
		if directory == limit || directory == "." {
			return filepath.Join(directory, names[0]), os.ErrNotExist
		}
	}
}

// An explicit npm prefix never inherits a parent package's scripts or
// engine requirements, including when a workflow generates the manifest.
func (selection setupPackageSelection) missingNpmPrefix(root, manager string) bool {
	return manager == "npm" && selection.ExplicitDirectory && !importManifestExists(root, selection.Directory, "package.json")
}
