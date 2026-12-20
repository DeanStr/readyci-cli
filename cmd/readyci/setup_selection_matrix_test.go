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
			unsupported := strings.Join(job.Unsupported, "; ")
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
// the sync is the wrapped test command's dependency preparation. An explicitly
// selected variant keeps its step environment and gets the uv cache.
func TestSetupImportsAUVRunMatrixVariant(t *testing.T) {
	const workflow = "on: [push, pull_request]\njobs:\n  tests:\n    runs-on: ubuntu-latest\n    strategy:\n      matrix:\n        include:\n          - {python: '3.13'}\n          - {python: '3.12'}\n    steps:\n      - uses: actions/checkout@v4\n      - uses: astral-sh/setup-uv@v7\n        with:\n          enable-cache: true\n      - uses: actions/setup-python@v6\n        with:\n          python-version: ${{ matrix.python }}\n      - run: uv run --locked tox run\n        env:\n          TOX_ENV: ${{ format('py{0}', matrix.python) }}\n"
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
