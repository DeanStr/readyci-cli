package main

import (
	"path/filepath"
	"strings"
	"testing"
)

func TestWorkflowReferencesKeepOriginalSourceLines(t *testing.T) {
	for _, run := range []string{"      - run: readyci check unit\n", "      - run: |\n          echo setup\n          readyci check unit\n", "      - run: |\n\n          readyci check unit\n"} {
		repo := t.TempDir()
		workflow := "jobs:\n  test:\n    runs-on: ubuntu-latest\n    steps:\n" + run + "        working-directory: cli\n"
		path := filepath.Join(repo, ".github/workflows/ci.yml")
		writeFileForRepoMapTest(t, path, workflow)
		refs := checkReferencesFromGitHubActions(repoGitHubActionsMap{Workflows: []repoWorkflowMap{scanWorkflowFile(repo, path)}})
		want := 0
		for i, line := range strings.Split(workflow, "\n") {
			if strings.Contains(line, "readyci check unit") {
				want = i + 1
			}
		}
		if len(refs) != 1 || refs[0].Line != want {
			t.Fatalf("refs=%+v, want line %d", refs, want)
		}
	}
}
