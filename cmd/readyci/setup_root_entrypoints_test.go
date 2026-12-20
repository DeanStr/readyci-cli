package main

import (
	"path/filepath"
	"strings"
	"testing"

	"github.com/DeanStr/readyci-cli/pkg/config"
)

// Plain setup inspects root entrypoints only. A workflow job is imported only
// when it is named with --candidate, however well it appears to fit.
func TestPlainSetupNeverImportsAWorkflowJob(t *testing.T) {
	const matrix = "on: [push, pull_request]\njobs:\n  test:\n    runs-on: ubuntu-latest\n    strategy:\n      matrix:\n        java: [17, 21]\n    steps:\n      - uses: actions/checkout@v4\n      - uses: actions/setup-java@v4\n        with:\n          java-version: ${{ matrix.java }}\n          distribution: temurin\n      - run: ./gradlew check\n"
	const python = "on: [push, pull_request]\njobs:\n  tests:\n    runs-on: ubuntu-latest\n    strategy:\n      matrix:\n        python: ['3.13', '3.12']\n    steps:\n      - uses: actions/checkout@v4\n      - uses: actions/setup-python@v5\n        with:\n          python-version: ${{ matrix.python }}\n      - run: tox run\n"
	const node = "on: push\njobs:\n  tests:\n    runs-on: ubuntu-latest\n    steps:\n      - run: pnpm install\n      - run: pnpm run lint\n      - run: pnpm run typecheck\n      - run: pnpm run test\n"
	options := setupOptions{Detect: true, Profile: "remote-ci"}
	for name, workflow := range map[string]string{"java matrix": matrix, "python matrix": python} {
		t.Run(name, func(t *testing.T) {
			root := t.TempDir()
			writeFileForRepoMapTest(t, filepath.Join(root, ".github/workflows/test.yml"), workflow)
			report, err := proposeSetupConfig(root, "fixture", options)
			if err == nil || !strings.Contains(err.Error(), "configuration required") || !strings.Contains(err.Error(), "readyci setup --preview --import github-actions") {
				t.Fatalf("err = %v, want configuration required with the candidate inventory command", err)
			}
			if report.ImportScope != nil || report.ProposedConfig != "" {
				t.Fatalf("plain setup imported a workflow job: scope=%+v\n%s", report.ImportScope, report.ProposedConfig)
			}
			// The explicit paths still list and import the same job.
			inventory, err := proposeSetupConfig(root, "fixture", setupOptions{Detect: true, Profile: "remote-ci", ImportSource: "github-actions"})
			if err != nil || inventory.SelectionStatus != "available" || len(inventory.ImportCandidates) != 3 {
				t.Fatalf("explicit inventory: %+v %v", inventory, err)
			}
			selected, err := proposeSetupConfig(root, "fixture", setupOptions{Detect: true, Profile: "remote-ci", ImportCandidate: inventory.ImportCandidates[1].ID})
			if err != nil || selected.ImportScope == nil || !strings.Contains(selected.ProposedConfig, inventory.ImportCandidates[1].ID) {
				t.Fatalf("explicit candidate: %+v %v", selected, err)
			}
		})
	}
	t.Run("root script with a wider workflow job", func(t *testing.T) {
		root := t.TempDir()
		writeFileForRepoMapTest(t, filepath.Join(root, "package.json"), `{"packageManager":"pnpm@10.0.0","scripts":{"lint":"eslint","typecheck":"tsc --noEmit","test":"vitest"}}`)
		writeFileForRepoMapTest(t, filepath.Join(root, "pnpm-lock.yaml"), "lockfileVersion: '9.0'\n")
		writeFileForRepoMapTest(t, filepath.Join(root, ".github/workflows/test.yml"), node)
		report, err := proposeSetupConfig(root, "fixture", options)
		if err != nil || report.ImportScope != nil {
			t.Fatalf("plain setup imported a workflow job: scope=%+v err=%v", report.ImportScope, err)
		}
		cfg, err := config.ParseProjectConfig([]byte(report.ProposedConfig), "generated")
		if err != nil || len(cfg.Checks) != 1 || !strings.HasSuffix(cfg.Checks["node"].Command, "pnpm test") || cfg.Checks["node"].ImportedFrom != nil {
			t.Fatalf("root script proposal changed: %v\n%s", err, report.ProposedConfig)
		}
		if strings.Contains(report.ProposedConfig, "pnpm run lint") || !strings.Contains(report.ProposedConfig, setupLocalScope) {
			t.Fatalf("workflow commands were imported, or the workflow was not reported as outside the scope:\n%s", report.ProposedConfig)
		}
	})
}

func TestPlainSetupReportsConfigurationRequiredForWorkflowOnlyRepository(t *testing.T) {
	chdirCLITestRepo(t, "workflow-only-matrix")
	t.Setenv("READYCI_CONFIG_DIR", t.TempDir())
	t.Setenv("READYCI_API_TOKEN", "")
	writeFileForRepoMapTest(t, ".github/workflows/test.yml", "on: [push, pull_request]\njobs:\n  test:\n    runs-on: ubuntu-latest\n    strategy:\n      matrix:\n        java: [17, 21]\n    steps:\n      - uses: actions/setup-java@v4\n        with:\n          java-version: ${{ matrix.java }}\n          distribution: temurin\n      - run: ./gradlew check\n")
	report, err := buildSetupReport(setupOptions{Detect: true, Profile: "remote-ci", ProjectID: "fixture"})
	if err != nil {
		t.Fatal(err)
	}
	if report.SelectionStatus != "configuration_required" || !strings.Contains(report.SelectionReason, "readyci setup --preview --import github-actions") ||
		report.ImportScope != nil || report.ProposedConfig != "" || report.Check != "" || len(report.ImportCandidates) != 0 {
		t.Fatalf("plain setup did not stop at configuration_required: %+v", report)
	}
}

// An unrecognised root package.json script leaves Node out of the proposal
// and says so. It does not remove the other detected checks.
func TestUnrecognisedNodeScriptKeepsOtherDetectedChecks(t *testing.T) {
	for _, tc := range []struct{ packageJSON, subject string }{
		{`{"scripts":{"test":"tsc && jest"}}`, "package.json scripts.test"},
		{`{"scripts":{"test":"jest --coverage --maxWorkers=2"}}`, "package.json scripts.test"},
		{`{"scripts":{"check":"prettier --check ."}}`, "package.json scripts.check"},
		{`{"scripts":{"test":"pnpm vitest"}}`, "package.json scripts.test"},
		{`{"scripts":`, "root package.json"},
	} {
		t.Run(tc.packageJSON, func(t *testing.T) {
			root := t.TempDir()
			writeFileForRepoMapTest(t, filepath.Join(root, "package.json"), tc.packageJSON)
			options := setupOptions{Detect: true, Profile: "remote-ci"}
			// Nothing else is detected: setup names the script it could not use.
			if report, err := proposeSetupConfig(root, "fixture", options); err == nil || report.ProposedConfig != "" ||
				!strings.Contains(err.Error(), "configuration required") || !strings.Contains(err.Error(), tc.subject) {
				t.Fatalf("Node-only repository: %v\n%s", err, report.ProposedConfig)
			}
			writeFileForRepoMapTest(t, filepath.Join(root, "go.mod"), "module example.test/fixture\n")
			writeFileForRepoMapTest(t, filepath.Join(root, "Cargo.toml"), "[package]\nname = \"fixture\"\nversion = \"0.1.0\"\n")
			writeFileForRepoMapTest(t, filepath.Join(root, "Makefile"), "test:\n\tgo test ./...\n")
			report, err := proposeSetupConfig(root, "fixture", options)
			if err != nil {
				t.Fatal(err)
			}
			cfg, err := config.ParseProjectConfig([]byte(report.ProposedConfig), "generated")
			if err != nil {
				t.Fatal(err)
			}
			if len(cfg.Checks) != 3 || cfg.Checks["go"].Command != "go test ./..." || cfg.Checks["rust"].Command != "cargo test --workspace --all-targets" || cfg.Checks["test"].Command != "make -f Makefile -- test" {
				t.Fatalf("detected checks = %v, want go, rust and the Make target without a Node check\n%s", sortedCheckNames(cfg.Checks), report.ProposedConfig)
			}
			var scope []setupUnresolvedItem
			for _, item := range report.generatedItems {
				if item.Kind == setupUnresolvedTestScopeUndetermined {
					scope = append(scope, item)
				}
			}
			if len(scope) != 1 || scope[0].Check != "" || scope[0].Subject != "node" || !strings.Contains(scope[0].Detail, tc.subject) || !strings.Contains(scope[0].Detail, "no Node check is proposed") {
				t.Fatalf("Node scope item = %+v", scope)
			}
			if !strings.Contains(report.ProposedConfig, "Scope review: ") || !strings.Contains(report.ProposedConfig, tc.subject) {
				t.Fatalf("generated configuration does not record the omitted Node scope:\n%s", report.ProposedConfig)
			}
			// The configuration-free path runs the same checks and carries the note.
			inferred, warnings, err := inferredProjectTemplateWithError(root, "fixture")
			if err != nil || inferred != report.ProposedConfig || len(warnings) != 1 || warnings[0] != scope[0].Note() {
				t.Fatalf("inferred warnings = %q err = %v", warnings, err)
			}
		})
	}
}

func setupPlanReviewForCommand(t *testing.T, root, command string) ([]setupRuntimeRequirement, []setupUnresolvedItem) {
	t.Helper()
	var plan checkRunPlan
	plan.Name = "test"
	plan.Options.Command = command
	_, requirements, items := setupPlanReview(root, config.ProjectConfig{}, plan, nil, false)
	return requirements, items
}

// Activating a virtual environment exports VIRTUAL_ENV and PATH. It is not a
// reason to stop following the working directory.
func TestVirtualenvActivationKeepsTheWorkingDirectory(t *testing.T) {
	root := t.TempDir()
	writeFileForRepoMapTest(t, filepath.Join(root, ".python-version"), "3.12\n")
	for command, dynamic := range map[string]bool{
		"python3 -m venv /tmp/readyci-tools\n. /tmp/readyci-tools/bin/activate\npython -m pytest": false,
		"set -eu\npython3 -m venv .venv\nsource .venv/bin/activate\npytest":                       false,
		". bin/activate && pytest":              false,
		". ./env.sh && pytest":                  true,
		`source "$VENV/bin/activate" && pytest`: true,
		". .venv/bin/activate extra && pytest":  true,
		"eval \"$(tool env)\" && pytest":        true,
	} {
		requirements, items := setupPlanReviewForCommand(t, root, command)
		reported := false
		for _, item := range items {
			reported = reported || strings.Contains(item.Detail, "working directory is dynamic")
		}
		if reported != dynamic {
			t.Errorf("%q: dynamic directory reported = %v, want %v: %+v", command, reported, dynamic, items)
		}
		if !dynamic && (len(requirements) != 1 || requirements[0].Runtime != "python" || requirements[0].Value != "3.12") {
			t.Errorf("%q: the repository's Python declaration was not read: %+v", command, requirements)
		}
	}
}

// A cd on a line of its own is unchecked, so the commands after it may run in
// another directory. The note says how to write the command instead.
func TestDynamicDirectoryNoteSaysHowToFixTheCommand(t *testing.T) {
	root := t.TempDir()
	writeFileForRepoMapTest(t, filepath.Join(root, "web/package.json"), `{"engines":{"node":">=20"},"scripts":{"test":"node --test"}}`)
	requirements, items := setupPlanReviewForCommand(t, root, "cd web\nnpm ci\nnpm test")
	if len(requirements) != 0 || len(items) != 1 || !strings.Contains(items[0].Detail, "working directory is dynamic") ||
		!strings.Contains(items[0].Detail, "join a cd and the commands after it with &&") || !strings.Contains(items[0].Detail, "set -e") {
		t.Fatalf("requirements=%+v items=%+v", requirements, items)
	}
	// The setup guide gives the agent the same sentence.
	if !strings.Contains(readyCISetupReference, "with `&&` or start with `set -e`") {
		t.Fatal("the setup guide does not say how to keep a multi-line command's directory")
	}
	for _, command := range []string{"cd web && npm ci && npm test", "set -e\ncd web\nnpm ci\nnpm test"} {
		requirements, items := setupPlanReviewForCommand(t, root, command)
		if len(requirements) != 1 || requirements[0].Runtime != "node" || requirements[0].Source != "web/package.json (engines.node)" {
			t.Errorf("%q lost its runtime requirements: %+v", command, requirements)
		}
		for _, item := range items {
			if strings.Contains(item.Detail, "working directory is dynamic") {
				t.Errorf("%q: %s", command, item.Detail)
			}
		}
	}
}
