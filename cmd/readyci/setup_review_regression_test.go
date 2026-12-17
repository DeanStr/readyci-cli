package main

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/DeanStr/readyci-cli/pkg/config"
	"github.com/DeanStr/readyci-cli/pkg/preflightapi"
)

func TestSetupWorkflowInventoryDoesNotPredictTestExecution(t *testing.T) {
	for _, body := range []string{"echo TODO", "vitest run", "npm --workspace $TARGET test"} {
		root := t.TempDir()
		writeFileForRepoMapTest(t, filepath.Join(root, "package.json"), `{"scripts":{"test":"`+body+`"}}`)
		writeFileForRepoMapTest(t, filepath.Join(root, ".github/workflows/ci.yml"), "jobs:\n  tests:\n    runs-on: ubuntu-latest\n    steps:\n      - run: npm test\n")
		candidates := setupImportCandidates(root, "github-actions")
		data, err := json.Marshal(candidates)
		if err != nil || len(candidates) != 1 || strings.Contains(string(data), "test_entrypoint") || !strings.Contains(candidates[0].Command, "npm test") {
			t.Fatalf("unexpected workflow inventory for %q: %s (%v)", body, data, err)
		}
	}
}

func TestSetupWorkflowRuntimeOverridesVersionDefaultsButPreservesEngines(t *testing.T) {
	for _, engine := range []string{">=22", ">=26"} {
		t.Run(engine, func(t *testing.T) {
			root := t.TempDir()
			writeFileForRepoMapTest(t, filepath.Join(root, "package.json"), `{"scripts":{"test":"node --test"},"engines":{"node":"`+engine+`"}}`)
			writeFileForRepoMapTest(t, filepath.Join(root, ".nvmrc"), "22.0.0\n")
			writeFileForRepoMapTest(t, filepath.Join(root, ".github/workflows/ci.yml"), "jobs:\n  tests:\n    runs-on: ubuntu-latest\n    steps:\n      - uses: actions/setup-node@v4\n        with:\n          node-version: '24.15.0'\n      - run: npm test\n")
			template, err := explicitTestTemplate(root, "github-actions:.github/workflows/ci.yml:tests")
			if err != nil {
				t.Fatal(err)
			}
			if engine == ">=26" {
				// The workflow's explicit selection is kept; the conflicting
				// compatibility declaration is disclosed rather than sealed.
				cfg, err := config.ParseProjectConfig([]byte(template), "proposal")
				if err != nil || cfg.Checks["tests"].RuntimeRequirements["node"] != "24.15.0" || !strings.Contains(template, `package.json (engines.node) \">=26\" is not emitted as a node runtime requirement (it conflicts`) {
					t.Fatalf("conflicting compatibility declaration was sealed or hidden: %v\n%s", err, template)
				}
				return
			}
			cfg, err := config.ParseProjectConfig([]byte(template), "proposal")
			if err != nil || !preflightapi.RuntimeVersionSatisfies("24.15.0", cfg.Checks["tests"].RuntimeRequirements["node"]) {
				t.Fatalf("explicit workflow runtime was lost: %v %v", cfg, err)
			}
		})
	}
}

func TestSetupRuntimeSelectionPreservesCompatibilityAndIntegrityDeclarations(t *testing.T) {
	root := t.TempDir()
	writeFileForRepoMapTest(t, filepath.Join(root, "go.mod"), "module example.test/runtime\ngo 1.25.0\ntoolchain go1.26.0\n")
	writeFileForRepoMapTest(t, filepath.Join(root, ".go-version"), "1.24.0\n")
	selected := map[string]string{"go": "1.25.13"}
	requirements, notes := setupDeclaredRuntimeNotesForSelection(root, []string{"go test ./..."}, selected)
	if len(notes) != 0 || !preflightapi.RuntimeVersionSatisfies("1.25.13", requirements["go"]) || preflightapi.RuntimeVersionSatisfies("1.24.0", requirements["go"]) {
		t.Fatalf("explicit Go selection lost language minimum or retained a default: %v %v", requirements, notes)
	}
	if _, notes := setupDeclaredRuntimeNotesForSelection(root, []string{"go test ./..."}, map[string]string{"go": "installed"}); len(notes) == 0 {
		t.Fatal("installed-only selection discarded contradictory repository defaults")
	}
	writeFileForRepoMapTest(t, filepath.Join(root, "package.json"), `{"packageManager":"pnpm@11.15.1+sha512.invalid"}`)
	if _, notes := setupDeclaredRuntimeNotesForSelection(root, []string{"pnpm test"}, map[string]string{"node": "24", "pnpm": "11.15.1"}); len(notes) == 0 {
		t.Fatal("explicit selection discarded package-manager integrity metadata")
	}
}

func TestSetupAutomaticPreviewResolvesProposalAndCapability(t *testing.T) {
	options, runs := newGuidedSetupReviewFixture(t)
	writeFileForRepoMapTest(t, "go.mod", "module example.test/preview\n\ngo 1.25.0\n")
	report, err := buildSetupReport(options)
	if err != nil {
		t.Fatal(err)
	}
	if report.ConfigStatus != "missing" || report.ProposedConfig == "" || len(report.Checks) == 0 || report.Environment.WorkerCapability == nil {
		t.Fatalf("automatic preview omitted its proposal or capability: %+v", report)
	}
	if report.Environment.NetworkMode == "" || report.Environment.RuntimeRequirements["go"] == "" {
		t.Fatalf("automatic preview omitted effective execution requirements: %+v", report.Environment)
	}
	if _, err := os.Stat(".readyci.yml"); !os.IsNotExist(err) || runs.Load() != 0 {
		t.Fatal("preview wrote a configuration or started execution")
	}
}

func TestSetupAmbiguousRootDoesNotOfferOrWritePartialCheck(t *testing.T) {
	for name, data := range map[string]string{
		"delegation with a smaller suite": `{"scripts":{"test":"npm run suite","test:unit":"jest"}}`,
		"managed by hooks":                `{"scripts":{"pretest":"node --test","test":"echo TODO","check":"jest"}}`,
		"unreadable manifest":             "{",
		"too large":                       strings.Repeat(" ", setupRuntimeDeclarationLimit) + "{}",
	} {
		t.Run(name, func(t *testing.T) {
			options, runs := newGuidedSetupReviewFixture(t) // A Go check could otherwise be selected.
			writeFileForRepoMapTest(t, "package.json", data)
			report, err := buildSetupReport(options)
			if err != nil || report.SelectionStatus != "configuration_required" || !strings.Contains(report.SelectionReason, ".readyci.yml") ||
				report.Check != "" || report.ProposedConfig != "" || len(report.Checks) != 0 {
				t.Fatalf("unexpected preview status=%s check=%q reason=%q err=%v", report.SelectionStatus, report.Check, report.SelectionReason, err)
			}
			options.WriteConfig = true
			if _, err := buildSetupReport(options); err == nil {
				t.Fatal("accepted a partial check")
			}
			if _, err := os.Lstat(".readyci.yml"); !os.IsNotExist(err) || runs.Load() != 0 {
				t.Fatal("ambiguous detection wrote configuration or created a run")
			}
		})
	}
}
