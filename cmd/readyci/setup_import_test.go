package main

import (
	"bytes"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"testing"

	"github.com/DeanStr/readyci-cli/pkg/config"
)

func TestGuidedSetupImportsSelectedMakeCommand(t *testing.T) {
	options, runs := newGuidedSetupReviewFixture(t)
	if err := os.WriteFile("Makefile", []byte("unit:\n\tgo test ./...\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	options.ImportSource = "make"
	options.ImportCandidate = "make:Makefile:unit"
	var output bytes.Buffer
	if err := guidedSetup(options, strings.NewReader("y\ny\n"), &output, false); err != nil {
		t.Fatal(err)
	}
	cfg, _, err := config.LoadProjectConfig(".")
	if err != nil {
		t.Fatal(err)
	}
	if len(cfg.Checks) != 1 || cfg.Checks["unit"].Command != "make -f Makefile -- unit" || runs.Load() != 1 {
		t.Fatalf("checks=%+v runs=%d", cfg.Checks, runs.Load())
	}
	if !strings.Contains(output.String(), "Review:") || !strings.Contains(output.String(), "network:") {
		t.Fatal("requirements or network preview missing")
	}
}

func TestSetupImportPreviewDoesNotWriteOrExecute(t *testing.T) {
	options, runs := newGuidedSetupReviewFixture(t)
	if err := os.WriteFile("Makefile", []byte("unit:\n\tgo test ./...\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	options.ImportSource = "make"
	report, err := buildSetupReport(options)
	if err != nil {
		t.Fatal(err)
	}
	if len(report.ImportCandidates) != 1 || report.ImportCandidates[0].ID != "make:Makefile:unit" {
		t.Fatalf("candidates=%+v", report.ImportCandidates)
	}
	if _, err := os.Stat(".readyci.yml"); !os.IsNotExist(err) || runs.Load() != 0 {
		t.Fatal("preview caused a mutation")
	}
	if err := guidedSetup(options, strings.NewReader(""), io.Discard, true); err == nil {
		t.Fatal("automation silently selected an imported command")
	}
}

func TestSetupBlocksUntranslatedWorkflowRequirements(t *testing.T) {
	options, runs := newGuidedSetupReviewFixture(t)
	path := filepath.Join(".github", "workflows", "ci.yml")
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	workflow := "jobs:\n  test:\n    runs-on: ubuntu-latest\n    services:\n      postgres:\n        image: postgres:16\n    steps:\n      - run: go test ./...\n"
	if err := os.WriteFile(path, []byte(workflow), 0o644); err != nil {
		t.Fatal(err)
	}
	options.ImportSource = "github-actions"
	options.ImportCandidate = "github-actions:.github/workflows/ci.yml:test"
	if err := guidedSetup(options, strings.NewReader(""), io.Discard, true); err == nil || !strings.Contains(err.Error(), "service topology") {
		t.Fatalf("error=%v", err)
	}
	if _, err := os.Stat(".readyci.yml"); !os.IsNotExist(err) || runs.Load() != 0 {
		t.Fatal("unsupported import wrote or executed")
	}
}

func TestSetupRejectsImportExecutionWithoutSavingSelection(t *testing.T) {
	for _, args := range [][]string{{"--import", "make", "--run"}, {"--candidate", "make:Makefile:unit", "--run"}, {"--import", "make", "--write-config"}} {
		if err := setupCommand(args); err == nil {
			t.Fatalf("accepted ambiguous import action: %v", args)
		}
	}
}

func TestSetupImportDoesNotReadSymlinkedSources(t *testing.T) {
	repo := chdirCLITestRepo(t, "import-symlinks")
	external := filepath.Join(t.TempDir(), "source")
	if err := os.WriteFile(external, []byte("test:\n\tgo test ./...\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(external, filepath.Join(repo, "Makefile")); err != nil {
		t.Skip(err)
	}
	if candidates := setupImportCandidates(repo, "make"); len(candidates) != 0 {
		t.Fatal("symlinked Makefile was imported")
	}
	workflowRoot := filepath.Join(repo, ".github", "workflows")
	if err := os.MkdirAll(workflowRoot, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(external, []byte("jobs:\n  test:\n    runs-on: ubuntu-latest\n    steps:\n      - run: go test ./...\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(external, filepath.Join(workflowRoot, "ci.yml")); err != nil {
		t.Fatal(err)
	}
	if candidates := setupImportCandidates(repo, "github-actions"); len(candidates) != 0 {
		t.Fatal("symlinked workflow was imported")
	}
}

func TestImportedStepsPreserveIndependentShellsAndFailures(t *testing.T) {
	t.Setenv("CI", "false")
	for _, tc := range []struct {
		commands []string
		want     string
		fails    bool
	}{
		{[]string{"export STEP_LOCAL=value\nprintf first # a trailing comment", `printf "${STEP_LOCAL:-unset}"`}, "firstunset", false},
		{[]string{"false\nprintf should-not-run", "printf later"}, "", true},
		{[]string{"false | true", "printf later"}, "", true},
		{[]string{`if [ "${CI:-}" = true ]; then printf executed; fi`}, "executed", false},
		{[]string{`test "$CI" = true; export CI=false`, `printf "$CI"`}, "true", false},
	} {
		var steps []repoWorkflowRunStep
		for _, command := range tc.commands {
			steps = append(steps, repoWorkflowRunStep{Command: command, Shell: "bash"})
		}
		cmd := exec.Command("bash", "-c", joinImportedSteps(steps))
		output, err := cmd.CombinedOutput()
		if (err != nil) != tc.fails || string(output) != tc.want {
			t.Fatalf("output=%q err=%v", output, err)
		}
	}
}

func TestImportedWorkflowMissingWorkingDirectoryStopsAllCommands(t *testing.T) {
	command := commandWithWorkingDirectory("printf first\nprintf second", filepath.Join(t.TempDir(), "missing"))
	output, err := exec.Command("bash", "-c", joinImportedSteps([]repoWorkflowRunStep{{Command: command}})).CombinedOutput()
	if err == nil || strings.Contains(string(output), "first") || strings.Contains(string(output), "second") {
		t.Fatalf("commands ran outside the requested directory: output=%q err=%v", output, err)
	}
}

func TestImportedMakeCommandUsesSelectedFile(t *testing.T) {
	repo := t.TempDir()
	for name, content := range map[string]string{"Makefile": "test:\n\t@printf selected\n", "GNUmakefile": "test:\n\t@printf other\n"} {
		if err := os.WriteFile(filepath.Join(repo, name), []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	for _, candidate := range setupImportCandidates(repo, "make") {
		if candidate.ID != "make:Makefile:test" {
			continue
		}
		cmd := exec.Command("bash", "-c", candidate.Command)
		cmd.Dir = repo
		output, err := cmd.CombinedOutput()
		if err != nil || string(output) != "selected" {
			t.Fatalf("selected a different Makefile: output=%q err=%v", output, err)
		}
		return
	}
	t.Fatal("selected Makefile was not discovered")
}

func TestWorkflowImportBlocksDynamicUbuntuRunner(t *testing.T) {
	_, unsupported := workflowImportRequirements(repoWorkflowYAML{}, repoWorkflowJobYAML{RunsOn: "ubuntu-${{ vars.VERSION }}"})
	if len(unsupported) == 0 {
		t.Fatal("dynamic runner requirements were silently accepted")
	}
}

func TestWorkflowImportUsesEffectiveRunDefaults(t *testing.T) {
	for _, tc := range []struct {
		name, jobDefaults, stepDefaults string
		unsupported                     bool
	}{
		{name: "job overrides workflow", jobDefaults: "    defaults:\n      run:\n        shell: bash\n        working-directory: cli\n"},
		{name: "step overrides workflow", stepDefaults: "        shell: bash\n        working-directory: cli\n"},
		{name: "step overrides job", jobDefaults: "    defaults:\n      run:\n        shell: sh\n        working-directory: job-directory\n", stepDefaults: "        shell: bash\n        working-directory: cli\n"},
		{name: "effective custom shell", stepDefaults: "        working-directory: cli\n", unsupported: true},
		{name: "effective dynamic directory", jobDefaults: "    defaults:\n      run:\n        working-directory: ${{ vars.JOB_DIR }}\n", stepDefaults: "        shell: bash\n", unsupported: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			repo := t.TempDir()
			workflow := "defaults:\n  run:\n    shell: pwsh\n    working-directory: workflow-directory\njobs:\n  test:\n    runs-on: ubuntu-latest\n" + tc.jobDefaults + "    steps:\n      - run: cat probe.txt\n" + tc.stepDefaults
			writeFileForRepoMapTest(t, filepath.Join(repo, ".github", "workflows", "test.yml"), workflow)
			writeFileForRepoMapTest(t, filepath.Join(repo, "cli", "probe.txt"), "selected")
			candidates := setupImportCandidates(repo, "github-actions")
			if len(candidates) != 1 || (len(candidates[0].Unsupported) > 0) != tc.unsupported {
				t.Fatalf("candidates=%+v", candidates)
			}
			if !tc.unsupported {
				cmd := exec.Command("bash", "-c", candidates[0].Command)
				cmd.Dir = repo
				output, err := cmd.CombinedOutput()
				if err != nil || string(output) != "selected" {
					t.Fatalf("effective directory was not preserved: output=%q err=%v", output, err)
				}
			}
		})
	}
}

func TestWorkflowImportExcludesDirectoryWrappedOperationalCommands(t *testing.T) {
	for _, command := range []string{"bash -c 'npm publish'", "sh -c 'gh release upload v1 dist'", "npm publish", "cargo publish", "docker push image", "terraform apply", "gh release create v1", "export VERSION=1\nnpm publish", "npm test"} {
		t.Run(command, func(t *testing.T) {
			repo := t.TempDir()
			workflow := "jobs:\n  test:\n    runs-on: ubuntu-latest\n    defaults:\n      run:\n        working-directory: web\n    steps:\n      - run: |\n          " + strings.ReplaceAll(command, "\n", "\n          ") + "\n"
			writeFileForRepoMapTest(t, filepath.Join(repo, ".github", "workflows", "ci.yml"), workflow)
			candidates := setupImportCandidates(repo, "github-actions")
			want := 0
			if command == "npm test" {
				want = 1
			}
			if len(candidates) != want {
				t.Fatalf("candidates=%+v, want %d", candidates, want)
			}
		})
	}
}

func TestWorkflowImportBlocksPNPMActionDependencyInstallation(t *testing.T) {
	for _, tc := range []struct {
		input       string
		unsupported bool
	}{
		{"", false}, {"false", false}, {"null", false}, {"'false'", false}, {"'null'", false},
		{"true", true}, {"'true'", true}, {"'{ recursive: true }'", true},
		{"'[{ cwd: web }]'", true}, {"[{ cwd: web }]", true}, {"${{ vars.INSTALL }}", true},
	} {
		t.Run(tc.input, func(t *testing.T) {
			repo := t.TempDir()
			install := ""
			if tc.input != "" {
				install = "          run_install: " + tc.input + "\n"
			}
			workflow := "jobs:\n  test:\n    runs-on: ubuntu-latest\n    steps:\n      - uses: pnpm/action-setup@v4\n        with:\n          version: 10\n" + install + "      - run: pnpm test\n"
			writeFileForRepoMapTest(t, filepath.Join(repo, ".github", "workflows", "ci.yml"), workflow)
			candidates := setupImportCandidates(repo, "github-actions")
			if len(candidates) != 1 {
				t.Fatalf("candidates=%+v", candidates)
			}
			_, err := selectSetupImport(candidates[0].ID, candidates)
			if (err != nil) != tc.unsupported || tc.unsupported && !strings.Contains(err.Error(), "run_install") {
				t.Fatalf("dependency installation was not disclosed: candidates=%+v err=%v", candidates, err)
			}
		})
	}
}

func TestWorkflowImportSkipsCoverageUploads(t *testing.T) {
	repo := t.TempDir()
	workflow := "jobs:\n  test:\n    runs-on: ubuntu-latest\n    steps:\n" +
		"      - uses: actions/checkout@v4\n" +
		"      - run: go test ./...\n" +
		"      - uses: codecov/codecov-action@v5\n        env:\n          CODECOV_ENV: x\n        with:\n          token: ${{ secrets.CODECOV_TOKEN }}\n          files: ./coverage.out\n" +
		"      - uses: coverallsapp/github-action@v2\n        if: always()\n        with:\n          github-token: ${{ secrets.GITHUB_TOKEN }}\n"
	writeFileForRepoMapTest(t, filepath.Join(repo, ".github", "workflows", "ci.yml"), workflow)
	candidates := setupImportCandidates(repo, "github-actions")
	if len(candidates) != 1 {
		t.Fatalf("candidates=%+v", candidates)
	}
	candidate := candidates[0]
	if _, err := selectSetupImport(candidate.ID, []repoImportCandidate{candidate}); err != nil || len(candidate.AutomaticUnsupported) != 0 {
		t.Fatalf("coverage uploads blocked the import: candidate=%+v err=%v", candidate, err)
	}
	if len(candidate.RunSteps) != 1 || candidate.RunSteps[0].Command != "go test ./..." {
		t.Fatalf("coverage uploads changed the imported steps: %+v", candidate.RunSteps)
	}
	requirements := strings.Join(candidate.Requirements, "\n")
	for _, action := range []string{"codecov/codecov-action", "coverallsapp/github-action"} {
		if !strings.Contains(requirements, "("+action+") uploads coverage") {
			t.Fatalf("skipped %s upload was not disclosed: %q", action, requirements)
		}
	}
}

func TestWorkflowImportTranslatesCorepackEnable(t *testing.T) {
	for _, tc := range []struct {
		name, step, unsupported string
		steps                   int
	}{
		{name: "alone", step: "corepack enable", steps: 1},
		{name: "named managers", step: "corepack enable pnpm yarn", steps: 1},
		{name: "combined", step: "corepack enable && pnpm install", steps: 2, unsupported: "corepack enable combined with other commands"},
		{name: "other corepack command", step: "corepack prepare pnpm@10 --activate", steps: 2},
	} {
		t.Run(tc.name, func(t *testing.T) {
			repo := t.TempDir()
			workflow := "jobs:\n  test:\n    runs-on: ubuntu-latest\n    steps:\n      - run: " + tc.step + "\n      - run: pnpm vitest\n"
			writeFileForRepoMapTest(t, filepath.Join(repo, ".github", "workflows", "ci.yml"), workflow)
			candidates := setupImportCandidates(repo, "github-actions")
			if len(candidates) != 1 {
				t.Fatalf("candidates=%+v", candidates)
			}
			candidate := candidates[0]
			if len(candidate.RunSteps) != tc.steps {
				t.Fatalf("run steps=%+v, want %d", candidate.RunSteps, tc.steps)
			}
			_, err := selectSetupImport(candidate.ID, []repoImportCandidate{candidate})
			if tc.unsupported != "" {
				if err == nil || !strings.Contains(err.Error(), tc.unsupported) {
					t.Fatalf("combined corepack enable was not disclosed: %v", err)
				}
				return
			}
			if err != nil {
				t.Fatalf("candidate=%+v err=%v", candidate, err)
			}
			if tc.steps == 1 && !strings.Contains(strings.Join(candidate.Requirements, "\n"), "corepack enable is not executed") {
				t.Fatalf("skipped corepack enable was not disclosed: %+v", candidate.Requirements)
			}
		})
	}
}

func TestWorkflowImportTranslatesSetupJup(t *testing.T) {
	for _, tc := range []struct {
		name, with, lockfile, prepare, unsupported string
		noPackage                                  bool
	}{
		{name: "pnpm", lockfile: "pnpm-lock.yaml", prepare: "pnpm install --frozen-lockfile"},
		{name: "npm", lockfile: "package-lock.json", prepare: "npm ci"},
		{name: "yarn", lockfile: "yarn.lock", prepare: nodeYarnFrozenInstall},
		{name: "reviewed inputs", with: "          install: true\n          working-directory: .\n          package-managers: pnpm\n          cache: false\n", lockfile: "pnpm-lock.yaml", prepare: "pnpm install --frozen-lockfile"},
		{name: "no install", with: "          install: false\n", lockfile: "pnpm-lock.yaml"},
		{name: "install arguments", with: "          install: --prod\n", lockfile: "pnpm-lock.yaml", unsupported: "input install"},
		{name: "node selector", with: "          node-version: 22\n", lockfile: "pnpm-lock.yaml", prepare: "pnpm install --frozen-lockfile", unsupported: "input node-version"},
		{name: "other directory", with: "          working-directory: web\n", lockfile: "pnpm-lock.yaml", prepare: "pnpm install --frozen-lockfile", unsupported: "input working-directory"},
		{name: "no package", noPackage: true, unsupported: "requires a root package.json"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			repo := t.TempDir()
			with := ""
			if tc.with != "" {
				with = "        with:\n" + tc.with
			}
			workflow := "jobs:\n  tests:\n    runs-on: ubuntu-latest\n    steps:\n      - uses: actions/checkout@v4\n      - uses: unjs/setup-jup@v1\n" + with + "      - run: pnpm build\n      - run: pnpm vitest --coverage\n"
			writeFileForRepoMapTest(t, filepath.Join(repo, ".github", "workflows", "ci.yml"), workflow)
			if !tc.noPackage {
				writeFileForRepoMapTest(t, filepath.Join(repo, "package.json"), `{"scripts":{"build":"obuild"},"devDependencies":{"vitest":"4.0.0"}}`)
				writeFileForRepoMapTest(t, filepath.Join(repo, tc.lockfile), "")
			}
			candidates := setupImportCandidates(repo, "github-actions")
			if len(candidates) != 1 {
				t.Fatalf("candidates=%+v", candidates)
			}
			candidate := candidates[0]
			if got := strings.Join(candidate.Prepare, "\n"); got != tc.prepare {
				t.Fatalf("prepare=%q want %q", got, tc.prepare)
			}
			_, err := selectSetupImport(candidate.ID, []repoImportCandidate{candidate})
			if tc.unsupported != "" {
				if err == nil || !strings.Contains(err.Error(), tc.unsupported) {
					t.Fatalf("untranslated setup-jup use was not disclosed: candidate=%+v err=%v", candidate, err)
				}
				return
			}
			if err != nil || len(candidate.AutomaticUnsupported) != 0 || !containsString(candidate.Runtimes, "node") {
				t.Fatalf("setup-jup was not translated: candidate=%+v err=%v", candidate, err)
			}
			template := setupImportedTemplateForRoot(repo, setupOptions{}, "p", candidate)
			if tc.prepare != "" && !strings.Contains(template, "    prepare:\n      - "+strconv.Quote(tc.prepare)+"\n") {
				t.Fatalf("template does not prepare dependencies:\n%s", template)
			}
			if tc.prepare == "" && strings.Contains(template, "prepare:") {
				t.Fatalf("install: false still prepares dependencies:\n%s", template)
			}
		})
	}
}

func TestSetupRubyPublishIsNotVerification(t *testing.T) {
	for _, extra := range []string{
		"",
		`eval "npm run build && npm publish"`,
		`npm exec -c 'npm run build && npm publish'`,
		`npm exec -- bash -c 'cd dist && npm publish'`,
		`dash -c 'cd dist && npm publish'`,
		`zsh -lc 'gem push pkg/example.gem'`,
		`npm x -- sh -c 'gem push pkg/example.gem'`,
		`npx --package example -- bash -c 'npm publish'`,
		`pnpm exec bash -c 'cd dist && npm publish'`,
		`trap 'cd dist && npm publish; echo done' EXIT`,
		`trap -- 'gem push pkg/example.gem' EXIT`,
		"npm --tag next publish",
		"pnpm -r publish",
		"corepack yarn npm publish",
		"yarn workspace lib npm publish --access public",
		"yarn workspaces foreach -A npm publish",
		"corepack pnpm -r publish",
		"pnpm recursive publish",
		"pnpm multi publish",
		"pnpm m --filter web publish",
		"npm --workspace packages/app publish",
		"yarn --cwd lib publish",
		`npm x --call='npm publish'`,
		`npx --call 'gem push pkg/example.gem'`,
		`eval -- 'bundle exec' 'rake release'`,
		"gem -C pkg push ./*.gem",
		"gem exec rake release",
		"gem -C pkg ex -- rake release",
		"gem exe --conservative rake release",
		"gem -C pkg pu example.gem",
		"gem -C pkg yank example -v 1.0",
		"gem pu pkg/example.gem",
		"gem ya example -v 1.0",
		"npm pub",
		"npm --workspace web pu",
		"npm unp example",
		"gem push pkg/example.gem",
		"exec gem push pkg/example.gem",
		"sudo -n gem push pkg/example.gem",
		"sudo -u deploy bundle exec rake release",
		"/usr/bin/env gem push pkg/example.gem",
		"/bin/env CI=true bundle exec rake release",
		"timeout 60s gem push pkg/example.gem",
		"timeout --foreground -k 10s --signal TERM 1m bundle exec rake release",
		"bundle exec timeout --kill-after=5s 60s gem push pkg/example.gem",
		"exec -a ruby bundle exec rake release",
		"ruby -S gem push pkg/example.gem",
		"ruby bin/rake release",
		"bundle exec ruby -Ilib ./bin/rake release",
		"ruby -- bin/gem push pkg/example.gem",
		"ruby -w -S gem push pkg/example.gem",
		"ruby -I lib -r rubygems -S gem push pkg/example.gem",
		"ruby -S -w rake release",
		`bash -c "gem push $artifact"`,
		`bundle exec sh -ec "gem push $artifact"`,
		"bash -c 'gem push pkg/example.gem'",
		"bash --login -c 'bundle exec rake release'",
		"bash -eu -c 'gem push pkg/example.gem'",
		"bash -euo pipefail -c 'gem push pkg/example.gem'",
		"bash -euc 'gem push pkg/example.gem'",
		"bash -c -e 'gem push pkg/example.gem'",
		"bash -c -euo pipefail -- 'gem push pkg/example.gem'",
		"/bin/sh -c 'gem push pkg/example.gem'",
		"bundle exec bash -c 'gem push pkg/example.gem'",
		"bundle exec env sh -c 'bundle exec rake release'",
		"bundle exec ruby -S rake release",
		"bundle exec rake release",
		"bundle e rake release",
		"ls pkg/*.gem | xargs -n 1 gem push",
		"result=$(gem push pkg/example.gem)",
		"echo \"$(bundle exec rake release)\"",
		"output=`gem push pkg/example.gem`",
		`find pkg -name '*.gem' -exec gem push {} \;`,
		`find pkg -exec echo {} \; -execdir bundle exec gem push {} +`,
		"find pkg -print0 | xargs -0n 1 gem push",
		"find pkg -print0 | xargs -0 -P2 -I{} bundle exec gem push {}",
		"xargs --max-args=1 -- sh -c 'rake release'",
		"bundle ex rake release",
		"bundler exe gem push pkg/example.gem",
		"bundle exec --gemfile=Gemfile.ci rake release",
		"bundle exec --gemfile Gemfile.ci -- rake release",
		"bundle exec --keep-file-descriptors gem push pkg/example.gem",
		"bundle _2.6.9_ exec rake release",
		"bundler _2.6.9_ exec gem push pkg/example.gem",
		"bundle exec rake release:source_control_push",
		`bundle exec rake "release[$REMOTE]"`,
		"gem yank example -v 1.0",
	} {
		root := t.TempDir()
		workflow := `jobs:
  build:
    runs-on: ubuntu-latest
    steps:
      - uses: ruby/setup-ruby@v1
        with: {ruby-version: '3.4.6'}
      - run: bundle exec rspec
`
		if extra != "" {
			workflow += "      - run: " + extra + "\n"
		}
		writeFileForRepoMapTest(t, filepath.Join(root, ".github/workflows/ci.yml"), workflow)
		candidates := setupImportCandidates(root, "github-actions")
		if extra != "" && len(candidates) == 1 && candidates[0].ScopeUnknown {
			if _, err := selectSetupImport(candidates[0].ID, candidates); err == nil {
				t.Errorf("allowed unsafe import %q", extra)
			}
			continue
		}
		if (len(candidates) == 1) != (extra == "") {
			t.Errorf("extra %q: %d candidates", extra, len(candidates))
		}
	}
}

func TestSetupDynamicShellInventory(t *testing.T) {
	for _, cmd := range []string{`npm exec --call "$COMMAND"`, `eval "pytest $TEST_ARGS"`, `bash -c "pytest $TEST_ARGS"`, `bash --rcfile config -c 'pytest'`, `bash "$options" -c 'pytest'`} {
		root := t.TempDir()
		writeFileForRepoMapTest(t, filepath.Join(root, ".github/workflows/ci.yml"), `jobs:
  test:
    runs-on: ubuntu-latest
    steps:
      - run: `+cmd+"\n")
		candidates := setupImportCandidates(root, "github-actions")
		if len(candidates) != 1 || !strings.Contains(strings.Join(candidates[0].Unsupported, " "), "manual translation") {
			t.Errorf("%s: %v", cmd, candidates)
		}
	}
}

func TestSetupRequiresManualTranslationOfShellInput(t *testing.T) {
	for _, cmd := range []string{
		"bash", "sh -s", "bash /dev/stdin", "source /dev/stdin", ". /dev/stdin", "bash /dev/fd/0",
		"cat", "bash read.sh", "cat >publish.sh", "cat >>publish.sh", "tee publish.sh",
		"python -", "xargs -L 1 env", "xargs -L 1 npm", "xargs -L 1 printf '%s'",
		"bash 3<<'SCRIPT' /dev/fd/3", "bash /proc/self/fd/8 8<<'SCRIPT'",
	} {
		if !strings.Contains(cmd, "<<") {
			cmd += " <<'SCRIPT'"
		}
		requireManualWorkflowCommand(t, cmd+"\n          npm publish\n          SCRIPT")
	}
}

func TestSetupRequiresManualTranslationOfOpaquePipelines(t *testing.T) {
	for _, cmd := range []string{
		"bash", "sh -s", "tee release.sh", "cat >release.sh", "cat | tee release.sh",
		"install -m 755 /dev/stdin release.sh", "cp /dev/fd/0 release.sh", "dd of=release.sh",
		"timeout 10 tee run.sh", "sudo -n tee run.sh", "sudo -u build timeout 10 tee run.sh",
		"docker exec -i build sh", "podman run -i image bash", "python3 read.py", "bash read.sh",
	} {
		requireManualWorkflowCommand(t, "echo 'npm publish' | "+cmd)
	}
}

func requireManualWorkflowCommand(t *testing.T, command string) {
	t.Helper()
	root := t.TempDir()
	writeFileForRepoMapTest(t, filepath.Join(root, ".github/workflows/ci.yml"), `jobs:
  test:
    runs-on: ubuntu-latest
    steps:
      - run: npm test
      - run: |
          `+command+"\n")
	candidates := setupImportCandidates(root, "github-actions")
	if len(candidates) != 1 || !candidates[0].ScopeUnknown || !strings.Contains(strings.Join(candidates[0].Unsupported, " "), "manual translation") {
		t.Fatalf("%s: %v", command, candidates)
	}
	if _, err := selectSetupImport(candidates[0].ID, candidates); err == nil {
		t.Errorf("allowed unsafe import %q", command)
	}
}

func TestSetupDynamicPrefixAndRunnerOptions(t *testing.T) {
	for command, manual := range map[string]bool{
		`gem exec rake test`:                               false,
		`gem exec -g custom -- "$TASK"`:                    true,
		`bash --version`:                                   false,
		`bash --help`:                                      false,
		`bash --version -c 'npm publish'`:                  false,
		`bash --unknown-shell-option`:                      true,
		`bash -n scripts/ci.sh`:                            false,
		`sh -n scripts/ci.sh`:                              false,
		`bash -enc 'npm publish'`:                          false,
		`bash -o noexec -c 'npm publish'`:                  false,
		`bash -n +n -c "$SCRIPT"`:                          true,
		`echo npm publish | xargs -L1 pnpm exec`:           true,
		`echo npm publish | xargs -L1 npm exec`:            true,
		`echo npm publish | xargs -L1 npx --no-install`:    true,
		`echo docs | xargs -L1 pnpm exec prettier --check`: true,
		`cmd="cd dist && npm publish"; npx concurrently "$cmd" "npm run docs"`: true,
		`cmd="cd dist && npm publish"; custom-runner --cmd="${cmd}"`:           true,
		`cmd="cd dist && npm publish"; echo "$cmd"`:                            false,
		`cmd="cd dist && npm publish"; custom-runner "$CONFIG"`:                false,
		`echo "cd dist && npm publish" | busybox sh`:                           true,
		`echo "cd dist && npm publish" | timeout 30 busybox ash`:               true,
		`echo "cd dist && npm publish" | busybox cat`:                          true,
		`cat images.txt | xargs -P"$JOBS" -n1 docker push`:                     true,
		`env -iS 'CI=true npm publish'`:                                        true,
		`env -ivS'CI=true npm publish'`:                                        true,
		`env -uSETTING npm test`:                                               false,
		`env -S 'CI=true npm publish'`:                                         true,
		`env --split-string="CI=true npm publish"`:                             true,
		`env --unset="$SETTING" npm publish`:                                   true,
		`env "$WRAPPER" npm publish`:                                           true,
		`command ${FLAGS:-} npm publish`:                                       true,
		`gh release create${DRAFT:+ --draft} "$VERSION"`:                       true,
		`gh release "$ACTION" "$VERSION"`:                                      true,
		`gh release view "$VERSION"`:                                           false,
		`docker "$OP" image`:                                                   true,
		`cargo test "$TARGET"`:                                                 false,
		`command -v "$RUNNER"`:                                                 false,
		`flock build.lock -c 'npm pack && npm publish; echo done'`:             true,
		`flock build.lock -c "cd $DIST && npm publish"`:                        true,
		"bash -c 'python3 -' <<'SCRIPT'\n          import os\n          os.system('cd dist && npm publish')\n          SCRIPT": true,
		`bash -c 'python3 -' <<< "import os; os.system('npm publish')"`:                                                        true,
		"cat <<'SCRIPT' | python3 -\n          import os\n          os.system('npm publish')\n          SCRIPT":                true,
		"docker run --rm -i node:24 sh <<'SCRIPT'\n          npm publish\n          SCRIPT":                                    true,
		"podman run --rm -i node:24 sh <<'SCRIPT'\n          npm test\n          SCRIPT":                                       true,
		`flock build.lock --command "$TASK"`:                                                                                   true,
		`wrapper "cd $DIST && npm publish"`:                                                                                    true,
		"{ cat; } >run.sh <<SCRIPT\n          npm publish\n          SCRIPT\n          bash run.sh":                            true,
		"(cat >run.sh) <<< 'npm publish'":                                                                                      true,
		"(cat >run.sh) <<< 'npm test'":                                                                                         true,
		`flock build.lock -c '(gem push)>log'`:                                                                                 true,
		`flock build.lock -c 'npm publish-check; echo done'`:                                                                   true,
		`bundle exec rake "$TASK"`:                                                                                             true,
		`rake test "$TASK"`:                                                                                                    true,
		`rake TEST="$PATTERN" test`:                                                                                            false,
		`rake test TEST="$PATTERN"`:                                                                                            false,
		`npm "$TASK"`:                                                                                                          true,
		`pnpm -r "$TASK"`:                                                                                                      true,
		`npm test -- "$PATTERN"`:                                                                                               false,
		`(exec >run.sh; echo "cd dist && npm publish"); bash run.sh`:                                                           true,
		`exec >/dev/null; echo done`:                                                                                           false,
		`echo -e '#!/bin/bash\ncd dist && npm publish' >release.sh; bash release.sh`:                                           true,
		`echo -ne 'npm\x20publish' >release.sh`:                                                                                true,
		`echo 'cd dist && npm publish' >&run.sh; bash run.sh`:                                                                  true,
		`echo "Building $VERSION" > /dev/stderr`:                                                                               false,
		`echo "Building $VERSION" > /dev/stdout`:                                                                               false,
		`echo "Building $VERSION" > /dev/fd/2`:                                                                                 false,
		`echo 'cd dist && npm publish' >&2`:                                                                                    false,
		`echo 'cd dist && npm publish' >&/dev/null`:                                                                            false,
		`echo -n 'npm publish' >release.sh`:                                                                                    true,
		`echo -n 'npm test' >test.sh`:                                                                                          true,
		`{ echo npm publish; } >release.sh`:                                                                                    true,
		`(printf 'npm publish') >release.sh`:                                                                                   true,
		`{ echo npm publish; } | tee release.sh`:                                                                               true,
		`{ echo npm publish; }`:                                                                                                false,
		`echo npm publish | xargs -I{} bash -c '{}'`:                                                                           true,
		`echo npm publish | xargs -I CMD sh -c 'CMD'`:                                                                          true,
		`echo npm | xargs --replace=CMD env CMD publish`:                                                                       true,
		`echo foo | xargs -I{} printf '%s' '{}'`:                                                                               true,
		`echo "cd $dir && npm publish" >publish.sh`:                                                                            true,
		`printf '%s' "cd $dir && npm publish" >publish.sh`:                                                                     true,
		`printf '%s\n' 'cd dist && npm publish' | xargs -d '\n' -n1 bash -c`:                                                   true,
		`echo "$PWD" | tee /dev/null`:                                                                                          true,
		`echo "$PWD" | tee -a`:                                                                                                 true,
		`echo "$PWD" | tee --append -- /dev/null`:                                                                              true,
		`echo "$PWD" | tee -a /dev/null run.sh`:                                                                                true,
		`echo "$PWD" | tee -- -a`:                                                                                              true,
		`echo "$PWD" | tee "$log"`:                                                                                             true,
		`echo "$PWD" >/dev/null`:                                                                                               false,
		`printf '%s' "$PWD" >"/dev/null"`:                                                                                      false,
		`printf 'cd dist && npm publish\n' >release.sh`:                                                                        true,
		`printf '%s %s\n' npm publish >release.sh`:                                                                             true,
		`printf 'npm test\n' >test.sh`:                                                                                         true,
		`npm --cache="$HOME/.npm" ci`:                                                                                          false,
		`npm --cache="$HOME/.npm" "$TASK"`:                                                                                     true,
		`echo npm publish | (cd dist && cat >run.sh)`:                                                                          true,
		`echo npm publish | { cd dist && cat >run.sh; }`:                                                                       true,
		`printf '%s\n' 'cd dist && npm publish' | parallel -j1`:                                                                true,
		`printf 'ship: ; npm publish' | make -f -`:                                                                             true,
		`printf 'ship: ; npm publish' | gmake --file=-`:                                                                        true,
		`printf 'ship: ; npm publish' | make -sf-`:                                                                             true,
		`printf 'cd dist && npm publish\n' | bash -c 'cat >commands.sh'; bash commands.sh`:                                     true,
		`echo npm publish | sh -c 'tee run.sh'`:                                                                                true,
		`echo npm publish | bash -c 'cat'`:                                                                                     true,
		`echo npm publish | (cat)`:                                                                                             true,
		`OP=push; gem "$OP" pkg/*.gem`:                                                                                         true,
		`bundle exec gem "$OP" pkg/*.gem`:                                                                                      true,
		`gem install bundler -v "$VERSION"`:                                                                                    false,
		`bundle exec "$TASK" release`:                                                                                          true,
		`npx cross-env NODE_ENV=production npm publish`:                                                                        true,
		`npx cross-env NODE_ENV=production gem push pkg/example.gem`:                                                           true,
		`trap "$ON_EXIT" EXIT`:                                                                                                 true,
		`npm --unrecognized-option next publish`:                                                                               true,
		`$PREFIX npm publish`:                                                                                                  true,
		`npx playwright test -c "$CONFIG"`:                                                                                     false,
		`npx --package playwright playwright test --call "$CONFIG"`:                                                            false,
		`npx --package playwright -c "$CONFIG"`:                                                                                true,
	} {
		root := t.TempDir()
		writeFileForRepoMapTest(t, filepath.Join(root, ".github/workflows/ci.yml"), `jobs:
  test:
    runs-on: ubuntu-latest
    steps:
      - run: npm test
      - run: |
          `+command+`
        env:
          CONFIG: runner.config.js
`)
		candidates := setupImportCandidates(root, "github-actions")
		if len(candidates) != 1 || candidates[0].ScopeUnknown != manual || strings.Contains(strings.Join(candidates[0].Unsupported, " "), "manual translation") != manual {
			t.Errorf("%s: %v", command, candidates)
		}
	}
}

func TestSetupPublishScriptName(t *testing.T) {
	for _, command := range []string{"echo pnpm publish is disabled", "printf -- npm publish", "pnpm publish:test", "yarn publish-check", "bun publishTests"} {
		root := t.TempDir()
		writeFileForRepoMapTest(t, filepath.Join(root, ".github/workflows/ci.yml"), "jobs:\n  test:\n    runs-on: ubuntu-latest\n    steps:\n      - run: "+command+"\n      - run: node --test\n")
		if candidates := setupImportCandidates(root, "github-actions"); len(candidates) != 1 || len(candidates[0].Unsupported) != 0 {
			t.Errorf("%s: %v", command, candidates)
		}
	}
}

func TestSetupRemoteShellHeredoc(t *testing.T) {
	root := t.TempDir()
	writeFileForRepoMapTest(t, filepath.Join(root, ".github/workflows/ci.yml"), `jobs:
  test:
    runs-on: ubuntu-latest
    steps:
      - run: npm test
      - run: |
          ssh staging bash -s <<'SCRIPT'
          npm publish
          SCRIPT
`)
	if candidates := setupImportCandidates(root, "github-actions"); len(candidates) != 1 || !candidates[0].ScopeUnknown || !strings.Contains(strings.Join(candidates[0].Unsupported, " "), "manual translation") {
		t.Errorf("%v", candidates)
	}
}

func TestSetupUnsupportedInventory(t *testing.T) {
	options, _ := newGuidedSetupReviewFixture(t)
	options.ImportSource = "github-actions"
	writeFileForRepoMapTest(t, ".github/workflows/test.yml", `jobs:
  integration:
    runs-on: ubuntu-latest
    services:
      redis:
        image: redis
    steps:
      - run: go test ./...
`)
	report, err := buildSetupReport(options)
	if err != nil {
		t.Fatal(err)
	}
	if len(report.ImportCandidates) != 1 || report.SelectionStatus != "configuration_required" || !strings.Contains(report.SelectionReason, ".readyci.yml") || strings.Contains(strings.Join(setupNextCommands(report, options), " "), "--candidate") {
		t.Fatalf("%s %s, candidates: %v", report.SelectionStatus, report.SelectionReason, report.ImportCandidates)
	}
}
