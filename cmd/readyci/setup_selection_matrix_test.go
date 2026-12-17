package main

import (
	"path/filepath"
	"strings"
	"testing"
)

func setupSelectionTestRepo(t *testing.T, files map[string]string) string {
	t.Helper()
	repo := t.TempDir()
	writeFileForRepoMapTest(t, filepath.Join(repo, "go.mod"), "module example.test/fixture\n\ngo 1.24\n")
	for name, data := range files {
		writeFileForRepoMapTest(t, filepath.Join(repo, filepath.FromSlash(name)), data)
	}
	return repo
}

func TestWorkflowImportTranslatesSetupUV(t *testing.T) {
	for _, tc := range []struct {
		name, with, unsupported string
	}{
		{name: "cache inputs", with: "\n        with:\n          enable-cache: true\n          cache-dependency-glob: uv.lock"},
		{name: "no inputs"},
		{name: "uv version", with: "\n        with:\n          version: '0.9.4'", unsupported: "astral-sh/setup-uv input version requires manual translation"},
		{name: "python selector", with: "\n        with:\n          python-version: '3.13'", unsupported: "astral-sh/setup-uv input python-version requires manual translation"},
		{name: "activated environment", with: "\n        with:\n          activate-environment: true", unsupported: "astral-sh/setup-uv input activate-environment requires manual translation"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			repo := setupSelectionTestRepo(t, map[string]string{".github/workflows/ci.yml": "jobs:\n  test:\n    runs-on: ubuntu-latest\n    steps:\n      - uses: astral-sh/setup-uv@v7" + tc.with + "\n      - run: go test ./...\n"})
			var job *repoImportCandidate
			for _, candidate := range setupImportCandidates(repo, "") {
				if candidate.ID == "github-actions:.github/workflows/ci.yml:test" {
					job = &candidate
				}
			}
			if job == nil {
				t.Fatal("workflow job was not inventoried")
			}
			unsupported := strings.Join(append(job.Unsupported, job.AutomaticUnsupported...), "; ")
			if tc.unsupported != "" {
				if !strings.Contains(unsupported, tc.unsupported) {
					t.Fatalf("unsupported = %q, want %q", unsupported, tc.unsupported)
				}
				return
			}
			if unsupported != "" || !strings.Contains(strings.Join(job.Requirements, "; "), "astral-sh/setup-uv is satisfied by the runner image's uv") {
				t.Fatalf("setup-uv was not translated: unsupported=%q requirements=%v", unsupported, job.Requirements)
			}
		})
	}
}

func TestSetupOnlyImportsRequestedVariant(t *testing.T) {
	const workflow = "jobs:\n  test:\n    runs-on: ubuntu-latest\n    strategy:\n      matrix:\n        go: ['stable', '1.24', '1.25']\n    steps:\n      - uses: actions/checkout@v4\n      - uses: actions/setup-go@v5\n        with:\n          go-version: ${{ matrix.go }}\n      - run: go test ./...\n"

	repo := setupSelectionTestRepo(t, map[string]string{".github/workflows/ci.yml": workflow})
	preview, err := proposeSetupConfig(repo, "fixture", setupOptions{Detect: true, Profile: "remote-ci", ImportSource: "github-actions"})
	if err != nil || len(preview.ImportCandidates) != 4 || preview.ProposedConfig != "" {
		t.Fatalf("inventory=%+v err=%v", preview, err)
	}
	for _, candidate := range preview.ImportCandidates {
		if candidate.Matrix["go"] != "1.25" {
			continue
		}
		template, err := explicitTestTemplate(repo, candidate.ID)
		if err != nil {
			t.Fatal(err)
		}
		for _, want := range []string{candidate.ID, `go: "1.25,>=1.24"`, `# Selected matrix variant: "go=1.25"`, `; matrix: "go=1.24"`, `; matrix: "go=stable"`, "bash -e -c 'go test ./...'"} {
			if !strings.Contains(template, want) {
				t.Errorf("missing %q in %s", want, template)
			}
		}
		return
	}
	t.Fatal("missing Go 1.25 variant")
}

// uv run syncs the project's locked environment and then runs its command, so
// the wrapped tox run is the test entrypoint and the sync is its preparation.
// A sibling type-check environment does not compete with it.
func TestSetupSelectionImportsAUVRunToxMatrixVariant(t *testing.T) {
	const workflow = "on: [push, pull_request]\njobs:\n  typing:\n    runs-on: ubuntu-latest\n    steps:\n      - uses: actions/checkout@v4\n      - uses: astral-sh/setup-uv@v7\n      - run: uv run --locked --no-default-groups --group dev tox run -e typing\n  tests:\n    runs-on: ubuntu-latest\n    strategy:\n      matrix:\n        include:\n          - {python: '3.13'}\n          - {python: '3.12'}\n    steps:\n      - uses: actions/checkout@v4\n      - uses: astral-sh/setup-uv@v7\n        with:\n          enable-cache: true\n      - uses: actions/setup-python@v6\n        with:\n          python-version: ${{ matrix.python }}\n      - run: uv run --locked --no-default-groups --group dev tox run\n        env:\n          TOX_ENV: ${{ format('py{0}', matrix.python) }}\n"
	repo := t.TempDir()
	writeFileForRepoMapTest(t, filepath.Join(repo, "pyproject.toml"), "[project]\nname = \"fixture\"\nversion = \"1\"\nrequires-python = \">=3.10\"\n")
	writeFileForRepoMapTest(t, filepath.Join(repo, "uv.lock"), "version = 1\n")
	writeFileForRepoMapTest(t, filepath.Join(repo, ".github/workflows/tests.yml"), workflow)
	var id string
	for _, candidate := range setupImportCandidates(repo, "github-actions") {
		if candidate.Matrix["python"] == "3.12" {
			id = candidate.ID
		}
	}
	template, err := explicitTestTemplate(repo, id)
	if err != nil {
		t.Fatal(err)
	}
	if imported := setupImportedCandidates(t, template); len(imported) != 1 || !strings.HasPrefix(imported[0], "github-actions:.github/workflows/tests.yml:tests:matrix:") {
		t.Fatalf("uv run tox variant was not imported %v\n%s", imported, template)
	}
	if !strings.Contains(template, `TOX_ENV: "py3.12"`) || !strings.Contains(template, `"~/.cache/uv"`) || strings.Contains(template, "Preparation review: Python tests") {
		t.Fatalf("selected variant lost its environment or uv cache, or reported missing dependency preparation:\n%s", template)
	}
}

func TestExecutableShellCommandUnwrapsUVRun(t *testing.T) {
	for _, tc := range []struct {
		command, executable, dir string
		sync                     bool
	}{
		{command: "uv run --locked --no-default-groups --group dev tox run", executable: "tox run", sync: true},
		{command: "uv run --frozen -p 3.12 --with=pytest-xdist pytest -n 4", executable: "pytest -n 4", sync: true},
		{command: "uv run -- pytest", executable: "pytest", sync: true},
		{command: "uv run -m pytest tests", executable: "python -m pytest tests", sync: true},
		{command: "uv run --directory pkg pytest", executable: "pytest", dir: "pkg", sync: true},
		{command: "env CI=1 uv run -q pytest", executable: "pytest", sync: true},
		{command: "uv run --no-sync pytest", executable: "pytest"},
		{command: "uv run --no-project pytest", executable: "pytest"},
		{command: "uv run --script tests/run.py", executable: "python tests/run.py"},
		// Unrecognized options and other subcommands stay opaque.
		{command: "uv run --project pkg pytest", executable: "uv run --project pkg pytest"},
		{command: "uv run --unknown pytest", executable: "uv run --unknown pytest"},
		{command: "uv sync --locked", executable: "uv sync --locked"},
		{command: "uv run", executable: "uv run"},
	} {
		t.Run(tc.command, func(t *testing.T) {
			parsed := shellCommandsFromCommand(tc.command)
			if len(parsed) != 1 {
				t.Fatalf("parsed %d commands", len(parsed))
			}
			executable := executableShellCommandFromCommand(parsed[0])
			var words []string
			for _, word := range executable.Args {
				words = append(words, word.Text)
			}
			if got := strings.Join(words, " "); got != tc.executable || executable.Dir != tc.dir || executable.UVProjectSync != tc.sync {
				t.Fatalf("executable=%q dir=%q sync=%v, want %q %q %v", got, executable.Dir, executable.UVProjectSync, tc.executable, tc.dir, tc.sync)
			}
		})
	}
}

// Reduced from the pinned Click, JsonPath and jsoup cold-start jobs.
func TestSetupProposesOneChangeMatrixWhenRootIsMissing(t *testing.T) {
	const java = `on:
  pull_request:
jobs:
  test:
    runs-on: ubuntu-latest
    strategy:
      matrix:
        java: [8, 17, 21]
    steps:
      - uses: actions/setup-java@v4
        with:
          java-version: ${{ matrix.java }}
          distribution: temurin
      - run: ./gradlew check
`
	const python = `on: [push, pull_request]
jobs:
  tests:
    runs-on: ubuntu-latest
    strategy:
      matrix:
        python: ['3.14', '3.13']
    steps:
      - uses: actions/setup-python@v5
        with:
          python-version: ${{ matrix.python }}
      - run: uv run --locked --no-default-groups --group dev tox run
        env:
          TOX_ENV: py${{ matrix.python }}
`
	const key = ".github/workflows/test.yml"
	newRepo := func(files map[string]string) string {
		root := t.TempDir()
		for path, data := range files {
			writeFileForRepoMapTest(t, filepath.Join(root, path), data)
		}
		return root
	}
	options := setupOptions{Detect: true, Profile: "remote-ci"}
	for _, tc := range []struct{ workflow, runtime, version string }{
		{java, "java", "17"},
		{strings.ReplaceAll(java, "./gradlew check", "mvn -X verify -B --file pom.xml"), "java", "17"},
		{python, "python", "3.14"},
	} {
		root := newRepo(map[string]string{key: tc.workflow})
		report, err := proposeSetupConfig(root, "fixture", options)
		if err != nil || report.ImportScope == nil || report.ImportScope.Selected.Matrix[tc.runtime] != tc.version || len(report.ImportScope.Omitted) == 0 {
			t.Fatalf("matrix selection: scope=%+v err=%v", report.ImportScope, err)
		}
		selected := report.ImportScope.Selected
		explicit, err := explicitTestTemplate(root, selected.ID)
		if err != nil || !strings.Contains(report.ProposedConfig, selected.ID) || explicit != report.ProposedConfig || strings.Contains(report.ProposedConfig, setupLocalScope) {
			t.Fatalf("import scope missing: %s (%v)", report.ProposedConfig, err)
		}
		if _, err := setupDetectedTemplate(root, "fixture", options); err == nil {
			t.Fatal("implicit check must not import a workflow")
		}
	}
	for name, files := range map[string]map[string]string{
		"ambiguous":          {key: java, ".github/workflows/other.yml": python},
		"manual":             {key: strings.ReplaceAll(java, "pull_request", "workflow_dispatch")},
		"no tests":           {key: strings.ReplaceAll(java, "./gradlew check", "echo ./gradlew check")},
		"disabled tests":     {key: strings.ReplaceAll(java, "./gradlew check", "mvn verify -DskipTests")},
		"component":          {key: strings.ReplaceAll(java, "- run:", "- working-directory: sub\n        run:")},
		"suite axis":         {key: strings.ReplaceAll(java, "java: [8", "suite: [small, large]\n        java: [8")},
		"unsupported action": {key: strings.ReplaceAll(java, "- run:", "- uses: third-party/action@v1\n      - run:")},
	} {
		t.Run(name, func(t *testing.T) {
			report, err := proposeSetupConfig(newRepo(files), "fixture", options)
			if err == nil || report.ProposedConfig != "" {
				t.Fatalf("unexpected automatic selection: %s", report.ProposedConfig)
			}
		})
	}
	root := newRepo(map[string]string{key: java, "go.mod": "module example.com/unit\n"})
	report, err := proposeSetupConfig(root, "fixture", options)
	if err != nil || report.ImportScope != nil || !strings.Contains(report.ProposedConfig, "go test ./...") || !strings.Contains(report.ProposedConfig, setupLocalScope) {
		t.Fatalf("local proposal lost precedence: %v %s", err, report.ProposedConfig)
	}
}

// A workflow can cover checks omitted by a root test script, as in the
// pinned ni and h3 checkouts. Preserve the runner, arguments and scope.
func TestSetupPnpmExtendsOnlyTheSameSuite(t *testing.T) {
	const workflow = `on: push
jobs:
  tests:
    runs-on: ubuntu-latest
    steps:
      - run: pnpm install
      - run: pnpm run lint
      - run: pnpm run typecheck
`
	const coverage = "pnpm lint && pnpm typecheck && vitest --run --coverage"
	for _, tc := range []struct {
		name, body, extra string
		imported          bool
	}{
		{"standalone", "vitest", "      - run: pnpm run test", true},
		{"built output", coverage, "      - run: pnpm build\n      - run: pnpm vitest --coverage", true},
		{"missing coverage", coverage, "      - run: pnpm build\n      - run: pnpm vitest", false},
		{"different runner", "jest", "      - run: pnpm vitest", false},
		{"filtered", "vitest", "      - run: pnpm test unit", false},
		{"unchanged", coverage, "      - run: pnpm vitest --coverage", false},
		{"unknown command", "vitest", "      - run: echo unsafe\n      - run: pnpm test", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			root := t.TempDir()
			writeFileForRepoMapTest(t, filepath.Join(root, "package.json"), `{"packageManager":"pnpm@11.20.0","scripts":{"lint":"eslint","typecheck":"tsc --noEmit","build":"tsc","test":"`+tc.body+`"}}`)
			writeFileForRepoMapTest(t, filepath.Join(root, "pnpm-lock.yaml"), "lockfileVersion: '9.0'\n")
			writeFileForRepoMapTest(t, filepath.Join(root, ".github/workflows/test.yml"), workflow+tc.extra+"\n")
			options := setupOptions{Detect: true, Profile: "remote-ci"}
			report, err := proposeSetupConfig(root, "fixture", options)
			if err != nil || (report.ImportScope != nil) != tc.imported || strings.Contains(report.ProposedConfig, "pnpm run lint") != tc.imported {
				t.Fatalf("imported=%v err=%v\n%s", report.ImportScope != nil, err, report.ProposedConfig)
			}
			writeFileForRepoMapTest(t, filepath.Join(root, "go.mod"), "module example.com/unit\n")
			mixed, err := proposeSetupConfig(root, "fixture", options)
			if err != nil || mixed.ImportScope != nil || !strings.Contains(mixed.ProposedConfig, "go test ./...") || !strings.Contains(mixed.ProposedConfig, "pnpm test") {
				t.Fatalf("lost local checks: %v\n%s", err, mixed.ProposedConfig)
			}
		})
	}
}
