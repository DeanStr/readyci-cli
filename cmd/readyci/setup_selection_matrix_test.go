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
