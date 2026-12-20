package main

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"sort"
	"strings"
	"time"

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
			if !isLikelyVerificationWorkflowJob(workflow, job) {
				continue
			}
			var directories []string
			for _, step := range job.RunSteps {
				directories = appendUniqueString(directories, step.WorkingDirectory)
			}
			unsupported := append([]string(nil), job.Unsupported...)
			unsupported = append(unsupported, setupWorkflowMakeRequirements(report.Make, job.RunSteps)...)
			workflowUnresolved := setupUnresolvedForCheck(job.RuntimeUnresolved, setupImportCheckName(repoImportCandidate{Name: job.Name}))
			out = append(out, repoImportCandidate{
				ID:                  defaultString(job.ID, "github-actions:"+workflow.Path+":"+job.Name),
				ParentJobID:         job.ParentJobID,
				ScopeUnknown:        job.ScopeUnknown,
				Matrix:              job.Matrix,
				RunSteps:            append([]repoWorkflowRunStep(nil), job.RunSteps...),
				Prepare:             append([]string(nil), job.Prepare...),
				Timeout:             job.Timeout,
				Source:              "github-actions",
				Name:                job.Name,
				Command:             joinImportedSteps(job.RunSteps),
				Runtimes:            append([]string(nil), job.Runtimes...),
				RuntimeRequirements: job.RuntimeRequirements,
				RuntimePins:         copyStringMap(job.RuntimePins),
				RuntimeNotes:        append([]string(nil), job.RuntimeNotes...),
				Unresolved:          workflowUnresolved,
				WorkflowUnresolved:  workflowUnresolved,
				PublishAccess:       job.PublishAccess,
				WorkingDirectories:  directories,
				Reason:              "Review the job commands and confirm which tests they run.",
				Confidence:          0.74,
				Evidence:            []string{workflow.Path},
				Requirements:        append([]string{"Select a runner image with the required toolchains; provider runner images are not imported."}, job.Requirements...),
				Unsupported:         uniqueStrings(unsupported),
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

var workflowOperations = [][]string{
	{"gh", "release", "create"},
	{"gh", "release", "upload"},
	{"gh", "release", "delete-asset"},
	{"cargo", "publish"},
	{"rake", "release"},
	{"docker", "push"},
	{"kubectl", "apply"},
	{"terraform", "apply"},
	{"wrangler", "deploy"},
	{"pages", "deploy"},
	{"readyci-api-deploy"},
	{"readyci-pages-deploy"},
	{"readyci-worker-deploy"},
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

// workflowStepReview is what a literal reading of one run step finds. It
// annotates an import; it never decides whether a job is listed.
type workflowStepReview struct {
	unparsed bool
	// publishes: a recognised publish command. mixed: it shares the step
	// with another command, so the step can be neither left out nor run.
	publishes, mixed bool
	// pipes: a pipeline that no earlier set command protects with pipefail.
	pipes     bool
	redirects bool
	// The first privileged or container executable, such as sudo or docker.
	privileged string
}

func reviewWorkflowStep(command string) workflowStepReview {
	file, err := syntax.NewParser().Parse(strings.NewReader(normalizeShellCommandForParse(command)), "")
	if err != nil {
		return workflowStepReview{unparsed: true}
	}
	var review workflowStepReview
	// The walk visits commands in source order, so pipefail holds what the
	// set commands before the current one left it at.
	pipefail, others := false, false
	syntax.Walk(file, func(node syntax.Node) bool {
		switch node := node.(type) {
		case *syntax.BinaryCmd:
			review.pipes = review.pipes || !pipefail && (node.Op == syntax.Pipe || node.Op == syntax.PipeAll)
		case *syntax.Redirect:
			review.redirects = review.redirects || workflowRedirectsOutputToFile(node)
		case *syntax.CallExpr:
			words := shellWordsFromSyntax(node.Args)
			if len(words) == 0 {
				break // Assignments only. A substitution's command is visited next.
			}
			if workflowCommandPublishes(words) {
				review.publishes = true
			} else {
				others = true
			}
			if !words[0].Dynamic && words[0].Text == "set" {
				if enabled, changed := shellSetPipefail(words); changed {
					pipefail = enabled
				}
			}
			if args := executableShellArgs(words); review.privileged == "" && len(args) > 0 && !args[0].Dynamic {
				switch name := filepath.Base(args[0].Text); name {
				case "sudo", "su", "mount", "modprobe", "sysctl", "docker", "podman":
					review.privileged = name
				}
			}
		}
		return true
	})
	review.mixed = review.publishes && others
	return review
}

// shellSetPipefail reads the options of a literal set command. changed is
// false when the command leaves pipefail as it was.
func shellSetPipefail(args []shellWord) (enabled, changed bool) {
	for i := 1; i < len(args); i++ {
		flags := args[i]
		if flags.Dynamic || len(flags.Text) < 2 || flags.Text == "--" || (flags.Text[0] != '+' && flags.Text[0] != '-') {
			break
		}
		if strings.HasSuffix(flags.Text, "o") && i+1 < len(args) {
			i++
			if !args[i].Dynamic && args[i].Text == "pipefail" {
				enabled, changed = flags.Text[0] == '-', true
			}
		}
	}
	return enabled, changed
}

// workflowCommandPublishes reads one command's literal words. A publishing
// subcommand counts wherever it follows its tool, so launchers such as sudo,
// npx or bundle exec need no model of their own. Local builds such as gem
// build or publishToMavenLocal do not publish remotely.
func workflowCommandPublishes(args []shellWord) bool {
	words := make([]string, len(args))
	for i, arg := range args {
		words[i] = arg.Text
	}
	if len(words) > 0 && (words[0] == "echo" || words[0] == "printf") {
		return false // Printed text is not a command.
	}
	for i, word := range words {
		rest := words[i+1:]
		tool := filepath.Base(word)
		for _, operation := range workflowOperations {
			if tool == operation[0] && len(rest) >= len(operation)-1 && slices.Equal(rest[:len(operation)-1], operation[1:]) {
				return true
			}
		}
		if len(rest) > 0 && packagePublicationCommand(tool, rest[0]) {
			return true
		}
		for _, task := range rest {
			switch tool {
			case "rake":
				task, _, _ = strings.Cut(task, "[")
				if strings.HasPrefix(task, "release:") || task == "gem:push" {
					return true
				}
			case "mvn", "mvnw":
				if task == "deploy" || strings.HasPrefix(task, "deploy:") {
					return true
				}
			case "gradle", "gradlew":
				task = task[strings.LastIndex(task, ":")+1:]
				if strings.HasPrefix(task, "publish") && !strings.HasSuffix(task, "ToMavenLocal") {
					return true
				}
			}
		}
	}
	return false
}

// Duplicating a descriptor or discarding output keeps the run log intact.
func workflowRedirectsOutputToFile(redirect *syntax.Redirect) bool {
	switch redirect.Op {
	case syntax.DplOut:
		if fd := redirect.Word.Lit(); fd == "1" || fd == "2" || fd == "-" {
			return false
		}
	case syntax.RdrOut, syntax.AppOut, syntax.RdrClob, syntax.RdrAll, syntax.AppAll:
	default:
		return false
	}
	target := shellWordFromSyntax(redirect.Word)
	switch target.Text {
	case "/dev/null", "/dev/stdout", "/dev/stderr", "/dev/fd/1", "/dev/fd/2":
		return target.Dynamic
	}
	return true
}

// setupImportedCommandReview lists the imported steps that are carried as
// written but behave differently from what a reader may expect on a Ready CI
// runner. The items keep the import under review; they do not refuse it.
func setupImportedCommandReview(candidate repoImportCandidate) []setupUnresolvedItem {
	var items []setupUnresolvedItem
	path := strings.Join(candidate.Evidence, ", ")
	for _, step := range candidate.RunSteps {
		review := reviewWorkflowStep(step.Command)
		add := func(subject, detail string) {
			items = append(items, setupUnresolvedItem{
				Kind: setupUnresolvedImportedCommandReview, Subject: subject, Source: fmt.Sprintf("%s:%d", path, step.Line),
				Detail: fmt.Sprintf("the run step on line %d of %s is carried as written and %s", step.Line, path, detail),
			})
		}
		if review.unparsed {
			add("unparsed", "could not be parsed as Bash, so setup did not inspect it. Review the step before the first run.")
		}
		// GitHub Actions enables pipefail only for an explicit bash shell. A
		// custom shell can name the option itself.
		if review.pipes && step.Shell != "bash" && !slices.Contains(strings.Fields(step.Shell), "pipefail") {
			add("pipeline", "pipes one command into another without pipefail, so a failure before the pipe does not fail the step. Add set -o pipefail to the step if that failure must fail the check.")
		}
		if review.redirects {
			add("redirect", "redirects output to a file, so that output is missing from the run log. Keep the file with artifacts.paths or remove the redirect to see failures.")
		}
		switch review.privileged {
		case "":
		case "docker", "podman":
			add(review.privileged, "runs "+review.privileged+", but the generated check does not request Docker. Set docker: true and a Docker-capable runner image if the step needs a container runtime.")
		default:
			add(review.privileged, "runs "+review.privileged+", but Ready CI jobs have no sudo or other privileged commands. Use a runner image that already provides what the step sets up, or a digest-pinned job container (container:), and remove the step.")
		}
	}
	// The literal publish check is deliberately short. Where the job is able
	// to publish, say so once instead of teaching the check more commands.
	if len(candidate.PublishAccess) > 0 {
		items = append(items, setupUnresolvedItem{
			Kind: setupUnresolvedImportedCommandReview, Subject: "publishing", Source: path,
			Detail: "Ready CI leaves out only the publish commands it recognises literally, and job " + candidate.Name + " in " + path + " can publish (" + strings.Join(candidate.PublishAccess, ", ") + "). Read the imported command and remove any step that publishes or deploys.",
		})
	}
	return items
}

var workflowSecretReference = regexp.MustCompile(`\bsecrets\.([A-Za-z_][A-Za-z0-9_-]*)`)

// workflowPublishAccess lists the literal facts that let a job publish: write
// permission on contents, packages or id-token, and references to secrets
// other than the provider's own token. A job's permissions replace its
// workflow's.
func workflowPublishAccess(workflow repoWorkflowYAML, job repoWorkflowJobYAML) []string {
	var facts []string
	permissions := job.Permissions
	if permissions == nil {
		permissions = workflow.Permissions
	}
	switch granted := permissions.(type) {
	case string:
		if granted == "write-all" {
			facts = append(facts, "permissions grant write-all")
		}
	case map[string]any:
		for _, scope := range []string{"contents", "packages", "id-token"} {
			if fmt.Sprint(granted[scope]) == "write" {
				facts = append(facts, "permissions grant "+scope+": write")
			}
		}
	}
	var secrets []string
	inputs := []map[string]any{job.Env}
	for _, step := range job.Steps {
		inputs = append(inputs, step.Env, step.With)
	}
	for _, values := range inputs {
		for _, value := range values {
			for _, match := range workflowSecretReference.FindAllStringSubmatch(fmt.Sprint(value), -1) {
				if !strings.EqualFold(match[1], "GITHUB_TOKEN") {
					secrets = append(secrets, "secrets."+match[1]+" is referenced")
				}
			}
		}
	}
	slices.Sort(secrets)
	return append(facts, slices.Compact(secrets)...)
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
