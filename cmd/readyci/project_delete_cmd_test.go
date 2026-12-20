package main

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/DeanStr/readyci-cli/pkg/preflightapi"
)

func TestProjectDeleteRequiresExplicitProjectAndMatchingConfirm(t *testing.T) {
	var requests atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requests.Add(1)
		http.NotFound(w, r)
	}))
	defer server.Close()
	// A checkout and an environment that both name a project: neither may
	// stand in for --project.
	t.Chdir(t.TempDir())
	if err := os.WriteFile(filepath.Join(".", ".readyci.yml"), []byte("version: 1\nproject_id: proj_from_config\nchecks:\n  test:\n    command: \"true\"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("READYCI_PROJECT_ID", "proj_from_env")
	api := []string{"--api-url", server.URL, "--token", "pfl_story"}

	for _, test := range []struct {
		name string
		args []string
		want []string
	}{
		{name: "no project", args: nil, want: []string{"--project is required", ".readyci.yml"}},
		{name: "confirm without project", args: []string{"--confirm", "proj_from_config"}, want: []string{"--project is required"}},
		{name: "blank project", args: []string{"--project", " ", "--confirm", " "}, want: []string{"--project is required"}},
		{name: "no confirm", args: []string{"--project", "proj_story"}, want: []string{"--confirm proj_story", "permanent"}},
		{name: "another confirm", args: []string{"--project", "proj_story", "--confirm", "proj_other"}, want: []string{"--confirm proj_story"}},
		{name: "confirm differs in case", args: []string{"--project", "proj_story", "--confirm", "PROJ_STORY"}, want: []string{"--confirm proj_story"}},
		{name: "confirm needs quoting", args: []string{"--project", "owner/my repo"}, want: []string{"--confirm 'owner/my repo'"}},
		{name: "positional project", args: []string{"--confirm", "proj_story", "proj_story"}, want: []string{"usage: readyci project delete"}},
	} {
		t.Run(test.name, func(t *testing.T) {
			output, err := captureStdoutForCLITest(t, func() error { return projectCommand(append(append([]string{"delete"}, api...), test.args...)) })
			if err == nil {
				t.Fatalf("project delete %v succeeded with output %q", test.args, output)
			}
			normalized := normalizeCLIError(err)
			if normalized.Code != "config_invalid" || normalized.ExitCode != cliExitUsageOrConfig {
				t.Fatalf("project delete %v error = %+v, want a local config error", test.args, normalized)
			}
			requireCLITestOutputContains(t, err.Error(), test.want...)
		})
	}
	if got := requests.Load(); got != 0 {
		t.Fatalf("refused deletions sent %d request(s), want none", got)
	}
}

func TestProjectDeleteSendsProjectTwiceAndPrintsResult(t *testing.T) {
	deletedAt := time.Date(2026, 12, 20, 4, 5, 6, 0, time.UTC)
	var alreadyDeleted atomic.Bool
	var got preflightapi.DeleteProjectRequest
	var escapedPath string
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodDelete || r.Header.Get("Authorization") != "Bearer pfl_story" {
			t.Errorf("request = %s %s with authorization %q", r.Method, r.URL.Path, r.Header.Get("Authorization"))
		}
		escapedPath = r.URL.EscapedPath()
		got = preflightapi.DeleteProjectRequest{}
		if err := json.NewDecoder(r.Body).Decode(&got); err != nil {
			t.Errorf("decode request: %v", err)
		}
		response := preflightapi.DeleteProjectResponse{ProjectID: "owner/repo", Deleted: true, DeletedAt: deletedAt, DeletedSecrets: 2, PurgedCacheLanes: 3}
		if alreadyDeleted.Load() {
			response = preflightapi.DeleteProjectResponse{ProjectID: "owner/repo", DeletedAt: deletedAt}
		}
		writeCLITestJSON(w, http.StatusOK, response)
	}))
	defer server.Close()
	args := []string{"delete", "--api-url", server.URL, "--token", "pfl_story", "--project", "owner/repo", "--confirm", "owner/repo"}

	requireCLITestCommandOutputContains(t, "project delete", func() error {
		return projectCommand(append(args, "--reason", " repository archived "))
	}, "deleted project owner/repo", "deleted_at: 2026-12-20T04:05:06Z", "deleted_secrets: 2", "purged_cache_lanes: 3")
	if escapedPath != "/v1/projects/owner%2Frepo" || got.ProjectID != "owner/repo" || got.Reason != "repository archived" {
		t.Fatalf("request = %s %+v, want the project in the path and the body, with the reason", escapedPath, got)
	}

	output := requireCLITestCommandOutputContains(t, "project delete --json", func() error { return projectCommand(append(args, "--json")) })
	var document map[string]any
	if err := json.Unmarshal([]byte(output), &document); err != nil {
		t.Fatalf("--json output is not one JSON document: %v\n%s", err, output)
	}
	want := map[string]any{"project_id": "owner/repo", "deleted": true, "deleted_at": "2026-12-20T04:05:06Z", "deleted_secrets": float64(2), "purged_cache_lanes": float64(3)}
	if len(document) != len(want) {
		t.Fatalf("--json output = %v, want exactly %v", document, want)
	}
	for key, value := range want {
		if document[key] != value {
			t.Errorf("--json %s = %v, want %v", key, document[key], value)
		}
	}
	if got.Reason != "" {
		t.Fatalf("reason without --reason = %q, want none", got.Reason)
	}

	alreadyDeleted.Store(true)
	output = requireCLITestCommandOutputContains(t, "project delete again", func() error { return projectCommand(args) },
		"project owner/repo was already deleted at 2026-12-20T04:05:06Z")
	if strings.Contains(output, "deleted project") {
		t.Fatalf("repeat deletion claimed a new deletion:\n%s", output)
	}
	output = requireCLITestCommandOutputContains(t, "project delete again --json", func() error { return projectCommand(append(args, "--json")) })
	if err := json.Unmarshal([]byte(output), &document); err != nil || document["deleted"] != false {
		t.Fatalf("repeat --json output = %s (%v), want deleted false", output, err)
	}
}

func TestProjectDeleteReportsCodedRefusals(t *testing.T) {
	for _, test := range []struct {
		code           string
		status         int
		classification string
	}{
		{"project_has_active_work", http.StatusConflict, preflightapi.ClassificationStateConflict},
		{"project_deleted", http.StatusGone, preflightapi.ClassificationPreconditionFailed},
		{"not_found", http.StatusNotFound, preflightapi.ClassificationConfigInvalid},
		{"auth_scope_required", http.StatusForbidden, preflightapi.ClassificationAuthForbidden},
	} {
		t.Run(test.code, func(t *testing.T) {
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				writeCLITestJSON(w, test.status, map[string]string{"code": test.code, "error": "refused: " + test.code})
			}))
			defer server.Close()
			output, err := captureStdoutForCLITest(t, func() error {
				return projectCommand([]string{"delete", "--api-url", server.URL, "--token", "pfl_story", "--project", "proj_story", "--confirm", "proj_story", "--json"})
			})
			if err == nil || output != "" {
				t.Fatalf("refused deletion = %v with output %q, want an error and no result", err, output)
			}
			normalized := normalizeCLIError(err)
			if normalized.Code != test.code || normalized.Classification != test.classification || normalized.Retryable || !strings.Contains(normalized.Message, "refused: "+test.code) {
				t.Fatalf("refused deletion = %+v, want %s classified %s and not retryable", normalized, test.code, test.classification)
			}
		})
	}
	args := []string{"project", "delete", "--project", "proj_story", "--confirm", "proj_story", "--json"}
	if !invocationRequestsStructuredOutput(args) || invocationCommand(args) != "project delete" {
		t.Fatalf("project delete --json: structured=%v command=%q, want a structured error for \"project delete\"", invocationRequestsStructuredOutput(args), invocationCommand(args))
	}
	if invocationRequestsStructuredOutput([]string{"project", "set", "--json"}) {
		t.Fatal("project set gained structured output")
	}
}

func TestProjectDeleteIsInUsage(t *testing.T) {
	full, _ := captureStderrForCLITest(t, func() error { return run([]string{"help", "--all"}) })
	requireCLITestOutputContains(t, full, "readyci project delete --project PROJECT --confirm PROJECT [--reason TEXT] [--json]")
	_, err := captureStderrForCLITest(t, func() error { return projectCommand(nil) })
	if err == nil || !strings.Contains(err.Error(), "readyci project <get|set|policy|delete>") {
		t.Fatalf("project usage = %v, want delete listed", err)
	}
}
