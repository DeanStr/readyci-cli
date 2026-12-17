package main

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/DeanStr/readyci-cli/pkg/preflightapi"
)

type setupPromptMutationReader struct {
	mutate func()
	input  *strings.Reader
}

func (reader *setupPromptMutationReader) Read(buffer []byte) (int, error) {
	if reader.mutate != nil {
		reader.mutate()
		reader.mutate = nil
	}
	return reader.input.Read(buffer)
}

func newGuidedSetupReviewFixture(t *testing.T) (setupOptions, *atomic.Int32) {
	t.Helper()
	return newGuidedSetupReviewFixtureWithAccount(t, http.StatusOK, "")
}

func newGuidedSetupReviewFixtureWithAccount(t *testing.T, accountStatus int, accountCode string) (setupOptions, *atomic.Int32) {
	t.Helper()
	chdirCLITestRepo(t, "consent")
	t.Setenv("READYCI_CONFIG_DIR", t.TempDir())
	runGitForCLITest(t, "init")
	runGitForCLITest(t, "config", "user.email", "readyci@example.invalid")
	runGitForCLITest(t, "config", "user.name", "Ready CI")
	if err := os.WriteFile("go.mod", []byte("module example.test/consent\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	runGitForCLITest(t, "add", ".")
	runGitForCLITest(t, "commit", "-m", "fixture")
	var runs atomic.Int32
	var apiURL string
	handler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.URL.Path == "/v1/account":
			if accountStatus != http.StatusOK {
				writeCLITestJSON(w, accountStatus, map[string]string{"code": accountCode, "error": "account details denied"})
				return
			}
			writeCLITestJSON(w, 200, preflightapi.AccountUsageResponse{TeamID: "team_test"})
		case r.Method == http.MethodPost && r.URL.Path == "/v1/runs":
			runs.Add(1)
			writeCLITestJSON(w, 201, preflightapi.CreateRunResponse{RunID: "run_consent", UploadURL: apiURL + "/upload", Status: preflightapi.StatusAwaitingUpload})
		case r.Method == http.MethodPut && r.URL.Path == "/upload":
			w.WriteHeader(202)
		default:
			http.NotFound(w, r)
		}
	})
	server := httptest.NewServer(successfulExecutionTestHandler(t, handler))
	t.Cleanup(server.Close)
	apiURL = server.URL
	return setupOptions{APIURL: apiURL, APIToken: "pfl_execution_fixture", ProjectID: "consent", Profile: "remote-ci", Detect: true}, &runs
}

func TestGuidedSetupAccountPermissions(t *testing.T) {
	for _, tc := range []struct {
		name, code string
		status     int
		allowed    bool
	}{
		{name: "execution token without account read", status: http.StatusForbidden, code: "auth_scope_required", allowed: true},
		{name: "invalid token", status: http.StatusUnauthorized, code: "auth_invalid"},
		{name: "revoked token", status: http.StatusUnauthorized, code: "auth_token_revoked"},
		{name: "other permission denial", status: http.StatusForbidden, code: "auth_forbidden"},
		{name: "uncoded permission denial", status: http.StatusForbidden},
		{name: "wrong status for scope denial", status: http.StatusUnauthorized, code: "auth_scope_required"},
		{name: "service failure", status: http.StatusInternalServerError, code: "platform_internal"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			options, runs := newGuidedSetupReviewFixtureWithAccount(t, tc.status, tc.code)
			report, err := buildSetupReport(options)
			if err != nil {
				t.Fatal(err)
			}
			if tc.allowed {
				if report.AuthStatus != "ok" || report.authError != nil || report.TeamID != "" || report.PlanID != "" {
					t.Fatalf("account scope denial was treated as invalid authentication: %+v", report)
				}
				if !strings.Contains(strings.Join(report.Warnings, "\n"), "account:read") {
					t.Fatal("missing explanation of unavailable account details")
				}
			}
			err = guidedSetup(options, strings.NewReader(""), io.Discard, true)
			if tc.allowed {
				if err != nil || runs.Load() != 1 {
					t.Fatalf("execution token could not complete setup: runs=%d, error=%v", runs.Load(), err)
				}
				if _, err := os.Stat(".readyci.yml"); err != nil {
					t.Fatalf("setup did not save configuration: %v", err)
				}
			} else {
				if err == nil || runs.Load() != 0 {
					t.Fatalf("setup continued after authentication/account failure: runs=%d, error=%v", runs.Load(), err)
				}
				if _, err := os.Stat(".readyci.yml"); !os.IsNotExist(err) {
					t.Fatal("setup wrote configuration after an account failure")
				}
			}
		})
	}
}

func TestGuidedSetupSavesExactlyTheReviewedTemplate(t *testing.T) {
	options, runs := newGuidedSetupReviewFixture(t)
	reviewed := detectedProjectTemplateWithProfile(".", "consent", "", "remote-ci")
	input := &setupPromptMutationReader{input: strings.NewReader("y\nn\n"), mutate: func() {
		if err := os.Remove("go.mod"); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile("package.json", []byte(`{"scripts":{"test":"node --test"}}`), 0o644); err != nil {
			t.Fatal(err)
		}
	}}
	var output bytes.Buffer
	if err := guidedSetup(options, input, &output, false); err != nil {
		t.Fatal(err)
	}
	saved, err := os.ReadFile(".readyci.yml")
	if err != nil {
		t.Fatal(err)
	}
	if string(saved) != reviewed {
		t.Fatal("saved configuration differs from the template reviewed before confirmation")
	}
	if runs.Load() != 0 {
		t.Fatal("declining execution still started a remote run")
	}
}

func TestGuidedSetupRejectsUnknownCheckBeforeWriting(t *testing.T) {
	options, runs := newGuidedSetupReviewFixture(t)
	options.CheckName = "does-not-exist"
	if err := guidedSetup(options, strings.NewReader(""), io.Discard, true); err == nil {
		t.Fatal("setup accepted an unknown check")
	}
	if _, err := os.Stat(".readyci.yml"); !os.IsNotExist(err) {
		t.Fatal("setup wrote configuration before rejecting an unknown check")
	}
	if runs.Load() != 0 {
		t.Fatal("setup started remote work for an unknown check")
	}
}

func TestGuidedSetupUsesNormalizedCheckName(t *testing.T) {
	options, _ := newGuidedSetupReviewFixture(t)
	options.CheckName = " go "
	if err := guidedSetup(options, strings.NewReader("y\nn\n"), io.Discard, false); err != nil {
		t.Fatalf("setup did not use the check name displayed in its report: %v", err)
	}
}

func TestGuidedSetupRejectsConfigurationChangesDuringPrompts(t *testing.T) {
	for _, scenario := range []string{"create during save", "edit during replacement", "edit during execution"} {
		t.Run(scenario, func(t *testing.T) {
			options, runs := newGuidedSetupReviewFixture(t)
			original := "version: 1\nproject_id: consent\nchecks:\n  custom:\n    command: echo reviewed\n"
			changed := strings.ReplaceAll(original, "echo reviewed", "echo changed")
			path := ".readyci.yml"
			if scenario == "create during save" {
				path = ".readyci.yaml"
			} else if err := os.WriteFile(path, []byte(original), 0o644); err != nil {
				t.Fatal(err)
			}
			options.Force = scenario == "edit during replacement"
			input := &setupPromptMutationReader{input: strings.NewReader("y\ny\n"), mutate: func() {
				if err := os.WriteFile(path, []byte(changed), 0o644); err != nil {
					t.Fatal(err)
				}
			}}
			if err := guidedSetup(options, input, io.Discard, false); err == nil {
				t.Fatal("setup accepted changed configuration without a fresh review")
			}
			data, err := os.ReadFile(path)
			if err != nil || string(data) != changed {
				t.Fatal("setup overwrote configuration changed during confirmation")
			}
			if runs.Load() != 0 {
				t.Fatal("setup executed a command that changed after preview")
			}
		})
	}
}

func TestGuidedSetupForceDoesNotWriteThroughConfigSymlink(t *testing.T) {
	options, runs := newGuidedSetupReviewFixture(t)
	target := filepath.Join(t.TempDir(), "external-config.yml")
	original := "version: 1\nproject_id: consent\nchecks:\n  custom:\n    command: echo external\n"
	if err := os.WriteFile(target, []byte(original), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(target, ".readyci.yml"); err != nil {
		t.Skipf("symlinks unavailable: %v", err)
	}
	options.Force = true
	if err := guidedSetup(options, strings.NewReader("y\nn\n"), io.Discard, false); err == nil {
		t.Fatal("setup accepted a symlink as a configuration write target")
	}
	data, err := os.ReadFile(target)
	if err != nil || string(data) != original {
		t.Fatal("setup changed a file outside the checkout through a configuration symlink")
	}
	if runs.Load() != 0 {
		t.Fatal("setup started remote work after an invalid write target")
	}
}

func TestGuidedSetupConsentAndExecution(t *testing.T) {
	for _, tc := range []struct {
		name, input               string
		yes, saved, ran, existing bool
	}{
		{name: "decline configuration", input: "n\n"},
		{name: "decline execution", input: "y\nn\n", saved: true},
		{name: "confirm both", input: "yes\nyes\n", saved: true, ran: true},
		{name: "automation", yes: true, saved: true, ran: true},
		{name: "preserve existing configuration", input: "y\n", saved: true, ran: true, existing: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv("READYCI_CONFIG_DIR", t.TempDir())
			chdirCLITestRepo(t, "first-test")
			runGitForCLITest(t, "init")
			runGitForCLITest(t, "config", "user.email", "readyci@example.invalid")
			runGitForCLITest(t, "config", "user.name", "Ready CI")
			if err := os.WriteFile("go.mod", []byte("module example.test/first\n"), 0o644); err != nil {
				t.Fatal(err)
			}
			original := "version: 1\nproject_id: existing\nchecks:\n  custom:\n    command: echo existing\n"
			if tc.existing {
				if err := os.WriteFile(".readyci.yml", []byte(original), 0o644); err != nil {
					t.Fatal(err)
				}
			}
			runGitForCLITest(t, "add", ".")
			runGitForCLITest(t, "commit", "-m", "fixture")
			var runs atomic.Int32
			var apiURL string
			handler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				switch {
				case r.URL.Path == "/v1/account":
					writeCLITestJSON(w, 200, preflightapi.AccountUsageResponse{TeamID: "team_test"})
				case r.Method == http.MethodPost && r.URL.Path == "/v1/runs":
					runs.Add(1)
					writeCLITestJSON(w, 201, preflightapi.CreateRunResponse{RunID: "run_first", UploadURL: apiURL + "/upload", Status: preflightapi.StatusAwaitingUpload})
				case r.Method == http.MethodPut && r.URL.Path == "/upload":
					w.WriteHeader(202)
				default:
					http.NotFound(w, r)
				}
			})
			server := httptest.NewServer(successfulExecutionTestHandler(t, handler))
			defer server.Close()
			apiURL = server.URL
			var output bytes.Buffer
			var err error
			if tc.yes {
				err = setupCommand([]string{"--yes", "--api-url", apiURL})
			} else {
				err = guidedSetup(setupOptions{APIURL: apiURL, APIToken: "pfl_execution_fixture", Profile: "remote-ci", Detect: true}, strings.NewReader(tc.input), &output, false)
			}
			if err != nil {
				t.Fatal(err)
			}
			data, err := os.ReadFile(".readyci.yml")
			if tc.saved && err != nil || !tc.saved && !os.IsNotExist(err) {
				t.Fatalf("saved=%t; read config: %v", tc.saved, err)
			}
			if tc.existing && string(data) != original {
				t.Fatal("setup changed existing configuration")
			}
			if (runs.Load() > 0) != tc.ran {
				t.Fatalf("runs=%d, expected execution=%t", runs.Load(), tc.ran)
			}
			if tc.ran && !tc.yes && !strings.Contains(output.String(), "Repeat this check with readyci check --api-url "+apiURL+" --project ") {
				t.Fatal("missing next-step instruction")
			}
		})
	}
}

func TestGuidedSetupPreconditionsDoNotWrite(t *testing.T) {
	for _, scenario := range []string{"missing authentication", "decline login", "invalid authentication", "invalid config", "end of input"} {
		t.Run(scenario, func(t *testing.T) {
			chdirCLITestRepo(t, "preconditions")
			writeFileForRepoMapTest(t, "go.mod", "module fixture\n")
			t.Setenv("READYCI_CONFIG_DIR", t.TempDir())
			t.Setenv("READYCI_API_TOKEN", "")
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if scenario == "invalid authentication" {
					writeCLITestJSON(w, 403, map[string]string{"error": "token denied"})
					return
				}
				writeCLITestJSON(w, 200, preflightapi.AccountUsageResponse{})
			}))
			defer server.Close()
			options := setupOptions{APIURL: server.URL, Profile: "remote-ci", Detect: true}
			if scenario == "invalid authentication" || scenario == "end of input" {
				options.APIToken = "fixture"
			}
			if scenario == "invalid config" {
				if err := os.WriteFile(".readyci.yml", []byte("version: 999\n"), 0o644); err != nil {
					t.Fatal(err)
				}
			}
			input := ""
			if scenario == "decline login" {
				input = "n\n"
			}
			var output bytes.Buffer
			err := guidedSetup(options, strings.NewReader(input), &output, scenario == "missing authentication")
			if scenario == "decline login" {
				if err != nil {
					t.Fatal(err)
				}
			} else if err == nil {
				t.Fatal("missing precondition error")
			}
			data, readErr := os.ReadFile(".readyci.yml")
			if scenario == "invalid config" {
				if readErr != nil || string(data) != "version: 999\n" {
					t.Fatal("invalid configuration was overwritten")
				}
			} else if !os.IsNotExist(readErr) {
				t.Fatal("setup wrote configuration before consent and authentication")
			}
		})
	}
}

func TestSetupInspectionAndInvalidModesDoNotWrite(t *testing.T) {
	chdirCLITestRepo(t, "inspect")
	t.Setenv("READYCI_CONFIG_DIR", t.TempDir())
	t.Setenv("READYCI_API_TOKEN", "")
	for _, flags := range [][]string{{"--preview"}, {"--json"}, {"--preview", "--json"}} {
		if err := setupCommand(flags); err != nil {
			t.Fatalf("%v: %v", flags, err)
		}
	}
	for _, flags := range [][]string{{"--yes", "--json"}, {"--yes", "--print"}, {"--yes", "--write-config"}, {"--preview", "--run"}, {"--preview", "--write-config"}} {
		if err := setupCommand(flags); err == nil {
			t.Fatalf("accepted conflicting options %v", flags)
		}
	}
	readEnd, writeEnd, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	defer readEnd.Close()
	writeEnd.Close()
	previous := os.Stdin
	os.Stdin = readEnd
	defer func() { os.Stdin = previous }()
	if err := setupCommand(nil); err == nil || !strings.Contains(err.Error(), "requires a terminal") {
		t.Fatalf("bare noninteractive setup error: %v", err)
	}
	if _, err := os.Stat(".readyci.yml"); !os.IsNotExist(err) {
		t.Fatal("inspection or invalid modes wrote configuration")
	}
}

func TestGuidedSetupCompactReview(t *testing.T) {
	for _, expand := range []bool{false, true} {
		t.Run(fmt.Sprint(expand), func(t *testing.T) {
			options, runs := newGuidedSetupReviewFixture(t)
			writeFileForRepoMapTest(t, ".github/workflows/test.yml", "jobs:\n  test:\n    runs-on: ubuntu-latest\n    steps:\n      - run: go test -race ./...\n")
			input := "y\nn\n"
			if expand {
				input = "v\n" + input
			}
			var output bytes.Buffer
			stdout, err := captureStdoutForCLITest(t, func() error { return guidedSetup(options, strings.NewReader(input), &output, false) })
			if err != nil {
				t.Fatal(err)
			}
			saved, err := os.ReadFile(".readyci.yml")
			if err != nil {
				t.Fatal(err)
			}
			before, _, _ := strings.Cut(output.String(), "Run this check remotely?")
			if !strings.Contains(before, options.APIURL) || !strings.Contains(before, "team_test") {
				t.Errorf("upload destination missing before confirmation")
			}
			text := output.String()
			if strings.Contains(text, "Choose an existing command") || strings.Contains(text, "-race") || !strings.Contains(text, setupLocalScope) || strings.Contains(text, string(saved)) != expand || runs.Load() != 0 || strings.Contains(stdout, "snapshot_digest:") || strings.Contains(stdout, "proposed_configuration:") {
				t.Fatalf("unexpected setup output: %s %s", text, stdout)
			}
			for _, part := range []string{"go test ./...", "Network", "Runner", "Upload", "v to view YAML", "Run this check remotely?"} {
				if !strings.Contains(text, part) {
					t.Fatalf("missing %q in %s", part, text)
				}
			}
		})
	}
}

func TestSetupRunUsesReviewedProposal(t *testing.T) {
	options, _ := newGuidedSetupReviewFixture(t)
	options.Profile = "strict"
	options.Image = "ubuntu-24.04-ci"
	t.Setenv("READYCI_NETWORK_MODE", "allowlist")
	t.Setenv("READYCI_NETWORK_ALLOWLIST", "example.org")
	report, err := buildSetupReport(options)
	if err != nil {
		t.Fatal(err)
	}
	var preview checkDryRunReport
	if err := setupCheckCommand(options, report, true, func(d checkDryRunReport) { preview = d }); err != nil {
		t.Fatal(err)
	}
	if preview.Check != report.Check || preview.NetworkMode != "none" || len(preview.NetworkAllowlist) != 0 || preview.Image != options.Image {
		t.Fatalf("setup re-inferred a different check: %q, network=%s %v, image=%s", preview.Check, preview.NetworkMode, preview.NetworkAllowlist, preview.Image)
	}
	if _, err := os.Stat(".readyci.yml"); !os.IsNotExist(err) {
		t.Fatal("preview wrote the proposal")
	}
}

func TestSetupPreferredCheckSkipsInstallers(t *testing.T) {
	for _, installer := range []string{"dependencies", "ci"} {
		t.Run(installer, func(t *testing.T) {
			options, _ := newGuidedSetupReviewFixture(t)
			writeFileForRepoMapTest(t, ".readyci.yml", fmt.Sprintf(`version: 1
network:
  warm_mode: allowlist
  warm_allowlist: [example.org]
checks:
  %s:
    command: echo installing
  spec:
    dependency_check: %s
    command: echo testing
`, installer, installer))
			report, err := buildSetupReport(options)
			if err != nil {
				t.Fatal(err)
			}
			if report.Check != "spec" || !strings.Contains(strings.Join(report.Next, " "), "--open spec") {
				t.Fatalf("default check %q next %v", report.Check, report.Next)
			}
			var preview checkDryRunReport
			if err := setupCheckCommand(options, report, true, func(d checkDryRunReport) { preview = d }); err != nil || preview.Command != "echo testing" {
				t.Fatalf("wrong consumer preview: %q, %v", preview.Command, err)
			}
		})
	}
}

func TestSetupNextPreservesUnsavedOptions(t *testing.T) {
	options, _ := newGuidedSetupReviewFixture(t)
	options.Profile, options.CheckName, options.Image = "strict", "go", "ubuntu-24.04-ci"
	for _, replace := range []bool{false, true} {
		if replace {
			writeFileForRepoMapTest(t, ".readyci.yml", "version: 1\nchecks:\n  old:\n    command: echo old\n")
			options.Force = true
		}
		report, err := buildSetupReport(options)
		if err != nil {
			t.Fatal(err)
		}
		next := strings.Join(report.Next, " ")
		for _, want := range []string{"readyci setup ", "--profile strict", "--image ubuntu-24.04-ci", "--check go"} {
			if !strings.Contains(next, want) || strings.Contains(next, "--force") != replace {
				t.Errorf("wrong next command for replacement=%t: %s", replace, next)
				break
			}
		}
	}
}

func TestSetupCheckNameIsPositional(t *testing.T) {
	options, _ := newGuidedSetupReviewFixture(t)
	writeFileForRepoMapTest(t, ".readyci.yml", "version: 1\nchecks:\n  -spec:\n    command: echo test\n")
	report, err := buildSetupReport(options)
	if err != nil {
		t.Fatal(err)
	}
	var preview checkDryRunReport
	if err := setupCheckCommand(options, report, true, func(d checkDryRunReport) { preview = d }); err != nil || preview.Check != "-spec" || !strings.Contains(strings.Join(report.Next, " "), "--open -- -spec") {
		t.Fatalf("check=%q next=%v err=%v", preview.Check, report.Next, err)
	}
}

func TestSetupInventoryDoesNotReportExistingCheckAsReady(t *testing.T) {
	options, _ := newGuidedSetupReviewFixture(t)
	writeFileForRepoMapTest(t, ".readyci.yml", "version: 1\nchecks:\n  old:\n    command: echo old\n")
	writeFileForRepoMapTest(t, "Makefile", "test:\n\techo tests\n")
	options.Force, options.ImportSource = true, "make"
	report, err := buildSetupReport(options)
	if err != nil {
		t.Fatal(err)
	}
	if report.SelectionStatus != "available" || report.Check != "" || report.Environment.WorkerCapability != nil || report.Environment.Status == "ready" {
		t.Fatalf("inventory selected %q: %s %s", report.Check, report.SelectionStatus, report.Environment.Status)
	}
}

func TestSetupExistingStrictKeepsNetworkRestriction(t *testing.T) {
	options, _ := newGuidedSetupReviewFixture(t)
	options.Profile = "strict"
	t.Setenv("READYCI_NETWORK_MODE", "none")
	writeFileForRepoMapTest(t, ".readyci.yml", `version: 1
network: {mode: allowlist, allowlist: [example.org]}
checks:
  test:
    command: echo test
`)
	report, err := buildSetupReport(options)
	if err != nil {
		t.Fatal(err)
	}
	if report.plan == nil || report.plan.Options.NetworkMode != "none" {
		t.Fatalf("expected ambient restriction, got %+v", report.Environment)
	}
}

func TestGuidedSetupCombinedUpload(t *testing.T) {
	options, runs := newGuidedSetupReviewFixture(t)
	writeFileForRepoMapTest(t, ".readyci.yml", `version: 1
network: {mode: none, warm_mode: allowlist, warm_allowlist: [example.org]}
checks:
  dependencies:
    sync: {exclude: [shared.txt, tests.txt]}
    command: echo install
  test:
    sync: {exclude: [shared.txt, installer.txt]}
    command: echo test
`)
	for _, path := range []string{"shared.txt", "tests.txt", "installer.txt"} {
		writeFileForRepoMapTest(t, path, "fixture")
		runGitForCLITest(t, "add", path)
	}
	var out bytes.Buffer
	if err := guidedSetup(options, strings.NewReader("n\n"), &out, false); err != nil {
		t.Fatal(err)
	}
	if runs.Load() != 0 || !strings.Contains(out.String(), "1 tracked omitted") || !strings.Contains(out.String(), "shared.txt") || strings.Contains(out.String(), "installer.txt") || strings.Contains(out.String(), "tests.txt") {
		t.Fatal(out.String())
	}
}

func TestSetupRejectsNestedProposal(t *testing.T) {
	options, runs := newGuidedSetupReviewFixture(t)
	writeFileForRepoMapTest(t, "web/package.json", `{"scripts":{"test":"node --test"}}`)
	t.Chdir("web")
	if _, err := captureStdoutForCLITest(t, func() error { return setupCommand([]string{"--print", "--project", "fixture"}) }); err == nil || !strings.Contains(err.Error(), "repository root") {
		t.Errorf("nested print: %v", err)
	}
	err := guidedSetup(options, strings.NewReader(""), io.Discard, true)
	if err == nil || !strings.Contains(err.Error(), "repository root") || runs.Load() != 0 || fileExists(".readyci.yml") {
		t.Fatalf("nested proposal: %v, runs=%d", err, runs.Load())
	}
}

func TestGuidedSetupInstallerConsent(t *testing.T) {
	options, _ := newGuidedSetupReviewFixture(t)
	t.Setenv("READYCI_REGION", "us-west-1")
	t.Setenv("READYCI_TIMEOUT", "7m")
	artifact := preflightapi.PnpmRuntimeCatalog()[0]
	goArchive := preflightapi.GoRuntimeCatalog()[0]
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/v1/account" {
			writeCLITestJSON(w, 200, preflightapi.AccountUsageResponse{})
			return
		}
		if r.URL.Path != "/v1/workers/capability" {
			http.NotFound(w, r)
			return
		}
		var req preflightapi.WorkerCapabilityCheckRequest
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			t.Error(err)
		}
		res := preflightapi.WorkerCapabilityCheckResponse{Claimable: true, UploadCapable: true, Policy: &preflightapi.WorkerCapabilityPolicy{Allowed: true}}
		if req.Spec.NetworkMode == "allowlist" {
			res.RuntimePreparation = []preflightapi.RuntimeArchive{artifact, goArchive}
		}
		writeCLITestJSON(w, 200, res)
	}))
	defer server.Close()
	options.APIURL = server.URL
	writeFileForRepoMapTest(t, ".readyci.yml", `version: 1
region: us-east-1
retries: 2
network: {mode: none, warm_mode: allowlist, warm_allowlist: [registry.npmjs.org]}
artifacts: {paths: ["reports/*.xml", "artifacts/log.txt"]}
checks:
  dependencies:
    artifact_paths: [installer/output.log]
    prepare: echo pre-install
    steps:
      - name: install
        command: echo install-step
      - name: clean
        command: echo clean-step
        always: true
    post: echo post-install
    always: echo final-install
  test:
    cache: {paths: [build/cache], key_files: [deps.lock]}
    keep_failed: true
    command: echo test
`)
	var out bytes.Buffer
	if err := guidedSetup(options, strings.NewReader("n\n"), &out, false); err != nil {
		t.Fatalf("%v %s", err, out.String())
	}
	before, _, ok := strings.Cut(out.String(), "Run this check remotely?")
	if strings.Count(before, `cache-only path="build/cache" key_file="deps.lock"`) != 2 {
		t.Errorf("expected resolved caches for both installer and consumer before confirmation: %s", before)
	}
	for _, want := range []string{"Prepare Go " + goArchive.Version, "pre-install", "install-step", "clean-step", "post-install", "final-install", "registry.npmjs.org", artifact.Version, artifact.SHA256, fmt.Sprintf("%d bytes", artifact.SizeBytes), "keep_failed", "reports/*.xml", "artifacts/log.txt", "installer/output.log", "us-west-1", "420s", "retries 2"} {
		if !ok || !strings.Contains(before, want) {
			t.Errorf("missing %s before confirmation", want)
		}
	}
}

func TestSetupRepeatUsesEffectiveDestination(t *testing.T) {
	options, _ := newGuidedSetupReviewFixture(t)
	writeFileForRepoMapTest(t, ".readyci.yml", "version: 1\nproject_id: saved\nchecks:\n  unit:\n    command: echo test\n")
	var output bytes.Buffer
	if err := guidedSetup(options, strings.NewReader("y\n"), &output, false); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(output.String(), "readyci check --api-url "+options.APIURL+" --project "+options.ProjectID+" unit") {
		t.Fatal(output.String())
	}
}

func TestSetupRepeatPreservesGeneratedNetwork(t *testing.T) {
	for _, profile := range []string{"strict", "remote-ci"} {
		t.Run(profile, func(t *testing.T) {
			options, _ := newGuidedSetupReviewFixture(t)
			t.Setenv("READYCI_NETWORK_MODE", "allowlist")
			t.Setenv("READYCI_NETWORK_ALLOWLIST", "ambient.example.org")
			options.Profile = profile
			want := "--network-mode none --network-allowlist="
			if profile != "strict" {
				options.NetworkAllowlist = []string{"proxy.golang.org"}
				want = "--network-mode allowlist --network-allowlist=proxy.golang.org"
			}
			var output bytes.Buffer
			if err := guidedSetup(options, strings.NewReader("y\ny\n"), &output, false); err != nil {
				t.Fatal(err)
			}
			if !strings.Contains(output.String(), want) {
				t.Fatal(output.String())
			}
		})
	}
}

func TestGuidedSetupShowsDeferredSteps(t *testing.T) {
	var out bytes.Buffer
	printGuidedCheck(&out, checkDryRunReport{Steps: []checkStepReport{{Name: "cleanup", Command: "echo done", Always: true}, {Name: "tests", Command: "pytest"}}})
	if !strings.Contains(out.String(), "cleanup (always)") || strings.Index(out.String(), "echo done") < strings.Index(out.String(), "pytest") {
		t.Fatal(out.String())
	}
}

func TestSetupEmptyDirectoryBeforeAuthentication(t *testing.T) {
	chdirCLITestRepo(t, "empty")
	t.Setenv("READYCI_CONFIG_DIR", t.TempDir())
	t.Setenv("READYCI_API_TOKEN", "")
	err := setupCommand([]string{"--yes", "--project", "empty"})
	if err == nil || normalizeCLIError(err).ExitCode != 2 || !strings.Contains(err.Error(), "configuration required") || fileExists(".readyci.yml") {
		t.Fatalf("empty setup: %v", err)
	}
}

func TestGuidedSetupShowsUploadMode(t *testing.T) {
	options, _ := newGuidedSetupReviewFixture(t)
	for _, mode := range []string{"staged", "working"} {
		writeFileForRepoMapTest(t, ".readyci.yml", "version: 1\nchecks:\n  test:\n    changes: "+mode+"\n    command: echo test\n")
		var out bytes.Buffer
		if err := guidedSetup(options, strings.NewReader("n\n"), &out, false); err != nil {
			t.Fatal(err)
		}
		if !strings.Contains(out.String(), "Upload   "+mode) {
			t.Errorf("mode %q omitted from upload", mode)
		}
	}
}

func TestSetupForcedReplacementPlanSource(t *testing.T) {
	options, _ := newGuidedSetupReviewFixture(t)
	writeFileForRepoMapTest(t, ".readyci.yml", "version: 1\nchecks:\n  docs:\n    command: echo docs\n")
	options.Force = true
	for _, save := range []bool{false, true} {
		options.WriteConfig = save
		report, err := buildSetupReport(options)
		if err != nil {
			t.Fatal(err)
		}
		var preview checkDryRunReport
		if err := setupCheckCommand(options, report, true, func(d checkDryRunReport) { preview = d }); err != nil {
			t.Fatal(err)
		}
		if preview.Check == "docs" || (preview.ConfigPath == inferredConfigPath) == save {
			t.Errorf("saved=%v, check %q from %q", save, preview.Check, preview.ConfigPath)
		}
	}
}

func TestGuidedSetupRejectsEditDuringSavedPreflight(t *testing.T) {
	options, _ := newGuidedSetupReviewFixture(t)
	server := httptest.NewServer(successfulExecutionTestHandler(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/v1/account" {
			if _, err := os.Stat(".readyci.yml"); err == nil {
				if err := os.WriteFile(".readyci.yml", []byte("version: 1\nchecks:\n  custom:\n    command: echo changed\n"), 0644); err != nil {
					t.Error(err)
				}
			}
			writeCLITestJSON(w, 200, preflightapi.AccountUsageResponse{TeamID: "team_test"})
			return
		}
		http.NotFound(w, r)
	})))
	defer server.Close()
	options.APIURL = server.URL
	var out bytes.Buffer
	err := guidedSetup(options, strings.NewReader("y\nn\n"), &out, false)
	if err == nil || !strings.Contains(err.Error(), "configuration changed") || strings.Contains(out.String(), "Run this check remotely?") {
		t.Errorf("preflight edit accepted: %v %s", err, out.String())
	}
}

func TestGuidedSetupNamesMatrixVariants(t *testing.T) {
	options, _ := newGuidedSetupReviewFixture(t)
	for _, suites := range []string{"unit", "unit,integration"} {
		writeFileForRepoMapTest(t, ".readyci.yml", "version: 1\nchecks:\n  test:\n    matrix: {SUITE: ["+suites+"]}\n    command: npm run \"$SUITE\"\n")
		var output bytes.Buffer
		if err := guidedSetup(options, strings.NewReader("n\n"), &output, false); err != nil {
			t.Fatal(err)
		}
		before, _, ok := strings.Cut(output.String(), "Run this check remotely?")
		for _, suite := range strings.Split(suites, ",") {
			if !ok || !strings.Contains(before, "SUITE="+suite) {
				t.Errorf("matrix %q before consent: %s", suites, before)
			}
		}
	}
}

func TestSetupProposalFromRootSymlink(t *testing.T) {
	newGuidedSetupReviewFixture(t)
	root, err := os.Getwd()
	if err != nil {
		t.Fatal(err)
	}
	link := filepath.Join(t.TempDir(), "alias")
	if err := os.Symlink(root, link); err != nil {
		t.Fatal(err)
	}
	t.Chdir(link)
	t.Setenv("PWD", link)
	if _, err := captureStdoutForCLITest(t, func() error { return setupCommand([]string{"--print", "--project", "fixture"}) }); err != nil {
		t.Fatal(err)
	}
}

func TestGuidedSetupShowsGeneratedConflict(t *testing.T) {
	options, _ := newGuidedSetupReviewFixture(t)
	if err := os.Remove("go.mod"); err != nil {
		t.Fatal(err)
	}
	writeFileForRepoMapTest(t, "package.json", `{"scripts":{"test":"node --test"}}`)
	writeFileForRepoMapTest(t, ".nvmrc", "22")
	writeFileForRepoMapTest(t, ".node-version", "24")
	runGitForCLITest(t, "add", ".")
	var output bytes.Buffer
	_, err := captureStdoutForCLITest(t, func() error { return guidedSetup(options, strings.NewReader("y\nn\n"), &output, false) })
	if err != nil {
		t.Fatal(err)
	}
	before, after, _ := strings.Cut(output.String(), "Save this configuration?")
	run, _, _ := strings.Cut(after, "Run this check remotely?")
	for _, text := range []string{before, run} {
		if !strings.Contains(text, `conflicts with the selected node requirement "22"`) || !strings.Contains(text, ".node-version") {
			t.Errorf("missing runtime review: %s", text)
		}
	}
}
