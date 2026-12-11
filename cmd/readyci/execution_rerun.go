package main

import (
	"context"

	"github.com/DeanStr/readyci-cli/internal/syncbundlebuild"
	"github.com/DeanStr/readyci-cli/pkg/config"
	"github.com/DeanStr/readyci-cli/pkg/preflightapi"
	"github.com/DeanStr/readyci-cli/pkg/syncbundle"
)

func prepareExecutionRerun(previous preflightapi.VerificationSession, apiURL string) (preparedVerificationSession, error) {
	var loaded loadedReadyCIConfig
	var err error
	if previous.Recipe.Command != "" {
		// Literal commands use the same optional configuration as readyci run.
		// Inferring a check template here would change source and runtime defaults.
		loaded.Config, loaded.Path, err = config.LoadProjectConfig(".")
	} else {
		loaded, err = loadProjectConfigOrInfer(".")
	}
	if err != nil {
		return preparedVerificationSession{}, err
	}
	cfg := loaded.Config
	resolve := checkResolveOptions{SkipWarm: previous.Recipe.SkipWarm, RequestSecrets: previous.Recipe.RequestSecrets, APIURL: apiURL, ProjectID: previous.ProjectID, Changes: previous.Recipe.ChangeMode, RetryCount: previous.Recipe.RetryCount, RetryProvided: previous.Recipe.RetryProvided}
	if len(previous.Recipe.WarmChecks) > 0 {
		return prepareWarmChecks(context.Background(), previous.Recipe.WarmChecks, cfg, loaded.Path, resolve, previous.Recipe.SkipConfirm)
	}

	var selected []affectedCheckPlan
	if previous.Recipe.Command != "" {
		options, err := previous.LiteralCheckoutRerunOptions()
		if err != nil {
			return preparedVerificationSession{}, cliConfigError(err.Error(), err)
		}
		resolve.CachePaths = options.CachePaths
		resolve.KeepFailed = options.KeepFailed
		plan, err := resolveLiteralRunPlan(cfg, previous.Recipe.Command, resolve, *options.Runtime)
		if err != nil {
			return preparedVerificationSession{}, err
		}
		selected = []affectedCheckPlan{{Plan: plan}}
	} else if previous.Recipe.Check == "" {
		if !shouldUseAffectedRules(cfg, "") {
			return preparedVerificationSession{}, cliConfigError("cannot rerun affected selection without affected rules; restore the rules or run readyci check NAME explicitly", nil)
		}
		selected, _, _, err = buildAgentAffectedRulePlans(context.Background(), ".", cfg, loaded.Path, resolve)
	} else {
		var plan checkRunPlan
		plan, err = resolveCheckRunPlan(previous.Recipe.Check, cfg, resolve)
		selected = []affectedCheckPlan{{Plan: plan}}
	}
	if err != nil {
		return preparedVerificationSession{}, err
	}
	if len(selected) == 0 {
		return preparedVerificationSession{}, cliConfigError("no affected checks selected; use readyci check to inspect the current selection", nil)
	}
	var warm []affectedCheckPlan
	if previous.Recipe.Command == "" {
		warm, err = dependencyWarmPlansForAffected(".", selected, cfg, resolve)
		if err != nil {
			return preparedVerificationSession{}, err
		}
	}
	all := append(append([]affectedCheckPlan{}, warm...), selected...)
	first := selected[0].Plan.Options
	var executions []checkRunPlan
	for _, item := range all {
		executions = append(executions, item.Plan)
	}
	build, err := executionSessionBuildOptions(executions, syncbundlebuild.BuildOptions{ChangeMode: first.ChangeMode, ExcludePatterns: first.SyncExclude, ReviewedFixtures: append([]syncbundle.ReviewedFixture(nil), first.SyncReviewedFixtures...), IncludeUntracked: first.IncludeUntracked})
	if err != nil {
		return preparedVerificationSession{}, err
	}
	prepared := preparedVerificationSession{ProjectID: previous.ProjectID, BuildOptions: build, CoverageMode: "check"}
	for i := range executions {
		if i < len(warm) {
			executions[i].Options.SecretsRequested = boolPtr(false)
		} else {
			executions[i].Options.SecretsRequested = boolPtr(previous.Recipe.RequestSecrets)
		}
	}
	prepared.WarmPlans = executions[:len(warm)]
	prepared.Plans = executions[len(warm):]
	return prepared, nil
}
