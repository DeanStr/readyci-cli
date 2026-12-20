package main

import (
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"
)

// Detection is a static source inspection. Never execute repository Makefiles,
// scripts, package managers, or workflow actions to discover a command. Only
// root entrypoints are proposed; workflow jobs are imported by explicit choice.
func setupDetectedProposal(root, projectID string, options setupOptions) (setupRootProposal, error) {
	makeMap, err := setupRootMake(root)
	if err != nil {
		return setupRootProposal{}, err
	}
	proposal, err := renderRootProjectTemplate(root, projectID, options.Image, options.Profile, options.WriteHelpers, makeMap)
	if err != nil {
		return setupRootProposal{}, err
	}
	if proposal.template == "" {
		return setupRootProposal{}, cliConfigError("configuration required: no supported root test entrypoint was found. Write .readyci.yml with the repository's test command or inspect jobs with readyci setup --preview --import github-actions", nil)
	}
	if setupHasWorkflows(root) {
		proposal.template += "\n# " + setupLocalScope + "\n"
	}
	return proposal, nil
}

const setupLocalScope = "Only the detected commands are included. GitHub Actions jobs are outside this scope."

func setupHasWorkflows(root string) bool {
	_, err := os.Lstat(filepath.Join(root, ".github", "workflows"))
	return !os.IsNotExist(err)
}

// Conditional root verification targets are declared scope, even when native
// detection cannot select them. A language default must not silently replace
// that scope. Read only logical root entrypoints; nested Makefiles are unrelated
// components, and internal links retain the root working directory.
func setupRootMake(root string) (repoMakeMap, error) {
	var makeMap repoMakeMap
	source, err := os.OpenRoot(root)
	if err != nil {
		return makeMap, err
	}
	defer source.Close()
	entries, err := fs.ReadDir(source.FS(), ".")
	if err != nil {
		return makeMap, err
	}
	targetFiles := map[string]string{}
	for _, file := range defaultMakefiles {
		// A case-insensitive lookup could otherwise invent a lowercase
		// path that does not exist on the worker.
		if !slices.ContainsFunc(entries, func(entry fs.DirEntry) bool { return entry.Name() == file }) {
			continue
		}
		resolved, err := resolveRepoMakeSource(source, file)
		if err != nil {
			continue
		}
		data, err := source.ReadFile(resolved)
		if err != nil {
			continue
		}
		targets := repoMakeTargetsFromSource(data, file)
		makeMap.Targets = append(makeMap.Targets, targets...)
		for _, target := range targets {
			if target.Name != "test" && target.Name != "check" && target.Name != "check-ci" {
				continue
			}
			// Match native detection's per-target file precedence. Keep checking
			// all declarations in that file so conditional overrides still block.
			if targetFiles[target.Name] == "" {
				targetFiles[target.Name] = file
			}
			if targetFiles[target.Name] != file {
				continue
			}
			if target.Conditional {
				return repoMakeMap{}, cliConfigError(fmt.Sprintf("configuration required: root Make entrypoint make:%s:%s is defined conditionally; configure its required variables and test scope in .readyci.yml", file, target.Name), nil)
			}
		}
	}
	return makeMap, nil
}

// Resolve static Ruby launchers identically for test and publication detection.
func setupRubyCommand(args []shellWord) (string, []shellWord) {
	for len(args) > 0 && !args[0].Dynamic {
		name := filepath.Base(normalizeCommandInvocationToken(args[0].Text))
		if name == "bundle" || name == "bundler" {
			if command := setupBundlerCommand(args[1:]); len(command) > 0 {
				args = executableShellArgs(command)
				continue
			}
		}
		if name == "ruby" {
			if script := rubySearchCommand(args[1:]); len(script) > 0 {
				args = script
				continue
			}
		}
		return name, args
	}
	return "", args
}

// RubyGems can select an executable version with _VERSION_.
func setupBundlerCommand(args []shellWord) []shellWord {
	if len(args) > 0 && !args[0].Dynamic && len(args[0].Text) > 2 && strings.HasPrefix(args[0].Text, "_") && strings.HasSuffix(args[0].Text, "_") {
		args = args[1:]
	}
	if len(args) > 1 && !args[0].Dynamic {
		switch args[0].Text {
		case "exec", "e", "ex", "exe":
			return bundleExecArgs(args[1:])
		}
	}
	return nil
}

// Bundler stops parsing its options at the executable. Leave the
// executable's own options and task arguments intact.
func bundleExecArgs(args []shellWord) []shellWord {
	for i := 0; i < len(args); i++ {
		flag, _, inline := strings.Cut(args[i].Text, "=")
		switch flag {
		case "--":
			return args[i+1:]
		case "--gemfile", "--retry", "-r":
			if !inline {
				i++
			}
		case "--keep-file-descriptors", "--no-keep-file-descriptors", "--verbose", "-V":
		default:
			return args[i:]
		}
	}
	return nil
}

// Ruby can search PATH with -S or run a binstub by its explicit path.
// Leave other scripts intact for Ruby test-file detection.
func rubySearchCommand(args []shellWord) []shellWord {
	search := false
	for i := 0; i < len(args); i++ {
		arg := args[i]
		if arg.Dynamic {
			return nil
		}
		switch arg.Text {
		case "-I", "-r", "-C", "-E", "-F":
			i++
		case "--help", "-h", "--version", "--copyright", "--dump":
			return nil
		case "--":
			return rubyLauncherScript(args[i+1:], search)
		default:
			if !strings.HasPrefix(arg.Text, "-") {
				return rubyLauncherScript(args[i:], search)
			}
			// Syntax checks and inline code do not execute the next script.
			flags := strings.TrimLeft(strings.TrimPrefix(arg.Text, "-"), "wWdSv")
			if strings.HasPrefix(flags, "c") || strings.HasPrefix(flags, "e") || strings.HasPrefix(arg.Text, "--dump=") {
				return nil
			}
			if strings.Trim(arg.Text, "-wWdSv") == "" && strings.Contains(arg.Text, "S") {
				search = true
			}
		}
	}
	return nil
}

func rubyLauncherScript(args []shellWord, search bool) []shellWord {
	if len(args) == 0 || args[0].Dynamic {
		return nil
	}
	if search {
		return args
	}
	switch filepath.Base(args[0].Text) {
	case "rake", "gem", "bundle", "bundler", "rspec", "rails":
		return args
	}
	return nil
}

func rakeSkipsTasks(option string) bool {
	switch option {
	case "--execute", "--execute-print", "--list", "--tasks", "--describe", "--prereqs", "--where":
		return true
	}
	if !strings.HasPrefix(option, "-") || strings.HasPrefix(option, "--") {
		return false
	}
	// Short switches can be combined (-AT). Stop at an option that
	// takes an argument so a path or Ruby code is never parsed as flags.
	for _, flag := range option[1:] {
		switch flag {
		case 'A', 'B', 'G', 'g', 'm', 'N', 'q', 's', 'v', 'X':
			continue
		case 'D', 'e', 'h', 'H', 'n', 'P', 'p', 'T', 'V', 'W':
			return true
		default:
			return false
		}
	}
	return false
}

func setupRubyTestInvocation(args []shellWord) bool {
	name, args := setupRubyCommand(args)
	if name == "" {
		return false
	}
	for _, arg := range args[1:] {
		option, _, _ := strings.Cut(arg.Text, "=")
		if name == "rake" && rakeSkipsTasks(option) {
			return false
		}
		switch option {
		case "--help", "-h", "--version", "--dry-run", "--dryrun":
			return false
		case "--init", "-v":
			if name == "rspec" {
				return false
			}
		}
	}
	switch name {
	case "rspec":
		return true
	case "rake", "rails":
		if len(args) > 1 && !args[1].Dynamic {
			switch args[1].Text {
			case "test", "spec", "test:all", "test:unit", "test:integration", "test:system", "test:models", "test:controllers", "test:functionals", "test:helpers", "test:mailers", "test:jobs":
				return true
			}
		}
	case "ruby":
		for i := 1; i < len(args); i++ {
			arg := args[i]
			if arg.Text == "-I" {
				i++ // The next argument is a load path, not the script.
				continue
			}
			if arg.Dynamic {
				return false
			}
			if strings.HasPrefix(arg.Text, "-I") || arg.Text == "-w" {
				continue
			}
			// Support scripts and fixture generators often live beside tests.
			path := filepath.ToSlash(filepath.Clean(arg.Text))
			file := filepath.Base(path)
			return path == "test/runner.rb" || strings.HasSuffix(file, "_test.rb") ||
				strings.HasPrefix(file, "test_") && strings.HasSuffix(file, ".rb") && file != "test_helper.rb"
		}
	}
	return false
}

// npm's test aliases apply to subcommands, never to the name after run.
func setupNodeSubcommandName(manager, name string) string {
	if manager == "npm" && (name == "t" || name == "tst") {
		return "test"
	}
	return name
}

// Skip only understood manager options. Unknown or dynamic options require
// explicit selection rather than guessing which later word is the command.
func setupNodeInvocationArgs(manager string, args []shellWord) []shellWord {
	return setupNodeCommandArgs(manager, args, false)
}

func setupNodeCommandArgs(manager string, args []shellWord, executor bool) []shellWord {
	for i := 0; i < len(args); i++ {
		arg := args[i].Text
		option, _, inline := strings.Cut(arg, "=")
		// A known selector takes exactly one operand. Preserve the
		// command for classification while package selection separately
		// rejects the unresolved value.
		selector := option == "--workspace" || option == "-w" || option == "--filter" || option == "-F" || setupNodeDirectoryOption(manager, option)
		if args[i].Dynamic && !(strings.HasPrefix(arg, "-") && inline) {
			// Preserve an unresolved executable (e.g. supplied by xargs)
			// so callers can distinguish it from an empty invocation.
			if executor {
				return args[i:]
			}
			return nil
		}
		if arg == "--" {
			return args[i+1:]
		}
		if !strings.HasPrefix(arg, "-") {
			return args[i:]
		}
		if manager == "npx" && (option == "-c" || option == "--call") {
			return args[i:] // The rest of the arguments belong to the shell.
		}
		takesValue, known := setupNodeOption(manager, option, arg)
		if !known {
			return nil
		}
		// An inline value such as --cache="$HOME/.npm" cannot replace
		// an understood option's name or consume the subcommand.
		if args[i].Dynamic && !takesValue {
			return nil
		}
		// npm consumes a separate literal boolean for switches such
		// as --audit false. It is not a package or a script operand.
		if manager == "npm" && !takesValue && !inline && strings.HasPrefix(option, "--") && i+1 < len(args) && !args[i+1].Dynamic {
			takesValue = args[i+1].Text == "true" || args[i+1].Text == "false"
		}
		if takesValue && !inline {
			if i+1 >= len(args) || args[i+1].Dynamic && !selector {
				return nil
			}
			i++
		}
	}
	return args[len(args):]
}

// An option may have different arity or be unavailable on another manager.
// Only skip an operand when the selected manager is known to consume it.
func setupNodeOption(manager, option, arg string) (takesValue, known bool) {
	switch option {
	case "--silent", "--quiet", "--verbose", "--offline", "--if-present", "-s":
		return false, true
	case "--help", "--usage", "--version", "--versions", "-h", "-v":
		return false, manager == "npm" && arg == option+"=false"
	case "--ignore-scripts":
		return false, manager == "npm" || manager == "pnpm" || manager == "yarn" || manager == "bun"
	case "--tag", "--access", "--omit", "--include", "--only", "--also", "--install-strategy":
		return true, manager == "npm"
	case "-D", "--save-dev", "--save-exact", "--dev":
		return false, manager == "npm" || manager == "yarn" || manager == "pnpm"
	case "--production", "--no-optional", "--prefer-offline", "--prod":
		return false, manager == "npm" || manager == "pnpm"
	case "--strict-peer-deps", "--no-strict-peer-deps", "--install-links", "--no-install-links",
		"--no-save", "--save", "--no-global", "--no-production", "--optional", "--no-package-lock",
		"--package-lock", "--no-audit", "--audit", "--no-fund", "--fund", "--legacy-peer-deps",
		"--no-legacy-peer-deps", "--no-progress", "--no-workspaces", "--workspaces", "--ws",
		"--global", "-g", "--no-ignore-scripts":
		return false, manager == "npm"
	case "--frozen-lockfile", "--no-frozen-lockfile":
		return false, manager == "pnpm" || manager == "yarn" || manager == "bun"
	case "--use-yarnrc":
		return true, manager == "yarn"
	case "--immutable", "--immutable-cache", "--check-cache":
		return false, manager == "yarn"
	case "-w", "--workspace", "--userconfig", "--cache", "--registry", "--loglevel", "--package":
		return true, manager == "npm" || manager == "npx"
	case "-p":
		return true, manager == "npx"
	case "--prefix", "--dir", "-C", "--cwd":
		return true, setupNodeDirectoryOption(manager, option)
	case "--filter", "-F":
		return true, manager == "pnpm"
	case "--ignore-workspace", "-r", "--recursive", "--workspace-root", "--parallel", "--stream", "--no-bail":
		return false, manager == "pnpm"
	case "-y", "--yes", "--no-install":
		return false, manager == "npx" || manager == "bunx"
	}
	if manager == "pnpm" && strings.HasPrefix(option, "--") {
		switch setupPnpmOptionKey(option) {
		case "lockfiledir", "pnpmfile", "globalpnpmfile":
			return true, true
		case "ignorepnpmfile", "ignoreworkspace", "gitbranchlockfile", "sharedworkspacelockfile", "nosharedworkspacelockfile":
			return false, true
		}
	}
	return false, false
}

func setupWorkflowMakeRequirements(makeMap repoMakeMap, steps []repoWorkflowRunStep) []string {
	var unsupported []string
	for _, step := range steps {
		for _, parsed := range shellCommandsFromCommand(commandWithWorkingDirectory(step.Command, step.WorkingDirectory)) {
			executable := executableShellCommandFromCommand(parsed)
			args := executable.Args
			if len(args) == 0 || args[0].Dynamic || !isMakeExecutable(args[0].Text) {
				continue
			}
			invocation, ok := parseMakeArguments(executable.Dir, args[1:])
			if executable.DirDynamic || !ok || invocation.unresolved {
				unsupported = append(unsupported, "Make invocation has dynamic or unsupported file, directory, or target arguments; configure it explicitly")
				continue
			}
			dir, file := invocation.dir, invocation.file
			if file == "" {
				for _, name := range defaultMakefiles {
					candidate := filepath.ToSlash(filepath.Join(dir, name))
					if containsString(makeMap.Files, candidate) {
						file = name
						break
					}
				}
			}
			selected := filepath.ToSlash(filepath.Join(dir, file))
			if file == "" || !filepath.IsLocal(selected) {
				unsupported = append(unsupported, "Make invocation has no statically inspectable Makefile in its working directory")
				continue
			}
			for _, name := range invocation.targets {
				found := false
				for _, target := range makeMap.Targets {
					found = found || target.Path == selected && target.Name == name && !target.Conditional
				}
				if !found {
					unsupported = append(unsupported, fmt.Sprintf("Make target %q is not statically defined in %s; included, generated, or conditional rules require explicit configuration", name, selected))
				}
			}
		}
	}
	return uniqueStrings(unsupported)
}
