package main

import (
	"fmt"
	"maps"
	"slices"
	"strings"

	"github.com/DeanStr/readyci-cli/pkg/preflightapi"
	"github.com/DeanStr/readyci-cli/pkg/verificationplan"
)

// Match the constraints used by the sealed consumer, even when preparation
// has no configured cache path. Only change the preview's copy of the plan.
func bindPreviewRuntimes(plan *checkRunPlan, warm []affectedCheckPlan) error {
	for _, dep := range warm {
		if containsString(dep.Plan.DependencyWarmTargets, plan.Name) {
			bound, err := verificationplan.BindConsumerRuntimes(plan.Name, plan.Options.RuntimeRequirements, dep.Plan.Options.CacheRuntimeRequirements)
			if err != nil {
				return err
			}
			plan.Options.RuntimeRequirements = bound
		}
	}
	return nil
}

func runtimeDownloadWarnings(plans []checkRunPlan, warm []affectedCheckPlan) ([]string, error) {
	var warnings []string
	for _, plan := range plans {
		if err := bindPreviewRuntimes(&plan, warm); err != nil {
			return nil, cliConfigError(err.Error(), err)
		}
		warnings = appendRuntimeDownloadWarning(warnings, plan)
	}
	for _, dep := range warm {
		warnings = appendRuntimeDownloadWarning(warnings, dep.Plan)
	}
	return warnings, nil
}

func blockedArchiveHosts(plan checkRunPlan) map[string]string {
	return preflightapi.BlockedRuntimeArchiveHosts(preflightapi.RunSpec{
		RuntimeRequirements: plan.Options.RuntimeRequirements,
		NetworkMode:         plan.Options.NetworkMode,
		NetworkAllowlist:    plan.Options.NetworkAllowlist,
	})
}

func blocksArchiveHost(plan checkRunPlan, host string) bool {
	for _, blocked := range blockedArchiveHosts(plan) {
		if host == blocked {
			return true
		}
	}
	return false
}

func runtimeNetworkFields(plan checkRunPlan) string {
	if plan.UsesWarmNetwork {
		return "network.warm_allowlist (network.warm_mode: allowlist)"
	}
	prefix := "checks." + plan.Name + ".network_"
	return prefix + "allowlist (" + prefix + "mode: allowlist)"
}

// Keep the worker's reasons intact. A failed consumer probe stops setup before
// it probes the installer, so flag a shared blocked host conditionally.
func runtimeNetworkHint(plan checkRunPlan, reasons []string, dependencies []affectedCheckPlan) string {
	for _, reason := range reasons {
		_, tail, found := strings.Cut(reason, preflightapi.RuntimeDownloadDenial)
		if !found {
			continue
		}
		host, _, _ := strings.Cut(tail, ";")
		if !blocksArchiveHost(plan, host) {
			continue
		}
		hint := fmt.Sprintf("For check %q, add %s to %s.", plan.Name, host, runtimeNetworkFields(plan))
		for _, dep := range dependencies {
			if blocksArchiveHost(dep.Plan, host) {
				hint += fmt.Sprintf(" If %q also needs this download, add %s to %s.", dep.Plan.Name, host, runtimeNetworkFields(dep.Plan))
				break
			}
		}
		return hint
	}
	return ""
}

func appendRuntimeDownloadWarning(warnings []string, plan checkRunPlan) []string {
	blocked := blockedArchiveHosts(plan)
	if len(blocked) == 0 {
		return warnings
	}
	var downloads []string
	for _, name := range slices.Sorted(maps.Keys(blocked)) {
		downloads = append(downloads, name+" ("+blocked[name]+")")
	}
	return append(warnings, fmt.Sprintf("Check %q (network_mode=%s) blocks runtime downloads for %s. If the worker needs a download, add its host to %s. Confirm with setup --preview first.", plan.Name, plan.Options.NetworkMode, strings.Join(downloads, ", "), runtimeNetworkFields(plan)))
}
