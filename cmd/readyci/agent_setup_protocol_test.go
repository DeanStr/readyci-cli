package main

import (
	"encoding/json"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"gopkg.in/yaml.v3"
)

func TestAgentSkillSetupProtocolMatchesTheCLI(t *testing.T) {
	chdirCLITestRepo(t, "agent-setup")
	runGitForCLITest(t, "init", "-q")
	t.Setenv("READYCI_CONFIG_DIR", t.TempDir())
	t.Setenv("READYCI_API_TOKEN", "")
	writeFileForRepoMapTest(t, "go.mod", "module example.test/fixture\n\ngo 1.24\n")
	writeFileForRepoMapTest(t, ".github/workflows/ci.yml", "jobs:\n  lint:\n    runs-on: ubuntu-latest\n    steps:\n      - uses: golangci/golangci-lint-action@v6\n  test:\n    runs-on: ubuntu-latest\n    strategy:\n      matrix:\n        go: ['1.24', '1.25']\n    steps:\n      - uses: actions/setup-go@v5\n        with:\n          go-version: ${{ matrix.go }}\n      - run: go test ./...\n")
	preview := func(args ...string) setupReport {
		t.Helper()
		output, err := captureStdoutForCLITest(t, func() error {
			return setupCommand(append([]string{"--preview", "--json", "--project", "fixture"}, args...))
		})
		if err != nil {
			t.Fatal(err)
		}
		var report setupReport
		if err := json.Unmarshal([]byte(output), &report); err != nil {
			t.Fatalf("decode setup preview: %v\n%s", err, output)
		}
		return report
	}
	report := preview()
	if report.SelectionStatus != "selected" || report.SelectionReason != setupLocalScope || len(report.ImportCandidates) != 0 || report.ProposedConfig == "" {
		t.Fatalf("preview did not expose the language default and its gaps: %+v", report)
	}
	run := func(command func([]string) error, args ...string) string {
		t.Helper()
		output, err := captureStdoutForCLITest(t, func() error { return command(args) })
		if err != nil {
			t.Fatalf("%v: %v\n%s", args, err, output)
		}
		return output
	}
	writeFileForRepoMapTest(t, ".readyci.yml", "project_id: fixture\nchecks:\n  test:\n    command: go test -race ./...\n")
	if output := run(configCommand, "validate"); !strings.Contains(output, "status: ok") {
		t.Fatalf("saved configuration did not validate:\n%s", output)
	}
	report = preview("--check", "test")
	if report.ConfigStatus != "ok" || report.Check != "test" || report.Environment == nil || report.ImportScope != nil || len(report.ImportCandidates) != 0 || report.ProposedConfig != "" {
		t.Fatalf("direct configuration was not respected: %+v", report)
	}
	var dryRun struct {
		Check string `json:"check"`
		Sync  struct {
			Omitted []string `json:"omitted_tracked_files"`
		} `json:"sync"`
	}
	if output := run(checkCommand, "--dry-run", "--json", "test"); json.Unmarshal([]byte(output), &dryRun) != nil || dryRun.Check != "test" || dryRun.Sync.Omitted == nil || !strings.Contains(output, "go test -race ./...") {
		t.Fatalf("dry run did not resolve the authored check:\n%s", output)
	}
}

// Every install target carries the same setup protocol, so agents follow one
// contract whether they load a skill, AGENTS.md, Codex instructions, or a shell
// snippet.
func TestAgentInstructionTargetsShareTheSetupProtocol(t *testing.T) {
	body := readyCIProtocol
	for _, want := range []string{"readyci config validate", "readyci setup --preview --json --check CHECK", "environment.blockers", "`unresolved`", "`warnings`", "sync.omitted_tracked_files", "readyci check --dry-run --json CHECK", "readyci check --json CHECK", "runtime_requirements", "readyci runs tests --json RUN_ID", "readyci runs logs", "readyci agent explain --json", "--intent final-handoff"} {
		if !strings.Contains(body, want) {
			t.Fatalf("shared instructions omit %q", want)
		}
	}
	for name, template := range map[string]string{
		"skill":         readyCIAgentSkill(),
		"agents-md":     readyCIAgentsSnippet(),
		"codex":         readyCICodexSnippet(),
		"generic-shell": readyCIGenericShellSnippet(),
	} {
		if strings.Count(strings.ReplaceAll(template, "\n### ", "\n## "), body) != 1 {
			t.Fatalf("%s target does not carry the setup protocol exactly once", name)
		}
		if tokenLeakLike(template) {
			t.Fatalf("%s target looks like it contains a token value", name)
		}
	}
}

func TestAgentSkillInstalledExamples(t *testing.T) {
	schema := diagnosticJSONSchema(t, "readyci.schema.json", "")
	chdirCLITestRepo(t, "installed-examples")
	runGitForCLITest(t, "init", "-q")
	t.Setenv("READYCI_CONFIG_DIR", t.TempDir())
	t.Setenv("READYCI_API_TOKEN", "")
	t.Setenv("READYCI_PROJECT_ID", "")
	writeFileForRepoMapTest(t, "package-lock.json", "{}\n")
	run := func(command func([]string) error, args ...string) string {
		t.Helper()
		output, err := captureStdoutForCLITest(t, func() error { return command(args) })
		if err != nil {
			t.Fatalf("%v: %v\n%s", args, err, output)
		}
		return output
	}
	run(agentSetupCommand)
	run(agentInstructionsInstallCommand, "--target", "cursor-skill")
	run(agentInstructionsDoctorCommand, "--json")
	setup := filepath.Join(filepath.Dir(readyCIAgentSkillPath()), "references", "setup.md")
	data, err := os.ReadFile(setup)
	if err != nil {
		t.Fatal(err)
	}
	examples := strings.Split(string(data), "```yaml\n")[1:]
	if len(examples) != 7 {
		t.Fatalf("expected Go, npm, Maven, Git version, Rust, sudo and container examples, got %d", len(examples))
	}
	runGitForCLITest(t, "add", "package-lock.json")
	runGitForCLITest(t, "-c", "user.name=Ready CI", "-c", "user.email=readyci@example.invalid", "commit", "-qm", "fixture")
	runGitForCLITest(t, "tag", "v1.2.3")
	for i, example := range examples {
		body, _, ok := strings.Cut(example, "```")
		if !ok {
			t.Fatal("unterminated example")
		}
		// Validate the YAML types before the CLI decodes version numbers into strings.
		var config map[string]any
		if err := yaml.Unmarshal([]byte(body), &config); err != nil {
			t.Fatal(err)
		}
		if err := schema.Validate(config); err != nil {
			t.Fatalf("setup example %d violates the project schema: %v", i+1, err)
		}
		if strings.Contains(body, "runtime_requirements: {") {
			t.Fatal("use block mappings to avoid formatter-specific brace spacing")
		}
		writeFileForRepoMapTest(t, ".readyci.yml", body)
		run(configCommand, "validate")
		var plan checkDryRunReport
		output := run(checkCommand, "--dry-run", "--json", "test")
		if err := json.Unmarshal([]byte(output), &plan); err != nil {
			t.Fatal(err)
		}
		if i == 3 && (!strings.HasPrefix(plan.Sync.Git.Describe, "v1.2.3-0-g") || !strings.Contains(plan.Command, "cat .git/readyci/git-describe") || !strings.Contains(plan.Command, `SETUPTOOLS_SCM_PRETEND_VERSION="$version" uv build`)) {
			t.Fatalf("unexpected Git version plan: %s", output)
		}
		if i == 4 && (plan.RuntimeRequirements["rust"] != "installed" || plan.Command != "cargo test" ||
			!slices.Contains(plan.NetworkAllowlist, "static.rust-lang.org") || len(plan.PrepareCommands) != 1 ||
			!strings.Contains(plan.PrepareCommands[0], "RUSTUP_HOME=$(mktemp -d)") ||
			!strings.Contains(plan.PrepareCommands[0], `rustup toolchain install "$RUSTUP_TOOLCHAIN" --profile minimal --component rust-src`)) {
			t.Fatalf("unexpected Rust component plan: %s", output)
		}
		if i == 5 && (!plan.Docker || plan.Image != "ubuntu-24.04-ci-docker" || plan.RuntimeRequirements["node"] != "24" ||
			!slices.Contains(plan.NetworkAllowlist, "archive.ubuntu.com") || !slices.Contains(plan.NetworkAllowlist, "security.ubuntu.com") ||
			!strings.Contains(plan.Command, "sudo apt-get install") || strings.Contains(plan.Command, "docker run")) {
			t.Fatalf("unexpected sudo system package plan: %s", output)
		}
		if i == 6 && (!plan.Docker || plan.Image != "ubuntu-24.04-ci-docker" || len(plan.RuntimeRequirements) != 0 ||
			!slices.Contains(plan.NetworkAllowlist, "registry-1.docker.io") || !slices.Contains(plan.NetworkAllowlist, "deb.debian.org") ||
			!strings.Contains(plan.Command, "docker run --rm") || !strings.Contains(plan.Command, "@sha256:") || !strings.Contains(plan.Command, "apt-get install")) {
			t.Fatalf("unexpected container plan: %s", output)
		}
		if i == 0 && (plan.Command != "go test ./..." || len(plan.PlannedDependencyChecks) != 0) {
			t.Fatalf("unexpected Go plan: %s", output)
		}
		if i == 1 && (plan.Command != "npm test" || plan.RuntimeRequirements["node"] != "24" || plan.NetworkMode != "none" ||
			!slices.Equal(plan.PlannedDependencyChecks, []string{"dependencies"}) || !slices.Equal(plan.PrepareCommands, []string{"npm ci --offline"})) {
			t.Fatalf("unexpected npm plan: %s", output)
		}
		if i == 2 && (plan.Command != "mvn --batch-mode verify" || plan.RuntimeRequirements["java"] != "21" ||
			plan.NetworkMode != "allowlist" || !slices.Equal(plan.NetworkAllowlist, []string{"repo.maven.apache.org"}) ||
			len(plan.PrepareCommands) != 1 || !strings.Contains(plan.PrepareCommands[0], `test -f "$JAVA_HOME/jmods/java.base.jmod"`) ||
			!strings.Contains(plan.PrepareCommands[0], "sha512sum -c")) {
			t.Fatalf("unexpected Maven plan: %s", output)
		}
	}
	if err := os.Remove(setup); err != nil {
		t.Fatal(err)
	}
	if output, err := captureStdoutForCLITest(t, func() error { return agentInstructionsDoctorCommand(nil) }); err == nil || !strings.Contains(output, "skill_reference") {
		t.Fatalf("doctor missed missing reference: %v\n%s", err, output)
	}
	t.Setenv("READYCI_API_TOKEN", "agent-credential-placeholder")
	output := run(agentSetupCommand)
	if strings.Contains(output, "READYCI_") || strings.Contains(output, os.Getenv("READYCI_API_TOKEN")) || !strings.Contains(output, "verify my changes") {
		t.Fatalf("unexpected setup guidance: %s", output)
	}
	writeFileForRepoMapTest(t, ".readyci.yml", "checks: [\n")
	if _, err := captureStdoutForCLITest(t, func() error { return agentSetupCommand(nil) }); err == nil {
		t.Fatal("setup accepted invalid existing configuration")
	}
}

// Every configuration the setup guide gives must survive the preview it tells
// the agent to run next: no blocker, and no unresolved item of a kind the guide
// does not name. A recipe that only leaves named items is one an agent can
// follow to the end without guessing.
func TestAgentSetupGuideExamplesPreview(t *testing.T) {
	options, _ := newGuidedSetupReviewFixture(t)
	options.CheckName = "test"
	writeFileForRepoMapTest(t, "package-lock.json", "{}\n")
	runGitForCLITest(t, "add", "package-lock.json")
	runGitForCLITest(t, "commit", "-qm", "lockfile")
	runGitForCLITest(t, "tag", "v1.2.3")
	examples := strings.Split(readyCISetupReference, "```yaml\n")[1:]
	if len(examples) != 7 {
		t.Fatalf("expected Go, npm, Maven, Git version, Rust, sudo and container examples, got %d", len(examples))
	}
	ready := 0
	for i, example := range examples {
		body, _, _ := strings.Cut(example, "```")
		writeFileForRepoMapTest(t, ".readyci.yml", body)
		report, err := buildSetupReport(options)
		if err != nil {
			t.Fatalf("setup example %d: %v", i+1, err)
		}
		environment := report.Environment
		if report.Check != "test" || len(environment.Blockers) != 0 {
			t.Fatalf("setup example %d: check=%q blockers=%q", i+1, report.Check, environment.Blockers)
		}
		for _, item := range environment.Unresolved {
			if !strings.Contains(readyCISetupReference, "`"+item.Kind+"`") {
				t.Errorf("setup example %d leaves an item the guide does not tell the agent to expect: %s: %s", i+1, item.Kind, item.Detail)
			}
		}
		if len(environment.Unresolved) == 0 {
			if environment.Status != "ready" {
				t.Errorf("setup example %d: status %q without unresolved items", i+1, environment.Status)
			}
			ready++
		}
	}
	// The pip recipe (Git versions) creates and activates a virtual
	// environment in prepare. Only the npm example names an item.
	if ready != 6 {
		t.Fatalf("%d of 7 examples reach ready, want every example except the npm dependency check", ready)
	}
}
