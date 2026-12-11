package main

import (
	"flag"
	"os"
	"reflect"
	"strconv"
	"strings"

	"github.com/DeanStr/readyci-cli/internal/api"
	"github.com/DeanStr/readyci-cli/pkg/config"
	"github.com/DeanStr/readyci-cli/pkg/preflightapi"
)

// Rerun a single accepted check or literal in the current checkout. The server
// identifies the authored input. The normal session path plans and submits it.
func runsRerunCommand(args []string) error {
	fs := flag.NewFlagSet("runs rerun", flag.ContinueOnError)
	fs.SetOutput(os.Stderr)
	apiURL, apiToken := apiFlags(fs)
	jsonOutput := fs.Bool("json", false, "print machine-readable execution results")
	if err := fs.Parse(args); err != nil {
		return cliConfigError(err.Error(), err)
	}
	if fs.NArg() != 1 {
		return cliConfigError("usage: readyci runs rerun [--api-url URL] [--json] RUN_ID", nil)
	}
	token, err := executionAPIToken(*apiURL, *apiToken)
	if err != nil {
		return err
	}
	client := api.NewClient(*apiURL, api.WithToken(token))
	ctx, stop := signalContext()
	defer stop()
	id := fs.Arg(0)
	detail, err := client.GetRun(ctx, id)
	if err != nil {
		return err
	}
	if detail.Spec.RunID != id || strings.TrimSpace(detail.Spec.ProjectID) == "" {
		return cliConfigError("the stored run does not identify the requested run and project", nil)
	}
	optIn := detail.Spec.SecretsRequested != nil && *detail.Spec.SecretsRequested
	if detail.RerunSource == preflightapi.RunRerunConfiguredCheck {
		options := detail.ConfiguredCheckOptions
		if detail.ConfiguredCheck == "" || options == nil {
			return cliConfigError("the stored run is missing its configured check or replay options", nil)
		}
		checkArgs := []string{"--api-url", *apiURL, "--token", token, "--project", detail.Spec.ProjectID}
		if options.SkipWarm {
			checkArgs = append(checkArgs, "--skip-warm")
		}
		if options.ChangeMode != "" {
			checkArgs = append(checkArgs, "--changes", options.ChangeMode)
		}
		if options.RetryCount != nil {
			checkArgs = append(checkArgs, "--retry", strconv.Itoa(*options.RetryCount))
		}
		if optIn {
			checkArgs = append(checkArgs, "--request-secrets")
		}
		if *jsonOutput {
			checkArgs = append(checkArgs, "--json")
		}
		return checkCommand(append(checkArgs, "--", detail.ConfiguredCheck))
	}
	var command string
	switch detail.RerunSource {
	case preflightapi.RunRerunSubmittedCommand:
		command = detail.SubmittedCommand
	case preflightapi.RunRerunSpecCommand:
		command = detail.Spec.Command
	default:
		if detail.RerunSource == "" && detail.Spec.RunGroupKind == "verification_session" && detail.Spec.RunGroupID != "" {
			return cliConfigError("this attempt has no per-run checkout replay; inspect its session for replay options: "+verificationSessionRecoveryCommand(*apiURL, "get", detail.Spec.RunGroupID), nil)
		}
		return cliConfigError("the server has no reproducible checkout input for this run", nil)
	}
	recorded := detail.LiteralRunOptions
	if strings.TrimSpace(command) == "" || recorded == nil || recorded.Runtime == nil {
		return cliConfigError("the stored run is missing its literal command or runtime intent", nil)
	}
	cfg, _, err := config.LoadProjectConfig(".")
	if err != nil {
		return err
	}
	opts := checkResolveOptions{APIURL: *apiURL, ProjectID: detail.Spec.ProjectID, RequestSecrets: optIn,
		Changes: recorded.ChangeMode, CachePaths: recorded.CachePaths, KeepFailed: recorded.KeepFailed}
	if recorded.RetryCount != nil {
		opts.RetryCount, opts.RetryProvided = *recorded.RetryCount, true
	}
	runtime := *recorded.Runtime
	if detail.RerunSource == preflightapi.RunRerunSpecCommand && !reflect.DeepEqual(recorded.Runtime, detail.Spec.StandaloneRuntimeOptions()) {
		return cliConfigError("the standalone execution settings must match the stored run", nil)
	}
	plan, err := resolveLiteralRunPlan(cfg, command, opts, runtime)
	if err != nil {
		return err
	}
	plan.Options.APIToken = token
	return executeSessionPlans([]checkRunPlan{plan}, nil, token, *jsonOutput)
}
