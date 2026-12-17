package main

import (
	"github.com/DeanStr/readyci-cli/pkg/config"
)

func executeResolvedCheck(name string, cfg config.ProjectConfig, configPath string, resolveOptions checkResolveOptions, executionOptions checkExecutionOptions) error {
	plan, err := resolveCheckRunPlan(name, cfg, resolveOptions)
	if err != nil {
		return err
	}
	return executeCheckPlan(plan, cfg, configPath, executionOptions)
}

func executeCheckPlan(plan checkRunPlan, cfg config.ProjectConfig, configPath string, executionOptions checkExecutionOptions) error {
	var warm []affectedCheckPlan
	if !executionOptions.DryRun || executionOptions.SelectionMode != "warm" {
		var err error
		warm, err = dependencyWarmPlansForAffected(".", []affectedCheckPlan{{Plan: plan}}, cfg, checkResolveOptions{APIURL: plan.Options.APIURL, ProjectID: plan.Options.ProjectID, Changes: plan.Options.ChangeMode, SkipWarm: plan.SkipWarm})
		if err != nil {
			return err
		}
	}
	warmChecks := checkRunPlansFromAffected(warm)
	if executionOptions.DryRun {
		ctx, stop := signalContext()
		defer stop()
		token, tokenErr := effectiveAPIToken(executionOptions.APIURL, executionOptions.APIToken)
		diagnosticPlan := applyProjectHomeRegionForDiagnosticsBestEffort(ctx, plan, executionOptions.APIURL, token)
		// Setup consent covers the whole upload. A check diagnostic
		// describes only the selected check's source view.
		var upload []checkRunPlan
		if executionOptions.Preview != nil && len(warmChecks) > 0 {
			upload = append(warmChecks, plan)
		}
		report, err := buildCheckDryRunReport(ctx, ".", cfg, configPath, diagnosticPlan, upload...)
		if err != nil {
			return err
		}
		report.PlannedDependencyChecks = make([]string, len(warmChecks))
		for i, installer := range warmChecks {
			report.PlannedDependencyChecks[i] = installer.Name
		}
		report.Warnings = append(report.Warnings, executionOptions.Warnings...)
		if executionOptions.SelectionMode != "warm" {
			report.Warnings = append(report.Warnings, dependencyWarmNotes(warm, plan.SkipWarm)...)
		}
		// Guided setup already reports the worker capability preflight.
		if executionOptions.Preview == nil {
			warnings, err := runtimeDownloadWarnings([]checkRunPlan{plan}, warm)
			if err != nil {
				return err
			}
			report.Warnings = append(report.Warnings, warnings...)
		}
		if tokenErr != nil {
			report.Warnings = append(report.Warnings, "token-based diagnostics skipped: "+tokenErr.Error())
		}
		if executionOptions.Why {
			report.Plan = ptrVerificationPlan(buildCheckVerificationPlan(cfg, configPath, diagnosticPlan, verificationPlanOptions{
				Mode:           defaultString(executionOptions.SelectionMode, "check"),
				Inferred:       executionOptions.Inferred,
				Signals:        executionOptions.Signals,
				Warnings:       executionOptions.Warnings,
				SelectedReason: executionOptions.SelectedReason,
			}))
		}
		if executionOptions.Preview != nil {
			executionOptions.Preview(report)
			return nil
		}
		if executionOptions.JSONOutput {
			return writeJSONOutput(report)
		}
		if executionOptions.SummaryOutput {
			printCheckDryRunSummary(report)
			return nil
		}
		printCheckDryRunReport(report)
		return nil
	}
	verification := buildCheckVerificationPlan(cfg, configPath, plan, verificationPlanOptions{
		Mode:           defaultString(executionOptions.SelectionMode, "check"),
		Inferred:       executionOptions.Inferred,
		Signals:        executionOptions.Signals,
		Warnings:       executionOptions.Warnings,
		SelectedReason: executionOptions.SelectedReason,
	})
	if executionOptions.Why && !executionOptions.JSONOutput {
		printVerificationPlan(verification)
	}
	token, err := effectiveAPIToken(executionOptions.APIURL, executionOptions.APIToken)
	if err != nil {
		return err
	}
	plan.Options.APIToken = token
	if executionOptions.Watch {
		return watchCheck(plan, warmChecks, token, executionOptions.WatchInterval)
	}
	return executeSessionPlans([]checkRunPlan{plan}, warmChecks, token, executionOptions.JSONOutput, verification)
}

func ptrVerificationPlan(plan verificationPlan) *verificationPlan {
	return &plan
}
