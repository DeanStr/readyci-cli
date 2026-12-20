package main

import (
	"flag"
	"fmt"
	"os"
	"strings"

	"github.com/DeanStr/readyci-cli/pkg/config"
	"golang.org/x/term"
)

type setupReport struct {
	APIURL           string                  `json:"api_url"`
	ProjectID        string                  `json:"project_id"`
	ConfigPath       string                  `json:"config_path,omitempty"`
	ConfigStatus     string                  `json:"config_status"`
	AuthStatus       string                  `json:"auth_status"`
	TeamID           string                  `json:"team_id,omitempty"`
	PlanID           string                  `json:"plan_id,omitempty"`
	Check            string                  `json:"check,omitempty"`
	Checks           []string                `json:"checks,omitempty"`
	Written          []string                `json:"written,omitempty"`
	Warnings         []string                `json:"warnings,omitempty"`
	Next             []string                `json:"next"`
	ImportCandidates []repoImportCandidate   `json:"import_candidates,omitempty"`
	SelectionStatus  string                  `json:"selection_status,omitempty"`
	SelectionReason  string                  `json:"selection_reason,omitempty"`
	ImportScope      *setupImportScope       `json:"import_scope,omitempty"`
	ProposedConfig   string                  `json:"proposed_config,omitempty"`
	Environment      *setupEnvironmentReport `json:"environment,omitempty"`
	RuntimePins      map[string]string       `json:"runtime_pins,omitempty"`

	generatedItems  []setupUnresolvedItem
	unsavedProposal bool
	savedState      *setupConfigState
	authError       error
	configError     error
	config          config.ProjectConfig
	plan            *checkRunPlan
}

func setupCommand(args []string) error {
	fs := flag.NewFlagSet("setup", flag.ContinueOnError)
	fs.SetOutput(os.Stderr)
	apiURL, apiToken := apiFlags(fs)
	projectID := fs.String("project", envDefault("READYCI_PROJECT_ID", ""), "project id")
	checkName := fs.String("check", "", "preferred configured check for first-run commands")
	profile := fs.String("profile", "remote-ci", "setup profile: remote-ci or strict")
	image := fs.String("image", "", "runner image for the generated configuration")
	networkAllowlist := fs.String("network-allowlist", "", "replace generated network policy with this reviewed comma-separated allowlist for the entire check")
	var runtimeSelections stringSliceFlag
	fs.Var(&runtimeSelections, "runtime", "pin an imported workflow runtime numerically, e.g. node=24 or python=3.12; repeatable for node, go, python, java, ruby, pnpm")
	printConfig := fs.Bool("print", false, "print starter configuration without authentication, network access, or writes")
	preview := fs.Bool("preview", false, "inspect setup without writing files, signing in, or running checks")
	yes := fs.Bool("yes", false, "save configuration and run the first check without prompts; requires authentication")
	runCheck := fs.Bool("run", false, "preview and run the selected remote check")
	writeConfig := fs.Bool("write-config", false, "write .readyci.yml when no config exists")
	detect := fs.Bool("detect", true, "suggest checks from root Make targets and Go, Rust or Node.js projects")
	importSource := fs.String("import", "", "list existing commands with --preview --import make or github-actions")
	importCandidate := fs.String("candidate", "", "import one ID from setup --preview --import SOURCE")
	force := fs.Bool("force", false, "allow replacing existing Ready CI configuration")
	makefile := fs.Bool("makefile", false, "print Makefile wrapper targets for Ready CI")
	writeMakefile := fs.Bool("write-makefile", false, "write Ready CI Makefile wrapper targets to readyci.mk")
	helper := fs.String("helper", "", "print helper script: shell-syntax or ops-config")
	writeHelper := fs.Bool("write-helper", false, "write --helper output to its recommended path")
	writeHelpers := fs.Bool("write-helpers", false, "write all standard Ready CI helper scripts")
	jsonOutput := fs.Bool("json", false, "print machine-readable JSON")
	if err := fs.Parse(args); err != nil {
		return cliConfigError(err.Error(), err)
	}
	if fs.NArg() != 0 {
		return cliConfigError("usage: readyci setup [--yes|--preview] [--api-url URL] [--token TOKEN] [--project PROJECT] [--check NAME] [--profile remote-ci|strict] [--runtime NAME=VERSION] [--write-config] [--run] [--write-makefile] [--write-helpers] [--detect=false] [--force] [--makefile] [--helper NAME] [--write-helper] [--json]", nil)
	}
	if *profile != "remote-ci" && *profile != "strict" {
		return cliConfigError(fmt.Sprintf("unknown setup profile %q", *profile), nil)
	}
	runtimePins, err := parseSetupRuntimePins(runtimeSelections)
	if err != nil {
		return err
	}
	helperName := strings.TrimSpace(*helper)
	scaffold := *makefile || helperName != ""
	helperOutput := scaffold || *writeMakefile || *writeHelpers || *writeHelper
	importing := *importSource != "" || *importCandidate != ""
	if len(runtimePins) > 0 && (!*detect || helperOutput || *importSource == "make") {
		return cliConfigError("--runtime requires detected workflow setup without helper output", nil)
	}
	var reviewedNetwork []string
	if flagProvided(fs, "network-allowlist") {
		var err error
		reviewedNetwork, err = normalizeSetupNetworkAllowlist(*networkAllowlist, *profile)
		if err != nil {
			return err
		}
		if helperOutput {
			return cliConfigError("--network-allowlist configures generated project checks and cannot be combined with helper output", nil)
		}
	}
	if *importSource != "" && *importSource != "make" && *importSource != "github-actions" {
		return cliConfigError("--import must be make or github-actions", nil)
	}
	if importing && (!*detect || helperOutput) {
		return cliConfigError("import selection requires detected setup without helper output", nil)
	}
	if len(runtimePins) > 0 && !importing {
		return cliConfigError("--runtime requires --candidate ID or --preview --import github-actions", nil)
	}
	explicitAction := flagProvided(fs, "write-config") || flagProvided(fs, "run") || *writeMakefile || *writeHelpers || *writeHelper
	if *importSource != "" && *importCandidate == "" && (explicitAction || !*preview && !*jsonOutput) {
		return cliConfigError("--import requires --candidate ID. List commands with readyci setup --preview --import "+*importSource, nil)
	}
	if importing && *runCheck && !*writeConfig {
		return cliConfigError("running an imported candidate requires saving it with --write-config, or use guided setup", nil)
	}
	inspection := *preview || *printConfig || *jsonOutput || scaffold
	if *yes && (explicitAction || inspection) {
		return cliConfigError("--yes runs guided setup; do not combine it with preview, JSON, or explicit write/run options", nil)
	}
	if *preview && (explicitAction || *printConfig || scaffold) {
		return cliConfigError("--preview cannot be combined with writes, execution, or helper output", nil)
	}
	if *runCheck && (*jsonOutput || scaffold || *writeHelper) {
		return cliConfigError("--run cannot be combined with --json or helper output; use readyci check --json for execution", nil)
	}
	options := setupOptions{
		APIURL:           *apiURL,
		APIToken:         *apiToken,
		ProjectID:        *projectID,
		CheckName:        *checkName,
		Profile:          *profile,
		Image:            *image,
		WriteConfig:      *writeConfig,
		WriteMakefile:    *writeMakefile,
		WriteHelpers:     *writeHelpers,
		Detect:           *detect,
		Force:            *force,
		ImportSource:     *importSource,
		ImportCandidate:  *importCandidate,
		NetworkAllowlist: reviewedNetwork,
		RuntimePins:      runtimePins,
	}
	if *printConfig {
		if *runCheck || *writeConfig || helperOutput || *jsonOutput {
			return cliConfigError("--print cannot be combined with execution, writes, helper output, or --json", nil)
		}
		project := resolveSetupProjectID(*projectID, config.ProjectConfig{})
		if err := validateControlFreeValue("project_id", project); err != nil {
			return err
		}
		root, err := setupProposalRoot()
		if err != nil {
			return err
		}
		proposal, err := proposeSetupConfig(root, project, options)
		if err != nil {
			return err
		}
		fmt.Print(proposal.ProposedConfig)
		return nil
	}
	if !flagProvided(fs, "project") {
		options.ProjectID = ""
	}
	if scaffold || *writeHelper {
		return setupHelperOutput(options, *makefile, helperName, *writeHelper, *jsonOutput)
	}
	if !explicitAction && !inspection {
		if !*yes && !term.IsTerminal(int(os.Stdin.Fd())) {
			return cliConfigError("guided setup requires a terminal; use readyci setup --yes for automation or --preview to inspect setup", nil)
		}
		return guidedSetup(options, os.Stdin, os.Stdout, *yes)
	}
	if importing && !explicitAction {
		// An inspection writes nothing, so it shows the candidates and the
		// replacement beside an existing configuration. Saving one still
		// needs --force.
		options.Force = true
	}
	report, err := buildSetupReport(options)
	if err != nil {
		return err
	}
	if *jsonOutput {
		return writeJSONOutput(report)
	}
	printSetupReport(report)
	if *runCheck {
		if err := setupCheck(options, report, true); err != nil {
			return err
		}
		return setupCheck(options, report, false)
	}
	return nil
}

func setupHelperOutput(options setupOptions, makefile bool, helper string, writeHelper, jsonOutput bool) error {
	mode := "--helper"
	if makefile {
		mode = "--makefile"
		if writeHelper {
			return cliConfigError("--makefile cannot be combined with --write-helper", nil)
		}
		if helper != "" {
			return cliConfigError("--makefile cannot be combined with --helper", nil)
		}
	}
	if writeHelper && helper == "" {
		return cliConfigError("--write-helper requires --helper NAME", nil)
	}
	if writeHelper && options.WriteHelpers {
		return cliConfigError("use either --write-helper or --write-helpers, not both", nil)
	}
	if options.WriteConfig {
		return cliConfigError(mode+" cannot be combined with --write-config", nil)
	}
	if options.WriteMakefile {
		return cliConfigError(mode+" cannot be combined with --write-makefile", nil)
	}
	if options.WriteHelpers {
		return cliConfigError(mode+" cannot be combined with --write-helpers", nil)
	}
	if jsonOutput {
		return cliConfigError("--json cannot be combined with "+mode, nil)
	}
	if makefile {
		project := resolveSetupProjectID(options.ProjectID, config.ProjectConfig{})
		if err := validateControlFreeValue("project_id", project); err != nil {
			return err
		}
		fmt.Print(setupMakefileScaffold(options.APIURL, project))
		return nil
	}
	path, content, err := setupHelperScript(helper)
	if err != nil {
		return cliConfigError(err.Error(), err)
	}
	if writeHelper {
		if err := writeSetupHelperScript(path, content, options.Force); err != nil {
			return err
		}
		fmt.Printf("wrote: %s\n", path)
		return nil
	}
	fmt.Print(content)
	return nil
}
