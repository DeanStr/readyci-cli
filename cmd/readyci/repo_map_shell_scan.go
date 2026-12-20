package main

import (
	"path/filepath"
	"slices"
	"strconv"
	"strings"

	"mvdan.cc/sh/v3/syntax"
)

func executableShellArgs(args []shellWord) []shellWord {
	return executableShellCommandFromArgs(args, "", false).Args
}

type executableShellCommand struct {
	Args       []shellWord
	Dir        string
	DirDynamic bool
	// UVProjectSync reports that a uv run wrapper syncs the project it
	// discovers from Dir into its environment before running Args.
	UVProjectSync bool
}

func executableShellCommandFromCommand(command shellCommand) executableShellCommand {
	return executableShellCommandFromArgs(command.Args, command.Dir, command.DirDynamic)
}

func executableShellCommandFromArgs(args []shellWord, dir string, dirDynamic bool) executableShellCommand {
	uvSync := false
	for len(args) > 0 && !args[0].Dynamic {
		name := normalizeCommandInvocationToken(args[0].Text)
		// env and uv are executable launchers. Shell builtins such as
		// exec and command are only special when invoked by name.
		if base := filepath.Base(name); base == "env" || base == "uv" {
			name = base
		}
		switch name {
		case "env":
			next, ok := envWrappedCommandArgs(args[1:], dir, dirDynamic)
			if !ok {
				return executableShellCommand{}
			}
			args = next.Args
			dir = next.Dir
			dirDynamic = next.DirDynamic
		case "exec":
			// exec [-cl] [-a name] [--] command [args...]
			args = args[1:]
			for len(args) > 0 && !args[0].Dynamic && strings.HasPrefix(args[0].Text, "-") {
				option := args[0].Text
				args = args[1:]
				if option == "--" {
					break
				}
				if strings.HasSuffix(option, "a") && len(args) > 0 {
					args = args[1:]
				}
			}
		case "command":
			next, ok := commandWrappedCommandArgs(args[1:])
			if !ok {
				return executableShellCommand{}
			}
			args = next
		case "uv":
			next, ok := uvRunWrappedCommandArgs(args[1:], dir, dirDynamic)
			if !ok {
				// Other subcommands and unrecognized run options stay opaque.
				return executableShellCommand{Args: args, Dir: dir, DirDynamic: dirDynamic, UVProjectSync: uvSync}
			}
			args, dir, dirDynamic = next.Args, next.Dir, next.DirDynamic
			uvSync = uvSync || next.UVProjectSync
		default:
			return executableShellCommand{Args: args, Dir: dir, DirDynamic: dirDynamic, UVProjectSync: uvSync}
		}
	}
	return executableShellCommand{Args: args, Dir: dir, DirDynamic: dirDynamic, UVProjectSync: uvSync}
}

// uvRunWrappedCommandArgs reads uv run's options. It recognizes uv's
// documented run options and rejects anything else, including --project, which
// discovers the project somewhere other than the working directory.
func uvRunWrappedCommandArgs(args []shellWord, dir string, dirDynamic bool) (executableShellCommand, bool) {
	if len(args) == 0 || args[0].Dynamic || args[0].Text != "run" {
		return executableShellCommand{}, false
	}
	sync := true
	for i := 1; i < len(args); i++ {
		if args[i].Dynamic {
			return executableShellCommand{}, false
		}
		token := args[i].Text
		if token == "--" {
			i++
		}
		if token == "--" || !strings.HasPrefix(token, "-") {
			if i >= len(args) {
				return executableShellCommand{}, false
			}
			return executableShellCommand{Args: args[i:], Dir: dir, DirDynamic: dirDynamic, UVProjectSync: sync}, true
		}
		name, value, inline := strings.Cut(token, "=")
		kind := uvRunOptionKind(name)
		if kind == "flag" || kind == "module" || kind == "script" {
			if inline {
				return executableShellCommand{}, false
			}
		} else if kind != "" && !inline {
			if i+1 >= len(args) || args[i+1].Dynamic {
				return executableShellCommand{}, false
			}
			i++
			value = args[i].Text
		}
		switch kind {
		case "flag":
			if name == "--no-sync" || name == "--no-project" {
				sync = false
			}
		case "value":
		case "directory":
			if next, ok := resolveMakeDir(dir, value); ok {
				dir = next
			} else {
				dirDynamic = true
			}
		case "module":
			if i+1 >= len(args) {
				return executableShellCommand{}, false
			}
			command := append([]shellWord{{Text: "python"}, {Text: "-m"}}, args[i+1:]...)
			return executableShellCommand{Args: command, Dir: dir, DirDynamic: dirDynamic, UVProjectSync: sync}, true
		case "script":
			// A script runs with its inline metadata, not the project environment.
			if i+1 >= len(args) {
				return executableShellCommand{}, false
			}
			command := append([]shellWord{{Text: "python"}}, args[i+1:]...)
			return executableShellCommand{Args: command, Dir: dir, DirDynamic: dirDynamic}, true
		default:
			return executableShellCommand{}, false
		}
	}
	return executableShellCommand{}, false
}

func uvRunOptionKind(name string) string {
	switch name {
	case "--all-extras", "--no-dev", "--dev", "--only-dev", "--no-default-groups", "--all-groups",
		"--no-editable", "--exact", "--no-env-file", "--isolated", "--active", "--no-active",
		"--no-sync", "--locked", "--frozen", "--all-packages", "--no-project", "--no-index",
		"--no-sources", "-U", "--upgrade", "--reinstall", "--compile-bytecode",
		"--no-build-isolation", "--no-build", "--no-binary", "-n", "--no-cache", "--refresh",
		"--managed-python", "--no-managed-python", "--no-python-downloads", "--quiet", "--verbose",
		"--native-tls", "--offline", "--no-progress", "--no-config", "--preview":
		return "flag"
	case "--extra", "--no-extra", "--group", "--no-group", "--only-group", "--env-file", "--with",
		"--with-editable", "--with-requirements", "--package", "-p", "--python", "--python-platform",
		"--index", "--default-index", "-i", "--index-url", "--extra-index-url", "-f", "--find-links",
		"--index-strategy", "--keyring-provider", "-P", "--upgrade-package", "--resolution",
		"--prerelease", "--fork-strategy", "--exclude-newer", "--exclude-newer-package",
		"--reinstall-package", "--link-mode", "-C", "--config-setting", "--config-settings-package",
		"--no-build-isolation-package", "--no-build-package", "--no-binary-package", "--cache-dir",
		"--refresh-package", "--color", "--allow-insecure-host", "--config-file":
		return "value"
	case "--directory":
		return "directory"
	case "-m", "--module":
		return "module"
	case "-s", "--script":
		return "script"
	}
	if len(name) > 1 && strings.Trim(name[1:], "qv") == "" && name[0] == '-' {
		return "flag" // -q, -vv and similar repeated verbosity flags
	}
	return ""
}

func envWrappedCommandArgs(args []shellWord, dir string, dirDynamic bool) (executableShellCommand, bool) {
	for i := 0; i < len(args); i++ {
		arg := args[i]
		token := arg.Text
		// GNU env permits flag-only options before a value-taking
		// short option in the same token, for example -iS.
		if len(token) > 2 && token[0] == '-' && token[1] != '-' {
			token = "-" + strings.TrimLeft(token[1:], "iv0")
		}
		// env -S splices a separately parsed string into argv, possibly
		// replacing both the executable and its working directory.
		if strings.HasPrefix(token, "-S") || token == "--split-string" || strings.HasPrefix(token, "--split-string=") {
			return executableShellCommand{Args: []shellWord{{Dynamic: true}}, DirDynamic: true}, true
		}
		if arg.Dynamic {
			if _, ok := envInlineDirectoryValue(token); ok {
				dirDynamic = true
				continue
			}
			if !strings.HasPrefix(token, "-") && strings.Contains(token, "=") {
				continue
			}
			// Keep the unresolved option or executable for callers that
			// distinguish a dynamic invocation from an empty env command.
			return executableShellCommand{Args: args[i:], Dir: dir, DirDynamic: true}, true
		}
		if token == "" {
			continue
		}
		if token == "--" {
			return executableShellCommand{Args: args[i+1:], Dir: dir, DirDynamic: dirDynamic}, true
		}
		if value, ok := envInlineDirectoryValue(token); ok {
			if nextDir, ok := resolveMakeDir(dir, value); ok {
				dir = nextDir
			} else {
				dirDynamic = true
			}
			continue
		}
		if strings.HasPrefix(token, "-") {
			kind := envOptionValueKind(token)
			if kind != "" {
				if i+1 >= len(args) {
					return executableShellCommand{}, false
				}
				next := args[i+1]
				if kind == "directory" {
					if !next.Dynamic {
						var ok bool
						dir, ok = resolveMakeDir(dir, next.Text)
						if !ok {
							dirDynamic = true
						}
					} else {
						dirDynamic = true
					}
				}
				i++
			}
			continue
		}
		if strings.Contains(token, "=") {
			continue
		}
		return executableShellCommand{Args: args[i:], Dir: dir, DirDynamic: dirDynamic}, true
	}
	return executableShellCommand{}, false
}

func envOptionValueKind(token string) string {
	if strings.Contains(token, "=") {
		return ""
	}
	switch token {
	case "-C", "--chdir":
		return "directory"
	case "-u", "--unset", "-S", "--split-string":
		return "value"
	default:
		return ""
	}
}

func envInlineDirectoryValue(token string) (string, bool) {
	if value, ok := strings.CutPrefix(token, "-C"); ok && value != "" {
		return value, true
	}
	if strings.HasPrefix(token, "--chdir=") {
		return strings.TrimPrefix(token, "--chdir="), true
	}
	return "", false
}

func commandWrappedCommandArgs(args []shellWord) ([]shellWord, bool) {
	for i := 0; i < len(args); i++ {
		arg := args[i]
		if arg.Dynamic {
			// Retain the unresolved boundary so import cannot mistake it for command -v.
			return args[i:], true
		}
		token := arg.Text
		if token == "" {
			continue
		}
		if token == "--" {
			return args[i+1:], true
		}
		if strings.HasPrefix(token, "-") {
			if strings.ContainsAny(token, "vV") {
				return nil, false
			}
			continue
		}
		return args[i:], true
	}
	return nil, false
}

func normalizeCommandInvocationToken(token string) string {
	if token == "" {
		return ""
	}
	trimmed := strings.TrimLeft(token, "@+-")
	if trimmed == "" {
		return token
	}
	return trimmed
}

const dynamicCommandTokenText = "__READYCI_DYNAMIC__"

type shellWord struct {
	Text    string
	Dynamic bool
}

type shellCommand struct {
	NodeProduction   bool
	Redirects        []*syntax.Redirect
	CDPath, Physical bool
	Args             []shellWord
	Dir              string
	DirDynamic       bool
}

type shellScanContext struct {
	NodeProduction   bool
	AllExport        bool
	ShellFunctions   []string
	IgnoreErrexit    bool
	PhysicalMode     bool
	Errexit          bool
	TrackFailures    bool
	Physical, CDPath bool
	MayReturn        bool // A successful return can skip later commands in the phase.
	PackageExports   []string
	Dir              string
	DirDynamic       bool
}

func shellCommandsFromCommand(command string) []shellCommand {
	return scanShellText(command, &shellScanContext{}, false)
}

func scanShellText(command string, ctx *shellScanContext, requireSuccess bool) []shellCommand {
	command = normalizeShellCommandForParse(command)
	file, err := syntax.NewParser().Parse(strings.NewReader(command), "")
	if err != nil {
		return nil
	}
	return scanShellFile(file, ctx, requireSuccess)
}

func scanShellFile(file *syntax.File, ctx *shellScanContext, requireSuccess bool) []shellCommand {
	var commands []shellCommand
	ctx.TrackFailures = requireSuccess
	scanShellStatements(file.Stmts, ctx, &commands)
	return commands
}

func scanShellStatements(stmts []*syntax.Stmt, ctx *shellScanContext, commands *[]shellCommand) {
	// Setup must account for failed commands inside the entry as well as
	// the state passed to its successor. Repository mapping lists references.
	if ctx.TrackFailures {
		*ctx, _ = scanShellSequence(stmts, *ctx, commands)
		return
	}
	for _, stmt := range stmts {
		scanShellStatement(stmt, ctx, commands)
	}
}

// Substitutions run before the surrounding command. Directories and
// assignments inside them stay in the child. Nested statements are scanned
// with their own context when the enclosing control flow reaches them.
func scanShellSubstitutions(stmt *syntax.Stmt, start shellScanContext, commands *[]shellCommand) {
	if !start.TrackFailures {
		return
	}
	syntax.Walk(stmt, func(node syntax.Node) bool {
		child := start
		switch sub := node.(type) {
		case *syntax.Stmt:
			return sub == stmt
		case *syntax.CmdSubst:
			// By default Bash clears errexit for command substitutions.
			// Keep both paths until the child explicitly enables it.
			child.Errexit = false
			scanShellStatements(sub.Stmts, &child, commands)
		case *syntax.ProcSubst:
			scanShellStatements(sub.Stmts, &child, commands)
		default:
			return true
		}
		return false
	})
}

func scanShellStatement(stmt *syntax.Stmt, ctx *shellScanContext, commands *[]shellCommand) {
	if stmt == nil || stmt.Cmd == nil {
		return
	}
	if stmt.Background {
		child := *ctx
		ctx = &child
	}
	scanShellSubstitutions(stmt, *ctx, commands)
	scanShellCommand(stmt.Cmd, stmt.Redirs, ctx, commands)
}

func scanShellCommand(command syntax.Command, redirects []*syntax.Redirect, ctx *shellScanContext, commands *[]shellCommand) {
	switch node := command.(type) {
	case *syntax.CallExpr:
		scanShellCall(node, redirects, ctx, commands)
	case *syntax.DeclClause:
		args := []shellWord{{Text: node.Variant.Value}}
		for _, assignment := range node.Args {
			if assignment.Name != nil {
				if ctx.AllExport && assignment.Value != nil && setupPackageSelectionEnvironmentKey(assignment.Name.Value) {
					ctx.addPackageExports(assignment.Name.Value)
				}
				if assignment.Name.Value == "NODE_ENV" && !assignment.Naked && (node.Variant.Value == "export" || ctx.AllExport || ctx.NodeProduction) {
					ctx.NodeProduction = shellProductionAssignment(assignment)
				}
				if assignment.Name.Value == "CDPATH" && !assignment.Naked {
					ctx.CDPath = shellCDPathAssignment(assignment, ctx.CDPath)
				}
				args = append(args, shellWord{Text: assignment.Name.Value})
			} else if assignment.Value != nil {
				args = append(args, shellWordFromSyntax(assignment.Value))
			}
		}
		ctx.addPackageExports(shellPackageExports(args)...)
	case *syntax.BinaryCmd:
		success, failure := scanShellBinary(node, *ctx, commands)
		*ctx = mergeShellContexts(success, failure)
	case *syntax.Subshell:
		child := *ctx
		scanShellStatements(node.Stmts, &child, commands)
	case *syntax.Block:
		scanShellStatements(node.Stmts, ctx, commands)
	case *syntax.IfClause:
		success, failure := scanShellIf(node, *ctx, commands)
		*ctx = mergeShellContexts(success, failure)
	case *syntax.WhileClause:
		first := len(*commands)
		body, done := scanShellCondition(node.Cond, *ctx, commands)
		if node.Until {
			body, done = done, body
		}
		scanShellStatements(node.Do, &body, commands)
		reviewLoopDirectory(*ctx, body, (*commands)[first:])
		*ctx = mergeShellContexts(body, done)
	case *syntax.ForClause:
		first := len(*commands)
		body := *ctx
		scanShellStatements(node.Do, &body, commands)
		reviewLoopDirectory(*ctx, body, (*commands)[first:])
		*ctx = mergeShellContexts(*ctx, body)
	case *syntax.CaseClause:
		original := *ctx
		for _, item := range node.Items {
			branch := original
			scanShellStatements(item.Stmts, &branch, commands)
			*ctx = mergeShellContexts(*ctx, branch)
		}
	case *syntax.TimeClause:
		scanShellStatement(node.Stmt, ctx, commands)
	case *syntax.CoprocClause:
		child := *ctx
		scanShellStatement(node.Stmt, &child, commands)
	case *syntax.FuncDecl:
		// Definition is not execution. A function can select packages and
		// change directories in its caller. Treat the call as opaque in setup.
		if ctx.TrackFailures {
			ctx.ShellFunctions = appendUniqueString(slices.Clip(ctx.ShellFunctions), node.Name.Value)
		} else {
			child := *ctx
			scanShellStatement(node.Body, &child, commands)
		}
	}
}

// Conditions and bodies can run again from the preceding iteration's
// final directory. Keep reference mapping separate from setup scope review.
func reviewLoopDirectory(start, end shellScanContext, commands []shellCommand) {
	if !start.TrackFailures || !end.DirDynamic && start.Dir == end.Dir {
		return
	}
	for i := range commands {
		commands[i].DirDynamic = true
	}
}

// A directory must be shared by all branches to be known. An export
// affecting package selection on any branch is enough to require review.
func mergeShellContexts(a, b shellScanContext) shellScanContext {
	for _, name := range b.ShellFunctions {
		a.ShellFunctions = appendUniqueString(slices.Clip(a.ShellFunctions), name)
	}
	a.NodeProduction = a.NodeProduction && b.NodeProduction
	a.AllExport = a.AllExport || b.AllExport
	a.Errexit = a.Errexit && b.Errexit
	a.MayReturn = a.MayReturn || b.MayReturn
	a.Physical = a.Physical || b.Physical
	a.PhysicalMode = a.PhysicalMode || b.PhysicalMode
	a.CDPath = a.CDPath || b.CDPath
	if a.DirDynamic || b.DirDynamic || a.Dir != b.Dir {
		a.Dir, a.DirDynamic = "", true
	}
	a.addPackageExports(b.PackageExports...)
	return a
}

// Bash ignores -e throughout a condition, even in nested blocks. Restore
// that behavior's scope without losing explicit changes to the shell options.
func scanShellCondition(stmts []*syntax.Stmt, start shellScanContext, commands *[]shellCommand) (shellScanContext, shellScanContext) {
	condition := start
	condition.IgnoreErrexit = true
	success, failure := scanShellSequence(stmts, condition, commands)
	success.IgnoreErrexit, failure.IgnoreErrexit = start.IgnoreErrexit, start.IgnoreErrexit
	return success, failure
}

// Keep success and failure separate until the caller knows which paths
// continue. A sequence discards every exit status except the last one.
func scanShellSequence(stmts []*syntax.Stmt, start shellScanContext, commands *[]shellCommand) (success, failure shellScanContext) {
	success, failure = start, start
	for _, stmt := range stmts {
		success, failure = scanShellOutcomes(stmt, start, commands)
		// A standalone failed cd under bash -e cannot reach the next
		// statement. Short circuits and negated conditions can continue.
		if _, simple := stmt.Cmd.(*syntax.CallExpr); simple && !stmt.Negated && success.Errexit && !start.IgnoreErrexit {
			start = success
		} else {
			start = mergeShellContexts(success, failure)
		}
	}
	return success, failure
}

// A conditional returns the status of the branch it actually runs.
func scanShellIf(node *syntax.IfClause, start shellScanContext, commands *[]shellCommand) (shellScanContext, shellScanContext) {
	if len(node.Cond) == 0 {
		return scanShellSequence(node.Then, start, commands)
	}
	thenCtx, elseCtx := scanShellCondition(node.Cond, start, commands)
	success, failure := scanShellSequence(node.Then, thenCtx, commands)
	if node.Else == nil {
		return mergeShellContexts(success, elseCtx), failure
	}
	elseSuccess, elseFailure := scanShellIf(node.Else, elseCtx, commands)
	return mergeShellContexts(success, elseSuccess), mergeShellContexts(failure, elseFailure)
}

func scanShellOutcomes(stmt *syntax.Stmt, start shellScanContext, commands *[]shellCommand) (success, failure shellScanContext) {
	if stmt == nil {
		return start, start
	}
	if stmt.Background {
		scanShellStatement(stmt, &start, commands)
		return start, start
	}
	scanShellSubstitutions(stmt, start, commands)
	ignore := start.IgnoreErrexit
	start.IgnoreErrexit = ignore || stmt.Negated
	switch node := stmt.Cmd.(type) {
	case *syntax.BinaryCmd:
		success, failure = scanShellBinary(node, start, commands)
	case *syntax.TimeClause:
		success, failure = scanShellOutcomes(node.Stmt, start, commands)
	case *syntax.IfClause:
		success, failure = scanShellIf(node, start, commands)
	case *syntax.Subshell:
		child := start
		scanShellStatements(node.Stmts, &child, commands)
		// Only the status escapes. Keep the parent directory and environment.
		success, failure = start, start
	case *syntax.Block:
		success, failure = scanShellSequence(node.Stmts, start, commands)
	case *syntax.CallExpr:
		// A failed cd leaves the directory unchanged.
		success, failure = start, start
		if scanShellCall(node, stmt.Redirs, &success, commands) {
			failure.DirDynamic = true
		}
		// Assignments survive a failed substitution. An unset with
		// multiple names may also return nonzero after changing a variable.
		if len(node.Args) == 0 || node.Args[0].Lit() == "unset" && len(stmt.Redirs) == 0 {
			failure.NodeProduction = success.NodeProduction
			failure.CDPath = success.CDPath
		}
	default:
		success = start
		scanShellCommand(stmt.Cmd, stmt.Redirs, &success, commands)
		failure = mergeShellContexts(start, success)
		if _, declaration := node.(*syntax.DeclClause); declaration {
			failure.NodeProduction = success.NodeProduction
			failure.CDPath = success.CDPath
		}
	}
	if stmt.Negated {
		success.IgnoreErrexit, failure.IgnoreErrexit = ignore, ignore
		return failure, success
	}
	return success, failure
}

// These Bash wrappers keep builtins in the current shell. An external
// launcher such as env cannot change the parent shell's directory.
func shellBuiltinArgs(args []shellWord) []shellWord {
	for len(args) > 0 && !args[0].Dynamic {
		switch args[0].Text {
		case "command":
			next, ok := commandWrappedCommandArgs(args[1:])
			if !ok {
				return args
			}
			args = next
		case "builtin":
			args = args[1:]
			if len(args) > 0 && args[0].Text == "--" {
				args = args[1:]
			}
		default:
			return args
		}
	}
	return args
}

// A bare return preserves the failure status. A successful return can
// instead hand the shell back to the next phase of the check.
func shellFailureTerminates(args []shellWord) bool {
	if len(args) == 0 || args[0].Dynamic {
		return false
	}
	switch args[0].Text {
	case "exit":
		return true
	case "return":
		if len(args) == 1 {
			return true
		}
		status, err := strconv.ParseUint(args[1].Text, 10, 8)
		return err == nil && status != 0
	}
	return false
}

func scanShellBinary(node *syntax.BinaryCmd, start shellScanContext, commands *[]shellCommand) (success, failure shellScanContext) {
	leftOK, leftFail := scanShellCondition([]*syntax.Stmt{node.X}, start, commands)
	switch node.Op {
	case syntax.AndStmt:
		rightOK, rightFail := scanShellOutcomes(node.Y, leftOK, commands)
		return rightOK, mergeShellContexts(leftFail, rightFail)
	case syntax.OrStmt:
		rightOK, rightFail := scanShellOutcomes(node.Y, leftFail, commands)
		if call, ok := node.Y.Cmd.(*syntax.CallExpr); ok && shellFailureTerminates(shellBuiltinArgs(shellWordsFromSyntax(call.Args))) {
			// Only the left operand can continue past a terminating guard.
			return leftOK, leftOK
		}
		return mergeShellContexts(leftOK, rightOK), rightFail
	default:
		// Pipeline stages run in separate shells.
		right := start
		scanShellStatement(node.Y, &right, commands)
		return start, start
	}
}

func (ctx *shellScanContext) addPackageExports(keys ...string) {
	for _, key := range keys {
		ctx.PackageExports = appendUniqueString(slices.Clip(ctx.PackageExports), key)
	}
}

// A wrapped export is a call in the syntax tree, while a direct export
// is a declaration. Track only the names of package-selection settings.
func shellPackageExports(args []shellWord) []string {
	var keys []string
	if len(args) == 0 || args[0].Dynamic {
		return keys
	}
	export := args[0].Text == "export"
	if !export && args[0].Text != "declare" && args[0].Text != "typeset" {
		return keys
	}
	for _, arg := range args[1:] {
		if strings.HasPrefix(arg.Text, "-") {
			if strings.ContainsAny(arg.Text, "pfn") {
				return keys
			}
			export = export || strings.Contains(arg.Text, "x")
			continue
		}
		key, _, _ := strings.Cut(arg.Text, "=")
		if export && setupPackageSelectionEnvironmentKey(key) {
			keys = append(keys, key)
		}
	}
	return keys
}

func shellProductionAssignment(assign *syntax.Assign) bool {
	value := shellWordFromSyntax(assign.Value)
	return !value.Dynamic && value.Text == "production" && !assign.Append
}

func shellCDPathAssignment(assign *syntax.Assign, current bool) bool {
	value := shellWordFromSyntax(assign.Value)
	return value.Dynamic || value.Text != "" || assign.Append && current
}

// A sourced script or shell function can change its caller's directory
// before returning a failure. A failed cd leaves the directory intact.
func scanShellCall(call *syntax.CallExpr, redirects []*syntax.Redirect, ctx *shellScanContext, commands *[]shellCommand) (mayMoveOnFailure bool) {
	if call == nil {
		return
	}
	for _, assign := range call.Assigns {
		if ctx.AllExport && len(call.Args) == 0 && assign.Name != nil && setupPackageSelectionEnvironmentKey(assign.Name.Value) {
			ctx.addPackageExports(assign.Name.Value)
		}
		if assign.Name != nil && assign.Name.Value == "NODE_ENV" {
			if len(call.Args) != 0 {
				defer func(previous bool) { ctx.NodeProduction = previous }(ctx.NodeProduction)
			}
			if len(call.Args) != 0 || ctx.AllExport || ctx.NodeProduction {
				ctx.NodeProduction = shellProductionAssignment(assign)
			}
		}
		if assign.Name != nil && assign.Name.Value == "CDPATH" {
			if len(call.Args) != 0 {
				// A command prefix overrides the path only for this call.
				defer func(previous bool) { ctx.CDPath = previous }(ctx.CDPath)
			}
			ctx.CDPath = shellCDPathAssignment(assign, ctx.CDPath)
		}
	}
	if len(call.Args) == 0 {
		return
	}
	args := shellWordsFromSyntax(call.Args)
	if !args[0].Dynamic && slices.Contains(ctx.ShellFunctions, args[0].Text) {
		// Shell functions take precedence over builtins such as test.
		ctx.DirDynamic = true
		args[0].Dynamic = true
		*commands = append(*commands, shellCommand{Args: args, Redirects: redirects, DirDynamic: true})
		return true
	}
	args = shellBuiltinArgs(args)
	ctx.addPackageExports(shellPackageExports(args)...)
	commandName := ""
	commandDynamic := true
	if len(args) > 0 {
		commandName = normalizeCommandInvocationToken(args[0].Text)
		commandDynamic = args[0].Dynamic
	}
	if !commandDynamic && (commandName == "export" || commandName == "declare" || commandName == "typeset") {
		for _, arg := range args[1:] {
			if value, ok := strings.CutPrefix(arg.Text, "CDPATH="); ok {
				ctx.CDPath = arg.Dynamic || value != ""
			}
		}
	}
	if !commandDynamic && commandName == "unset" {
		for _, arg := range args[1:] {
			if arg.Dynamic || arg.Text == "-f" {
				break
			}
			switch arg.Text {
			case "NODE_ENV":
				ctx.NodeProduction = false
			case "CDPATH":
				ctx.CDPath = false
			}
		}
	}
	if !commandDynamic && commandName == "set" {
		for i := 1; i < len(args); i++ {
			arg := args[i]
			if arg.Dynamic || len(arg.Text) < 2 || arg.Text == "--" || (arg.Text[0] != '+' && arg.Text[0] != '-') {
				break
			}
			enable := arg.Text[0] == '-'
			flags := arg.Text[1:]
			option := ""
			if strings.HasSuffix(flags, "o") && i+1 < len(args) {
				i++
				option = args[i].Text
			}
			if strings.Contains(flags, "a") || option == "allexport" {
				ctx.AllExport = enable
			}
			if strings.Contains(flags, "e") || option == "errexit" {
				ctx.Errexit = enable
			}
			if strings.Contains(flags, "P") || option == "physical" {
				ctx.PhysicalMode = enable
			}
		}
	}
	if !commandDynamic && commandName == "return" && (len(args) == 1 || !shellFailureTerminates(args)) {
		ctx.MayReturn = true
	}
	sourced := (commandName == "source" || commandName == ".") && !shellActivatesVirtualenv(args[1:])
	if commandDynamic || sourced || commandName == "eval" {
		// A dynamic name can resolve to a builtin or function. Preserve the
		// launch directory but do not assume the caller keeps it.
		*commands = append(*commands, shellCommand{Args: args, Redirects: redirects, Dir: ctx.Dir, DirDynamic: ctx.DirDynamic, CDPath: ctx.CDPath, Physical: ctx.Physical, NodeProduction: ctx.NodeProduction})
		ctx.DirDynamic = true
		return true
	}
	if !commandDynamic && (commandName == "pushd" || commandName == "popd") {
		ctx.DirDynamic = true
		return false
	}
	if !commandDynamic && commandName == "cd" {
		physical := ctx.PhysicalMode
		operands := args[1:]
		for len(operands) > 0 && !operands[0].Dynamic && strings.HasPrefix(operands[0].Text, "-") {
			option := operands[0].Text
			operands = operands[1:]
			if option == "--" {
				break
			}
			if i := strings.LastIndexAny(option, "LP"); i >= 0 {
				physical = option[i] == 'P'
			}
			if option == "-" || strings.Trim(option[1:], "LPe@") != "" {
				ctx.DirDynamic = true
				return
			}
		}
		if len(operands) != 1 || operands[0].Dynamic || operands[0].Text == "-" || ctx.DirDynamic {
			ctx.DirDynamic = true
			return
		}
		// A glob can match a different directory in the uploaded tree.
		// Quoted segments are separate nodes and keep their literal meaning.
		for _, part := range call.Args[len(call.Args)-1].Parts {
			if lit, ok := part.(*syntax.Lit); ok && strings.ContainsAny(lit.Value, "*?[") {
				ctx.DirDynamic = true
				return
			}
		}
		// In physical mode a symlink is followed before processing '..'.
		// The lexical scanner cannot establish the resulting parent.
		ctx.Physical = ctx.Physical || physical
		if ctx.Physical && strings.Contains("/"+operands[0].Text+"/", "/../") {
			ctx.DirDynamic = true
			return
		}
		// CDPATH can redirect a bare relative directory to another package.
		if first, _, _ := strings.Cut(operands[0].Text, "/"); ctx.CDPath && first != "." && first != ".." {
			ctx.DirDynamic = true
			return
		}
		nextDir, ok := resolveMakeDir(ctx.Dir, operands[0].Text)
		if !ok || ctx.MayReturn && ctx.Dir != nextDir {
			ctx.DirDynamic = true
			return
		}
		ctx.Dir = nextDir
		ctx.DirDynamic = false
		return
	}
	*commands = append(*commands, shellCommand{Args: args, Redirects: redirects, Dir: ctx.Dir, DirDynamic: ctx.DirDynamic, CDPath: ctx.CDPath, Physical: ctx.Physical, NodeProduction: ctx.NodeProduction})
	return false
}

// shellActivatesVirtualenv reports whether the operands of a source command
// name a Python virtual environment's activation script by a literal path.
// Activation exports VIRTUAL_ENV and PATH; it does not change the directory.
func shellActivatesVirtualenv(operands []shellWord) bool {
	return len(operands) == 1 && !operands[0].Dynamic &&
		(operands[0].Text == "bin/activate" || strings.HasSuffix(operands[0].Text, "/bin/activate"))
}

func shellWordsFromSyntax(words []*syntax.Word) []shellWord {
	out := make([]shellWord, 0, len(words))
	for _, word := range words {
		out = append(out, shellWordFromSyntax(word))
	}
	return out
}

func shellWordFromSyntax(word *syntax.Word) shellWord {
	if word == nil {
		return shellWord{}
	}
	text, dynamic := staticShellWordParts(word.Parts, false)
	if strings.Contains(text, dynamicCommandTokenText) {
		dynamic = true
	}
	return shellWord{Text: text, Dynamic: dynamic}
}

func staticShellWordParts(parts []syntax.WordPart, doubleQuoted bool) (string, bool) {
	var out strings.Builder
	for _, part := range parts {
		switch value := part.(type) {
		case *syntax.Lit:
			// The parser retains backslashes. Inside double quotes only
			// shell metacharacters lose their escape.
			for i := 0; i < len(value.Value); i++ {
				if value.Value[i] == '\\' && i+1 < len(value.Value) &&
					(!doubleQuoted || strings.IndexByte("\\\"$`", value.Value[i+1]) >= 0) {
					i++
				}
				out.WriteByte(value.Value[i])
			}
		case *syntax.SglQuoted:
			if value.Dollar && strings.Contains(value.Value, "\\") {
				return out.String(), true // ANSI-C quoting needs a different decoder.
			}
			out.WriteString(value.Value)
		case *syntax.DblQuoted:
			text, dynamic := staticShellWordParts(value.Parts, true)
			out.WriteString(text)
			if dynamic {
				return out.String(), true
			}
		default:
			return out.String(), true
		}
	}
	return out.String(), false
}

func normalizeShellCommandForParse(command string) string {
	command = normalizeShellLineContinuations(command)
	command = replaceGitHubActionsExpressions(command)
	command = strings.ReplaceAll(command, "$(READYCI)", "readyci")
	command = strings.ReplaceAll(command, "$(MAKE)", "make")
	return stripMakeRecipeCommandPrefixes(command)
}

func replaceGitHubActionsExpressions(command string) string {
	var out strings.Builder
	for i := 0; i < len(command); i++ {
		if strings.HasPrefix(command[i:], "${{") {
			end := strings.Index(command[i+3:], "}}")
			if end < 0 {
				out.WriteString(dynamicCommandTokenText)
				break
			}
			out.WriteString(dynamicCommandTokenText)
			i += 3 + end + len("}}") - 1
			continue
		}
		out.WriteByte(command[i])
	}
	return out.String()
}

func stripMakeRecipeCommandPrefixes(command string) string {
	var out strings.Builder
	atCommandStart := true
	for i := 0; i < len(command); i++ {
		ch := command[i]
		if atCommandStart {
			for i < len(command) && (command[i] == ' ' || command[i] == '\t') {
				out.WriteByte(command[i])
				i++
			}
			for i < len(command) && (command[i] == '@' || command[i] == '+' || command[i] == '-') {
				i++
			}
			if i >= len(command) {
				break
			}
			ch = command[i]
			atCommandStart = false
		}
		out.WriteByte(ch)
		switch ch {
		case '\\':
			// An escaped separator (such as find -exec's \;) is an
			// argument, so the next option still needs its leading dash.
			if i+1 < len(command) {
				i++
				out.WriteByte(command[i])
			}
		case '\n', ';':
			atCommandStart = true
		case '&':
			atCommandStart = true
			if i+1 < len(command) && command[i+1] == '&' {
				out.WriteByte(command[i+1])
				i++
			}
		case '|':
			atCommandStart = true
			if i+1 < len(command) && command[i+1] == '|' {
				out.WriteByte(command[i+1])
				i++
			}
		}
	}
	return out.String()
}
