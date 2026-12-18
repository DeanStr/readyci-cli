package main

import (
	"io"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"

	"mvdan.cc/sh/v3/syntax"
)

const setupPythonVenvPreparation = `__readyci_venv=$(mktemp -d "${TMPDIR:-/tmp}/readyci-venv.XXXXXXXX") && python3 -m venv "$__readyci_venv" && export VIRTUAL_ENV="$__readyci_venv" && export PATH="$VIRTUAL_ENV/bin:$PATH"`

func setupPrepareDetectedCheck(root string, check detectedCheck, actionRuntimes ...string) detectedCheck {
	for _, runtime := range setupCommandRuntimes(root, check.Command) {
		check.Runtimes = appendUniqueString(check.Runtimes, runtime)
	}
	// A venv supplies both the python and pip entrypoints without changing the
	// selected upstream command or installing into the runner's system Python.
	if containsString(check.Runtimes, "python") {
		check.Prepare = append(check.Prepare, setupPythonVenvPreparation)
	}
	tests := []string{check.Command}
	for _, step := range check.Steps {
		tests = append(tests, step.Command)
	}
	var declared []setupUnresolvedItem
	check.RuntimeRequirements, declared = setupDeclaredRuntimeRequirementsForSelection(root, append([]string{check.Command}, check.Prepare...), check.RuntimeRequirements, actionRuntimes...)
	check.Unresolved = setupUnresolvedForCheck(mergeSetupUnresolved(
		setupPythonDependencyReview(root, tests, check.Prepare, false),
		declared,
		setupOpaqueEntrypoints(root, tests),
	), check.Name)
	return check
}

// Python tests run in a fresh virtual environment. Setup does not guess which
// repository target or manifest installs their dependencies; when nothing in
// the check installs them, the repository's own manifests become an unresolved
// item. Other explicit preparation or a dependency check is the repository's
// own choice and is not second-guessed.
func setupPythonDependencyReview(root string, tests, preparation []string, dependencyCheck bool) []setupUnresolvedItem {
	if dependencyCheck || !containsString(preparation, setupPythonVenvPreparation) {
		return nil
	}
	for _, command := range preparation {
		if command != setupPythonVenvPreparation && command != "" {
			return nil
		}
	}
	for _, command := range tests {
		if setupCommandHasPythonInstall(root, command) {
			return nil
		}
	}
	for _, manifest := range []string{"requirements-dev.txt", "requirements-test.txt", "requirements/tests.txt", "requirements.txt", "pyproject.toml", "setup.py", "setup.cfg"} {
		if importManifestExists(root, ".", manifest) {
			return []setupUnresolvedItem{{
				Kind: setupUnresolvedDependencyPreparationUnknown, Subject: "python", Source: manifest,
				Detail: "Python tests run in a fresh virtual environment and the selected command installs no dependencies; add the repository's test dependency installation (for example python -m pip install -r requirements-dev.txt) under prepare, or name a dependency_check. " + manifest + " is present.",
			}}
		}
	}
	return nil
}

// setupCommandRuntimes inspects literal commands and invoked package scripts.
// Make recipes are opaque: setup does not evaluate Makefiles to infer runtimes.
// It never executes repository code.
func setupCommandRuntimes(root, command string) []string {
	var runtimes []string
	commands, _ := new(setupRuntimeInspection).runtimeCommands(root, []string{command})
	for _, entry := range commands {
		if !entry.InferRuntimes {
			continue
		}
		for _, runtime := range entry.shell.runtimes() {
			runtimes = appendUniqueString(runtimes, runtime)
		}
	}
	return runtimes
}

func (shell setupShell) runtimes() []string {
	var runtimes []string
	for _, call := range shell.calls {
		args := executableShellCommandFromCommand(call).Args
		if len(args) == 0 || args[0].Dynamic {
			continue
		}
		for _, runtime := range setupExecutableRuntimes(args[0].Text) {
			runtimes = appendUniqueString(runtimes, runtime)
		}
	}
	return runtimes
}

func setupExecutableRuntimes(executable string) []string {
	name := filepath.Base(normalizeCommandInvocationToken(executable))
	switch name {
	case "go", "node", "dotnet":
		return []string{name}
	case "vitest", "jest", "mocha", "ava", "playwright":
		return []string{"node"}
	case "npm", "npx":
		return []string{"node", "npm"}
	case "pnpm", "yarn":
		return []string{"node", name}
	case "bun", "bunx":
		return []string{"bun"}
	case "cargo":
		return []string{"rust", "cargo"}
	case "rustc":
		return []string{"rust"}
	case "python", "python3", "pip", "pip3", "pytest", "py.test", "tox", "nox":
		return []string{"python"}
	case "ruby", "gem", "bundle", "bundler", "rake", "rspec", "rails":
		return []string{"ruby"}
	case "java", "javac", "mvn", "mvnw", "gradle", "gradlew":
		return []string{"java"}
	default:
		return nil
	}
}

func setupCommandHasPythonInstall(root, command string) bool {
	for _, call := range inspectSetupShell(command).calls {
		executable := executableShellCommandFromCommand(call)
		if setupPipInstallArgs(executable.Args) != nil || setupUVRunSyncsProject(root, executable) {
			return true
		}
	}
	return false
}

func setupPipInstallArgs(args []shellWord) []shellWord {
	if len(args) >= 4 && !args[0].Dynamic && (args[0].Text == "python" || args[0].Text == "python3") && !args[1].Dynamic && args[1].Text == "-m" && args[2].Text == "pip" {
		args = args[2:]
	}
	if len(args) < 2 || args[0].Dynamic || args[1].Dynamic || (args[0].Text != "pip" && args[0].Text != "pip3") || args[1].Text != "install" {
		return nil
	}
	return args[2:]
}

var setupLiteralRequirement = regexp.MustCompile(`^[a-zA-Z0-9][a-zA-Z0-9._-]*(?:==[a-zA-Z0-9.*+_-]+)?$`)

// Compare direct requirements only. Stop at options whose arguments could be
// paths or option values. Never evaluate shell expansions or requirement files.
func setupPipRequirements(commands []string) []string {
	var requirements []string
	for _, command := range commands {
		for _, call := range inspectSetupShell(command).calls {
			for _, arg := range setupPipInstallArgs(executableShellCommandFromCommand(call).Args) {
				if arg.Dynamic || !setupLiteralRequirement.MatchString(arg.Text) {
					break
				}
				requirements = appendUniqueString(requirements, arg.Text)
			}
		}
	}
	return requirements
}

// A passing run can cover a different suite if plugins from a second job
// are installed. Flag only combinations seen across rows but never together.
func setupPythonJobReview(root, command string, preparation []string) []setupUnresolvedItem {
	test := strings.TrimSpace(command)
	if test == "" || !slices.ContainsFunc(preparation, func(s string) bool { return strings.Contains(s, "pip") }) {
		return nil
	}
	if info, err := os.Lstat(filepath.Join(root, ".github")); err != nil || !info.IsDir() {
		return nil
	}
	wanted := setupPipRequirements(preparation)
	if len(wanted) < 2 {
		return nil
	}
	var seen []string
	for _, workflow := range scanRepoGitHubActions(root).Workflows {
		for _, job := range workflow.Jobs {
			if job.changeJobOrder == 0 || !slices.Contains(job.Commands, test) {
				continue
			}
			have := setupPipRequirements(job.Commands)
			matches := 0
			for _, req := range wanted {
				if slices.Contains(have, req) {
					seen = appendUniqueString(seen, req)
					matches++
				}
			}
			if matches == len(wanted) {
				return nil
			}
		}
	}
	if len(seen) != len(wanted) {
		return nil
	}
	return []setupUnresolvedItem{{Kind: setupUnresolvedDependencyPreparationUnknown, Subject: "python", Source: ".github/workflows", Detail: "The pip requirements " + strings.Join(wanted, ", ") + " appear in separate upstream jobs or matrix rows. No inspected row uses all of them with this command. Preserve the Python version, dependencies and tests from one row."}}
}

func setupGitVersionWarning(root string) string {
	const prefix = "sync.git_describe only writes .git/readyci/git-describe. "
	const verify = " Verify the installed package or artifact version."
	if data, ok := setupReadRepositoryFile(root, "pyproject.toml"); ok {
		sources, _ := setupTOMLRuntimeValues(string(data), []string{"tool.hatch.version"}, "source")
		if slices.Contains(sources, "vcs") {
			advice := "Hatch VCS can ignore SETUPTOOLS_SCM_PRETEND_VERSION_FOR_NAME. Scope SETUPTOOLS_SCM_PRETEND_VERSION to this project's build."
			if importManifestExists(root, ".", "tox.toml") {
				advice += " For a tox.toml wheel build pass it to the packaging environment with -x 'env_pkg_base.pass_env+=SETUPTOOLS_SCM_PRETEND_VERSION'."
			}
			return prefix + advice + verify
		}
	}
	return prefix + "Pass the derived version to the build backend, including inside tox." + verify
}

// uv run syncs the nearest pyproject.toml at or above its working directory,
// which is the repository's own dependency installation.
func setupUVRunSyncsProject(root string, executable executableShellCommand) bool {
	if !executable.UVProjectSync || executable.DirDynamic {
		return false
	}
	for directory := filepath.Clean(defaultString(executable.Dir, ".")); ; directory = filepath.Dir(directory) {
		if importManifestExists(root, directory, "pyproject.toml") {
			return true
		}
		if directory == "." {
			return false
		}
	}
}

func setupReadRepositoryFile(root, path string) ([]byte, bool) {
	if !filepath.IsLocal(path) || !importManifestExists(root, filepath.Dir(path), filepath.Base(path)) {
		return nil, false
	}
	workspace, err := os.OpenRoot(root)
	if err != nil {
		return nil, false
	}
	defer workspace.Close()
	file, err := workspace.Open(path)
	if err != nil {
		return nil, false
	}
	defer file.Close()
	data, err := io.ReadAll(io.LimitReader(file, setupRuntimeDeclarationLimit+1))
	return data, err == nil && len(data) <= setupRuntimeDeclarationLimit
}

// Make runs its recipes in its own working directory. Setup treats a Make
// invocation as an opaque harness there, resolving only a static -C option.
func setupMakeWorkingDirectory(directory string, args []shellWord) (string, bool) {
	for i := 0; i < len(args); i++ {
		if args[i].Dynamic {
			if makeDynamicDirectoryOption(args[i].Text) {
				return "", false
			}
			continue
		}
		value, ok := makeInlineDirectoryValue(args[i].Text)
		if !ok && makeOptionValueKind(args[i].Text) == "directory" {
			if i+1 >= len(args) || args[i+1].Dynamic {
				return "", false
			}
			i++
			value, ok = args[i].Text, true
		}
		if ok {
			if directory, ok = resolveMakeDir(directory, value); !ok {
				return "", false
			}
		}
	}
	return defaultString(directory, "."), true
}

// pnpm also accepts its recursive option as a dispatch subcommand.
func setupManagerSubcommand(manager string, args []shellWord) []shellWord {
	command := setupNodeInvocationArgs(manager, args)
	if manager == "pnpm" && len(command) > 0 && !command[0].Dynamic {
		switch command[0].Text {
		case "recursive", "multi", "m":
			return setupNodeInvocationArgs(manager, command[1:])
		}
	}
	return command
}

// Keep argv boundaries across executors. A shell call is
// handled separately, since its payload needs to be parsed as source.
func setupExecutorArgs(manager string, args []shellWord) []shellWord {
	switch manager {
	case "busybox", "toybox":
		// The first operand selects the applet, including sh and ash.
		if len(args) > 0 && !strings.HasPrefix(args[0].Text, "-") {
			return args
		}
	case "timeout":
		return timeoutCommand(args)
	case "bundle", "bundler":
		return setupBundlerCommand(args)
	case "corepack":
		if len(args) > 0 && !args[0].Dynamic {
			name, _, _ := strings.Cut(args[0].Text, "@")
			switch name {
			case "yarn", "pnpm", "npm", "npx", "pnpx", "yarnpkg":
				if name == "yarnpkg" {
					name = "yarn"
				}
				return append([]shellWord{{Text: name}}, args[1:]...)
			}
		}
	case "npx", "bunx":
		command := setupNodeCommandArgs(manager, args, true)
		if len(command) > 0 {
			option, _, _ := strings.Cut(command[0].Text, "=")
			if option != "-c" && option != "--call" {
				return command
			}
		}
	case "npm", "pnpm", "yarn", "bun":
		command := setupManagerSubcommand(manager, args)
		if len(command) > 0 && !command[0].Dynamic {
			switch command[0].Text {
			case "exec", "x", "dlx":
				return setupNodeCommandArgs(manager, command[1:], true)
			}
		}
	}
	return nil
}

// Imported workflow steps use literal bash -c wrappers to preserve their shell
// semantics. Inspect their literal payloads as source, never execute them.
// Inspect a command and its literal shell payloads once per script. Runtime,
// package and scope review share the same calls and environment names.
type setupShell struct {
	calls       []shellCommand
	environment []string
	incomplete  bool
}

func inspectSetupShell(command string) setupShell {
	var shell setupShell
	var inspect func(string, int, shellScanContext)
	inspect = func(command string, depth int, ctx shellScanContext) {
		if depth >= 8 {
			shell.incomplete = true
			return
		}
		file, err := syntax.NewParser().Parse(strings.NewReader(normalizeShellCommandForParse(command)), "")
		if err != nil {
			shell.incomplete = true
			return
		}
		syntax.Walk(file, func(node syntax.Node) bool {
			switch node := node.(type) {
			case *syntax.Assign:
				if node.Name != nil {
					shell.environment = append(shell.environment, node.Name.Value)
				}
			case *syntax.CallExpr:
				args := shellWordsFromSyntax(node.Args)
				shell.environment = append(shell.environment, shellPackageExports(shellBuiltinArgs(args))...)
				for _, word := range args[:len(args)-len(executableShellArgs(args))] {
					if key, _, assignment := strings.Cut(word.Text, "="); assignment {
						shell.environment = append(shell.environment, key)
					}
				}
			}
			return true
		})
		for _, call := range scanShellFile(file, &ctx, true) {
			for {
				shell.calls = append(shell.calls, call)
				if payload, child, ok := setupLiteralBashPayload(call); ok {
					inspect(payload, depth+1, child)
					break
				}
				next, ok := setupForwardedCommand(call)
				if !ok {
					break
				}
				call = next
			}
		}
	}
	inspect(command, 0, shellScanContext{})
	return shell
}

// Keep the invocation directory with the forwarded argv so runtime and
// entrypoint inspection resolve delegated scripts from the same package.
func setupForwardedCommand(call shellCommand) (shellCommand, bool) {
	invocation := executableShellCommandFromCommand(call)
	args := invocation.Args
	if len(args) == 0 || args[0].Dynamic {
		return call, false
	}
	name := filepath.Base(args[0].Text)
	forwarded := setupExecutorArgs(name, args[1:])
	if len(forwarded) == 0 {
		return call, false
	}
	call.NodeProduction = setupChildProduction(call, args)
	call.CDPath = setupChildHasCDPath(call, args)
	call.Dir, call.DirDynamic = invocation.Dir, invocation.DirDynamic
	if name == "npm" || name == "npx" {
		_, ok := setupWorkflowPackageSelection(name, call.Dir, call.DirDynamic, args[1:])
		call.DirDynamic = !ok
	}
	if name == "pnpm" || name == "yarn" || name == "bun" {
		selection, ok := setupWorkflowPackageSelection(name, call.Dir, call.DirDynamic, args[1:])
		call.Dir, call.DirDynamic = selection.Directory, !ok
	}
	call.Args = forwarded
	return call, true
}

// These command strings are only inputs for static inspection. Carry the
// caller's directory semantics across entry boundaries and literal shells.
func scopedInspectionCommand(command, dir string, dynamic, physical bool) string {
	if dynamic {
		return "cd \"$PWD\" || exit\n" + command
	}
	if physical && dir != "" && dir != "." {
		return "cd -P -- " + shellQuoteArg(dir) + " || exit\n" + command
	}
	return commandWithWorkingDirectory(command, dir)
}

func setupLiteralBashPayload(call shellCommand) (payload string, child shellScanContext, ok bool) {
	executable := executableShellCommandFromCommand(call)
	args := executable.Args
	word, child, ok := setupShellCommandString(args, call.Redirects)
	if !ok || word.Dynamic {
		return "", child, false
	}
	payload = word.Text
	child.NodeProduction = setupChildProduction(call, args)
	if setupChildHasCDPath(call, args) {
		payload = "export CDPATH=.\n" + payload
	}
	if manager := filepath.Base(args[0].Text); manager == "npm" || manager == "npx" {
		_, known := setupWorkflowPackageSelection(manager, executable.Dir, executable.DirDynamic, args[1:])
		executable.DirDynamic = !known
	}
	return scopedInspectionCommand(payload, executable.Dir, executable.DirDynamic, call.Physical), child, true
}

func setupShellCommandString(args []shellWord, redirects []*syntax.Redirect) (payload shellWord, child shellScanContext, ok bool) {
	if len(args) == 0 || args[0].Dynamic {
		return shellWord{}, child, false
	}
	// npm exec and npx pass --call to a shell. Arguments after --
	// belong to the invoked program.
	manager := filepath.Base(args[0].Text)
	if manager == "npx" || manager == "npm" && setupPackageExecKeepsWorkingDirectory(manager, args[1:]) {
		options := args[1:]
		if manager == "npx" {
			options = setupNodeInvocationArgs(manager, options)
		}
		for i, word := range options {
			if manager == "npx" && i > 0 {
				break
			}
			option, value, inline := strings.Cut(word.Text, "=")
			if option == "--" {
				break
			}
			if option != "-c" && option != "--call" {
				continue
			}
			if inline {
				return shellWord{Text: value, Dynamic: word.Dynamic}, child, true
			}
			if i+1 < len(options) {
				return options[i+1], child, true
			}
			return shellWord{Dynamic: true}, child, true
		}
	}
	// eval joins its operands with spaces before parsing the result.
	if args[0].Text == "eval" {
		args = args[1:]
		if len(args) > 0 && !args[0].Dynamic && args[0].Text == "--" {
			args = args[1:]
		}
		var parts []string
		for _, arg := range args {
			parts = append(parts, arg.Text)
			if arg.Dynamic {
				payload.Dynamic = true
				break
			}
		}
		payload.Text = strings.Join(parts, " ")
		return payload, child, true
	}
	switch manager {
	case "bash", "sh", "dash", "ash", "ksh", "zsh", "mksh", "source", ".":
	default:
		return shellWord{}, child, false
	}
	// -c selects a command string, but Bash keeps parsing options until
	// the first operand or an explicit end of options.
	commandString, stdin := false, false
	noexec, interactive := false, false
	i := 1
	for ; i < len(args); i++ {
		flag := args[i].Text
		if args[i].Dynamic {
			if !commandString {
				return shellWord{Dynamic: true}, child, true
			}
			break
		}
		if flag == "--" || flag == "-" {
			i++
			break
		}
		if manager == "bash" && (flag == "--version" || flag == "--help") {
			return shellWord{}, child, true
		}
		if flag == "--noprofile" || flag == "--norc" || flag == "--posix" || flag == "--login" {
			continue
		}
		if len(flag) < 2 || flag[0] != '-' && flag[0] != '+' {
			break
		}
		if strings.Trim(flag[1:], "abcefhiklmnoprstuvxBCEHPT") != "" {
			return shellWord{Dynamic: true}, child, true
		}
		enable := flag[0] == '-'
		if strings.Contains(flag, "s") {
			stdin = enable
		}
		if strings.Contains(flag, "c") {
			commandString = enable
		}
		option := ""
		if strings.Contains(flag, "o") {
			i++
			if i >= len(args) || args[i].Dynamic {
				return shellWord{Dynamic: true}, child, true
			}
			option = args[i].Text
		}
		if strings.Contains(flag, "e") || option == "errexit" {
			child.Errexit = enable
		}
		if strings.Contains(flag, "n") || option == "noexec" {
			noexec = enable
		}
		if strings.Contains(flag, "i") {
			interactive = enable
		}
		if strings.Contains(flag, "P") || option == "physical" {
			child.PhysicalMode = enable
		}
	}
	// A non-interactive syntax check has no executable payload.
	if noexec && !interactive {
		return shellWord{}, child, true
	}
	if commandString {
		// xargs can supply the -c operand from stdin at execution time.
		if i >= len(args) {
			return shellWord{Dynamic: true}, child, true
		}
		return args[i], child, true
	}
	// A shell with a script operand consumes stdin as data unless -s
	// selects stdin explicitly. A descriptor path selects its own redirect.
	fd := "0"
	if !stdin && i < len(args) && !args[i].Dynamic {
		path := filepath.Clean(args[i].Text)
		switch filepath.Dir(path) {
		case "/dev/fd", "/proc/self/fd":
			fd, stdin = filepath.Base(path), true
		default:
			stdin = path == "/dev/stdin"
		}
	}
	if !commandString && (stdin || i == len(args)) {
		for j := len(redirects) - 1; j >= 0; j-- {
			redirect := redirects[j]
			if redirect.N == nil && fd != "0" || redirect.N != nil && redirect.N.Value != fd {
				continue
			}
			switch redirect.Op {
			case syntax.Hdoc, syntax.DashHdoc:
				return setupShellHeredoc(redirect), child, true
			case syntax.WordHdoc:
				return shellWordFromSyntax(redirect.Word), child, true
			case syntax.RdrIn, syntax.DplIn, syntax.RdrInOut:
				return shellWord{Dynamic: true}, child, true
			}
		}
		// A pipe or inherited stdin may supply arbitrary commands. Do
		// not infer a verification script from the producer's arguments.
		return shellWord{Dynamic: true}, child, true
	}
	return shellWord{}, child, false
}

// A quoted delimiter preserves the body verbatim. With an unquoted
// delimiter only backslash, dollar and backtick lose their escapes before
// the child shell parses the script. Expansion ends the known prefix.
func setupShellHeredoc(redirect *syntax.Redirect) shellWord {
	if redirect.Hdoc == nil {
		return shellWord{}
	}
	delimiter := redirect.Word.Lit()
	quoted := delimiter == "" || strings.Contains(delimiter, "\\")
	var body strings.Builder
	dynamic := false
	for _, part := range redirect.Hdoc.Parts {
		literal, ok := part.(*syntax.Lit)
		if !ok {
			dynamic = true
			break
		}
		text := literal.Value
		if !quoted {
			text = strings.NewReplacer("\\\\", "\\", "\\$", "$", "\\`", "`").Replace(text)
		}
		body.WriteString(text)
	}
	text := body.String()
	return shellWord{Text: text, Dynamic: dynamic || strings.Contains(text, dynamicCommandTokenText)}
}

func setupChildHasCDPath(call shellCommand, args []shellWord) bool {
	active := call.CDPath
	for _, word := range call.Args[:len(call.Args)-len(args)] {
		if value, ok := strings.CutPrefix(word.Text, "CDPATH="); ok {
			active = word.Dynamic || value != ""
		}
	}
	return active
}

func setupChildProduction(call shellCommand, args []shellWord) bool {
	active := call.NodeProduction
	for _, word := range call.Args[:len(call.Args)-len(args)] {
		switch word.Text {
		case "-i", "--ignore-environment", "--unset=NODE_ENV", "-uNODE_ENV", "NODE_ENV":
			active = false
		default:
			if value, ok := strings.CutPrefix(word.Text, "NODE_ENV="); ok {
				active = !word.Dynamic && value == "production"
			}
		}
	}
	return active
}
