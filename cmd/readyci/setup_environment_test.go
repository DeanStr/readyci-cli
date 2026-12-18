package main

import (
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/DeanStr/readyci-cli/pkg/config"
	"github.com/DeanStr/readyci-cli/pkg/preflightapi"
)

func TestSetupEnvironmentPreservesRuntimeRequirementsWithoutResolvingAliases(t *testing.T) {
	root := t.TempDir()
	for path, value := range map[string]string{
		".nvmrc": "20.19.0\n", "web/.node-version": "lts/*\n", "unrelated/.nvmrc": "99.0.0\n",
		"package.json":        `{"engines":{"node":">=20"},"packageManager":"pnpm@9.15.0"}`,
		"go.mod":              "module example.test/requirements\ngo 1.25.13\ntoolchain go1.25.14\n",
		"Cargo.toml":          "[package]\nname = \"example\"\nrust-version = \"1.96\"\n",
		"rust-toolchain.toml": "[toolchain]\nchannel = \"nightly-2026-10-17\"\n",
		"global.json":         `{"sdk":{"version":"11.0.100-rc.1.26420.103"}}`,
	} {
		writeFileForRepoMapTest(t, filepath.Join(root, path), value)
	}
	requirements, warnings := setupRuntimeRequirements(root, []string{"cd web && npm test", "go test ./...", "cargo test", "dotnet test"})
	if len(warnings) > 0 {
		t.Fatalf("unexpected warnings: %v", warnings)
	}
	encoded, _ := json.Marshal(requirements)
	for _, wanted := range []string{"20.19.0", "lts/*", "pnpm@9.15.0", "1.25.13", "go1.25.14", "1.96", "nightly-2026-10-17", "11.0.100-rc.1.26420.103"} {
		if !strings.Contains(string(encoded), wanted) {
			t.Fatalf("missing requirement %s in %s", wanted, encoded)
		}
	}
	if strings.Contains(string(encoded), "99.0.0") {
		t.Fatal("requirements included an unrelated subproject")
	}
}

func TestSetupRuntimeRequirementsDoNotExecuteOrReadOutsideSource(t *testing.T) {
	root, outside := t.TempDir(), t.TempDir()
	writeFileForRepoMapTest(t, filepath.Join(outside, ".nvmrc"), "99.0.0\n")
	if err := os.Symlink(outside, filepath.Join(root, "linked")); err != nil {
		t.Skip(err)
	}
	marker := filepath.Join(root, "executed")
	writeFileForRepoMapTest(t, filepath.Join(root, ".nvmrc"), "$(touch "+marker+")\n")
	requirements, warnings := setupRuntimeRequirements(root, []string{"cd linked && npm test", "cd ../outside && npm test"})
	if len(requirements) != 0 || len(warnings) < 1 || strings.Contains(warnings[0], marker) {
		t.Fatalf("unsafe declaration was inspected or exposed: requirements=%+v warnings=%v", requirements, warnings)
	}
	if _, err := os.Stat(marker); !os.IsNotExist(err) {
		t.Fatal("runtime declaration executed locally")
	}
}

func TestSetupEnvironmentPreflightsResolvedPolicyFields(t *testing.T) {
	chdirCLITestRepo(t, "environment-policy")
	var observed preflightapi.WorkerCapabilityCheckRequest
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v1/workers/capability" {
			t.Errorf("unexpected API request %s", r.URL.Path)
			http.NotFound(w, r)
			return
		}
		if err := json.NewDecoder(r.Body).Decode(&observed); err != nil {
			t.Error(err)
		}
		writeCLITestJSON(w, http.StatusOK, preflightapi.WorkerCapabilityCheckResponse{
			Policy:  &preflightapi.WorkerCapabilityPolicy{Allowed: false, StatusCode: http.StatusBadRequest, Code: "request_invalid", Message: "network_mode is not allowed for this team"},
			Reasons: []string{"policy: network_mode is not allowed for this team"},
		})
	}))
	defer server.Close()
	trueValue := true
	cfg := config.ProjectConfig{
		Image: "ubuntu-24.04-ci-docker", RunnerSize: "large", TimeoutSeconds: 1234,
		Cache: config.CacheConfig{Mode: "cache-only", Size: "10GiB"}, Network: config.NetworkConfig{Mode: "default"},
		Checks: map[string]config.CheckConfig{"ci": {Command: "echo tests", Docker: &trueValue}},
	}
	report := setupReport{ConfigStatus: "ok", AuthStatus: "ok", Check: "ci", ProjectID: "environment-policy"}
	reconcileSetupEnvironment(setupOptions{APIURL: server.URL, APIToken: "pfl_environment_fixture"}, cfg, &report)
	if observed.Spec.TimeoutSeconds != 1234 || observed.Spec.CacheMode != "cache-only" || observed.Spec.CacheLaneSizeBytes != 10<<30 || observed.Spec.NetworkMode != "default" || !observed.Spec.Docker || observed.Spec.RunnerSize != "large" {
		t.Fatalf("preflight omitted resolved limits: %+v", observed.Spec)
	}
	if observed.Spec.Region != "" {
		t.Fatalf("defaulted region bypassed server project-home resolution: %q", observed.Spec.Region)
	}
	if report.Environment == nil || report.Environment.Status != "blocked" {
		t.Fatalf("policy denial was not exposed: %+v", report.Environment)
	}
	err := normalizeCLIError(validateSetupEnvironment(report.Environment))
	if err.Classification != preflightapi.ClassificationConfigInvalid || err.ExitCode != cliExitUsageOrConfig {
		t.Fatalf("policy denial lost API classification: %+v", err)
	}
}

func TestSetupEnvironmentDistinguishesUnavailableWorkers(t *testing.T) {
	environment := &setupEnvironmentReport{Status: "blocked", Blockers: []string{"image is not advertised"}, WorkerCapability: &workerCapabilityReport{Policy: &preflightapi.WorkerCapabilityPolicy{Allowed: true}}}
	err := normalizeCLIError(validateSetupEnvironment(environment))
	if err.Classification != preflightapi.ClassificationWorkerUnavailable || err.ExitCode != cliExitTemporaryUnavailable || !err.Retryable {
		t.Fatalf("worker unavailability was misclassified: %+v", err)
	}
}

func TestSetupEnvironmentUsesSessionSourceUploadAdmission(t *testing.T) {
	for _, scenario := range []struct {
		name           string
		claimable      bool
		allowed        bool
		wantBlocker    string
		classification string
		exitCode       int
	}{
		{name: "claimable worker without direct upload URL", claimable: true, allowed: true},
		{name: "worker unavailable", allowed: true, wantBlocker: "image is not advertised", classification: preflightapi.ClassificationWorkerUnavailable, exitCode: cliExitTemporaryUnavailable},
		{name: "policy denied despite claimable worker", claimable: true, wantBlocker: "runner policy denies request", classification: preflightapi.ClassificationConfigInvalid, exitCode: cliExitUsageOrConfig},
	} {
		t.Run(scenario.name, func(t *testing.T) {
			chdirCLITestRepo(t, "environment-session-source")
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.URL.Path != "/v1/workers/capability" {
					t.Errorf("unexpected API request %s", r.URL.Path)
					http.NotFound(w, r)
					return
				}
				policy := &preflightapi.WorkerCapabilityPolicy{Allowed: scenario.allowed}
				if !scenario.allowed {
					policy.StatusCode, policy.Code, policy.Message = http.StatusBadRequest, "request_invalid", "runner policy denies request"
				}
				writeCLITestJSON(w, http.StatusOK, preflightapi.WorkerCapabilityCheckResponse{
					Claimable: scenario.claimable, Policy: policy,
					Reasons: []string{"image is not advertised"}, UploadReasons: []string{"bundle upload URL is not advertised"},
				})
			}))
			defer server.Close()
			cfg := config.ProjectConfig{Checks: map[string]config.CheckConfig{"ci": {Command: "go test ./...", RuntimeRequirements: map[string]string{"go": "installed"}}}}
			report := setupReport{ConfigStatus: "ok", AuthStatus: "ok", Check: "ci", ProjectID: "environment-session-source"}
			reconcileSetupEnvironment(setupOptions{APIURL: server.URL, APIToken: "pfl_environment_fixture"}, cfg, &report)
			if report.Environment == nil {
				t.Fatal("setup omitted environment preflight")
			}
			err := validateSetupEnvironment(report.Environment)
			if scenario.wantBlocker == "" {
				if err != nil || report.Environment.Status == "blocked" || len(report.Environment.Blockers) != 0 {
					t.Fatalf("session object-store upload incorrectly requires a worker upload URL: report=%+v error=%v", report.Environment, err)
				}
				return
			}
			if err == nil || report.Environment.Status != "blocked" || !strings.Contains(err.Error(), scenario.wantBlocker) {
				t.Fatalf("setup omitted required admission blocker %q: report=%+v error=%v", scenario.wantBlocker, report.Environment, err)
			}
			if strings.Contains(strings.Join(report.Environment.Blockers, "; "), "bundle upload URL") {
				t.Fatalf("worker-local upload diagnostics leaked into session admission: %+v", report.Environment)
			}
			cliErr := normalizeCLIError(err)
			if cliErr.Classification != scenario.classification || cliErr.ExitCode != scenario.exitCode {
				t.Fatalf("wrong admission error: %+v", cliErr)
			}
		})
	}
}

func TestGuidedSetupEnvironmentPolicyStopsBeforeSourcePreview(t *testing.T) {
	root := chdirCLITestRepo(t, "environment-no-upload")
	t.Setenv("READYCI_CONFIG_DIR", t.TempDir())
	writeFileForRepoMapTest(t, filepath.Join(root, ".readyci.yml"), "version: 1\nproject_id: environment-no-upload\nchecks:\n  ci:\n    command: echo tests\nnetwork:\n  mode: default\n")
	capabilityCalls := 0
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/v1/account":
			writeCLITestJSON(w, http.StatusOK, preflightapi.AccountUsageResponse{TeamID: "team_environment"})
		case "/v1/workers/capability":
			capabilityCalls++
			writeCLITestJSON(w, http.StatusOK, preflightapi.WorkerCapabilityCheckResponse{
				Policy:  &preflightapi.WorkerCapabilityPolicy{Allowed: false, StatusCode: http.StatusBadRequest, Code: "request_invalid", Message: "network_mode is not allowed for this team"},
				Reasons: []string{"policy: network_mode is not allowed for this team"},
			})
		default:
			t.Errorf("setup continued beyond environment preflight: %s %s", r.Method, r.URL.Path)
			http.NotFound(w, r)
		}
	}))
	defer server.Close()
	err := guidedSetup(setupOptions{APIURL: server.URL, APIToken: "pfl_environment_fixture", ProjectID: "environment-no-upload"}, strings.NewReader(""), io.Discard, true)
	if err == nil || !strings.Contains(err.Error(), "network_mode is not allowed") || capabilityCalls != 1 {
		t.Fatalf("guided setup did not stop at authoritative preflight: calls=%d error=%v", capabilityCalls, err)
	}
}

func TestSetupRequiresEffectivePolicyBeforeUpload(t *testing.T) {
	for _, scenario := range []string{"missing policy", "unavailable endpoint", "explicit denied run"} {
		t.Run(scenario, func(t *testing.T) {
			root := chdirCLITestRepo(t, "environment-contract")
			t.Setenv("READYCI_CONFIG_DIR", t.TempDir())
			writeFileForRepoMapTest(t, filepath.Join(root, ".readyci.yml"), "version: 1\nproject_id: environment-contract\nchecks:\n  ci:\n    command: go test ./...\n    runtime_requirements: {go: installed}\n")
			requests := 0
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				requests++
				switch r.URL.Path {
				case "/v1/account":
					writeCLITestJSON(w, http.StatusOK, preflightapi.AccountUsageResponse{})
				case "/v1/workers/capability":
					if scenario == "unavailable endpoint" {
						writeCLITestJSON(w, http.StatusServiceUnavailable, map[string]string{"error": "capability service unavailable"})
					} else if scenario == "missing policy" {
						writeCLITestJSON(w, http.StatusOK, preflightapi.WorkerCapabilityCheckResponse{Claimable: true, UploadCapable: true})
					} else {
						writeCLITestJSON(w, http.StatusOK, preflightapi.WorkerCapabilityCheckResponse{Policy: &preflightapi.WorkerCapabilityPolicy{Allowed: false, StatusCode: http.StatusBadRequest, Code: "request_invalid", Message: "runner policy denies request"}, Reasons: []string{"runner policy denies request"}})
					}
				default:
					t.Errorf("setup proceeded to source or execution despite unavailable policy: %s", r.URL.Path)
					http.NotFound(w, r)
				}
			}))
			defer server.Close()
			_, err := captureStdoutForCLITest(t, func() error {
				return setupCommand([]string{"--api-url", server.URL, "--token", "pfl_environment_fixture", "--run"})
			})
			if err == nil || requests != 2 {
				t.Fatalf("setup must stop before source preparation: requests=%d error=%v", requests, err)
			}
			if scenario == "unavailable endpoint" && !normalizeCLIError(err).Retryable {
				t.Fatalf("temporary preflight error lost retry semantics: %v", err)
			}
		})
	}
}

func TestSetupContainerRuntimeReviewUsesThePinnedImage(t *testing.T) {
	root := chdirCLITestRepo(t, "container-runtime")
	writeFileForRepoMapTest(t, filepath.Join(root, ".python-version"), "3.12.3\n")
	image := "python@sha256:" + strings.Repeat("a", 64)
	cfg := config.ProjectConfig{Image: "ubuntu-24.04-ci-docker", Checks: map[string]config.CheckConfig{
		"test": {Command: "python -m pytest", Docker: boolPtr(true), Container: image},
	}}
	report := setupReport{ConfigStatus: "ok", Check: "test", ProjectID: "container-runtime"}
	reconcileSetupEnvironment(setupOptions{}, cfg, &report)
	notes := strings.Join(setupUnresolvedNotes(report.Environment.Unresolved), "\n")
	for _, want := range []string{"pinned job image", image, "3.12.3", ".python-version"} {
		if !strings.Contains(notes, want) {
			t.Fatalf("missing %q in container runtime guidance: %s", want, notes)
		}
	}
	if strings.Contains(notes, "runtime_requirements") || len(report.Environment.Blockers) != 0 {
		t.Fatalf("unusable container guidance: %+v", report.Environment)
	}
}

// A configuration readyci check accepts is never blocked by repository
// runtime declarations; declarations it does not seal become review notes.
func TestSetupEnvironmentReviewsUnsealedDeclaredRuntimes(t *testing.T) {
	for _, test := range []struct {
		name         string
		requirements map[string]string
		noted        bool
	}{{"other runtime only", map[string]string{"node": "24"}, true}, {"weaker Python bound", map[string]string{"python": ">=3.8"}, true}, {"stronger exact Python", map[string]string{"python": "3.12.3"}, false}, {"no runtime requirements", nil, true}} {
		t.Run(test.name, func(t *testing.T) {
			root := chdirCLITestRepo(t, "runtime-requirement-binding")
			writeFileForRepoMapTest(t, filepath.Join(root, "pyproject.toml"), "[project]\nrequires-python = '>=3.9,<4'\n")
			calls := 0
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				calls++
				writeCLITestJSON(w, http.StatusOK, preflightapi.WorkerCapabilityCheckResponse{Claimable: true, Policy: &preflightapi.WorkerCapabilityPolicy{Allowed: true}, ScratchSizeBytes: 16 << 30})
			}))
			defer server.Close()
			cfg := config.ProjectConfig{Checks: map[string]config.CheckConfig{"test": {Command: "python3 -m pytest", RuntimeRequirements: test.requirements}}}
			report := setupReport{ConfigStatus: "ok", AuthStatus: "ok", Check: "test", ProjectID: "runtime-requirement-binding"}
			reconcileSetupEnvironment(setupOptions{APIURL: server.URL, APIToken: "pfl_fixture"}, cfg, &report)
			if calls != 1 || len(report.Environment.Blockers) != 0 || validateSetupEnvironment(report.Environment) != nil {
				t.Fatalf("runtime declarations blocked an accepted configuration: %+v", report.Environment)
			}
			noted := strings.Contains(strings.Join(setupUnresolvedNotes(report.Environment.Unresolved), "\n"), `Runtime review: repository runtime declarations narrow python to`)
			if noted != test.noted || setupWarningsRepeatUnresolvedNotes(report.Environment) {
				t.Fatalf("unsealed declaration review = %v, want %v once: unresolved=%v warnings=%v", noted, test.noted, report.Environment.Unresolved, report.Environment.Warnings)
			}
			// An unsealed declaration is unresolved: the runner is compatible,
			// but the environment is not ready until a run confirms it.
			wantStatus := "ready"
			if test.noted {
				wantStatus = "review_required"
				if kinds := setupUnresolvedKinds(report.Environment.Unresolved); len(kinds) != 1 || kinds[0] != setupUnresolvedRuntimeDeclarationNotApplied || report.Environment.Unresolved[0].Subject != "python" || report.Environment.Unresolved[0].Source != "pyproject.toml (requires-python)" {
					t.Fatalf("unsealed declaration is not a structured unresolved item: %+v", report.Environment.Unresolved)
				}
			}
			if report.Environment.Status != wantStatus {
				t.Fatalf("status = %q, want %q: %+v", report.Environment.Status, wantStatus, report.Environment)
			}
		})
	}
}

func TestSetupUnversionedRuntimePresenceReachesAuthoritativeMatching(t *testing.T) {
	chdirCLITestRepo(t, "runtime-presence-matching")
	var observed preflightapi.WorkerCapabilityCheckRequest
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if err := json.NewDecoder(r.Body).Decode(&observed); err != nil {
			t.Error(err)
		}
		writeCLITestJSON(w, http.StatusOK, preflightapi.WorkerCapabilityCheckResponse{Policy: &preflightapi.WorkerCapabilityPolicy{Allowed: true}, Reasons: []string{"runtime python requires installed; selected image advertises []"}})
	}))
	defer server.Close()
	cfg := config.ProjectConfig{Checks: map[string]config.CheckConfig{"test": {Command: "python3 -m pytest", RuntimeRequirements: map[string]string{"python": "installed"}}}}
	report := setupReport{ConfigStatus: "ok", AuthStatus: "ok", Check: "test", ProjectID: "runtime-presence-matching"}
	reconcileSetupEnvironment(setupOptions{APIURL: server.URL, APIToken: "pfl_fixture"}, cfg, &report)
	if observed.Spec.RuntimeRequirements["python"] != "installed" || report.Environment.Status != "blocked" || report.Environment.RuntimeStatus == "compatible" {
		t.Fatalf("presence was not enforced in admission request=%+v environment=%+v", observed, report.Environment)
	}
	if err := normalizeCLIError(validateSetupEnvironment(report.Environment)); err.ExitCode != cliExitTemporaryUnavailable {
		t.Fatalf("wrong missing-runtime result %+v", err)
	}
}

func TestSetupEnvironmentDisclosesExactApprovedGoSDKPreparation(t *testing.T) {
	root := chdirCLITestRepo(t, "go-sdk-preparation")
	writeFileForRepoMapTest(t, filepath.Join(root, "go.mod"), "module example.com/tests\ngo 1.27.0\n")
	writeFileForRepoMapTest(t, filepath.Join(root, ".go-version"), "1.27.2\n")
	var artifact preflightapi.RuntimeArchive
	for _, candidate := range preflightapi.GoRuntimeCatalog() {
		if candidate.Version == "1.27.2" {
			artifact = candidate
		}
	}
	var observed preflightapi.WorkerCapabilityCheckRequest
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if err := json.NewDecoder(r.Body).Decode(&observed); err != nil {
			t.Error(err)
		}
		writeCLITestJSON(w, http.StatusOK, preflightapi.WorkerCapabilityCheckResponse{Claimable: true, Policy: &preflightapi.WorkerCapabilityPolicy{Allowed: true}, RuntimePreparation: []preflightapi.RuntimeArchive{artifact}})
	}))
	defer server.Close()
	cfg := config.ProjectConfig{TimeoutSeconds: 300, Network: config.NetworkConfig{Mode: "allowlist", Allowlist: []string{"dl.google.com"}}, Checks: map[string]config.CheckConfig{"go": {Command: "go test ./...", RuntimeRequirements: map[string]string{"go": ">=1.27.0,1.27.2"}}}}
	report := setupReport{ConfigStatus: "ok", AuthStatus: "ok", Check: "go", ProjectID: "go-sdk-preparation"}
	reconcileSetupEnvironment(setupOptions{APIURL: server.URL, APIToken: "pfl_fixture"}, cfg, &report)
	if report.Environment.Status != "ready" || report.Environment.RuntimeStatus != "preparation_required" || len(report.Environment.RuntimePreparation) != 1 || report.Environment.RuntimePreparation[0] != artifact {
		t.Fatalf("approved SDK not disclosed %+v", report.Environment)
	}
	if observed.Spec.Command != "go test ./..." || observed.Spec.TimeoutSeconds != 300 || len(observed.Spec.NetworkAllowlist) != 1 || observed.Spec.NetworkAllowlist[0] != "dl.google.com" {
		t.Fatalf("SDK preparation changed test scope, budget or network policy %+v", observed.Spec)
	}
}

func TestSetupPackageConfigurationReadiness(t *testing.T) {
	for _, tc := range []struct {
		name, command, manifest, exclude, kind string
	}{
		{"omitted tracked configuration", "npm test", "{}", ".npmrc*", "package_config_excluded"},
		{"included tracked configuration", "npm test", "{}", "", ""},
		{"Yarn Classic", "yarn test", `{"packageManager":"yarn@1.22.22"}`, ".npmrc*", "package_config_excluded"},
		{"modern Yarn", "yarn test", `{"packageManager":"yarn@4.9.2"}`, ".npmrc*", ""},
		{"unrelated command", "go test ./...", "{}", ".npmrc*", ""},
		{"unsealed development manager", "pnpm test", `{"devEngines":{"packageManager":{"name":"pnpm","version":"12.3.4","onFail":"warn"}}}`, "", "runtime_declaration_not_applied"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			chdirCLITestRepo(t, "package-input")
			runGitForCLITest(t, "init")
			writeFileForRepoMapTest(t, "package.json", tc.manifest)
			writeFileForRepoMapTest(t, ".npmrc", "registry=https://fixture.invalid/\n")
			runGitForCLITest(t, "add", "package.json", ".npmrc")
			cfg := config.ProjectConfig{Checks: map[string]config.CheckConfig{"test": {Command: tc.command}}}
			if tc.command == "yarn test" {
				var pkg nodePackageManagers
				if err := json.Unmarshal([]byte(tc.manifest), &pkg); err != nil {
					t.Fatal(err)
				}
				cfg.Checks["test"] = config.CheckConfig{Command: tc.command, RuntimeRequirements: map[string]string{"yarn": strings.TrimPrefix(pkg.PackageManager, "yarn@")}}
			}
			if tc.exclude != "" {
				cfg.Sync.Exclude = []string{tc.exclude}
			}
			report := setupReport{ConfigStatus: "ok", AuthStatus: "ok", Check: "test", ProjectID: "package-input"}
			server := setupAdvisoryCapabilityServer(t)
			reconcileSetupEnvironment(setupOptions{APIURL: server.URL, APIToken: "pfl_fixture"}, cfg, &report)
			e := report.Environment
			if tc.kind == "" {
				if e.Status != "ready" {
					t.Fatalf("unexpected review: %+v", e)
				}
			} else if e.Status != "review_required" || len(e.Unresolved) != 1 || e.Unresolved[0].Kind != tc.kind || e.Unresolved[0].Check != "test" {
				t.Fatalf("missing package review: %+v", e)
			}
			data, _ := json.Marshal(e)
			if strings.Contains(string(data), "fixture.invalid") {
				t.Fatal("exposed package configuration")
			}
		})
	}
}

func TestSetupSealsDevelopmentPackageManager(t *testing.T) {
	root := t.TempDir()
	writeFileForRepoMapTest(t, filepath.Join(root, "package.json"), `{"devEngines":{"packageManager":{"name":"pnpm","version":"12.3.4","onFail":"warn"}}}`)
	check := setupPrepareDetectedCheck(root, detectedCheck{Name: "test", Command: "pnpm test"})
	if check.RuntimeRequirements["pnpm"] != "12.3.4" || len(check.Unresolved) != 0 {
		t.Fatalf("lost development manager: %+v", check)
	}
}

func TestSetupIndependentWorkspaceManagerPin(t *testing.T) {
	for _, manager := range []string{"pnpm", "yarn"} {
		root := t.TempDir()
		writeFileForRepoMapTest(t, filepath.Join(root, "package.json"), `{"workspaces":["web"],"devEngines":{"packageManager":{"name":"`+manager+`","version":"10.33.4"}}}`)
		writeFileForRepoMapTest(t, filepath.Join(root, "web/package.json"), `{"scripts":{"test":"node --test"}}`)
		if manager == "yarn" {
			writeFileForRepoMapTest(t, filepath.Join(root, "web/yarn.lock"), "")
		}
		got, notes := setupDeclaredRuntimeRequirements(root, []string{"cd web && " + manager + " test"})
		if got[manager] != "installed" || len(notes) != 0 {
			t.Errorf("%s inherited unrelated manager: %v %v", manager, got, notes)
		}
	}
}

func TestSetupNetworkFromSubdirectory(t *testing.T) {
	options, _ := newGuidedSetupReviewFixture(t)
	writeFileForRepoMapTest(t, ".readyci.yml", "version: 1\nchecks:\n  test:\n    command: npm test\n")
	writeFileForRepoMapTest(t, "package.json", `{"scripts":{"test":"bundle exec rspec"}}`)
	writeFileForRepoMapTest(t, "web/package.json", `{"scripts":{"test":"pytest"}}`)
	t.Chdir("web")
	report, err := buildSetupReport(options)
	if err != nil {
		t.Fatal(err)
	}
	hosts := report.Environment.NetworkReview.InferredDependencyAllowlist
	if !slices.Contains(hosts, "rubygems.org") || slices.Contains(hosts, "pypi.org") {
		t.Errorf("hosts %v", hosts)
	}
}

func TestSetupWorkspaceDevelopmentManager(t *testing.T) {
	root := t.TempDir()
	writeFileForRepoMapTest(t, filepath.Join(root, "pnpm-workspace.yaml"), "packages: [web]\n")
	writeFileForRepoMapTest(t, filepath.Join(root, "package.json"), `{"workspaces":["web"],"devEngines":{"packageManager":[{"name":"pnpm","version":"12.3.4"}]}}`)
	for _, dir := range []string{"web", "other"} {
		writeFileForRepoMapTest(t, filepath.Join(root, dir, "package.json"), "{}")
	}
	for dir, want := range map[string]string{"web": "12.3.4", "other": "installed"} {
		got, notes := setupDeclaredRuntimeRequirements(root, []string{"cd " + dir + " && pnpm test"})
		if got["pnpm"] != want || len(notes) != 0 {
			t.Fatalf("manager for %s: %v, %v", dir, got, notes)
		}
	}
	writeFileForRepoMapTest(t, filepath.Join(root, "web/package.json"), `{"packageManager":"pnpm@11.29.0","devEngines":{"packageManager":{"name":"pnpm","version":"12.3.4"}}}`)
	if _, notes := setupDeclaredRuntimeRequirements(root, []string{"cd web && pnpm test"}); len(notes) == 0 {
		t.Fatal("conflicting manager pins were silently accepted")
	}
}

func TestSetupChecksDependencyAdmission(t *testing.T) {
	chdirCLITestRepo(t, "dependency-preflight")
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/v1/account" {
			writeCLITestJSON(w, http.StatusOK, preflightapi.AccountUsageResponse{})
			return
		}
		var req preflightapi.WorkerCapabilityCheckRequest
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			t.Error(err)
		}
		res := preflightapi.WorkerCapabilityCheckResponse{Claimable: true, FreshWorkerCount: 1, Policy: &preflightapi.WorkerCapabilityPolicy{Allowed: true}}
		if req.Spec.NetworkMode == "allowlist" {
			res.Claimable = false
			res.Reasons = []string{"installer has no runner"}
		}
		writeCLITestJSON(w, http.StatusOK, res)
	}))
	defer server.Close()
	for _, tc := range []struct{ network, reason string }{
		{"", "network.warm_mode"},
		{"network: {mode: none, warm_mode: allowlist, warm_allowlist: [example.org]}", "installer has no runner"},
	} {
		writeFileForRepoMapTest(t, ".readyci.yml", "version: 1\n"+tc.network+"\nchecks:\n  dependencies:\n    command: echo install\n  test:\n    command: echo tests\n")
		report, err := buildSetupReport(setupOptions{APIURL: server.URL, APIToken: "pfl_execution_fixture", ProjectID: "example"})
		if err != nil {
			t.Fatal(err)
		}
		if report.Environment.Status != "blocked" || !strings.Contains(strings.Join(report.Environment.Blockers, " "), tc.reason) || validateSetupEnvironment(report.Environment) == nil {
			t.Errorf("missing dependency blocker %q, got %s %v", tc.reason, report.Environment.Status, report.Environment.Blockers)
		}
		if tc.network != "" {
			got := normalizeCLIError(validateSetupEnvironment(report.Environment))
			if !strings.Contains(got.Error(), "dependency check dependencies") || got.ExitCode != cliExitTemporaryUnavailable || got.Classification != preflightapi.ClassificationWorkerUnavailable || !got.Retryable {
				t.Errorf("missing dependency context or wrong classification: %+v", got)
			}
		}
	}
}

func TestSetupReviewsInstallerSourceView(t *testing.T) {
	chdirCLITestRepo(t, "installer-input")
	runGitForCLITest(t, "init")
	writeFileForRepoMapTest(t, ".npmrc", "registry=https://fixture.invalid/\n")
	runGitForCLITest(t, "add", ".npmrc")
	server := setupAdvisoryCapabilityServer(t)
	for _, exclude := range []bool{true, false} {
		cfg := config.ProjectConfig{Checks: map[string]config.CheckConfig{
			"dependencies": {Command: "pnpm install"}, "test": {Command: "node --test"},
		}}
		cfg.Network.WarmMode = "allowlist"
		cfg.Network.WarmAllowlist = []string{"example.org"}
		if exclude {
			installer := cfg.Checks["dependencies"]
			installer.Sync.Exclude = []string{".npmrc*"}
			cfg.Checks["dependencies"] = installer
		}
		report := setupReport{ConfigStatus: "ok", AuthStatus: "ok", Check: "test", ProjectID: "example"}
		reconcileSetupEnvironment(setupOptions{APIURL: server.URL, APIToken: "pfl_fixture"}, cfg, &report)
		e := report.Environment
		var placement, missingConfig bool
		for _, item := range e.Unresolved {
			switch item.Kind {
			case "dependency_placement_unconfirmed":
				placement = item.Check == "test"
			case "package_config_excluded":
				missingConfig = item.Check == "dependencies"
			}
		}
		if e.Status != "review_required" || !placement || missingConfig != exclude || len(e.DependencyCapabilities) != 1 || !e.DependencyCapabilities[0].Claimable {
			t.Errorf("installer review (excluded %v): %+v", exclude, e)
		}
	}
}

func TestSetupDetectsDevelopmentManager(t *testing.T) {
	root := t.TempDir()
	writeFileForRepoMapTest(t, filepath.Join(root, "package.json"), `{"scripts":{"test":"node --test"},"devEngines":{"packageManager":{"name":"pnpm","version":"12.3.4"}}}`)
	template, err := setupDetectedTemplate(root, "project", setupOptions{Detect: true})
	if err != nil {
		t.Fatal(err)
	}
	cfg, err := config.ParseProjectConfig([]byte(template), "development manager")
	check := cfg.Checks["node"]
	if err != nil || check.Command != "pnpm install && pnpm test" || check.RuntimeRequirements["pnpm"] != "12.3.4" || check.RuntimeRequirements["npm"] != "" {
		t.Fatalf("%v %s", err, template)
	}
}

func TestSetupDevelopmentManagerSelection(t *testing.T) {
	root := t.TempDir()
	writeFileForRepoMapTest(t, filepath.Join(root, "package.json"), `{"scripts":{"test":"node --test"},"devEngines":{"packageManager":{"name":"pnpm"}}}`)
	pkg, ok := nodePackageForDir(root, root)
	if !ok || pkg.Manager != "pnpm" {
		t.Fatalf("versionless manager: %+v", pkg)
	}
	got, notes := setupDeclaredRuntimeRequirements(root, []string{"pnpm test"})
	if got["pnpm"] != "installed" || len(notes) != 0 {
		t.Fatalf("versionless manager: %v %v", got, notes)
	}
	writeFileForRepoMapTest(t, filepath.Join(root, "package.json"), `{"devEngines":{"packageManager":{"name":"pnpm","version":"12.3.4"}}}`)
	got, notes = setupDeclaredRuntimeRequirements(root, []string{"npm test"})
	if got["pnpm"] != "" || got["npm"] != "installed" || len(notes) != 1 || !strings.Contains(notes[0], "differs") {
		t.Fatalf("manager mismatch: %v %v", got, notes)
	}
}

func TestSetupDevelopmentManagerAlternatives(t *testing.T) {
	root := t.TempDir()
	for _, other := range []string{"pnpm", "npm"} {
		writeFileForRepoMapTest(t, filepath.Join(root, "package.json"), `{"devEngines":{"packageManager":[{"name":"pnpm","version":"12.3.4"},{"name":"`+other+`","version":"11.3.0"}]}}`)
		got, notes := setupDeclaredRuntimeRequirements(root, []string{"pnpm test"})
		if got["pnpm"] != "installed" || got["npm"] != "" || len(notes) != 1 || !strings.Contains(notes[0], "alternatives") {
			t.Errorf("%v %v", got, notes)
		}
	}
}

func TestSetupExplicitManagerPrecedence(t *testing.T) {
	root := t.TempDir()
	writeFileForRepoMapTest(t, filepath.Join(root, "package.json"), `{"packageManager":"pnpm@12.3.4","devEngines":{"packageManager":{"name":"pnpm","version":"11.3.0","onFail":"warn"}}}`)
	got, notes := setupDeclaredRuntimeRequirements(root, []string{"pnpm test"})
	if got["pnpm"] != "12.3.4" || len(notes) != 1 || !strings.Contains(notes[0], "devEngines.packageManager") {
		t.Fatalf("%v %v", got, notes)
	}
}

func TestSetupVersionlessManagerInheritsWorkspace(t *testing.T) {
	root := t.TempDir()
	writeFileForRepoMapTest(t, filepath.Join(root, "pnpm-workspace.yaml"), "packages: [web]\n")
	writeFileForRepoMapTest(t, filepath.Join(root, "package.json"), `{"workspaces":["web"],"packageManager":"pnpm@12.3.4"}`)
	writeFileForRepoMapTest(t, filepath.Join(root, "web/package.json"), `{"devEngines":{"packageManager":{"name":"pnpm"}}}`)
	got, notes := setupDeclaredRuntimeRequirements(root, []string{"cd web && pnpm test"})
	if got["pnpm"] != "12.3.4" || len(notes) != 0 {
		t.Fatalf("%v %v", got, notes)
	}
	writeFileForRepoMapTest(t, filepath.Join(root, "package.json"), `{"workspaces":["web"],"packageManager":"npm@11.3.0"}`)
	got, notes = setupDeclaredRuntimeRequirements(root, []string{"cd web && pnpm test"})
	if got["pnpm"] != "installed" || got["npm"] != "" || len(notes) != 1 || !strings.Contains(notes[0], "workspace package manager") {
		t.Fatalf("incompatible owner: %v %v", got, notes)
	}
}

func TestSetupDevelopmentManagerRange(t *testing.T) {
	root := t.TempDir()
	writeFileForRepoMapTest(t, filepath.Join(root, "package.json"), `{"devEngines":{"packageManager":{"name":"pnpm","version":"<=11"}}}`)
	got, notes := setupDeclaredRuntimeRequirements(root, []string{"pnpm test"})
	if len(notes) != 0 || !preflightapi.RuntimeVersionSatisfies("11.20.0", got["pnpm"]) || preflightapi.RuntimeVersionSatisfies("12.0.0", got["pnpm"]) {
		t.Fatalf("npm range: %v %v", got, notes)
	}
}

func TestSetupSavedCheckReviewFromSubdirectory(t *testing.T) {
	options, _ := newGuidedSetupReviewFixture(t)
	writeFileForRepoMapTest(t, ".readyci.yml", `version: 1
network: {mode: none, warm_mode: allowlist, warm_allowlist: [example.org]}
sync: {exclude: [".npmrc*"]}
checks:
  dependencies:
    command: npm install
  test:
    command: npm test
`)
	writeFileForRepoMapTest(t, ".npmrc", "registry=https://fixture.invalid/\n")
	runGitForCLITest(t, "add", ".npmrc")
	if err := os.Mkdir("nested", 0755); err != nil {
		t.Fatal(err)
	}
	t.Chdir("nested")
	report, err := buildSetupReport(options)
	if err != nil {
		t.Fatal(err)
	}
	var checks []string
	for _, item := range report.Environment.Unresolved {
		if item.Kind == "package_config_excluded" {
			checks = append(checks, item.Check)
		}
	}
	if len(checks) != 2 || !containsString(checks, "test") || !containsString(checks, "dependencies") {
		t.Fatalf("missing root reviews: %+v", report.Environment)
	}
}

func TestSetupDevelopmentManagerScripts(t *testing.T) {
	root := t.TempDir()
	for _, script := range []string{"test:ci", "test:unit"} {
		writeFileForRepoMapTest(t, filepath.Join(root, "package.json"), `{"scripts":{"`+script+`":"node --test"},"devEngines":{"packageManager":{"name":"pnpm","version":"12.3.4"}}}`)
		got := nodeCheckCommand(root, script)
		if got != "pnpm install && pnpm "+script {
			t.Errorf("%s", got)
		}
	}
}

func TestSetupWorkspaceDevelopmentConstraints(t *testing.T) {
	root := t.TempDir()
	writeFileForRepoMapTest(t, filepath.Join(root, "pnpm-workspace.yaml"), "packages: [web]\n")
	writeFileForRepoMapTest(t, filepath.Join(root, "package.json"), `{"workspaces":["web"],"packageManager":"pnpm@`+setupSveltePnpmIntegrityPin+`"}`)
	for _, tc := range []struct {
		version   string
		commands  []string
		conflicts int
	}{
		{"^10", []string{"cd web && pnpm test"}, 0},
		{"12.3.4", []string{"cd web && pnpm install", "pnpm test"}, 1},
		{"12.3.4", []string{"pnpm test", "cd web && pnpm install"}, 1},
	} {
		writeFileForRepoMapTest(t, filepath.Join(root, "web/package.json"), `{"devEngines":{"packageManager":{"name":"pnpm","version":"`+tc.version+`"}}}`)
		got, notes := setupDeclaredRuntimeRequirements(root, tc.commands)
		if got["pnpm"] != setupSveltePnpmIntegrityPin || len(notes) != tc.conflicts {
			t.Errorf("%v: %v %v", tc.commands, got, notes)
		}
	}
}

func TestSetupStagedPackageConfig(t *testing.T) {
	options, _ := newGuidedSetupReviewFixture(t)
	writeFileForRepoMapTest(t, ".readyci.yml", "version: 1\nchecks:\n  test:\n    changes: staged\n    command: npm test\n")
	writeFileForRepoMapTest(t, ".npmrc", "registry=https://fixture.invalid/\n")
	runGitForCLITest(t, "add", ".npmrc", ".readyci.yml")
	runGitForCLITest(t, "commit", "-m", "fixture config")
	for _, removed := range []bool{false, true} {
		if removed {
			runGitForCLITest(t, "rm", "--cached", ".npmrc")
		}
		report, err := buildSetupReport(options)
		if err != nil {
			t.Fatal(err)
		}
		e := report.Environment
		if removed && (e.Status != "review_required" || len(e.Unresolved) != 1 || e.Unresolved[0].Kind != "package_config_excluded") || !removed && e.Status != "ready" {
			t.Errorf("removed %v: %+v", removed, e)
		}
	}
}

func TestSetupEmptyScaffold(t *testing.T) {
	options, _ := newGuidedSetupReviewFixture(t)
	options.Detect = false
	report, err := buildSetupReport(options)
	if err != nil {
		t.Fatal(err)
	}
	if report.Check != "" || report.SelectionStatus != "configuration_required" || !strings.Contains(report.SelectionReason, "test check") || !strings.Contains(strings.Join(report.Next, " "), "--detect=false") {
		t.Fatalf("%s %q %v", report.SelectionStatus, report.SelectionReason, report.Next)
	}
}

func TestSetupDependencyConstrainedConsumer(t *testing.T) {
	options, _ := newGuidedSetupReviewFixture(t)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/v1/account" {
			writeCLITestJSON(w, 200, preflightapi.AccountUsageResponse{})
			return
		}
		var req preflightapi.WorkerCapabilityCheckRequest
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			t.Error(err)
		}
		res := preflightapi.WorkerCapabilityCheckResponse{Claimable: true, Policy: &preflightapi.WorkerCapabilityPolicy{Allowed: true}}
		if req.Spec.NetworkMode == "none" && req.Spec.RuntimeRequirements["go"] == "1.23.12" {
			res.Claimable = false
			res.Reasons = []string{"Go archive unavailable offline"}
		}
		writeCLITestJSON(w, 200, res)
	}))
	defer server.Close()
	options.APIURL = server.URL
	writeFileForRepoMapTest(t, ".readyci.yml", `version: 1
network: {mode: none, warm_mode: allowlist, warm_allowlist: [dl.google.com]}
checks:
  dependencies:
    command: go mod download
    runtime_requirements: {go: "1.23.12"}
  test:
    command: go test ./...
    runtime_requirements: {go: ">=1.22"}
`)
	report, err := buildSetupReport(options)
	if err != nil {
		t.Fatal(err)
	}
	if report.Environment.Status != "blocked" || report.Environment.RuntimeRequirements["go"] != "1.23.12" || !strings.Contains(strings.Join(report.Environment.Blockers, " "), "offline") {
		t.Fatalf("consumer was not constrained: %+v", report.Environment)
	}
}

func TestSetupPackageConfigurationAfterTests(t *testing.T) {
	options, _ := newGuidedSetupReviewFixture(t)
	writeFileForRepoMapTest(t, ".npmrc", "registry=https://fixture.invalid/\n")
	runGitForCLITest(t, "add", ".npmrc")
	for _, phase := range []string{"post", "always"} {
		writeFileForRepoMapTest(t, ".readyci.yml", "version: 1\nsync: {exclude: ['.npmrc*']}\nchecks:\n  test:\n    command: node --test\n    "+phase+": npm run integration\n")
		report, err := buildSetupReport(options)
		if err != nil {
			t.Fatal(err)
		}
		e := report.Environment
		if e.Status != "review_required" || len(e.Unresolved) != 1 || e.Unresolved[0].Kind != "package_config_excluded" {
			t.Errorf("%s: %+v", phase, e)
		}
	}
}

func TestSetupPrepareWorkingDirectory(t *testing.T) {
	options, _ := newGuidedSetupReviewFixture(t)
	writeFileForRepoMapTest(t, "web/.npmrc", "registry=https://fixture.invalid/\n")
	writeFileForRepoMapTest(t, "web/package.json", `{"devEngines":{"packageManager":{"name":"pnpm","version":"12.3.4"}}}`)
	runGitForCLITest(t, "add", "web")
	for _, change := range []string{"cd web", "cd -- web", "cd -P web"} {
		writeFileForRepoMapTest(t, ".readyci.yml", `version: 1
sync: {exclude: ["web/.npmrc"]}
checks:
  test:
    prepare: `+change+`
    command: pnpm test
`)
		report, err := buildSetupReport(options)
		if err != nil {
			t.Fatal(err)
		}
		found := map[string]bool{}
		for _, item := range report.Environment.Unresolved {
			found[item.Kind] = true
		}
		if !found["package_config_excluded"] || !found["runtime_declaration_not_applied"] {
			t.Fatalf("missing web inputs: %+v", report.Environment.Unresolved)
		}
	}
}

func TestSetupLatePythonInstall(t *testing.T) {
	chdirCLITestRepo(t, "late-python")
	writeFileForRepoMapTest(t, "requirements.txt", "pytest\n")
	for _, phase := range []string{"post", "always", "cleanup step"} {
		var plan checkRunPlan
		plan.Name = "test"
		plan.Options.Command = "pytest"
		plan.Options.PrepareCommands = []string{setupPythonVenvPreparation}
		switch phase {
		case "post":
			plan.Options.PostCommands = []string{"pip install coverage"}
		case "always":
			plan.Options.AlwaysCommands = []string{"pip install coverage"}
		default:
			plan.Options.Command = ""
			plan.Options.Steps = []preflightapi.RunStepSpec{{Command: "pytest"}, {Command: "pip install coverage", Always: true}}
		}
		_, _, items := setupPlanReview(".", config.ProjectConfig{}, plan, nil, false)
		if len(items) != 1 || items[0].Kind != "dependency_preparation_unknown" {
			t.Errorf("%s: %+v", phase, items)
		}
	}
}

func TestSetupStagedDeclarationsDifferFromWorkingTree(t *testing.T) {
	options, _ := newGuidedSetupReviewFixture(t)
	writeFileForRepoMapTest(t, ".readyci.yml", "version: 1\nsync: {exclude: ['.npmrc*']}\nchecks:\n  test:\n    changes: staged\n    command: pnpm test\n")
	writeFileForRepoMapTest(t, ".npmrc", "registry=https://fixture.invalid/\n")
	writeFileForRepoMapTest(t, "package.json", `{"devEngines":{"packageManager":{"name":"pnpm","version":"12.3.4"}}}`)
	runGitForCLITest(t, "add", ".readyci.yml", ".npmrc", "package.json")
	writeFileForRepoMapTest(t, "package.json", "{}")
	if err := os.Remove(".npmrc"); err != nil {
		t.Fatal(err)
	}
	report, err := buildSetupReport(options)
	if err != nil {
		t.Fatal(err)
	}
	if report.Environment.Status != "review_required" || len(report.Environment.Unresolved) == 0 || !strings.Contains(report.Environment.Unresolved[0].Detail, "staged") {
		t.Fatalf("missed staged drift: %+v", report.Environment)
	}
}

func TestSetupConditionalPrepareDirectory(t *testing.T) {
	options, _ := newGuidedSetupReviewFixture(t)
	writeFileForRepoMapTest(t, "web/.npmrc", "registry=https://fixture.invalid/\n")
	runGitForCLITest(t, "add", "web")
	for _, tc := range []struct{ other, kind string }{{"", "runtime_declaration_not_applied"}, {"else cd web; ", "package_config_excluded"}} {
		writeFileForRepoMapTest(t, ".readyci.yml", `version: 1
sync: {exclude: ["web/.npmrc"]}
checks:
  test:
    prepare: 'if [ -d web ]; then cd web; `+tc.other+`fi'
    command: pnpm test
`)
		report, err := buildSetupReport(options)
		if err != nil {
			t.Fatal(err)
		}
		e := report.Environment
		if e.Status != "review_required" || len(e.Unresolved) != 1 || e.Unresolved[0].Kind != tc.kind {
			t.Errorf("%q: %+v", tc.other, e.Unresolved)
		}
	}
}

func TestSetupPackageSelectionAcrossPhases(t *testing.T) {
	options, _ := newGuidedSetupReviewFixture(t)
	writeFileForRepoMapTest(t, "web/.npmrc", "registry=https://fixture.invalid/\n")
	runGitForCLITest(t, "add", "web")
	for _, extra := range []string{"prepare: 'cd frontend || cd web'", "prepare: export NPM_CONFIG_USERCONFIG=web/.npmrc", "prepare: builtin export npm_config_workspace=web", "prepare: command export npm_config_workspace=web", "prepare: declare -gx npm_config_workspace=web", "matrix: {NPM_CONFIG_USERCONFIG: [web/.npmrc, other/.npmrc]}"} {
		writeFileForRepoMapTest(t, ".readyci.yml", "version: 1\nsync: {exclude: ['web/.npmrc']}\nchecks:\n  test:\n    command: npm test\n    "+extra+"\n")
		report, err := buildSetupReport(options)
		if err != nil {
			t.Errorf("%s: %v", extra, err)
			continue
		}
		e := report.Environment
		if e.Status != "review_required" || len(e.Unresolved) == 0 {
			t.Errorf("%s: missing package review", extra)
		}
	}
}

func TestSetupImportedJobNamedDependencies(t *testing.T) {
	options, _ := newGuidedSetupReviewFixture(t)
	writeFileForRepoMapTest(t, ".github/workflows/test.yml", "jobs:\n  dependencies:\n    runs-on: ubuntu-latest\n    steps:\n      - run: go test ./...\n")
	options.ImportCandidate = "github-actions:.github/workflows/test.yml:dependencies"
	report, err := buildSetupReport(options)
	if err != nil {
		t.Fatal(err)
	}
	if report.Check == "" || config.IsDependencyCheck(report.config, report.Check) || report.SelectionStatus != "selected" || report.config.Checks[report.Check].ImportedFrom.Candidate != options.ImportCandidate {
		t.Fatalf("import: %q %s", report.Check, report.SelectionReason)
	}
}

func TestSetupReviewsExcludedPnpmWorkspace(t *testing.T) {
	options, _ := newGuidedSetupReviewFixture(t)
	writeFileForRepoMapTest(t, "web/package.json", "{}")
	writeFileForRepoMapTest(t, "pnpm-workspace.yaml", "packages: [web]\n")
	runGitForCLITest(t, "add", "web", "pnpm-workspace.yaml")
	writeFileForRepoMapTest(t, ".readyci.yml", "version: 1\nsync: {exclude: [pnpm-workspace.yaml]}\nchecks:\n  test:\n    command: cd web && pnpm test\n")
	report, err := buildSetupReport(options)
	if err != nil {
		t.Fatal(err)
	}
	e := report.Environment
	if e.Status != "review_required" || len(e.Unresolved) != 1 || e.Unresolved[0].Source != "pnpm-workspace.yaml" {
		t.Fatalf("workspace review: %+v", e.Unresolved)
	}
}

func TestSetupExportedPackageSettingsFollowShellBoundaries(t *testing.T) {
	const export = "export NPM_CONFIG_USERCONFIG=web/.npmrc"
	for _, tc := range []struct {
		name, command string
		post, always  []string
		steps         []preflightapi.RunStepSpec
		want          bool
	}{
		{name: "command to post", command: export, post: []string{"npm test"}, want: true},
		{name: "post to post", command: "true", post: []string{export, "npm test"}, want: true},
		{name: "always to always", command: "true", always: []string{export, "npm test"}, want: true},
		{name: "command to cleanup", command: export, always: []string{"npm test"}},
		{name: "step to step", steps: []preflightapi.RunStepSpec{{Command: export}, {Command: "npm test"}}},
	} {
		var plan checkRunPlan
		plan.Name = "test"
		plan.Options.Command, plan.Options.PostCommands, plan.Options.AlwaysCommands, plan.Options.Steps = tc.command, tc.post, tc.always, tc.steps
		_, _, items := setupPlanReview(t.TempDir(), config.ProjectConfig{}, plan, nil, false)
		if (len(items) > 0) != tc.want {
			t.Errorf("%s: %+v", tc.name, items)
		}
	}
}

func TestSetupShortCircuitedPreparation(t *testing.T) {
	options, _ := newGuidedSetupReviewFixture(t)
	writeFileForRepoMapTest(t, ".npmrc", "registry=https://fixture.invalid/\n")
	writeFileForRepoMapTest(t, "web/package.json", "{}")
	runGitForCLITest(t, "add", ".npmrc", "web")
	writeFileForRepoMapTest(t, ".readyci.yml", `version: 1
sync: {exclude: [".npmrc"]}
checks:
  test:
    prepare: '[[ -n "$RUN_WEB" ]] && cd web; true'
    command: pnpm test
`)
	report, err := buildSetupReport(options)
	if err != nil {
		t.Fatal(err)
	}
	e := report.Environment
	if e.Status != "review_required" || len(e.Unresolved) == 0 {
		t.Fatalf("missed uncertain package directory: %+v", e.Unresolved)
	}
}

func TestSetupShellDirectoryContinuation(t *testing.T) {
	root := t.TempDir()
	runGitForCLITest(t, "-C", root, "init")
	writeFileForRepoMapTest(t, filepath.Join(root, "package.json"), `{"packageManager":"pnpm@11.3.0"}`)
	writeFileForRepoMapTest(t, filepath.Join(root, "web/package.json"), `{"packageManager":"pnpm@12.3.4"}`)
	got, notes := setupDeclaredRuntimeRequirements(root, []string{"echo start && cd web && pnpm test"})
	if got["pnpm"] != "12.3.4" || len(notes) != 0 {
		t.Errorf("success chain: %v %v", got, notes)
	}
	for _, guard := range []string{"test -d web && cd web || exit 1; pnpm test", "test -d web && cd web || return 1; pnpm test"} {
		got, notes = setupDeclaredRuntimeRequirements(root, []string{guard})
		if got["pnpm"] != "12.3.4" || len(notes) != 0 {
			t.Errorf("%s: %v %v", guard, got, notes)
		}
	}
	var prepared checkRunPlan
	prepared.Name = "test"
	prepared.Options.Command = "pnpm test"
	prepared.Options.PrepareCommands = []string{"test -d web && cd web"}
	_, _, items := setupPlanReview(root, config.ProjectConfig{}, prepared, nil, false)
	if len(items) != 1 || items[0].Declared != "12.3.4" {
		t.Errorf("successful prepare: %v", items)
	}
	var plan checkRunPlan
	plan.Name = "test"
	plan.Options.Command = "pnpm test"
	plan.Options.PrepareCommands = []string{"cd web && pnpm run dev &"}
	_, declarations, _ := setupPlanReview(root, config.ProjectConfig{}, plan, nil, false)
	seen := map[string]bool{}
	for _, d := range declarations {
		seen[d.Value] = true
	}
	if !seen["pnpm@11.3.0"] || !seen["pnpm@12.3.4"] {
		t.Errorf("background and main: %v", declarations)
	}
}

func TestSetupGitIgnoredPackageSettings(t *testing.T) {
	options, _ := newGuidedSetupReviewFixture(t)
	writeFileForRepoMapTest(t, ".readyci.yml", "version: 1\nchecks:\n  test:\n    command: pnpm test\n")
	writeFileForRepoMapTest(t, "package.json", "{}")
	writeFileForRepoMapTest(t, ".gitignore", "pnpm-workspace.yaml\n")
	runGitForCLITest(t, "add", ".gitignore", "package.json")
	writeFileForRepoMapTest(t, "pnpm-workspace.yaml", "packages: [web]\n")
	for _, tracked := range []bool{false, true} {
		if tracked {
			runGitForCLITest(t, "add", "-f", "pnpm-workspace.yaml")
		}
		report, err := buildSetupReport(options)
		if err != nil {
			t.Fatal(err)
		}
		e := report.Environment
		if tracked && e.Status != "ready" || !tracked && (e.Status != "review_required" || len(e.Unresolved) != 1 || e.Unresolved[0].Source != "pnpm-workspace.yaml") {
			t.Errorf("tracked=%t: %s %v", tracked, e.Status, e.Unresolved)
		}
	}
}

func TestSetupDryRunNamesPlannedInstallers(t *testing.T) {
	options, _ := newGuidedSetupReviewFixture(t)
	writeFileForRepoMapTest(t, ".readyci.yml", `version: 1
network: {mode: none, warm_mode: allowlist, warm_allowlist: [example.org]}
checks:
  dependencies:
    command: echo install
  test:
    command: echo test
`)
	report, err := buildSetupReport(options)
	if err != nil {
		t.Fatal(err)
	}
	deps := report.Environment.DependencyCapabilities
	if len(deps) != 1 || deps[0].Check != "dependencies" {
		t.Fatalf("installer identity: %v", deps)
	}
	for _, skip := range []bool{false, true} {
		report.plan.SkipWarm = skip
		var preview checkDryRunReport
		if err := setupCheckCommand(options, report, true, func(d checkDryRunReport) { preview = d }); err != nil {
			t.Fatal(err)
		}
		planned := preview.PlannedDependencyChecks
		if planned == nil || skip && len(planned) != 0 || !skip && (len(planned) != 1 || planned[0] != "dependencies") {
			t.Errorf("skip=%v, plan %v", skip, planned)
		}
	}
}

func TestSetupWorkspacePinAfterIgnoredManager(t *testing.T) {
	root := t.TempDir()
	writeFileForRepoMapTest(t, filepath.Join(root, "pnpm-workspace.yaml"), "packages: [web]\n")
	writeFileForRepoMapTest(t, filepath.Join(root, "package.json"), `{"workspaces":["web"],"packageManager":"pnpm@`+setupSveltePnpmIntegrityPin+`"}`)
	writeFileForRepoMapTest(t, filepath.Join(root, "web/package.json"), `{"devEngines":{"packageManager":{"name":"npm","version":"11.3.0"}}}`)
	got, notes := setupDeclaredRuntimeRequirements(root, []string{"cd web && pnpm test"})
	if got["pnpm"] != setupSveltePnpmIntegrityPin || got["npm"] != "" || len(notes) != 1 {
		t.Errorf("%v %v", got, notes)
	}
}

func TestSetupSuccessfulPrepareReturn(t *testing.T) {
	root := t.TempDir()
	runGitForCLITest(t, "-C", root, "init")
	writeFileForRepoMapTest(t, filepath.Join(root, "package.json"), `{"packageManager":"pnpm@11.3.0"}`)
	writeFileForRepoMapTest(t, filepath.Join(root, "web/package.json"), "{}")
	for _, prepare := range [][]string{
		{`test -n "$RUN_WEB" && cd web || return 0`},
		{`test -n "$RUN_WEB" && cd web || return $STATUS`},
		{"if [ -f package.json ]; then return 0; fi; cd web"},
		{"if [ -f package.json ]; then return; fi", "cd web"},
	} {
		var plan checkRunPlan
		plan.Name = "test"
		plan.Options.Command = "pnpm test"
		plan.Options.PrepareCommands = prepare
		_, _, items := setupPlanReview(root, config.ProjectConfig{}, plan, nil, false)
		if len(items) == 0 {
			t.Errorf("%v: missing review", prepare)
		}
	}
}

func TestSetupPinnedSubmodulePackageConfig(t *testing.T) {
	newGuidedSetupReviewFixture(t)
	src := t.TempDir()
	writeFileForRepoMapTest(t, filepath.Join(src, "pnpm-workspace.yaml"), "packages: [.]\n")
	runGitForCLITest(t, "-C", src, "init")
	runGitForCLITest(t, "-C", src, "add", ".")
	runGitForCLITest(t, "-C", src, "-c", "user.name=Ready CI", "-c", "user.email=readyci@example.invalid", "commit", "-m", "fixture")
	runGitForCLITest(t, "-c", "protocol.file.allow=always", "submodule", "add", src, "child")
	runGitForCLITest(t, "commit", "-m", "pin child")
	var plan checkRunPlan
	plan.Name = "test"
	plan.Options.Command = "cd child && pnpm test"
	for _, mode := range []string{"working", "staged"} {
		plan.Options.ChangeMode = mode
		_, _, items := setupPlanReview(".", config.ProjectConfig{}, plan, nil, false)
		for _, item := range items {
			if item.Kind == setupUnresolvedPackageConfigExcluded || strings.Contains(item.Detail, "could not compare") {
				t.Errorf("%s: %v", mode, item)
			}
		}
	}
}

func TestSetupExcludedPackageManifest(t *testing.T) {
	options, _ := newGuidedSetupReviewFixture(t)
	writeFileForRepoMapTest(t, "package.json", `{"scripts":{"test":"node --test root"}}`)
	writeFileForRepoMapTest(t, "web/package.json", `{"scripts":{"test":"node --test child"}}`)
	writeFileForRepoMapTest(t, "web/child.js", "")
	runGitForCLITest(t, "add", "package.json", "web")
	writeFileForRepoMapTest(t, ".readyci.yml", `version: 1
sync: {exclude: ["web/package.json"]}
checks:
  test:
    prepare: cd web
    command: npm test
`)
	report, err := buildSetupReport(options)
	if err != nil {
		t.Fatal(err)
	}
	e := report.Environment
	if e.Status != "review_required" || len(e.Unresolved) != 1 || e.Unresolved[0].Source != "web/package.json" {
		t.Errorf("excluded child package: %v", e.Unresolved)
	}
}

func TestSetupMixedPackageManagers(t *testing.T) {
	root := t.TempDir()
	writeFileForRepoMapTest(t, filepath.Join(root, "package.json"), `{"devEngines":{"packageManager":{"name":"pnpm","version":"11.3.0"}}}`)
	got, notes := setupDeclaredRuntimeRequirements(root, []string{"npm ci", "pnpm test"})
	if got["pnpm"] != "11.3.0" || len(notes) != 1 || !strings.Contains(notes[0], "differs") {
		t.Errorf("mixed managers: %v %v", got, notes)
	}
}

func TestSetupPrepareDirectoryStack(t *testing.T) {
	newGuidedSetupReviewFixture(t)
	writeFileForRepoMapTest(t, "package.json", `{"packageManager":"pnpm@11.3.0"}`)
	writeFileForRepoMapTest(t, "web/package.json", "{}")
	var plan checkRunPlan
	plan.Name = "test"
	plan.Options.Command = "pnpm test"
	for _, prepare := range []string{"cd web; pushd ..", "pushd .; cd web; popd"} {
		plan.Options.PrepareCommands = []string{prepare}
		_, _, items := setupPlanReview(".", config.ProjectConfig{}, plan, nil, false)
		if len(items) == 0 || !strings.Contains(items[0].Detail, "directory") {
			t.Errorf("%s: %v", prepare, items)
		}
	}
}

func TestSetupFailedDirectoryChangeInChain(t *testing.T) {
	newGuidedSetupReviewFixture(t)
	writeFileForRepoMapTest(t, "web/package.json", `{"packageManager":"pnpm@11.3.0"}`)
	var plan checkRunPlan
	plan.Name = "test"
	plan.Options.Command = "cd web && pnpm test"
	plan.Options.PrepareCommands = []string{"cd optional && echo ok; :"}
	_, _, items := setupPlanReview(".", config.ProjectConfig{}, plan, nil, false)
	if len(items) == 0 {
		t.Errorf("failed cd hid package scope")
	}
}

func TestSetupExcludedWorkspaceWithoutManager(t *testing.T) {
	options, _ := newGuidedSetupReviewFixture(t)
	writeFileForRepoMapTest(t, "project/package.json", `{"workspaces":["web"]}`)
	writeFileForRepoMapTest(t, ".readyci.yml", `version: 1
sync: {exclude: ["project/package.json"]}
checks:
  test:
    command: cd project/web && yarn test
`)
	for _, manifest := range []string{"{}", `{"packageManager":"yarn@4.9.2"}`} {
		writeFileForRepoMapTest(t, "project/web/package.json", manifest)
		report, err := buildSetupReport(options)
		if err != nil {
			t.Fatal(err)
		}
		found := false
		for _, item := range report.Environment.Unresolved {
			if item.Kind == setupUnresolvedPackageConfigExcluded && item.Source == "project/package.json" {
				found = true
			}
		}
		if !found {
			t.Errorf("%s: %v", manifest, report.Environment.Unresolved)
		}
	}
}

func TestSetupFailedDirectoryChangeInCondition(t *testing.T) {
	newGuidedSetupReviewFixture(t)
	writeFileForRepoMapTest(t, "web/package.json", `{"packageManager":"pnpm@11.3.0"}`)
	var plan checkRunPlan
	plan.Name = "test"
	plan.Options.Command = "cd web && pnpm test"
	for _, prepare := range []string{"if cd optional; then echo ready; fi", "if ! cd optional; then echo missing; fi", "while cd optional; do break; done", "cd optional; echo ok", "! cd optional", "! cd optional && echo missing", "time { cd optional; echo ready; }"} {
		plan.Options.PrepareCommands = []string{prepare}
		_, _, items := setupPlanReview(".", config.ProjectConfig{}, plan, nil, false)
		if len(items) == 0 {
			t.Errorf("%s: failed cd hid package scope", prepare)
		}
	}
}

func TestSetupStagedSettingsFollowSelectedTool(t *testing.T) {
	options, _ := newGuidedSetupReviewFixture(t)
	writeFileForRepoMapTest(t, ".npmrc", "registry=https://fixture.invalid/\n")
	for _, tc := range []struct{ command, requirement string }{
		{"node --test", "{}"},
		{"yarn test", "{yarn: '4.9.2'}"},
	} {
		writeFileForRepoMapTest(t, ".readyci.yml", "version: 1\nchecks:\n  test:\n    changes: staged\n    command: "+tc.command+"\n    runtime_requirements: "+tc.requirement+"\n")
		runGitForCLITest(t, "add", ".readyci.yml")
		report, err := buildSetupReport(options)
		if err != nil {
			t.Fatal(err)
		}
		if e := report.Environment; len(e.Unresolved) != 0 {
			t.Errorf("%s: %v", tc.command, e.Unresolved)
		}
	}
}

func TestSetupStagedWorkspaceOwnership(t *testing.T) {
	options, _ := newGuidedSetupReviewFixture(t)
	writeFileForRepoMapTest(t, "package.json", "{}")
	writeFileForRepoMapTest(t, "web/package.json", "{}")
	writeFileForRepoMapTest(t, "pnpm-workspace.yaml", "packages: [web]\n")
	runGitForCLITest(t, "add", "package.json", "web", "pnpm-workspace.yaml")
	if err := os.Remove("pnpm-workspace.yaml"); err != nil {
		t.Fatal(err)
	}
	for _, manager := range []string{"npm", "pnpm"} {
		writeFileForRepoMapTest(t, ".readyci.yml", "version: 1\nchecks:\n  test:\n    changes: staged\n    command: cd web && "+manager+" test\n")
		runGitForCLITest(t, "add", ".readyci.yml")
		report, err := buildSetupReport(options)
		if err != nil {
			t.Fatal(err)
		}
		items := report.Environment.Unresolved
		if manager == "npm" && len(items) != 0 || manager == "pnpm" && (len(items) != 1 || !strings.Contains(items[0].Detail, "pnpm-workspace.yaml")) {
			t.Errorf("%s staged workspace: %v", manager, items)
		}
	}
}

func TestSetupSuccessfulConditionalChain(t *testing.T) {
	root := t.TempDir()
	writeFileForRepoMapTest(t, filepath.Join(root, "web/package.json"), `{"packageManager":"pnpm@11.3.0"}`)
	for _, command := range []string{"if cd web && test -f package.json; then pnpm test; fi", "if ! cd web; then echo unavailable; else pnpm test; fi"} {
		got, notes := setupDeclaredRuntimeRequirements(root, []string{command})
		if got["pnpm"] != "11.3.0" || len(notes) != 0 {
			t.Errorf("%s: %v %v", command, got, notes)
		}
	}
}

func TestSetupNodeWithoutDevelopmentManagerInvocation(t *testing.T) {
	root := t.TempDir()
	writeFileForRepoMapTest(t, filepath.Join(root, "package.json"), `{"devEngines":{"packageManager":{"name":"pnpm","version":"10.99.99"}}}`)
	got, notes := setupDeclaredRuntimeRequirements(root, []string{"node --test"})
	if got["pnpm"] != "" || len(notes) != 0 {
		t.Errorf("unrelated manager: %v %v", got, notes)
	}
}

func TestSetupSavedEmptyScaffold(t *testing.T) {
	options, _ := newGuidedSetupReviewFixture(t)
	options.Detect = false
	options.WriteConfig = true
	if _, err := buildSetupReport(options); err != nil {
		t.Fatal(err)
	}
	options.WriteConfig = false
	options.APIToken = ""
	t.Setenv("READYCI_API_TOKEN", "")
	report, err := buildSetupReport(options)
	if err != nil {
		t.Fatal(err)
	}
	if report.SelectionStatus != "configuration_required" {
		t.Errorf("status: %q", report.SelectionStatus)
	}
	if err := guidedSetup(options, strings.NewReader(""), &strings.Builder{}, true); err == nil || !strings.Contains(err.Error(), "test check") {
		t.Errorf("missing check: %v", err)
	}
}

func TestSetupWrappedDirectoryChange(t *testing.T) {
	newGuidedSetupReviewFixture(t)
	writeFileForRepoMapTest(t, "web/package.json", `{"engines":{"node":"22"}}`)
	var plan checkRunPlan
	plan.Name = "test"
	plan.Options.Command = "npm test"
	for _, prepare := range []string{"command cd web", "builtin cd web", "command -- builtin cd web", "command -v cd"} {
		plan.Options.PrepareCommands = []string{prepare}
		_, _, items := setupPlanReview(".", config.ProjectConfig{}, plan, nil, false)
		if (len(items) == 1 && items[0].Subject == "node") != (prepare != "command -v cd") {
			t.Errorf("%s: %v", prepare, items)
		}
	}
}

func TestSetupStagedNpmPrefix(t *testing.T) {
	options, _ := newGuidedSetupReviewFixture(t)
	writeFileForRepoMapTest(t, ".readyci.yml", "version: 1\nchecks:\n  test:\n    changes: staged\n    command: npm --prefix web test\n")
	writeFileForRepoMapTest(t, "web/package.json", "{}")
	writeFileForRepoMapTest(t, ".npmrc", "registry=https://fixture.invalid/\n")
	runGitForCLITest(t, "add", ".readyci.yml", "web")
	report, err := buildSetupReport(options)
	if err != nil {
		t.Fatal(err)
	}
	if e := report.Environment; len(e.Unresolved) != 0 {
		t.Errorf("unrelated config: %v", e.Unresolved)
	}
	writeFileForRepoMapTest(t, "web/.npmrc", "registry=https://fixture.invalid/\n")
	runGitForCLITest(t, "add", "web/.npmrc")
	if err := os.Remove("web/.npmrc"); err != nil {
		t.Fatal(err)
	}
	report, err = buildSetupReport(options)
	if err != nil {
		t.Fatal(err)
	}
	if e := report.Environment; len(e.Unresolved) != 1 || !strings.Contains(e.Unresolved[0].Detail, "web/.npmrc") {
		t.Errorf("deleted config: %v", e.Unresolved)
	}
}

func TestSetupPhysicalPathWithParent(t *testing.T) {
	newGuidedSetupReviewFixture(t)
	writeFileForRepoMapTest(t, "package.json", `{"packageManager":"pnpm@11.3.0"}`)
	writeFileForRepoMapTest(t, "other/package.json", "{}")
	writeFileForRepoMapTest(t, "child/README", "")
	if err := os.Symlink("../child", "other/alias"); err != nil {
		t.Fatal(err)
	}
	var plan checkRunPlan
	plan.Name = "test"
	plan.Options.Command = "pnpm test"
	plan.Options.PrepareCommands = []string{"cd -P other/alias/.."}
	_, _, items := setupPlanReview(".", config.ProjectConfig{}, plan, nil, false)
	if len(items) == 0 {
		t.Error("physical parent resolved lexically")
	}
	plan.Options.PrepareCommands = []string{"cd -P other/alias", "cd .."}
	_, _, items = setupPlanReview(".", config.ProjectConfig{}, plan, nil, false)
	if len(items) == 0 {
		t.Error("lost physical directory across entries")
	}
}

func TestSetupUnknownDirectoryDoesNotSelectRoot(t *testing.T) {
	newGuidedSetupReviewFixture(t)
	writeFileForRepoMapTest(t, "package.json", `{"devEngines":{"packageManager":{"name":"pnpm","version":"11.3.0"}}}`)
	writeFileForRepoMapTest(t, "a/package.json", "{}")
	writeFileForRepoMapTest(t, "b/package.json", "{}")
	var plan checkRunPlan
	plan.Name = "test"
	plan.Options.Command = "cd a || cd b"
	plan.Options.PostCommands = []string{"pnpm test"}
	_, declarations, items := setupPlanReview(".", config.ProjectConfig{}, plan, nil, false)
	if len(declarations) != 0 || len(items) == 0 {
		t.Errorf("unknown post scope: %v %v", declarations, items)
	}
}

func TestSetupCDPath(t *testing.T) {
	newGuidedSetupReviewFixture(t)
	writeFileForRepoMapTest(t, "web/package.json", "{}")
	writeFileForRepoMapTest(t, "packages/web/package.json", `{"packageManager":"pnpm@11.3.0"}`)
	var plan checkRunPlan
	plan.Name = "test"
	plan.Options.Command = "pnpm test"
	for _, prepare := range [][]string{{"cd web"}, {"CDPATH=packages", "cd web"}, {"export CDPATH=packages; cd web"}} {
		plan.Options.Env = nil
		if len(prepare) == 1 && prepare[0] == "cd web" {
			plan.Options.Env = map[string]string{"CDPATH": "packages"}
		}
		plan.Options.PrepareCommands = prepare
		_, _, items := setupPlanReview(".", config.ProjectConfig{}, plan, nil, false)
		if len(items) == 0 {
			t.Errorf("unreviewed CDPATH: %v", prepare)
		}
	}
}

func TestSetupPreparedCDPath(t *testing.T) {
	newGuidedSetupReviewFixture(t)
	writeFileForRepoMapTest(t, "app/.ruby-version", "3.4.6\n")
	var plan checkRunPlan
	plan.Name = "test"
	plan.Options.Env = map[string]string{"CDPATH": "packages"}
	plan.Options.Command = "cd app && bundle exec rake test"
	for _, prepare := range []string{"unset CDPATH", "export CDPATH=''"} {
		plan.Options.PrepareCommands = []string{prepare}
		_, declarations, items := setupPlanReview(".", config.ProjectConfig{}, plan, nil, false)
		if len(declarations) != 1 || declarations[0].Source != "app/.ruby-version" {
			t.Errorf("%s: %v %v", prepare, declarations, items)
		}
	}
}

func TestSetupEmptyScaffoldOptions(t *testing.T) {
	options, _ := newGuidedSetupReviewFixture(t)
	if err := os.Remove("go.mod"); err != nil {
		t.Fatal(err)
	}
	options.ProjectID = "custom"
	options.Image = "custom:v1"
	options.NetworkAllowlist = []string{"example.org"}
	report, err := buildSetupReport(options)
	if err != nil {
		t.Fatal(err)
	}
	for _, flag := range []string{"--project custom", "--image custom:v1", "--network-allowlist example.org", "--print --detect=false"} {
		if !strings.Contains(strings.Join(report.Next, " "), flag) {
			t.Errorf("missing %s: %v", flag, report.Next)
		}
	}
}

func TestSetupMatrixCDPath(t *testing.T) {
	options, _ := newGuidedSetupReviewFixture(t)
	writeFileForRepoMapTest(t, "web/package.json", "{}")
	writeFileForRepoMapTest(t, "packages/web/package.json", `{"packageManager":"pnpm@11.3.0"}`)
	writeFileForRepoMapTest(t, ".readyci.yml", "version: 1\nchecks:\n  test:\n    matrix: {CDPATH: [packages, '.']}\n    prepare: cd web\n    command: pnpm test\n")
	report, err := buildSetupReport(options)
	if err != nil {
		t.Fatal(err)
	}
	if e := report.Environment; e.Status != "review_required" || len(e.Unresolved) == 0 {
		t.Errorf("matrix: %v %v", e.Status, e.Unresolved)
	}
}

func TestSetupAdvisoryManagerKeepsLockedInstall(t *testing.T) {
	root := t.TempDir()
	writeFileForRepoMapTest(t, filepath.Join(root, "pnpm-lock.yaml"), "lockfileVersion: '9.0'\n")
	for _, policy := range []string{"ignore", "warn"} {
		writeFileForRepoMapTest(t, filepath.Join(root, "package.json"), `{"scripts":{"test":"node --test"},"devEngines":{"packageManager":{"name":"npm","onFail":"`+policy+`"}}}`)
		template, err := setupDetectedTemplate(root, "fixture", setupOptions{Detect: true})
		if err != nil {
			t.Fatal(err)
		}
		if !strings.Contains(template, "pnpm install --frozen-lockfile") || strings.Contains(template, "npm install && npm run test") {
			t.Errorf("%s: unlocked install: %s", policy, template)
		}
	}
}

func TestSetupStagedRuntimeVersionFiles(t *testing.T) {
	options, _ := newGuidedSetupReviewFixture(t)
	for _, tc := range []struct{ runtime, command, file, version string }{
		{"ruby", "bundle exec rspec", ".ruby-version", "3.4.6"},
		{"python", "python -m pytest", ".python-version", "3.12.1"},
	} {
		writeFileForRepoMapTest(t, ".readyci.yml", "version: 1\nchecks:\n  test:\n    changes: staged\n    command: "+tc.command+"\n    runtime_requirements: {"+tc.runtime+": installed}\n")
		writeFileForRepoMapTest(t, tc.file, tc.version+"\n")
		runGitForCLITest(t, "add", ".readyci.yml", tc.file)
		if err := os.Remove(tc.file); err != nil {
			t.Fatal(err)
		}
		report, err := buildSetupReport(options)
		if err != nil {
			t.Fatal(err)
		}
		found := false
		for _, item := range report.Environment.Unresolved {
			if strings.Contains(item.Detail, tc.file) && strings.Contains(item.Detail, "staged") {
				found = true
			}
		}
		if !found {
			t.Errorf("%s: %v", tc.file, report.Environment.Unresolved)
		}
	}
}

func TestSetupNestedCDPath(t *testing.T) {
	newGuidedSetupReviewFixture(t)
	writeFileForRepoMapTest(t, "web/package.json", "{}")
	writeFileForRepoMapTest(t, "packages/web/package.json", `{"packageManager":"pnpm@11.3.0"}`)
	var plan checkRunPlan
	plan.Name = "test"
	plan.Options.PrepareCommands = []string{"export CDPATH=packages"}
	for _, command := range []string{"bash -c 'cd web && pnpm test'", "sh -eu -c 'cd web && pnpm test'"} {
		plan.Options.Command = command
		_, _, items := setupPlanReview(".", config.ProjectConfig{}, plan, nil, false)
		if len(items) == 0 {
			t.Errorf("%s: missed nested CDPATH", command)
		}
	}
}

func TestSetupUncertainPackageDirectory(t *testing.T) {
	newGuidedSetupReviewFixture(t)
	writeFileForRepoMapTest(t, "package.json", "{}")
	writeFileForRepoMapTest(t, "packages/web/package.json", `{"packageManager":"pnpm@11.3.0"}`)
	for _, tc := range []struct{ prepare, command string }{
		{"cd packages/w*", "pnpm test"},
		{"cd packages/w?b", "pnpm test"},
		{"cd packages/[w]eb", "pnpm test"},
		{"cd packages/web", "cd ../../absent; pnpm test"},
		{"cd packages/web", "{ cd ../../absent; pnpm test; }"},
	} {
		var plan checkRunPlan
		plan.Name = "test"
		plan.Options.Command = tc.command
		plan.Options.PrepareCommands = []string{tc.prepare}
		_, _, items := setupPlanReview(".", config.ProjectConfig{}, plan, nil, false)
		if len(items) == 0 {
			t.Errorf("%v: directory was assumed", tc)
		}
	}
	for _, call := range shellCommandsFromCommand("cd 'packages/w*' && pnpm test") {
		if call.DirDynamic || call.Dir != "packages/w*" {
			t.Errorf("quoted literal: %v", call)
		}
	}
}

func TestSetupErrexitWorkingDirectory(t *testing.T) {
	root := t.TempDir()
	writeFileForRepoMapTest(t, filepath.Join(root, "web/package.json"), `{"packageManager":"pnpm@12.3.4"}`)
	if _, items := setupDeclaredRuntimeRequirements(root, []string{"bash -ec 'set +e; cd web; pnpm test'"}); len(items) == 0 {
		t.Error("an explicit set +e should allow the failed cd path")
	}
	for _, command := range []string{
		"set -e; result=$(cd missing; cd web; pnpm test)",
		"set -e; { cd web/missing; pnpm test; } || echo failed",
		"set -e; ! { cd web/missing; pnpm test; }",
		"set -e; if cd web/missing; pnpm test; then echo done; fi",
		"set -e; while cd web/missing; pnpm test; do break; done",
	} {
		got, items := setupDeclaredRuntimeRequirements(root, []string{command})
		if len(items) == 0 || got["pnpm"] != "installed" {
			t.Errorf("%s: expected review, got %v %v", command, got, items)
		}
	}
	for _, wrapper := range []string{"bash -e -c", "bash -c -e", "bash -c -o errexit", "bash --noprofile --norc -eo pipefail -c", "bash -c"} {
		command := wrapper + " 'cd web\npnpm test'"
		got, items := setupDeclaredRuntimeRequirements(root, []string{command})
		if wrapper == "bash -c" {
			if len(items) == 0 {
				t.Errorf("%s: expected review", wrapper)
			}
		} else if got["pnpm"] != "12.3.4" || len(items) != 0 {
			t.Errorf("%s: %v %v", wrapper, got, items)
		}
	}
}

func TestSetupAdvisoryManagerHonorsNpmShrinkwrap(t *testing.T) {
	root := t.TempDir()
	writeFileForRepoMapTest(t, filepath.Join(root, "npm-shrinkwrap.json"), "{}")
	writeFileForRepoMapTest(t, filepath.Join(root, "package.json"), `{"scripts":{"test":"node --test"},"workspaces":["web"],"devEngines":{"packageManager":{"name":"pnpm","onFail":"ignore"}}}`)
	writeFileForRepoMapTest(t, filepath.Join(root, "web/package.json"), `{"scripts":{"test":"node --test"}}`)
	for _, dir := range []string{root, filepath.Join(root, "web")} {
		pkg, ok := nodePackageForDir(root, dir)
		if !ok || pkg.Manager != "npm" || pkg.LockfileRel != "npm-shrinkwrap.json" {
			t.Errorf("%s: %v", dir, pkg)
		}
	}
}

func TestSetupShellOptionsAcrossPhases(t *testing.T) {
	newGuidedSetupReviewFixture(t)
	writeFileForRepoMapTest(t, "nested/d/.keep", "")
	writeFileForRepoMapTest(t, "nested/web/package.json", `{"packageManager":"pnpm@11.3.0"}`)
	writeFileForRepoMapTest(t, "web/package.json", `{"packageManager":"pnpm@12.3.4"}`)
	if err := os.Symlink("nested/d", "link"); err != nil {
		t.Fatal(err)
	}
	var plan checkRunPlan
	plan.Name = "test"
	plan.Options.Command = "pnpm test"
	for _, flag := range []string{"-P", "-o physical"} {
		plan.Options.PrepareCommands = []string{"set " + flag + "; cd link/../web"}
		_, decl, items := setupPlanReview(".", config.ProjectConfig{}, plan, nil, false)
		if len(items) == 0 || len(decl) != 0 {
			t.Errorf("%s: wrong physical path %v %v", flag, decl, items)
		}
	}
	for _, wrapper := range []string{"bash -ePc", "bash -eo physical -c"} {
		got, items := setupDeclaredRuntimeRequirements(".", []string{wrapper + " 'cd link/../web; pnpm test'"})
		if len(items) == 0 || got["pnpm"] != "installed" {
			t.Errorf("%s: wrong physical path %v %v", wrapper, got, items)
		}
	}
	plan.Options.PrepareCommands = []string{"set -e"}
	plan.Options.Command = "cd web; pnpm test"
	_, decl, items := setupPlanReview(".", config.ProjectConfig{}, plan, nil, false)
	if len(decl) != 1 || decl[0].Value != "pnpm@12.3.4" {
		t.Errorf("errexit: %v %v", decl, items)
	}
	plan.Options.Command = ""
	plan.Options.Steps = []preflightapi.RunStepSpec{{Name: "step", Command: "cd web; pnpm test"}}
	_, decl, items = setupPlanReview(".", config.ProjectConfig{}, plan, nil, false)
	if len(decl) != 0 || len(items) == 0 {
		t.Errorf("step inherited errexit: %v %v", decl, items)
	}
}

func TestSetupEscapedWorkingDirectory(t *testing.T) {
	options, _ := newGuidedSetupReviewFixture(t)
	writeFileForRepoMapTest(t, "my app/package.json", `{"packageManager":"pnpm@12.3.4"}`)
	writeFileForRepoMapTest(t, "my app/.npmrc", "registry=https://fixture.invalid/\n")
	runGitForCLITest(t, "add", "my app")
	writeFileForRepoMapTest(t, ".readyci.yml", `version: 1
sync: {exclude: ["my app/.npmrc"]}
checks:
  test:
    prepare: 'cd my\ app'
    command: pnpm test
`)
	report, err := buildSetupReport(options)
	if err != nil {
		t.Fatal(err)
	}
	found, pin := false, false
	for _, item := range report.Environment.Unresolved {
		found = found || strings.Contains(item.Detail, "my app/.npmrc")
		pin = pin || item.Declared == "12.3.4"
	}
	if !found || !pin {
		t.Fatalf("escaped package missing: %+v", report.Environment)
	}
}

func TestSetupContainerShellOptions(t *testing.T) {
	newGuidedSetupReviewFixture(t)
	writeFileForRepoMapTest(t, "web/package.json", `{"packageManager":"pnpm@12.3.4"}`)
	var plan checkRunPlan
	plan.Name = "test"
	plan.Options.Container = "example@sha256:" + strings.Repeat("a", 64)
	plan.Options.PrepareCommands = []string{"set -e; cd web"}
	plan.Options.Command = "cd ../missing; pnpm test"
	_, decl, items := setupPlanReview(".", config.ProjectConfig{}, plan, nil, false)
	if len(items) == 0 || len(decl) != 0 {
		t.Errorf("container inherited -e: %v %v", decl, items)
	}
	plan.Options.Command = "pnpm test"
	_, decl, items = setupPlanReview(".", config.ProjectConfig{}, plan, nil, false)
	if len(decl) != 1 || decl[0].Value != "pnpm@12.3.4" {
		t.Errorf("container lost prepared directory: %v %v", decl, items)
	}
}

func TestSetupIgnoredNpmLock(t *testing.T) {
	options, _ := newGuidedSetupReviewFixture(t)
	runGitForCLITest(t, "rm", "go.mod")
	writeFileForRepoMapTest(t, "package.json", `{"scripts":{"test":"node --test"}}`)
	writeFileForRepoMapTest(t, ".gitignore", "npm-shrinkwrap.json\npackage-lock.json\n")
	runGitForCLITest(t, "add", ".gitignore", "package.json")
	for _, lock := range []string{"package-lock.json", "npm-shrinkwrap.json"} {
		writeFileForRepoMapTest(t, lock, "{}")
		for _, tracked := range []bool{false, true} {
			if tracked {
				runGitForCLITest(t, "add", "-f", lock)
			}
			report, err := buildSetupReport(options)
			if err != nil {
				t.Fatal(err)
			}
			warned := false
			for _, item := range report.Environment.Unresolved {
				warned = warned || item.Source == lock
			}
			if warned == tracked {
				t.Errorf("%s tracked=%t: %v", lock, tracked, report.Environment.Unresolved)
			}
		}
	}
}

func TestSetupFunctionDirectory(t *testing.T) {
	newGuidedSetupReviewFixture(t)
	writeFileForRepoMapTest(t, "web/package.json", `{"packageManager":"pnpm@12.3.4"}`)
	var plan checkRunPlan
	plan.Name = "test"
	plan.Options.Command = "pnpm test"
	for _, prepare := range [][]string{
		{"cd web", "back() { cd ..; }; back"},
		{"cd web", "back() { cd ..; }", "back"},
	} {
		plan.Options.PrepareCommands = prepare
		_, decl, items := setupPlanReview(".", config.ProjectConfig{}, plan, nil, false)
		if len(items) == 0 || len(decl) != 0 {
			t.Errorf("%v: expected uncertain directory, got %v %v", prepare, decl, items)
		}
	}
	plan.Options.PrepareCommands = []string{"cd web", "back() { cd ..; }"}
	_, decl, _ := setupPlanReview(".", config.ProjectConfig{}, plan, nil, false)
	if len(decl) != 1 || decl[0].Value != "pnpm@12.3.4" {
		t.Errorf("unused function changed directory: %v", decl)
	}
}

func TestSetupWorkspaceLockSource(t *testing.T) {
	options, _ := newGuidedSetupReviewFixture(t)
	writeFileForRepoMapTest(t, "package.json", `{"workspaces":["web"]}`)
	writeFileForRepoMapTest(t, "web/package.json", "{}")
	writeFileForRepoMapTest(t, "package-lock.json", "{}")
	runGitForCLITest(t, "add", "package.json", "web", "package-lock.json")
	for _, staged := range []bool{false, true} {
		config := "version: 1\nsync: {exclude: [package-lock.json]}\nchecks:\n  test:\n"
		if staged {
			config = "version: 1\nchecks:\n  test:\n    changes: staged\n"
			if err := os.Remove("package-lock.json"); err != nil {
				t.Fatal(err)
			}
		}
		writeFileForRepoMapTest(t, ".readyci.yml", config+"    prepare: cd web\n    command: npm ci && npm test\n")
		runGitForCLITest(t, "add", ".readyci.yml")
		report, err := buildSetupReport(options)
		if err != nil {
			t.Fatal(err)
		}
		items := report.Environment.Unresolved
		if len(items) != 1 || !strings.Contains(items[0].Detail, "package-lock.json") {
			t.Errorf("staged=%v: %v", staged, items)
		}
	}
}

func TestSetupAutoExportPackageSelection(t *testing.T) {
	for _, tc := range []struct {
		prepare []string
		want    bool
	}{
		{[]string{"set -a; NPM_CONFIG_WORKSPACE=web"}, true},
		{[]string{"set -o allexport", "NPM_CONFIG_WORKSPACE=web"}, true},
		{[]string{"set -a", "set +a", "NPM_CONFIG_WORKSPACE=web"}, false},
		{[]string{"NPM_CONFIG_WORKSPACE=web"}, false},
	} {
		var plan checkRunPlan
		plan.Name = "test"
		plan.Options.PrepareCommands = tc.prepare
		plan.Options.Command = "npm test"
		_, _, items := setupPlanReview(t.TempDir(), config.ProjectConfig{}, plan, nil, false)
		if (len(items) > 0) != tc.want {
			t.Errorf("%v: %v", tc.prepare, items)
		}
	}
}

func TestSetupInstallLockSelection(t *testing.T) {
	for _, tc := range []struct{ command, lock, workspace string }{
		{"npm --ignore-scripts ci && npm test", "package-lock.json", ""},
		{"npm clean-install && node --test", "package-lock.json", ""},
		{"npm ic && node --test", "package-lock.json", ""},
		{"npm --no-audit ci && npm test", "package-lock.json", ""},
		{"yarn install --frozen-lockfile && yarn test", "yarn.lock", ""},
		{"pnpm fetch", "pnpm-lock.yaml", "packages: [web]\n"},
		{"pnpm install --ignore-workspace --frozen-lockfile", "web/pnpm-lock.yaml", "packages: [web]\n"},
		{"pnpm --ignore-workspace install --frozen-lockfile", "web/pnpm-lock.yaml", "packages: [web]\n"},
		{"pnpm install && pnpm test", "web/pnpm-lock.yaml", "packages: [web]\nsharedWorkspaceLockfile: false\n"},
		{"pnpm install && pnpm test", "pnpm-lock.yaml", "packages: [web]\nsharedWorkspaceLockfile: true\n"},
	} {
		t.Run(tc.command+tc.lock, func(t *testing.T) {
			options, _ := newGuidedSetupReviewFixture(t)
			writeFileForRepoMapTest(t, "package.json", `{"private":true,"workspaces":["web"]}`)
			writeFileForRepoMapTest(t, "web/package.json", "{}")
			writeFileForRepoMapTest(t, tc.lock, "{}")
			if tc.workspace != "" {
				writeFileForRepoMapTest(t, "pnpm-workspace.yaml", tc.workspace)
			}
			writeFileForRepoMapTest(t, ".readyci.yml", "version: 1\nsync: {exclude: ["+tc.lock+"]}\nchecks:\n  test:\n    prepare: cd web\n    command: "+tc.command+"\n")
			runGitForCLITest(t, "add", ".")
			report, err := buildSetupReport(options)
			if err != nil {
				t.Fatal(err)
			}
			items := report.Environment.Unresolved
			found := false
			for _, item := range items {
				found = found || item.Source == tc.lock
			}
			if !found {
				t.Errorf("expected review of %s: %v", tc.lock, items)
			}
		})
	}
}

func TestSetupFunctionPackageScope(t *testing.T) {
	newGuidedSetupReviewFixture(t)
	writeFileForRepoMapTest(t, "web/package.json", "{}")
	writeFileForRepoMapTest(t, "web/.npmrc", "registry=https://fixture.invalid/\n")
	writeFileForRepoMapTest(t, "package.json", `{"packageManager":"pnpm@12.3.4"}`)
	var plan checkRunPlan
	plan.Name = "test"
	plan.Options.PrepareCommands = []string{"run_tests() { pnpm test; }"}
	plan.Options.Command = "cd web && run_tests"
	_, decl, items := setupPlanReview(".", config.ProjectConfig{}, plan, nil, false)
	if len(decl) != 0 || len(items) == 0 || !strings.Contains(items[0].Detail, "directory") {
		t.Errorf("function assumed definition scope: %v %v", decl, items)
	}
}

func TestSetupPnpmInstallLockOverride(t *testing.T) {
	root := t.TempDir()
	writeFileForRepoMapTest(t, filepath.Join(root, "package.json"), `{"engines":{"node":"22"},"packageManager":"pnpm@11.3.0"}`)
	for _, flag := range []string{"--lockfile-dir=locks", "--lockfile-dir locks", "--config.lockfile-dir=locks", "--shared-workspace-lockfile=false"} {
		got, items := setupDeclaredRuntimeRequirements(root, []string{"pnpm install " + flag + " --frozen-lockfile"})
		if got["node"] != "22" || got["pnpm"] != "11.3.0" {
			t.Errorf("%s lost pins: %v", flag, got)
		}
		if len(items) == 0 {
			t.Errorf("unreviewed install with %s", flag)
		}
	}
}

func TestSetupWorkspaceIndividualLocks(t *testing.T) {
	options, _ := newGuidedSetupReviewFixture(t)
	writeFileForRepoMapTest(t, "package.json", "{}")
	writeFileForRepoMapTest(t, "web/package.json", "{}")
	writeFileForRepoMapTest(t, "pnpm-workspace.yaml", "packages: [web]\nsharedWorkspaceLockfile: false\n")
	writeFileForRepoMapTest(t, "web/pnpm-lock.yaml", "{}")
	writeFileForRepoMapTest(t, ".readyci.yml", "version: 1\nsync: {exclude: [web/pnpm-lock.yaml]}\nchecks:\n  test:\n    command: pnpm install --frozen-lockfile && pnpm test\n")
	runGitForCLITest(t, "add", ".")
	report, err := buildSetupReport(options)
	if err != nil {
		t.Fatal(err)
	}
	if len(report.Environment.Unresolved) == 0 {
		t.Fatal("recursive install assumed a shared lock")
	}
}

func TestSetupPnpmLockEnvironment(t *testing.T) {
	for _, key := range []string{"PNPM_CONFIG_LOCKFILE_DIR", "PNPM_CONFIG_SHARED_WORKSPACE_LOCKFILE"} {
		var plan checkRunPlan
		plan.Name = "test"
		plan.Options.Command = "pnpm install --frozen-lockfile && pnpm test"
		for _, mode := range []string{"env", "export"} {
			plan.Options.Env = nil
			if mode == "env" {
				plan.Options.Env = map[string]string{key: "other"}
			} else {
				plan.Options.PrepareCommands = []string{"export " + key + "=other"}
			}
			if _, _, items := setupPlanReview(t.TempDir(), config.ProjectConfig{}, plan, nil, false); len(items) == 0 {
				t.Errorf("%s %s: missing review", mode, key)
			}
		}
	}
}

func TestSetupYarnConfigSource(t *testing.T) {
	for name, version := range map[string]string{".yarnrc": "1.22.22", ".yarnrc.yml": "4.9.2"} {
		t.Run(name, func(t *testing.T) {
			options, _ := newGuidedSetupReviewFixture(t)
			writeFileForRepoMapTest(t, "web/package.json", `{"packageManager":"yarn@`+version+`"}`)
			writeFileForRepoMapTest(t, name, "nodeLinker: node-modules\n")
			writeFileForRepoMapTest(t, ".readyci.yml", "version: 1\nsync: {exclude: ["+name+"]}\nchecks:\n  test:\n    prepare: cd web\n    command: yarn install && yarn test\n    runtime_requirements: {yarn: '"+version+"'}\n")
			runGitForCLITest(t, "add", ".")
			report, err := buildSetupReport(options)
			if err != nil {
				t.Fatal(err)
			}
			items := report.Environment.Unresolved
			if len(items) != 1 || items[0].Source != name {
				t.Errorf("missing %s: %v", name, items)
			}
		})
	}
}

func TestSetupYarnConfigUsesPlan(t *testing.T) {
	options, _ := newGuidedSetupReviewFixture(t)
	writeFileForRepoMapTest(t, "package.json", `{"packageManager":"yarn@1.22.22"}`)
	writeFileForRepoMapTest(t, ".yarnrc.yml", "nodeLinker: node-modules\n")
	writeFileForRepoMapTest(t, ".readyci.yml", "version: 1\nsync: {exclude: [.yarnrc.yml]}\nchecks:\n  test:\n    command: yarn install && yarn test\n    runtime_requirements: {yarn: installed}\n")
	runGitForCLITest(t, "add", ".")
	report, err := buildSetupReport(options)
	if err != nil {
		t.Fatal(err)
	}
	for _, item := range report.Environment.Unresolved {
		if item.Source == ".yarnrc.yml" {
			return
		}
	}
	t.Fatalf("missed modern configuration: %v", report.Environment.Unresolved)
}

func TestSetupSymlinkedLock(t *testing.T) {
	options, _ := newGuidedSetupReviewFixture(t)
	writeFileForRepoMapTest(t, "package.json", "{}")
	writeFileForRepoMapTest(t, "lock.json", "{}")
	if err := os.Symlink("lock.json", "package-lock.json"); err != nil {
		t.Fatal(err)
	}
	writeFileForRepoMapTest(t, ".readyci.yml", "version: 1\nsync: {exclude: [package-lock.json, lock.json]}\nchecks:\n  test:\n    command: npm ci && npm test\n")
	runGitForCLITest(t, "add", ".")
	report, err := buildSetupReport(options)
	if err != nil {
		t.Fatal(err)
	}
	if items := report.Environment.Unresolved; len(items) == 0 || !strings.Contains(items[0].Detail, "package-lock.json") {
		t.Fatalf("ignored symlink: %v", items)
	}
}

func TestSetupNpmInstallUsesYarnLock(t *testing.T) {
	options, _ := newGuidedSetupReviewFixture(t)
	writeFileForRepoMapTest(t, "package.json", "{}")
	writeFileForRepoMapTest(t, "yarn.lock", "")
	runGitForCLITest(t, "add", ".")
	for _, verb := range []string{"install", "i", "ci", "clean-install"} {
		writeFileForRepoMapTest(t, ".readyci.yml", "version: 1\nsync: {exclude: [yarn.lock]}\nchecks:\n  test:\n    command: npm "+verb+" && npm test\n")
		report, err := buildSetupReport(options)
		if err != nil {
			t.Fatal(err)
		}
		warned := false
		for _, item := range report.Environment.Unresolved {
			warned = warned || item.Source == "yarn.lock"
		}
		if warned != (verb == "install" || verb == "i") {
			t.Errorf("%s: %v", verb, report.Environment.Unresolved)
		}
	}
}

func TestSetupFunctionShadowsBuiltin(t *testing.T) {
	root := t.TempDir()
	writeFileForRepoMapTest(t, filepath.Join(root, "package.json"), `{"packageManager":"pnpm@11.3.0"}`)
	for _, commands := range [][]string{{"test() { pnpm test; }; test"}, {"test() { pnpm test; }", "test"}} {
		var plan checkRunPlan
		plan.Name = "test"
		plan.Options.PrepareCommands = commands[:len(commands)-1]
		plan.Options.Command = commands[len(commands)-1]
		if _, _, items := setupPlanReview(root, config.ProjectConfig{}, plan, nil, false); len(items) == 0 {
			t.Errorf("%v: ignored shadowed test", commands)
		}
	}
}

func TestSetupYarnConfigOverride(t *testing.T) {
	options, _ := newGuidedSetupReviewFixture(t)
	writeFileForRepoMapTest(t, "package.json", `{"packageManager":"yarn@4.9.2"}`)
	writeFileForRepoMapTest(t, ".ci-yarn.yml", "nodeLinker: node-modules\n")
	writeFileForRepoMapTest(t, ".readyci.yml", `version: 1
sync: {exclude: [.ci-yarn.yml]}
checks:
  test:
    env: {YARN_RC_FILENAME: .ci-yarn.yml}
    runtime_requirements: {yarn: "4.9.2"}
    command: yarn install && yarn test
`)
	runGitForCLITest(t, "add", ".")
	report, err := buildSetupReport(options)
	if err != nil {
		t.Fatal(err)
	}
	if items := report.Environment.Unresolved; len(items) != 1 || items[0].Source != ".ci-yarn.yml" {
		t.Errorf("missing Yarn override: %v", items)
	}
}

func TestSetupYarnNestedProjectLock(t *testing.T) {
	options, _ := newGuidedSetupReviewFixture(t)
	writeFileForRepoMapTest(t, "package.json", `{"private":true,"workspaces":["web"]}`)
	writeFileForRepoMapTest(t, "web/package.json", "{}")
	writeFileForRepoMapTest(t, "yarn.lock", "")
	writeFileForRepoMapTest(t, "web/yarn.lock", "")
	runGitForCLITest(t, "add", ".")
	for version, lock := range map[string]string{"4.9.2": "web/yarn.lock", "1.22.22": "yarn.lock"} {
		writeFileForRepoMapTest(t, ".readyci.yml", "version: 1\nsync: {exclude: [yarn.lock, web/yarn.lock]}\nchecks:\n  test:\n    prepare: cd web\n    command: yarn install && yarn test\n    runtime_requirements: {yarn: '"+version+"'}\n")
		report, err := buildSetupReport(options)
		if err != nil {
			t.Fatal(err)
		}
		items := report.Environment.Unresolved
		if len(items) != 1 || items[0].Source != lock {
			t.Errorf("%s: %v", version, items)
		}
	}
}

func TestSetupIndependentPackageExports(t *testing.T) {
	const project = "NPM_CONFIG_WORKSPACE=web"
	const lock = "npm_config_lockfile_dir=."
	for _, prepare := range []string{
		"export " + project + "; export " + lock,
		"export " + lock + " " + project,
		"if test -e flag; then export " + lock + "; else export " + project + "; fi",
	} {
		var plan checkRunPlan
		plan.Name = "test"
		plan.Options.PrepareCommands = []string{prepare}
		plan.Options.Command = "npm test"
		if _, _, items := setupPlanReview(t.TempDir(), config.ProjectConfig{}, plan, nil, false); len(items) == 0 {
			t.Errorf("%s: lost workspace selection", prepare)
		}
	}
}

func TestSetupNpmPackageLockFlag(t *testing.T) {
	options, _ := newGuidedSetupReviewFixture(t)
	writeFileForRepoMapTest(t, "package.json", "{}")
	writeFileForRepoMapTest(t, "package-lock.json", "{}")
	runGitForCLITest(t, "add", ".")
	for _, cmd := range []string{"npm install --no-package-lock", "npm install --package-lock=false", "npm --no-package-lock install", "npm install --no-package-lock --package-lock=true", "npm ci --no-package-lock"} {
		writeFileForRepoMapTest(t, ".readyci.yml", "version: 1\nsync: {exclude: [package-lock.json]}\nchecks:\n  test:\n    command: "+cmd+" && npm test\n")
		report, err := buildSetupReport(options)
		if err != nil {
			t.Fatal(err)
		}
		want := strings.Contains(cmd, "--package-lock=true") || strings.Contains(cmd, " ci ")
		if items := report.Environment.Unresolved; (len(items) > 0) != want {
			t.Errorf("%s: %v", cmd, items)
		}
	}
}

func TestSetupWorkspaceMemberInputs(t *testing.T) {
	for _, cmd := range []string{"npm ci", "npm install --no-package-lock", "npm install --package-lock=false", "yarn install", "yarn workspaces run test", "pnpm install", "pnpm ci", "pnpm clean-install", "pnpm ic", "pnpm install-clean"} {
		t.Run(cmd, func(t *testing.T) {
			options, _ := newGuidedSetupReviewFixture(t)
			writeFileForRepoMapTest(t, "package.json", `{"private":true,"workspaces":["packages/*"]}`)
			if strings.HasPrefix(cmd, "pnpm ") {
				writeFileForRepoMapTest(t, "pnpm-workspace.yaml", "packages: ['packages/*']\n")
			}
			writeFileForRepoMapTest(t, "packages/a/package.json", "{}")
			writeFileForRepoMapTest(t, "other/package.json", "{}")
			writeFileForRepoMapTest(t, ".readyci.yml", "version: 1\nsync: {exclude: [packages/a/package.json, other/package.json]}\nchecks:\n  test:\n    command: "+cmd+"\n")
			runGitForCLITest(t, "add", ".")
			report, err := buildSetupReport(options)
			if err != nil {
				t.Fatal(err)
			}
			if items := report.Environment.Unresolved; len(items) != 1 || items[0].Source != "packages/a/package.json" {
				t.Errorf("workspace manifest selection: %v", items)
			}
			if err := os.Remove("packages/a/package.json"); err != nil {
				t.Fatal(err)
			}
			writeFileForRepoMapTest(t, ".readyci.yml", "version: 1\nchecks:\n  test:\n    changes: staged\n    command: "+cmd+"\n")
			runGitForCLITest(t, "add", ".readyci.yml")
			report, err = buildSetupReport(options)
			if err != nil {
				t.Fatal(err)
			}
			if items := report.Environment.Unresolved; len(items) != 1 || !strings.Contains(items[0].Detail, "packages/a/package.json") {
				t.Errorf("missing staged member: %v", items)
			}
		})
	}
}

func TestSetupSourcedDirectory(t *testing.T) {
	newGuidedSetupReviewFixture(t)
	writeFileForRepoMapTest(t, "web/package.json", `{"packageManager":"pnpm@12.3.4"}`)
	writeFileForRepoMapTest(t, "ci.sh", "cd ..\n")
	for _, source := range []string{"source", "."} {
		var plan checkRunPlan
		plan.Name = "test"
		plan.Options.PrepareCommands = []string{"cd web", source + " ../ci.sh"}
		plan.Options.Command = "pnpm test"
		_, _, items := setupPlanReview(".", config.ProjectConfig{}, plan, nil, false)
		uncertain := false
		for _, item := range items {
			uncertain = uncertain || strings.Contains(item.Detail, "working directory is dynamic")
		}
		if !uncertain {
			t.Errorf("%s: missed directory uncertainty %v", source, items)
		}
	}
}

func TestSetupYarnScriptLock(t *testing.T) {
	options, _ := newGuidedSetupReviewFixture(t)
	writeFileForRepoMapTest(t, "yarn.lock", "")
	writeFileForRepoMapTest(t, "package.json", "{}")
	writeFileForRepoMapTest(t, ".readyci.yml", "version: 1\nsync: {exclude: [yarn.lock]}\nchecks:\n  test:\n    command: yarn test\n    runtime_requirements: {yarn: '4.9.2'}\n")
	runGitForCLITest(t, "add", ".")
	report, err := buildSetupReport(options)
	if err != nil {
		t.Fatal(err)
	}
	if items := report.Environment.Unresolved; len(items) != 1 || items[0].Source != "yarn.lock" {
		t.Errorf("missed script lock: %v", items)
	}
}

func TestSetupWorkspaceDefaults(t *testing.T) {
	for _, manager := range []string{"pnpm", "yarn"} {
		t.Run(manager, func(t *testing.T) {
			options, _ := newGuidedSetupReviewFixture(t)
			version := "4.9.2"
			if manager == "pnpm" {
				version = "11.3.0"
				writeFileForRepoMapTest(t, "app/pnpm-workspace.yaml", "sharedWorkspaceLockfile: true\n")
			}
			writeFileForRepoMapTest(t, "app/package.json", `{"private":true,"workspaces":["packages/*"]}`)
			writeFileForRepoMapTest(t, "app/packages/a/package.json", "{}")
			writeFileForRepoMapTest(t, ".readyci.yml", "version: 1\nsync: {exclude: [app/packages/a/package.json]}\nchecks:\n  test:\n    prepare: cd app\n    command: "+manager+" install\n    runtime_requirements: {"+manager+": '"+version+"'}\n")
			runGitForCLITest(t, "add", ".")
			report, err := buildSetupReport(options)
			if err != nil {
				t.Fatal(err)
			}
			items := report.Environment.Unresolved
			if manager == "pnpm" && len(items) != 0 || manager == "yarn" && (len(items) != 1 || items[0].Source != "app/packages/a/package.json") {
				t.Errorf("workspace manifest selection: %v", items)
			}
		})
	}
}

func TestSetupFailedSourceDirectory(t *testing.T) {
	newGuidedSetupReviewFixture(t)
	writeFileForRepoMapTest(t, "web/package.json", `{"packageManager":"pnpm@12.3.4"}`)
	writeFileForRepoMapTest(t, "ci.sh", "cd ..; false\n")
	for _, source := range []string{"source ../ci.sh", ". ../ci.sh", "eval 'cd ..; false'", "back() { cd ..; false; }; back"} {
		var plan checkRunPlan
		plan.Name = "test"
		plan.Options.PrepareCommands = []string{"cd web"}
		plan.Options.Command = source + " || pnpm test"
		_, _, items := setupPlanReview(".", config.ProjectConfig{}, plan, nil, false)
		uncertain := false
		for _, item := range items {
			uncertain = uncertain || strings.Contains(item.Detail, "working directory is dynamic")
		}
		if !uncertain {
			t.Errorf("%s: missed directory uncertainty %v", source, items)
		}
	}
}

func TestSetupNestedPnpmWorkspaceWithoutRootManifest(t *testing.T) {
	options, _ := newGuidedSetupReviewFixture(t)
	writeFileForRepoMapTest(t, "package.json", "{}")
	writeFileForRepoMapTest(t, "web/pnpm-workspace.yaml", "packages: [app]\n")
	writeFileForRepoMapTest(t, "web/app/package.json", "{}")
	writeFileForRepoMapTest(t, "web/pnpm-lock.yaml", "{}")
	writeFileForRepoMapTest(t, ".readyci.yml", `version: 1
sync: {exclude: [web/pnpm-workspace.yaml, web/pnpm-lock.yaml, web/app/package.json]}
checks:
  test:
    prepare: cd web
    command: pnpm install --frozen-lockfile
`)
	runGitForCLITest(t, "add", ".")
	report, err := buildSetupReport(options)
	if err != nil {
		t.Fatal(err)
	}
	got := map[string]bool{}
	for _, item := range report.Environment.Unresolved {
		got[item.Source] = true
	}
	for _, input := range []string{"web/pnpm-workspace.yaml", "web/pnpm-lock.yaml", "web/app/package.json"} {
		if !got[input] {
			t.Errorf("missing %s: %v", input, got)
		}
	}
}

func TestSetupPnpmMembership(t *testing.T) {
	options, _ := newGuidedSetupReviewFixture(t)
	for _, dir := range []string{"packages/member", "packages/sub", "independent"} {
		writeFileForRepoMapTest(t, dir+"/package.json", "{}")
		writeFileForRepoMapTest(t, dir+"/pnpm-lock.yaml", "")
	}
	writeFileForRepoMapTest(t, "pnpm-workspace.yaml", "packages: ['!packages/sub','packages/*']\n")
	writeFileForRepoMapTest(t, "pnpm-lock.yaml", "")
	runGitForCLITest(t, "add", ".")
	for _, dir := range []string{".", "independent", "packages/sub"} {
		exclude := "independent/pnpm-lock.yaml, packages/sub/pnpm-lock.yaml"
		if dir == "." {
			exclude += ", packages/sub/package.json"
		}
		writeFileForRepoMapTest(t, ".readyci.yml", "version: 1\nsync: {exclude: ["+exclude+"]}\nchecks:\n  test:\n    prepare: cd "+dir+"\n    command: pnpm install --frozen-lockfile\n    runtime_requirements: {pnpm: '11.29.0'}\n")
		report, err := buildSetupReport(options)
		if err != nil {
			t.Fatal(err)
		}
		items := report.Environment.Unresolved
		if dir == "." && len(items) != 0 || dir != "." && (len(items) != 1 || items[0].Source != dir+"/pnpm-lock.yaml") {
			t.Errorf("%s: %v", dir, items)
		}
	}
	writeFileForRepoMapTest(t, ".readyci.yml", `version: 1
sync: {exclude: [independent/pnpm-lock.yaml, pnpm-lock.yaml]}
checks:
  test:
    prepare: cd independent
    command: pnpm install --frozen-lockfile
    runtime_requirements: {pnpm: '11.20.0'}
`)
	report, err := buildSetupReport(options)
	if err != nil {
		t.Fatal(err)
	}
	if items := report.Environment.Unresolved; len(items) != 1 || items[0].Source != "pnpm-lock.yaml" {
		t.Errorf("older shared lock selection: %v", items)
	}
}

func TestSetupPnpmBranchLock(t *testing.T) {
	for name, data := range map[string]string{"pnpm-workspace.yaml": "gitBranchLockfile: true\n", ".npmrc": "git-branch-lockfile=true\n"} {
		root := t.TempDir()
		writeFileForRepoMapTest(t, filepath.Join(root, name), data)
		_, items := setupDeclaredRuntimeRequirements(root, []string{"pnpm install --frozen-lockfile"})
		if len(items) == 0 {
			t.Errorf("%s: branch lock not reviewed", name)
		}
	}
}

func TestSetupEvalDirectory(t *testing.T) {
	newGuidedSetupReviewFixture(t)
	writeFileForRepoMapTest(t, "web/package.json", `{"packageManager":"pnpm@12.3.4"}`)
	var plan checkRunPlan
	plan.Name = "test"
	plan.Options.PrepareCommands = []string{"cd web", "eval 'cd ..'"}
	plan.Options.Command = "pnpm test"
	_, _, items := setupPlanReview(".", config.ProjectConfig{}, plan, nil, false)
	for _, item := range items {
		if strings.Contains(item.Detail, "working directory is dynamic") {
			return
		}
	}
	t.Fatalf("missed directory uncertainty: %v", items)
}

func TestSetupDynamicDirectoryCall(t *testing.T) {
	newGuidedSetupReviewFixture(t)
	writeFileForRepoMapTest(t, "web/package.json", `{"engines":{"node":"24"}}`)
	writeFileForRepoMapTest(t, "package.json", `{"engines":{"node":"22"}}`)
	for _, call := range []string{`action=cd; "$action" ..`, `back() { cd ..; }; action=back; "$action"`} {
		var plan checkRunPlan
		plan.Name = "test"
		plan.Options.PrepareCommands = []string{"cd web", call}
		plan.Options.Command = "npm test"
		_, _, items := setupPlanReview(".", config.ProjectConfig{}, plan, nil, false)
		uncertain := false
		for _, item := range items {
			uncertain = uncertain || strings.Contains(item.Detail, "working directory is dynamic")
		}
		if !uncertain {
			t.Errorf("%s: missed directory uncertainty: %v", call, items)
		}
	}
}

func TestSetupPnpmRecursiveAliases(t *testing.T) {
	root := t.TempDir()
	writeFileForRepoMapTest(t, filepath.Join(root, "pnpm-workspace.yaml"), "packages: ['packages/*']\n")
	writeFileForRepoMapTest(t, filepath.Join(root, "packages/a/package.json"), "{}")
	for _, alias := range []string{"recursive", "multi", "m", "-r", "--recursive"} {
		for _, command := range []string{"run test", "install"} {
			cmd := "pnpm " + alias + " " + command
			if _, items := setupDeclaredRuntimeRequirements(root, []string{cmd}); len(items) == 0 {
				t.Errorf("missing scope review for %s", cmd)
			}
		}
	}
}

func TestSetupPnpmAlternateWorkspaceManifests(t *testing.T) {
	options, _ := newGuidedSetupReviewFixture(t)
	writeFileForRepoMapTest(t, "package.json", "{}")
	writeFileForRepoMapTest(t, "pnpm-workspace.yaml", "packages: ['packages/*']\n")
	files := []string{"packages/a/package.json5", "packages/b/package.yaml"}
	writeFileForRepoMapTest(t, files[0], "{name:'a'}")
	writeFileForRepoMapTest(t, files[1], "name: b\n")
	writeFileForRepoMapTest(t, "pnpm-lock.yaml", "")
	runGitForCLITest(t, "add", ".")
	for _, staged := range []bool{false, true} {
		cfg := "version: 1\nsync: {exclude: [packages/a/package.json5, packages/b/package.yaml, pnpm-lock.yaml]}\nchecks:\n  test:\n"
		if staged {
			cfg = "version: 1\nchecks:\n  test:\n    changes: staged\n"
			for _, name := range files {
				if err := os.Remove(name); err != nil {
					t.Fatal(err)
				}
			}
		}
		writeFileForRepoMapTest(t, ".readyci.yml", cfg+"    command: pnpm ci\n")
		runGitForCLITest(t, "add", ".readyci.yml")
		report, err := buildSetupReport(options)
		if err != nil {
			t.Fatal(err)
		}
		// The JSON5 syntax cannot be interpreted as a package script
		// graph. Retain the input exclusions and a separate scope review.
		want := 4
		if staged {
			want = 2
		}
		items := report.Environment.Unresolved
		if !staged && !strings.Contains(strings.Join(setupUnresolvedNotes(items), " "), "pnpm workspace installation scripts") {
			t.Errorf("unconfirmed JSON5 scripts: %v", items)
		}
		if len(items) != want {
			t.Errorf("staged=%v: %v", staged, items)
		}
	}
}

func TestSetupYarnStepConfigFiles(t *testing.T) {
	options, _ := newGuidedSetupReviewFixture(t)
	for _, path := range []string{"a/.yarnrc.yml", "a/.a.yml", "a/.b.yml", "b/.yarnrc.yml", "b/.a.yml", "b/.b.yml"} {
		writeFileForRepoMapTest(t, path, "nodeLinker: node-modules\n")
	}
	writeFileForRepoMapTest(t, ".readyci.yml", `version: 1
sync: {exclude: [a/.yarnrc.yml, b/.yarnrc.yml, a/.b.yml, b/.a.yml, b/.b.yml]}
checks:
  test:
    runtime_requirements: {yarn: "4.9.2"}
    steps:
      - name: a
        env: {YARN_RC_FILENAME: .a.yml}
        command: cd a && yarn test
      - name: b
        env: {YARN_RC_FILENAME: .b.yml}
        command: cd b && yarn test
`)
	runGitForCLITest(t, "add", ".")
	report, err := buildSetupReport(options)
	if err != nil {
		t.Fatal(err)
	}
	if items := report.Environment.Unresolved; len(items) != 1 || items[0].Source != "b/.b.yml" {
		t.Errorf("expected only b/.b.yml: %v", items)
	}
}

func TestSetupYarnConfigThroughSharedScript(t *testing.T) {
	options, _ := newGuidedSetupReviewFixture(t)
	writeFileForRepoMapTest(t, "package.json", `{"scripts":{"test":"yarn run unit","unit":"node --test"}}`)
	writeFileForRepoMapTest(t, ".a.yml", "nodeLinker: node-modules\n")
	writeFileForRepoMapTest(t, ".b.yml", "nodeLinker: node-modules\n")
	writeFileForRepoMapTest(t, ".readyci.yml", `version: 1
sync: {exclude: [.b.yml]}
checks:
  test:
    runtime_requirements: {yarn: "4.9.2"}
    steps:
      - name: a
        env: {YARN_RC_FILENAME: .a.yml}
        command: npm test
      - name: b
        env: {YARN_RC_FILENAME: .b.yml}
        command: npm test
`)
	runGitForCLITest(t, "add", ".")
	report, err := buildSetupReport(options)
	if err != nil {
		t.Fatal(err)
	}
	if items := report.Environment.Unresolved; len(items) != 1 || items[0].Source != ".b.yml" {
		t.Errorf("missing second step: %v", items)
	}
}

func TestSetupPnpmRootManifestPrecedence(t *testing.T) {
	options, _ := newGuidedSetupReviewFixture(t)
	writeFileForRepoMapTest(t, "pnpm-workspace.yaml", "packages: [web]\n")
	writeFileForRepoMapTest(t, ".readyci.yml", "version: 1\nsync: {exclude: [package.yaml, package.json5, web/package.yaml]}\nchecks:\n  test:\n    command: pnpm install\n")
	writeFileForRepoMapTest(t, "web/package.yaml", "name: web\n")
	writeFileForRepoMapTest(t, "web/package.json", "{}")
	for _, name := range []string{"package.yaml", "package.json5", "package.json"} {
		writeFileForRepoMapTest(t, name, "{}")
		runGitForCLITest(t, "add", ".")
		report, err := buildSetupReport(options)
		if err != nil {
			t.Fatal(err)
		}
		items := report.Environment.Unresolved
		if name == "package.json" && len(items) != 0 || name != "package.json" && (len(items) != 1 || items[0].Source != name) {
			t.Errorf("%s: wrong manifest precedence %v", name, items)
		}
	}
}

func TestSetupLoopDirectory(t *testing.T) {
	root := t.TempDir()
	for _, command := range []string{
		"for pkg in first second; do npm test || exit 1; cd web || break; done",
		"while test -d web; do npm test || exit 1; cd web || break; done",
	} {
		if _, items := setupDeclaredRuntimeRequirements(root, []string{command}); len(items) == 0 {
			t.Errorf("missed directory change: %s", command)
		}
	}
}

func TestSetupNestedYarnWorkspace(t *testing.T) {
	options, _ := newGuidedSetupReviewFixture(t)
	writeFileForRepoMapTest(t, "package.json", `{"workspaces":["packages/*"]}`)
	writeFileForRepoMapTest(t, "packages/parent/package.json", `{"workspaces":["children/*"]}`)
	writeFileForRepoMapTest(t, "packages/parent/children/leaf/package.json", "{}")
	writeFileForRepoMapTest(t, "yarn.lock", "")
	writeFileForRepoMapTest(t, ".readyci.yml", `version: 1
sync: {exclude: [packages/parent/children/leaf/package.json]}
checks:
  test:
    runtime_requirements: {yarn: "4.9.2"}
    command: yarn workspaces foreach -A run test
`)
	runGitForCLITest(t, "add", ".")
	report, err := buildSetupReport(options)
	if err != nil {
		t.Fatal(err)
	}
	if items := report.Environment.Unresolved; len(items) != 1 || items[0].Source != "packages/parent/children/leaf/package.json" {
		t.Errorf("nested workspace: %v", items)
	}
}

func TestSetupNpmDependencyOptions(t *testing.T) {
	root := t.TempDir()
	writeFileForRepoMapTest(t, filepath.Join(root, "package.json"), `{"engines":{"node":"22.23.5"}}`)
	for _, opts := range []string{"--include=dev", "--omit optional", "--production=false", "--only=prod"} {
		if got, items := setupDeclaredRuntimeRequirements(root, []string{"npm " + opts + " test"}); got["node"] != "22.23.5" || len(items) != 0 {
			t.Errorf("%s: %v %v", opts, got, items)
		}
	}
}

func TestSetupPackageScriptCDPath(t *testing.T) {
	newGuidedSetupReviewFixture(t)
	writeFileForRepoMapTest(t, "package.json", `{"scripts":{"test":"cd web && pnpm test"}}`)
	writeFileForRepoMapTest(t, "web/package.json", `{"packageManager":"pnpm@12.3.4"}`)
	writeFileForRepoMapTest(t, "packages/web/package.json", `{"packageManager":"pnpm@11.3.0"}`)
	for _, command := range []string{"npm test", "env CDPATH=packages npm test"} {
		var plan checkRunPlan
		plan.Name = "test"
		plan.Options.Command = command
		if command == "npm test" {
			plan.Options.Env = map[string]string{"CDPATH": "packages"}
		}
		_, decl, items := setupPlanReview(".", config.ProjectConfig{}, plan, nil, false)
		if len(decl) != 0 || len(items) == 0 {
			t.Errorf("%s: selected wrong package %v %v", command, decl, items)
		}
	}
}

func TestSetupNpmWorkspacesAlias(t *testing.T) {
	for _, cmd := range []string{"npm test --ws", "npm install --ws=true"} {
		if _, items := setupDeclaredRuntimeRequirements(t.TempDir(), []string{cmd}); len(items) == 0 {
			t.Errorf("%s: expected workspace review", cmd)
		}
	}
}

func TestSetupWorkspaceNegatedCharacterClass(t *testing.T) {
	options, _ := newGuidedSetupReviewFixture(t)
	writeFileForRepoMapTest(t, "package.json", `{"workspaces":["packages/[!_]*"]}`)
	writeFileForRepoMapTest(t, "packages/web/package.json", "{}")
	writeFileForRepoMapTest(t, "packages/_skip/package.json", "{}")
	writeFileForRepoMapTest(t, ".readyci.yml", "version: 1\nsync: {exclude: [packages/web/package.json, packages/_skip/package.json]}\nchecks:\n  test:\n    command: npm install\n")
	runGitForCLITest(t, "add", ".")
	report, err := buildSetupReport(options)
	if err != nil {
		t.Fatal(err)
	}
	if items := report.Environment.Unresolved; len(items) != 1 || items[0].Source != "packages/web/package.json" {
		t.Errorf("workspace selection: %v", items)
	}
}

func TestSetupPnpmIndependentRuntime(t *testing.T) {
	root := t.TempDir()
	writeFileForRepoMapTest(t, filepath.Join(root, "package.json"), `{"devEngines":{"packageManager":{"name":"pnpm","version":"12.3.4"}}}`)
	writeFileForRepoMapTest(t, filepath.Join(root, "pnpm-workspace.yaml"), "packages: ['packages/*']\n")
	writeFileForRepoMapTest(t, filepath.Join(root, "packages/member/package.json"), "{}")
	for command, want := range map[string]string{
		"pnpm --ignore-workspace install && pnpm --ignore-workspace test": "installed",
		"pnpm --ignore-workspace install && pnpm test":                    "12.3.4",
	} {
		got, notes := setupDeclaredRuntimeRequirements(root, []string{"cd packages/member && " + command})
		if got["pnpm"] != want || len(notes) > 0 {
			t.Errorf("%s: %v %v", command, got, notes)
		}
	}
}

func TestSetupYarnScriptInputs(t *testing.T) {
	options, _ := newGuidedSetupReviewFixture(t)
	writeFileForRepoMapTest(t, "package.json", `{"workspaces":["packages/*"],"scripts":{"test":"YARN_RC_FILENAME=.ci.yml yarn run unit","unit":"node --test"}}`)
	writeFileForRepoMapTest(t, "packages/web/package.json", `{"scripts":{"web:test":"node --test"}}`)
	writeFileForRepoMapTest(t, "yarn.lock", "")
	writeFileForRepoMapTest(t, ".ci.yml", "enableScripts: false\n")
	for _, command := range []string{"npm test", "yarn run web:test", "yarn web:test"} {
		writeFileForRepoMapTest(t, ".readyci.yml", `version: 1
sync: {exclude: [.ci.yml, packages/web/package.json]}
checks:
  test:
    runtime_requirements: {yarn: "4.9.2"}
    command: `+command+"\n")
		runGitForCLITest(t, "add", ".")
		report, err := buildSetupReport(options)
		if err != nil {
			t.Fatal(err)
		}
		found := false
		for _, item := range report.Environment.Unresolved {
			if command == "npm test" {
				found = found || strings.Contains(item.Detail, "YARN_RC_FILENAME")
			} else {
				found = found || item.Source == "packages/web/package.json"
			}
		}
		if !found {
			t.Errorf("%s: %v", command, report.Environment.Unresolved)
		}
	}
}

func TestSetupPackageScriptSelections(t *testing.T) {
	options, _ := newGuidedSetupReviewFixture(t)
	writeFileForRepoMapTest(t, "package.json", `{"scripts":{"test":"cd web/sub && npm ci && node --test"}}`)
	writeFileForRepoMapTest(t, "pnpm-workspace.yaml", "packages: [web]\n")
	writeFileForRepoMapTest(t, "web/package.json", `{"scripts":{"test":"cd sub && npm ci"}}`)
	writeFileForRepoMapTest(t, "web/sub/package.json", "{}")
	writeFileForRepoMapTest(t, "web/sub/package-lock.json", "{}")
	for _, command := range []string{"npm cit", "npm install-ci-test", "npm install-test", "npm it", "npm sit", "npm clean-install-test", "cd web && pnpm --ignore-workspace test"} {
		if strings.Contains(command, "pnpm") {
			writeFileForRepoMapTest(t, ".npmrc", "recursive=false\n")
		}
		writeFileForRepoMapTest(t, ".readyci.yml", `version: 1
sync: {exclude: [web/sub/package-lock.json]}
checks:
  test:
    command: `+command+"\n")
		runGitForCLITest(t, "add", ".")
		report, err := buildSetupReport(options)
		if err != nil {
			t.Fatal(err)
		}
		found := false
		for _, item := range report.Environment.Unresolved {
			found = found || item.Source == "web/sub/package-lock.json"
		}
		if !found {
			t.Errorf("%s: %v", command, report.Environment.Unresolved)
		}
	}
}

func TestSetupLocalCDPath(t *testing.T) {
	root := t.TempDir()
	writeFileForRepoMapTest(t, filepath.Join(root, "web/package.json"), `{"engines":{"node":"20"}}`)
	for _, prefix := range []string{"CDPATH= cd web", "CDPATH=; cd web", "export CDPATH=''; cd web", "export CDPATH=packages; export CDPATH=; cd web", "export CDPATH=packages; unset CDPATH; cd web", "env CDPATH= bash -c 'cd web && npm test'"} {
		command := prefix
		if !strings.HasPrefix(prefix, "env ") {
			command += " && npm test"
		}
		got, notes := setupDeclaredRuntimeRequirements(root, []string{command})
		if got["node"] != "20" || len(notes) != 0 {
			t.Errorf("%s: %v %v", command, got, notes)
		}
	}
}

func TestSetupIndependentNpmAndExplicitYarnInputs(t *testing.T) {
	options, _ := newGuidedSetupReviewFixture(t)
	writeFileForRepoMapTest(t, "package.json", `{"private":true,"workspaces":["packages/*"]}`)
	writeFileForRepoMapTest(t, "packages/member/package.json", `{"name":"member"}`)
	writeFileForRepoMapTest(t, "packages/other/package.json", `{"name":"other"}`)
	writeFileForRepoMapTest(t, "package-lock.json", "{}")
	writeFileForRepoMapTest(t, "packages/member/package-lock.json", "{}")
	writeFileForRepoMapTest(t, ".yarnrc.ci", "--offline true\n")
	for command, want := range map[string]string{
		"cd packages/member && npm ci --no-workspaces":               "packages/member/package-lock.json",
		"cd packages/member && npm --no-workspaces ci":               "packages/member/package-lock.json",
		"yarn install --use-yarnrc .yarnrc.ci":                       ".yarnrc.ci",
		"yarn --cwd packages/member --use-yarnrc .yarnrc.ci install": ".yarnrc.ci",
	} {
		writeFileForRepoMapTest(t, ".readyci.yml", `version: 1
sync: {exclude: [packages/member/package-lock.json, packages/other/package.json, .yarnrc.ci]}
checks:
  test:
    runtime_requirements: {yarn: "1.22.22"}
    command: `+command+"\n")
		runGitForCLITest(t, "add", ".")
		report, err := buildSetupReport(options)
		if err != nil {
			t.Fatal(err)
		}
		found := false
		for _, item := range report.Environment.Unresolved {
			found = found || item.Source == want
			if strings.Contains(command, "npm") && item.Source == "packages/other/package.json" {
				t.Errorf("%s: selected sibling despite disabled workspaces", command)
			}
		}
		if !found {
			t.Errorf("%s: %v", command, report.Environment.Unresolved)
		}
	}
}

func TestSetupNestedInstallInputs(t *testing.T) {
	options, _ := newGuidedSetupReviewFixture(t)
	writeFileForRepoMapTest(t, "package.json", `{"scripts":{"postinstall":"cd web && npm ci"}}`)
	writeFileForRepoMapTest(t, "web/package.json", "{}")
	writeFileForRepoMapTest(t, "web/package-lock.json", "{}")
	for _, command := range []string{"yarn", "yarn --frozen-lockfile", "pnpm ci", "pnpm clean-install", "pnpm ic", "pnpm install-clean", "result=$(cd web && npm ci)", "echo \"$(cd web && npm ci)\"", "export status=\x60cd web && npm ci\x60"} {
		writeFileForRepoMapTest(t, ".readyci.yml", `version: 1
sync: {exclude: [web/package-lock.json]}
checks:
  test:
    prepare: `+command+`
    command: node --test
`)
		runGitForCLITest(t, "add", ".")
		report, err := buildSetupReport(options)
		if err != nil {
			t.Fatal(err)
		}
		if items := report.Environment.Unresolved; len(items) != 1 || items[0].Source != "web/package-lock.json" {
			t.Errorf("%s: %v", command, items)
		}
	}
}

func TestSetupRootWorkspaceInputs(t *testing.T) {
	options, _ := newGuidedSetupReviewFixture(t)
	writeFileForRepoMapTest(t, "package.json", `{"private":true,"workspaces":["packages/*"]}`)
	writeFileForRepoMapTest(t, "packages/web/package.json", `{"name":"web"}`)
	writeFileForRepoMapTest(t, "pnpm-workspace.yaml", "packages: ['packages/*']\n")
	writeFileForRepoMapTest(t, "components/lib/package.json", `{"name":"lib"}`)
	if err := os.Symlink("../components/lib", "packages/lib"); err != nil {
		t.Fatal(err)
	}
	for _, command := range []string{"npm ci --no-workspaces", "npm install --no-workspaces", "npm ci", "pnpm install"} {
		writeFileForRepoMapTest(t, ".readyci.yml", `version: 1
sync: {exclude: [packages/web/package.json, components/lib/package.json]}
checks:
  test:
    command: `+command+"\n")
		runGitForCLITest(t, "add", ".")
		report, err := buildSetupReport(options)
		if err != nil {
			t.Fatal(err)
		}
		link, member := false, false
		for _, item := range report.Environment.Unresolved {
			link = link || item.Source == "packages/lib"
			member = member || item.Source == "packages/web/package.json"
		}
		if !link || !member {
			t.Errorf("%s: %v", command, report.Environment.Unresolved)
		}
	}
}

func TestSetupYarnClassicLauncherConfig(t *testing.T) {
	options, _ := newGuidedSetupReviewFixture(t)
	writeFileForRepoMapTest(t, "app/.yarnrc", `yarn-path "./yarn.js"`)
	writeFileForRepoMapTest(t, "real/package.json", "{}")
	for _, version := range []string{"1.22.22", "4.9.2"} {
		writeFileForRepoMapTest(t, ".readyci.yml", `version: 1
sync: {exclude: [app/.yarnrc]}
checks:
  test:
    runtime_requirements: {yarn: "`+version+`"}
    command: cd app && yarn --cwd ../real test
`)
		runGitForCLITest(t, "add", ".")
		report, err := buildSetupReport(options)
		if err != nil {
			t.Fatal(err)
		}
		found := false
		for _, item := range report.Environment.Unresolved {
			found = found || item.Source == "app/.yarnrc"
		}
		if found != (version == "1.22.22") {
			t.Errorf("%s: %v", version, report.Environment.Unresolved)
		}
	}
}

func TestSetupYarnGlobalScriptInputs(t *testing.T) {
	options, _ := newGuidedSetupReviewFixture(t)
	writeFileForRepoMapTest(t, "package.json", `{"private":true,"workspaces":["packages/*"]}`)
	writeFileForRepoMapTest(t, "packages/web/package.json", `{"name":"web","scripts":{"test:ci":"npm --prefix . ci && node --test"}}`)
	writeFileForRepoMapTest(t, "packages/web/package-lock.json", "{}")
	writeFileForRepoMapTest(t, "yarn.lock", "")
	writeFileForRepoMapTest(t, ".readyci.yml", `version: 1
sync: {exclude: [packages/web/package-lock.json]}
checks:
  test:
    runtime_requirements: {yarn: "4.9.2"}
    command: yarn test:ci
`)
	runGitForCLITest(t, "add", ".")
	report, err := buildSetupReport(options)
	if err != nil {
		t.Fatal(err)
	}
	if items := report.Environment.Unresolved; len(items) != 1 || items[0].Source != "packages/web/package-lock.json" {
		t.Errorf("global script inputs: %v", items)
	}
	writeFileForRepoMapTest(t, "packages/ui/package.json", `{"name":"ui"}`)
	writeFileForRepoMapTest(t, ".readyci.yml", `version: 1
sync: {exclude: [packages/web/package-lock.json]}
checks:
  test:
    runtime_requirements: {yarn: "4.9.2"}
    command: yarn workspace ui run test:ci
`)
	runGitForCLITest(t, "add", ".")
	report, err = buildSetupReport(options)
	if err != nil {
		t.Fatal(err)
	}
	if items := report.Environment.Unresolved; len(items) != 1 || items[0].Source != "packages/web/package-lock.json" {
		t.Errorf("global dispatch from named workspace: %v", items)
	}
	writeFileForRepoMapTest(t, "packages/other/package.json", `{"name":"other","scripts":{"test:ci":"node --test"}}`)
	runGitForCLITest(t, "add", ".")
	report, err = buildSetupReport(options)
	if err != nil {
		t.Fatal(err)
	}
	if items := report.Environment.Unresolved; len(items) != 1 || !strings.Contains(items[0].Detail, "unique Yarn workspace") {
		t.Errorf("ambiguous global script: %v", items)
	}
}

func TestSetupRubyVersionFileSelectors(t *testing.T) {
	root := t.TempDir()
	for _, version := range []string{">=3.4", "ruby-3.x", "v3.4.6"} {
		writeFileForRepoMapTest(t, filepath.Join(root, ".ruby-version"), version+"\n")
		got, notes := setupDeclaredRuntimeRequirements(root, []string{"bundle exec rspec"})
		if got["ruby"] != "installed" || len(notes) == 0 {
			t.Errorf("%s: %v %v", version, got, notes)
		}
	}
}

func TestSetupYarnWorkspaceDispatch(t *testing.T) {
	options, _ := newGuidedSetupReviewFixture(t)
	writeFileForRepoMapTest(t, "package.json", `{"private":true,"workspaces":["packages/*"]}`)
	writeFileForRepoMapTest(t, "packages/web/package.json", `{"name":"web","scripts":{"test":"npm --prefix . ci && node --test"}}`)
	writeFileForRepoMapTest(t, "packages/web/package-lock.json", "{}")
	writeFileForRepoMapTest(t, "yarn.lock", "")
	for _, test := range []struct{ version, command string }{
		{"4.9.2", "yarn workspace web run test"},
		{"4.9.2", "yarn workspaces foreach -A run test"},
		{"1.22.22", "yarn workspace web test"},
		{"1.22.22", "yarn workspaces run test"},
	} {
		writeFileForRepoMapTest(t, ".readyci.yml", `version: 1
sync: {exclude: [packages/web/package-lock.json]}
checks:
  test:
    runtime_requirements: {yarn: "`+test.version+`"}
    command: `+test.command+"\n")
		runGitForCLITest(t, "add", ".")
		report, err := buildSetupReport(options)
		if err != nil {
			t.Fatal(err)
		}
		if items := report.Environment.Unresolved; len(items) != 1 || items[0].Source != "packages/web/package-lock.json" {
			t.Errorf("%s: %v", test.command, items)
		}
	}
}

func TestSetupIndependentNpmRuntime(t *testing.T) {
	root := t.TempDir()
	writeFileForRepoMapTest(t, filepath.Join(root, "package.json"), `{"workspaces":["web"],"devEngines":{"packageManager":{"name":"npm","version":"10.1.1"}}}`)
	writeFileForRepoMapTest(t, filepath.Join(root, "web/package.json"), "{}")
	for command, want := range map[string]string{
		"npm --prefix web ci && npm --prefix web test": "installed",
		"cd web && npm ci && npm test":                 "10.1.1",
	} {
		got, notes := setupDeclaredRuntimeRequirements(root, []string{command})
		if got["npm"] != want || len(notes) > 0 {
			t.Errorf("%s: %v %v", command, got, notes)
		}
	}
	writeFileForRepoMapTest(t, filepath.Join(root, "web/package.json"), `{"scripts":{"test":"tsc && node --test"}}`)
	got, notes := setupDeclaredRuntimeRequirements(root, []string{"npm --prefix web ci && npm --prefix web test"})
	if got["npm"] != "installed" || len(notes) > 0 {
		t.Errorf("prefix with compiler: %v %v", got, notes)
	}
	writeFileForRepoMapTest(t, filepath.Join(root, "package.json"), `{"devEngines":{"packageManager":{"name":"npm","version":"10.1.1"}}}`)
	writeFileForRepoMapTest(t, filepath.Join(root, "pnpm-workspace.yaml"), "packages: [web]\n")
	got, notes = setupDeclaredRuntimeRequirements(root, []string{"cd web && npm ci && npm test"})
	if got["npm"] != "installed" || len(notes) > 0 {
		t.Errorf("pnpm-only workspace: %v %v", got, notes)
	}
}

func TestSetupNpmWorkspaceExceptions(t *testing.T) {
	options, _ := newGuidedSetupReviewFixture(t)
	writeFileForRepoMapTest(t, "package.json", `{"workspaces":["packages/**","!packages/b/**","packages/b/a"]}`)
	writeFileForRepoMapTest(t, "packages/b/a/package.json", `{"name":"a"}`)
	writeFileForRepoMapTest(t, "packages/b/z/package.json", `{"name":"z"}`)
	writeFileForRepoMapTest(t, ".readyci.yml", `version: 1
sync: {exclude: [packages/b/z/package.json]}
checks:
  test:
    runtime_requirements: {node: installed, npm: installed}
    command: npm install
`)
	runGitForCLITest(t, "add", ".")
	report, err := buildSetupReport(options)
	if err != nil {
		t.Fatal(err)
	}
	if items := report.Environment.Unresolved; len(items) != 1 || items[0].Source != "packages/b/z/package.json" {
		t.Errorf("workspace exceptions: %v", items)
	}
}

func TestSetupUnsealedRuby(t *testing.T) {
	options, _ := newGuidedSetupReviewFixture(t)
	writeFileForRepoMapTest(t, ".readyci.yml", "version: 1\nchecks:\n  test:\n    command: bundle exec rake test\n")
	report, err := buildSetupReport(options)
	if err != nil {
		t.Fatal(err)
	}
	e := report.Environment
	if e.Status != "review_required" || len(e.Unresolved) != 1 || e.Unresolved[0].Subject != "ruby" || e.RuntimeRequirements["ruby"] != "" {
		t.Errorf("status %s, unresolved %v, requirements %v", e.Status, e.Unresolved, e.RuntimeRequirements)
	}
}

func TestSetupPackageHookInputs(t *testing.T) {
	for _, test := range []struct{ command, path, runtime string }{
		{"cd packages/a && pnpm test", ".pnpmfile.cjs", `pnpm: "11.3.0"`},
		{"cd packages/a && pnpm test", ".pnpmfile.mjs", `pnpm: "11.29.0"`},
		{"pnpm install --frozen-lockfile", ".pnpmfile.cjs", `pnpm: "10.33.2"`},
		{"pnpm install --frozen-lockfile", ".pnpmfile.mjs", `pnpm: "11.3.0"`},
		{"pnpm install --frozen-lockfile", ".pnpmfile.mjs", `pnpm: "11.15.1"`},
		{"pnpm install --frozen-lockfile", ".pnpmfile.mjs", `pnpm: "11.29.0"`},
		{"npm ci", "packages/a/sub/package-lock.json", "npm: installed"},
		{"pnpm install", "packages/a/sub/package-lock.json", "pnpm: installed"},
		{"yarn install", "packages/a/sub/package-lock.json", `yarn: "4.9.2"`},
		{"yarn workspace a run test", "packages/a/.yarnrc", `yarn: "1.22.22"`},
	} {
		t.Run(test.path, func(t *testing.T) {
			options, _ := newGuidedSetupReviewFixture(t)
			if test.command != "pnpm install" {
				writeFileForRepoMapTest(t, "package.json", `{"private":true,"workspaces":["packages/*"]}`)
			}
			writeFileForRepoMapTest(t, "pnpm-workspace.yaml", "packages: ['packages/*']\n")
			writeFileForRepoMapTest(t, "packages/a/package.json", `{"name":"a","scripts":{"postinstall":"npm --prefix sub ci","test":"node --test"}}`)
			writeFileForRepoMapTest(t, "packages/a/sub/package.json", "{}")
			writeFileForRepoMapTest(t, test.path, "")
			writeFileForRepoMapTest(t, ".readyci.yml", "version: 1\nsync: {exclude: ["+test.path+"]}\nchecks:\n  test:\n    runtime_requirements: {"+test.runtime+"}\n    command: "+test.command+"\n")
			runGitForCLITest(t, "add", ".")
			report, err := buildSetupReport(options)
			if err != nil {
				t.Fatal(err)
			}
			if items := report.Environment.Unresolved; len(items) != 1 || items[0].Source != test.path {
				t.Errorf("%s: %v", test.command, items)
			}
		})
	}
}

func TestSetupCustomPnpmHook(t *testing.T) {
	root := t.TempDir()
	writeFileForRepoMapTest(t, filepath.Join(root, "package.json"), "{}")
	for _, command := range []string{"pnpm install --config.pnpmfile=ci.cjs", "env npm_config_pnpmfile=ci.cjs pnpm install", "pnpm install"} {
		if command == "pnpm install" {
			writeFileForRepoMapTest(t, filepath.Join(root, ".npmrc"), "pnpmfile=ci.cjs\n")
		}
		_, notes := setupDeclaredRuntimeRequirements(root, []string{command})
		if !strings.Contains(strings.Join(notes, " "), "custom hook") {
			t.Errorf("%s: %v", command, notes)
		}
	}
}

func TestSetupDisabledPackageHooks(t *testing.T) {
	root := t.TempDir()
	writeFileForRepoMapTest(t, filepath.Join(root, "package.json"), `{"workspaces":["packages/*"],"scripts":{"pretest":"cd tools && node install.js","test":"cd src && node --test"}}`)
	writeFileForRepoMapTest(t, filepath.Join(root, "packages/web/package.json"), `{"scripts":{"postinstall":"cd tools && node install.js"}}`)
	writeFileForRepoMapTest(t, filepath.Join(root, "packages/web/tools/.node-version"), "16")
	writeFileForRepoMapTest(t, filepath.Join(root, "tools/.node-version"), "18")
	writeFileForRepoMapTest(t, filepath.Join(root, "src/.node-version"), "22")
	for _, command := range []string{"npm ci --ignore-scripts && npm test --ignore-scripts", "npm --ignore-scripts ci && npm --ignore-scripts test", "npm cit --ignore-scripts"} {
		got, notes := setupDeclaredRuntimeRequirements(root, []string{command})
		if got["node"] != "22" || len(notes) != 0 {
			t.Errorf("%s: %v %v", command, got, notes)
		}
	}
}

func TestSetupPnpmWorkspacePatternSegments(t *testing.T) {
	root := t.TempDir()
	writeFileForRepoMapTest(t, filepath.Join(root, "packages/a/package.json"), `{"name":"a"}`)
	writeFileForRepoMapTest(t, filepath.Join(root, "packages/b/package.json"), `{"name":"b"}`)
	for _, pattern := range []string{"packages/./*", "packages//*", "././packages/*"} {
		writeFileForRepoMapTest(t, filepath.Join(root, "pnpm-workspace.yaml"), "packages: ['"+pattern+"', '!packages/./b']\n")
		var inspection setupRuntimeInspection
		_, ok := inspection.collectWorkspaceMembers(root, "pnpm-workspace.yaml", false, false)
		got := inspection.pnpmInstallManifests
		if !ok || len(got) != 1 || got[0] != "packages/a/package.json" {
			t.Errorf("%s matched %v, %v", pattern, got, ok)
		}
	}
}

func TestSetupNpmLifecycleOptions(t *testing.T) {
	root := t.TempDir()
	writeFileForRepoMapTest(t, filepath.Join(root, "package.json"), `{"scripts":{"postinstall":"cd tools && node install.js"}}`)
	writeFileForRepoMapTest(t, filepath.Join(root, "tools/.node-version"), "22")
	for _, command := range []string{"npm install --audit false", "npm --fund true install", "npm install --ignore-scripts false"} {
		got, notes := setupDeclaredRuntimeRequirements(root, []string{command})
		if got["node"] != "22" || len(notes) > 0 {
			t.Errorf("%s: %v %v", command, got, notes)
		}
	}
	writeFileForRepoMapTest(t, filepath.Join(root, "package.json"), `{"workspaces":["packages/*"]}`)
	writeFileForRepoMapTest(t, filepath.Join(root, "packages/web/package.json"), `{"name":"web","scripts":{"postinstall":"cd tools && node install.js"}}`)
	writeFileForRepoMapTest(t, filepath.Join(root, "packages/web/tools/.node-version"), "20")
	writeFileForRepoMapTest(t, filepath.Join(root, ".npmrc"), "ignore-scripts=true\n")
	for command, hooks := range map[string]bool{
		"npm ci": false, "npm install": false, "npm ci --ignore-scripts=false": true,
		"npm ci --ignore-scripts false": true, "npm ci --no-ignore-scripts": true,
		"npm_config_ignore_scripts=false npm ci": true,
	} {
		got, notes := setupDeclaredRuntimeRequirements(root, []string{command})
		if (got["node"] == "20") != hooks || len(notes) > 0 {
			t.Errorf("%s: %v %v", command, got, notes)
		}
	}
}

func TestSetupPnpmScriptManifest(t *testing.T) {
	root := t.TempDir()
	writeFileForRepoMapTest(t, filepath.Join(root, "package.json"), `{"engines":{"node":"16"},"scripts":{"test":"node --test"}}`)
	writeFileForRepoMapTest(t, filepath.Join(root, "web/.ruby-version"), "3.4.6")
	writeFileForRepoMapTest(t, filepath.Join(root, "web/package.yaml"), "engines:\n  node: '22'\nscripts:\n  test: bundle exec rspec\n")
	command := []string{"pnpm --dir web test"}
	got, notes := setupDeclaredRuntimeRequirements(root, command)
	if got["node"] != "22" || got["ruby"] != "3.4.6" || len(notes) > 0 {
		t.Errorf("package.yaml: %v %v", got, notes)
	}
	writeFileForRepoMapTest(t, filepath.Join(root, "web/package.json5"), "{scripts: {test: 'node --test'}}")
	got, notes = setupDeclaredRuntimeRequirements(root, command)
	if len(notes) == 0 || got["ruby"] != "" || got["node"] == "16" {
		t.Errorf("unparsed package.json5: %v %v", got, notes)
	}
	writeFileForRepoMapTest(t, filepath.Join(root, "web/package.json"), `{"engines":{"node":"20"},"scripts":{"test":"node --test"}}`)
	got, notes = setupDeclaredRuntimeRequirements(root, command)
	if got["node"] != "20" || got["ruby"] != "" || len(notes) > 0 {
		t.Errorf("package.json: %v %v", got, notes)
	}
}

func TestSetupNpmInstallationForms(t *testing.T) {
	options, _ := newGuidedSetupReviewFixture(t)
	writeFileForRepoMapTest(t, "package.json", `{"scripts":{"test":"node --test","postinstall":"npm --prefix web ci"}}`)
	writeFileForRepoMapTest(t, "package-lock.json", "{}")
	writeFileForRepoMapTest(t, "web/package.json", "{}")
	writeFileForRepoMapTest(t, "web/package-lock.json", "{}")
	for command, want := range map[string]int{
		"npm install -g typescript":            0,
		"npm --global install typescript":      0,
		"npm install --global=true typescript": 0,
		"npm install --global=false":           2,
		"npm cleanInstall":                     2,
		"npm installClean":                     2,
		"npm installCiTest":                    2,
		"npm installTest":                      2,
	} {
		writeFileForRepoMapTest(t, ".readyci.yml", "version: 1\nsync: {exclude: [package-lock.json, web/package-lock.json]}\nchecks:\n  test:\n    command: "+command+" && npm test\n")
		runGitForCLITest(t, "add", ".")
		report, err := buildSetupReport(options)
		if err != nil {
			t.Fatal(err)
		}
		if items := report.Environment.Unresolved; len(items) != want {
			t.Errorf("%s: %v", command, items)
		}
	}
}

func TestSetupInstallationOwnerInputs(t *testing.T) {
	options, _ := newGuidedSetupReviewFixture(t)
	writeFileForRepoMapTest(t, "package.json", `{"private":true,"workspaces":["packages/*"],"scripts":{"postprepare":"npm --prefix tools ci"}}`)
	writeFileForRepoMapTest(t, "tools/package.json", "{}")
	writeFileForRepoMapTest(t, "tools/package-lock.json", "{}")
	writeFileForRepoMapTest(t, "pnpm-workspace.yaml", "packages: ['packages/*']\n")
	writeFileForRepoMapTest(t, "yarn.lock", "")
	writeFileForRepoMapTest(t, "packages/web/package.json", `{"name":"web","workspaces":["children/*"]}`)
	writeFileForRepoMapTest(t, "packages/web/children/ui/package.json", `{"name":"ui"}`)
	writeFileForRepoMapTest(t, "independent/package.json", `{"scripts":{"postinstall":"npm --prefix sub ci","prepare":"npm --prefix sub ci"}}`)
	writeFileForRepoMapTest(t, "independent/.pnpmfile.cjs", "")
	writeFileForRepoMapTest(t, "independent/sub/package.json", "{}")
	writeFileForRepoMapTest(t, "independent/sub/package-lock.json", "{}")
	for _, tc := range []struct {
		command, runtime string
		inputs           []string
	}{
		{"cd packages/web && npm ci", "npm: installed", []string{"tools/package-lock.json"}},
		{"cd packages/web/children/ui && yarn install", `yarn: "4.9.2"`, []string{"package.json"}},
		{"cd independent && pnpm install", "pnpm: installed", []string{"independent/.pnpmfile.cjs", "independent/sub/package-lock.json"}},
		{"cd independent && npm install -g .", "npm: installed", []string{"independent/package.json", "independent/sub/package-lock.json"}},
	} {
		writeFileForRepoMapTest(t, ".readyci.yml", "version: 1\nsync: {exclude: ["+strings.Join(tc.inputs, ", ")+"]}\nchecks:\n  test:\n    runtime_requirements: {"+tc.runtime+"}\n    command: "+tc.command+"\n")
		runGitForCLITest(t, "add", ".")
		report, err := buildSetupReport(options)
		if err != nil {
			t.Fatal(err)
		}
		for _, path := range tc.inputs {
			found := false
			for _, item := range report.Environment.Unresolved {
				found = found || item.Source == path
			}
			if !found {
				t.Errorf("%s: missed %s: %v", tc.command, path, report.Environment.Unresolved)
			}
		}
	}
}

func TestSetupLocalInstallOperands(t *testing.T) {
	options, _ := newGuidedSetupReviewFixture(t)
	writeFileForRepoMapTest(t, "package.json", "{}")
	writeFileForRepoMapTest(t, "tools/package.json", "{}")
	for command, path := range map[string]string{
		"pnpm add ./tools":                               "tools/package.json",
		"pnpm install ./tools":                           "tools/package.json",
		"pnpm i ./tools":                                 "tools/package.json",
		"yarn add file:./tools":                          "tools/package.json",
		"npm install ./tools":                            "tools/package.json",
		"npm install file:./tools":                       "tools/package.json",
		"npm install -g --loglevel warn":                 "package.json",
		"npm install -g --cache ./cache --loglevel warn": "package.json",
	} {
		writeFileForRepoMapTest(t, ".readyci.yml", "version: 1\nsync: {exclude: ["+path+"]}\nchecks:\n  test:\n    command: "+command+"\n")
		runGitForCLITest(t, "add", ".")
		report, err := buildSetupReport(options)
		if err != nil {
			t.Fatal(err)
		}
		if items := report.Environment.Unresolved; len(items) != 1 || items[0].Source != path {
			t.Errorf("%s: %v", command, items)
		}
	}
}

func TestSetupNpmLocalOperandHooks(t *testing.T) {
	options, _ := newGuidedSetupReviewFixture(t)
	writeFileForRepoMapTest(t, "package.json", `{"scripts":{"postinstall":"npm --prefix unrelated ci"}}`)
	writeFileForRepoMapTest(t, "tools/package.json", `{"scripts":{"prepare":"npm --prefix nested ci"}}`)
	for _, dir := range []string{"unrelated", "tools/nested"} {
		writeFileForRepoMapTest(t, dir+"/package.json", "{}")
		writeFileForRepoMapTest(t, dir+"/package-lock.json", "{}")
	}
	writeFileForRepoMapTest(t, ".readyci.yml", "version: 1\nsync: {exclude: [unrelated/package-lock.json, tools/nested/package-lock.json]}\nchecks:\n  test:\n    command: npm install ./tools\n")
	runGitForCLITest(t, "add", ".")
	report, err := buildSetupReport(options)
	if err != nil {
		t.Fatal(err)
	}
	if items := report.Environment.Unresolved; len(items) != 1 || items[0].Source != "tools/nested/package-lock.json" {
		t.Errorf("local dependency hooks: %v", items)
	}
}

func TestSetupNpmMemberInstallAndTest(t *testing.T) {
	options, _ := newGuidedSetupReviewFixture(t)
	writeFileForRepoMapTest(t, "package.json", `{"workspaces":["web"],"scripts":{"postprepare":"npm --prefix tools ci","test":"npm --prefix wrong ci"}}`)
	writeFileForRepoMapTest(t, "web/package.json", `{"name":"web","scripts":{"test":"npm --prefix nested ci"}}`)
	for _, dir := range []string{"tools", "web/nested", "wrong"} {
		writeFileForRepoMapTest(t, dir+"/package.json", "{}")
		writeFileForRepoMapTest(t, dir+"/package-lock.json", "{}")
	}
	for _, cmd := range []string{"npm cit", "npm it"} {
		writeFileForRepoMapTest(t, ".readyci.yml", "version: 1\nsync: {exclude: [tools/package-lock.json, web/nested/package-lock.json, wrong/package-lock.json]}\nchecks:\n  test:\n    command: cd web && "+cmd+"\n")
		runGitForCLITest(t, "add", ".")
		report, err := buildSetupReport(options)
		if err != nil {
			t.Fatal(err)
		}
		inputs := map[string]bool{}
		for _, item := range report.Environment.Unresolved {
			inputs[item.Source] = true
		}
		if len(inputs) != 2 || !inputs["web/nested/package-lock.json"] || !inputs["tools/package-lock.json"] {
			t.Errorf("%s: %v", cmd, inputs)
		}
	}
}

func TestSetupNpmDependencyTestScope(t *testing.T) {
	options, _ := newGuidedSetupReviewFixture(t)
	writeFileForRepoMapTest(t, "package.json", `{"dependencies":{"tools":"file:./tools"},"scripts":{"test":"npm --prefix active ci"}}`)
	writeFileForRepoMapTest(t, "tools/package.json", `{"scripts":{"test":"npm --prefix unused ci"}}`)
	for _, dir := range []string{"active", "tools/unused"} {
		writeFileForRepoMapTest(t, dir+"/package.json", "{}")
		writeFileForRepoMapTest(t, dir+"/package-lock.json", "{}")
	}
	for command, want := range map[string]string{
		"npm ci":                   "tools/package.json",
		"npm ci --ignore-scripts":  "tools/package.json",
		"npm install-test ./tools": "active/package-lock.json",
		"npm it ./tools":           "active/package-lock.json",
	} {
		writeFileForRepoMapTest(t, ".readyci.yml", "version: 1\nsync: {exclude: ["+want+", tools/unused/package-lock.json]}\nchecks:\n  test:\n    command: "+command+"\n")
		runGitForCLITest(t, "add", ".")
		report, err := buildSetupReport(options)
		if err != nil {
			t.Fatal(err)
		}
		if items := report.Environment.Unresolved; len(items) != 1 || items[0].Source != want {
			t.Errorf("%s: %v", command, items)
		}
	}
}

func TestSetupShellInputInstallation(t *testing.T) {
	options, _ := newGuidedSetupReviewFixture(t)
	writeFileForRepoMapTest(t, "package.json", "{}")
	writeFileForRepoMapTest(t, "pnpm-lock.yaml", "{}")
	for _, script := range []string{"bash <<'EOF'\npnpm install --frozen-lockfile\nEOF", "bash <<< 'pnpm install --frozen-lockfile'"} {
		writeFileForRepoMapTest(t, ".readyci.yml", "version: 1\nsync: {exclude: [pnpm-lock.yaml]}\nchecks:\n  test:\n    prepare: |\n      "+strings.ReplaceAll(script, "\n", "\n      ")+"\n    command: echo ok\n")
		runGitForCLITest(t, "add", ".")
		report, err := buildSetupReport(options)
		if err != nil {
			t.Fatal(err)
		}
		if items := report.Environment.Unresolved; len(items) != 1 || items[0].Source != "pnpm-lock.yaml" {
			t.Errorf("%s: %v", script, items)
		}
	}
}

func TestSetupPnpmLinkedPackage(t *testing.T) {
	for _, layout := range []string{"standalone", "member", "ignore"} {
		t.Run(layout, func(t *testing.T) {
			options, _ := newGuidedSetupReviewFixture(t)
			path, command := "package.json", "pnpm install --frozen-lockfile"
			if layout == "member" {
				path = "web/package.json"
				writeFileForRepoMapTest(t, "pnpm-workspace.yaml", "packages: [web]\n")
			} else if layout == "ignore" {
				command += " --ignore-workspace"
			}
			target := filepath.Join(filepath.Dir(path), "tools/package.json")
			writeFileForRepoMapTest(t, path, `{"dependencies":{"tools":"file:./tools"}}`)
			writeFileForRepoMapTest(t, target, "{}")
			writeFileForRepoMapTest(t, ".readyci.yml", "version: 1\nsync: {exclude: ["+target+"]}\nchecks:\n  test:\n    command: "+command+"\n")
			runGitForCLITest(t, "add", ".")
			report, err := buildSetupReport(options)
			if err != nil {
				t.Fatal(err)
			}
			if items := report.Environment.Unresolved; len(items) != 1 || items[0].Source != target {
				t.Errorf("%s: %v", command, items)
			}
		})
	}
}

func TestSetupYarnFileDependency(t *testing.T) {
	options, _ := newGuidedSetupReviewFixture(t)
	writeFileForRepoMapTest(t, "package.json", `{"workspaces":["web"],"dependencies":{"lib":"file:./vendor/lib"}}`)
	writeFileForRepoMapTest(t, "web/package.json", `{"name":"web","scripts":{"test":"echo ok"},"devDependencies":{"tools":"file:./tools"}}`)
	for _, dir := range []string{"vendor/lib", "web/tools"} {
		writeFileForRepoMapTest(t, dir+"/package.json", "{}")
	}
	writeFileForRepoMapTest(t, "yarn.lock", "")
	for _, command := range []string{"yarn install && yarn test", "yarn workspace web test"} {
		writeFileForRepoMapTest(t, ".readyci.yml", "version: 1\nsync: {exclude: [vendor/lib/package.json, web/tools/package.json]}\nchecks:\n  test:\n    command: "+command+"\n")
		runGitForCLITest(t, "add", ".")
		report, err := buildSetupReport(options)
		if err != nil {
			t.Fatal(err)
		}
		inputs := map[string]bool{}
		for _, item := range report.Environment.Unresolved {
			inputs[item.Source] = true
		}
		if command == "yarn workspace web test" {
			if len(inputs) > 0 {
				t.Errorf("%s: %v", command, inputs)
			}
		} else if len(inputs) != 2 || !inputs["vendor/lib/package.json"] || !inputs["web/tools/package.json"] {
			t.Errorf("%s: %v", command, inputs)
		}
	}
}

func TestSetupShellHeredocEscapes(t *testing.T) {
	options, _ := newGuidedSetupReviewFixture(t)
	writeFileForRepoMapTest(t, "my app/package.json", `{"packageManager":"pnpm@11.3.0"}`)
	writeFileForRepoMapTest(t, "my app/pnpm-lock.yaml", "")
	for _, delimiter := range []string{"'SCRIPT'", `"SCRIPT"`, `\SCRIPT`, "SCRIPT"} {
		cmd := "bash <<" + delimiter + "\npnpm -C my\\ app install --frozen-lockfile\nSCRIPT"
		got, _ := setupDeclaredRuntimeRequirements(".", []string{cmd})
		if got["pnpm"] != "11.3.0" {
			t.Errorf("%s: %v", delimiter, got)
		}
		writeFileForRepoMapTest(t, ".readyci.yml", "version: 1\nsync: {exclude: [my app/pnpm-lock.yaml]}\nchecks:\n  test:\n    command: |\n      "+strings.ReplaceAll(cmd, "\n", "\n      ")+"\n    runtime_requirements: {pnpm: '11.3.0'}\n")
		runGitForCLITest(t, "add", ".")
		report, err := buildSetupReport(options)
		if err != nil {
			t.Fatal(err)
		}
		if items := report.Environment.Unresolved; len(items) != 1 || items[0].Source != "my app/pnpm-lock.yaml" {
			t.Errorf("%s: %v", delimiter, items)
		}
	}
}

func TestSetupTransitiveInstallOperand(t *testing.T) {
	options, _ := newGuidedSetupReviewFixture(t)
	writeFileForRepoMapTest(t, "package.json", "{}")
	writeFileForRepoMapTest(t, "tools/package.json", `{"dependencies":{"lib":"file:../lib"},"devDependencies":{"dev":"file:../dev"}}`)
	writeFileForRepoMapTest(t, "lib/package.json", `{"dependencies":{"tools":"file:../tools"}}`)
	writeFileForRepoMapTest(t, "dev/package.json", "{}")
	for _, command := range []string{"pnpm add file:./tools && pnpm test", "npm install ./tools", "yarn add file:./tools", "npm install -g ./tools"} {
		writeFileForRepoMapTest(t, ".readyci.yml", "version: 1\nsync: {exclude: [lib/package.json, dev/package.json]}\nchecks:\n  test:\n    command: "+command+"\n")
		runGitForCLITest(t, "add", ".")
		report, err := buildSetupReport(options)
		if err != nil {
			t.Fatal(err)
		}
		if items := report.Environment.Unresolved; len(items) != 1 || items[0].Source != "lib/package.json" {
			t.Errorf("%s: %v", command, items)
		}
	}
}

func TestSetupNpmExplicitLinkedDependencies(t *testing.T) {
	options, _ := newGuidedSetupReviewFixture(t)
	writeFileForRepoMapTest(t, "package.json", `{"scripts":{"postinstall":"npm --prefix unrelated ci"},"dependencies":{"lib":"file:./lib"}}`)
	writeFileForRepoMapTest(t, "tools/package.json", `{}`)
	writeFileForRepoMapTest(t, "lib/package.json", `{"scripts":{"prepare":"npm --prefix nested ci"}}`)
	for _, dir := range []string{"lib/nested", "unrelated"} {
		writeFileForRepoMapTest(t, dir+"/package-lock.json", "{}")
		writeFileForRepoMapTest(t, dir+"/package.json", "{}")
	}
	writeFileForRepoMapTest(t, ".readyci.yml", "version: 1\nsync: {exclude: [lib/nested/package-lock.json, unrelated/package-lock.json]}\nchecks:\n  test:\n    command: npm install ./tools\n")
	runGitForCLITest(t, "add", ".")
	report, err := buildSetupReport(options)
	if err != nil {
		t.Fatal(err)
	}
	if items := report.Environment.Unresolved; len(items) != 1 || items[0].Source != "lib/nested/package-lock.json" {
		t.Errorf("%v", items)
	}
}

func TestSetupNpmLocalPeers(t *testing.T) {
	options, _ := newGuidedSetupReviewFixture(t)
	writeFileForRepoMapTest(t, "package.json", `{"peerDependencies":{"lib":"file:./lib","extra":"file:./extra"},"peerDependenciesMeta":{"extra":{"optional":true}}}`)
	writeFileForRepoMapTest(t, "lib/package.json", `{}`)
	writeFileForRepoMapTest(t, "extra/package.json", `{}`)
	for _, cmd := range []string{"npm install", "npm install --legacy-peer-deps"} {
		writeFileForRepoMapTest(t, ".readyci.yml", "version: 1\nsync: {exclude: [lib/package.json, extra/package.json]}\nchecks:\n  test:\n    command: "+cmd+"\n")
		runGitForCLITest(t, "add", ".")
		report, err := buildSetupReport(options)
		if err != nil {
			t.Fatal(err)
		}
		items := report.Environment.Unresolved
		if cmd == "npm install" {
			if len(items) != 1 || items[0].Source != "lib/package.json" {
				t.Errorf("%s: %v", cmd, items)
			}
		} else if len(items) > 0 {
			t.Errorf("%s: %v", cmd, items)
		}
	}
}

func TestSetupNpmLauncherCallProject(t *testing.T) {
	options, _ := newGuidedSetupReviewFixture(t)
	writeFileForRepoMapTest(t, "package.json", `{"devEngines":{"packageManager":{"name":"npm","version":"10.1.1"}}}`)
	writeFileForRepoMapTest(t, ".npmrc", "audit=false\n")
	for _, command := range []string{"npm exec -c 'node --test'", "npx --call='node --test'", "npx -p typescript -c 'node --test'"} {
		writeFileForRepoMapTest(t, ".readyci.yml", "version: 1\nsync: {exclude: [.npmrc]}\nchecks:\n  test:\n    command: "+command+"\n")
		runGitForCLITest(t, "add", ".")
		got, notes := setupDeclaredRuntimeRequirements(".", []string{command})
		if got["npm"] != "10.1.1" || len(notes) > 0 {
			t.Errorf("%s: %v %v", command, got, notes)
		}
		report, err := buildSetupReport(options)
		if err != nil {
			t.Fatal(err)
		}
		items := report.Environment.Unresolved
		if len(items) != 2 || items[0].Source != ".npmrc" && items[1].Source != ".npmrc" {
			t.Errorf("%s: %v", command, items)
		}
	}
}

func TestSetupPnpmPatchInputs(t *testing.T) {
	options, _ := newGuidedSetupReviewFixture(t)
	writeFileForRepoMapTest(t, "app/package.json", `{"dependencies":{"pkg":"1.2.3"}}`)
	writeFileForRepoMapTest(t, "app/pnpm-workspace.yaml", "patchedDependencies:\n  pkg@1.2.3: patches/pkg.patch\n")
	writeFileForRepoMapTest(t, "app/patches/pkg.patch", "patch")
	for _, command := range []string{"pnpm install --frozen-lockfile", "pnpm test"} {
		writeFileForRepoMapTest(t, ".readyci.yml", "version: 1\nsync: {exclude: [app/patches/pkg.patch]}\nchecks:\n  test:\n    command: cd app && "+command+"\n")
		runGitForCLITest(t, "add", ".")
		report, err := buildSetupReport(options)
		if err != nil {
			t.Fatal(err)
		}
		items := report.Environment.Unresolved
		// pnpm 11 checks patches during the automatic install before
		// looking up the script, including when test is missing.
		if len(items) != 1 || items[0].Source != "app/patches/pkg.patch" {
			t.Errorf("%s: %v", command, items)
		}
	}
}

func TestSetupManagerInstallHooks(t *testing.T) {
	root := t.TempDir()
	writeFileForRepoMapTest(t, filepath.Join(root, "package.json"), `{"workspaces":["web"],"scripts":{"pnpm:devPreinstall":"cd unrelated && node build.js"}}`)
	writeFileForRepoMapTest(t, filepath.Join(root, "web/package.json"), `{"name":"web","scripts":{"test":"node --test"}}`)
	writeFileForRepoMapTest(t, filepath.Join(root, "unrelated/.node-version"), "18\n")
	for command, want := range map[string]string{"cd web && npm ci && npm test": "installed", "npm install": "installed", "yarn install": "installed", "pnpm install": "18"} {
		got, notes := setupDeclaredRuntimeRequirements(root, []string{command})
		if got["node"] != want || len(notes) > 0 {
			t.Errorf("%s: %v %v", command, got, notes)
		}
	}
}

func TestSetupPnpmManifestPatchPriority(t *testing.T) {
	options, _ := newGuidedSetupReviewFixture(t)
	writeFileForRepoMapTest(t, "package.json", `{"pnpm":{"patchedDependencies":{"pkg@1.2.3":"from-manifest.patch"}}}`)
	writeFileForRepoMapTest(t, "pnpm-workspace.yaml", "patchedDependencies:\n  pkg@1.2.3: from-workspace.patch\n")
	for _, path := range []string{"from-manifest.patch", "from-workspace.patch"} {
		writeFileForRepoMapTest(t, path, "patch")
	}
	for version, want := range map[string]string{"10.33.4": "from-manifest.patch", "11.3.0": "from-workspace.patch"} {
		writeFileForRepoMapTest(t, ".readyci.yml", "version: 1\nsync: {exclude: ['*.patch']}\nchecks:\n  test:\n    runtime_requirements: {pnpm: '"+version+"'}\n    command: pnpm install --frozen-lockfile\n")
		runGitForCLITest(t, "add", ".")
		report, err := buildSetupReport(options)
		if err != nil {
			t.Fatal(err)
		}
		items := report.Environment.Unresolved
		if len(items) != 1 || items[0].Source != want {
			t.Errorf("%s: %v", version, items)
		}
	}
}

func TestSetupYarnDependencyInstallHooks(t *testing.T) {
	options, _ := newGuidedSetupReviewFixture(t)
	writeFileForRepoMapTest(t, "package.json", `{"dependencies":{"tools":"file:./tools"}}`)
	writeFileForRepoMapTest(t, "tools/package.json", `{"scripts":{"postinstall":"npm --prefix nested ci","test":"npm --prefix unrelated ci"}}`)
	for _, dir := range []string{"tools/nested", "tools/unrelated"} {
		writeFileForRepoMapTest(t, dir+"/package.json", "{}")
		writeFileForRepoMapTest(t, dir+"/package-lock.json", "{}")
	}
	writeFileForRepoMapTest(t, ".readyci.yml", "version: 1\nsync: {exclude: [tools/nested/package-lock.json, tools/unrelated/package-lock.json]}\nchecks:\n  test:\n    runtime_requirements: {yarn: '1.22.22'}\n    command: yarn install\n")
	runGitForCLITest(t, "add", ".")
	report, err := buildSetupReport(options)
	if err != nil {
		t.Fatal(err)
	}
	if items := report.Environment.Unresolved; len(items) != 1 || items[0].Source != "tools/nested/package-lock.json" {
		t.Errorf("%v", items)
	}
}

func TestSetupLocalInstallArchive(t *testing.T) {
	options, _ := newGuidedSetupReviewFixture(t)
	for _, archive := range []string{"local.tgz", "local.tar", "local.TAr.Gz", "local.TGZ"} {
		writeFileForRepoMapTest(t, archive, "test")
		for _, cmd := range []string{"npm ci", "npm install " + archive, "npm install ./" + archive} {
			manifest := `{"dependencies":{"other":"https://example.com/remote.tgz"}}`
			if cmd == "npm ci" {
				manifest = `{"dependencies":{"local":"` + archive + `","other":"https://example.com/remote.tgz"}}`
			}
			writeFileForRepoMapTest(t, "package.json", manifest)
			writeFileForRepoMapTest(t, ".readyci.yml", "version: 1\nsync: {exclude: ["+archive+"]}\nchecks:\n  test:\n    command: "+cmd+"\n")
			runGitForCLITest(t, "add", ".")
			report, err := buildSetupReport(options)
			if err != nil {
				t.Fatal(err)
			}
			if items := report.Environment.Unresolved; len(items) != 1 || items[0].Source != archive {
				t.Errorf("%s %s: %v", cmd, archive, items)
			}
		}
	}
}

func TestSetupNpmPatternNegation(t *testing.T) {
	options, _ := newGuidedSetupReviewFixture(t)
	writeFileForRepoMapTest(t, "package.json", `{"workspaces":["!!packages/*","!!!packages/skip"]}`)
	for _, dir := range []string{"app", "skip"} {
		writeFileForRepoMapTest(t, "packages/"+dir+"/package.json", `{"name":"`+dir+`"}`)
	}
	writeFileForRepoMapTest(t, ".readyci.yml", "version: 1\nsync: {exclude: ['packages/**']}\nchecks:\n  test:\n    command: npm install\n")
	runGitForCLITest(t, "add", ".")
	report, err := buildSetupReport(options)
	if err != nil {
		t.Fatal(err)
	}
	if items := report.Environment.Unresolved; len(items) != 1 || items[0].Source != "packages/app/package.json" {
		t.Errorf("%v", items)
	}
}

func TestSetupPnpmMajorConfigSources(t *testing.T) {
	options, _ := newGuidedSetupReviewFixture(t)
	writeFileForRepoMapTest(t, "package.json", "{}")
	writeFileForRepoMapTest(t, ".npmrc", "ignore-pnpmfile=true\nshared-workspace-lockfile=false\n")
	for _, path := range []string{".pnpmfile.mjs", ".pnpmfile.cjs"} {
		writeFileForRepoMapTest(t, path, "")
	}
	for _, version := range []string{"10.33.2", "11.3.0", "installed"} {
		writeFileForRepoMapTest(t, ".readyci.yml", "version: 1\nsync: {exclude: [.pnpmfile.mjs, .pnpmfile.cjs]}\nchecks:\n  test:\n    command: pnpm install\n    runtime_requirements: {pnpm: '"+version+"'}\n")
		runGitForCLITest(t, "add", ".")
		report, err := buildSetupReport(options)
		if err != nil {
			t.Fatal(err)
		}
		items := report.Environment.Unresolved
		found := map[string]bool{}
		for _, item := range items {
			found[item.Source] = true
		}
		if found[".pnpmfile.mjs"] != (version != "10.33.2") || found[".pnpmfile.cjs"] || found["selected command"] != (version != "11.3.0") {
			t.Errorf("%s: %v", version, items)
		}
	}
}

func TestSetupPnpmAdvisoryHookSources(t *testing.T) {
	for _, manifest := range []string{
		`{"devEngines":{"packageManager":{"name":"pnpm","version":"10.33.2","onFail":"ignore"}}}`,
		`{"packageManager":"pnpm@10.33.4"}`,
	} {
		t.Run(manifest, func(t *testing.T) {
			options, _ := newGuidedSetupReviewFixture(t)
			writeFileForRepoMapTest(t, "package.json", manifest)
			writeFileForRepoMapTest(t, "pnpm-workspace.yaml", "pmOnFail: ignore\n")
			writeFileForRepoMapTest(t, ".pnpmfile.mjs", "")
			writeFileForRepoMapTest(t, ".readyci.yml", "version: 1\nsync: {exclude: [.pnpmfile.mjs]}\nchecks:\n  test:\n    command: pnpm install\n    runtime_requirements: {pnpm: installed}\n")
			runGitForCLITest(t, "add", ".")
			report, err := buildSetupReport(options)
			if err != nil {
				t.Fatal(err)
			}
			for _, item := range report.Environment.Unresolved {
				if item.Source == ".pnpmfile.mjs" {
					return
				}
			}
			t.Errorf("missed hook for installed pnpm: %v", report.Environment.Unresolved)

		})
	}
}

func TestSetupYarnLauncherSource(t *testing.T) {
	options, _ := newGuidedSetupReviewFixture(t)
	writeFileForRepoMapTest(t, "web/package.json", "{}")
	writeFileForRepoMapTest(t, "web/.yarnrc", `yarn-path "./.yarn/releases/classic.js"`)
	writeFileForRepoMapTest(t, "web/.yarnrc.yml", "yarnPath: .yarn/releases/modern.cjs\n")
	for version, launcher := range map[string]string{"1.22.22": "classic.js", "4.9.2": "modern.cjs"} {
		path := "web/.yarn/releases/" + launcher
		writeFileForRepoMapTest(t, path, "")
		writeFileForRepoMapTest(t, ".readyci.yml", "version: 1\nsync: {exclude: [web/.yarn/releases/**]}\nchecks:\n  test:\n    command: cd web && yarn test\n    runtime_requirements: {yarn: '"+version+"'}\n")
		runGitForCLITest(t, "add", ".")
		report, err := buildSetupReport(options)
		if err != nil {
			t.Fatal(err)
		}
		if items := report.Environment.Unresolved; len(items) != 1 || items[0].Source != path {
			t.Errorf("%s: %v", version, items)
		}
	}
}

func TestSetupNpmCIProjectSelection(t *testing.T) {
	root := t.TempDir()
	writeFileForRepoMapTest(t, filepath.Join(root, "package.json"), `{"packageManager":"npm@10.1.1"}`)
	writeFileForRepoMapTest(t, filepath.Join(root, ".nvmrc"), "22.23.5\n")
	for _, command := range []string{"npm ci --strict-peer-deps", "npm --strict-peer-deps ci", "npm ci --install-strategy nested", "npm install --strict-peer-deps"} {
		got, items := setupDeclaredRuntimeRequirements(root, []string{command})
		if got["node"] != "22.23.5" || got["npm"] != "10.1.1" || len(items) > 0 {
			t.Errorf("%s: %v %v", command, got, items)
		}
	}
}

func TestSetupYarnPatchInputs(t *testing.T) {
	options, _ := newGuidedSetupReviewFixture(t)
	writeFileForRepoMapTest(t, "web/package.json", `{"dependencies":{"foo":"patch:foo@npm%3A1.0.0#./.yarn/patches/foo.patch"},"resolutions":{"bar":"patch:bar@npm%3A1.0.0#./.yarn/patches/bar.patch"}}`)
	for _, name := range []string{"foo", "bar"} {
		writeFileForRepoMapTest(t, "web/.yarn/patches/"+name+".patch", "patch")
	}
	writeFileForRepoMapTest(t, ".readyci.yml", "version: 1\nsync: {exclude: [web/.yarn/patches/**]}\nchecks:\n  test:\n    command: cd web && yarn install\n    runtime_requirements: {yarn: '4.9.2'}\n")
	runGitForCLITest(t, "add", ".")
	report, err := buildSetupReport(options)
	if err != nil {
		t.Fatal(err)
	}
	inputs := map[string]bool{}
	for _, item := range report.Environment.Unresolved {
		inputs[item.Source] = true
	}
	if len(inputs) != 2 || !inputs["web/.yarn/patches/foo.patch"] || !inputs["web/.yarn/patches/bar.patch"] {
		t.Errorf("%v", inputs)
	}
}

func TestSetupOpaqueInstallerPreparation(t *testing.T) {
	root := t.TempDir()
	writeFileForRepoMapTest(t, filepath.Join(root, "tools/install.sh"), "echo ok")
	var plan checkRunPlan
	plan.Name = "dependencies"
	plan.Options.PrepareCommands = []string{"cd tools", "./install.sh"}
	plan.Options.Command = "echo done"
	_, _, items := setupPlanReview(root, config.ProjectConfig{}, plan, nil, false)
	if len(items) != 1 || items[0].Check != "dependencies" || items[0].Kind != "opaque_entrypoint" || !strings.Contains(items[0].Note(), "tools/install.sh") {
		t.Errorf("%v", items)
	}
}

func TestSetupPackageExecutorInputs(t *testing.T) {
	options, _ := newGuidedSetupReviewFixture(t)
	for _, manifest := range []string{"package.json", "web/package.json", "web/package-lock.json"} {
		writeFileForRepoMapTest(t, manifest, "{}")
	}
	for _, cmd := range []string{"timeout 60 npm --prefix web ci", "timeout -k 2 -s TERM 60 sh -c 'npm --prefix web ci'", "pnpm exec sh -c 'npm --prefix web ci'", "npm exec -- bash -c 'npm --prefix web ci'", "pnpm exec npm --prefix web ci"} {
		writeFileForRepoMapTest(t, ".readyci.yml", "version: 1\nsync: {exclude: [web/package-lock.json]}\nchecks:\n  test:\n    command: "+cmd+"\n")
		runGitForCLITest(t, "add", ".")
		report, err := buildSetupReport(options)
		if err != nil {
			t.Fatal(err)
		}
		if items := report.Environment.Unresolved; len(items) != 1 || items[0].Source != "web/package-lock.json" {
			t.Errorf("%s: %v", cmd, items)
		}
	}
}

func TestSetupGuidedInstallerContainer(t *testing.T) {
	var installer checkRunPlan
	installer.Name = "dependencies"
	installer.Options.Command = "echo install"
	installer.Options.Container = "node:22"
	installer.Options.Docker = true
	installer.Services = []string{"postgres"}
	var out strings.Builder
	printGuidedCheck(&out, checkDryRunReport{Check: "test", Docker: false, Warnings: dependencyWarmNotes([]affectedCheckPlan{{Plan: installer}}, false)})
	for _, want := range []string{"dependencies", `container="node:22"`, "docker=true", "services=postgres"} {
		if !strings.Contains(out.String(), want) {
			t.Errorf("missing %s", want)
		}
	}
}

func TestSetupHiddenWorkspaceInstallHooks(t *testing.T) {
	root := t.TempDir()
	writeFileForRepoMapTest(t, filepath.Join(root, "packages/.fixture/package.json"), `{"name":"fixture","scripts":{"postinstall":"node build.js"},"engines":{"node":"20.0.0"}}`)
	for pattern, want := range map[string]string{"packages/*": "installed", "packages/**": "installed", "packages/.fixture": "20.0.0", "packages/.*": "20.0.0", "packages/[.]fixture": "20.0.0", "packages/[!a]*": "20.0.0", "packages/[a.]*": "20.0.0", "packages/[!.]*": "installed"} {
		writeFileForRepoMapTest(t, filepath.Join(root, "package.json"), `{"workspaces":["`+pattern+`"]}`)
		writeFileForRepoMapTest(t, filepath.Join(root, "pnpm-workspace.yaml"), "packages: ['"+pattern+"']\n")
		for _, cmd := range []string{"npm ci", "pnpm install", "yarn install"} {
			got, items := setupDeclaredRuntimeRequirements(root, []string{cmd})
			expected := want
			if cmd == "npm ci" && (pattern == "packages/[!a]*" || pattern == "packages/[a.]*") {
				expected = "installed"
			}
			if got["node"] != expected || len(items) != 0 {
				t.Errorf("%s %s: %v %v", cmd, pattern, got, items)
			}
		}
	}
}

func TestSetupPnpmFileDependencyHooks(t *testing.T) {
	options, _ := newGuidedSetupReviewFixture(t)
	writeFileForRepoMapTest(t, "package.json", `{"dependencies":{"tools":"file:./tools"}}`)
	writeFileForRepoMapTest(t, "pnpm-workspace.yaml", "onlyBuiltDependencies: [tools]\n")
	writeFileForRepoMapTest(t, "tools/package.json", `{"name":"tools","scripts":{"postinstall":"npm --prefix nested ci"}}`)
	writeFileForRepoMapTest(t, "tools/nested/package.json", "{}")
	writeFileForRepoMapTest(t, "tools/nested/package-lock.json", "{}")
	for _, cmd := range []string{"pnpm install", "pnpm install --ignore-workspace", "pnpm install --ignore-scripts"} {
		writeFileForRepoMapTest(t, ".readyci.yml", "version: 1\nsync: {exclude: [tools/nested/package-lock.json]}\nchecks:\n  test:\n    command: "+cmd+"\n    runtime_requirements: {pnpm: '10.33.2'}\n")
		runGitForCLITest(t, "add", ".")
		report, err := buildSetupReport(options)
		if err != nil {
			t.Fatal(err)
		}
		items := report.Environment.Unresolved
		if !strings.Contains(cmd, "--ignore-scripts") {
			if len(items) != 1 || items[0].Source != "tools/nested/package-lock.json" {
				t.Errorf("%s: %v", cmd, items)
			}
		} else if len(items) != 0 {
			t.Errorf("%s: %v", cmd, items)
		}
	}
}

func TestSetupPnpmManifestBoundary(t *testing.T) {
	root := t.TempDir()
	writeFileForRepoMapTest(t, filepath.Join(root, "package.json"), `{"devEngines":{"packageManager":{"name":"pnpm","version":"10.33.4"}},"workspaces":["web/**"]}`)
	writeFileForRepoMapTest(t, filepath.Join(root, "web/pnpm-workspace.yaml"), "packages: [app]\n")
	writeFileForRepoMapTest(t, filepath.Join(root, "web/app/package.json"), "{}")
	for _, command := range []string{"cd web && pnpm install", "cd web/app && pnpm test"} {
		got, items := setupDeclaredRuntimeRequirements(root, []string{command})
		if got["pnpm"] != "installed" || len(items) != 0 {
			t.Errorf("%s: %v %v", command, got, items)
		}
	}
}

func TestSetupCorepackVersionDisclosure(t *testing.T) {
	root := t.TempDir()
	writeFileForRepoMapTest(t, filepath.Join(root, "package.json"), "{}")
	_, items := setupDeclaredRuntimeRequirements(root, []string{"corepack pnpm@11.3.0 install --frozen-lockfile"})
	if !strings.Contains(strings.Join(items, " "), "corepack pnpm@11.3.0") {
		t.Errorf("missing selector: %v", items)
	}
}

func TestSetupYarnPluginSource(t *testing.T) {
	options, _ := newGuidedSetupReviewFixture(t)
	writeFileForRepoMapTest(t, "web/package.json", "{}")
	writeFileForRepoMapTest(t, "web/.yarnrc.yml", "plugins:\n  - path: .yarn/plugins/plugin.cjs\n    spec: plugin\n")
	writeFileForRepoMapTest(t, "web/.yarn/plugins/plugin.cjs", "")
	writeFileForRepoMapTest(t, ".readyci.yml", "version: 1\nsync: {exclude: [web/.yarn/plugins/**]}\nchecks:\n  test:\n    command: cd web && yarn test\n    runtime_requirements: {yarn: '4.9.2'}\n")
	runGitForCLITest(t, "add", ".")
	report, err := buildSetupReport(options)
	if err != nil {
		t.Fatal(err)
	}
	if items := report.Environment.Unresolved; len(items) != 1 || items[0].Source != "web/.yarn/plugins/plugin.cjs" {
		t.Errorf("%v", items)
	}
}

func TestSetupForcePreviewSavedInvalidConfig(t *testing.T) {
	options, _ := newGuidedSetupReviewFixture(t)
	options.Force = true
	for _, data := range []string{"version: [", "version: 1\nchecks:\n  test: {}\n"} {
		writeFileForRepoMapTest(t, ".readyci.yml", data)
		report, err := buildSetupReport(options)
		if err != nil {
			t.Fatal(err)
		}
		if report.ConfigStatus != "invalid" || report.ConfigPath == "" || report.ProposedConfig == "" || report.plan == nil {
			t.Errorf("saved %q status %s proposal %t", data, report.ConfigStatus, report.ProposedConfig != "")
		}
		got, err := os.ReadFile(".readyci.yml")
		if err != nil || string(got) != data {
			t.Fatal("preview modified saved config")
		}
		if err := setupCheckCommand(options, report, true, func(checkDryRunReport) {}); err != nil {
			t.Errorf("proposed check dry run: %v", err)
		}
	}
}

func TestSetupYarnImplicitHooks(t *testing.T) {
	root := t.TempDir()
	writeFileForRepoMapTest(t, filepath.Join(root, "web/package.json"), `{"name":"web","scripts":{"test":"node --test","pretest":"cd nested && node prepare.js"}}`)
	writeFileForRepoMapTest(t, filepath.Join(root, "web/nested/.node-version"), "18\n")
	for version, want := range map[string]string{"4.9.2": "installed", "1.22.22": "18"} {
		writeFileForRepoMapTest(t, filepath.Join(root, "package.json"), `{"private":true,"workspaces":["web"],"packageManager":"yarn@`+version+`"}`)
		for _, cmd := range []string{"yarn workspace web run test", "cd web && yarn test", "cd web && yarn --ignore-scripts test"} {
			got, notes := setupDeclaredRuntimeRequirements(root, []string{cmd})
			if got["node"] != want || len(notes) > 0 {
				t.Errorf("%s %s: %v %v", version, cmd, got, notes)
			}
		}
	}
}

func TestSetupPnpmOverrideInputs(t *testing.T) {
	options, _ := newGuidedSetupReviewFixture(t)
	writeFileForRepoMapTest(t, "web/package.json", `{"dependencies":{"dep":"1.0.0"}}`)
	writeFileForRepoMapTest(t, "web/pnpm-workspace.yaml", "overrides:\n  dep: file:./vendor/dep\nignorePnpmfile: true\n")
	writeFileForRepoMapTest(t, "web/vendor/dep/package.json", `{"name":"dep","dependencies":{"other":"file:../other"}}`)
	writeFileForRepoMapTest(t, "web/vendor/other/package.json", "{}")
	writeFileForRepoMapTest(t, "web/.pnpmfile.mjs", "")
	for _, flag := range []string{"", " --ignore-pnpmfile=false", " --ignore-pnpmfile=true"} {
		writeFileForRepoMapTest(t, ".readyci.yml", "version: 1\nsync: {exclude: [web/vendor/**, web/.pnpmfile.mjs]}\nchecks:\n  test:\n    command: cd web && pnpm install"+flag+"\n    runtime_requirements: {pnpm: '11.20.0'}\n")
		runGitForCLITest(t, "add", ".")
		report, err := buildSetupReport(options)
		if err != nil {
			t.Fatal(err)
		}
		inputs := map[string]bool{}
		for _, item := range report.Environment.Unresolved {
			inputs[item.Source] = true
		}
		if !inputs["web/vendor/dep/package.json"] || !inputs["web/vendor/other/package.json"] || inputs["web/.pnpmfile.mjs"] != strings.HasSuffix(flag, "false") {
			t.Errorf("%s: %v", flag, inputs)
		}
	}
}

func TestSetupNpmTargetPeers(t *testing.T) {
	options, _ := newGuidedSetupReviewFixture(t)
	writeFileForRepoMapTest(t, "package.json", "{}")
	writeFileForRepoMapTest(t, "tools/package.json", `{"peerDependencies":{"lib":"file:../lib"}}`)
	writeFileForRepoMapTest(t, "lib/package.json", "{}")
	for _, flag := range []string{"", " --legacy-peer-deps"} {
		writeFileForRepoMapTest(t, ".readyci.yml", "version: 1\nsync: {exclude: [lib/package.json]}\nchecks:\n  test:\n    command: npm install ./tools"+flag+"\n")
		runGitForCLITest(t, "add", ".")
		report, err := buildSetupReport(options)
		if err != nil {
			t.Fatal(err)
		}
		items := report.Environment.Unresolved
		if flag == "" {
			if len(items) != 1 || items[0].Source != "lib/package.json" {
				t.Errorf("%s: %v", flag, items)
			}
		} else if len(items) != 0 {
			t.Errorf("%s: %v", flag, items)
		}
	}
}

func TestSetupYarnEnvironmentInputs(t *testing.T) {
	options, _ := newGuidedSetupReviewFixture(t)
	writeFileForRepoMapTest(t, "web/package.json", "{}")
	writeFileForRepoMapTest(t, "web/.yarnrc.yml", "injectEnvironmentFiles: ['./config/test.settings', './config/optional.settings?']\n")
	writeFileForRepoMapTest(t, "web/config/test.settings", "TEST_VALUE=not-for-preview\n")
	writeFileForRepoMapTest(t, ".readyci.yml", "version: 1\nsync: {exclude: [web/config/**]}\nchecks:\n  test:\n    command: cd web && yarn test\n    runtime_requirements: {yarn: '4.9.2'}\n")
	runGitForCLITest(t, "add", ".")
	report, err := buildSetupReport(options)
	if err != nil {
		t.Fatal(err)
	}
	if items := report.Environment.Unresolved; len(items) != 1 || items[0].Source != "web/config/test.settings" || strings.Contains(items[0].Note(), "not-for-preview") {
		t.Error("expected only the required settings path")
	}
}

func TestSetupYarnDefaultEnvironment(t *testing.T) {
	options, _ := newGuidedSetupReviewFixture(t)
	writeFileForRepoMapTest(t, "web/package.json", "{}")
	writeFileForRepoMapTest(t, "web/.env.yarn", "")
	for _, test := range []struct {
		version, config string
		want            bool
	}{
		{"4.9.2", "", true}, {"1.22.22", "", false}, {"4.9.2", "injectEnvironmentFiles: []\n", false},
	} {
		if test.config != "" {
			writeFileForRepoMapTest(t, ".yarnrc.yml", test.config)
		}
		writeFileForRepoMapTest(t, ".readyci.yml", "version: 1\nchecks:\n  test:\n    command: cd web && yarn test\n    runtime_requirements: {yarn: '"+test.version+"'}\n")
		runGitForCLITest(t, "add", ".")
		report, err := buildSetupReport(options)
		if err != nil {
			t.Fatal(err)
		}
		items := report.Environment.Unresolved
		if test.want && (len(items) != 1 || items[0].Source != "web/.env.yarn") || !test.want && len(items) > 0 {
			t.Errorf("%v: %v", test, items)
		}
	}
}

func TestSetupMixedManagerWorkspaceBoundary(t *testing.T) {
	root := t.TempDir()
	writeFileForRepoMapTest(t, filepath.Join(root, "package.json"), `{"packageManager":"npm@10.9.2","workspaces":["web"]}`)
	writeFileForRepoMapTest(t, filepath.Join(root, "web/package.json"), `{"scripts":{"test":"node --test"}}`)
	writeFileForRepoMapTest(t, filepath.Join(root, "web/pnpm-workspace.yaml"), "packages: []\n")
	for _, command := range []string{"cd web && npm test", "cd web && pnpm install && npm test", "cd web && npm test && pnpm install"} {
		got, items := setupDeclaredRuntimeRequirements(root, []string{command})
		if got["npm"] != "10.9.2" {
			t.Errorf("%s: %v %v", command, got, items)
		}
	}
}

func TestSetupNpmOverrideInputs(t *testing.T) {
	options, _ := newGuidedSetupReviewFixture(t)
	writeFileForRepoMapTest(t, "package.json", `{"overrides":{"a":{"b":"file:./b.tgz","c":{".":"file:./lib"}}}}`)
	writeFileForRepoMapTest(t, "b.tgz", "test")
	writeFileForRepoMapTest(t, "lib/package.json", "{}")
	writeFileForRepoMapTest(t, ".readyci.yml", "version: 1\nsync: {exclude: [b.tgz, lib/package.json]}\nchecks:\n  test:\n    command: npm ci\n")
	runGitForCLITest(t, "add", ".")
	report, err := buildSetupReport(options)
	if err != nil {
		t.Fatal(err)
	}
	inputs := map[string]bool{}
	for _, item := range report.Environment.Unresolved {
		inputs[item.Source] = true
	}
	if len(inputs) != 2 || !inputs["b.tgz"] || !inputs["lib/package.json"] {
		t.Errorf("%v", inputs)
	}
}

func TestSetupPnpmMembershipOverridesPackageJSON(t *testing.T) {
	root := t.TempDir()
	writeFileForRepoMapTest(t, filepath.Join(root, "package.json"), `{"workspaces":["examples/*"],"devEngines":{"packageManager":{"name":"pnpm","version":"10.33.2"}}}`)
	writeFileForRepoMapTest(t, filepath.Join(root, "pnpm-workspace.yaml"), "packages: ['packages/*']\n")
	for dir, want := range map[string]string{"examples/a": "installed", "packages/a": "10.33.2"} {
		writeFileForRepoMapTest(t, filepath.Join(root, dir, "package.json"), "{}")
		got, notes := setupDeclaredRuntimeRequirements(root, []string{"cd " + dir + " && pnpm install && pnpm test"})
		if got["pnpm"] != want || len(notes) != 0 {
			t.Errorf("%s: %v %v", dir, got, notes)
		}
	}
}

func TestSetupNpmWorkspaceScopeRequiresReview(t *testing.T) {
	root := t.TempDir()
	for _, dir := range []string{"tools", "web/tools"} {
		writeFileForRepoMapTest(t, filepath.Join(root, dir, "package.json"), "{}")
		writeFileForRepoMapTest(t, filepath.Join(root, dir, "package-lock.json"), "{}")
	}
	writeFileForRepoMapTest(t, filepath.Join(root, "package.json"), `{"workspaces":["web"],"scripts":{"test":"ruby suite.rb"}}`)
	writeFileForRepoMapTest(t, filepath.Join(root, "web/package.json"), `{"name":"web","scripts":{"test":"echo no tests"}}`)
	for _, command := range []string{
		"npm test -w web --include-workspace-root",
		"npm test --workspace=web --include-workspace-root=true",
		"npm exec --workspace=web --call='npm --prefix tools ci'",
		"npm exec -w web -- npm --prefix tools ci",
	} {
		if got, notes := setupDeclaredRuntimeRequirements(root, []string{command}); len(notes) == 0 {
			t.Errorf("%s: silently accepted partial workspace scope %v", command, got)
		}
	}
}

func TestSetupPnpmRelativeWorkspaceInput(t *testing.T) {
	options, _ := newGuidedSetupReviewFixture(t)
	writeFileForRepoMapTest(t, "pnpm-workspace.yaml", "packages: ['packages/*']\n")
	writeFileForRepoMapTest(t, "packages/web/package.json", `{"dependencies":{"local":"workspace:../../vendor/local","lib":"workspace:*","alias":"workspace:@scope/lib@*"}}`)
	writeFileForRepoMapTest(t, "vendor/local/package.json", `{"name":"local"}`)
	writeFileForRepoMapTest(t, ".readyci.yml", "version: 1\nsync: {exclude: [vendor/local/package.json]}\nchecks:\n  test:\n    command: pnpm install\n")
	runGitForCLITest(t, "add", ".")
	report, err := buildSetupReport(options)
	if err != nil {
		t.Fatal(err)
	}
	if items := report.Environment.Unresolved; len(items) != 1 || items[0].Source != "vendor/local/package.json" {
		t.Errorf("relative workspace dependency: %v", items)
	}
}

func TestSetupPnpmScriptHookLocation(t *testing.T) {
	root := t.TempDir()
	writeFileForRepoMapTest(t, filepath.Join(root, "package.json"), "{}")
	writeFileForRepoMapTest(t, filepath.Join(root, "web/package.json"), `{"scripts":{"test":"node --test"}}`)
	for _, hook := range []string{".pnpmfile.cjs", "web/.pnpmfile.cjs"} {
		writeFileForRepoMapTest(t, filepath.Join(root, hook), "")
	}
	for _, tc := range []struct{ pattern, shared, version, want string }{
		{"web", "true", "11.29.0", ".pnpmfile.cjs"},
		{"web", "false", "11.29.0", "web/.pnpmfile.cjs"},
		{"other", "true", "11.29.0", "web/.pnpmfile.cjs"},
		{"other", "true", "11.3.0", ".pnpmfile.cjs"},
	} {
		writeFileForRepoMapTest(t, filepath.Join(root, "pnpm-workspace.yaml"), "packages: ['"+tc.pattern+"']\nsharedWorkspaceLockfile: "+tc.shared+"\n")
		var scope setupRuntimeInspection
		warnings := scope.inspect(root, []string{"cd web && pnpm test"}, map[string]string{"pnpm": tc.version})
		var hooks []string
		for _, path := range scope.packageConfigs {
			if strings.HasSuffix(path, ".pnpmfile.cjs") {
				hooks = append(hooks, path)
			}
		}
		if len(warnings) != 0 || len(hooks) != 1 || hooks[0] != tc.want {
			t.Errorf("%v: hooks %v warnings %v", tc, hooks, warnings)
		}
	}
}

func TestSetupTimeoutRuntime(t *testing.T) {
	root := t.TempDir()
	writeFileForRepoMapTest(t, filepath.Join(root, "web/package.json"), `{"engines":{"node":">=22"}}`)
	got, notes := setupDeclaredRuntimeRequirements(root, []string{"timeout 60 npm --prefix web ci"})
	if got["node"] != ">=22" || got["npm"] == "" || len(notes) != 0 {
		t.Errorf("timeout scope %v %v", got, notes)
	}
}

func TestSetupYarnClassicIgnoreScripts(t *testing.T) {
	options, _ := newGuidedSetupReviewFixture(t)
	writeFileForRepoMapTest(t, "package.json", `{"packageManager":"yarn@1.22.22","scripts":{"postinstall":"npm --prefix lib ci","test":"node --test","posttest":"npm --prefix lib ci"}}`)
	writeFileForRepoMapTest(t, "lib/package.json", "{}")
	writeFileForRepoMapTest(t, "lib/package-lock.json", "{}")
	for _, op := range []string{"test", "install"} {
		writeFileForRepoMapTest(t, ".readyci.yml", "version: 1\nsync: {exclude: [lib/package-lock.json]}\nchecks:\n  test:\n    command: yarn --ignore-scripts "+op+"\n    runtime_requirements: {yarn: '1.22.22'}\n")
		runGitForCLITest(t, "add", ".")
		report, err := buildSetupReport(options)
		if err != nil {
			t.Fatal(err)
		}
		if items := report.Environment.Unresolved; (op == "test" && (len(items) != 1 || items[0].Source != "lib/package-lock.json")) || (op == "install" && len(items) != 0) {
			t.Errorf("%s: %v", op, items)
		}
	}
}

func TestSetupPnpmKnownScriptWithUnresolvedInstall(t *testing.T) {
	root := t.TempDir()
	writeFileForRepoMapTest(t, filepath.Join(root, "package.json"), `{"packageManager":"pnpm@11.3.0","scripts":{"test":"python -m pytest"}}`)
	writeFileForRepoMapTest(t, filepath.Join(root, ".python-version"), "3.12")
	writeFileForRepoMapTest(t, filepath.Join(root, "pnpm-workspace.yaml"), "packages: ['{apps,packages}/*']\n")
	check := setupPrepareDetectedCheck(root, detectedCheck{Name: "test", Command: "pnpm test"})
	if check.RuntimeRequirements["python"] != "3.12" || !slices.Contains(check.Prepare, setupPythonVenvPreparation) ||
		!slices.Contains(detectedDependencyHosts(root, []detectedCheck{check}), "pypi.org") {
		t.Errorf("lost selected Python environment: %v %v", check.RuntimeRequirements, check.Prepare)
	}
	if !strings.Contains(strings.Join(setupUnresolvedNotes(check.Unresolved), " "), pnpmInstallationReview) {
		t.Errorf("lost installation warning: %v", check.Unresolved)
	}
}

func TestSetupPnpmIgnoreScriptsNamedHooks(t *testing.T) {
	root := t.TempDir()
	writeFileForRepoMapTest(t, filepath.Join(root, "package.json"), `{"scripts":{"pretest":"npm --prefix web run build","test":"node --test","posttest":"npm --prefix report run build","postinstall":"npm --prefix install run build"}}`)
	for _, dir := range []string{"web", "report", "install"} {
		writeFileForRepoMapTest(t, filepath.Join(root, dir, "package.json"), `{"scripts":{"build":"node build.js"}}`)
	}
	for cmd, named := range map[string]bool{"pnpm --ignore-scripts run test": true, "pnpm install --ignore-scripts": false, "npm --ignore-scripts run test": false} {
		var inspection setupRuntimeInspection
		warnings := inspection.inspect(root, []string{cmd}, map[string]string{"pnpm": "11.29.0"})
		inputs := inspection.packageConfigs
		if len(warnings) != 0 || slices.Contains(inputs, "web/package.json") != named ||
			slices.Contains(inputs, "report/package.json") != named || slices.Contains(inputs, "install/package.json") {
			t.Errorf("%s inputs %v, warnings %v", cmd, inputs, warnings)
		}
	}
}

func TestSetupPnpmImplicitScriptInstall(t *testing.T) {
	options, _ := newGuidedSetupReviewFixture(t)
	writeFileForRepoMapTest(t, "package.json", `{"scripts":{"test":"node --test"}}`)
	writeFileForRepoMapTest(t, "pnpm-lock.yaml", "")
	writeFileForRepoMapTest(t, "packages/web/package.json", `{"scripts":{"postinstall":"npm --prefix tools ci","test":"npm --prefix unrelated ci"}}`)
	for _, dir := range []string{"tools", "unrelated"} {
		writeFileForRepoMapTest(t, "packages/web/"+dir+"/package.json", "{}")
		writeFileForRepoMapTest(t, "packages/web/"+dir+"/package-lock.json", "{}")
	}
	for _, tc := range []struct {
		version, config string
		want            bool
	}{
		{"11.20.0", "", true}, {"11.20.0", "verifyDepsBeforeRun: false", false}, {"10.33.2", "", false},
	} {
		writeFileForRepoMapTest(t, "pnpm-workspace.yaml", "packages: ['packages/*']\n"+tc.config+"\n")
		writeFileForRepoMapTest(t, ".readyci.yml", "version: 1\nsync: {exclude: [pnpm-lock.yaml, packages/web/package.json, 'packages/web/*/package-lock.json']}\nchecks:\n  test:\n    command: pnpm test\n    runtime_requirements: {pnpm: '"+tc.version+"'}\n")
		runGitForCLITest(t, "add", ".")
		report, err := buildSetupReport(options)
		if err != nil {
			t.Fatal(err)
		}
		found := map[string]bool{}
		for _, item := range report.Environment.Unresolved {
			found[item.Source] = true
		}
		if found["pnpm-lock.yaml"] != tc.want || found["packages/web/package.json"] != tc.want || found["packages/web/tools/package-lock.json"] != tc.want || found["packages/web/unrelated/package-lock.json"] {
			t.Errorf("%v: %v", tc, found)
		}
	}
}

func TestSetupPnpmIndependentLockHooks(t *testing.T) {
	root := t.TempDir()
	writeFileForRepoMapTest(t, filepath.Join(root, "pnpm-workspace.yaml"), "packages: [web]\nsharedWorkspaceLockfile: false\n")
	for _, file := range []string{"package.json", "web/package.json", ".pnpmfile.mjs", "web/.pnpmfile.mjs"} {
		writeFileForRepoMapTest(t, filepath.Join(root, file), "{}")
	}
	var scope setupRuntimeInspection
	scope.inspect(root, []string{"cd web && pnpm install --frozen-lockfile"}, map[string]string{"pnpm": "11.20.0"})
	if !slices.Contains(scope.packageConfigs, ".pnpmfile.mjs") || !slices.Contains(scope.packageConfigs, "web/.pnpmfile.mjs") {
		t.Errorf("missing hook: %v", scope.packageConfigs)
	}
}

func TestSetupYarnNonPackageLink(t *testing.T) {
	options, _ := newGuidedSetupReviewFixture(t)
	writeFileForRepoMapTest(t, "package.json", `{"dependencies":{"assets":"link:./assets","lib":"portal:./lib"}}`)
	writeFileForRepoMapTest(t, "assets/logo.txt", "logo")
	writeFileForRepoMapTest(t, "lib/package.json", `{"name":"lib"}`)
	writeFileForRepoMapTest(t, ".readyci.yml", "version: 1\nsync: {exclude: [lib/package.json]}\nchecks:\n  test:\n    command: yarn install\n    runtime_requirements: {yarn: '4.9.2'}\n")
	runGitForCLITest(t, "add", ".")
	report, err := buildSetupReport(options)
	if err != nil {
		t.Fatal(err)
	}
	if items := report.Environment.Unresolved; len(items) != 1 || items[0].Source != "lib/package.json" {
		t.Errorf("link and portal: %v", items)
	}
}

func TestSetupPnpmScriptOutsideWorkspace(t *testing.T) {
	options, _ := newGuidedSetupReviewFixture(t)
	writeFileForRepoMapTest(t, "pnpm-workspace.yaml", "packages: ['packages/*']\n")
	writeFileForRepoMapTest(t, "examples/package.json", `{"scripts":{"test":"npm --prefix tools ci"}}`)
	writeFileForRepoMapTest(t, "examples/tools/package.json", "{}")
	writeFileForRepoMapTest(t, "examples/tools/package-lock.json", "{}")
	writeFileForRepoMapTest(t, ".readyci.yml", "version: 1\nsync: {exclude: [examples/tools/package-lock.json]}\nchecks:\n  test:\n    command: cd examples && pnpm test\n    runtime_requirements: {pnpm: '11.3.0'}\n")
	runGitForCLITest(t, "add", ".")
	report, err := buildSetupReport(options)
	if err != nil {
		t.Fatal(err)
	}
	if items := report.Environment.Unresolved; len(items) != 1 || items[0].Source != "examples/tools/package-lock.json" {
		t.Errorf("missing selected test inputs: %v", items)
	}
}

func TestSetupNpmDevelopmentVersionPolicy(t *testing.T) {
	root := t.TempDir()
	for policy, want := range map[string]string{"ignore": "installed", "warn": "installed", "error": "10.0.0"} {
		writeFileForRepoMapTest(t, filepath.Join(root, "package.json"), `{"devEngines":{"packageManager":{"name":"npm","version":"10.0.0","onFail":"`+policy+`"}}}`)
		got, notes := setupDeclaredRuntimeRequirements(root, []string{"npm ci && npm test"})
		if got["npm"] != want || len(notes) != 0 {
			t.Errorf("%s: %v %v", policy, got, notes)
		}
	}
}

func TestSetupStagedIndexFlags(t *testing.T) {
	for _, flag := range []string{"--assume-unchanged", "--skip-worktree"} {
		t.Run(flag, func(t *testing.T) {
			options, _ := newGuidedSetupReviewFixture(t)
			writeFileForRepoMapTest(t, ".readyci.yml", "version: 1\nchecks:\n  test:\n    changes: staged\n    command: npm test\n    runtime_requirements: {node: '22'}\n")
			writeFileForRepoMapTest(t, "package.json", `{"engines":{"node":"20"}}`)
			runGitForCLITest(t, "add", ".")
			runGitForCLITest(t, "update-index", flag, "package.json")
			writeFileForRepoMapTest(t, "package.json", `{"engines":{"node":"22"}}`)
			report, err := buildSetupReport(options)
			if err != nil {
				t.Fatal(err)
			}
			if items := report.Environment.Unresolved; len(items) != 1 || !strings.Contains(items[0].Detail, "package.json") || !strings.Contains(items[0].Detail, "staged") {
				t.Errorf("hidden staged drift: %v", items)
			}
		})
	}
}

func TestSetupYarnLinkUpload(t *testing.T) {
	options, _ := newGuidedSetupReviewFixture(t)
	writeFileForRepoMapTest(t, "package.json", `{"dependencies":{"assets":"link:./vendor/assets"}}`)
	writeFileForRepoMapTest(t, "vendor/assets/item.txt", "item")
	for exclude, want := range map[string]int{"vendor/assets/**": 1, "vendor/other/**": 0} {
		writeFileForRepoMapTest(t, ".readyci.yml", "version: 1\nsync: {exclude: ['"+exclude+"']}\nchecks:\n  test:\n    command: yarn install\n    runtime_requirements: {yarn: '4.9.2'}\n")
		runGitForCLITest(t, "add", ".")
		report, err := buildSetupReport(options)
		if err != nil {
			t.Fatal(err)
		}
		if items := report.Environment.Unresolved; len(items) != want || want > 0 && items[0].Source != "vendor/assets" {
			t.Errorf("%s: %v", exclude, items)
		}
	}
}

func TestSetupPnpmCatalogInputs(t *testing.T) {
	options, _ := newGuidedSetupReviewFixture(t)
	writeFileForRepoMapTest(t, "package.json", `{"name":"root","private":true}`)
	writeFileForRepoMapTest(t, "pnpm-workspace.yaml", "packages: ['packages/*']\ncatalog: {foo: 'file:./vendor'}\ncatalogs: {custom: {foo: 'file:./vendor'}, remote: {foo: '1.0.0'}}\n")
	writeFileForRepoMapTest(t, "vendor/package.json", `{"name":"foo","version":"1.0.0"}`)
	writeFileForRepoMapTest(t, ".readyci.yml", "version: 1\nsync: {exclude: [vendor/**]}\nchecks:\n  test:\n    command: pnpm install\n    runtime_requirements: {pnpm: '12.17.0'}\n")
	for _, name := range []string{"", "custom", "remote", "missing"} {
		writeFileForRepoMapTest(t, "packages/a/package.json", `{"name":"a","dependencies":{"foo":"catalog:`+name+`"}}`)
		runGitForCLITest(t, "add", ".")
		report, err := buildSetupReport(options)
		if err != nil {
			t.Fatal(err)
		}
		items := report.Environment.Unresolved
		switch name {
		case "missing":
			if len(items) == 0 {
				t.Error("missing catalog not reported")
			}
		case "remote":
			if len(items) != 0 {
				t.Errorf("remote: %v", items)
			}
		default:
			if len(items) != 1 || items[0].Source != "vendor/package.json" {
				t.Errorf("%q: %v", name, items)
			}
		}
	}
}

func TestSetupStagedSparseWorkspaceMember(t *testing.T) {
	options, _ := newGuidedSetupReviewFixture(t)
	writeFileForRepoMapTest(t, ".readyci.yml", "version: 1\nchecks:\n  test:\n    changes: staged\n    command: npm install\n")
	writeFileForRepoMapTest(t, "package.json", `{"workspaces":["packages/*"]}`)
	member := "packages/web/package.json"
	writeFileForRepoMapTest(t, member, `{"name":"web"}`)
	runGitForCLITest(t, "add", ".")
	runGitForCLITest(t, "update-index", "--skip-worktree", member)
	if err := os.Remove(member); err != nil {
		t.Fatal(err)
	}
	report, err := buildSetupReport(options)
	if err != nil {
		t.Fatal(err)
	}
	if items := report.Environment.Unresolved; len(items) != 1 || !strings.Contains(items[0].Detail, member) || !strings.Contains(items[0].Detail, "staged") {
		t.Errorf("sparse member: %v", items)
	}
}

func TestSetupNpmBareDirectoryDependency(t *testing.T) {
	options, _ := newGuidedSetupReviewFixture(t)
	writeFileForRepoMapTest(t, ".readyci.yml", "version: 1\nsync: {exclude: [vendor/**]}\nchecks:\n  test:\n    command: npm install\n")
	writeFileForRepoMapTest(t, "package.json", `{"dependencies":{"foo":"vendor/foo/bar","other":"owner/repo#feature/branch","alias":"npm:@scope/name@latest","git":"https://github.com/owner/repo.git"}}`)
	writeFileForRepoMapTest(t, "vendor/foo/bar/package.json", `{"name":"foo"}`)
	runGitForCLITest(t, "add", ".")
	report, err := buildSetupReport(options)
	if err != nil {
		t.Fatal(err)
	}
	if items := report.Environment.Unresolved; len(items) != 1 || items[0].Source != "vendor/foo/bar/package.json" {
		t.Errorf("directory: %v", items)
	}
}

func TestSetupYarnPatchedLocalDependency(t *testing.T) {
	options, _ := newGuidedSetupReviewFixture(t)
	writeFileForRepoMapTest(t, ".readyci.yml", "version: 1\nsync: {exclude: [vendor/**]}\nchecks:\n  test:\n    command: yarn install\n    runtime_requirements: {yarn: '4.9.2'}\n")
	writeFileForRepoMapTest(t, "vendor/foo/package.json", `{"name":"foo","version":"1.0.0"}`)
	writeFileForRepoMapTest(t, "fix.patch", "")
	for _, source := range []string{"foo@file%3A./vendor/foo", "@scope/foo@file%3A.%2Fvendor%2Ffoo"} {
		writeFileForRepoMapTest(t, "package.json", `{"dependencies":{"foo":"patch:`+source+`#./fix.patch"}}`)
		runGitForCLITest(t, "add", ".")
		report, err := buildSetupReport(options)
		if err != nil {
			t.Fatal(err)
		}
		if items := report.Environment.Unresolved; len(items) != 1 || items[0].Source != "vendor/foo/package.json" {
			t.Errorf("%s: %v", source, items)
		}
	}
}

func TestSetupYarnInstallExclusions(t *testing.T) {
	options, _ := newGuidedSetupReviewFixture(t)
	writeFileForRepoMapTest(t, "packages/b/package.json", `{"name":"b","version":"1.0.0"}`)
	writeFileForRepoMapTest(t, "yarn.lock", "")
	for _, patterns := range []string{`"!packages/b","packages/*"`, `"packages/*","!packages/b"`} {
		writeFileForRepoMapTest(t, "package.json", `{"name":"root","private":true,"workspaces":[`+patterns+`]}`)
		for version, want := range map[string]int{"4.9.2": 0, "1.22.22": 1} {
			writeFileForRepoMapTest(t, ".readyci.yml", "version: 1\nsync: {exclude: [packages/b/**]}\nchecks:\n  test:\n    command: yarn install\n    runtime_requirements: {yarn: '"+version+"'}\n")
			runGitForCLITest(t, "add", ".")
			report, err := buildSetupReport(options)
			if err != nil {
				t.Fatal(err)
			}
			if items := report.Environment.Unresolved; len(items) != want || want == 1 && items[0].Source != "packages/b/package.json" {
				t.Errorf("%s %s: %v", version, patterns, items)
			}
		}
	}
}

func TestSetupPnpmWorkspaceAlternateManager(t *testing.T) {
	for name, data := range map[string]string{
		"package.json":  `{"packageManager":"pnpm@11.3.0"}`,
		"package.json5": `{"packageManager":"pnpm@11.3.0"}`,
		"package.yaml":  "packageManager: pnpm@11.3.0\n",
	} {
		root := t.TempDir()
		writeFileForRepoMapTest(t, filepath.Join(root, name), data)
		writeFileForRepoMapTest(t, filepath.Join(root, "pnpm-workspace.yaml"), "packages: [web]\n")
		writeFileForRepoMapTest(t, filepath.Join(root, "web/package.json"), `{"scripts":{"test":"node --test"}}`)
		got, notes := setupDeclaredRuntimeRequirements(root, []string{"pnpm --dir web test"})
		if got["pnpm"] != "11.3.0" || len(notes) > 0 {
			t.Errorf("%s got %v %v", name, got, notes)
		}
	}
}

func TestSetupPnpmPinBeforeImplicitInstall(t *testing.T) {
	root := t.TempDir()
	writeFileForRepoMapTest(t, filepath.Join(root, "pnpm-workspace.yaml"), "packages: [web]\n")
	writeFileForRepoMapTest(t, filepath.Join(root, "web/package.json"), `{"scripts":{"test":"node --test","postinstall":"cd tools && node install.js"}}`)
	writeFileForRepoMapTest(t, filepath.Join(root, "web/tools/.node-version"), "20")
	for pin, want := range map[string]string{"10.33.4": "installed", "11.20.0": "20"} {
		writeFileForRepoMapTest(t, filepath.Join(root, "package.json"), `{"packageManager":"pnpm@`+pin+`","scripts":{"test":"node --test","postinstall":"cd web/tools && node install.js"}}`)
		for _, cmd := range []string{"pnpm test", "cd web && pnpm test"} {
			got, notes := setupDeclaredRuntimeRequirements(root, []string{cmd})
			if got["node"] != want || got["pnpm"] != pin || len(notes) > 0 {
				t.Errorf("%s %s: %v %v", cmd, pin, got, notes)
			}
		}
	}
}

func TestSetupNpmOmittedDevHooks(t *testing.T) {
	options, _ := newGuidedSetupReviewFixture(t)
	writeFileForRepoMapTest(t, "package.json", `{"devDependencies":{"foo":"file:./dev"},"scripts":{"test":"node --test"}}`)
	writeFileForRepoMapTest(t, "dev/package.json", `{"name":"foo","scripts":{"postinstall":"cd tools && node install.js"}}`)
	writeFileForRepoMapTest(t, "dev/tools/.node-version", "20")
	for flags, want := range map[string]string{"": "20", "--omit=dev": "installed", "--omit dev": "installed", "--production": "installed", "--omit=dev --include=dev": "20", "--no-package-lock --omit=dev": "installed", "--package-lock=false --omit=dev": "installed"} {
		got, notes := setupDeclaredRuntimeRequirements(".", []string{"npm install " + flags + " && npm test"})
		if got["node"] != want || len(notes) != 0 {
			t.Errorf("%q: %v %v", flags, got, notes)
		}
	}
	for command, want := range map[string]string{
		"NODE_ENV=production npm install --omit=optional":            "20",
		"NODE_ENV=production npm install --omit=optional --omit=dev": "installed",
		"NODE_ENV=production npm install":                            "installed",
		"NODE_ENV=production npm install --include=dev":              "20",
		"env NODE_ENV=production npm ci":                             "installed",
		"export NODE_ENV=production; npm ci":                         "installed",
		"NODE_ENV=production npm ci && npm ci":                       "20",
		importedWorkflowStepCommand(repoWorkflowRunStep{Command: "npm ci", Env: map[string]string{"NODE_ENV": "production"}}, true): "installed",
		setupRuntimeCommandWithEnvironment("npm ci", map[string]string{"NODE_ENV": "production"}):                                   "installed",
	} {
		got, notes := setupDeclaredRuntimeRequirements(".", []string{command})
		if got["node"] != want || len(notes) != 0 {
			t.Errorf("%q: %v %v", command, got, notes)
		}
	}
	for _, tc := range []struct {
		key, value string
		variants   []matrixVariant
		want       bool
	}{
		{"NPM_CONFIG_INCLUDE", "dev", nil, true},
		{"npm_config_production", "false", nil, true},
		{"NODE_ENV", "production", []matrixVariant{{Env: map[string]string{"NODE_ENV": "development"}}}, true},
		{"NODE_ENV", "production", []matrixVariant{{}, {Env: map[string]string{"NODE_ENV": "test"}}}, true},
		{"NODE_ENV", "production", []matrixVariant{{}, {Env: map[string]string{"NODE_ENV": "production"}}}, false},
	} {
		var plan checkRunPlan
		plan.Name = "test"
		plan.Options.Env = map[string]string{"NODE_ENV": "production"}
		plan.Options.Env[tc.key] = tc.value
		plan.Variants = tc.variants
		plan.Options.Command = "npm ci && npm test"
		_, _, items := setupPlanReview(".", config.ProjectConfig{}, plan, nil, false)
		got := false
		for _, item := range items {
			if item.Source == "dev/tools/.node-version" {
				got = true
			}
		}
		if got != tc.want {
			t.Errorf("%+v: %v", tc, items)
		}
	}
	for prepare, want := range map[string]bool{"export NODE_ENV=test": true, "unset NODE_ENV": true, "export NODE_ENV=production": false, "NODE_ENV=test echo hi": false} {
		var plan checkRunPlan
		plan.Name = "test"
		plan.Options.Env = map[string]string{"NODE_ENV": "production"}
		plan.Options.PrepareCommands = []string{prepare}
		plan.Options.Command = "npm ci && npm test"
		_, _, items := setupPlanReview(".", config.ProjectConfig{}, plan, nil, false)
		got := false
		for _, item := range items {
			if item.Source == "dev/tools/.node-version" {
				got = true
			}
		}
		if got != want {
			t.Errorf("%q: %v", prepare, items)
		}
	}
	writeFileForRepoMapTest(t, ".npmrc", "omit=dev\n")
	for flags, want := range map[string]string{"": "installed", "--include dev": "20", "--omit=optional": "20"} {
		got, notes := setupDeclaredRuntimeRequirements(".", []string{"npm ci " + flags + " && npm test"})
		if got["node"] != want || len(notes) != 0 {
			t.Errorf("%q with omit=dev: %v %v", flags, got, notes)
		}
	}
	writeFileForRepoMapTest(t, ".readyci.yml", "version: 1\nsync: {exclude: [dev/package.json]}\nchecks:\n  test:\n    command: npm install --omit=dev && npm test\n")
	runGitForCLITest(t, "add", ".")
	report, err := buildSetupReport(options)
	if err != nil {
		t.Fatal(err)
	}
	if items := report.Environment.Unresolved; len(items) != 1 || items[0].Source != "dev/package.json" {
		t.Errorf("resolution inputs: %v", items)
	}
}

func TestSetupYarnClassicExclusionPin(t *testing.T) {
	root := t.TempDir()
	writeFileForRepoMapTest(t, filepath.Join(root, "packages/b/package.json"), `{"name":"b","version":"1.0.0","scripts":{"test":"node --test"}}`)
	writeFileForRepoMapTest(t, filepath.Join(root, "yarn.lock"), "")
	for pin, want := range map[string]string{"1.22.22": "1.22.22", "4.9.2": "installed"} {
		writeFileForRepoMapTest(t, filepath.Join(root, "package.json"), `{"private":true,"packageManager":"yarn@`+pin+`","workspaces":["!packages/b","packages/*"]}`)
		got, notes := setupDeclaredRuntimeRequirements(root, []string{"cd packages/b && yarn test"})
		if got["yarn"] != want || len(notes) > 0 {
			t.Errorf("%s: %v %v", pin, got, notes)
		}
		if v := setupYarnScriptRequirement(root, "packages/b", "installed"); v != want {
			t.Errorf("%s: script requirement %q", pin, v)
		}
	}
}

func TestSetupMixedManagerWorkspaceInputs(t *testing.T) {
	options, _ := newGuidedSetupReviewFixture(t)
	writeFileForRepoMapTest(t, "package.json", `{"private":true,"workspaces":["packages/*","!packages/b"]}`)
	writeFileForRepoMapTest(t, "packages/b/package.json", `{"name":"b","version":"1.0.0"}`)
	writeFileForRepoMapTest(t, "yarn.lock", "")
	for _, cmd := range []string{"npm install && yarn install", "yarn install && npm install"} {
		writeFileForRepoMapTest(t, ".readyci.yml", "version: 1\nsync: {exclude: [packages/b/**]}\nchecks:\n  test:\n    command: "+cmd+"\n    runtime_requirements: {yarn: '1.22.22'}\n")
		runGitForCLITest(t, "add", ".")
		report, err := buildSetupReport(options)
		if err != nil {
			t.Fatal(err)
		}
		if items := report.Environment.Unresolved; len(items) != 1 || items[0].Source != "packages/b/package.json" {
			t.Errorf("%s: %v", cmd, items)
		}
	}
}

func TestSetupForwardedScriptRuntimes(t *testing.T) {
	root := t.TempDir()
	writeFileForRepoMapTest(t, filepath.Join(root, "package.json"), `{"scripts":{"test":"npm run test:unit","test:unit":"pytest"}}`)
	writeFileForRepoMapTest(t, filepath.Join(root, "sub/package.json"), `{"scripts":{"test:unit":"bundle exec rspec"}}`)
	for command, python := range map[string]bool{
		"npm t -- --prefix sub":          false,
		"npm run test -- --prefix sub":   false,
		"npm t && npm t -- --prefix sub": true,
	} {
		check := setupPrepareDetectedCheck(root, detectedCheck{Name: "test", Command: command})
		if !containsString(check.Runtimes, "ruby") || containsString(check.Runtimes, "python") != python || containsString(check.Prepare, setupPythonVenvPreparation) != python {
			t.Errorf("%s selected %v", command, check.Runtimes)
		}
	}
}

func TestSetupImportedRuntimeConflict(t *testing.T) {
	options, _ := newGuidedSetupReviewFixture(t)
	writeFileForRepoMapTest(t, ".github/workflows/test.yml", `jobs:
  spec:
    runs-on: ubuntu-latest
    steps:
      - run: bundle exec rspec
        working-directory: one
      - run: bundle exec rspec
        working-directory: two
`)
	writeFileForRepoMapTest(t, "one/.ruby-version", "3.4.6")
	writeFileForRepoMapTest(t, "two/.ruby-version", "3.4.13")
	options.ImportCandidate = "github-actions:.github/workflows/test.yml:spec"
	options.WriteConfig = true
	preview := func(stage string, wantConflict bool) string {
		t.Helper()
		report, err := buildSetupReport(options)
		if err != nil {
			t.Fatal(err)
		}
		conflicts := 0
		for _, item := range report.Environment.Unresolved {
			if item.Subject == "ruby" && item.Check == report.Check && strings.Contains(item.Detail, "conflicts") {
				conflicts++
			}
		}
		if conflicts > 1 || (conflicts == 1) != wantConflict {
			t.Errorf("%s: %v", stage, report.Environment.Unresolved)
		}
		return report.Environment.RuntimeRequirements["ruby"]
	}
	selected := preview("write", true)
	options.ImportCandidate, options.WriteConfig = "", false
	preview("saved", true)
	writeFileForRepoMapTest(t, "one/.ruby-version", selected)
	writeFileForRepoMapTest(t, "two/.ruby-version", selected)
	preview("resolved", false)
}

func TestSetupNpmSelfInstallHooks(t *testing.T) {
	root := t.TempDir()
	writeFileForRepoMapTest(t, filepath.Join(root, "package.json"), `{"scripts":{"prepublish":"cd tools && node --version"}}`)
	writeFileForRepoMapTest(t, filepath.Join(root, "tools/.node-version"), "20")
	writeFileForRepoMapTest(t, filepath.Join(root, "sub/package.json"), `{"scripts":{"prepublish":"cd tools && node --version"}}`)
	writeFileForRepoMapTest(t, filepath.Join(root, "sub/tools/.node-version"), "22")
	for command, want := range map[string]string{
		"npm install":                    "20",
		"npm install .":                  "20",
		"npm install . ./sub/..":         "20",
		"npm install . ./sub":            "installed",
		"npm install file:.":             "installed",
		"npm --prefix sub install ./sub": "22",
		"npm --prefix sub install .":     "installed",
	} {
		got, notes := setupDeclaredRuntimeRequirements(root, []string{command})
		if got["node"] != want || len(notes) != 0 {
			t.Errorf("%s: got %v %v", command, got, notes)
		}
	}
}

func TestSetupDownloadBlockerNamesEffectiveFields(t *testing.T) {
	chdirCLITestRepo(t, "runtime-policy")
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/v1/account" {
			writeCLITestJSON(w, http.StatusOK, preflightapi.AccountUsageResponse{})
			return
		}
		var req preflightapi.WorkerCapabilityCheckRequest
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			t.Error(err)
		}
		res := preflightapi.WorkerCapabilityCheckResponse{FreshWorkerCount: 1, Policy: &preflightapi.WorkerCapabilityPolicy{Allowed: true}}
		res.Claimable = preflightapi.RuntimePreparationHostAllowed(req.Spec, "dl.google.com")
		if !res.Claimable {
			res.Reasons = []string{"worker: runtime go requires 1.26; approved SDK preparation needs existing network policy to allow dl.google.com"}
		}
		writeCLITestJSON(w, http.StatusOK, res)
	}))
	defer server.Close()
	for _, testOnline := range []bool{false, true} {
		policy := ""
		if testOnline {
			policy = "    network_mode: allowlist\n    network_allowlist: [dl.google.com]\n"
		}
		writeFileForRepoMapTest(t, ".readyci.yml", `network: {mode: none, warm_mode: allowlist, warm_allowlist: [proxy.golang.org]}
checks:
  dependencies:
    network_mode: allowlist
    network_allowlist: [dl.google.com]
    runtime_requirements: {go: "1.26"}
    command: go mod download
  test:
    runtime_requirements: {go: "1.26"}
    command: go test ./...
`+policy)
		report, err := buildSetupReport(setupOptions{APIURL: server.URL, APIToken: "pfl_execution_fixture", ProjectID: "example"})
		if err != nil {
			t.Fatal(err)
		}
		blockers := strings.Join(report.Environment.Blockers, " ")
		if report.Environment.Status != "blocked" || !strings.Contains(blockers, "network.warm_allowlist") ||
			strings.Contains(blockers, "checks.dependencies.network_allowlist") || strings.Contains(blockers, "checks.test.network_allowlist") == testOnline ||
			!strings.Contains(blockers, "dl.google.com") || !strings.Contains(blockers, "dependencies") {
			t.Errorf("test online %t, unexpected blocker %s", testOnline, blockers)
		}
	}
}

func TestSetupPreviewChecksGitDescriptionBeforeWorkerLookup(t *testing.T) {
	chdirCLITestRepo(t, "describe")
	runGitForCLITest(t, "init")
	runGitForCLITest(t, "-c", "user.name=Test", "-c", "user.email=test@example.test", "commit", "-qm", "base", "--allow-empty")
	runGitForCLITest(t, "tag", "v1.0")
	runGitForCLITest(t, "clone", "-q", "--depth=1", "--no-local", ".", "shallow")
	t.Chdir("shallow")
	cfg := config.ProjectConfig{Checks: map[string]config.CheckConfig{
		"build": {Command: "uv build", Sync: config.SyncConfig{GitDescribe: true}},
		"test":  {Command: "pytest"},
	}}
	preview := func(name string) *setupEnvironmentReport {
		report := setupReport{ConfigStatus: "ok", Check: name, ProjectID: "example"}
		reconcileSetupEnvironment(setupOptions{}, cfg, &report)
		return report.Environment
	}
	if env := preview("build"); env.Status != "blocked" || !strings.Contains(strings.Join(env.Blockers, " "), "git fetch --unshallow --tags") {
		t.Fatalf("missing shallow checkout blocker: %+v", env)
	}
	if env := preview("test"); env.Status == "blocked" || strings.Contains(strings.Join(env.Warnings, " "), "git_describe") {
		t.Fatalf("unrelated check received Git guidance: %+v", env)
	}
	cfg.Network = config.NetworkConfig{Mode: "none", WarmMode: "allowlist", WarmAllowlist: []string{"pypi.org"}}
	cfg.Checks["dependencies"] = config.CheckConfig{Command: "uv sync", Sync: config.SyncConfig{GitDescribe: true}}
	if env := preview("test"); env.Status != "blocked" || !strings.Contains(strings.Join(env.Blockers, " "), "sync.git_describe") {
		t.Fatalf("dependency history requirement missed: %+v", env)
	}
	runGitForCLITest(t, "fetch", "--unshallow", "--tags")
	for _, name := range []string{"build", "test"} {
		env := preview(name)
		if env.Status == "blocked" || strings.Count(strings.Join(env.Warnings, " "), ".git/readyci/git-describe") != 1 {
			t.Fatalf("expected one build version reminder for %s: %+v", name, env)
		}
	}
	runGitForCLITest(t, "tag", "-d", "v1.0")
	if env := preview("build"); env.Status != "blocked" || !strings.Contains(strings.Join(env.Blockers, " "), "git fetch --tags") {
		t.Fatalf("missing tag blocker: %+v", env)
	}
}
