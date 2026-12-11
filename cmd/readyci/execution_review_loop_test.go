package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"reflect"
	"strings"
	"testing"

	"github.com/DeanStr/readyci-cli/internal/syncbundlebuild"
	"github.com/DeanStr/readyci-cli/pkg/preflightapi"
)

func TestExplicitAffectedCheckUsesNamedCheckSourcePolicy(t *testing.T) {
	chdirCLITestRepo(t, "affected-named-rerun-source")
	runGitForCLITest(t, "init")
	var requests []preflightapi.CreateVerificationSessionRequest
	server := captureExecutionRequests(t, &requests)
	for _, include := range []bool{false, true} {
		value := "false"
		if include {
			value = "true"
		}
		if err := os.WriteFile(".readyci.yml", []byte("project_id: review\nsync:\n  include_untracked: "+value+"\nchecks:\n  test:\n    command: sh new_test.sh\n"), 0644); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile("new_test.sh", []byte("echo test\n"), 0644); err != nil {
			t.Fatal(err)
		}
		requests = nil
		_ = affectedCommand([]string{"--api-url", server.URL, "--check", "test"})
		_ = checkCommand([]string{"--api-url", server.URL, "test"})
		if len(requests) != 2 {
			t.Fatalf("requests=%d", len(requests))
		}
		if requests[0].Snapshot.Digest != requests[1].Snapshot.Digest {
			t.Errorf("explicit affected check ignores configured include_untracked=%t", include)
		}
		prepared, err := prepareExecutionRerun(preflightapi.VerificationSession{ProjectID: "review", Recipe: requests[0].Recipe, Plan: requests[0].Plan}, server.URL)
		if err != nil {
			t.Fatal(err)
		}
		manifest, err := syncbundlebuild.SnapshotWithOptions(context.Background(), ".", prepared.BuildOptions)
		if err != nil {
			t.Fatal(err)
		}
		if manifest.SnapshotDigest != requests[0].Snapshot.Digest {
			t.Errorf("unchanged named-check rerun changed snapshot for include_untracked=%t", include)
		}
	}
}

func TestExecutionRerunRejectsUnsupportedLiteralPlans(t *testing.T) {
	for name, nodes := range map[string][]preflightapi.VerificationNodePlan{
		"setup":             {{ID: "setup"}, {ID: "check", DependsOn: []string{"setup"}}},
		"optional":          {{ID: "check", Kind: "check"}},
		"custom setup":      {{ID: "check", Kind: "check", Required: true, Run: preflightapi.CreateRunRequest{Command: "wrapped", CommandSource: &preflightapi.RunCommandSource{Command: "make test", Prepare: []string{"make setup"}}}}},
		"service":           {{ID: "check", Kind: "check", Required: true, Run: preflightapi.CreateRunRequest{Command: "make test", Services: []preflightapi.RunServiceSpec{{Name: "postgres", Type: "postgres"}}}}},
		"different command": {{ID: "check", Kind: "check", Required: true, Run: preflightapi.CreateRunRequest{Command: "make prepare"}}},
		"warm":              {{ID: "check", Kind: "check", Required: true, Phase: preflightapi.VerificationNodePhaseWarm}},
	} {
		t.Run(name, func(t *testing.T) {
			previous := preflightapi.VerificationSession{
				Recipe: preflightapi.VerificationRecipe{Purpose: preflightapi.ExecutionPurpose, Command: "make test"},
				Plan:   preflightapi.VerificationPlan{Nodes: nodes},
			}
			if _, err := prepareExecutionRerun(previous, ""); err == nil {
				t.Fatal("unsupported literal plan was rebuilt as a required check")
			}
		})
	}
}

func TestLiteralSessionRerunPreservesRecordedOptions(t *testing.T) {
	chdirCLITestRepo(t, "literal-cache-rerun")
	runGitForCLITest(t, "init")
	writeFileForRepoMapTest(t, ".readyci.yml", "project_id: review\ncache:\n  paths: [build]\n")
	var requests []preflightapi.CreateVerificationSessionRequest
	server := captureExecutionRequests(t, &requests)
	_ = runCommand([]string{"--api-url", server.URL, "--project", "review", "--changes", "staged", "--retry", "2", "--cache-path", "test cache", "--keep-failed", "--", "echo test"})
	if len(requests) != 1 {
		t.Fatalf("got %d requests", len(requests))
	}
	request := requests[0]
	prepared, err := prepareExecutionRerun(preflightapi.VerificationSession{ProjectID: "review", Recipe: request.Recipe, Plan: request.Plan}, server.URL)
	if err != nil {
		t.Fatal(err)
	}
	if plan := prepared.Plans[0]; plan.Options.ChangeMode != "staged" || !plan.RetryProvided || plan.Retries != 2 {
		t.Fatalf("literal rerun lost staged source mode or two requested retries")
	}
	nodes, _, err := verificationNodesForPlans(nil, prepared.Plans, syncbundlebuild.BuildResult{})
	if err != nil || len(nodes) != 1 || nodes[0].Run.Command != request.Plan.Nodes[0].Run.Command {
		t.Fatalf("literal rerun lost its recorded cache setup or failed workspace retention: %v", err)
	}
	writeFileForRepoMapTest(t, ".readyci.yml", "project_id: review\ncache:\n  paths: [build/cache]\n")
	prepared, err = prepareExecutionRerun(preflightapi.VerificationSession{ProjectID: "review", Recipe: request.Recipe, Plan: request.Plan}, server.URL)
	if err != nil {
		t.Fatal(err)
	}
	if got := prepared.Plans[0].Options.CachePaths; !reflect.DeepEqual(got, []string{"build/cache", "test cache"}) {
		t.Fatalf("rerun cache paths %v, want the current default plus the explicit flag", got)
	}

}

func TestLiteralRerunPreservesExplicitRuntimeOverrides(t *testing.T) {
	chdirCLITestRepo(t, "literal-runtime-overrides")
	runGitForCLITest(t, "init")
	var requests []preflightapi.CreateVerificationSessionRequest
	server := captureExecutionRequests(t, &requests)
	for _, docker := range []bool{true, false} {
		writeFileForRepoMapTest(t, ".readyci.yml", fmt.Sprintf("project_id: review\nresources:\n  default:\n    docker: %t\n", !docker))
		requests = nil
		_ = runCommand([]string{"--api-url", server.URL, fmt.Sprintf("--docker=%t", docker), "--runner-size", "large",
			"--region", "us-test", "--timeout", "6m", "--concurrency-group", "build", "--concurrency-limit", "2",
			"--network-mode", "none", "--", "docker version"})
		if len(requests) != 1 {
			t.Fatalf("docker=%t: captured %d requests", docker, len(requests))
		}
		req := requests[0]
		prepared, err := prepareExecutionRerun(preflightapi.VerificationSession{ProjectID: req.ProjectID, Recipe: req.Recipe, Plan: req.Plan}, server.URL)
		if err != nil {
			t.Fatal(err)
		}
		got := prepared.Plans[0].Options
		if got.Docker != docker || got.RunnerSize != "large" || got.Region != "us-test" || got.TimeoutSeconds != 360 ||
			got.NetworkMode != "none" || got.ConcurrencyGroup != "build" || got.ConcurrencyLimit != 2 {
			t.Fatalf("docker=%t: rerun has docker=%t size=%s region=%s timeout=%d network=%s concurrency=%s/%d", docker, got.Docker, got.RunnerSize, got.Region, got.TimeoutSeconds, got.NetworkMode, got.ConcurrencyGroup, got.ConcurrencyLimit)
		}
	}
}

func TestLiteralRerunIgnoresBlankRuntimeEnvironment(t *testing.T) {
	chdirCLITestRepo(t, "literal-blank-runtime")
	runGitForCLITest(t, "init")
	writeFileForRepoMapTest(t, ".readyci.yml", "project_id: review\nregion: us-test\nresources:\n  default:\n    size: large\n    timeout: 3m\nnetwork:\n  mode: allowlist\n  allowlist: [a.example]\n")
	t.Setenv("READYCI_REGION", "  ")
	t.Setenv("READYCI_RUNNER_SIZE", "  ")
	t.Setenv("READYCI_TIMEOUT", "  ")
	t.Setenv("READYCI_NETWORK_ALLOWLIST", "  ")
	var requests []preflightapi.CreateVerificationSessionRequest
	server := captureExecutionRequests(t, &requests)
	_ = runCommand([]string{"--api-url", server.URL, "make test"})
	if len(requests) != 1 {
		t.Fatalf("captured %d requests", len(requests))
	}
	req := requests[0]
	runtime, run := req.Recipe.LiteralRunOptions.Runtime, req.Plan.Nodes[0].Run
	if runtime.Region != nil || runtime.RunnerSize != nil || run.Region != "us-test" || run.RunnerSize != "large" {
		t.Fatalf("blank region or size was recorded or displaced checkout defaults: %q, %q", run.Region, run.RunnerSize)
	}
	if runtime.TimeoutSeconds != nil || run.TimeoutSeconds != 180 || runtime.NetworkAllowlist != nil || !reflect.DeepEqual(run.NetworkAllowlist, []string{"a.example"}) {
		t.Fatalf("blank timeout or network environment replaced the checkout defaults: timeout=%d, allowlist=%v", run.TimeoutSeconds, run.NetworkAllowlist)
	}
	if _, err := preflightapi.NormalizeCreateVerificationSessionRequest(req); err != nil {
		t.Fatal(err)
	}
}

func TestLiteralRunRecordsCanonicalRuntimeFromEnvironment(t *testing.T) {
	chdirCLITestRepo(t, "literal-inline-runtime")
	runGitForCLITest(t, "init")
	writeFileForRepoMapTest(t, ".readyci.yml", "project_id: review\nregion: checkout-region\nresources:\n  default:\n    size: small\n    timeout: 1m\nnetwork:\n  mode: allowlist\n  allowlist: [checkout.example]\n")
	t.Setenv("READYCI_REGION", "env-region")
	t.Setenv("READYCI_RUNNER_SIZE", "large")
	t.Setenv("READYCI_TIMEOUT", "15m")
	t.Setenv("READYCI_NETWORK_MODE", "allowlist")
	t.Setenv("READYCI_NETWORK_ALLOWLIST", "https://User@Env.example/path?view=short")
	var requests []preflightapi.CreateVerificationSessionRequest
	server := captureExecutionRequests(t, &requests)
	capture := func(flags ...string) preflightapi.CreateVerificationSessionRequest {
		t.Helper()
		requests = nil
		err := runCommand(append(append([]string{"--api-url", server.URL}, flags...), "--", "make test"))
		if len(requests) != 1 {
			t.Fatalf("captured %d requests: %v", len(requests), err)
		}
		return requests[0]
	}
	ordinary := capture()
	hosts := []string{"env.example"}
	run := ordinary.Plan.Nodes[0].Run
	if run.Region != "env-region" || run.RunnerSize != "large" || run.TimeoutSeconds != 900 || !reflect.DeepEqual(run.NetworkAllowlist, hosts) ||
		!reflect.DeepEqual(*ordinary.Recipe.LiteralRunOptions.Runtime.NetworkAllowlist, hosts) {
		t.Error("ordinary run did not record the shell defaults with only canonical hosts")
	}

}

func TestLiteralRerunPreservesExplicitClearsAgainstEnvironment(t *testing.T) {
	chdirCLITestRepo(t, "literal-clear-runtime")
	runGitForCLITest(t, "init")
	writeFileForRepoMapTest(t, ".readyci.yml", "project_id: review\nregion: us-east-1\nresources:\n  default:\n    size: small\n    timeout: 1m\n")
	t.Setenv("READYCI_REGION", "us-west-1")
	t.Setenv("READYCI_RUNNER_SIZE", "large")
	t.Setenv("READYCI_TIMEOUT", "15m")
	var requests []preflightapi.CreateVerificationSessionRequest
	server := captureExecutionRequests(t, &requests)
	_ = runCommand([]string{"--api-url", server.URL, "--region=", "--runner-size=", "--timeout=", "--", "make test"})
	if len(requests) != 1 {
		t.Fatalf("captured %d requests", len(requests))
	}
	req := requests[0]
	check := func(options *preflightapi.LiteralRunOptions) {
		t.Helper()
		encoded, err := json.Marshal(options.Runtime)
		if err != nil {
			t.Fatal(err)
		}
		var fields map[string]any
		if err := json.Unmarshal(encoded, &fields); err != nil {
			t.Fatal(err)
		}
		if fields["region"] != "" || fields["runner_size"] != "" || fields["timeout_seconds"] != float64(0) {
			t.Fatalf("recipe omitted explicit runtime clears: %s", encoded)
		}
	}
	check(req.Recipe.LiteralRunOptions)
	if _, err := preflightapi.NormalizeCreateVerificationSessionRequest(req); err != nil {
		t.Fatal(err)
	}
	writeFileForRepoMapTest(t, ".readyci.yml", "project_id: review\nregion: next-region\nresources:\n  default:\n    size: xlarge\n    timeout: 2m\n")
	prepared, err := prepareExecutionRerun(preflightapi.VerificationSession{ProjectID: req.ProjectID, Recipe: req.Recipe, Plan: req.Plan}, server.URL)
	if err != nil {
		t.Fatal(err)
	}
	plan := prepared.Plans[0]
	check(plan.LiteralRunOptions)
	if plan.Options.Region != "next-region" || plan.Options.RunnerSize != "xlarge" || plan.Options.TimeoutSeconds != 120 {
		t.Fatalf("cleared overrides did not follow the updated checkout: %q, %q, %d", plan.Options.Region, plan.Options.RunnerSize, plan.Options.TimeoutSeconds)
	}
}

func TestExecutionRerunPreservesAdHocUntrackedSource(t *testing.T) {
	chdirCLITestRepo(t, "adhoc-rerun-source")
	runGitForCLITest(t, "init")
	if err := os.WriteFile("test.sh", []byte("echo hello\n"), 0600); err != nil {
		t.Fatal(err)
	}
	var requests []preflightapi.CreateVerificationSessionRequest
	server := captureExecutionRequests(t, &requests)
	_ = runCommand([]string{"--api-url", server.URL, "--project", "review", "sh test.sh"})
	if len(requests) != 1 {
		t.Fatalf("expected one request, got %d", len(requests))
	}
	prepared, err := prepareExecutionRerun(preflightapi.VerificationSession{ProjectID: "review", Recipe: requests[0].Recipe, Plan: requests[0].Plan}, server.URL)
	if err != nil {
		t.Fatal(err)
	}
	if len(prepared.Plans) != 1 || prepared.Plans[0].Name != "command" || prepared.Plans[0].Options.CommandAlias != "" {
		t.Fatal("literal rerun acquired a configured check identity")
	}
	manifest, err := syncbundlebuild.SnapshotWithOptions(context.Background(), ".", prepared.BuildOptions)
	if err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(requests[0].Snapshot.ChangedFiles, manifest.ChangedFiles) || manifest.SnapshotDigest != requests[0].Snapshot.Digest {
		t.Fatalf("unchanged ad hoc rerun changed snapshot: original=%v rerun=%v", requests[0].Snapshot.ChangedFiles, manifest.ChangedFiles)
	}
}

func TestLargeWrappedLiteralReachesSessionCreation(t *testing.T) {
	chdirCLITestRepo(t, "large-literal")
	runGitForCLITest(t, "init")
	var requests []preflightapi.CreateVerificationSessionRequest
	server := captureExecutionRequests(t, &requests)
	// Each argument fits the operating system limit. Together the recipe and
	// wrapped command fit the API limit, but a third copy would exceed it.
	arg := strings.Repeat("x", 95000)
	_ = runCommand([]string{"--api-url", server.URL, "--project", "review", "--keep-failed", "--", "echo", arg, arg, arg, arg})
	if len(requests) != 1 {
		t.Fatal("valid large literal was rejected before session creation")
	}
}

func TestLiteralRerunUsesRunResourceDefaults(t *testing.T) {
	chdirCLITestRepo(t, "literal-resource-defaults")
	runGitForCLITest(t, "init")
	writeFileForRepoMapTest(t, ".readyci.yml", `project_id: review
resources:
  default:
    size: standard
    timeout: 10m
  checks:
    command:
      size: large
      timeout: 55m
      docker: true
checks:
  command:
    command: echo named
`)
	var requests []preflightapi.CreateVerificationSessionRequest
	server := captureExecutionRequests(t, &requests)
	_ = runCommand([]string{"--api-url", server.URL, "echo literal"})
	if len(requests) != 1 {
		t.Fatalf("expected one literal request, got %d", len(requests))
	}
	prepared, err := prepareExecutionRerun(preflightapi.VerificationSession{ProjectID: "review", Recipe: requests[0].Recipe, Plan: requests[0].Plan}, server.URL)
	if err != nil {
		t.Fatal(err)
	}
	first, rerun := requests[0].Plan.Nodes[0].Run, prepared.Plans[0].Options
	if rerun.RunnerSize != first.RunnerSize || rerun.TimeoutSeconds != first.TimeoutSeconds || rerun.Docker != first.Docker {
		t.Fatalf("rerun size/timeout/docker = %s/%d/%t, want %s/%d/%t", rerun.RunnerSize, rerun.TimeoutSeconds, rerun.Docker, first.RunnerSize, first.TimeoutSeconds, first.Docker)
	}
	writeFileForRepoMapTest(t, ".readyci.yml", "project_id: review\nresources:\n  default:\n    size: large\n    timeout: 1m\n    docker: true\n")
	prepared, err = prepareExecutionRerun(preflightapi.VerificationSession{ProjectID: "review", Recipe: requests[0].Recipe, Plan: requests[0].Plan}, server.URL)
	if err != nil {
		t.Fatal(err)
	}
	if current := prepared.Plans[0].Options; current.RunnerSize != "large" || current.TimeoutSeconds != 60 || !current.Docker {
		t.Fatalf("rerun failed to apply the updated checkout defaults: size=%s timeout=%d docker=%t", current.RunnerSize, current.TimeoutSeconds, current.Docker)
	}
}

func TestExecutionRerunExpandsAffectedProfiles(t *testing.T) {
	chdirCLITestRepo(t, "rerun-affected-profiles")
	runGitForCLITest(t, "init")
	for name, content := range map[string]string{"main.go": "package main\n", "README.md": "docs\n"} {
		if err := os.WriteFile(name, []byte(content), 0600); err != nil {
			t.Fatal(err)
		}
	}
	var requests []preflightapi.CreateVerificationSessionRequest
	server := captureExecutionRequests(t, &requests)
	for _, rules := range []string{"", "  rules:\n    - paths: ['**/*.md']\n      checks: [docs]\n"} {
		cfg := "project_id: review\nsync:\n  include_untracked: true\nchecks:\n  go:\n    command: go test ./...\n  docs:\n    command: echo docs\naffected:\n  profiles: [go]\n" + rules
		if err := os.WriteFile(".readyci.yml", []byte(cfg), 0600); err != nil {
			t.Fatal(err)
		}
		requests = nil
		_ = checkCommand([]string{"--api-url", server.URL})
		if len(requests) != 1 {
			t.Fatalf("expected one request, got %d", len(requests))
		}
		prepared, err := prepareExecutionRerun(preflightapi.VerificationSession{ProjectID: "review", Recipe: requests[0].Recipe, Plan: requests[0].Plan}, server.URL)
		if err != nil {
			t.Errorf("profile rerun: %v", err)
			continue
		}
		var original, rerun []string
		for _, node := range requests[0].Plan.Nodes {
			original = append(original, node.Name)
		}
		for _, plan := range prepared.Plans {
			rerun = append(rerun, plan.Name)
		}
		if !reflect.DeepEqual(original, rerun) {
			t.Errorf("profile rerun changed selection: original=%v rerun=%v", original, rerun)
		}
	}
}

func TestRunJSONErrorsRespectCLIFlagBoundary(t *testing.T) {
	t.Chdir(t.TempDir())
	args := []string{"run", "--json", "--network-mode", "invalid", "true"}
	err := run(args)
	if err == nil {
		t.Fatal("expected invalid network mode")
	}
	output, _ := captureStdoutForCLITest(t, func() error { renderCLIError(args, err); return nil })
	var document cliErrorEnvelope
	if err := json.Unmarshal([]byte(output), &document); err != nil {
		t.Errorf("missing structured error: %v; stdout=%q", err, output)
	} else if document.Error.Code != "config_invalid" {
		t.Errorf("wrong error taxonomy: %+v", document.Error)
	}
	for _, args := range [][]string{
		{"run", "tool", "--json"},
		{"run", "--", "--json"},
		{"run", "--cache-path", "--json", "true"},
		{"run", "--json=false", "true", "--json"},
	} {
		if invocationRequestsStructuredOutput(args) {
			t.Errorf("remote argument or flag value enabled CLI JSON output: %v", args)
		}
	}
	if !invocationRequestsStructuredOutput([]string{"run", "--cache-path", "dir", "--json", "true"}) {
		t.Error("CLI JSON flag after a valued option was ignored")
	}
}

func TestWarmExecutionRejectsMixedChangeModes(t *testing.T) {
	chdirCLITestRepo(t, "warm-mixed-source")
	runGitForCLITest(t, "init")
	if err := os.WriteFile(".readyci.yml", []byte(`project_id: review
network:
  warm_mode: default
checks:
  index:
    command: echo index
    changes: staged
  workspace:
    command: echo workspace
    changes: working
`), 0644); err != nil {
		t.Fatal(err)
	}
	var requests []preflightapi.CreateVerificationSessionRequest
	server := captureExecutionRequests(t, &requests)
	err := warmCommand([]string{"--api-url", server.URL, "--profile", "all"})
	if err == nil || !strings.Contains(err.Error(), "different changes modes") || len(requests) != 0 {
		t.Fatalf("mixed source policy must fail before submission: err=%v, requests=%d", err, len(requests))
	}
	if err := warmCommand([]string{"--api-url", server.URL, "--profile", "all", "--dry-run"}); err == nil || !strings.Contains(err.Error(), "different changes modes") {
		t.Fatalf("dry-run must reject the same incompatible source policy: %v", err)
	}
	// An explicit mode resolves the checks to the same snapshot before validation.
	_ = warmCommand([]string{"--api-url", server.URL, "--profile", "all", "--changes", "working"})
	if len(requests) != 1 || requests[0].Snapshot.ChangeMode != "working" {
		t.Fatalf("explicit common mode did not reach session creation: %+v", requests)
	}
}

func TestExecutionLocalDevelopmentAllowsMissingCredential(t *testing.T) {
	chdirCLITestRepo(t, "execution-local-auth")
	runGitForCLITest(t, "init")
	var requests []preflightapi.CreateVerificationSessionRequest
	server := captureExecutionRequests(t, &requests)
	t.Setenv("READYCI_API_TOKEN", "")
	t.Setenv("READYCI_CONFIG_DIR", t.TempDir())
	if err := runCommand([]string{"--api-url", server.URL, "true"}); err == nil || !strings.Contains(err.Error(), "403 Forbidden") {
		t.Fatalf("server authentication failure was not preserved: %v", err)
	}
	if len(requests) != 1 {
		t.Fatalf("local execution did not reach the server: requests=%d", len(requests))
	}
	for _, operation := range []string{"retry", "rerun"} {
		t.Run(operation, func(t *testing.T) {
			contacted := false
			local := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				contacted = true
				http.Error(w, "credential required by server", http.StatusForbidden)
			}))
			defer local.Close()
			err := sessionsCommand([]string{operation, "--api-url", local.URL, "group_dev"})
			if !contacted || err == nil || !strings.Contains(err.Error(), "403 Forbidden") {
				t.Fatalf("local %s did not preserve server authentication: contacted=%t err=%v", operation, contacted, err)
			}
		})
	}
	for _, endpoint := range []string{"http://localhost:8080", "http://127.0.0.1:8080", "http://[::1]:8080", "https://api.example.invalid"} {
		for _, purpose := range []string{"", preflightapi.ExecutionPurpose} {
			_, err := prepareVerificationSessionRemoteContext(context.Background(), verificationSessionOptions{APIURL: endpoint, Purpose: purpose})
			wantAllowed := purpose == preflightapi.ExecutionPurpose && endpoint != "https://api.example.invalid"
			if (err == nil) != wantAllowed {
				t.Errorf("endpoint=%s purpose=%q allowed=%t err=%v", endpoint, purpose, wantAllowed, err)
			}
		}
	}
}

func TestExecutionRetriesHonorServiceClassification(t *testing.T) {
	chdirCLITestRepo(t, "execution-retry-policy")
	runGitForCLITest(t, "init")
	if err := os.WriteFile("package.json", []byte("{}"), 0644); err != nil {
		t.Fatal(err)
	}
	var requests []preflightapi.CreateVerificationSessionRequest
	server := captureExecutionRequests(t, &requests)
	if err := runCommand([]string{"--api-url", server.URL, "--project", "review", "--retry", "1", "npm ci"}); err == nil {
		t.Fatal("fixture should stop creation")
	}
	if len(requests) != 1 || len(requests[0].Plan.Nodes) != 1 {
		t.Fatalf("captured requests: %+v", requests)
	}
	planned := requests[0].Plan.Nodes[0]
	for _, classification := range []string{preflightapi.ClassificationDependencyDownloadFailed, preflightapi.ClassificationTimeout} {
		for _, retryable := range []bool{false, true} {
			node := preflightapi.VerificationNode{Attempts: []preflightapi.VerificationAttempt{{Status: preflightapi.StatusFailed, Classification: classification, Retryable: retryable}}}
			if got := preflightapi.VerificationNodeRetryPending(planned, node); got != retryable {
				t.Errorf("classification=%s service_retryable=%t retry=%t", classification, retryable, got)
			}
			node.Attempts = append(node.Attempts, node.Attempts[0])
			if preflightapi.VerificationNodeRetryPending(planned, node) {
				t.Error("retry budget was exceeded")
			}
		}
	}
	if preflightapi.VerificationNodeRetryPending(planned, preflightapi.VerificationNode{Attempts: []preflightapi.VerificationAttempt{{Status: preflightapi.StatusFailed, Classification: preflightapi.ClassificationTestFailed, Retryable: true}}}) {
		t.Fatal("deterministic test failures became retryable")
	}
	strict, err := verificationSessionRequest(verificationSessionOptions{}, agentIntentEditLoop, verificationSessionRemoteContext{}, "review", syncbundlebuild.BuildResult{}, syncbundlebuild.BuildOptions{}, nil, "check", nil, []checkRunPlan{{Name: "test", Retries: 1, Options: remoteRunOptions{Command: "true"}}})
	if err != nil {
		t.Fatal(err)
	}
	if preflightapi.VerificationNodeRetryPending(strict.Plan.Nodes[0], preflightapi.VerificationNode{Attempts: []preflightapi.VerificationAttempt{{Status: preflightapi.StatusTimedOut, Classification: preflightapi.ClassificationTimeout, Retryable: true}}}) {
		t.Fatal("verification timeout policy was broadened")
	}
}

func TestExecutionExitIgnoresRecoveredAndOptionalFailures(t *testing.T) {
	attempt := func(code int) preflightapi.VerificationAttempt {
		status := preflightapi.StatusFailed
		if code == 0 {
			status = preflightapi.StatusSucceeded
		}
		return preflightapi.VerificationAttempt{Status: status, ExitCode: &code}
	}
	session := preflightapi.VerificationSession{State: preflightapi.VerificationStateTerminal, Recipe: preflightapi.VerificationRecipe{Purpose: preflightapi.ExecutionPurpose}, Verdict: preflightapi.VerificationVerdictFailed, Nodes: []preflightapi.VerificationNode{
		{ID: "recovered", Required: true, Status: preflightapi.StatusSucceeded, Attempts: []preflightapi.VerificationAttempt{attempt(137), attempt(0)}},
		{ID: "optional", Required: false, Status: preflightapi.StatusFailed, Attempts: []preflightapi.VerificationAttempt{attempt(2)}},
		{ID: "failing", Required: true, Status: preflightapi.StatusFailed, Attempts: []preflightapi.VerificationAttempt{attempt(124), attempt(1)}},
	}}
	var exit exitCodeError
	if err := executionSessionExit(session); !errors.As(err, &exit) || exit.code != 1 {
		t.Fatalf("exit=%v; want current required failure's exit 1", err)
	}
}
