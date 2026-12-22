package main

import (
	"encoding/json"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"reflect"
	"strconv"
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
		"poetry publish":                        true,
		"poetry publish --build":                true,
		"twine upload dist/*":                   true,
		"python -m twine upload dist/*":         true,
		"bundle exec rake test release":         true,
		"npm run publish":                       false,
		"pnpm test --reporter publish":          false,
		// Words after -- belong to the script the command runs.
		"npm --silent test -- publish": false,
		"poetry build":                 false,
		"twine check dist/*":           false,
		// A nested shell is not read.
		`bash -c "npm publish"`: false,
	} {
		if review := reviewWorkflowStep(command, false); review.publishes != want || !want && review.refused != "" {
			t.Errorf("reviewWorkflowStep(%q): publishes = %v, refused = %q, want publishes %v", command, review.publishes, review.refused, want)
		}
	}
	// Past an option the subcommand is a guess: the option may take the next
	// word as its value. The command is neither left out nor imported.
	for _, command := range []string{
		"pnpm -r publish --no-git-checks",
		"npm --access public publish",
		"pnpm --filter ./pkg publish",
		"docker --config /tmp/cfg push img",
		"pnpm -r test publish",
		"yarn --silent test publish",
	} {
		if review := reviewWorkflowStep(command, false); review.publishes || !strings.Contains(review.refused, "may publish") {
			t.Errorf("reviewWorkflowStep(%q): publishes = %v, refused = %q, want an uncertain refusal", command, review.publishes, review.refused)
		}
	}
	// A task runner takes several tasks in one command. The publishing task
	// cannot be left out without the others, so the command is mixed.
	// Maven's deploy phase runs every phase before it, tests included, so it
	// is never a command that only publishes.
	const together, lifecycle = "together with other commands", "Maven's deploy phase"
	for command, want := range map[string]string{
		"./gradlew check publish":                    together,
		"./gradlew --no-daemon build publishPlugins": together,
		"bundle exec rake test release":              together,
		"rake spec release:rubygem_push":             together,
		"mvn verify deploy:deploy-file -Dfile=a.jar": together,
		"mvn -B deploy":                              lifecycle,
		"mvn clean verify deploy":                    lifecycle,
		"mvn -B -ntp deploy -DskipTests":             lifecycle,
		"mvn -B deploy -s settings.xml -P release":   lifecycle,
		"mvn --settings ci/settings.xml deploy":      lifecycle,
		"./gradlew publish":                          "",
		"./gradlew publish --no-daemon -Pversion=1":  "",
		"mvn deploy:deploy-file -Dfile=a.jar":        "",
		"mvn -s deploy deploy:deploy-file":           "",
		"bundle exec rake release":                   "",
		"rake release[remote] VERSION=1.2":           "",
	} {
		review := reviewWorkflowStep(command, false)
		if !review.publishes || (want == "") != (review.refused == "") || !strings.Contains(review.refused, want) {
			t.Errorf("reviewWorkflowStep(%q): publishes = %v, refused = %q, want %q", command, review.publishes, review.refused, want)
		}
	}
}

// Shell that setup cannot vouch for is carried as written with one review
// item. It makes the preview review_required; it does not refuse the import.
func TestImportCarriesShellStepsAsWrittenWithAReviewItem(t *testing.T) {
	for _, tc := range []struct{ name, steps, step, carried, subject, detail string }{
		{"pipeline", "      - run: go test ./... 2>&1 | tee test.log\n", "0", "bash -e -c 'go test ./... 2>&1 | tee test.log'", "pipeline", "pipefail"},
		{"redirect", "      - run: go test ./... > test.log\n", "0", "bash -e -c 'go test ./... > test.log'", "redirect", "missing from the run log"},
		{"sudo", "      - run: sudo apt-get install -y libfoo\n      - run: go test ./...\n", "0", "bash -e -c 'sudo apt-get install -y libfoo'", "sudo", "only a check with docker: true has"},
		{"docker", "      - run: go test ./...\n      - run: docker compose up -d\n", "1", "bash -e -c 'docker compose up -d'", "docker", "docker: true"},
		// A script handed to another shell is not read, so its pipeline and
		// any publish command in it go unseen. The step says so once.
		{"nested shell", "      - run: bash -c \"go test ./... | tee test.log\"\n", "0", `bash -e -c 'bash -c "go test ./... | tee test.log"'`, "nested-shell", "setup does not read that script"},
		{"nested shell after options", "      - run: timeout 5m sh -euc \"npm publish\"\n      - run: go test ./...\n", "0", `bash -e -c 'timeout 5m sh -euc "npm publish"'`, "nested-shell", "setup does not read that script"},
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
			if len(review) != 1 || review[0].Subject != tc.subject || review[0].Source != "checks.test.steps["+tc.step+"]" || review[0].Check != "test" ||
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
			index, _ := strconv.Atoi(tc.step)
			if steps := cfg.Checks["test"].Steps; len(steps) <= index || steps[index].Command != tc.carried || !strings.Contains(template, review[0].Note()) {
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
		"words after --":        "      - run: npm ci\n      - run: npm --silent test -- publish\n",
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
		if !strings.Contains(report.ProposedConfig, "Import review: step 1 (step-1) of checks.test ") {
			t.Fatalf("%q: the generated configuration does not carry the review note:\n%s", steps, report.ProposedConfig)
		}
	}
	// The items are read from the check's own commands, so a saved check
	// reports what its proposal reported.
	report := preview("      - run: go test ./... 2>&1 | tee test.log\n")
	saved := options
	saved.ImportCandidate = ""
	later := func(config string) setupEnvironmentReport {
		t.Helper()
		writeFileForRepoMapTest(t, ".readyci.yml", config)
		report, err := buildSetupReport(saved)
		if err != nil || report.Check != "test" || report.Environment == nil {
			t.Fatalf("saved check: %v %+v", err, report)
		}
		return *report.Environment
	}
	unchanged := func(name string, environment setupEnvironmentReport) {
		t.Helper()
		if environment.Status != "review_required" || !reflect.DeepEqual(environment.Unresolved, report.Environment.Unresolved) {
			t.Fatalf("%s: the pipeline item was lost or changed: %+v", name, environment)
		}
	}
	unchanged("saved as proposed", later(report.ProposedConfig))
	const carried = "bash -e -c 'go test ./... 2>&1 | tee test.log'"
	edit := func(old, new string) string {
		t.Helper()
		if !strings.Contains(report.ProposedConfig, old) {
			t.Fatalf("the proposal lacks %q:\n%s", old, report.ProposedConfig)
		}
		return strings.Replace(report.ProposedConfig, old, new, 1)
	}
	// An edit that leaves the pipe unprotected does not answer the item.
	unchanged("step environment edited", later(edit(`CI: "true"`, `CI: "1"`)))
	// Protecting or removing the pipe does.
	for name, command := range map[string]string{
		"pipefail by the shell": "bash -eo pipefail -c 'go test ./... 2>&1 | tee test.log'",
		"pipefail in the step":  `bash -e -c 'set -o pipefail; go test ./... 2>&1 | tee test.log'`,
		"command replaced":      "go test ./...",
	} {
		if environment := later(edit(carried, command)); environment.Status != "ready" || len(environment.Unresolved) != 0 {
			t.Fatalf("%s: the answered item is still reported: %+v", name, environment)
		}
	}
	// A command the owner wrote is read the same way.
	if environment := later(edit(carried, "go test ./... | tee other.log")); len(environment.Unresolved) != 1 || environment.Unresolved[0].Subject != "pipeline" {
		t.Fatalf("hand-written pipeline: %+v", environment)
	}
	// The saved check runs its own commands whatever the workflow does later:
	// another step is added, the piped step changes, the job is removed.
	writeFileForRepoMapTest(t, ".readyci.yml", report.ProposedConfig)
	for name, steps := range map[string]string{
		"unrelated upstream step": "      - run: echo unrelated\n      - run: go test ./... 2>&1 | tee test.log\n",
		"upstream step changed":   "      - run: go test ./... 2>&1 | tee other.log\n",
	} {
		writeFileForRepoMapTest(t, ".github/workflows/ci.yml", importAnnotationWorkflow(steps))
		moved, err := buildSetupReport(saved)
		if err != nil || moved.Environment == nil {
			t.Fatalf("%s: %v", name, err)
		}
		unchanged(name, *moved.Environment)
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
	const lifecycle = "runs Maven's deploy phase, which builds and tests before it publishes, and is not translated; write the check by hand from the listed steps with a phase that stops before deploy, such as verify"
	const uncertain = "may publish: a publishing subcommand follows options that setup does not interpret. It is not translated; write the check by hand from the listed steps and leave the command out if it publishes"
	for name, tc := range map[string]struct {
		steps   string
		line    int
		publish string
		reason  string
	}{
		"tests then a guarded publish": {"      - run: go mod download\n      - run: |\n          go test ./...\n          if [ \"$GITHUB_REF_TYPE\" = tag ]; then npm publish; fi\n", 9, "npm publish", reason},
		"one line":                     {"      - run: go test ./... && npm publish\n", 7, "npm publish", reason},
		"directory change":             {"      - run: go test ./...\n      - run: cd pkg && npm publish\n", 8, "npm publish", reason},
		// One command, several tasks: leaving it out would drop the tests.
		"gradle tasks": {"      - run: java -version\n      - run: ./gradlew check publish\n", 8, "./gradlew check publish", reason},
		"rake tasks":   {"      - run: ruby --version\n      - run: bundle exec rake test release\n", 8, "bundle exec rake test release", reason},
		// The deploy phase tests by itself, with or without other phases.
		"maven phases":       {"      - run: java -version\n      - run: mvn clean verify deploy\n", 8, "mvn clean verify deploy", lifecycle},
		"maven deploy alone": {"      - run: java -version\n      - run: mvn -B deploy\n", 8, "mvn -B deploy", lifecycle},
		// The word after an option is its value or the subcommand.
		"test argument or subcommand": {"      - run: pnpm install\n      - run: pnpm -r test publish\n", 8, "pnpm -r test publish", uncertain},
		"option before publish":       {"      - run: go test ./...\n      - run: npm --access public publish\n", 8, "npm --access public publish", uncertain},
	} {
		t.Run(name, func(t *testing.T) {
			candidate := importAnnotationCandidate(t, t.TempDir(), tc.steps)
			want := fmt.Sprintf("the run step on line %d %s", tc.line, tc.reason)
			if !containsString(candidate.Unsupported, want) {
				t.Fatalf("unsupported = %q, want %q", candidate.Unsupported, want)
			}
			// Every step stays listed for the hand-written check.
			if listed := strings.Count(tc.steps, "- run:"); len(candidate.RunSteps) != listed || !strings.Contains(candidate.Command, tc.publish) {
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
	// A word after -- is an argument of the script, so the tests are imported.
	candidate = importAnnotationCandidate(t, t.TempDir(), "      - run: npm ci\n      - run: npm --silent test -- publish\n")
	if len(candidate.Unsupported) != 0 || len(candidate.RunSteps) != 2 || candidate.RunSteps[1].Command != "npm --silent test -- publish" {
		t.Fatalf("test argument named publish: %+v", candidate)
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
		// Only a set command that always runs protects the pipeline.
		"(set -euo pipefail; echo preparing)\ngo test ./... | tee test.log":                  true,
		"if [ -n \"$DEBUG\" ]; then set -o pipefail; fi\ngo test ./... | tee test.log":       true,
		"strict() { set -o pipefail; }\ngo test ./... | tee test.log":                        true,
		"set -o pipefail\nif [ -n \"$LAX\" ]; then set +o pipefail; fi\ngo test ./... | tee": true,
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
	// Only a script given with -c is a nested shell; a script file is not.
	for command, want := range map[string]bool{
		`bash -c "go test ./..."`:              true,
		`sh -ec 'go test ./...'`:               true,
		`bash -o pipefail -c 'go test ./...'`:  true,
		`env CI=1 bash -c "$SCRIPT"`:           true,
		"bash scripts/test.sh":                 false,
		"bash -eo pipefail scripts/test.sh -c": false,
		"go test ./... -c":                     false,
	} {
		if got := reviewWorkflowStep(command, false).nested; got != want {
			t.Errorf("reviewWorkflowStep(%q).nested = %v, want %v", command, got, want)
		}
	}
	if candidate := importAnnotationCandidate(t, t.TempDir(), "      - run: go test ./... | tee pipefail.log\n        shell: bash\n"); len(candidate.Unresolved) != 0 {
		t.Fatalf("shell: bash runs with pipefail: %+v", candidate.Unresolved)
	}
	// The step can turn off what its shell turned on.
	for _, run := range []string{"set +o pipefail\n          go test ./... | tee test.log", "if [ -n \"$LAX\" ]; then set +o pipefail; fi\n          go test ./... | tee test.log"} {
		candidate := importAnnotationCandidate(t, t.TempDir(), "      - shell: bash\n        run: |\n          "+run+"\n")
		if len(candidate.Unresolved) != 1 || candidate.Unresolved[0].Subject != "pipeline" {
			t.Fatalf("%q under shell: bash: %+v", run, candidate.Unresolved)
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
		`bash -c "npm publish"`,
		"npx semantic-release",
		"hatch publish",
		"./scripts/publish.sh",
		"uv publish",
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
	writeFileForRepoMapTest(t, ".github/workflows/ci.yml", "on: [push, pull_request]\npermissions:\n  contents: write\njobs:\n  test:\n    runs-on: ubuntu-latest\n    steps:\n      - uses: actions/checkout@v4\n      - run: go test ./...\n      - run: uv publish\n")
	report, err := buildSetupReport(options)
	if err != nil {
		t.Fatal(err)
	}
	environment := report.Environment
	if environment.Status != "review_required" || len(environment.Unresolved) != 1 || environment.Unresolved[0].Subject != "publishing" ||
		!strings.Contains(report.ProposedConfig, "uv publish") || !strings.Contains(report.ProposedConfig, "Import review: Ready CI leaves out only the publish commands it recognises literally") {
		t.Fatalf("environment = %+v\n%s", environment, report.ProposedConfig)
	}
}

// A check that runs Docker has sudo on the runner, so a sudo step there needs
// no review. One in a job container does, and so does a command that needs
// root without sudo.
func TestSudoStepNeedsReviewOnlyWithoutDocker(t *testing.T) {
	steps := []config.StepConfig{{Command: "sudo apt-get install -y libfoo"}}
	if items := setupCheckCommandReview("test", "", steps, true, false); len(items) != 0 {
		t.Fatalf("a sudo step in a Docker check has review items: %+v", items)
	}
	items := setupCheckCommandReview("test", "", steps, false, false)
	if len(items) != 1 || items[0].Subject != "sudo" || !strings.Contains(items[0].Detail, "docker: true") {
		t.Fatalf("a sudo step without Docker has review items %+v", items)
	}
	// A job container needs Docker, but its commands run inside the image.
	items = setupCheckCommandReview("test", "", steps, true, true)
	if len(items) != 1 || items[0].Subject != "sudo" || !strings.Contains(items[0].Detail, "runner's sudo does not reach") {
		t.Fatalf("a sudo step in a job container has review items %+v", items)
	}
	items = setupCheckCommandReview("test", "", []config.StepConfig{{Command: "mount -t tmpfs none /mnt"}}, true, false)
	if len(items) != 1 || items[0].Subject != "mount" || !strings.Contains(items[0].Detail, "needs root") {
		t.Fatalf("a mount step has review items %+v", items)
	}
}
