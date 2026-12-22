package main

import (
	"reflect"
	"testing"
)

func writeSetupConfigForTest(t *testing.T, args ...string) {
	t.Helper()
	if output, err := captureStdoutForCLITest(t, func() error {
		return setupCommand(append([]string{"--write-config"}, args...))
	}); err != nil {
		t.Fatalf("setup --write-config failed: %v\n%s", err, output)
	}
}

// A hand-written check without imported_from names no upstream job whose
// selectors could apply to it; the workflow beside it contributes nothing.
func TestSetupHandWrittenCheckGetsNoItemsFromAWorkflow(t *testing.T) {
	chdirCLITestRepo(t, "handwritten")
	runGitForCLITest(t, "init")
	t.Setenv("READYCI_CONFIG_DIR", t.TempDir())
	t.Setenv("READYCI_API_TOKEN", "")
	writeFileForRepoMapTest(t, "package.json", setupAdvisoryNodeTest)
	writeFileForRepoMapTest(t, "package-lock.json", "{}\n")
	writeFileForRepoMapTest(t, ".github/workflows/ci.yml", "on: [push]\njobs:\n  test:\n    runs-on: ubuntu-latest\n    steps:\n      - uses: actions/setup-node@v4\n        with:\n          node-version: lts/*\n      - run: npm ci\n      - run: npm test\n")
	server := setupAdvisoryCapabilityServer(t)
	auth := []string{"--api-url", server.URL, "--token", "pfl_unresolved_fixture"}
	writeFileForRepoMapTest(t, ".readyci.yml", "version: 1\nproject_id: handwritten\nchecks:\n  test:\n    command: npm ci && npm test\n")
	saved := setupUnresolvedPreview(t, auth...)
	if saved.ConfigStatus != "ok" || saved.Check != "test" || saved.Environment.Status != "ready" || len(saved.Environment.Unresolved) != 0 {
		t.Fatalf("hand-written check got items from the workflow: %+v", saved.Environment)
	}
}

// The same holds for every repository shape: a preview of the saved
// configuration reports exactly the proposal's status and items.
func TestSetupSavedConfigurationKeepsEachShapesUnresolvedItems(t *testing.T) {
	for _, shape := range setupUnresolvedShapes {
		t.Run(shape.name, func(t *testing.T) {
			writeSetupUnresolvedShape(t, shape)
			server := setupAdvisoryCapabilityServer(t)
			auth := []string{"--api-url", server.URL, "--token", "pfl_unresolved_fixture"}
			proposed := setupUnresolvedPreview(t, auth...)
			writeSetupConfigForTest(t, auth...)
			saved := setupUnresolvedPreview(t, auth...)
			if saved.ConfigStatus != "ok" || saved.Check != proposed.Check || saved.Environment.Status != proposed.Environment.Status ||
				!reflect.DeepEqual(saved.Environment.Unresolved, proposed.Environment.Unresolved) {
				t.Fatalf("saving changed the review:\nproposed %s %+v\nsaved    %s %+v", proposed.Environment.Status, proposed.Environment.Unresolved, saved.Environment.Status, saved.Environment.Unresolved)
			}
		})
	}
}
