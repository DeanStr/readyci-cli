package main

import (
	"encoding/json"
	"os"
	"path/filepath"
	"reflect"
	"slices"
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

// An undetermined Node scope leaves the other detected checks in the proposal.
// The omitted scope keeps every preview of that proposal under review and is
// recorded in the written configuration.
func TestSetupUndeterminedNodeScopeKeepsDetectedChecksUnderReview(t *testing.T) {
	for name, tc := range map[string]struct{ data, subject string }{
		"unrecognised command":            {`{"scripts":{"test":"tsc && jest"}}`, "package.json scripts.test"},
		"delegation with a smaller suite": {`{"scripts":{"test":"npm run suite","test:unit":"jest"}}`, "package.json scripts.test"},
		"managed by hooks":                {`{"scripts":{"pretest":"node --test","test":"echo TODO","check":"jest"}}`, "package.json scripts.test"},
		"unreadable manifest":             {"{", "root package.json"},
		"too large":                       {strings.Repeat(" ", setupRuntimeDeclarationLimit) + "{}", "root package.json"},
	} {
		t.Run(name, func(t *testing.T) {
			options, runs := newGuidedSetupReviewFixture(t)
			ready, err := buildSetupReport(options)
			if err != nil || ready.Check != "go" || ready.Environment.Status != "ready" {
				t.Fatalf("fixture without package.json: check=%q environment=%+v err=%v", ready.Check, ready.Environment, err)
			}
			writeFileForRepoMapTest(t, "package.json", tc.data)
			for _, write := range []bool{false, true} {
				options.WriteConfig = write
				report, err := buildSetupReport(options)
				if err != nil {
					t.Fatal(err)
				}
				if report.SelectionStatus != "selected" || report.Check != "go" || !reflect.DeepEqual(report.Checks, []string{"go"}) {
					t.Fatalf("selection=%q check=%q checks=%v", report.SelectionStatus, report.Check, report.Checks)
				}
				environment := report.Environment
				if environment.Status != "review_required" || len(environment.Unresolved) != 1 || environment.Unresolved[0].Kind != setupUnresolvedTestScopeUndetermined ||
					!strings.Contains(environment.Unresolved[0].Detail, tc.subject) {
					t.Fatalf("environment = %+v", environment)
				}
			}
			saved, err := os.ReadFile(".readyci.yml")
			if err != nil || !strings.Contains(string(saved), "Scope review: ") || !strings.Contains(string(saved), tc.subject) || runs.Load() != 0 {
				t.Fatalf("written configuration lost the omitted scope or a run was created: %v\n%s", err, saved)
			}
			// Saving the proposal unchanged does not cover the Node tests, so
			// a later preview still says so.
			options.WriteConfig = false
			later, err := buildSetupReport(options)
			if err != nil || later.ProposedConfig != "" || later.Check != "go" || later.Environment.Status != "review_required" || len(later.Environment.Unresolved) != 1 ||
				later.Environment.Unresolved[0].Kind != setupUnresolvedTestScopeUndetermined || !strings.Contains(later.Environment.Unresolved[0].Detail, tc.subject) {
				t.Fatalf("saved unchanged proposal: %v %+v", err, later.Environment)
			}
			// The owner answers it by changing the checks.
			scopeItem := func(item setupUnresolvedItem) bool { return item.Kind == setupUnresolvedTestScopeUndetermined }
			for edit, config := range map[string]string{
				"command edited": strings.Replace(string(saved), `command: "go test ./..."`, `command: "go test ./... && npx jest"`, 1),
				"check added":    strings.Replace(string(saved), "\nchecks:\n", "\nchecks:\n  node:\n    command: \"npx jest\"\n", 1),
				"check renamed":  strings.Replace(strings.ReplaceAll(string(saved), `- "go"`, `- "unit"`), "\n  go:\n", "\n  unit:\n", 1),
			} {
				if config == string(saved) {
					t.Fatalf("%s: the fixture edit did not apply:\n%s", edit, saved)
				}
				writeFileForRepoMapTest(t, ".readyci.yml", config)
				edited, err := buildSetupReport(options)
				if err != nil || slices.ContainsFunc(edited.Environment.Unresolved, scopeItem) {
					t.Fatalf("%s: %v %+v\n%s", edit, err, edited.Environment, config)
				}
			}
			// So does a script setup recognises.
			writeFileForRepoMapTest(t, ".readyci.yml", string(saved))
			writeFileForRepoMapTest(t, "package.json", `{"scripts":{"test":"node --test"}}`)
			if resolved, err := buildSetupReport(options); err != nil || slices.ContainsFunc(resolved.Environment.Unresolved, scopeItem) {
				t.Fatalf("recognised script: %v %+v", err, resolved.Environment)
			}
		})
	}
}
