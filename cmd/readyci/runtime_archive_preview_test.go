package main

import (
	"encoding/json"
	"slices"
	"strings"
	"testing"

	"github.com/DeanStr/readyci-cli/pkg/preflightapi"
)

func TestRuntimeDownloadPreviewSeparatesPreparationFromConsumer(t *testing.T) {
	options, runs := newGuidedSetupReviewFixture(t)
	t.Setenv("READYCI_API_TOKEN", "")
	t.Setenv("READYCI_API_URL", options.APIURL)
	writeFileForRepoMapTest(t, ".readyci.yml", `project_id: consent
network: {mode: none, warm_mode: allowlist, warm_allowlist: [registry.npmjs.org]}
checks:
  dependencies:
    runtime_requirements: {node: "24", pnpm: "12.3.4"}
    command: pnpm install --frozen-lockfile
  test:
    runtime_requirements: {node: "24", pnpm: "12.3.4"}
    command: pnpm test
affected:
  rules:
    - paths: ["**"]
      checks: [test]
`)
	runGitForCLITest(t, "add", ".readyci.yml")
	runGitForCLITest(t, "commit", "-m", "add checks")
	writeFileForRepoMapTest(t, "go.mod", "module example.test/changed\n")
	assertWarnings := func(warnings []string, warm bool) {
		t.Helper()
		text := strings.Join(warnings, "\n")
		if !strings.Contains(text, `Check "test" (network_mode=none) blocks runtime downloads for node (nodejs.org), pnpm (registry.npmjs.org)`) ||
			strings.Contains(text, `Check "dependencies" (network_mode=allowlist) blocks runtime downloads for node (nodejs.org).`) != warm ||
			!strings.Contains(text, "checks.test.network_mode: allowlist") ||
			!strings.Contains(text, "checks.test.network_allowlist") ||
			strings.Contains(text, "checks.dependencies.network_allowlist") ||
			strings.Contains(text, "network.warm_allowlist") != warm ||
			strings.Count(text, "pnpm (registry.npmjs.org)") != 1 {
			t.Errorf("unexpected warnings: %v", warnings)
		}
	}
	for _, name := range []string{"test", ""} {
		report, err := buildAgentPlanReport(options.APIURL, "", name, "", "", "", false)
		if err != nil || report.Status != "ready" {
			t.Fatalf("plan %q: %v, %v", name, report.Status, err)
		}
		var messages []string
		for _, w := range report.Warnings {
			if w.Section == "runtime" {
				messages = append(messages, w.Message)
			}
		}
		assertWarnings(messages, true)
	}
	for _, args := range [][]string{
		{"check", "--dry-run", "--json", "test"},
		{"affected", "--dry-run", "--json"},
		{"check", "--dry-run", "--skip-warm", "--json", "test"},
	} {
		output, err := captureStdoutForCLITest(t, func() error { return run(args) })
		var report struct {
			Warnings []string `json:"warnings"`
		}
		if err != nil || json.Unmarshal([]byte(output), &report) != nil {
			t.Fatalf("%v: %v %s", args, err, output)
		}
		assertWarnings(report.Warnings, !slices.Contains(args, "--skip-warm"))
	}
	report, err := buildSetupReport(options)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(strings.Join(report.Environment.Warnings, " "), "blocks runtime downloads") {
		t.Error("local warning duplicated worker capability evidence")
	}
	options.APIToken = ""
	report, err = buildSetupReport(options)
	if err != nil {
		t.Fatal(err)
	}
	assertWarnings(report.Environment.Warnings, true)
	if runs.Load() != 0 {
		t.Fatal("preview submitted a run")
	}
}

func TestDownloadPreviewUsesBoundConsumerRequirements(t *testing.T) {
	plan := checkRunPlan{Name: "test"}
	plan.Options.NetworkMode = "none"
	plan.Options.RuntimeRequirements = map[string]string{"go": ">=1.23"}
	dep := checkRunPlan{Name: "dependencies", DependencyWarmTargets: []string{"test"}}
	dep.Options.NetworkMode = "default"
	dep.Options.CacheRuntimeRequirements = map[string]string{"go": "99.0.0"}
	warnings, err := runtimeDownloadWarnings([]checkRunPlan{plan}, []affectedCheckPlan{{Plan: dep}})
	if err != nil || len(warnings) != 0 {
		t.Fatalf("no matching archive after preparation: %v, %v", warnings, err)
	}
}

func TestRuntimeNetworkHintRequiresMatchingBlockedOrigin(t *testing.T) {
	plan := checkRunPlan{Name: "test"}
	plan.Options.NetworkMode = "none"
	plan.Options.RuntimeRequirements = map[string]string{"go": "1.26"}
	for _, reason := range []string{"runtime go requires installed", "approved SDK preparation needs existing network policy to allow dl.google.com.example.org"} {
		if hint := runtimeNetworkHint(plan, []string{reason}, nil); hint != "" {
			t.Errorf("unexpected access recommendation %q", hint)
		}
	}
}

func TestGoSDKSetupSources(t *testing.T) {
	archive := preflightapi.GoRuntimeCatalog()[0]
	disk := archive
	disk.DiskSHA256 = preflightapi.GoSDKDisks()[0].SHA256
	report := setupEnvironmentReport{RuntimePreparation: []preflightapi.RuntimeArchive{archive, disk}}
	sources := report.runtimeArchives()
	if len(sources) != 2 || !strings.Contains(setupRuntimeSource(sources[0]), "approved archive "+archive.SHA256) ||
		setupRuntimeSource(sources[1]) != "Go "+disk.Version+" from read-only worker disk "+disk.DiskSHA256 {
		t.Fatalf("setup lost the distinction between disk and download: %+v", sources)
	}
}
