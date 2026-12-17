package main

import (
	"errors"
	"fmt"
	"net/http"
	"os"
	"strings"

	"github.com/DeanStr/readyci-cli/internal/api"
	"github.com/DeanStr/readyci-cli/pkg/config"
)

// Preview, printing and writing all use the same local proposal. Worker
// availability never changes the chosen command.
func proposeSetupConfig(root, projectID string, options setupOptions) (setupReport, error) {
	var report setupReport
	var template string
	var err error
	switch {
	case options.ApprovedProposal != nil:
		report.ImportScope = options.ApprovedProposal.ImportScope
		report.ProposedConfig = options.ApprovedProposal.ProposedConfig
		report.generatedItems = options.ApprovedProposal.generatedItems
		return report, nil
	case options.ImportSource != "" || options.ImportCandidate != "":
		all := setupImportCandidates(root, "", options.RuntimePins)
		candidates := filterSetupImportCandidates(all, options.ImportSource)
		if options.ImportCandidate == "" {
			report.ImportCandidates = candidates
			for _, candidate := range candidates {
				if len(candidate.Unsupported) != 0 {
					continue
				}
				if _, err := selectSetupImport(candidate.ID, candidates); err == nil {
					report.SelectionStatus = "available"
					report.SelectionReason = "Select one command with --candidate ID."
					return report, nil
				}
			}
			report.SelectionStatus = "configuration_required"
			report.SelectionReason = "All matching commands require manual configuration. Write a check in .readyci.yml."
			if len(candidates) == 0 {
				report.SelectionReason = "No matching commands found. Write a check in .readyci.yml."
			}
			report.Warnings = append(report.Warnings, report.SelectionReason)
			return report, nil
		}
		candidate, err := selectSetupImport(options.ImportCandidate, candidates)
		if err != nil {
			return report, err
		}
		report.ImportScope = selectedSetupImportScope(*candidate, all)
	case options.Detect:
		proposal, err := setupDetectedProposal(root, projectID, options)
		if err != nil {
			return report, err
		}
		template, report.generatedItems = proposal.template, proposal.items
		if (template == "" || proposal.pnpmTest != "") && setupHasWorkflows(root) {
			report.ImportScope = setupWorkflowTest(root, proposal.pnpmTest)
		}
		if template == "" && report.ImportScope == nil {
			return report, setupNoEntrypointError()
		}
	case options.WriteHelpers:
		template = remoteCIProjectTemplateWithStandardHelpers(projectID, options.Image, options.Profile)
	default:
		template = remoteCIProjectTemplate(projectID, options.Image)
	}
	if report.ImportScope != nil {
		template, report.generatedItems = setupImportedProposal(root, options, projectID, report.ImportScope.Selected)
		template = appendSetupImportScope(template, report.ImportScope)
	}
	report.ProposedConfig, err = applySetupNetworkPolicy(template, options)
	return report, err
}

// Commands and sync paths are relative to the uploaded Git root.
func setupProposalRoot() (string, error) {
	root, err := inferenceRoot(".")
	if err != nil {
		return "", err
	}
	repo, err := os.Stat(root)
	if err != nil {
		return "", err
	}
	cwd, err := os.Stat(".")
	if err != nil {
		return "", err
	}
	if !os.SameFile(repo, cwd) {
		return "", cliConfigError("run readyci setup from the repository root to generate a configuration", nil)
	}
	return root, nil
}

func buildSetupReport(options setupOptions) (setupReport, error) {
	cfg, configPath, err := config.LoadProjectConfig(".")
	savedConfig, configLoadErr := cfg, err
	if err != nil {
		if configPath == "" {
			return setupReport{}, err
		}
		if options.WriteConfig && options.Force {
			cfg = config.DefaultProjectConfig()
			configPath = ""
		}
	}
	projectID := resolveSetupProjectID(options.ProjectID, cfg)
	if err := validateControlFreeValue("project_id", projectID); err != nil {
		return setupReport{}, err
	}
	if (options.ImportSource != "" || options.ImportCandidate != "") && configPath != "" && !options.Force {
		return setupReport{}, cliConfigError("import selection would replace existing configuration; use --force after reviewing it", nil)
	}
	if len(options.NetworkAllowlist) > 0 && configPath != "" && !options.Force {
		return setupReport{}, cliConfigError("--network-allowlist replaces generated configuration; use --force to review regeneration, or readyci check --network-mode allowlist --network-allowlist HOSTS for an existing check", nil)
	}
	if len(options.RuntimePins) > 0 && configPath != "" && !options.Force {
		return setupReport{}, cliConfigError("--runtime selects generated workflow runtimes; use --force to review regeneration of existing configuration", nil)
	}
	var report setupReport
	if configPath == "" || options.Force {
		root, err := setupProposalRoot()
		if err != nil {
			return setupReport{}, err
		}
		report, err = proposeSetupConfig(root, projectID, options)
		if err != nil {
			if options.WriteConfig || options.ImportCandidate != "" || !options.Detect {
				return setupReport{}, err
			}
			report.SelectionStatus = "configuration_required"
			report.SelectionReason = err.Error()
			report.Warnings = append(report.Warnings, err.Error())
		}
	}
	if report.ProposedConfig != "" {
		proposed, err := config.ParseProjectConfig([]byte(report.ProposedConfig), "proposed configuration")
		if err != nil {
			return setupReport{}, err
		}
		if err := validateProjectConfig(proposed); err != nil {
			return setupReport{}, err
		}
		// --detect=false permits an empty scaffold for manual editing.
		if options.Detect || options.CheckName != "" {
			if err := validateGuidedSetupCheck(options.CheckName, sortedCheckNames(proposed.Checks)); err != nil {
				return setupReport{}, err
			}
		}
		cfg = proposed
	}
	if options.WriteConfig && (configPath == "" || options.Force) {
		if report.ProposedConfig == "" {
			return setupReport{}, cliConfigError("writing an imported check requires --candidate ID", nil)
		}
		writePath, err := initConfigPath(options.Force)
		if err != nil {
			return setupReport{}, err
		}
		if err := writeSetupConfig(writePath, report.ProposedConfig, options.Force); err != nil {
			return setupReport{}, err
		}
		// Preserve the exact bytes that were approved across account and
		// capability requests, including when setup runs non-interactively.
		saved, err := readSetupConfigState()
		if err != nil {
			return setupReport{}, err
		}
		if !sameFilepath(saved.selected, writePath) || string(saved.files[saved.selected].data) != report.ProposedConfig {
			return setupReport{}, cliConfigError("configuration changed during setup; run readyci setup again to review it", nil)
		}
		report.savedState = &saved
		report.Written = append(report.Written, writePath)
		cfg, configPath, err = config.LoadProjectConfig(".")
		savedConfig, configLoadErr = cfg, err
		if err != nil {
			return setupReport{}, err
		}
		if cfg.ProjectID != "" {
			projectID = cfg.ProjectID
		}
	}

	report.APIURL = normalizeAPIURL(options.APIURL)
	report.ProjectID = projectID
	report.Check = strings.TrimSpace(options.CheckName)
	report.Checks = sortedCheckNames(cfg.Checks)
	report.RuntimePins = copyStringMap(options.RuntimePins)
	if report.ProposedConfig != "" {
		report.unsavedProposal = !options.WriteConfig
		report.SelectionStatus = "selected"
		report.SelectionReason = "Review the commands and network access."
		if report.ImportScope != nil {
			report.SelectionReason = report.ImportScope.Coverage
		} else if options.Detect && setupHasWorkflows(".") {
			report.SelectionReason = setupLocalScope
			report.Warnings = append(report.Warnings, setupLocalScope)
		}
	}

	var configErr error
	if configLoadErr != nil {
		configErr = configLoadErr
	} else if configPath != "" {
		configErr = validateProjectConfigForConfigPath(savedConfig, configPath)
	}
	report.configError = configErr
	switch {
	case configPath == "":
		report.ConfigStatus = "missing"
	case configErr != nil:
		report.ConfigPath = configPath
		report.ConfigStatus = "invalid"
		report.Warnings = append(report.Warnings, configErr.Error())
	default:
		report.ConfigPath = configPath
		report.ConfigStatus = "ok"
	}
	switch {
	case len(report.Checks) == 0 && (report.ProposedConfig != "" || report.ConfigStatus == "ok" && report.SelectionStatus == ""):
		report.SelectionStatus = "configuration_required"
		report.SelectionReason = "Define a test check in " + defaultString(report.ConfigPath, ".readyci.yml") + " before running setup."
		report.Warnings = append(report.Warnings, report.SelectionReason)
		report.Check = ""
	case report.SelectionStatus == "available" || report.SelectionStatus == "configuration_required":
		// A replacement inventory has no selected check, even when the file
		// being replaced contains a runnable check.
		report.Check = ""
	case report.Check == "":
		report.Check = preferredSetupCheck(cfg, report.Checks)
		if report.Check == "" && len(report.Checks) > 0 {
			report.SelectionStatus = "configuration_required"
			report.SelectionReason = "Only dependency installers are configured. Add a test check or select an installer explicitly with --check NAME."
			report.Warnings = append(report.Warnings, report.SelectionReason)
		}
	}
	if report.ConfigStatus == "ok" || report.ProposedConfig != "" {
		if warning := sharedSourceScopeWarning(cfg); warning != "" {
			report.Warnings = append(report.Warnings, warning)
		}
	}

	if options.WriteMakefile {
		makefilePath := "readyci.mk"
		if err := writeSetupGeneratedFile(makefilePath, setupMakefileScaffold(normalizeAPIURL(options.APIURL), projectID), 0o644, options.Force); err != nil {
			return setupReport{}, err
		}
		report.Written = append(report.Written, makefilePath)
	}
	if options.WriteHelpers {
		for _, name := range []string{"shell-syntax", "ops-config"} {
			path, content, err := setupHelperScript(name)
			if err != nil {
				return setupReport{}, err
			}
			if err := writeSetupHelperScript(path, content, options.Force); err != nil {
				return setupReport{}, err
			}
			report.Written = append(report.Written, path)
		}
	}

	token, err := effectiveAPIToken(options.APIURL, options.APIToken)
	if err != nil {
		report.authError = err
		report.AuthStatus = "error"
		report.Warnings = append(report.Warnings, err.Error())
	} else if token == "" {
		report.AuthStatus = "missing"
	} else {
		ctx, stop := signalContext()
		defer stop()
		usage, err := api.NewClient(options.APIURL, api.WithToken(token)).AccountUsage(ctx)
		var responseErr api.ResponseError
		switch {
		case err == nil:
			report.AuthStatus = "ok"
			report.TeamID = usage.TeamID
			report.PlanID = usage.Plan.ID
		case errors.As(err, &responseErr) && responseErr.StatusCode == http.StatusForbidden && responseErr.Code == "auth_scope_required":
			report.AuthStatus = "ok"
			report.Warnings = append(report.Warnings, "account details are unavailable without account:read; run permissions will be checked when the check starts")
		default:
			report.authError = err
			report.AuthStatus = "error"
			report.Warnings = append(report.Warnings, "account check failed: "+err.Error())
		}
	}
	report.config = cfg
	reconcileSetupEnvironment(options, cfg, &report)
	if report.savedState != nil {
		if err := report.savedState.verify(); err != nil {
			return setupReport{}, err
		}
	}
	report.Next = setupNextCommands(report, options)
	return report, nil
}

func preferredSetupCheck(cfg config.ProjectConfig, checks []string) string {
	for _, candidate := range []string{"affected", "touched", "ci", "test", "web", "go", "rust", "staged"} {
		if containsString(checks, candidate) && !config.IsDependencyCheck(cfg, candidate) {
			return candidate
		}
	}
	for _, name := range checks {
		if !config.IsDependencyCheck(cfg, name) {
			return name
		}
	}
	return ""
}

func setupPositionalCheck(name string) string {
	if strings.HasPrefix(name, "-") {
		return "-- " + shellQuoteArg(name)
	}
	return shellQuoteArg(name)
}

func (report setupReport) generatedNetworkPolicy(options setupOptions) bool {
	return report.ProposedConfig != "" && (options.Profile == "strict" || len(options.NetworkAllowlist) > 0)
}

func setupExecutionFlags(report setupReport, options setupOptions) string {
	command := apiURLFlag(report.APIURL) + " --project " + shellQuoteArg(report.ProjectID)
	if report.generatedNetworkPolicy(options) {
		// Resolution can fail before the environment report has a plan.
		// The generated policy is already validated and applies to all checks.
		network := report.config.Network
		// Explicitly clear any ambient allowlist for an offline run.
		command += " --network-mode " + network.Mode + " --network-allowlist="
		if len(network.Allowlist) > 0 {
			command += shellQuoteArg(strings.Join(network.Allowlist, ","))
		}
	}
	return command
}

func setupCheckInvocation(report setupReport, options setupOptions, flags string) string {
	return "readyci check" + setupExecutionFlags(report, options) + flags + " " + setupPositionalCheck(report.Check)
}

func setupNextCommands(report setupReport, options setupOptions) []string {
	var commands []string
	apiFlag := apiURLFlag(report.APIURL)
	policy := " --project " + shellQuoteArg(report.ProjectID)
	if options.Profile == "strict" {
		policy += " --profile strict"
	}
	if options.Image != "" {
		policy += " --image " + shellQuoteArg(options.Image)
	}
	if len(options.NetworkAllowlist) > 0 {
		policy += " --network-allowlist " + shellQuoteArg(strings.Join(options.NetworkAllowlist, ","))
	}
	if report.SelectionStatus == "configuration_required" {
		if report.ConfigStatus == "ok" && len(report.Checks) == 0 && !report.unsavedProposal {
			return []string{"readyci config validate"}
		}
		return []string{"readyci setup --print --detect=false" + policy}
	}
	if report.ConfigStatus == "invalid" && !report.unsavedProposal {
		return []string{"readyci config validate"}
	}
	if report.AuthStatus != "ok" {
		commands = append(commands, "readyci login"+apiFlag)
	}
	setup := "readyci setup" + apiFlag + policy
	if options.Force && report.ConfigPath != "" {
		setup += " --force"
	}
	if options.CheckName != "" {
		setup += " --check " + shellQuoteArg(options.CheckName)
	}
	setup += setupRuntimePinNextFlags(report.RuntimePins)
	switch {
	case report.SelectionStatus == "available":
		commands = append(commands, setup+" --candidate ID")
	case report.ImportScope != nil && !options.WriteConfig:
		commands = append(commands, setup+" --candidate "+shellQuoteArg(report.ImportScope.Selected.ID)+" --write-config")
	case report.ConfigStatus == "missing" || report.ProposedConfig != "" && !options.WriteConfig:
		commands = append(commands, setup)
	case report.Check == "affected" || report.Check == "touched":
		commands = append(commands, "readyci affected"+setupExecutionFlags(report, options)+" --check "+report.Check+" --open")
	case report.Check != "":
		commands = append(commands, setupCheckInvocation(report, options, " --open"))
	}
	return commands
}

func apiURLFlag(apiURL string) string {
	normalized := normalizeAPIURL(apiURL)
	if normalized == "" {
		return ""
	}
	if normalized == normalizeAPIURL(defaultAPIURL()) &&
		normalized == normalizeAPIURL(envDefault("READYCI_API_URL", defaultAPIURL())) {
		return ""
	}
	return " --api-url " + shellQuoteArg(normalized)
}

func readyCIAPIEnvCommand(apiURL, token string) string {
	tokenExport := "READYCI_API_TOKEN=" + shellQuoteArg(token)
	normalized := normalizeAPIURL(apiURL)
	if normalized == normalizeAPIURL(defaultAPIURL()) &&
		normalized == normalizeAPIURL(envDefault("READYCI_API_URL", defaultAPIURL())) {
		return "export " + tokenExport
	}
	return "export READYCI_API_URL=" + shellQuoteArg(normalized) + " " + tokenExport
}

func printSetupReport(report setupReport) {
	fmt.Printf("Project %s · config %s · auth %s\n", report.ProjectID, defaultString(report.ConfigPath, report.ConfigStatus), report.AuthStatus)
	if report.Check != "" {
		fmt.Printf("Check %s\n", report.Check)
	}
	if report.SelectionStatus == "available" {
		fmt.Println(report.SelectionReason)
	}
	if report.ImportScope != nil {
		fmt.Printf("selected_candidate: %s\n", report.ImportScope.Selected.ID)
		if matrix := setupImportMatrixDescription(report.ImportScope.Selected.Matrix); matrix != "" {
			fmt.Printf("selected_matrix: %s\n", matrix)
		}
		fmt.Printf("scope: %s\n", report.ImportScope.Coverage)
		for _, requirement := range report.ImportScope.Selected.Requirements {
			fmt.Printf("  review: %s\n", requirement)
		}
		for _, omitted := range report.ImportScope.Omitted {
			fmt.Printf("not_imported: %s\n", omitted.ID)
			if matrix := setupImportMatrixDescription(omitted.Matrix); matrix != "" {
				fmt.Printf("  matrix: %s\n", matrix)
			}
			for _, blocker := range omitted.Unsupported {
				fmt.Printf("  blocked: %s\n", blocker)
			}
		}
	}
	if report.ProposedConfig != "" && len(report.Written) == 0 {
		printSetupCommands(os.Stdout, report.config)
	}
	if report.Check != "" || report.ConfigStatus == "ok" {
		printSetupEnvironment(report.Environment)
	}
	if readiness := setupMilestoneSummary(report); readiness != "" {
		fmt.Printf("readiness: %s\n", readiness)
	}
	for _, path := range report.Written {
		fmt.Printf("wrote: %s\n", path)
	}
	for _, warning := range report.Warnings {
		fmt.Printf("warning: %s\n", warning)
	}
	// Each unresolved note prints once: the environment's items above, then
	// the first candidate that adds another.
	listed := map[string]bool{}
	if report.Environment != nil {
		for _, item := range report.Environment.Unresolved {
			listed[item.Note()] = true
		}
	}
	for _, candidate := range report.ImportCandidates {
		fmt.Printf("import_candidate: %s · %s\n", candidate.ID, candidate.Command)
		if matrix := setupImportMatrixDescription(candidate.Matrix); matrix != "" {
			fmt.Printf("  matrix: %s\n", matrix)
		}
		for _, requirement := range candidate.Requirements {
			fmt.Printf("  review: %s\n", requirement)
		}
		for _, item := range candidate.Unresolved {
			if !listed[item.Note()] {
				listed[item.Note()] = true
				fmt.Printf("  unresolved (%s): %s\n", item.Kind, item.Detail)
			}
		}
		for _, unsupported := range candidate.Unsupported {
			fmt.Printf("  manual_configuration: %s\n", unsupported)
		}
		for _, unsupported := range candidate.AutomaticUnsupported {
			fmt.Printf("  explicit_selection: %s\n", unsupported)
		}
	}
	fmt.Println("next:")
	for _, command := range report.Next {
		fmt.Printf("  %s\n", command)
	}
}

func doctorHealthClient() *http.Client {
	return &http.Client{Timeout: doctorHealthTimeout}
}
