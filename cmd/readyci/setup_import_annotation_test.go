package main

import (
	"encoding/json"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"github.com/DeanStr/readyci-cli/pkg/config"
)

func importAnnotationWorkflow(steps string) string {
	return "on: [push, pull_request]\njobs:\n  test:\n    runs-on: ubuntu-latest\n    steps:\n      - uses: actions/checkout@v4\n" + steps
}

func importAnnotationCandidate(t *testing.T, root, steps string) repoImportCandidate {
	t.Helper()
	writeFileForRepoMapTest(t, filepath.Join(root, "go.mod"), "module example.test/fixture\n")
	writeFileForRepoMapTest(t, filepath.Join(root, ".github/workflows/ci.yml"), importAnnotationWorkflow(steps))
	candidates := setupImportCandidates(root, "github-actions")
	if len(candidates) != 1 || candidates[0].ID != "github-actions:.github/workflows/ci.yml:test" {
		t.Fatalf("the job must be listed exactly once, got %+v", candidates)
	}
	return candidates[0]
}

// A test job that also releases is still a test job. It is listed, and the
// publishing step is left out of the import with a note saying so.
func TestImportInventoryListsATestJobWithAPublishStep(t *testing.T) {
	root := t.TempDir()
	writeFileForRepoMapTest(t, filepath.Join(root, "package.json"), `{"scripts":{"test":"vitest run"}}`)
	candidate := importAnnotationCandidate(t, root, "      - run: pnpm install\n      - run: pnpm test\n      - run: pnpm publish\n        if: startsWith(github.ref, 'refs/tags/')\n")
	if len(candidate.Unsupported) != 0 {
		t.Fatalf("candidate is refused: %q", candidate.Unsupported)
	}
	var commands []string
	for _, step := range candidate.RunSteps {
		commands = append(commands, step.Command)
	}
	if want := []string{"pnpm install", "pnpm test"}; !reflect.DeepEqual(commands, want) {
		t.Fatalf("imported steps = %q, want %q", commands, want)
	}
	const note = "The run step on line 9 publishes or deploys. It is not imported."
	if !containsString(candidate.Requirements, note) {
		t.Fatalf("requirements %q lack the note %q", candidate.Requirements, note)
	}
	template, err := explicitTestTemplate(root, candidate.ID)
	if err != nil {
		t.Fatal(err)
	}
	cfg, err := config.ParseProjectConfig([]byte(template), "imported")
	if err != nil {
		t.Fatal(err)
	}
	if steps := cfg.Checks["test"].Steps; len(steps) != 2 || strings.Contains(steps[0].Command+steps[1].Command, "publish") || !strings.Contains(template, note) {
		t.Fatalf("publishing step was imported or the note was lost:\n%s", template)
	}
}

// Only a job with nothing left to run is refused.
func TestImportRefusesAJobThatOnlyPublishes(t *testing.T) {
	candidate := importAnnotationCandidate(t, t.TempDir(), "      - run: npm publish\n      - run: gh release create v1\n")
	if len(candidate.RunSteps) != 0 || len(candidate.Unsupported) != 1 || !strings.Contains(candidate.Unsupported[0], "every run step publishes or deploys") {
		t.Fatalf("candidate = %+v", candidate)
	}
	if _, err := selectSetupImport(candidate.ID, []repoImportCandidate{candidate}); err == nil {
		t.Fatal("a job without runnable steps was importable")
	}
}

func TestWorkflowStepPublishesIsALiteralCheck(t *testing.T) {
	for command, want := range map[string]bool{
		"npm publish":                           true,
		"pnpm publish --no-git-checks":          true,
		"yarn publish":                          true,
		"npx pnpm publish":                      true,
		"gem push pkg/fixture.gem":              true,
		"cargo publish":                         true,
		"bundle exec rake release":              true,
		"gh release create v1 dist/*":           true,
		"docker push example/image":             true,
		"npm ci\nif true; then npm publish; fi": true,
		"mvn -B deploy":                         true,
		"./mvnw deploy -DskipTests":             true,
		"mvn deploy:deploy-file -Dfile=a.jar":   true,
		"./gradlew publish":                     true,
		"./gradlew :lib:publishToSonatype":      true,
		"gradle publishPlugins":                 true,
		"./gradlew clean publishToMavenLocal":   false,
		"./gradlew build":                       false,
		"mvn -B verify":                         false,
		"npm run publish-check":                 false,
		"npm test":                              false,
		"gem build fixture.gemspec":             false,
		"echo 'run npm publish to release'":     false,
		"docker build .":                        false,
	} {
		if got := reviewWorkflowStep(command).publishes; got != want {
			t.Errorf("reviewWorkflowStep(%q).publishes = %v, want %v", command, got, want)
		}
	}
}

// Shell that setup cannot vouch for is carried as written with one review
// item. It makes the preview review_required; it does not refuse the import.
func TestImportCarriesShellStepsAsWrittenWithAReviewItem(t *testing.T) {
	for _, tc := range []struct{ name, steps, carried, subject, detail string }{
		{"pipeline", "      - run: go test ./... 2>&1 | tee test.log\n", "bash -e -c 'go test ./... 2>&1 | tee test.log'", "pipeline", "pipefail"},
		{"redirect", "      - run: go test ./... > test.log\n", "bash -e -c 'go test ./... > test.log'", "redirect", "missing from the run log"},
		{"sudo", "      - run: sudo apt-get install -y libfoo\n      - run: go test ./...\n", "bash -e -c 'sudo apt-get install -y libfoo'", "sudo", "Ready CI jobs have no sudo"},
		{"docker", "      - run: docker compose up -d\n      - run: go test ./...\n", "bash -e -c 'docker compose up -d'", "docker", "docker: true"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			root := t.TempDir()
			candidate := importAnnotationCandidate(t, root, tc.steps)
			if len(candidate.Unsupported) != 0 {
				t.Fatalf("candidate is refused: %q", candidate.Unsupported)
			}
			var review []setupUnresolvedItem
			for _, item := range candidate.Unresolved {
				if item.Kind == setupUnresolvedImportedCommandReview {
					review = append(review, item)
				}
			}
			if len(review) != 1 || review[0].Subject != tc.subject || review[0].Source != ".github/workflows/ci.yml:7" || review[0].Check != "test" ||
				!strings.Contains(review[0].Detail, tc.detail) || !strings.HasPrefix(review[0].Note(), "Import review: ") {
				t.Fatalf("review items = %+v", review)
			}
			template, err := explicitTestTemplate(root, candidate.ID)
			if err != nil {
				t.Fatalf("explicit import was refused: %v", err)
			}
			cfg, err := config.ParseProjectConfig([]byte(template), "imported")
			if err != nil {
				t.Fatal(err)
			}
			if steps := cfg.Checks["test"].Steps; len(steps) == 0 || steps[0].Command != tc.carried || !strings.Contains(template, review[0].Note()) {
				t.Fatalf("command was not carried as written with its note:\n%s", template)
			}
			// One coherent note: nothing else annotates or blocks the step.
			data, err := json.Marshal(candidate)
			if err != nil {
				t.Fatal(err)
			}
			if strings.Contains(string(data), "automatic_unsupported") || strings.Contains(string(data), "manual translation") || candidate.ScopeUnknown {
				t.Fatalf("candidate carries a second, contradictory note: %s", data)
			}
		})
	}
	for name, steps := range map[string]string{
		"plain command":         "      - run: go test ./...\n",
		"pipefail by shell":     "      - run: go test ./... 2>&1 | tee test.log\n        shell: bash\n",
		"pipefail in the step":  "      - run: |\n          set -o pipefail\n          go test ./... | tee test.log\n",
		"output discarded":      "      - run: go vet ./... > /dev/null 2>&1\n      - run: go test ./...\n",
		"input and here-string": "      - run: go run ./cmd/tool < input.txt\n      - run: go test ./...\n",
	} {
		t.Run(name, func(t *testing.T) {
			candidate := importAnnotationCandidate(t, t.TempDir(), steps)
			if len(candidate.Unsupported) != 0 || len(candidate.Unresolved) != 0 {
				t.Fatalf("unexpected notes: unsupported=%q unresolved=%+v", candidate.Unsupported, candidate.Unresolved)
			}
		})
	}
}

func TestImportedCommandReviewKeepsThePreviewUnderReview(t *testing.T) {
	options, _ := newGuidedSetupReviewFixture(t)
	options.ImportCandidate = "github-actions:.github/workflows/ci.yml:test"
	preview := func(steps string) setupReport {
		t.Helper()
		writeFileForRepoMapTest(t, ".github/workflows/ci.yml", importAnnotationWorkflow(steps))
		report, err := buildSetupReport(options)
		if err != nil {
			t.Fatal(err)
		}
		return report
	}
	if report := preview("      - run: go test ./...\n"); report.Environment.Status != "ready" {
		t.Fatalf("plain import: %+v", report.Environment)
	}
	for _, steps := range []string{
		"      - run: go test ./... 2>&1 | tee test.log\n",
		"      - run: go test ./... > test.log\n",
		"      - run: sudo apt-get install -y libfoo\n      - run: go test ./...\n",
	} {
		report := preview(steps)
		environment := report.Environment
		if report.SelectionStatus != "selected" || environment.Status != "review_required" || len(environment.Unresolved) != 1 || environment.Unresolved[0].Kind != setupUnresolvedImportedCommandReview {
			t.Fatalf("%q: selection=%q environment=%+v", steps, report.SelectionStatus, environment)
		}
		if !strings.Contains(report.ProposedConfig, "Import review: the run step on line ") {
			t.Fatalf("%q: the generated configuration does not carry the review note:\n%s", steps, report.ProposedConfig)
		}
	}
	// The item describes the imported command, so saving it unchanged does
	// not answer it. Editing the command does: the owner has taken it over.
	report := preview("      - run: go test ./... 2>&1 | tee test.log\n")
	writeFileForRepoMapTest(t, ".readyci.yml", report.ProposedConfig)
	saved := options
	saved.ImportCandidate = ""
	later, err := buildSetupReport(saved)
	if err != nil || later.Check != "test" || later.Environment.Status != "review_required" || len(later.Environment.Unresolved) != 1 ||
		!reflect.DeepEqual(later.Environment.Unresolved, report.Environment.Unresolved) {
		t.Fatalf("saved unchanged import: %v %+v", err, later.Environment)
	}
	for name, edit := range map[string][2]string{
		"pipefail added":   {"bash -e -c 'go test ./... 2>&1 | tee test.log'", "bash -eo pipefail -c 'go test ./... 2>&1 | tee test.log'"},
		"command replaced": {"bash -e -c 'go test ./... 2>&1 | tee test.log'", "go test ./..."},
		"step environment": {`CI: "true"`, `CI: "1"`},
	} {
		if !strings.Contains(report.ProposedConfig, edit[0]) {
			t.Fatalf("%s: the proposal lacks %q:\n%s", name, edit[0], report.ProposedConfig)
		}
		writeFileForRepoMapTest(t, ".readyci.yml", strings.Replace(report.ProposedConfig, edit[0], edit[1], 1))
		edited, err := buildSetupReport(saved)
		if err != nil || edited.Check != "test" || edited.Environment.Status != "ready" || len(edited.Environment.Unresolved) != 0 {
			t.Fatalf("%s: an edited import still carries the import's items: %v %+v", name, err, edited.Environment)
		}
	}
	// The workflow can change after the save. The saved command is then no
	// longer what the import generates, so the items describe another command.
	writeFileForRepoMapTest(t, ".readyci.yml", report.ProposedConfig)
	writeFileForRepoMapTest(t, ".github/workflows/ci.yml", importAnnotationWorkflow("      - run: go test ./... 2>&1 | tee other.log\n"))
	if moved, err := buildSetupReport(saved); err != nil || len(moved.Environment.Unresolved) != 0 {
		t.Fatalf("items of a changed upstream step were attached to the saved command: %v %+v", err, moved.Environment)
	}
}

// An inspection writes nothing, so it lists and previews import candidates
// beside an existing configuration. Replacing that configuration still needs
// --force.
func TestImportPreviewDoesNotRequireForceBesideAnExistingConfiguration(t *testing.T) {
	options, _ := newGuidedSetupReviewFixture(t)
	t.Setenv("READYCI_API_TOKEN", options.APIToken)
	const saved = "version: 1\nproject_id: consent\nchecks:\n  old:\n    command: echo old\n"
	const candidate = "github-actions:.github/workflows/ci.yml:test"
	writeFileForRepoMapTest(t, ".readyci.yml", saved)
	writeFileForRepoMapTest(t, ".github/workflows/ci.yml", importAnnotationWorkflow("      - run: go test ./...\n"))
	run := func(args ...string) (setupReport, error) {
		t.Helper()
		var report setupReport
		output, err := captureStdoutForCLITest(t, func() error {
			return setupCommand(append([]string{"--api-url", options.APIURL, "--json"}, args...))
		})
		if err == nil {
			if err := json.Unmarshal([]byte(output), &report); err != nil {
				t.Fatalf("%v: %v\n%s", args, err, output)
			}
		}
		if data, readErr := os.ReadFile(".readyci.yml"); readErr != nil || string(data) != saved {
			t.Fatalf("%v changed the saved configuration: %v\n%s", args, readErr, data)
		}
		return report, err
	}
	inventory, err := run("--preview", "--import", "github-actions")
	if err != nil || inventory.SelectionStatus != "available" || len(inventory.ImportCandidates) != 1 || inventory.ImportCandidates[0].ID != candidate {
		t.Fatalf("inventory beside a saved configuration: %v %+v", err, inventory)
	}
	for _, args := range [][]string{{"--preview", "--candidate", candidate}, {"--candidate", candidate}} {
		preview, err := run(args...)
		if err != nil || preview.SelectionStatus != "selected" || preview.Check != "test" || !strings.Contains(preview.ProposedConfig, "go test ./...") {
			t.Fatalf("%v: %v %+v", args, err, preview)
		}
		if next := strings.Join(preview.Next, "\n"); !strings.Contains(next, "--force --candidate "+candidate+" --write-config") {
			t.Fatalf("%v: the next command does not say that saving replaces the configuration: %q", args, preview.Next)
		}
	}
	if _, err := run("--candidate", candidate, "--write-config"); err == nil || !strings.Contains(err.Error(), "would replace existing configuration; use --force") {
		t.Fatalf("saving a candidate over a configuration without --force: %v", err)
	}
	if err := guidedSetup(setupOptions{APIURL: options.APIURL, APIToken: options.APIToken, Profile: "remote-ci", Detect: true, ImportCandidate: candidate}, strings.NewReader(""), io.Discard, true); err == nil || !strings.Contains(err.Error(), "would replace existing configuration; use --force") {
		t.Fatalf("guided import over a configuration without --force: %v", err)
	}
}

// A step that publishes and also does something else cannot be left out
// without losing the something else, and cannot be imported without
// publishing. The job stays listed and the candidate says what to do.
func TestImportRefusesAStepThatMixesPublishingWithOtherCommands(t *testing.T) {
	const reason = "runs a publishing command together with other commands and is not translated; write the check by hand from the listed steps and leave the publishing command out"
	for name, tc := range map[string]struct {
		steps string
		line  int
	}{
		"tests then a guarded publish": {"      - run: go mod download\n      - run: |\n          go test ./...\n          if [ \"$GITHUB_REF_TYPE\" = tag ]; then npm publish; fi\n", 9},
		"one line":                     {"      - run: go test ./... && npm publish\n", 7},
		"directory change":             {"      - run: go test ./...\n      - run: cd pkg && npm publish\n", 8},
	} {
		t.Run(name, func(t *testing.T) {
			candidate := importAnnotationCandidate(t, t.TempDir(), tc.steps)
			want := fmt.Sprintf("the run step on line %d %s", tc.line, reason)
			if !containsString(candidate.Unsupported, want) {
				t.Fatalf("unsupported = %q, want %q", candidate.Unsupported, want)
			}
			// Every step stays listed for the hand-written check.
			if listed := strings.Count(tc.steps, "- run:"); len(candidate.RunSteps) != listed || !strings.Contains(candidate.Command, "npm publish") {
				t.Fatalf("listed steps = %+v, want all %d", candidate.RunSteps, listed)
			}
			for _, requirement := range candidate.Requirements {
				if strings.Contains(requirement, "It is not imported") {
					t.Fatalf("the mixed step is also reported as left out: %q", candidate.Requirements)
				}
			}
			if _, err := selectSetupImport(candidate.ID, []repoImportCandidate{candidate}); err == nil || !strings.Contains(err.Error(), want) {
				t.Fatalf("--candidate: %v", err)
			}
		})
	}
	// A step whose only command publishes is still left out, whatever
	// surrounds the command.
	candidate := importAnnotationCandidate(t, t.TempDir(), "      - run: go test ./...\n      - run: |\n          TAG=next\n          if [[ -n \"$TAG\" ]]; then npm publish --tag \"$TAG\"; fi\n")
	if len(candidate.Unsupported) != 0 || len(candidate.RunSteps) != 1 || candidate.RunSteps[0].Command != "go test ./..." {
		t.Fatalf("publish-only step: %+v", candidate)
	}
}

// A pipeline is protected by a set command that enables pipefail before it or
// by a shell GitHub runs with pipefail. The word in a file name is neither.
func TestImportedPipelineReviewReadsShellWords(t *testing.T) {
	for run, flagged := range map[string]bool{
		"go test ./... | tee pipefail.log":                               true,
		"echo pipefail\ngo test ./... | tee test.log":                    true,
		"go test ./... | tee test.log\nset -o pipefail":                  true,
		"set -o pipefail\nset +o pipefail\ngo test ./... | tee test.log": true,
		"set -e\ngo test ./... | tee test.log":                           true,
		"set -o pipefail\ngo test ./... | tee test.log":                  false,
		"set -eo pipefail\ngo test ./... | tee test.log":                 false,
		"set -euo pipefail\ngo test ./... | tee test.log":                false,
		"set -e -u -o pipefail\ngo test ./... | tee test.log":            false,
		"set -o errexit -o pipefail && go test ./... | tee test.log":     false,
		"go test ./...\nset -euo pipefail\ngo vet ./... | tee vet.log":   false,
	} {
		steps := "      - run: |\n          " + strings.ReplaceAll(run, "\n", "\n          ") + "\n"
		candidate := importAnnotationCandidate(t, t.TempDir(), steps)
		got := false
		for _, item := range candidate.Unresolved {
			got = got || item.Kind == setupUnresolvedImportedCommandReview && item.Subject == "pipeline"
		}
		if got != flagged || len(candidate.Unsupported) != 0 {
			t.Errorf("%q: pipeline item = %v, want %v (unsupported %q)", run, got, flagged, candidate.Unsupported)
		}
	}
	for _, shell := range []string{"bash", "bash -eo pipefail {0}"} {
		candidate := importAnnotationCandidate(t, t.TempDir(), "      - run: go test ./... | tee pipefail.log\n        shell: "+shell+"\n")
		if len(candidate.Unresolved) != 0 {
			t.Fatalf("shell: %s runs with pipefail: %+v", shell, candidate.Unresolved)
		}
	}
}

// The literal check leaves these publish commands in the imported command. It
// does not grow to catch them. A job that can publish gets one item telling the
// owner to read the command instead.
func TestImportBackstopsUnrecognisedPublishCommands(t *testing.T) {
	const candidateID = "github-actions:.github/workflows/ci.yml:test"
	const job = "    runs-on: ubuntu-latest\n"
	backstop := func(t *testing.T, workflow string) (repoImportCandidate, []setupUnresolvedItem) {
		t.Helper()
		root := t.TempDir()
		writeFileForRepoMapTest(t, filepath.Join(root, "go.mod"), "module example.test/fixture\n")
		writeFileForRepoMapTest(t, filepath.Join(root, ".github/workflows/ci.yml"), workflow)
		var items []setupUnresolvedItem
		for _, candidate := range setupImportCandidates(root, "github-actions") {
			if candidate.ID != candidateID {
				continue
			}
			for _, item := range candidate.Unresolved {
				if item.Kind == setupUnresolvedImportedCommandReview && item.Subject == "publishing" {
					items = append(items, item)
				}
			}
			return candidate, items
		}
		t.Fatalf("the job is not listed:\n%s", workflow)
		return repoImportCandidate{}, nil
	}
	steps := func(commands ...string) string {
		out := "    steps:\n      - uses: actions/checkout@v4\n"
		for _, command := range commands {
			out += "      - run: " + command + "\n"
		}
		return out
	}
	const writable = "on: [push, pull_request]\npermissions:\n  contents: write\njobs:\n  test:\n" + job
	const readOnly = "on: [push, pull_request]\npermissions:\n  contents: read\njobs:\n  test:\n" + job
	for _, publish := range []string{
		"pnpm -r publish --no-git-checks",
		"npm --access public publish",
		`bash -c "npm publish"`,
		"poetry publish",
		"python -m twine upload dist/*",
	} {
		candidate, items := backstop(t, writable+steps("go test ./...", publish))
		if len(candidate.Unsupported) != 0 || len(candidate.RunSteps) != 2 || !strings.Contains(candidate.Command, publish) {
			t.Fatalf("%q: the fixture must be an importable job that still carries the command: %+v", publish, candidate)
		}
		if len(items) != 1 || items[0].Check != "test" || items[0].Source != ".github/workflows/ci.yml" ||
			!strings.Contains(items[0].Detail, "leaves out only the publish commands it recognises literally") ||
			!strings.Contains(items[0].Detail, "remove any step that publishes or deploys") || !strings.Contains(items[0].Detail, "job test in .github/workflows/ci.yml can publish (permissions grant contents: write)") {
			t.Fatalf("%q: backstop items = %+v", publish, items)
		}
		if _, items := backstop(t, readOnly+steps("go test ./...", publish)); len(items) != 0 {
			t.Fatalf("%q: a job that cannot publish carries the backstop: %+v", publish, items)
		}
	}
	for name, tc := range map[string]struct {
		workflow string
		fact     string
	}{
		"job packages":        {"on: push\njobs:\n  test:\n    permissions:\n      packages: write\n" + job + steps("go test ./..."), "permissions grant packages: write"},
		"job id-token":        {"on: push\npermissions: {}\njobs:\n  test:\n    permissions:\n      contents: read\n      id-token: write\n" + job + steps("go test ./..."), "permissions grant id-token: write"},
		"write-all":           {"on: push\npermissions: write-all\njobs:\n  test:\n" + job + steps("go test ./..."), "permissions grant write-all"},
		"job env secret":      {"on: push\njobs:\n  test:\n" + job + "    env:\n      NPM_TOKEN: ${{ secrets.NPM_TOKEN }}\n" + steps("go test ./..."), "secrets.NPM_TOKEN"},
		"step env secret":     {"on: push\njobs:\n  test:\n" + job + steps("go test ./...") + "        env:\n          NODE_AUTH_TOKEN: ${{ secrets.NPM_TOKEN }}\n", "secrets.NPM_TOKEN"},
		"action input secret": {"on: push\njobs:\n  test:\n" + job + steps("go test ./...") + "      - uses: actions/setup-node@v4\n        with:\n          node-version: 22\n          token: ${{ secrets.REGISTRY_TOKEN }}\n", "secrets.REGISTRY_TOKEN"},
	} {
		candidate, items := backstop(t, tc.workflow)
		if len(items) != 1 || !strings.Contains(items[0].Detail, tc.fact) {
			t.Errorf("%s: backstop items = %+v, want one naming %q", name, items, tc.fact)
		}
		// A secret reference already needs manual translation, so the job is
		// listed with the item and --candidate refuses it. Permissions do
		// not refuse.
		if refused := len(candidate.Unsupported) > 0; refused != strings.Contains(name, "secret") {
			t.Errorf("%s: unsupported = %q", name, candidate.Unsupported)
		}
	}
	for name, workflow := range map[string]string{
		"no permissions":         "on: push\njobs:\n  test:\n" + job + steps("go test ./..."),
		"read-all":               "on: push\npermissions: read-all\njobs:\n  test:\n" + job + steps("go test ./..."),
		"job narrows workflow":   "on: push\npermissions:\n  contents: write\njobs:\n  test:\n    permissions:\n      contents: read\n" + job + steps("go test ./..."),
		"other write permission": "on: push\npermissions:\n  checks: write\n  pull-requests: write\njobs:\n  test:\n" + job + steps("go test ./..."),
		"github token":           "on: push\njobs:\n  test:\n" + job + steps("go test ./...") + "        env:\n          GH_TOKEN: ${{ secrets.GITHUB_TOKEN }}\n",
	} {
		if _, items := backstop(t, workflow); len(items) != 0 {
			t.Errorf("%s: backstop items = %+v, want none", name, items)
		}
	}
}

// The backstop keeps the selected import under review like any other
// imported_command_review item.
func TestImportBackstopKeepsThePreviewUnderReview(t *testing.T) {
	options, _ := newGuidedSetupReviewFixture(t)
	options.ImportCandidate = "github-actions:.github/workflows/ci.yml:test"
	writeFileForRepoMapTest(t, ".github/workflows/ci.yml", "on: [push, pull_request]\npermissions:\n  contents: write\njobs:\n  test:\n    runs-on: ubuntu-latest\n    steps:\n      - uses: actions/checkout@v4\n      - run: go test ./...\n      - run: poetry publish\n")
	report, err := buildSetupReport(options)
	if err != nil {
		t.Fatal(err)
	}
	environment := report.Environment
	if environment.Status != "review_required" || len(environment.Unresolved) != 1 || environment.Unresolved[0].Subject != "publishing" ||
		!strings.Contains(report.ProposedConfig, "poetry publish") || !strings.Contains(report.ProposedConfig, "Import review: Ready CI leaves out only the publish commands it recognises literally") {
		t.Fatalf("environment = %+v\n%s", environment, report.ProposedConfig)
	}
}
