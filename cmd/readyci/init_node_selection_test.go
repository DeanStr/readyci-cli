package main

import (
	"encoding/json"
	"path/filepath"
	"strings"
	"testing"
)

func TestDetectedNodeScriptConventionalCommands(t *testing.T) {
	for _, cmd := range []string{"node --test", "node --test test/unit.js", "vitest", "vitest run", "jest --ci", "ava", "playwright test", "mocha --require test/support/env --reporter spec --check-leaks test/ test/acceptance/", "pnpm lint && pnpm typecheck && vitest --run --coverage", "pnpm lint && pnpm test:types && pnpm vitest run"} {
		root := t.TempDir()
		scripts := map[string]string{"test": cmd, "lint": "eslint", "typecheck": "tsc", "test:types": "tsc", "test:unit": "jest"}
		data, _ := json.Marshal(map[string]any{"scripts": scripts})
		writeFileForRepoMapTest(t, filepath.Join(root, "package.json"), string(data))
		if got, undetermined := detectedNodeScript(root); got != "test" || undetermined != "" {
			t.Errorf("%s selected %q: %v", cmd, got, undetermined)
		}
	}
}

func TestAmbiguousNodeScriptsRequireConfiguration(t *testing.T) {
	for _, cmd := range []string{
		"echo TODO", "true", "exit 0; node --test", "node --test &", "vitest || true", "vitest | tee result",
		"node --test --help", "jest --listTests", "mocha --dry-run", "vitest list", "vitest --merge-reports", "vitest -v",
		"pnpm run \"/^test:.*/\"", "npm test --workspaces --if-present", "npm run e2e", "pnpm --filter app test",
		"cd sub && npm test", "bash -c 'node --test'", "node scripts/test.js", "pnpm lint && vitest", "pnpm vitest run",
		"suite() { node --test; }; suite", "echo $(node --test)", "NODE_ENV=test vitest", "node --test $SUITE",
	} {
		root := t.TempDir()
		data, _ := json.Marshal(map[string]any{"scripts": map[string]string{"test": cmd, "vitest": "echo shadowed", "test:unit": "node --test", "check": "jest"}})
		writeFileForRepoMapTest(t, filepath.Join(root, "package.json"), string(data))
		if got, undetermined := detectedNodeScript(root); got != "" || !strings.Contains(undetermined, "scripts.test") {
			t.Errorf("%s silently selected %q: %v", cmd, got, undetermined)
		}
	}
}

func TestSetupKeepsBackgroundRuntimeInputs(t *testing.T) {
	if got := inspectSetupShell("bundle exec rspec &").runtimes(); !containsString(got, "ruby") {
		t.Errorf("lost runtime %v", got)
	}
}

func TestNodeSetupUsesRealCheckInsteadOfPlaceholderTest(t *testing.T) {
	repo := t.TempDir()
	writeFileForRepoMapTest(t, filepath.Join(repo, "package.json"), `{"scripts":{"check":"vitest run","test":"echo 'Error: no test specified' && exit 1"}}`)
	template, ok := basicDetectedProjectTemplate(repo, "fixture", "", "remote-ci", false)
	if !ok || !strings.Contains(template, "npm run check") || strings.Contains(template, "npm test") {
		t.Fatalf("setup did not preserve the real suite: ok=%v\n%s", ok, template)
	}
}

func TestDetectedNodeScriptNpmWorkspace(t *testing.T) {
	root := t.TempDir()
	writeFileForRepoMapTest(t, filepath.Join(root, "packages/a/package.json"), `{"name":"@repo/a","scripts":{"test":"ruby suite.rb"}}`)
	writeFileForRepoMapTest(t, filepath.Join(root, "packages/b/package.json"), `{"name":"b","scripts":{"test":"echo no tests"}}`)
	writeFileForRepoMapTest(t, filepath.Join(root, "examples/c/package.json"), `{"name":"c","scripts":{"test":"node --test"}}`)
	for command, want := range map[string]bool{
		"npm --workspace packages/a run test":  true,
		"npm run test --workspace=@repo/a":     true,
		"npm -w ./packages/a test":             true,
		"npm --workspace b --if-present test":  false,
		"npm --workspace examples/c test":      false,
		"npm --workspace $TARGET test":         false,
		"npm --workspace packages/a -w b test": false,
	} {
		writeFileForRepoMapTest(t, filepath.Join(root, "package.json"), `{"workspaces":["packages/*"],"scripts":{"check":"`+command+`"}}`)
		if got, undetermined := detectedNodeScript(root); got != "" || undetermined == "" {
			t.Errorf("%s selected %q, %v", command, got, undetermined)
		}
		if want {
			if got, notes := setupDeclaredRuntimeRequirements(root, []string{command}); got["ruby"] == "" || len(notes) != 0 {
				t.Errorf("%s member runtimes %v notes %v", command, got, notes)
			}
		}
	}
}

func TestDetectedNodeScriptPnpmAncestor(t *testing.T) {
	root := t.TempDir()
	writeFileForRepoMapTest(t, filepath.Join(root, "package.json"), `{"scripts":{"check":"cd sub && pnpm test:custom","test:custom":"ruby suite.rb"}}`)
	writeFileForRepoMapTest(t, filepath.Join(root, "sub/file"), "")
	if name, undetermined := detectedNodeScript(root); undetermined == "" || name != "" {
		t.Errorf("selected delegated script: %q, %v", name, undetermined)
	}
	writeFileForRepoMapTest(t, filepath.Join(root, "sub/pnpm-workspace.yaml"), "packages: ['other']\n")
	if name, _ := detectedNodeScript(root); name != "" {
		t.Errorf("looked above workspace for %q", name)
	}
	if got, _ := setupDeclaredRuntimeRequirements(root, []string{"cd sub && pnpm test:custom"}); got["ruby"] != "" {
		t.Errorf("inherited ancestor script outside workspace: %v", got)
	}
}

func TestSetupUnresolvedWorkspaceEntrypoint(t *testing.T) {
	root := t.TempDir()
	writeFileForRepoMapTest(t, filepath.Join(root, "pnpm-workspace.yaml"), "packages: ['packages/*']\n")
	writeFileForRepoMapTest(t, filepath.Join(root, "packages/a/package.json"), `{"name":"a","scripts":{"test":"node --test"}}`)
	writeFileForRepoMapTest(t, filepath.Join(root, "go.mod"), "module example.com/fixture\n")
	for _, command := range []string{"pnpm -r test", "pnpm recursive run test", "pnpm --filter a test", "npm -w a -w b test", "npm --workspace $TARGET run test", "npm --workspace=$TARGET run test", "pnpm --filter $TARGET test"} {
		writeFileForRepoMapTest(t, filepath.Join(root, "package.json"), `{"scripts":{"check":"`+command+`"}}`)
		proposal, err := setupDetectedProposal(root, "fixture", setupOptions{})
		if err != nil || !strings.Contains(proposal.template, "go test ./...") || strings.Contains(proposal.template, command) {
			t.Errorf("%s: expected the Go check without a Node check, err = %v\n%s", command, err, proposal.template)
		}
		if len(proposal.items) != 1 || proposal.items[0].Kind != setupUnresolvedTestScopeUndetermined || !strings.Contains(proposal.items[0].Detail, "scripts.check") {
			t.Errorf("%s: the undetermined workspace scope was not reported: %+v", command, proposal.items)
		}
	}
}

func TestWorkspacePatternSegmentsRepeatedGlobstars(t *testing.T) {
	dir := strings.Repeat("src/", 18)
	for _, prefix := range []string{strings.Repeat("**/", 18), strings.Repeat("**/src/", 9)} {
		if workspacePatternMatches(prefix+"missing", dir+"web", false) ||
			!workspacePatternMatches(prefix+"web", dir+"web", false) ||
			workspacePatternMatches(prefix+"web", dir+".hidden/web", false) {
			t.Errorf("unexpected match for %q", prefix)
		}
	}
}
