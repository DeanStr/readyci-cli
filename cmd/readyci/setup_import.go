package main

import (
	"fmt"
	"maps"
	"path/filepath"
	"slices"
	"sort"
	"strconv"
	"strings"

	"github.com/DeanStr/readyci-cli/pkg/config"
	"github.com/DeanStr/readyci-cli/pkg/preflightapi"
)

func joinImportedSteps(runSteps []repoWorkflowRunStep) string {
	steps := make([]string, 0, len(runSteps))
	for _, step := range runSteps {
		steps = append(steps, importedWorkflowStepCommand(step, true))
	}
	return strings.Join(steps, " && ")
}

// These are command imports, not an emulation of GitHub Actions. Requirements
// needing provider state remain visible and block automatic configuration.
func workflowImportRequirements(workflow repoWorkflowYAML, job repoWorkflowJobYAML) (requirements, unsupported []string) {
	if len(yamlStringList(job.RunsOn)) == 0 {
		unsupported = append(unsupported, "runner requirements are missing; configure a supported Linux runner explicitly")
	}
	for _, runner := range yamlStringList(job.RunsOn) {
		if !setupWorkflowSupportedUbuntuRunner(runner) {
			unsupported = append(unsupported, "non-Ubuntu or dynamic runner requirements need explicit configuration; only reviewed x64 ubuntu-latest, ubuntu-22.04, and ubuntu-24.04 labels are imported")
		}
	}
	_, environmentProblems := effectiveWorkflowEnvironment(workflow, job, repoWorkflowStepYAML{})
	unsupported = append(unsupported, environmentProblems...)
	if len(job.Services) > 0 {
		unsupported = append(unsupported, "service topology requires explicit Ready CI services configuration")
	}
	if job.Container != nil {
		unsupported = append(unsupported, "job containers require an explicit runner configuration")
	}
	if job.Strategy != nil {
		unsupported = append(unsupported, "matrix strategy requires explicit Ready CI matrix configuration")
	}
	if len(yamlStringList(job.Needs)) > 0 || len(job.Outputs) > 0 {
		unsupported = append(unsupported, "job dependencies and outputs require explicit configuration")
	}
	if job.Uses != "" {
		unsupported = append(unsupported, "reusable workflows cannot be translated into shell commands")
	}
	if job.If != "" {
		unsupported = append(unsupported, "job conditions require explicit selection rules")
	}
	if job.ContinueOnError != nil && job.ContinueOnError != false {
		unsupported = append(unsupported, "job continue-on-error requires explicit failure handling")
	}
	_, timeoutProblems := staticWorkflowTimeout(job.TimeoutMinutes, "job")
	unsupported = append(unsupported, timeoutProblems...)
	if job.Environment != nil {
		unsupported = append(unsupported, "job environment approvals and secrets require explicit configuration")
	}
	runStepCount := 0
	for _, step := range job.Steps {
		_, environmentProblems := effectiveWorkflowEnvironment(workflow, job, step)
		unsupported = append(unsupported, environmentProblems...)
		if step.If != "" || step.ContinueOnError != nil && step.ContinueOnError != false {
			unsupported = append(unsupported, "step conditions or continue-on-error require manual translation")
		}
		_, timeoutProblems := staticWorkflowTimeout(step.TimeoutMinutes, "step")
		unsupported = append(unsupported, timeoutProblems...)
		if strings.TrimSpace(step.Run) != "" {
			runStepCount++
			defaults := effectiveWorkflowRunDefaults(workflow, job, step)
			if defaults.Shell != "" && defaults.Shell != "bash" {
				unsupported = append(unsupported, "custom shells require manual translation")
			}
			if strings.Contains(defaults.WorkingDirectory, "${{") {
				unsupported = append(unsupported, "dynamic working directories require manual translation")
			} else if dir := strings.TrimSpace(defaults.WorkingDirectory); dir != "" && !filepath.IsLocal(dir) {
				unsupported = append(unsupported, "working directories must stay inside the uploaded repository")
			}
		}
		if strings.Contains(step.Run, "${{") || strings.Contains(step.Run, "GITHUB_") || strings.Contains(step.Run, "RUNNER_") {
			unsupported = append(unsupported, "provider expressions and runtime variables require manual translation")
		}
		if step.Uses == "" {
			continue
		}
		if len(step.Env) > 0 {
			unsupported = append(unsupported, "action step environment requires manual translation; the action itself is not executed")
		}
		if step.TimeoutMinutes != nil {
			unsupported = append(unsupported, "action step timeout-minutes requires manual translation; the action itself is not executed")
		}
		action, _, _ := strings.Cut(step.Uses, "@")
		switch action {
		case "actions/checkout":
			requirements = append(requirements, "Ready CI reconstructs a synthetic baseline without history or tags. For version-only builds, sync.git_describe supplies .git/readyci/git-describe.")
			if depth, exists := step.With["fetch-depth"]; exists && !checkoutSingleCommitDepth(depth) {
				unsupported = append(unsupported, "checkout fetch-depth requires Git history or dynamic configuration; translate history-dependent commands manually")
			}
			for key := range step.With {
				if key == "persist-credentials" {
					if !checkoutCredentialsDisabled(step.With[key]) {
						unsupported = append(unsupported, "checkout persist-credentials must be false; Ready CI does not import checkout authentication")
					}
					continue
				}
				if key != "fetch-depth" {
					unsupported = append(unsupported, "custom checkout options require manual review; Ready CI uploads the current workspace")
					break
				}
			}
		case "actions/setup-go", "actions/setup-node", "actions/setup-python", "actions/setup-java", "ruby/setup-ruby", "actions/cache", "pnpm/action-setup":
			allowed := map[string]map[string]bool{
				"actions/setup-go":     {"go-version": true, "go-version-file": true, "cache": true, "cache-dependency-path": true, "check-latest": true},
				"actions/setup-node":   {"node-version": true, "node-version-file": true, "cache": true, "cache-dependency-path": true, "check-latest": true},
				"actions/setup-python": {"python-version": true, "python-version-file": true, "cache": true, "cache-dependency-path": true, "check-latest": true},
				"actions/setup-java":   {"java-version": true, "java-version-file": true, "distribution": true, "java-package": true, "architecture": true, "cache": true, "cache-dependency-path": true, "check-latest": true},
				"ruby/setup-ruby":      {"ruby-version": true},
				"actions/cache":        {"path": true, "key": true, "restore-keys": true},
				"pnpm/action-setup":    {"version": true, "run_install": true},
			}
			for _, key := range slices.Sorted(maps.Keys(step.With)) {
				if !allowed[action][key] {
					unsupported = append(unsupported, action+" input "+key+" requires manual translation")
				}
			}
			if action == "actions/cache" {
				requirements = append(requirements, action+" is not executed; configure Ready CI cache paths explicitly")
			} else {
				requirements = append(requirements, action+" is translated into a required installed runtime; the action itself is not executed and its optional provider cache is not imported")
			}
			if action == "pnpm/action-setup" && !pnpmInstallDisabled(step.With["run_install"]) {
				unsupported = append(unsupported, "pnpm/action-setup dependency installation (run_install) requires manual translation")
			}
			if action == "actions/setup-java" {
				requirement, problems := setupJavaActionBuild(step.With)
				requirements = append(requirements, requirement)
				unsupported = append(unsupported, problems...)
			}
			for _, key := range []string{"go-version", "go-version-file", "node-version", "node-version-file", "python-version", "python-version-file", "java-version", "java-version-file", "ruby-version", "version"} {
				if value, ok := step.With[key]; ok {
					text := fmt.Sprint(value)
					if strings.Contains(text, "${{") {
						unsupported = append(unsupported, "dynamic toolchain requirements need manual translation")
					} else {
						requirements = append(requirements, action+" requests "+key+"="+text)
					}
				}
			}
		case "unjs/setup-jup":
			// Project pins take priority in setup-jup, so the repository's own
			// runtime declarations are the requirement. An explicit Node selector,
			// install arguments or another project directory are not translated.
			for _, key := range slices.Sorted(maps.Keys(step.With)) {
				value := step.With[key]
				switch key {
				case "jup-version", "package-managers", "cache", "cache-dependencies":
				case "install":
					if _, ok := setupJupInstall(value); !ok {
						unsupported = append(unsupported, action+" input install requires manual translation unless it is true or false")
					}
				case "working-directory":
					if dir := strings.TrimSpace(fmt.Sprint(value)); dir != "." && dir != "" {
						unsupported = append(unsupported, action+" input working-directory requires manual translation")
					}
				default:
					unsupported = append(unsupported, action+" input "+key+" requires manual translation")
				}
			}
			requirements = append(requirements, action+" is translated into the repository's declared Node.js runtime and package manager and, unless install is false, that package manager's frozen dependency installation; the action itself, its shims and its caches are not executed")
		case "astral-sh/setup-uv":
			// The runner image provides uv. Cache inputs cannot change what runs;
			// a uv or Python selector, an activated environment or another project
			// directory would, so they are not translated.
			for _, key := range slices.Sorted(maps.Keys(step.With)) {
				switch key {
				case "enable-cache", "cache-dependency-glob", "cache-suffix", "prune-cache", "ignore-nothing-to-cache":
				default:
					unsupported = append(unsupported, action+" input "+key+" requires manual translation")
				}
			}
			requirements = append(requirements, action+" is satisfied by the runner image's uv; the action itself and its cache are not executed")
		default:
			unsupported = append(unsupported, "action "+action+" requires manual translation")
		}
	}
	if runStepCount > preflightapi.MaxRunSteps {
		unsupported = append(unsupported, fmt.Sprintf("workflow job exceeds Ready CI's limit of %d run steps; configure its scope explicitly", preflightapi.MaxRunSteps))
	}
	return uniqueStrings(requirements), uniqueStrings(unsupported)
}

func checkoutSingleCommitDepth(value any) bool {
	switch depth := value.(type) {
	case int:
		return depth == 1
	case string:
		return strings.TrimSpace(depth) == "1"
	default:
		return false
	}
}

func checkoutCredentialsDisabled(value any) bool {
	switch value := value.(type) {
	case bool:
		return !value
	case string:
		return value == "false"
	default:
		return false
	}
}

func pnpmInstallDisabled(input any) bool {
	switch value := input.(type) {
	case nil:
		return true
	case bool:
		return !value
	case string:
		switch strings.ToLower(strings.TrimSpace(value)) {
		case "", "false", "null", "~":
			return true
		}
	}
	return false
}

// setupJupInstall reports whether a literal setup-jup install input installs
// dependencies. Other values are arguments passed to the package manager.
func setupJupInstall(input any) (install, ok bool) {
	switch value := input.(type) {
	case nil:
		return true, true
	case bool:
		return value, true
	case string:
		switch strings.TrimSpace(value) {
		case "true":
			return true, true
		case "false":
			return false, true
		}
	}
	return false, false
}

// setupJupInstallCommand is the frozen installation setup-jup performs with
// the repository root's pinned package manager.
func setupJupInstallCommand(root string) (string, bool) {
	if _, ok := readNodePackage(root); !ok {
		return "", false
	}
	_, install := rootNodeInstall(root)
	return install, true
}

func effectiveWorkflowRunDefaults(workflow repoWorkflowYAML, job repoWorkflowJobYAML, step repoWorkflowStepYAML) repoWorkflowRunDefaultsYAML {
	return repoWorkflowRunDefaultsYAML{
		Shell:            defaultString(step.Shell, defaultString(job.Defaults.Run.Shell, workflow.Defaults.Run.Shell)),
		WorkingDirectory: defaultString(step.WorkingDirectory, defaultString(job.Defaults.Run.WorkingDirectory, workflow.Defaults.Run.WorkingDirectory)),
	}
}

func setupImportCandidates(cwd, source string, runtimePins ...map[string]string) []repoImportCandidate {
	repo := repoMapReport{Make: scanRepoMake(cwd), GitHubActions: scanRepoGitHubActions(cwd, runtimePins...)}
	var out []repoImportCandidate
	for _, candidate := range inferRepoImportCandidates(repo) {
		if len(runtimePins) > 0 {
			for _, runtime := range sortedStringMapKeys(runtimePins[0]) {
				if candidate.RuntimePins[runtime] == "" {
					candidate.Unsupported = append(candidate.Unsupported, fmt.Sprintf("--runtime %s=%s requires a matching supported workflow runtime declaration", runtime, runtimePins[0][runtime]))
				}
			}
		}
		if candidate.ID != "" && (source == "" || candidate.Source == source) {
			if candidate.Command != "" {
				// The same analysis that renders the candidate's configuration
				// reports what importing it leaves unconfirmed.
				check := setupImportedCheck(cwd, candidate)
				candidate.Unresolved = mergeSetupUnresolved(setupUnresolvedForCheck(candidate.Unresolved, check.Name), check.Unresolved)
			}
			out = append(out, candidate)
		}
	}
	return out
}

func selectSetupImport(id string, candidates []repoImportCandidate) (*repoImportCandidate, error) {
	for _, candidate := range candidates {
		if candidate.ID != id {
			continue
		}
		if len(candidate.Unsupported) > 0 {
			return nil, cliConfigError("this candidate requires manual configuration: "+strings.Join(candidate.Unsupported, "; ")+". Write the check in .readyci.yml.", nil)
		}
		for _, other := range candidates {
			if other.ParentJobID == id {
				return nil, cliConfigError("select one concrete matrix variant with --candidate ID", nil)
			}
		}
		return &candidate, nil
	}
	return nil, cliConfigError("unknown import candidate. List IDs with readyci setup --preview --import github-actions or --import make", nil)
}

func setupImportMatrixDescription(matrix map[string]string) string {
	keys := make([]string, 0, len(matrix))
	for key := range matrix {
		keys = append(keys, key)
	}
	sort.Strings(keys)
	values := make([]string, 0, len(keys))
	for _, key := range keys {
		values = append(values, key+"="+strconv.Quote(matrix[key]))
	}
	return strings.Join(values, ", ")
}

func setupImportedTemplate(options setupOptions, projectID string, candidate repoImportCandidate) string {
	return setupImportedTemplateForRoot(".", options, projectID, candidate)
}

func setupImportedTemplateForRoot(root string, options setupOptions, projectID string, candidate repoImportCandidate) string {
	template, _ := setupImportedProposal(root, options, projectID, candidate)
	return template
}

func setupImportedProposal(root string, options setupOptions, projectID string, candidate repoImportCandidate) (string, []setupUnresolvedItem) {
	check := setupImportedCheck(root, candidate)
	signals := []string{"Imported command from " + candidate.ID + "; review runtime requirements and the proposed dependency network access."}
	// Workflow selector items exist only on the candidate; the check's own
	// items are added (once) when the template is rendered.
	signals = append(signals, setupUnresolvedNotes(candidate.Unresolved)...)
	// Requirements include runtime notes, user pins and omitted workflow steps.
	signals = append(signals, candidate.Requirements...)
	return renderDetectedProjectTemplate(projectID, options.Image, options.Profile, []detectedCheck{check}, nil, signals, config.CommandList(nil)), check.Unresolved
}

func setupImportCheckName(candidate repoImportCandidate) string {
	name := defaultString(candidate.Check, defaultString(sanitizeCheckName(candidate.Name), "test"))
	if name == config.DefaultDependencyCheck {
		// The candidate ID still identifies the original workflow job.
		return "test-" + name
	}
	return name
}

// setupImportedCheck is the check an import candidate generates. Untranslated
// workflow selectors stay unresolved items; the saved check uses ordinary
// numeric policy only and records the candidate and runtime pins it came from,
// so a later preview can re-read those selectors.
func setupImportedCheck(root string, candidate repoImportCandidate) detectedCheck {
	check := setupPrepareDetectedCheck(root, detectedCheck{
		Name: setupImportCheckName(candidate), Command: candidate.Command, Steps: importedWorkflowSteps(candidate.RunSteps),
		Prepare: append([]string(nil), candidate.Prepare...),
		Timeout: defaultString(candidate.Timeout, "20m"), Runtimes: setupImportManifestRuntimes(root, candidate),
		RuntimeRequirements: candidate.RuntimeRequirements, RustTargetPaths: setupImportRustTargetPaths(root, candidate),
		ImportedFrom: &config.CheckImportConfig{Candidate: candidate.ID, RuntimePins: copyStringMap(candidate.RuntimePins)},
	}, candidate.Runtimes...)
	check.Unresolved = mergeSetupUnresolved(check.Unresolved,
		setupCheckCommandReview(check.Name, check.Command, check.Steps, check.Docker, false),
		setupUnresolvedForCheck(setupPublishAccessReview(candidate), check.Name))
	return check
}

// setupJavaActionBuild checks that setup-java requests a JDK build the image's
// OpenJDK can stand in for: an OpenJDK HotSpot distribution, the plain JDK
// package and the x64 architecture. setup-java v1 has no distribution input.
func setupJavaActionBuild(with map[string]any) (string, []string) {
	const action = "actions/setup-java"
	var problems []string
	distribution, ok := setupLiteralActionInput(with["distribution"])
	switch {
	case !ok:
		problems = append(problems, action+" input distribution must be a static value; it requires manual translation")
	case distribution != "" && !setupOpenJDKHotSpotDistribution(distribution):
		problems = append(problems, action+" distribution "+distribution+" requires manual translation; only OpenJDK HotSpot distributions are satisfied by the image's OpenJDK")
	}
	if pkg, ok := setupLiteralActionInput(with["java-package"]); !ok || pkg != "" && pkg != "jdk" {
		problems = append(problems, action+" input java-package requires manual translation unless it is jdk")
	}
	if architecture, ok := setupLiteralActionInput(with["architecture"]); !ok || architecture != "" && architecture != "x64" {
		problems = append(problems, action+" input architecture requires manual translation unless it is x64")
	}
	described := "its default distribution"
	if distribution != "" && ok {
		described = "distribution " + distribution
	}
	return action + " " + described + " is satisfied by the image's OpenJDK build of the requested Java version", problems
}

func setupOpenJDKHotSpotDistribution(distribution string) bool {
	switch distribution {
	case "temurin", "zulu", "corretto", "adopt", "adopt-hotspot", "microsoft", "liberica", "oracle":
		return true
	default:
		return false
	}
}
