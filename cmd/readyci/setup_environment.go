package main

import (
	"context"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strconv"
	"strings"

	"github.com/DeanStr/readyci-cli/internal/api"
	"github.com/DeanStr/readyci-cli/internal/syncbundlebuild"
	"github.com/DeanStr/readyci-cli/pkg/config"
	"github.com/DeanStr/readyci-cli/pkg/preflightapi"
	"github.com/DeanStr/readyci-cli/pkg/syncbundle"
)

// setupEnvironmentReport is the selected check's environment preview.
// Status is ready only when the runner is compatible and nothing is
// unresolved; RuntimeStatus describes runner compatibility alone. Unresolved
// lists what static inspection could not confirm, which only a run that
// produces test feedback establishes. It is the only JSON home of those
// review notes; Warnings holds the remaining review text.
type setupEnvironmentReport struct {
	RuntimePreparation     []preflightapi.RuntimeArchive `json:"runtime_preparation,omitempty"`
	RuntimeRequirements    map[string]string             `json:"runtime_requirements,omitempty"`
	Status                 string                        `json:"status"`
	Image                  string                        `json:"image"`
	RunnerSize             string                        `json:"runner_size,omitempty"`
	NetworkMode            string                        `json:"network_mode,omitempty"`
	NetworkAllowlist       []string                      `json:"network_allowlist,omitempty"`
	NetworkReview          *setupNetworkReview           `json:"network_review,omitempty"`
	Docker                 bool                          `json:"docker"`
	CacheMode              string                        `json:"cache_mode,omitempty"`
	ScratchSizeBytes       int64                         `json:"scratch_size_bytes,omitempty"`
	CacheLaneSizeBytes     int64                         `json:"cache_lane_size_bytes,omitempty"`
	RuntimeStatus          string                        `json:"runtime_status"`
	TemporaryStorageStatus string                        `json:"temporary_storage_status"`
	Requirements           []setupRuntimeRequirement     `json:"requirements,omitempty"`
	Unresolved             []setupUnresolvedItem         `json:"unresolved,omitempty"`
	Warnings               []string                      `json:"warnings,omitempty"`
	Blockers               []string                      `json:"blockers,omitempty"`
	WorkerCapability       *workerCapabilityReport       `json:"worker_capability,omitempty"`
	DependencyCapabilities []workerCapabilityReport      `json:"dependency_capabilities,omitempty"`
	preflightError         error
}

func setupRuntimeSource(artifact preflightapi.RuntimeArchive) string {
	if artifact.DiskSHA256 != "" {
		return fmt.Sprintf("Go %s from read-only worker disk %s", artifact.Version, artifact.DiskSHA256)
	}
	name := defaultString(artifact.Runtime, "Go")
	if name == "pnpm-native" {
		name = "pnpm native"
	}
	return fmt.Sprintf("%s %s from approved archive %s (%d bytes)", name, artifact.Version, artifact.SHA256, artifact.SizeBytes)
}

// A shared archive only needs to be disclosed once before consent.
func (e *setupEnvironmentReport) runtimeArchives() []preflightapi.RuntimeArchive {
	archives := slices.Clone(e.RuntimePreparation)
	for _, dependency := range e.DependencyCapabilities {
		for _, archive := range dependency.RuntimePreparation {
			if !slices.Contains(archives, archive) {
				archives = append(archives, archive)
			}
		}
	}
	return archives
}

type setupRuntimeRequirement struct {
	Runtime string `json:"runtime"`
	Value   string `json:"value"`
	Source  string `json:"source"`
}

func reconcileSetupEnvironment(options setupOptions, cfg config.ProjectConfig, report *setupReport) {
	environment := &setupEnvironmentReport{
		Status: "review_required", Image: defaultString(options.Image, defaultString(cfg.Image, preflightapi.DefaultImage)),
		RuntimeStatus: "not_checked", TemporaryStorageStatus: "not_advertised",
	}
	report.Environment = environment
	var plan *checkRunPlan
	var dependencies []affectedCheckPlan
	var ambientNetwork bool
	if (report.ConfigStatus == "ok" || report.ProposedConfig != "") && report.Check != "" {
		// Resolve once for capability checks, preview and execution. An explicit
		// setup policy takes precedence over ambient check overrides.
		resolve := checkResolveOptions{
			APIURL: options.APIURL, ProjectID: report.ProjectID, RetryCount: -1,
			Region: os.Getenv("READYCI_REGION"), Timeout: os.Getenv("READYCI_TIMEOUT"),
		}
		if !report.generatedNetworkPolicy(options) {
			resolve.NetworkMode = os.Getenv("READYCI_NETWORK_MODE")
			resolve.NetworkAllowlist = os.Getenv("READYCI_NETWORK_ALLOWLIST")
			ambientNetwork = resolve.NetworkMode != "" || resolve.NetworkAllowlist != ""
		}
		resolved, err := resolveCheckRunPlan(report.Check, cfg, resolve)
		if err != nil {
			environment.Blockers = append(environment.Blockers, err.Error())
			environment.Status = "blocked"
			return
		}
		plan = &resolved
		report.plan = plan
		environment.Image = defaultString(plan.Options.Image, preflightapi.DefaultImage)
		environment.RunnerSize, environment.NetworkMode = plan.Options.RunnerSize, plan.Options.NetworkMode
		environment.NetworkAllowlist = append([]string(nil), plan.Options.NetworkAllowlist...)
		environment.Docker, environment.CacheMode = remoteRunRequiresDocker(plan.Options), plan.Options.CacheMode
		environment.CacheLaneSizeBytes = plan.Options.CacheLaneSizeBytes
	}
	var commands []string
	root := "."
	if plan != nil {
		var err error
		root, err = inferenceRoot(".")
		if err != nil {
			environment.Status = "blocked"
			environment.Blockers = append(environment.Blockers, err.Error())
			environment.preflightError = err
			return
		}
		dependencies, err = dependencyWarmPlansForAffected(".", []affectedCheckPlan{{Plan: *plan}}, cfg, checkResolveOptions{
			APIURL: plan.Options.APIURL, ProjectID: plan.Options.ProjectID, Changes: plan.Options.ChangeMode,
		})
		if err != nil {
			environment.Blockers = append(environment.Blockers, err.Error())
		}
		if err := bindPreviewRuntimes(plan, dependencies); err != nil {
			environment.Blockers = append(environment.Blockers, err.Error())
		}
		// All source views share the checkout. Check history even when setup
		// has no credentials for a worker probe, without packaging the tree.
		if plan.Options.SyncGitDescribe || slices.ContainsFunc(dependencies, func(dep affectedCheckPlan) bool {
			return dep.Plan.Options.SyncGitDescribe
		}) {
			if err := syncbundlebuild.CheckGitDescribe(context.Background(), root, plan.Options.ChangeMode); err != nil {
				environment.Blockers = append(environment.Blockers, "sync.git_describe: "+err.Error())
			} else {
				environment.Warnings = append(environment.Warnings, setupGitVersionWarning(root))
			}
		}
		environment.RuntimeRequirements = preflightapi.CloneRuntimeRequirements(plan.Options.RuntimeRequirements)
		commands, environment.Requirements, environment.Unresolved = setupPlanReview(root, cfg, *plan, report.ImportScope, len(dependencies) > 0)
		for _, dep := range dependencies {
			// Each installer has its own source view and sealed requirements.
			_, _, items := setupPlanReview(root, cfg, dep.Plan, nil, false)
			environment.Unresolved = mergeSetupUnresolved(environment.Unresolved, items)
		}
	}
	// A generated runtime pin is not a user's override of the version
	// files that conflicted when the proposal was built. An item without a
	// check describes the proposal as a whole.
	var generated []setupUnresolvedItem
	for _, item := range report.generatedItems {
		if item.Check == report.Check || item.Check == "" {
			generated = append(generated, item)
		}
	}
	if plan != nil && report.ProposedConfig == "" {
		generated = append(generated, setupSavedScopeReview(root, cfg)...)
	}
	environment.Unresolved = mergeSetupUnresolved(environment.Unresolved, generated)
	environment.NetworkReview = describeSetupNetwork(root, options, cfg, report, commands)
	if ambientNetwork {
		environment.NetworkReview.PolicySource = "environment"
	}
	if plan != nil {
		environment.Warnings = append(environment.Warnings, setupNetworkWarning())
	}
	if len(environment.Blockers) > 0 {
		environment.Status = "blocked"
		environment.preflightError = cliConfigError(strings.Join(environment.Blockers, "; "), nil)
		return
	}

	if check, ok := cfg.Checks[report.Check]; ok && check.Browser != "" {
		environment.Warnings = append(environment.Warnings, "browser preparation installs browser binaries only; the selected runner image must already provide its operating-system libraries")
	}
	if plan == nil {
		return
	}
	if report.AuthStatus != "ok" {
		environment.Warnings = appendRuntimeDownloadWarning(environment.Warnings, *plan)
		for _, dep := range dependencies {
			environment.Warnings = appendRuntimeDownloadWarning(environment.Warnings, dep.Plan)
		}
		return
	}
	token, err := effectiveAPIToken(options.APIURL, options.APIToken)
	if err != nil {
		environment.Status = "blocked"
		environment.Blockers = append(environment.Blockers, "environment capability preflight unavailable: "+err.Error())
		environment.preflightError = err
		return
	}
	ctx, stop := signalContext()
	defer stop()
	// A compatible consumer alone cannot run when its installer is blocked.
	// Keep the consumer's capability and runtime evidence separate.
	environment.checkCapability(ctx, options.APIURL, token, *plan, dependencies)
	if environment.Status == "blocked" {
		return
	}
	for _, dependency := range dependencies {
		var prerequisite setupEnvironmentReport
		prerequisite.checkCapability(ctx, options.APIURL, token, dependency.Plan, nil)
		if prerequisite.WorkerCapability != nil {
			prerequisite.WorkerCapability.Check = dependency.Plan.Name
			environment.DependencyCapabilities = append(environment.DependencyCapabilities, *prerequisite.WorkerCapability)
		}
		if prerequisite.Status == "blocked" {
			environment.Status = "blocked"
			for _, blocker := range prerequisite.Blockers {
				environment.Blockers = append(environment.Blockers, "dependency check "+dependency.Plan.Name+": "+blocker)
			}
			blocked := normalizeCLIError(validateSetupEnvironment(&prerequisite))
			blocked.Message = "dependency check " + dependency.Plan.Name + ": " + blocked.Error()
			environment.preflightError = blocked
			return
		}
	}
	if len(dependencies) > 0 {
		// Each public capability response contains aggregate counts. Even
		// equal counts cannot prove a common worker across separate probes.
		environment.Status = "review_required"
		environment.Unresolved = append(environment.Unresolved, setupUnresolvedItem{
			Kind: setupUnresolvedDependencyPlacement, Check: plan.Name, Subject: "shared worker", Source: "worker capability",
			Detail: "The installer and test check each have compatible runners. Only the session can confirm that one worker can run both.",
		})
	}
}

func (environment *setupEnvironmentReport) checkCapability(ctx context.Context, apiURL, token string, plan checkRunPlan, dependencies []affectedCheckPlan) {
	capability, err := publicWorkerCapability(ctx, apiURL, token, plan)
	if err != nil {
		environment.Status = "blocked"
		environment.Blockers = append(environment.Blockers, "environment capability preflight unavailable: "+err.Error())
		environment.preflightError = err
		return
	}
	environment.WorkerCapability = &capability
	environment.RuntimePreparation = append([]preflightapi.RuntimeArchive(nil), capability.RuntimePreparation...)
	environment.ScratchSizeBytes = capability.ScratchSizeBytes
	if capability.ScratchSizeBytes > 0 {
		environment.TemporaryStorageStatus = "advertised"
	}
	if capability.Policy == nil {
		environment.Status = "blocked"
		environment.Blockers = append(environment.Blockers, "capability response omitted effective admission policy; update the CLI and API together before running setup")
		environment.preflightError = cliConfigError(environment.Blockers[len(environment.Blockers)-1], nil)
		return
	}
	// Session sources use the service's object-store upload contract, not a
	// worker-local bundle upload URL. Session creation validates that store.
	// runtime_status describes runner compatibility only; unresolved items keep
	// the environment under review without blocking the first run.
	if capability.Policy.Allowed && capability.Claimable {
		if len(environment.Unresolved) == 0 {
			environment.Status = "ready"
		}
		if len(plan.Options.RuntimeRequirements) > 0 {
			environment.RuntimeStatus = "compatible"
			if len(environment.RuntimePreparation) > 0 {
				environment.RuntimeStatus = "preparation_required"
			}
		} else {
			environment.RuntimeStatus = "not_required"
		}
	}
	if !capability.Policy.Allowed || !capability.Claimable {
		environment.Status = "blocked"
		if !capability.Policy.Allowed {
			environment.Blockers = append(environment.Blockers, defaultString(capability.Policy.Message, "effective admission policy denies the selected run"))
		}
		if !capability.Claimable {
			environment.Blockers = append(environment.Blockers, capability.Reasons...)
			if capability.Policy.Allowed && capability.FreshWorkerCount > 0 {
				capability.RuntimeNetworkHint = runtimeNetworkHint(plan, capability.Reasons, dependencies)
				if capability.RuntimeNetworkHint != "" {
					environment.Blockers = append(environment.Blockers, capability.RuntimeNetworkHint)
				}
			}
		}
		environment.Blockers = uniqueStrings(environment.Blockers)
		if len(environment.Blockers) == 0 {
			environment.Blockers = []string{"no fresh worker currently supports the selected image, region, size, network, and Docker requirements"}
		}
	}
}

func setupPlanReview(root string, cfg config.ProjectConfig, plan checkRunPlan, scope *setupImportScope, hasDependencies bool) ([]string, []setupRuntimeRequirement, []setupUnresolvedItem) {
	// Native prepare, the main command and post share a shell. Steps inherit
	// preparation in separate shells. Cleanup starts at the workspace root.
	var commands, tests []string
	var stepYarnConfigs []string
	// A nonempty CDPATH in any variant can redirect bare relative paths.
	// Feed it to the same static analysis as a configured check environment.
	hasCDPath := plan.Options.Env["CDPATH"] != ""
	// Skip dev hooks only if every variant runs in production.
	baseProduction := plan.Options.Env["NODE_ENV"] == "production"
	production := baseProduction || len(plan.Variants) > 0
	for _, variant := range plan.Variants {
		mode, ok := variant.Env["NODE_ENV"]
		if !ok {
			mode = plan.Options.Env["NODE_ENV"]
		}
		production = production && mode == "production"
		hasCDPath = hasCDPath || variant.Env["CDPATH"] != ""
	}
	initialShell := shellScanContext{NodeProduction: production, CDPath: hasCDPath}
	shell := initialShell
	var scopeItems []setupUnresolvedItem
	inspect := func(ctx *shellScanContext, command string, env map[string]string) string {
		if command == "" {
			return ""
		}
		// Job containers carry the directory and exported environment,
		// but start a new shell for each entry.
		if plan.Options.Container != "" {
			ctx.AllExport, ctx.Errexit, ctx.PhysicalMode, ctx.MayReturn = false, false, false, false
			ctx.ShellFunctions = nil
		}
		// The check environment is applied once. A successful export
		// or unset in prepare changes the default for later npm installs.
		inherited := map[string]string{}
		if ctx.NodeProduction {
			inherited["NODE_ENV"] = "production"
		} else if baseProduction {
			inherited["NODE_ENV"] = ""
		}
		if ctx.CDPath {
			inherited["CDPATH"] = "."
		} else if hasCDPath {
			inherited["CDPATH"] = ""
		}
		for _, key := range ctx.PackageExports {
			// Only the presence of the setting matters to static inspection.
			inherited[key] = ""
		}
		command = setupRuntimeCommandWithEnvironment(command, plan.Options.Env, inherited, env)
		scoped := command
		if ctx.DirDynamic {
			scopeItems = append(scopeItems, setupInspectionReview(setupDynamicDirectoryNote))
		}
		if !setupGeneratedVenv(command) {
			if ctx.Errexit {
				scoped = "set -e\n" + scoped
			}
			if ctx.PhysicalMode {
				scoped = "set -P\n" + scoped
			}
			scoped = scopedInspectionCommand(scoped, ctx.Dir, ctx.DirDynamic, ctx.Physical)
		}
		inheritedFunctions := len(ctx.ShellFunctions) > 0
		scanShellText(command, ctx, true)
		if inheritedFunctions && ctx.DirDynamic {
			// A later scan of this entry alone cannot see earlier definitions.
			scopeItems = append(scopeItems, setupInspectionReview(setupDynamicDirectoryNote))
			scoped = scopedInspectionCommand(command, "", true, false)
		}
		commands = append(commands, scoped)
		stepYarnConfigs = append(stepYarnConfigs, env["YARN_RC_FILENAME"])
		return scoped
	}
	for _, command := range plan.Options.PrepareCommands {
		inspect(&shell, command, nil)
	}
	// All prepare entries share one function. A return cannot skip a
	// directory change in the next function.
	shell.MayReturn = false
	if command := inspect(&shell, plan.Options.Command, nil); command != "" {
		tests = append(tests, command)
	}
	for _, step := range plan.Options.Steps {
		// The step runner starts a fresh Bash process in the prepared directory.
		stepShell := shell
		stepShell.AllExport, stepShell.Errexit, stepShell.PhysicalMode = false, false, false
		stepShell.ShellFunctions = nil
		if step.Always {
			stepShell = initialShell
		}
		command := inspect(&stepShell, step.Command, step.Env)
		if !step.Always {
			tests = append(tests, command)
		}
	}
	shell.MayReturn = false
	for _, command := range plan.Options.PostCommands {
		inspect(&shell, command, nil)
	}
	cleanup := initialShell
	for _, command := range plan.Options.AlwaysCommands {
		inspect(&cleanup, command, nil)
	}
	var inspection setupRuntimeInspection
	// Repository runtime declarations are review material. A configuration
	// that readyci check accepts is never blocked here; only the requirements
	// it retains authorize the run, and setup must not claim missing ones are
	// sealed.
	declared, declaredItems := inspection.declared(root, commands, plan.Options.RuntimeRequirements)
	if inspection.active["npm"] || inspection.active["pnpm"] || inspection.active["yarn"] {
		scopeItems = append(scopeItems, setupPackageEnvironmentReview(plan)...)
	}
	if inspection.individualLocks {
		scopeItems = append(scopeItems, setupInspectionReview("pnpm uses per-project lockfiles. Review all workspace projects selected by recursive installation and their pnpm-lock.yaml files."))
	}
	// Shell assignments can affect later commands in the same check.
	if inspection.yarnConfigOverride && len(inspection.yarnConfigDirs) > 0 && !preflightapi.RuntimeRequirementImplies(inspection.yarnRequirement, "<2") {
		scopeItems = append(scopeItems, setupInspectionReview("review the Yarn configuration filename selected by YARN_RC_FILENAME in the shell"))
	}
	for origin, dirs := range inspection.yarnConfigDirs {
		if len(dirs) == 0 {
			continue
		}
		// Only the sealed check constrains which Yarn reads the files.
		yarn := plan.Options.RuntimeRequirements["yarn"]
		var names []string
		if !preflightapi.RuntimeRequirementImplies(yarn, ">=2") {
			names = append(names, ".npmrc", ".yarnrc")
		}
		classicFiles := len(names)
		if !preflightapi.RuntimeRequirementImplies(yarn, "<2") {
			const key = "YARN_RC_FILENAME"
			base := defaultString(plan.Options.Env[key], ".yarnrc.yml")
			if name := stepYarnConfigs[origin]; name != "" {
				names = append(names, name)
			} else if len(plan.Variants) > 0 {
				for _, variant := range plan.Variants {
					names = appendUniqueString(names, defaultString(variant.Env[key], base))
				}
			} else {
				names = append(names, base)
			}
		}
		for index, name := range names {
			if !filepath.IsLocal(name) || filepath.Base(name) != name || name == "." {
				scopeItems = append(scopeItems, setupInspectionReview("YARN_RC_FILENAME must name a file in a project directory"))
				continue
			}
			modern := index >= classicFiles
			for _, start := range dirs {
				configured := false
				for dir := start; ; dir = filepath.Dir(dir) {
					if !modern && name == ".npmrc" {
						inspection.recordPackageInput(root, dir, name)
					} else {
						_, explicit := inspection.recordYarnConfig(root, dir, name, modern)
						configured = configured || explicit
					}
					if dir == "." {
						break
					}
				}
				// Yarn 4's default is relative to the invocation directory.
				// Any explicit list, including [], replaces that default.
				if modern && !configured && !preflightapi.RuntimeRequirementImplies(yarn, "<4") {
					inspection.recordPackageInput(root, start, ".env.yarn")
				}
			}
		}
	}
	// A modern Yarn member can declare further workspaces.
	for i := 0; i < len(inspection.workspaceFiles); i++ {
		manifest := inspection.workspaceFiles[i]
		if !inspection.recordWorkspaceInputs(root, manifest, plan.Options.ChangeMode == syncbundle.ChangeModeStaged) {
			scopeItems = append(scopeItems, setupInspectionReview("could not determine workspace installation inputs from "+manifest))
		}
	}
	if !inspection.recordLocalDependencies(root, nil, inspection.localInstallTargets) {
		scopeItems = append(scopeItems, setupInspectionReview("could not inspect dependencies of local installation targets"))
	}
	if !inspection.recordLocalDependencies(root, inspection.yarnInstallManifests, nil) {
		scopeItems = append(scopeItems, setupInspectionReview("could not inspect Yarn local dependencies"))
	}
	if !inspection.recordLocalDependencies(root, inspection.pnpmInstallManifests, nil) {
		scopeItems = append(scopeItems, setupInspectionReview(pnpmInstallationReview))
	}
	for _, path := range inspection.uninspectableInputs {
		scopeItems = append(scopeItems, setupInspectionReview("could not confirm a regular package input inside the repository: "+path))
	}
	var unsealed []setupUnresolvedItem
	for _, runtime := range sortedStringMapKeys(declared) {
		required, configured := declared[runtime], plan.Options.RuntimeRequirements[runtime]
		if required == "installed" {
			// A native worker may predate Ruby support. Without the
			// requirement, a successful capability probe says nothing
			// about whether the image provides Ruby and Bundler.
			if runtime == "ruby" && configured == "" && plan.Options.Container == "" {
				unsealed = append(unsealed, setupUnresolvedItem{
					Kind: setupUnresolvedRuntimeDeclarationNotApplied, Subject: runtime, Source: "selected command", Declared: required,
					Detail: "the selected command uses " + runtime + " but checks." + plan.Name + ".runtime_requirements does not request it. Add " + runtime + ": installed to check runner availability.",
				})
			}
			continue
		}
		if preflightapi.RuntimeRequirementImplies(configured, required) {
			continue
		}
		sealed := "does not require " + runtime
		if configured != "" {
			sealed = "only requires " + strconv.Quote(configured)
		}
		var sources []string
		for _, requirement := range inspection.declarations {
			if requirement.Runtime == runtime || requirement.Runtime == "package_manager" && strings.HasPrefix(requirement.Value, runtime+"@") {
				sources = appendUniqueString(sources, requirement.Source)
			}
		}
		unsealed = append(unsealed, setupUnresolvedItem{
			Kind: setupUnresolvedRuntimeDeclarationNotApplied, Subject: runtime, Source: defaultString(strings.Join(sources, ", "), "repository runtime declarations"), Declared: required,
			Detail: "repository runtime declarations narrow " + runtime + " to " + strconv.Quote(required) + ", but checks." + plan.Name + ".runtime_requirements " + sealed + "; add the declaration there or regenerate setup to seal it.",
		})
	}
	packageItems := setupPackageConfigReview(root, plan, inspection.packageConfigs, inspection.yarnLinkDirectories...)
	items := mergeSetupUnresolved(
		setupImportedWorkflowUnresolved(root, cfg.Checks[plan.Name], plan.Name, scope, plan.Options.RuntimeRequirements),
		setupUnresolvedForCheck(mergeSetupUnresolved(
			setupPythonDependencyReview(root, tests, plan.Options.PrepareCommands, hasDependencies),
			setupPythonJobReview(root, plan.Options.Command, plan.Options.PrepareCommands),
			declaredItems, scopeItems,
			packageItems,
			setupStagedDeclarationReview(root, plan, inspection.sourcePaths, packageItems),
			unsealed,
			setupOpaqueEntrypoints(root, commands),
		), plan.Name),
	)
	if plan.Options.Container != "" {
		for i := range items {
			items[i].describeJobContainerRuntime(plan.Options.Container)
		}
	}
	return commands, inspection.declarations, items
}

// setupSavedScopeReview returns the scope items of plain setup's proposal for
// a saved configuration that is still that proposal: the root package.json
// test script is still unrecognised and the saved checks are the ones setup
// proposes today. Adding, removing or editing a check answers the item.
func setupSavedScopeReview(root string, cfg config.ProjectConfig) []setupUnresolvedItem {
	if _, undetermined := detectedNodeScript(root); undetermined == "" {
		return nil
	}
	proposal, err := setupDetectedProposal(root, "generated", setupOptions{Profile: "remote-ci"})
	if err != nil || !setupSavedChecksMatch(cfg.Checks, proposal.template) {
		return nil
	}
	var items []setupUnresolvedItem
	for _, item := range proposal.items {
		if item.Kind == setupUnresolvedTestScopeUndetermined {
			items = append(items, item)
		}
	}
	return items
}

// setupImportedWorkflowUnresolved returns what the upstream job a check stands
// for declares but the check does not apply. Everything else is derived from
// the check itself. A check names its job in imported_from, whether setup
// imported it or someone translated the job by hand. The job is re-read on
// every preview instead of being saved, so a proposal and its saved
// configuration report the same items and a changed workflow reports its
// current ones.
func setupImportedWorkflowUnresolved(root string, check config.CheckConfig, name string, scope *setupImportScope, requirements map[string]string) []setupUnresolvedItem {
	imported := check.ImportedFrom
	if scope == nil && imported == nil {
		return nil // The check names no upstream job.
	}
	// The check runs its own commands, whatever the workflow says today.
	commands := setupCheckCommandReview(name, check.Command, check.Steps, check.Docker != nil && *check.Docker, check.Container != "")
	if scope != nil {
		// The configuration is this run's import proposal; its candidate was
		// just analyzed with the same runtime pins.
		selected := scope.Selected
		return mergeSetupUnresolved(setupImportedJobUnresolved(selected, selected.RuntimePins, requirements, name), commands, setupUnresolvedForCheck(setupPublishAccessReview(selected), name))
	}
	// Re-read without the recorded pins: each pin is checked against the
	// check below instead of being trusted.
	for _, candidate := range setupImportCandidates(root, "", nil) {
		if candidate.ID == imported.Candidate {
			items := mergeSetupUnresolved(setupImportedJobUnresolved(candidate, imported.RuntimePins, requirements, name), commands)
			// What the job is able to publish is a fact about the import.
			// It stands while the check is still the one the import
			// generates. An edited command is the owner's.
			generated, _ := setupImportedProposal(root, setupOptions{Profile: "remote-ci"}, "generated", candidate)
			if setupSavedChecksMatch(map[string]config.CheckConfig{setupImportCheckName(candidate): check}, generated) {
				items = mergeSetupUnresolved(items, setupUnresolvedForCheck(setupPublishAccessReview(candidate), name))
			}
			return items
		}
	}
	// The workflow or job is gone, was renamed, no longer looks like a
	// verification job, or the ID was never right. The check still runs exactly
	// as written, so this is a review item rather than a failure. Staying
	// silent would let a stale or mistyped ID switch the comparison off.
	return mergeSetupUnresolved(setupUnresolvedForCheck([]setupUnresolvedItem{{
		Kind: setupUnresolvedUpstreamJobNotFound, Subject: imported.Candidate, Source: "checks." + name + ".imported_from.candidate",
		Detail: "checks." + name + ".imported_from names " + strconv.Quote(imported.Candidate) + ", which matches no current import candidate, so the job's runtime declarations are not compared with this check. Set it to an import candidate ID from readyci setup --preview --import github-actions --json, or remove imported_from when the check no longer stands for an upstream job.",
	}}, name), commands)
}

// setupSavedChecksMatch reports whether the saved checks are the ones in a
// configuration setup generates today: the same names, each with the same
// command and steps. Proposal-time review items stand while this holds. Once
// the owner edits a command, the review no longer describes it.
func setupSavedChecksMatch(saved map[string]config.CheckConfig, generated string) bool {
	today, err := config.ParseProjectConfig([]byte(generated), "generated configuration")
	if err != nil || len(today.Checks) != len(saved) {
		return false
	}
	for name, check := range today.Checks {
		if other, ok := saved[name]; !ok || !reflect.DeepEqual(other.Command, check.Command) || !reflect.DeepEqual(other.Steps, check.Steps) {
			return false
		}
	}
	return true
}

// setupImportedJobUnresolved compares an import candidate's runtime
// declarations with the runtime requirements the check actually carries.
//
// A selector setup cannot translate, such as setup-node lts/*, stays
// unresolved unless the user pinned that runtime and the check's requirement
// still applies the pin. The pin is needed because a repository declaration
// such as package.json engines can give a pinned and an unpinned import the
// same requirement. A declaration setup does translate is unresolved when the
// check's requirement does not imply it, for example after the workflow moves
// to a new version once the configuration is saved.
func setupImportedJobUnresolved(candidate repoImportCandidate, pins, requirements map[string]string, check string) []setupUnresolvedItem {
	var items []setupUnresolvedItem
	// An inferred requirement can hide the version files that conflicted
	// during generation. The current candidate was inspected independently
	// of the saved check, so retain its conflicts while that choice stands.
	for _, item := range candidate.Unresolved {
		if item.conflictsWith != "" && item.conflictsWith == requirements[item.Subject] && pins[item.Subject] != item.conflictsWith {
			items = append(items, item)
		}
	}
	for _, item := range candidate.WorkflowUnresolved {
		if pin := pins[item.Subject]; item.Kind == setupUnresolvedRuntimeDeclarationNotApplied && pin != "" &&
			preflightapi.RuntimeRequirementImplies(requirements[item.Subject], pin) {
			continue
		}
		items = append(items, item)
	}
	for _, runtime := range sortedStringMapKeys(candidate.RuntimeRequirements) {
		required, configured := candidate.RuntimeRequirements[runtime], requirements[runtime]
		if required == "installed" || preflightapi.RuntimeRequirementImplies(configured, required) {
			continue
		}
		sealed := "does not require " + runtime
		if configured != "" {
			sealed = "only requires " + strconv.Quote(configured)
		}
		items = append(items, setupUnresolvedItem{
			Kind: setupUnresolvedRuntimeDeclarationNotApplied, Subject: runtime, Source: candidate.ID, Declared: required,
			Detail: "the imported workflow job declares " + runtime + " " + strconv.Quote(required) + ", but checks." + check + ".runtime_requirements " + sealed + "; add the declaration there or regenerate setup to seal it.",
		})
	}
	return setupUnresolvedForCheck(items, check)
}

func validateSetupEnvironment(environment *setupEnvironmentReport) error {
	if environment == nil || len(environment.Blockers) == 0 {
		return nil
	}
	if environment.preflightError != nil {
		return environment.preflightError
	}
	message := "setup environment preflight blocked: " + strings.Join(environment.Blockers, "; ")
	if capability := environment.WorkerCapability; capability != nil {
		if policy := capability.Policy; policy != nil && !policy.Allowed {
			return normalizeCLIError(api.ResponseError{
				Operation: "setup environment preflight", StatusCode: policy.StatusCode,
				Status: http.StatusText(policy.StatusCode), Code: policy.Code, Body: policy.Message,
			})
		}
		return cliError{Code: "worker_unavailable", Classification: preflightapi.ClassificationWorkerUnavailable,
			ExitCode: cliExitTemporaryUnavailable, Retryable: true, Message: message}
	}
	return cliConfigError(message, nil)
}

func printSetupEnvironment(environment *setupEnvironmentReport) {
	if environment == nil {
		return
	}
	fmt.Printf("environment: %s (image=%s network=%s docker=%t)\n", environment.Status, environment.Image, valueOrDash(environment.NetworkMode), environment.Docker)
	if len(environment.NetworkAllowlist) > 0 {
		fmt.Printf("  network_allowlist: %s\n", strings.Join(environment.NetworkAllowlist, ","))
	}
	if review := environment.NetworkReview; review != nil {
		fmt.Printf("  network_review: %s (entire check, test endpoints %s)\n", review.PolicySource, review.TestEndpointStatus)
	}
	for _, name := range sortedStringMapKeys(environment.RuntimeRequirements) {
		fmt.Printf("  runtime: %s %s\n", name, environment.RuntimeRequirements[name])
	}
	for _, artifact := range environment.runtimeArchives() {
		fmt.Printf("  runtime_preparation: %s\n", setupRuntimeSource(artifact))
	}
	for _, requirement := range environment.Requirements {
		fmt.Printf("  runtime_requirement: %s %s (%s)\n", requirement.Runtime, requirement.Value, requirement.Source)
	}
	if environment.ScratchSizeBytes > 0 {
		fmt.Printf("  temporary_storage: %d bytes per-run device capacity (filesystem overhead reduces usable space)\n", environment.ScratchSizeBytes)
	}
	for _, item := range environment.Unresolved {
		fmt.Printf("  unresolved (%s): %s\n", item.Kind, item.Detail)
	}
	for _, warning := range environment.Warnings {
		if warning != setupNetworkWarning() {
			fmt.Printf("  review: %s\n", warning)
		}
	}
	for _, blocker := range environment.Blockers {
		fmt.Printf("  blocked: %s\n", blocker)
	}
}
