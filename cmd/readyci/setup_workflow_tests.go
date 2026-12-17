package main

import (
	"path/filepath"
	"strings"

	"github.com/DeanStr/readyci-cli/pkg/preflightapi"
)

// Preserve each manager's argument boundary. Quote forwarded values
// before appending them to the main script for static inspection.
func setupScriptSuffix(manager, yarnVersion string, args []shellWord) (string, bool) {
	switch manager {
	case "npm":
		// npm consumes its own options, forwards positional arguments
		// and passes everything following the separator verbatim.
		var forwarded, tail []shellWord
		for i, word := range args {
			if !word.Dynamic && word.Text == "--" {
				args, tail = args[:i], args[i+1:]
				break
			}
		}
		for len(args) > 0 {
			args = setupNodeInvocationArgs(manager, args)
			if args == nil {
				return "", false
			}
			if len(args) == 0 {
				break
			}
			forwarded = append(forwarded, args[0])
			args = args[1:]
		}
		args = append(forwarded, tail...)
	case "yarn":
		if len(args) > 0 && args[0].Text == "--" {
			if preflightapi.RuntimeRequirementImplies(yarnVersion, "<2") {
				args = args[1:]
			} else if !preflightapi.RuntimeRequirementImplies(yarnVersion, ">=2") {
				return "", false
			}
		}
	}
	var suffix strings.Builder
	for _, arg := range args {
		// A forwarded pattern does not select another package. Keep its
		// position so the runner can still inspect static flags around it.
		value := arg.Text
		if arg.Dynamic {
			value += dynamicCommandTokenText
		}
		suffix.WriteByte(' ')
		suffix.WriteString(shellQuoteArg(value))
	}
	return suffix.String(), true
}

type setupPackageSelection struct {
	PnpmImplicitInstall bool
	AllNpmWorkspaces    bool
	PnpmManifest        string
	NpmWorkspace        string
	GlobalInstall       bool
	LegacyPeers         string
	NpmInstallTargets   []string
	LocalDependencies   []string
	IgnoreWorkspace     bool
	ReadsWorkspace      bool
	YarnGlobalScript    string
	YarnRCFiles         []string
	LockOverride        bool
	HookOverride        bool
	IgnoreHooks         bool
	IgnoreHooksSet      bool
	InstallLocks        []string
	Directory           string
	ExplicitDirectory   bool
}

func setupWorkflowPackageSelection(manager, directory string, dynamic bool, args []shellWord) (setupPackageSelection, bool) {
	if dynamic {
		return setupPackageSelection{}, false
	}
	globalScript := ""
	runner := manager == "npx" || manager == "bunx"
	if manager == "pnpm" || manager == "yarn" || manager == "bun" || runner {
		// These managers forward everything after the script or executable to it.
		// Only the prefix can select a workspace or package directory.
		script := setupNodeInvocationArgs(manager, args)
		if manager == "pnpm" && len(script) > 0 && !script[0].Dynamic {
			switch script[0].Text {
			case "recursive", "multi", "m":
				// Like -r, this dispatches across multiple projects.
				return setupPackageSelection{}, false
			}
		}
		if !runner && len(script) > 0 && (script[0].Text == "run" || script[0].Text == "run-script") {
			script = setupNodeInvocationArgs(manager, script[1:])
		}
		if len(script) == 0 || script[0].Dynamic {
			return setupPackageSelection{}, false
		}
		if manager == "yarn" && strings.Contains(script[0].Text, ":") {
			globalScript = script[0].Text
		}
		args = args[:len(args)-len(script)]
	}
	selection, ok := setupPackageSelectionFromArgs(manager, directory, args)
	// The static shell expansion has no repository context to resolve
	// the working directory of a workspace-scoped npm exec payload.
	if (selection.NpmWorkspace != "" || selection.AllNpmWorkspaces) && setupPackageExecKeepsWorkingDirectory(manager, args) {
		return setupPackageSelection{}, false
	}
	selection.YarnGlobalScript = globalScript
	return selection, ok
}

// Keep installation inputs and lifecycle script selection in sync.
func setupPackageInstall(manager string, command []shellWord) (install, ci, test bool) {
	if len(command) == 0 {
		return manager == "yarn" && command != nil, false, false
	}
	if command[0].Dynamic || manager == "npx" || manager == "bunx" {
		return false, false, false
	}
	name := command[0].Text
	if manager != "npm" {
		switch name {
		case "install", "add":
			return true, false, false
		case "ci", "clean-install", "ic", "install-clean":
			return manager == "pnpm", false, false
		case "i":
			return manager != "yarn", false, false
		}
		return false, false, false
	}
	// npm expands each capital letter before looking up command aliases.
	var normalized strings.Builder
	for _, ch := range name {
		if ch >= 'A' && ch <= 'Z' {
			normalized.WriteByte('-')
			ch += 'a' - 'A'
		}
		normalized.WriteRune(ch)
	}
	switch normalized.String() {
	case "install-ci-test", "clean-install-test", "cit", "sit":
		return true, true, true
	case "install-test", "it":
		return true, false, true
	case "ci", "clean-install", "ic", "install-clean", "isntall-clean":
		return true, true, false
	case "install", "add", "i", "in", "ins", "inst", "insta", "instal", "isnt", "isnta", "isntal", "isntall":
		return true, false, false
	}
	return false, false, false
}

// Install commands consume manager options after the command too. Yarn also
// accepts an implicit install when only understood install options are given.
// Test scripts retain their separate argument-forwarding rules above.
func setupRuntimePackageSelection(manager, directory string, args []shellWord) (setupPackageSelection, bool) {
	command := setupNodeInvocationArgs(manager, args)
	if manager == "npm" && command == nil && len(args) > 0 {
		return setupPackageSelection{}, false
	}
	install, npmCI, _ := setupPackageInstall(manager, command)
	fetch := manager == "pnpm" && len(command) > 0 && !command[0].Dynamic && command[0].Text == "fetch"
	if install || fetch {
		selection, ok := setupPackageSelectionFromArgs(manager, directory, args)
		if selection.NpmWorkspace != "" || selection.AllNpmWorkspaces {
			// A filtered install still needs workspace-wide lock inspection.
			return setupPackageSelection{}, false
		}
		if manager == "npm" && ok {
			for _, arg := range args {
				if arg.Text == "--" {
					break
				}
				switch arg.Text {
				case "--legacy-peer-deps", "--legacy-peer-deps=true":
					selection.LegacyPeers = "true"
				case "--no-legacy-peer-deps", "--legacy-peer-deps=false":
					selection.LegacyPeers = "false"
				}
			}
			// npm ci installs the locked project and cannot take add
			// operands. Dependency policy flags do not change its scope.
			if !npmCI {
				global := setupNpmGlobalInstall(args)
				locals, targets, known := setupInstallTargets(manager, directory, command[1:])
				if !known || global && len(locals) > 1 {
					return setupPackageSelection{}, false
				}
				if global {
					// A bare npm install -g installs the current package.
					target := ""
					if len(targets) == 0 {
						target = defaultString(directory, ".")
					} else if len(locals) != 0 {
						target = locals[0]
					}
					return setupPackageSelection{GlobalInstall: true, IgnoreWorkspace: true, Directory: target}, true
				}
				selection.NpmInstallTargets = targets
				selection.LocalDependencies = locals
			}
		} else if ok && len(command) > 0 && (manager == "yarn" && command[0].Text == "add" || manager == "pnpm" && install) {
			locals, _, known := setupInstallTargets(manager, selection.Directory, command[1:])
			if !known {
				return setupPackageSelection{}, false
			}
			selection.LocalDependencies = locals
		}
		// npm can still link members declared by the selected project
		// when --no-workspaces disables discovery of its parent.
		selection.ReadsWorkspace = !fetch && (manager == "npm" || !selection.IgnoreWorkspace)
		selection.InstallLocks = nodeLockfileNames(manager)
		if manager == "npm" && !npmCI {
			// npm install can consult a Yarn lock after both npm-native
			// locks. A Yarn lock alone never makes npm ci eligible.
			selection.InstallLocks = append(selection.InstallLocks, "yarn.lock")
			useLock := true
			for _, arg := range args {
				if arg.Text == "--" {
					break
				}
				switch arg.Text {
				case "--no-package-lock", "--package-lock=false":
					useLock = false
				case "--package-lock", "--package-lock=true":
					useLock = true
				}
			}
			if !useLock {
				selection.InstallLocks = nil
			}
		}
		return selection, ok
	}
	selection, ok := setupWorkflowPackageSelection(manager, directory, false, args)
	if manager == "pnpm" && len(command) > 0 && !command[0].Dynamic {
		selection.PnpmImplicitInstall = command[0].Text == "exec" || len(setupPackageScriptCommands(manager, args)) > 0
	}
	if manager == "yarn" && len(command) > 0 && !command[0].Dynamic {
		selection.ReadsWorkspace = command[0].Text == "workspace" || command[0].Text == "workspaces"
	}
	return selection, ok
}

// Use the command parser to consume each option and its value together.
// A log level, cache directory or registry is never an install target.
func setupInstallTargets(manager, directory string, args []shellWord) (locals, targets []string, ok bool) {
	for len(args) > 0 {
		args = setupNodeInvocationArgs(manager, args)
		if args == nil {
			return nil, nil, false
		}
		if len(args) == 0 {
			break
		}
		value := args[0].Text
		args = args[1:]
		if manager == "npm" {
			// npm resolves raw arguments against the launch directory
			// before interpreting package specs such as file:.
			targets = append(targets, filepath.Join(directory, value))
		}
		if setupLocalPackageArchive(value) || value == "." || value == ".." || strings.HasPrefix(value, "./") || strings.HasPrefix(value, "../") || strings.HasPrefix(value, "file:") {
			path := strings.TrimPrefix(value, "file:")
			if path == "" || filepath.IsAbs(path) || !filepath.IsLocal(filepath.Join(directory, path)) {
				return nil, nil, false
			}
			locals = appendUniqueString(locals, filepath.Join(directory, path))
		} else if strings.ContainsAny(value, ":\\") || strings.Contains(value, "/") && !strings.HasPrefix(value, "@") {
			return nil, nil, false
		}
	}
	return locals, targets, true
}

func setupNpmGlobalInstall(args []shellWord) bool {
	global := false
	for _, arg := range args {
		if arg.Text == "--" {
			break
		}
		if arg.Dynamic {
			continue
		}
		switch arg.Text {
		case "-g", "--global", "--global=true", "--location=global":
			global = true
		case "--no-global", "--global=false", "--location=project":
			global = false
		}
	}
	return global
}

func setupPnpmOptionKey(option string) string {
	key := strings.TrimPrefix(strings.TrimPrefix(option, "--"), "config.")
	return strings.ToLower(strings.ReplaceAll(key, "-", ""))
}

func setupPackageSelectionFromArgs(manager, directory string, args []shellWord) (setupPackageSelection, bool) {
	base := directory
	var npmWorkspace string
	var allNpmWorkspaces bool
	var yarnRCFiles []string
	var hookOverride, ignoreHooks, ignoreHooksSet bool
	explicit, lockOverride, ignoreWorkspace := false, false, false
	for i := 0; i < len(args); i++ {
		if args[i].Dynamic {
			return setupPackageSelection{}, false
		}
		if args[i].Text == "--" {
			break
		}
		option, value, inline := strings.Cut(args[i].Text, "=")
		if manager == "pnpm" && strings.HasPrefix(option, "--") {
			// A command-line override supersedes workspace lockfile settings.
			switch setupPnpmOptionKey(option) {
			case "pnpmfile", "globalpnpmfile":
				hookOverride = true
			case "ignorepnpmfile":
				ignoreHooks, ignoreHooksSet = value != "false", true
			case "ignoreworkspace":
				ignoreWorkspace = value != "false"
			case "lockfiledir", "gitbranchlockfile", "sharedworkspacelockfile", "nosharedworkspacelockfile":
				lockOverride = true
			}
		}
		if manager == "npm" && (args[i].Text == "--no-workspaces" || args[i].Text == "--workspaces=false" || args[i].Text == "--ws=false") {
			ignoreWorkspace = true
			continue
		}
		switch option {
		case "--use-yarnrc":
			// Yarn Classic opens these files from the original working
			// directory even when --cwd selects a different package.
			i++
			if manager != "yarn" || inline || i >= len(args) || args[i].Dynamic || filepath.IsAbs(args[i].Text) {
				return setupPackageSelection{}, false
			}
			path := filepath.Join(base, args[i].Text)
			if !filepath.IsLocal(path) {
				return setupPackageSelection{}, false
			}
			yarnRCFiles = append(yarnRCFiles, path)
		case "--include-workspace-root":
			if manager != "npm" || !inline || value != "false" {
				return setupPackageSelection{}, false
			}
		case "--workspace", "-w":
			if manager != "npm" || npmWorkspace != "" {
				return setupPackageSelection{}, false
			}
			if !inline {
				i++
				if i >= len(args) || args[i].Dynamic {
					return setupPackageSelection{}, false
				}
				value = args[i].Text
			}
			if !filepath.IsLocal(value) || strings.ContainsAny(value, "*?[]{}") {
				return setupPackageSelection{}, false
			}
			npmWorkspace = value
		case "--workspaces", "--ws":
			if manager != "npm" || inline && value != "true" {
				return setupPackageSelection{}, false
			}
			allNpmWorkspaces = true
		case "--no-workspaces", "--workspace-root", "--filter", "-F", "-r", "--recursive":
			// These can select several packages or override the package directory.
			// Do not treat that directory's script as their verification contract.
			return setupPackageSelection{}, false
		case "--userconfig", "--globalconfig":
			// These files can independently select a package. Do not interpret
			// arbitrary configuration outside the uploaded repository.
			return setupPackageSelection{}, false
		case "--prefix", "--dir", "-C", "--cwd":
			if !setupNodeDirectoryOption(manager, option) {
				return setupPackageSelection{}, false
			}
			if !inline {
				i++
				if i >= len(args) || args[i].Dynamic {
					return setupPackageSelection{}, false
				}
				value = args[i].Text
			}
			if filepath.IsAbs(value) {
				return setupPackageSelection{}, false
			}
			directory = filepath.Join(base, value)
			explicit = true
		case "--cache", "--registry", "--loglevel", "--package", "-p":
			if option == "-p" && manager != "npx" {
				return setupPackageSelection{}, false
			}
			if !inline {
				i++
				if i >= len(args) || args[i].Dynamic {
					return setupPackageSelection{}, false
				}
			}
		}
	}
	if directory == "" {
		directory = "."
	}
	if allNpmWorkspaces && (npmWorkspace != "" || ignoreWorkspace) {
		return setupPackageSelection{}, false
	}
	return setupPackageSelection{AllNpmWorkspaces: allNpmWorkspaces, NpmWorkspace: npmWorkspace, Directory: directory, ExplicitDirectory: explicit, YarnRCFiles: yarnRCFiles, HookOverride: hookOverride, IgnoreHooks: ignoreHooks, IgnoreHooksSet: ignoreHooksSet, LockOverride: lockOverride, IgnoreWorkspace: ignoreWorkspace}, filepath.IsLocal(directory)
}

func setupNodeDirectoryOption(manager, option string) bool {
	switch option {
	case "--prefix":
		return manager == "npm" || manager == "npx"
	case "-C":
		return manager == "npm" || manager == "pnpm"
	case "--dir":
		return manager == "pnpm"
	case "--cwd":
		return manager == "yarn" || manager == "bun" || manager == "bunx"
	default:
		return false
	}
}
