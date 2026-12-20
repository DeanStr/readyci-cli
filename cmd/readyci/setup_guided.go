package main

import (
	"bufio"
	"fmt"
	"io"
	"strings"

	"github.com/DeanStr/readyci-cli/pkg/config"
	"github.com/DeanStr/readyci-cli/pkg/preflightapi"
)

// Guided setup uses the same configuration and server-owned execution path as
// explicit setup/check commands. Consent precedes writes and source upload.
func guidedSetup(options setupOptions, input io.Reader, output io.Writer, yes bool) error {
	reader := bufio.NewReader(input)
	state, err := readSetupConfigState()
	if err != nil {
		return err
	}
	report, err := buildSetupReport(options)
	if err != nil {
		return err
	}
	if report.configError != nil && !options.Force {
		return report.configError
	}
	if report.authError != nil {
		return report.authError
	}
	if err := state.verify(); err != nil {
		return err
	}
	if report.SelectionStatus == "configuration_required" || report.SelectionStatus == "available" {
		return cliConfigError(report.SelectionReason, nil)
	}
	if report.AuthStatus == "missing" {
		if yes {
			return cliAuthMissingError("sign in with readyci login or set READYCI_API_TOKEN before using setup --yes", nil)
		}
		approved, err := confirmSetup(reader, output, "Sign in using your browser?")
		if err != nil || !approved {
			return err
		}
		if err := loginCommand([]string{"--api-url", options.APIURL}); err != nil {
			return err
		}
		report, err = buildSetupReport(options)
		if err != nil {
			return err
		}
		if report.authError != nil {
			return report.authError
		}
		if report.AuthStatus != "ok" {
			return cliAuthMissingError("sign-in did not provide a Ready CI credential", nil)
		}
		if err := state.verify(); err != nil {
			return err
		}
	}
	if report.ConfigStatus == "missing" || options.Force {
		template := report.ProposedConfig
		if report.ProposedConfig == "" || len(report.Checks) == 0 {
			return cliConfigError("configuration required: define a test check in .readyci.yml before running setup", nil)
		}
		// Show the exact YAML up front for replacements, explicit imports and
		// overrides. A first-time automatic proposal can be expanded in place.
		details := ""
		if options.Force || options.ImportCandidate != "" || len(options.NetworkAllowlist) > 0 || len(options.RuntimePins) > 0 {
			fmt.Fprintf(output, "\nConfiguration for project %s:\n%s\n", report.ProjectID, template)
		} else {
			details = template
			printSetupProposal(output, report, report.config)
		}
		question := "Save this configuration?"
		if options.Force && report.ConfigStatus != "missing" {
			question = "Replace the existing configuration with this configuration?"
		}
		if !yes {
			approved, err := confirmSetupWithDetails(reader, output, question, details)
			if err != nil || !approved {
				return err
			}
		}
		if err := state.verify(); err != nil {
			return err
		}
		options.ProjectID = report.ProjectID
		options.ApprovedProposal = &report
		options.WriteConfig = true
		report, err = buildSetupReport(options)
		if err != nil {
			return err
		}
		if report.authError != nil {
			return report.authError
		}
	} else if err := validateGuidedSetupCheck(options.CheckName, report.Checks); err != nil {
		return err
	}
	if report.savedState != nil {
		state = *report.savedState
	}
	for _, warning := range report.Warnings {
		if warning != setupLocalScope {
			fmt.Fprintln(output, "Review:", warning)
		}
	}
	if e := report.Environment; e != nil {
		for _, item := range e.Unresolved {
			fmt.Fprintln(output, "Review:", item.Detail)
		}
		for _, warning := range e.Warnings {
			if warning != setupNetworkWarning() {
				fmt.Fprintln(output, "Review:", warning)
			}
		}
		for _, a := range e.runtimeArchives() {
			fmt.Fprintf(output, "  Prepare %s\n", setupRuntimeSource(a))
		}
	}
	if err := setupCheckCommand(options, report, true, func(d checkDryRunReport) {
		fmt.Fprintln(output, "Destination", report.APIURL)
		if report.TeamID != "" {
			fmt.Fprintln(output, "Team", report.TeamID)
		}
		printGuidedCheck(output, d)
	}); err != nil {
		return err
	}
	// Running the check is how setup establishes test feedback; restate what
	// is still unconfirmed next to the question.
	if readiness := setupMilestoneSummary(report); readiness != "" {
		fmt.Fprintf(output, "\nReadiness: %s\n", readiness)
	}
	if !yes {
		approved, err := confirmSetup(reader, output, "Run this check remotely?")
		if err != nil || !approved {
			return err
		}
	}
	if err := state.verify(); err != nil {
		return err
	}
	if err := setupCheck(options, report, false); err != nil {
		return err
	}
	fmt.Fprintf(output, "Repeat this check with %s\n", setupCheckInvocation(report, options, ""))
	return nil
}

func guidedPreparation(command string) string {
	if setupGeneratedVenv(command) {
		return "Create a fresh Python virtual environment"
	}
	return command
}

func printSetupCommands(output io.Writer, cfg config.ProjectConfig) {
	for _, name := range sortedCheckNames(cfg.Checks) {
		check := cfg.Checks[name]
		for _, cmd := range check.Prepare {
			fmt.Fprintf(output, "  Prepare %s  %s\n", name, guidedPreparation(cmd))
		}
		if check.Command != "" {
			fmt.Fprintf(output, "  %-12s  %s\n", name, check.Command)
		}
		for _, step := range check.Steps {
			fmt.Fprintf(output, "  %-12s  %s\n", name, step.Command)
		}
	}
}

func printSetupProposal(output io.Writer, report setupReport, cfg config.ProjectConfig) {
	fmt.Fprintf(output, "\nProject %s · .readyci.yml\n", report.ProjectID)
	printSetupCommands(output, cfg)
	fmt.Fprintf(output, "  Runner        %s\n  Network       %s %s\n", defaultString(cfg.Image, preflightapi.DefaultImage), defaultString(cfg.Network.Mode, "none"), strings.Join(cfg.Network.Allowlist, ", "))
	if report.SelectionReason == setupLocalScope {
		fmt.Fprintln(output, "  Scope        ", setupLocalScope)
	}
	if e := report.Environment; e != nil {
		for _, blocker := range e.Blockers {
			fmt.Fprintln(output, "  Blocked     ", blocker)
		}
		for _, item := range mergeSetupUnresolved(report.generatedItems, e.Unresolved) {
			switch item.Kind {
			case setupUnresolvedPackageConfigExcluded, setupUnresolvedRuntimeDeclarationNotApplied, setupUnresolvedRuntimeFamilyUnsupported, setupUnresolvedTestScopeUndetermined:
				fmt.Fprintln(output, "  Review      ", item.Detail)
			}
		}
	}
}

func confirmSetup(reader *bufio.Reader, output io.Writer, question string) (bool, error) {
	return confirmSetupWithDetails(reader, output, question, "")
}

func confirmSetupWithDetails(reader *bufio.Reader, output io.Writer, question, details string) (bool, error) {
	choices := "Y/n"
	if details != "" {
		choices = "Y/n/v to view YAML"
	}
	for {
		fmt.Fprintf(output, "%s [%s] ", question, choices)
		answer, err := reader.ReadString('\n')
		if err != nil {
			return false, cliConfigError("setup input ended before confirmation; use --yes for automation", err)
		}
		switch strings.ToLower(strings.TrimSpace(answer)) {
		case "", "y", "yes":
			return true, nil
		case "n", "no":
			fmt.Fprintln(output, "Setup stopped. Run readyci setup when you're ready to continue.")
			return false, nil
		case "v", "view":
			if details != "" {
				fmt.Fprintln(output, details)
				continue
			}
			fallthrough
		default:
			fmt.Fprintln(output, "Enter yes or no.")
		}
	}
}

func setupCheck(options setupOptions, report setupReport, dryRun bool) error {
	return setupCheckCommand(options, report, dryRun, printCheckDryRunReport)
}

func setupCheckCommand(options setupOptions, report setupReport, dryRun bool, preview func(checkDryRunReport)) error {
	if err := validateSetupEnvironment(report.Environment); err != nil {
		return err
	}
	if report.configError != nil && !report.unsavedProposal {
		return report.configError
	}
	if report.authError != nil {
		return report.authError
	}
	if report.plan == nil {
		return cliConfigError("configuration required: add the repository's documented test command to .readyci.yml before running setup", nil)
	}
	// Re-reading the workspace here could discard an unsaved proposal or
	// run a different check from the one that passed capability preflight.
	path := report.ConfigPath
	if report.unsavedProposal {
		path = inferredConfigPath
	}
	return executeCheckPlan(*report.plan, report.config, path, checkExecutionOptions{
		APIURL: options.APIURL, APIToken: options.APIToken, DryRun: dryRun, Preview: preview,
		Inferred: report.unsavedProposal, SelectionMode: "explicit_check", SelectedReason: "Selected by setup.",
	})
}

func validateGuidedSetupCheck(name string, checks []string) error {
	if len(checks) == 0 {
		return cliConfigError("configuration required: no runnable test check was selected; configure the repository's documented tests before saving or running setup", nil)
	}
	name = strings.TrimSpace(name)
	if name != "" && !containsString(checks, name) {
		return cliConfigError(fmt.Sprintf("unknown check %q (available: %s)", name, strings.Join(checks, ", ")), nil)
	}
	return nil
}

// Present the same resolved plan and upload used by check --dry-run. Keep
// all executable commands visible, including steps skipped on success.
func printGuidedCheck(out io.Writer, d checkDryRunReport) {
	fmt.Fprintf(out, "\nRemote check %s · %s · %s (%s)\n", d.Check, d.ProjectID, d.Image, d.RunnerSize)
	fmt.Fprintf(out, "  Region   %s · timeout %s · retries %d\n", d.Region, secondsLabel(d.TimeoutSeconds), d.Retries)
	if d.DependencyCheck != "" {
		fmt.Fprintln(out, "  Dependencies ", d.DependencyCheck)
	}
	for _, cmd := range d.PrepareCommands {
		fmt.Fprintln(out, "  Prepare ", guidedPreparation(cmd))
	}
	if d.Command != "" {
		fmt.Fprintln(out, "  Run     ", d.Command)
	}
	for _, step := range d.Steps {
		if !step.Always {
			fmt.Fprintf(out, "  %s  %s\n", step.Name, step.Command)
		}
	}
	for _, cmd := range d.PostCommands {
		fmt.Fprintln(out, "  Post    ", cmd)
	}
	for _, step := range d.Steps {
		if step.Always {
			fmt.Fprintf(out, "  %s (always)  %s\n", step.Name, step.Command)
		}
	}
	for _, cmd := range d.AlwaysCommands {
		fmt.Fprintln(out, "  Always  ", cmd)
	}
	for _, runtime := range sortedStringMapKeys(d.RuntimeRequirements) {
		fmt.Fprintln(out, "  Runtime ", runtime, d.RuntimeRequirements[runtime])
	}
	if d.Docker || d.Container != "" {
		fmt.Fprintln(out, "  Docker  ", d.Docker, d.Container)
	}
	if len(d.Services) > 0 {
		fmt.Fprintln(out, "  Services", strings.Join(d.Services, ", "))
	}
	fmt.Fprintln(out, "  Cache   ", cachePreview(d.CacheMode, d.CachePaths, d.CacheKeyFiles))
	fmt.Fprintln(out, "  Network ", d.NetworkMode, strings.Join(d.NetworkAllowlist, ", "))
	if d.NetworkMode == "allowlist" {
		fmt.Fprintln(out, "  Network access applies to preparation and tests. Confirm any external test endpoints.")
	}
	fmt.Fprintf(out, "  Upload   %s changes, %d entries, %d changed, %d untracked, %d tracked omitted\n", d.Sync.ChangeMode, d.Sync.EntryCount, d.Sync.ChangedFilesCount, d.Sync.UntrackedCount, len(d.Sync.OmittedTrackedFiles))
	if len(d.MatrixVariants) > 0 {
		fmt.Fprintf(out, "  Matrix   %d\n", d.MatrixVariantCount)
		for _, variant := range d.MatrixVariants {
			fmt.Fprintln(out, "  Variant ", variant)
		}
	}
	for i, path := range d.Sync.OmittedTrackedFiles {
		if i == 5 {
			fmt.Fprintln(out, "  Additional omitted paths are hidden.")
			break
		}
		fmt.Fprintln(out, "  Omitted ", path)
	}
	for _, path := range d.ArtifactPaths {
		fmt.Fprintln(out, "  Artifact ", path)
	}
	if d.KeepFailed {
		fmt.Fprintln(out, "  Retention  keep_failed is enabled. A failed workspace archive will be retained.")
	}
	if d.SecretsRequested {
		fmt.Fprintln(out, "  Secrets requested")
	}
	for _, warning := range uniqueStrings(append(d.Warnings, d.Sync.Warnings...)) {
		fmt.Fprintln(out, "  Review  ", warning)
	}
	fmt.Fprintf(out, "Preview this check’s source view with readyci check --dry-run %s\n", setupPositionalCheck(d.Check))
}
