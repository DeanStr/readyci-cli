package main

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"
	"unicode"

	"github.com/DeanStr/readyci-cli/pkg/config"
	"mvdan.cc/sh/v3/syntax"
)

func scanRepoCargo(ctx context.Context, cwd string) *repoCargoMap {
	if !fileExists(filepath.Join(cwd, "Cargo.toml")) {
		return nil
	}
	cargoCtx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	report, err := buildCargoAffectedReport(cargoCtx, cwd, "rust-")
	if err != nil || len(report.Packages) == 0 {
		return nil
	}
	out := repoCargoMap{WorkspaceRoot: report.WorkspaceRoot}
	for _, pkg := range report.Packages {
		out.Packages = append(out.Packages, repoCargoPackageMap{
			Name:       pkg.Name,
			Path:       pkg.Path,
			Check:      pkg.Check,
			Dependents: append([]string(nil), pkg.Dependents...),
		})
	}
	for _, rule := range report.Rules {
		out.Rules = append(out.Rules, repoCargoRuleMap{
			Paths:  append([]string(nil), rule.Paths...),
			Checks: append([]string(nil), rule.Checks...),
		})
	}
	return &out
}

func scanRepoGoModules(cwd string) []repoGoModuleMap {
	modules := detectGoModules(cwd)
	out := make([]repoGoModuleMap, 0, len(modules))
	for _, module := range modules {
		out = append(out, repoGoModuleMap{Path: displayRel(module)})
	}
	return out
}

func scanRepoNodePackages(cwd string) []repoNodePackageMap {
	var out []repoNodePackageMap
	for _, pkg := range detectNodePackages(cwd) {
		raw := pkg.manifest
		packageManager := strings.TrimSpace(pkg.PackageManager)
		if packageManager == "" {
			packageManager = strings.TrimSpace(pkg.Manager)
		}
		scripts := sortedStringMapKeys(raw.Scripts)
		contracts := make([]string, 0)
		for _, name := range scripts {
			command := strings.ToLower(raw.Scripts[name])
			if strings.Contains(name, "contract") || strings.Contains(command, "openapi") {
				contracts = append(contracts, name)
			}
		}
		out = append(out, repoNodePackageMap{
			Path:            displayRel(pkg.Rel),
			PackageManager:  packageManager,
			Lockfile:        pkg.LockfileRel,
			PreferredScript: pkg.ScriptName,
			Scripts:         scripts,
			ContractScripts: contracts,
			HasVite:         isLikelyVitePackage(pkg),
			HasReact:        packageUses(raw, "react"),
			HasPlaywright:   pkg.HasPlaywright,
		})
	}
	return out
}

func scanRepoOpenAPI(cwd string, nodes []repoNodePackageMap, cfg config.ProjectConfig) []repoOpenAPIMap {
	var sources []string
	for _, rel := range []string{"docs/api/openapi.yaml", "docs/api/openapi.yml", "openapi.yaml", "openapi.yml"} {
		if fileExists(filepath.Join(cwd, filepath.FromSlash(rel))) {
			sources = append(sources, rel)
		}
	}
	var out []repoOpenAPIMap
	for _, source := range sources {
		item := repoOpenAPIMap{Source: source}
		for _, node := range nodes {
			if len(node.ContractScripts) > 0 {
				item.GeneratedConsumers = appendUniqueString(item.GeneratedConsumers, node.Path)
			}
		}
		for _, name := range sortedCheckNames(cfg.Checks) {
			lowerName := strings.ToLower(name)
			lowerCommand := strings.ToLower(cfg.Checks[name].Command)
			if strings.Contains(lowerName, "spec") || strings.Contains(lowerName, "contract") || strings.Contains(lowerCommand, "openapi") || strings.Contains(lowerCommand, "spectral") {
				item.CheckCandidates = appendUniqueString(item.CheckCandidates, name)
			}
		}
		out = append(out, item)
	}
	return out
}

func scanRepoOpsPaths(cwd string) []string {
	var out []string
	for _, rel := range []string{"deploy", "ops", "infra", ".github/workflows"} {
		if info, err := os.Stat(filepath.Join(cwd, filepath.FromSlash(rel))); err == nil && info.IsDir() {
			out = appendUniqueString(out, rel)
		}
	}
	for _, pattern := range []string{"Dockerfile", "docker-compose*.yml", "docker-compose*.yaml", "compose.yml", "compose.yaml", "Caddyfile"} {
		matches, err := filepath.Glob(filepath.Join(cwd, filepath.FromSlash(pattern)))
		if err != nil {
			continue
		}
		for _, match := range matches {
			if info, statErr := os.Stat(match); statErr == nil && !info.IsDir() {
				out = appendUniqueString(out, relPath(cwd, match))
			}
		}
	}
	sort.Strings(out)
	return out
}

func scanRepoShellPaths(cwd string) []string {
	var out []string
	_ = filepath.WalkDir(cwd, func(path string, entry os.DirEntry, err error) error {
		if err != nil || path == cwd {
			return nil
		}
		if entry.IsDir() {
			switch entry.Name() {
			case ".git", "node_modules", "target", "dist", "coverage", "vendor":
				return filepath.SkipDir
			}
			return nil
		}
		rel := relPath(cwd, path)
		rel = filepath.ToSlash(rel)
		if strings.HasSuffix(rel, ".sh") || strings.HasPrefix(rel, "scripts/git-hooks/") {
			out = appendUniqueString(out, rel)
			if len(out) >= 50 {
				return filepath.SkipAll
			}
		}
		return nil
	})
	sort.Strings(out)
	return out
}

func inferRepoImportCandidates(report repoMapReport) []repoImportCandidate {
	var out []repoImportCandidate
	for _, target := range report.Make.Targets {
		if !isLikelyVerificationMakeTarget(target.Name) {
			continue
		}
		dir := makeDirForPath(target.Path)
		display := target.Name
		command := "make -f " + shellQuoteArg(filepath.Base(target.Path)) + " -- " + shellQuoteArg(target.Name)
		if dir != "" {
			display = dir + ":" + target.Name
			command = "make -C " + shellQuoteArg(dir) + " -f " + shellQuoteArg(filepath.Base(target.Path)) + " -- " + shellQuoteArg(target.Name)
		}
		out = append(out, repoImportCandidate{
			ID:                 "make:" + target.Path + ":" + target.Name,
			Source:             "make",
			WorkingDirectories: []string{dir},
			Name:               "target " + display,
			Command:            command,
			Check:              checkNameFromMakeTarget(target.Name, dir),
			Reason:             "Make target looks like an existing verification entrypoint.",
			Confidence:         0.7,
			Evidence:           []string{target.Path + ":" + fmt.Sprint(target.Line)},
			Requirements:       []string{"Review the Make target's toolchain, dependency, service, and network requirements."},
		})
		if target.Conditional {
			out[len(out)-1].Unsupported = []string{"Make target is defined conditionally; configure its required variables explicitly"}
		}
	}
	for _, ref := range report.CheckReferences {
		if ref.Source != "make" || ref.Check == "" {
			continue
		}
		out = append(out, repoImportCandidate{
			Source:     "make",
			Name:       ref.Context,
			Check:      ref.Check,
			Reason:     "Make wrapper already delegates to readyci check.",
			Confidence: 0.86,
			Evidence:   []string{formatRefLocation(ref)},
		})
	}
	for _, workflow := range report.GitHubActions.Workflows {
		if len(workflow.Problems) > 0 {
			out = append(out, repoImportCandidate{ID: "github-actions:" + workflow.Path + ":uninspectable", Source: "github-actions", Name: "uninspectable workflow test scope", ScopeUnknown: true, Evidence: []string{workflow.Path}, Unsupported: append([]string(nil), workflow.Problems...)})
		}
		for _, job := range workflow.Jobs {
			if len(job.Commands) == 0 && len(job.Unsupported) == 0 {
				continue
			}
			var review workflowShellReview
			if review.isOperationalWorkflowJob(workflow, job) || !isLikelyVerificationWorkflowJob(workflow, job) {
				continue
			}
			var directories []string
			for _, step := range job.RunSteps {
				directories = appendUniqueString(directories, step.WorkingDirectory)
			}
			unsupported := append([]string(nil), job.Unsupported...)
			if review.dynamicPayload {
				unsupported = append(unsupported, "unsupported shell commands or redirections require manual translation")
			}
			unsupported = append(unsupported, setupWorkflowMakeRequirements(report.Make, job.RunSteps)...)
			workflowUnresolved := setupUnresolvedForCheck(job.RuntimeUnresolved, setupImportCheckName(repoImportCandidate{Name: job.Name}))
			out = append(out, repoImportCandidate{
				ID:                   defaultString(job.ID, "github-actions:"+workflow.Path+":"+job.Name),
				ParentJobID:          job.ParentJobID,
				changeJobOrder:       job.changeJobOrder,
				ScopeUnknown:         job.ScopeUnknown || review.dynamicPayload,
				Matrix:               job.Matrix,
				RunSteps:             append([]repoWorkflowRunStep(nil), job.RunSteps...),
				Prepare:              append([]string(nil), job.Prepare...),
				Timeout:              job.Timeout,
				Source:               "github-actions",
				Name:                 job.Name,
				Command:              joinImportedSteps(job.RunSteps),
				Runtimes:             append([]string(nil), job.Runtimes...),
				RuntimeRequirements:  job.RuntimeRequirements,
				RuntimePins:          copyStringMap(job.RuntimePins),
				RuntimeNotes:         append([]string(nil), job.RuntimeNotes...),
				Unresolved:           workflowUnresolved,
				WorkflowUnresolved:   workflowUnresolved,
				WorkingDirectories:   directories,
				Reason:               "Review the job commands and confirm which tests they run.",
				Confidence:           0.74,
				Evidence:             []string{workflow.Path},
				Requirements:         append([]string{"Select a runner image with the required toolchains; provider runner images are not imported."}, job.Requirements...),
				Unsupported:          uniqueStrings(unsupported),
				AutomaticUnsupported: append([]string(nil), job.AutomaticUnsupported...),
			})
		}
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].Source == out[j].Source {
			if out[i].Name == out[j].Name {
				return out[i].ID < out[j].ID
			}
			return out[i].Name < out[j].Name
		}
		return out[i].Source < out[j].Source
	})
	return uniqueRepoImportCandidates(out)
}

func isLikelyVerificationWorkflowJob(workflow repoWorkflowMap, job repoWorkflowJob) bool {
	if job.ScopeUnknown {
		return true
	}
	if isLikelyVerificationWorkflowName(workflow.Path) || isLikelyVerificationWorkflowName(job.Name) {
		return true
	}
	for _, command := range job.Commands {
		if len(readyCIChecksFromCommand(command)) > 0 {
			return true
		}
		for _, invocation := range makeInvocationsFromCommand(command) {
			if isLikelyVerificationMakeTarget(invocation.Target) {
				return true
			}
		}
		if shellCommandLooksLikeVerification(command) {
			return true
		}
	}
	return false
}

type workflowShellReview struct {
	dynamicPayload bool
}

func (review *workflowShellReview) isOperationalWorkflowJob(workflow repoWorkflowMap, job repoWorkflowJob) bool {
	namePath := strings.ToLower(workflow.Path + " " + job.Name)
	if hasSeparatedMarker(namePath, "deploy") || hasSeparatedMarker(namePath, "deployment") || hasSeparatedMarker(namePath, "publish") {
		return true
	}
	// Analyze command boundaries consistently for multiline steps and directory
	// wrappers without changing the commands that will actually be executed.
	commands := strings.ToLower(strings.Join(strings.Fields(strings.Join(job.Commands, "\n")), " "))
	for _, command := range job.Commands {
		if review.commandPublishes(command) {
			return true
		}
	}
	if hasSeparatedMarker(namePath, "release") && strings.Contains(commands, "gh release") {
		return true
	}
	if hasSeparatedMarker(namePath, "release") && shellCommandLooksLikeReleaseOperation(commands) {
		return true
	}
	return false
}

// npm and RubyGems accept unambiguous command prefixes. Shorter
// prefixes such as npm un select other commands.
func packagePublicationCommand(manager, command string) bool {
	switch manager {
	case "npm":
		return len(command) >= 2 && strings.HasPrefix("publish", command) ||
			len(command) >= 3 && strings.HasPrefix("unpublish", command)
	case "gem":
		return len(command) >= 2 && strings.HasPrefix("push", command) ||
			command != "" && strings.HasPrefix("yank", command)
	case "pnpm", "yarn", "bun":
		return command == "publish" || command == "unpublish"
	}
	return false
}

var workflowOperations = []string{
	"gh release create",
	"gh release upload",
	"gh release delete-asset",
	"cargo publish",
	"rake release",
	"docker push",
	"kubectl apply",
	"terraform apply",
	"wrangler deploy",
	"pages deploy",
	"readyci-api-deploy",
	"readyci-pages-deploy",
	"readyci-worker-deploy",
}

func operationalWorkflowCommand(command string) bool {
	// Opaque launchers may forward shell text with no spaces around
	// operators. Keep punctuation inside names such as publish-check.
	words := strings.FieldsFunc(command, func(r rune) bool {
		return unicode.IsSpace(r) || strings.ContainsRune(";&|()<>`\"'", r)
	})
	for i := 1; i < len(words); i++ {
		if packagePublicationCommand(strings.ToLower(words[i-1]), strings.ToLower(words[i])) {
			return true
		}
	}
	commands := " " + strings.ToLower(strings.Join(words, " ")) + " "
	for _, marker := range workflowOperations {
		if strings.Contains(commands, " "+marker+" ") {
			return true
		}
	}
	return false
}

// timeout consumes its options and one duration before the executable.
func timeoutCommand(args []shellWord) []shellWord {
	for len(args) > 0 && !args[0].Dynamic && strings.HasPrefix(args[0].Text, "-") {
		option := args[0].Text
		args = args[1:]
		if option == "--" {
			break
		}
		switch option {
		case "-s", "--signal", "-k", "--kill-after":
			if len(args) == 0 {
				return nil
			}
			args = args[1:]
		}
	}
	if len(args) == 0 {
		return nil
	}
	return args[1:]
}

// Exclude publishing operations from verification imports. Local builds
// such as gem build or publishToMavenLocal do not publish remotely.
func (review *workflowShellReview) commandPublishes(command string) bool {
	// Walk executable calls even inside substitutions, assignments and
	// redirects. Literal arguments containing command text are not calls.
	source := normalizeShellCommandForParse(command)
	file, err := syntax.NewParser().Parse(strings.NewReader(source), "")
	if err != nil {
		review.dynamicPayload = true
		return false
	}
	// A launcher may receive a command through a parameter expansion.
	// Record possible values independently of lexical order, since a
	// function body can run after assignments further down the script.
	operations := map[string]bool{}
	syntax.Walk(file, func(node syntax.Node) bool {
		if a, ok := node.(*syntax.Assign); ok && a.Name != nil && a.Value != nil {
			if operationalWorkflowCommand(source[a.Value.Pos().Offset():a.Value.End().Offset()]) {
				operations[a.Name.Value] = true
			}
		}
		return true
	})
	publishes := false
	// Imports copy commands verbatim. Do not try to reconstruct executable
	// scripts from pipes, redirects or input supplied by another process.
	syntax.Walk(file, func(node syntax.Node) bool {
		if publishes {
			return false
		}
		switch cmd := node.(type) {
		case *syntax.BinaryCmd:
			if (cmd.Op == syntax.Pipe || cmd.Op == syntax.PipeAll) && !workflowPipeFilter(cmd.Y) {
				review.dynamicPayload = true
			}
		case *syntax.Redirect:
			if !workflowLogRedirect(cmd) {
				review.dynamicPayload = true
			}
		case *syntax.ProcSubst:
			review.dynamicPayload = true
		case *syntax.CallExpr:
			words := shellWordsFromSyntax(cmd.Args)
			// shellWord.Text stops at the first expansion. Inspect the
			// entire source of dynamic payloads for literal operations,
			// without treating data printed to stdout as executable.
			name, _ := setupRubyCommand(executableShellArgs(words))
			switch name {
			case "", "echo", "printf", "test", "[", "grep", "cat":
			default:
				for i, word := range words {
					if !word.Dynamic {
						continue
					}
					arg := cmd.Args[i]
					if operationalWorkflowCommand(source[arg.Pos().Offset():arg.End().Offset()]) {
						review.dynamicPayload = true
					}
					if len(operations) > 0 {
						syntax.Walk(arg, func(node syntax.Node) bool {
							if p, ok := node.(*syntax.ParamExp); ok && p.Param != nil && operations[p.Param.Value] {
								review.dynamicPayload = true
							}
							return !review.dynamicPayload
						})
					}
				}
			}
			publishes = review.invocationPublishes(words)
		}
		return true
	})
	return publishes
}

// Only allow filters that consume data without interpreting it as code.
func workflowPipeFilter(stmt *syntax.Stmt) bool {
	call, ok := stmt.Cmd.(*syntax.CallExpr)
	if !ok || len(call.Args) == 0 {
		return false
	}
	switch call.Args[0].Lit() {
	case "grep", "wc", "cat", "true", "false":
		return true
	}
	return false
}

func workflowLogRedirect(redirect *syntax.Redirect) bool {
	switch redirect.Op {
	case syntax.DplOut:
		if redirect.Word.Lit() == "1" || redirect.Word.Lit() == "2" {
			return true
		}
		fallthrough
	case syntax.RdrOut, syntax.AppOut, syntax.RdrClob, syntax.RdrAll, syntax.AppAll:
		target := shellWordFromSyntax(redirect.Word)
		switch target.Text {
		case "/dev/null", "/dev/stdout", "/dev/stderr", "/dev/fd/1", "/dev/fd/2":
			return !target.Dynamic
		}
	}
	return false
}

func (review *workflowShellReview) invocationPublishes(words []shellWord) bool {
	name, args := setupRubyCommand(executableShellArgs(words))
	if len(args) > 0 && args[0].Dynamic {
		// An unquoted expansion may disappear and expose an operational
		// command as the executable. Its effect cannot be inferred here.
		review.dynamicPayload = true
		return false
	}
	switch name {
	case "flock", "trap", "ssh", "rsh", "xargs", "sudo", "tee":
		review.dynamicPayload = true
		return false
	case "", "echo", "printf", "test", "[", "grep", "cat":
		return false
	}
	// Only the executable and its subcommand can establish an operation.
	// Parsers below handle wrappers and manager-specific options.
	operation := name
	for i := 1; i < len(args) && i <= 2; i++ {
		if args[i].Dynamic {
			if name == "rake" {
				break // The task parser below distinguishes assignments and arguments.
			}
			// A dynamic subcommand can complete a release operation.
			// Dynamic operands of a known command (e.g. cargo test) cannot.
			for _, marker := range workflowOperations {
				if strings.HasPrefix(marker, operation+" ") {
					review.dynamicPayload = true
					break
				}
			}
			break
		}
		if strings.ContainsAny(args[i].Text, " \t\n") {
			break
		}
		operation += " " + args[i].Text
	}
	if operationalWorkflowCommand(operation) {
		return true
	}
	if name == "find" {
		// Each action has its own argv, terminated by ; or {} +.
		for i := 1; i < len(args); i++ {
			switch args[i].Text {
			case "-exec", "-execdir", "-ok", "-okdir":
				start := i + 1
				for i = start; i < len(args); i++ {
					if args[i].Text == ";" || args[i].Text == "+" && i > start && args[i-1].Text == "{}" {
						break
					}
				}
				if review.invocationPublishes(args[start:i]) {
					return true
				}
			}
		}
		return false
	}
	// A literal shell can appear on either side of bundle exec.
	// Only inspect the shorter payload. Directory state is irrelevant here.
	if payload, _, ok := setupShellCommandString(args, nil); ok {
		// The static prefix can establish publication. An incomplete
		// payload otherwise stays visible for manual translation.
		if payload.Dynamic {
			review.dynamicPayload = true
		}
		return review.commandPublishes(payload.Text)
	}
	// Unwrap executors using the same argument boundaries as runtime
	// inspection so forwarded flags stay with the executable.
	if forwarded := setupExecutorArgs(name, args[1:]); len(forwarded) > 0 {
		return review.invocationPublishes(forwarded)
	}
	if review.packagePublishes(name, args) {
		return true
	}
	return review.forwardedOperation(name, args[1:])
}

func (review *workflowShellReview) packagePublishes(name string, args []shellWord) bool {
	switch name {
	case "gem":
		// Once the subcommand is known, dynamic package names and
		// version arguments cannot turn an install into a push or yank.
		for i := 1; i < len(args); i++ {
			word := args[i]
			if word.Dynamic {
				review.dynamicPayload = true
				break
			}
			if word.Text == "-C" && i+1 < len(args) && !args[i+1].Dynamic {
				i++ // RubyGems consumes the directory before resolving the command.
				continue
			}
			if !strings.HasPrefix(word.Text, "-") {
				switch word.Text {
				case "exec", "exe", "ex":
					forwarded := args[i+1:]
					for len(forwarded) > 0 && !forwarded[0].Dynamic && forwarded[0].Text == "--conservative" {
						forwarded = forwarded[1:]
					}
					if len(forwarded) > 0 && !forwarded[0].Dynamic && forwarded[0].Text == "--" {
						forwarded = forwarded[1:]
					}
					// Other options may consume an operand or select a
					// different gem. Do not guess the executable boundary.
					if len(forwarded) == 0 || strings.HasPrefix(forwarded[0].Text, "-") {
						review.dynamicPayload = true
						return false
					}
					return review.invocationPublishes(forwarded)
				}
				return packagePublicationCommand(name, word.Text)
			}
		}
	case "npm", "pnpm", "yarn", "bun":
		command := setupManagerSubcommand(name, args[1:])
		if command == nil {
			// An unrecognized option can consume an operand before
			// the subcommand. Do not lose a possible publication.
			for _, word := range args[1:] {
				if word.Dynamic || packagePublicationCommand(name, word.Text) {
					review.dynamicPayload = true
				}
			}
		}
		if len(command) > 0 && command[0].Dynamic {
			review.dynamicPayload = true
		}
		if name == "yarn" && len(command) > 2 && !command[0].Dynamic {
			// Workspace dispatch runs the remaining arguments as a Yarn
			// command in each selected project.
			switch command[0].Text {
			case "workspace":
				return review.invocationPublishes(append([]shellWord{args[0]}, command[2:]...))
			case "workspaces":
				if command[1].Text == "foreach" {
					rest := command[2:]
					for len(rest) > 0 && !rest[0].Dynamic && strings.HasPrefix(rest[0].Text, "-") {
						switch rest[0].Text {
						case "-A", "--all", "-p", "--parallel", "-t", "--topological", "-v", "--verbose", "-R", "--recursive", "-W", "--worktree", "-i", "--interlaced":
							rest = rest[1:]
						default:
							review.dynamicPayload = true
							return false
						}
					}
					return review.invocationPublishes(append([]shellWord{args[0]}, rest...))
				}
			}
		}
		if len(command) > 0 && !command[0].Dynamic && packagePublicationCommand(name, command[0].Text) {
			return true
		}
	}
	return false
}

func (review *workflowShellReview) forwardedOperation(name string, operands []shellWord) bool {
	// An opaque launcher may execute a quoted command string or
	// forward a separate argv. Neither form proves that it is safe to
	// import a known operational command as a verification step.
	var forwardedWords []string
	for _, word := range operands {
		forwardedWords = append(forwardedWords, word.Text)
	}
	if operationalWorkflowCommand(strings.Join(forwardedWords, " ")) {
		review.dynamicPayload = true
	}
	for _, word := range operands {
		// A dynamic Rake argument can follow an entirely static task
		// name. The parser retains the literal prefix up to the expansion.
		if strings.HasPrefix(word.Text, "-") {
			continue
		}
		if word.Dynamic && !(name == "rake" && strings.Contains(word.Text, "[")) {
			// Rake accepts multiple tasks as well as NAME=value assignments.
			// Any unresolved task can publish, even after an ordinary test.
			if (name == "rake" || name == "mvn" || name == "mvnw" || name == "gradle" || name == "gradlew") && !strings.Contains(word.Text, "=") {
				review.dynamicPayload = true
			}
			continue
		}
		switch name {
		case "rake":
			task, _, _ := strings.Cut(word.Text, "[")
			if task == "release" || strings.HasPrefix(task, "release:") || task == "gem:push" {
				return true
			}
		case "mvn", "mvnw":
			if word.Text == "deploy" || strings.HasPrefix(word.Text, "deploy:") {
				return true
			}
		case "gradle", "gradlew":
			task := word.Text[strings.LastIndex(word.Text, ":")+1:]
			if strings.HasPrefix(task, "publish") && !strings.HasSuffix(task, "ToMavenLocal") {
				return true
			}
		}
	}
	return false
}

func shellCommandLooksLikeReleaseOperation(command string) bool {
	lower := strings.ToLower(command)
	for _, marker := range []string{
		"build-release-artifacts",
		"draft release",
		"goreleaser",
		"minisign",
		"release artifact",
		"release_artifact",
		"release asset",
		"release_asset",
		"release signing",
		"release_version",
		"semantic-release",
		"signing key",
	} {
		if strings.Contains(lower, marker) {
			return true
		}
	}
	return false
}

func isLikelyVerificationWorkflowName(value string) bool {
	lower := strings.ToLower(strings.TrimSpace(value))
	for _, marker := range []string{"check", "test", "lint", "vet", "ci", "e2e", "unit", "db", "spec", "audit", "verify", "validation", "build"} {
		if hasSeparatedMarker(lower, marker) {
			return true
		}
	}
	return false
}

func shellCommandLooksLikeVerification(command string) bool {
	for _, parsed := range shellCommandsFromCommand(command) {
		if setupRubyTestInvocation(executableShellCommandFromCommand(parsed).Args) {
			return true
		}
	}
	lower := strings.ToLower(command)
	for _, marker := range []string{
		"go test",
		"go vet",
		"cargo test",
		"cargo nextest",
		"cargo clippy",
		"pytest",
		"tox",
		"nox",
		"npm test",
		"npm run test",
		"pnpm test",
		"pnpm check",
		"pnpm lint",
		"pnpm typecheck",
		"yarn test",
		"yarn lint",
		"playwright test",
		"actionlint",
		"shellcheck",
	} {
		if strings.Contains(lower, marker) {
			return true
		}
	}
	return false
}

func isLikelyVerificationMakeTarget(name string) bool {
	name = strings.TrimSpace(name)
	if name == "" || strings.Contains(name, "%") || strings.HasPrefix(name, ".") {
		return false
	}
	lower := strings.ToLower(name)
	for _, marker := range []string{"check", "test", "lint", "vet", "ci", "e2e", "unit", "db", "release", "spec", "audit", "verify"} {
		if lower == marker || strings.HasPrefix(lower, marker+"-") || strings.HasSuffix(lower, "-"+marker) || strings.Contains(lower, "-"+marker+"-") {
			return true
		}
	}
	return false
}

func hasSeparatedMarker(value string, marker string) bool {
	value = strings.ToLower(value)
	marker = strings.ToLower(marker)
	for _, part := range strings.FieldsFunc(value, func(r rune) bool {
		return !(r >= 'a' && r <= 'z' || r >= '0' && r <= '9')
	}) {
		if part == marker {
			return true
		}
	}
	return false
}

func checkNameFromMakeTarget(target, dir string) string {
	name := strings.TrimSpace(target)
	lower := strings.ToLower(name)
	for _, prefix := range []string{"remote-check-", "check-", "test-", "lint-", "vet-", "verify-"} {
		if strings.HasPrefix(lower, prefix) && len(name) > len(prefix) {
			return name[len(prefix):]
		}
	}
	for _, suffix := range []string{"-check", "-test", "-lint", "-vet", "-verify"} {
		if strings.HasSuffix(lower, suffix) && len(name) > len(suffix) {
			return name[:len(name)-len(suffix)]
		}
	}
	if name == "check" && dir != "" {
		return strings.ReplaceAll(pathBaseSlash(dir), "_", "-")
	}
	return name
}

func pathBaseSlash(value string) string {
	value = strings.Trim(strings.TrimSpace(filepath.ToSlash(value)), "/")
	if value == "" || value == "." {
		return ""
	}
	return pathBase(value)
}

func pathBase(value string) string {
	if idx := strings.LastIndex(value, "/"); idx >= 0 {
		return value[idx+1:]
	}
	return value
}

func uniqueRepoImportCandidates(values []repoImportCandidate) []repoImportCandidate {
	seen := map[string]bool{}
	out := make([]repoImportCandidate, 0, len(values))
	for _, value := range values {
		key := value.ID + "\x00" + value.Source + "\x00" + value.Name + "\x00" + value.Command + "\x00" + value.Check
		if seen[key] {
			continue
		}
		seen[key] = true
		out = append(out, value)
	}
	return out
}

func repoSignalsFromMap(report repoMapReport) []repoMapSignal {
	var signals []repoMapSignal
	add := func(kind, path string, confidence float64, evidence ...string) {
		signals = append(signals, repoMapSignal{Kind: kind, Path: path, Confidence: confidence, Evidence: uniqueStrings(evidence)})
	}
	if len(report.Make.Targets) > 0 {
		add("make-wrappers", "Makefile", 0.83, fmt.Sprintf("%d target(s)", len(report.Make.Targets)))
	}
	if len(report.GitHubActions.Workflows) > 0 {
		add("github-actions", ".github/workflows", 0.78, fmt.Sprintf("%d workflow(s)", len(report.GitHubActions.Workflows)))
	}
	if report.Cargo != nil {
		add("cargo-workspace", "Cargo.toml", 0.9, fmt.Sprintf("%d package(s)", len(report.Cargo.Packages)))
	}
	for _, module := range report.GoModules {
		add("go-module", module.Path, 0.78, relJoin(module.Path, "go.mod"))
	}
	for _, node := range report.NodePackages {
		add("node-package", node.Path, 0.82, "script="+node.PreferredScript)
	}
	for _, openapi := range report.OpenAPI {
		add("openapi-spec", openapi.Source, 0.86, openapi.GeneratedConsumers...)
	}
	for _, opsPath := range report.OpsPaths {
		add("ops-path", opsPath, 0.72, opsPath)
	}
	for _, shellPath := range report.ShellPaths {
		add("shell-script", shellPath, 0.72, shellPath)
	}
	return signals
}

func undefinedRepoChecks(cfg config.ProjectConfig, refs []repoCheckReference) []repoUndefinedCheck {
	byCheck := map[string][]repoCheckReference{}
	for _, ref := range refs {
		check := strings.TrimSpace(ref.Check)
		if ref.Archive || check == "" || isDynamicCheckReference(check) {
			continue
		}
		if _, ok := cfg.Checks[check]; ok {
			continue
		}
		byCheck[check] = append(byCheck[check], ref)
	}
	var out []repoUndefinedCheck
	for check, refs := range byCheck {
		out = append(out, repoUndefinedCheck{Check: check, References: refs})
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Check < out[j].Check })
	return out
}

func undefinedRepoMakeTargets(makeMap repoMakeMap, refs []repoMakeReference) []repoUndefinedMake {
	defined := map[string]bool{}
	for _, target := range makeMap.Targets {
		defined[makeTargetKey(makeDirForPath(target.Path), target.Name)] = true
	}
	byTarget := map[string][]repoMakeReference{}
	for _, ref := range refs {
		if ref.Archive || ref.Target == "" || defined[makeTargetKey(ref.Dir, ref.Target)] {
			continue
		}
		key := makeTargetKey(ref.Dir, ref.Target)
		byTarget[key] = append(byTarget[key], ref)
	}
	var out []repoUndefinedMake
	for _, refs := range byTarget {
		target := refs[0].Target
		if refs[0].Dir != "" {
			target = refs[0].Dir + ":" + target
		}
		out = append(out, repoUndefinedMake{Target: target, References: refs})
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Target < out[j].Target })
	return out
}

func unreferencedRepoChecks(cfg config.ProjectConfig, configPath string, refs []repoCheckReference) []string {
	cfg = repoMapUsageConfig(cfg, configPath)
	used := map[string]bool{}
	for _, ref := range refs {
		if ref.Archive {
			continue
		}
		used[ref.Check] = true
	}
	for _, rule := range cfg.Affected.Rules {
		for _, check := range rule.Checks {
			used[check] = true
		}
	}
	for _, check := range cfg.Affected.UnmatchedChecks {
		used[check] = true
	}
	for _, test := range cfg.Affected.Tests {
		for _, check := range test.Checks {
			used[check] = true
		}
	}
	for parent, children := range cfg.Affected.Subsumes {
		used[parent] = true
		for _, child := range children {
			used[child] = true
		}
	}
	var out []string
	for _, name := range sortedCheckNames(cfg.Checks) {
		if !used[name] {
			out = append(out, name)
		}
	}
	return out
}

func repoMapUsageConfig(cfg config.ProjectConfig, configPath string) config.ProjectConfig {
	expanded, warnings, err := expandAffectedConfigForConfigPath(cfg, configPath)
	if err == nil && affectedProfileExpansionError(cfg, expanded, warnings) == nil {
		cfg = expanded
	}
	return projectConfigWithCheckWhenRules(cfg)
}
