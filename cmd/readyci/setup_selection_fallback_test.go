package main

import (
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"github.com/DeanStr/readyci-cli/pkg/config"
)

// Ordinary repository shapes must keep a first-run check. Upstream jobs that
// setup cannot import are reported, never claimed as covered.
func TestSetupSelectionKeepsFirstRunCheckForCommonWorkflowShapes(t *testing.T) {
	for _, workflow := range []string{
		"jobs: [malformed",
		"jobs:\n  test:\n    runs-on: ubuntu-latest\n    steps:\n      - run: go test -race ./...\n",
		"jobs:\n  test:\n    runs-on: ubuntu-latest\n    strategy:\n      matrix:\n        go: ['1.24','1.25']\n    steps:\n      - run: go test -race ./...\n",
	} {
		repo := setupSelectionTestRepo(t, map[string]string{".github/workflows/ci.yml": workflow})
		report, err := proposeSetupConfig(repo, "fixture", setupOptions{Detect: true, Profile: "remote-ci"})
		if err != nil || len(report.ImportCandidates) != 0 || report.ImportScope != nil {
			t.Fatalf("%+v %v", report, err)
		}
		template := report.ProposedConfig
		cfg, err := config.ParseProjectConfig([]byte(template), "generated")
		if err != nil || len(cfg.Checks) != 1 || cfg.Checks["go"].Command != "go test ./..." || strings.Contains(template, "-race") || !strings.Contains(template, setupLocalScope) {
			t.Fatalf("template=%s err=%v", template, err)
		}
		inferred, warnings, err := inferredProjectTemplateWithError(repo, "fixture")
		if err != nil || inferred != template || !reflect.DeepEqual(warnings, []string{setupLocalScope}) {
			t.Fatalf("inferred=%s warnings=%v err=%v", inferred, warnings, err)
		}
	}
}

func TestSetupSelectionWithoutLanguageDefaultStillRequiresConfiguration(t *testing.T) {
	repo := t.TempDir()
	writeFileForRepoMapTest(t, filepath.Join(repo, ".github/workflows/ci.yml"), "jobs:\n  test:\n    runs-on: ubuntu-latest\n    strategy:\n      matrix:\n        go: ['1.24', '1.25']\n    steps:\n      - run: go test ./...\n")
	template, err := setupDetectedTemplate(repo, "fixture", setupOptions{Profile: "remote-ci"})
	if err == nil || template != "" || !strings.Contains(err.Error(), "configuration required") || !strings.Contains(err.Error(), "--import github-actions") {
		t.Fatalf("matrix without language default was guessed: %q %v", template, err)
	}
}

func TestSetupWorkflowOnlyStopsBeforeLoginOrWrites(t *testing.T) {
	chdirCLITestRepo(t, "workflow-only")
	t.Setenv("READYCI_CONFIG_DIR", t.TempDir())
	t.Setenv("READYCI_API_TOKEN", "")
	writeFileForRepoMapTest(t, ".github/workflows/ci.yml", "jobs:\n  test:\n    runs-on: ubuntu-latest\n    steps:\n      - run: go test ./...\n")
	options := setupOptions{Detect: true, Profile: "remote-ci", ProjectID: "fixture"}
	var output strings.Builder
	if err := guidedSetup(options, strings.NewReader(""), &output, false); err == nil || !strings.Contains(err.Error(), "Write .readyci.yml") || output.Len() != 0 {
		t.Fatalf("output=%q err=%v", output.String(), err)
	}
	if _, err := os.Stat(".readyci.yml"); !os.IsNotExist(err) {
		t.Fatalf("unexpected write: %v", err)
	}
	report, err := buildSetupReport(options)
	if err != nil || report.SelectionStatus != "configuration_required" || len(report.ImportCandidates) != 0 || report.Check != "" {
		t.Fatalf("missing root command: %+v %v", report, err)
	}
	options.ImportSource = "github-actions"
	inventory, err := buildSetupReport(options)
	if err != nil || len(inventory.ImportCandidates) != 1 || inventory.ProposedConfig != "" {
		t.Fatalf("explicit inventory: %+v %v", inventory, err)
	}
}
