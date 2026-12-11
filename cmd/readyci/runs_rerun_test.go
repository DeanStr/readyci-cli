package main

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"

	"github.com/DeanStr/readyci-cli/pkg/preflightapi"
)

func TestRunsRerunStoredIntentToSubmittedSession(t *testing.T) {
	schema := diagnosticJSONSchema(t, "readyci.verification.v0alpha1.schema.json", "/$defs/verificationRecipe/properties/literal_run_options/properties/runtime")
	chdirCLITestRepo(t, "rerun-stored-intent")
	runGitForCLITest(t, "init")
	writeFileForRepoMapTest(t, ".readyci.yml", "project_id: wrong-checkout-default\nimage: ubuntu-24.04-ci\nnetwork:\n  mode: none\n  warm_mode: allowlist\n  warm_allowlist: [registry.npmjs.org]\nartifacts:\n  paths: [checkout-artifacts/**]\nchecks:\n  dependencies:\n    command: echo prepare\n  integration:\n    command: echo from-checkout\n")
	t.Setenv("READYCI_API_TOKEN", "pfl_rerun_test")
	t.Setenv("XDG_CACHE_HOME", t.TempDir())
	t.Setenv("READYCI_REGION", "shell-override")
	retries := 2
	size := "large"
	command := "printf '%s' \"" + strings.Repeat("x", 130_000) + "🙂\""
	for _, tc := range []struct {
		name   string
		source preflightapi.RunRerunSource
		optIn  bool
	}{
		{"named opt in", preflightapi.RunRerunConfiguredCheck, true}, {"named opt out", preflightapi.RunRerunConfiguredCheck, false},
		{"wrapped literal", preflightapi.RunRerunSubmittedCommand, true}, {"standalone literal", preflightapi.RunRerunSpecCommand, false}, {"standalone without artifacts", preflightapi.RunRerunSpecCommand, false}, {"unavailable", "", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			detail := preflightapi.RunDetail{RerunSource: tc.source, Spec: preflightapi.RunSpec{RunID: "run_recorded", ProjectID: "recorded-project", Image: "ubuntu-24.04-ci-docker", CacheMode: "ephemeral", ArtifactPaths: []string{"test-results/**"}, Command: "printf '%s' standalone " + "\\" + "\n", SecretsRequested: &tc.optIn}}
			if tc.name == "standalone without artifacts" {
				detail.Spec.ArtifactPaths = nil
				detail.Spec.CacheMode, detail.Spec.CacheLaneSizeBytes = "cache-only", 3<<30
			}
			switch tc.source {
			case "":
				detail.Spec.RunGroupKind, detail.Spec.RunGroupID = "verification_session", "group_offline"
			case preflightapi.RunRerunConfiguredCheck:
				detail.ConfiguredCheck = "integration"
				detail.ConfiguredCheckOptions = &preflightapi.ConfiguredCheckRerunOptions{SkipWarm: tc.optIn, ChangeMode: "all", RetryCount: &retries}
			case preflightapi.RunRerunSubmittedCommand:
				detail.Spec.Command = "generated runner script"
				detail.SubmittedCommand = command
			}
			detail.LiteralRunOptions = &preflightapi.LiteralRerunOptions{ChangeMode: "staged", RetryCount: &retries, LiteralRunOptions: preflightapi.LiteralRunOptions{Runtime: &preflightapi.LiteralRuntimeOptions{RunnerSize: &size}}}
			if tc.source == preflightapi.RunRerunSpecCommand {
				detail.Spec.RunnerSize, detail.Spec.TimeoutSeconds = size, 75
				detail.Spec.Region, detail.Spec.NetworkMode = "default", "none"
				detail.LiteralRunOptions.Runtime = detail.Spec.StandaloneRuntimeOptions()
			}
			if tc.source == preflightapi.RunRerunConfiguredCheck && !tc.optIn {
				t.Setenv("READYCI_API_TOKEN", "")
				t.Setenv("XDG_CONFIG_HOME", t.TempDir())
			}
			var received []preflightapi.CreateVerificationSessionRequest
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.Method == http.MethodGet && r.URL.Path == "/v1/runs/run_recorded" {
					json.NewEncoder(w).Encode(detail)
					return
				}
				if r.Method == http.MethodPost && r.URL.Path == "/v1/verification-sessions" {
					var payload preflightapi.CreateVerificationSessionPayload
					if err := json.NewDecoder(r.Body).Decode(&payload); err != nil {
						t.Error(err)
						return
					}
					req, err := payload.Request()
					if err != nil {
						t.Error(err)
						return
					}
					received = append(received, req)
				}
				http.Error(w, "stop after capture", http.StatusForbidden)
			}))
			defer server.Close()
			err := runsCommand([]string{"rerun", "--api-url", server.URL, "--", "run_recorded"})
			if tc.source == "" {
				if err == nil || len(received) != 0 || !strings.Contains(err.Error(), "readyci sessions get") || !strings.Contains(err.Error(), "group_offline") {
					t.Fatalf("unavailable session attempt: received=%d err=%v", len(received), err)
				}
				return
			}
			if len(received) != 1 {
				t.Fatalf("received %d submissions: %v", len(received), err)
			}
			req := received[0]
			wantNodes := 1
			if tc.source == preflightapi.RunRerunConfiguredCheck && !tc.optIn {
				wantNodes++ // The unchanged checkout still requests automatic preparation.
			}
			if req.ProjectID != detail.Spec.ProjectID || req.Recipe.RequestSecrets != tc.optIn || len(req.Plan.Nodes) != wantNodes {
				t.Fatalf("lost recorded project, check count or opt-in")
			}
			node := req.Plan.Nodes[len(req.Plan.Nodes)-1]
			wantImage := "ubuntu-24.04-ci"
			if tc.source == preflightapi.RunRerunSpecCommand {
				wantImage = detail.Spec.Image
				if node.Run.Command != detail.Spec.Command || req.Recipe.Command != detail.Spec.Command {
					t.Errorf("standalone command lost exact shell input: plan=%q recipe=%q want=%q", node.Run.Command, req.Recipe.Command, detail.Spec.Command)
				}
				if _, err := preflightapi.NormalizeCreateVerificationSessionRequest(req); err != nil {
					t.Fatalf("service rejected exact standalone replay: %v", err)
				}
				altered := req
				altered.Plan.Nodes = slices.Clone(req.Plan.Nodes)
				altered.Plan.Nodes[0].Run.Command = strings.TrimSpace(node.Run.Command)
				if _, err := preflightapi.NormalizeCreateVerificationSessionRequest(altered); err == nil {
					t.Fatal("service accepted a trimmed standalone shell command")
				}
				if node.Run.CacheLaneSizeBytes != detail.Spec.CacheLaneSizeBytes {
					t.Errorf("standalone cache lane = %d, want %d", node.Run.CacheLaneSizeBytes, detail.Spec.CacheLaneSizeBytes)
				}
				if !slices.Equal(node.Run.ArtifactPaths, detail.Spec.ArtifactPaths) {
					t.Errorf("standalone artifact selection = %v, want %v", node.Run.ArtifactPaths, detail.Spec.ArtifactPaths)
				}
				if node.Run.CacheMode != detail.Spec.CacheMode || req.Recipe.LiteralRunOptions.Runtime.Standalone.CacheMode != detail.Spec.CacheMode {
					t.Errorf("standalone cache mode: node=%q recipe=%q, want %q", node.Run.CacheMode, req.Recipe.LiteralRunOptions.Runtime.Standalone.CacheMode, detail.Spec.CacheMode)
				}
				encoded, err := json.Marshal(req.Recipe.LiteralRunOptions.Runtime)
				if err != nil {
					t.Fatal(err)
				}
				var runtime map[string]any
				if err := json.Unmarshal(encoded, &runtime); err != nil {
					t.Fatal(err)
				}
				if err := schema.Validate(runtime); err != nil {
					t.Errorf("standalone rerun recipe violates published schema: %v", err)
				}
				delete(runtime, "timeout_seconds")
				if err := schema.Validate(runtime); err == nil {
					t.Error("published schema accepted incomplete standalone runtime")
				}
				if req.Recipe.LiteralRunOptions.Runtime.Standalone.Image != wantImage {
					t.Fatal("session recipe lost the runner image for successors")
				}
			}
			if node.Run.Image != wantImage {
				t.Fatalf("submitted image %q, want %q", node.Run.Image, wantImage)
			}
			if tc.source == preflightapi.RunRerunConfiguredCheck {
				if req.Recipe.SkipWarm != tc.optIn || req.Recipe.ChangeMode != "all" || !req.Recipe.RetryProvided || req.Recipe.RetryCount != retries {
					t.Fatalf("named rerun lost skip-warm, change scope or retry: %v, %q, %v/%d", req.Recipe.SkipWarm, req.Recipe.ChangeMode, req.Recipe.RetryProvided, req.Recipe.RetryCount)
				}
				if req.Recipe.Check != "integration" || !strings.Contains(node.Run.Command, "echo from-checkout") {
					t.Fatal("named check did not use current checkout")
				}
			} else {
				want := detail.Spec.Command
				if tc.source == preflightapi.RunRerunSubmittedCommand {
					want = detail.SubmittedCommand
				}
				if req.Recipe.Command != want || req.Recipe.ChangeMode != "staged" || req.Recipe.RetryCount != 2 || node.Run.RunnerSize != size || node.Run.Region == "shell-override" {
					t.Fatal("literal command or execution settings changed")
				}
			}
		})
	}
}
