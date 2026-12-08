package main

import (
	"strings"
	"testing"

	"github.com/DeanStr/readyci-cli/pkg/preflightapi"
)

func TestLocalPreparationFailureClassification(t *testing.T) {
	for _, tc := range []struct {
		name, output, classification, action string
		retryable                            bool
		// primaryFile is set only for a repository code failure.
		primaryFile string
	}{
		{
			name: "generic preparation exit one", output: "eng/bootstrap.py:42: setup failed before dependencies were ready\n",
			classification: preflightapi.ClassificationEnvironmentSetupFailed, action: preflightapi.AgentActionReportSetup,
		},
		{
			name: "ubuntu apt HTTP 503", output: "E: Failed to fetch http://archive.ubuntu.com/ubuntu/pool/main/p/python3/python3.deb  503 Service Unavailable [IP: 185.125.190.83 80]\n",
			classification: preflightapi.ClassificationDependencyDownloadFailed, action: preflightapi.AgentActionRetry, retryable: true,
		},
		{
			name: "ubuntu apt split status", output: "Err:1 http://archive.ubuntu.com/ubuntu noble/main amd64 python3\n  503 Service Unavailable\n",
			classification: preflightapi.ClassificationDependencyDownloadFailed, action: preflightapi.AgentActionRetry, retryable: true,
		},
		{
			name: "curl HTTP 503", output: "curl: (22) The requested URL returned error: 503\n",
			classification: preflightapi.ClassificationDependencyDownloadFailed, action: preflightapi.AgentActionRetry, retryable: true,
		},
		{
			name: "Go compiler error", output: "# example.com/app\n./internal/app/main.go:12:5: cannot use v (variable of type int) as string value in assignment\n",
			classification: preflightapi.ClassificationBuildFailed, action: preflightapi.AgentActionFixCode,
		},
		{
			name: "dependency Go compiler error", output: "# example.com/dep\n/cache/go/pkg/mod/example.com/dep@v1.0.0/dep.go:3:4: cannot use x (variable of type int) as string value in return statement\n",
			classification: preflightapi.ClassificationEnvironmentSetupFailed, action: preflightapi.AgentActionReportSetup,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			exit := 1
			events := []preflightapi.RunEvent{
				{ID: 10, Type: preflightapi.EventCommandStarted},
				{ID: 11, Type: preflightapi.EventStderr, Phase: "prepare", Step: "dependencies", Data: tc.output},
				{ID: 12, Type: preflightapi.EventCommandExited, Phase: "prepare", Step: "dependencies", ExitCode: &exit},
			}
			got := localAnalyzeRunFailureWithNetworkMode(preflightapi.StatusFailed, "prepare_dependencies; python -m pytest tests", &exit, events, "", "allowlist")
			if got.Classification != tc.classification || got.AgentAction != tc.action || got.Retryable != tc.retryable {
				t.Fatalf("analysis = %+v, want %s/%s retryable=%t", got, tc.classification, tc.action, tc.retryable)
			}
			if got.PrimaryFile != tc.primaryFile {
				t.Fatalf("primary file = %q, want %q: %+v", got.PrimaryFile, tc.primaryFile, got)
			}
			if len(got.Evidence) == 0 || got.Evidence[0].EventID != 11 {
				t.Fatalf("missing preparation event evidence: %+v", got.Evidence)
			}
		})
	}
}

func TestLocalPreparationFailureDoesNotOverrideCommandAssertions(t *testing.T) {
	for _, tc := range []struct {
		name, preparation, service string
		exit                       int
	}{
		{name: "actual assertion mentions HTTP 503", exit: 1},
		{name: "recovered preparation warning", preparation: "warning: optional preparation probe unavailable; continuing\n", exit: 1},
		{name: "recovered preparation HTTP 503", preparation: "curl: (22) The requested URL returned error: 503\n", exit: 1},
		{name: "recovered Meson diagnostic", preparation: "meson-python: error: meson executable \"meson\" not found\n", exit: 78},
		{name: "recovered runtime marker", preparation: preflightapi.RuntimePreparationFailureMarker + "\n", exit: 78},
		{name: "service HTTP 503", service: "curl: (22) The requested URL returned error: 503\n", exit: 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			events := []preflightapi.RunEvent{{ID: 20, Type: preflightapi.EventCommandStarted}}
			if tc.preparation != "" {
				events = append(events, preflightapi.RunEvent{ID: 21, Type: preflightapi.EventStderr, Phase: "prepare", Step: "dependencies", Data: tc.preparation})
			}
			events = append(events, preflightapi.RunEvent{
				ID: 22, Type: preflightapi.EventStderr, Phase: "command", Step: "tests",
				Data: "tests/test_registry.py:51: AssertionError: expected HTTP 503 Service Unavailable, got HTTP 200\n",
			})
			if tc.service != "" {
				events = append(events, preflightapi.RunEvent{ID: 23, Type: preflightapi.EventStderr, Phase: "prepare", Service: "mirror", Data: tc.service})
			}
			events = append(events, preflightapi.RunEvent{ID: 24, Type: preflightapi.EventCommandExited, Phase: "command", Step: "tests", ExitCode: &tc.exit})
			got := localAnalyzeRunFailureWithNetworkMode(preflightapi.StatusFailed, "python -m pytest tests", &tc.exit, events, "", "allowlist")
			if got.Classification != preflightapi.ClassificationTestFailed || got.AgentAction != preflightapi.AgentActionFixCode || got.Retryable {
				t.Fatalf("earlier preparation or service output replaced the actual assertion: %+v", got)
			}
			if strings.Contains(got.Summary, "Preparation failed") || strings.Contains(got.Summary, "runtime preparation failed") {
				t.Fatalf("summary revived recovered preparation: %q", got.Summary)
			}
		})
	}
}

func TestLocalPreparationFailureDoesNotResurrectEarlierScope(t *testing.T) {
	for _, phase := range []string{"always", "post"} {
		t.Run(phase, func(t *testing.T) {
			exit := 1
			events := []preflightapi.RunEvent{
				{ID: 30, Type: preflightapi.EventCommandStarted},
				{ID: 31, Type: preflightapi.EventStderr, Phase: "prepare", Step: "dependencies", Data: "curl: (22) The requested URL returned error: 503\n"},
				{ID: 32, Type: preflightapi.EventStderr, Phase: phase, Step: "cleanup", Data: "cleanup completed\n"},
				{ID: 33, Type: preflightapi.EventCommandExited, ExitCode: &exit},
			}
			got := localAnalyzeRunFailureWithNetworkMode(preflightapi.StatusFailed, "python -m pytest tests", &exit, events, "", "allowlist")
			if got.Classification != preflightapi.ClassificationTestFailed || got.Retryable || got.AgentAction != preflightapi.AgentActionFixCode {
				t.Fatalf("later %s scope revived an earlier preparation failure: %+v", phase, got)
			}
		})
	}
}

func TestLocalPreparationFailurePreservesAuthoritativeOutcomes(t *testing.T) {
	for _, tc := range []struct{ name, status, reason, classification string }{
		{"success", preflightapi.StatusSucceeded, "", preflightapi.ClassificationSuccess},
		{"cancelled", preflightapi.StatusCancelled, "", preflightapi.ClassificationCancelled},
		{"timeout", preflightapi.StatusTimedOut, "", preflightapi.ClassificationTimeout},
		{"denied", preflightapi.StatusDenied, "", preflightapi.ClassificationPolicyDenied},
		{"containment failure", preflightapi.StatusFailed, "firecracker shutdown failed: remove firecracker cgroup: device or resource busy", preflightapi.ClassificationWorkerInternalError},
	} {
		t.Run(tc.name, func(t *testing.T) {
			exit := 1
			events := []preflightapi.RunEvent{
				{Type: preflightapi.EventCommandStarted},
				{Type: preflightapi.EventStderr, Phase: "prepare", Data: "E: Failed to fetch http://archive.ubuntu.com/ubuntu/package.deb 503 Service Unavailable\n"},
				{Type: preflightapi.EventCommandExited, ExitCode: &exit},
			}
			got := localAnalyzeRunFailureWithNetworkMode(tc.status, "python -m pytest tests", &exit, events, tc.reason, "allowlist")
			if got.Classification != tc.classification {
				t.Fatalf("preparation replaced authoritative %s: %+v", tc.name, got)
			}
		})
	}
}

func TestLocalPreparationFailurePreservesPrimaryArtifactReason(t *testing.T) {
	exit := 1
	events := []preflightapi.RunEvent{{
		ID: 41, Type: preflightapi.EventStderr, Phase: "prepare",
		Data: "curl: (22) The requested URL returned error: 503\n",
	}}
	// Without a recorded nonzero command exit, a worker's primary artifact
	// failure cannot be downgraded to a secondary delivery diagnostic.
	got := localAnalyzeRunFailureWithNetworkMode(preflightapi.StatusFailed, "python -m pytest tests", &exit, events, "artifact upload failed: put artifacts: 503 unavailable", "allowlist")
	if got.Classification != preflightapi.ClassificationSyncFailed || got.AgentAction != preflightapi.AgentActionRetry {
		t.Fatalf("preparation output replaced the worker's primary artifact failure: %+v", got)
	}
}

func TestLocalPreparationFailureNetworkPolicy(t *testing.T) {
	for _, tc := range []struct {
		name, network, output, classification, action string
		retryable                                     bool
	}{
		{
			name: "DNS with network none", network: "none", output: "curl: (6) Could not resolve host: archive.ubuntu.com\n",
			classification: preflightapi.ClassificationNetworkNotAllowed, action: preflightapi.AgentActionReportSetup,
		},
		{
			name: "HTTP 503 with network none", network: "none", output: "curl: (22) The requested URL returned error: 503\n",
			classification: preflightapi.ClassificationDependencyDownloadFailed, action: preflightapi.AgentActionRetry, retryable: true,
		},
		{
			name: "DNS with default network", network: "default", output: "curl: (6) Could not resolve host: archive.ubuntu.com\n",
			classification: preflightapi.ClassificationDependencyDownloadFailed, action: preflightapi.AgentActionRetry, retryable: true,
		},
		{
			name: "DNS without network metadata", output: "curl: (6) Could not resolve host: archive.ubuntu.com\n",
			classification: preflightapi.ClassificationDependencyDownloadFailed, action: preflightapi.AgentActionRetry, retryable: true,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			exit := 1
			events := []preflightapi.RunEvent{
				{ID: 50, Type: preflightapi.EventCommandStarted},
				{ID: 51, Type: preflightapi.EventStderr, Phase: "prepare", Step: "dependencies", Data: tc.output},
				{ID: 52, Type: preflightapi.EventCommandExited, Phase: "prepare", Step: "dependencies", ExitCode: &exit},
			}
			got := localAnalyzeRunFailureWithNetworkMode(preflightapi.StatusFailed, "prepare_dependencies; python -m pytest tests", &exit, events, "", tc.network)
			if got.Classification != tc.classification || got.AgentAction != tc.action || got.Retryable != tc.retryable || got.PrimaryFile != "" {
				t.Fatalf("analysis = %+v, want %s/%s retryable=%t without a primary file", got, tc.classification, tc.action, tc.retryable)
			}
			if len(got.Evidence) == 0 || got.Evidence[0].EventID != 51 {
				t.Fatalf("missing observed download evidence: %+v", got.Evidence)
			}
		})
	}
}

func TestLocalPreparationFailureRequiresObservedFailedPreparation(t *testing.T) {
	for _, tc := range []struct {
		name   string
		events []preflightapi.RunEvent
	}{
		{
			name: "blank command newline changes scope",
			events: []preflightapi.RunEvent{
				{ID: 61, Type: preflightapi.EventStderr, Phase: "prepare", Data: "curl: (22) The requested URL returned error: 503\n"},
				{ID: 62, Type: preflightapi.EventStdout, Phase: "command", Data: "\n"},
			},
		},
		{
			name: "successful preparation then silent exit",
			events: []preflightapi.RunEvent{
				{ID: 61, Type: preflightapi.EventStdout, Phase: "prepare", Data: "Dependencies installed successfully\n"},
			},
		},
		{name: "prepare phase without diagnostic", events: []preflightapi.RunEvent{{ID: 61, Type: preflightapi.EventStdout, Phase: "prepare", Data: "\n"}}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			exit := 1
			events := append([]preflightapi.RunEvent{{ID: 60, Type: preflightapi.EventCommandStarted}}, tc.events...)
			events = append(events, preflightapi.RunEvent{ID: 63, Type: preflightapi.EventCommandExited, ExitCode: &exit})
			got := localAnalyzeRunFailureWithNetworkMode(preflightapi.StatusFailed, "python -m pytest tests", &exit, events, "", "allowlist")
			if got.Classification != preflightapi.ClassificationTestFailed || got.AgentAction != preflightapi.AgentActionFixCode || got.Retryable {
				t.Fatalf("incomplete output established a preparation cause: %+v", got)
			}
			if strings.Contains(got.Summary, "Preparation output reports a failure") || strings.Contains(got.Summary, "Dependency download failed during preparation") {
				t.Fatalf("summary claimed an unestablished preparation cause: %q", got.Summary)
			}
		})
	}
}

func TestLocalPreparationRetainsRepositoryCodeFailures(t *testing.T) {
	for _, tc := range []struct {
		name, output, classification, action, primaryFile string
	}{
		{"TypeScript build", "src/app.ts:12:7 - error TS2322: Type 'string' is not assignable to type 'number'.\n", preflightapi.ClassificationTypecheckFailed, preflightapi.AgentActionFixCode, "src/app.ts"},
		{"TypeScript nonpretty build", "src/app.ts(12,7): error TS2322: Type 'string' is not assignable to type 'number'.\n", preflightapi.ClassificationTypecheckFailed, preflightapi.AgentActionFixCode, "src/app.ts"},
		{"dependency TypeScript postinstall", "npm ci\nnode_modules/some-package/src/index.ts:12:7 - error TS2322: Type 'string' is not assignable to type 'number'.\n", preflightapi.ClassificationEnvironmentSetupFailed, preflightapi.AgentActionReportSetup, ""},
		{"dependency TypeScript nonpretty postinstall", "node_modules/some-package/src/index.ts(12,7): error TS2322: Type 'string' is not assignable to type 'number'.\n", preflightapi.ClassificationEnvironmentSetupFailed, preflightapi.AgentActionReportSetup, ""},
		{"dependency Python typecheck", ".venv/lib/python3.12/site-packages/pkg/mod.pyi:12: error: Incompatible types in assignment [assignment]\n", preflightapi.ClassificationEnvironmentSetupFailed, preflightapi.AgentActionReportSetup, ""},
		{"unattributed type diagnostic", "error TS2322: Type 'string' is not assignable to type 'number'.\n", preflightapi.ClassificationEnvironmentSetupFailed, preflightapi.AgentActionReportSetup, ""},
		{"Jest summary", "FAIL src/sum.test.js\nTests:       1 failed, 4 passed, 5 total\n", preflightapi.ClassificationTestFailed, preflightapi.AgentActionFixCode, ""},
		{"pytest failure", "FAILED tests/test_codegen.py::test_render - AssertionError: expected header\n", preflightapi.ClassificationTestFailed, preflightapi.AgentActionFixCode, "tests/test_codegen.py"},
		{"repository compiler error", "src/native/ext.c:12:5: error: unknown type name 'widget_t'\nerror: compilation failed\n", preflightapi.ClassificationBuildFailed, preflightapi.AgentActionFixCode, "src/native/ext.c"},
		{"repository lint error", "src/app.js:3:1: error: Unexpected var no-var\neslint: lint failed\n", preflightapi.ClassificationLintFailed, preflightapi.AgentActionFixCode, "src/app.js"},
		{"dependency compiler error", "/tmp/pip-install-x1/numpy/src/x.c:1:1: error: unknown type name 'npy'\nerror: compilation failed\n", preflightapi.ClassificationEnvironmentSetupFailed, preflightapi.AgentActionReportSetup, ""},
		{"installed dependency lint mention", "npm error eslint@9.1.0 postinstall failed\nnode_modules/eslint/bin/eslint.js:3:1: error\n", preflightapi.ClassificationEnvironmentSetupFailed, preflightapi.AgentActionReportSetup, ""},
		{"installer names test runner", "ERROR: Could not find a version that satisfies the requirement pytest-cov==99 (from versions: none)\n", preflightapi.ClassificationEnvironmentSetupFailed, preflightapi.AgentActionReportSetup, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			exit := 1
			events := []preflightapi.RunEvent{
				{ID: 10, Type: preflightapi.EventCommandStarted},
				{ID: 11, Type: preflightapi.EventStderr, Phase: "prepare", Step: "build", Data: tc.output},
				{ID: 12, Type: preflightapi.EventCommandExited, Phase: "prepare", Step: "build", ExitCode: &exit},
			}
			got := localAnalyzeRunFailureWithNetworkMode(preflightapi.StatusFailed, "npm run build && npm test", &exit, events, "", "allowlist")
			if got.Classification != tc.classification || got.AgentAction != tc.action {
				t.Fatalf("analysis=%+v, want %s/%s", got, tc.classification, tc.action)
			}
			if got.PrimaryFile != tc.primaryFile {
				t.Fatalf("primary file=%q, want %q", got.PrimaryFile, tc.primaryFile)
			}
		})
	}
}

func TestLocalIncompleteArtifactCollectionRequestsReducedScope(t *testing.T) {
	exit := 0
	reason := "artifact upload failed: artifact collection incomplete: retained 2 of 9 selected files; 7 omitted (1 report candidates); inspect .readyci/artifact-retention.json"
	events := []preflightapi.RunEvent{
		{ID: 1, Type: preflightapi.EventStdout, Phase: "command", Data: "ok\n"},
		{ID: 2, Type: preflightapi.EventCommandExited, ExitCode: &exit},
	}
	got := localAnalyzeRunFailureWithNetworkMode(preflightapi.StatusFailed, "go test ./...", &exit, events, reason, "")
	if got.Classification != preflightapi.ClassificationArtifactLimitExceeded || got.AgentAction != preflightapi.AgentActionReduceScope || got.Retryable {
		t.Fatalf("incomplete artifact collection analysis=%+v, want artifact_limit_exceeded/reduce_scope", got)
	}
}

func TestLocalPreparationFailureIgnoresWrapperDiagnosticsAfterFailureMarker(t *testing.T) {
	exit := 1
	events := []preflightapi.RunEvent{
		{ID: 10, Type: preflightapi.EventCommandStarted},
		{ID: 11, Type: preflightapi.EventStderr, Phase: "prepare", Data: "ReadyCI worker image is missing required offline Testcontainers image: postgres:16-alpine\n"},
		{ID: 12, Type: preflightapi.EventStderr, Phase: "prepare", Message: preflightapi.CommandFailureScopeMessage, ExitCode: &exit},
		{ID: 13, Type: preflightapi.EventStderr, Phase: "prepare", Data: "readyci: cache top-level usage:\n357M\t/cache/failed-runs\n"},
		{ID: 14, Type: preflightapi.EventCommandExited, ExitCode: &exit},
	}
	got := localAnalyzeRunFailureWithNetworkMode(preflightapi.StatusFailed, "./scripts/npc-regression.sh", &exit, events, "", "none")
	if got.Classification != preflightapi.ClassificationEnvironmentSetupFailed || !strings.Contains(got.Summary, "postgres:16-alpine") || strings.Contains(got.Summary, "failed-runs") {
		t.Fatalf("analysis=%+v, want the repository's preparation error", got)
	}
}

func TestLocalPreparationFailureWithoutDiagnosticRemainsEnvironmentSetup(t *testing.T) {
	exit := 1
	events := []preflightapi.RunEvent{
		{ID: 10, Type: preflightapi.EventCommandStarted},
		{ID: 11, Type: preflightapi.EventStderr, Phase: "prepare", Message: preflightapi.CommandFailureScopeMessage, ExitCode: &exit},
		{ID: 12, Type: preflightapi.EventStderr, Phase: "prepare", Data: "readyci: cache top-level usage:\n357M\t/cache/failed-runs\n"},
		{ID: 13, Type: preflightapi.EventCommandExited, ExitCode: &exit},
	}
	got := localAnalyzeRunFailureWithNetworkMode(preflightapi.StatusFailed, "go test ./...", &exit, events, "", "none")
	if got.Classification != preflightapi.ClassificationEnvironmentSetupFailed || got.Summary != "A preparation command failed without a recognizable error message." {
		t.Fatalf("analysis=%+v, want an environment setup failure without a diagnostic", got)
	}
	if len(got.Evidence) != 1 || got.Evidence[0].EventID != 11 {
		t.Fatalf("evidence=%+v, want the failure marker", got.Evidence)
	}
}

func TestLocalPreparationWithoutDiagnosticKeepsSpecificDiagnoses(t *testing.T) {
	exit := 1
	for _, tc := range []struct {
		name, command, printed, classification, summary string
	}{
		{"go.mod needs updates", "go test ./...", "go: updates to go.mod needed; to update it:\n\tgo mod tidy\n",
			preflightapi.ClassificationDependencySetupFailed, ""},
		{"missing variable before a build", "make build", "DATABASE_URL must be set\n",
			preflightapi.ClassificationEnvironmentSetupFailed, "A preparation command failed: required environment variable DATABASE_URL is not configured."},
	} {
		t.Run(tc.name, func(t *testing.T) {
			events := []preflightapi.RunEvent{
				{ID: 10, Type: preflightapi.EventCommandStarted},
				{ID: 11, Type: preflightapi.EventStderr, Phase: "prepare", Data: tc.printed},
				{ID: 12, Type: preflightapi.EventStderr, Phase: "prepare", Message: preflightapi.CommandFailureScopeMessage, ExitCode: &exit},
				{ID: 13, Type: preflightapi.EventStderr, Phase: "prepare", Data: "readyci: cache top-level usage:\n357M\t/cache/failed-runs\n"},
				{ID: 14, Type: preflightapi.EventCommandExited, ExitCode: &exit},
			}
			got := localAnalyzeRunFailureWithNetworkMode(preflightapi.StatusFailed, tc.command, &exit, events, "", "none")
			if got.Classification != tc.classification || tc.summary != "" && got.Summary != tc.summary || strings.Contains(got.Summary, "failed-runs") {
				t.Fatalf("analysis=%+v, want %s %q", got, tc.classification, tc.summary)
			}
		})
	}
}

func TestLocalPreparationWithoutDiagnosticIgnoresUnexecutedCommand(t *testing.T) {
	exit := 1
	events := []preflightapi.RunEvent{
		{ID: 10, Type: preflightapi.EventCommandStarted},
		{ID: 11, Type: preflightapi.EventStderr, Phase: "prepare", Message: preflightapi.CommandFailureScopeMessage, ExitCode: &exit},
		{ID: 12, Type: preflightapi.EventStderr, Phase: "prepare", Data: "readyci: retained failed workspace at /cache/failed-runs/run_x/workspace.tar.gz\n"},
		{ID: 13, Type: preflightapi.EventCommandExited, ExitCode: &exit},
	}
	for _, command := range []string{"go test ./...", "echo 'starting dependency download'; npm ci", "pnpm lint", "tsc --noEmit"} {
		t.Run(command, func(t *testing.T) {
			got := localAnalyzeRunFailureWithNetworkMode(preflightapi.StatusFailed, command, &exit, events, "", "none")
			if got.Classification != preflightapi.ClassificationEnvironmentSetupFailed || got.Summary != "A preparation command failed without a recognizable error message." {
				t.Fatalf("analysis=%s %q, want the preparation fallback", got.Classification, got.Summary)
			}
		})
	}
}

func TestLocalPreparationClassificationIgnoresWrapperCleanupFailures(t *testing.T) {
	exit := 1
	events := []preflightapi.RunEvent{
		{ID: 10, Type: preflightapi.EventCommandStarted},
		{ID: 11, Type: preflightapi.EventStderr, Phase: "prepare", Data: "ReadyCI worker image is missing required offline Testcontainers image: postgres:16-alpine\n"},
		{ID: 12, Type: preflightapi.EventStderr, Phase: "prepare", Message: preflightapi.CommandFailureScopeMessage, ExitCode: &exit},
		{ID: 13, Type: preflightapi.EventStderr, Phase: "prepare", Data: "mkdir: cannot create directory '/cache/failed-runs/run_x': No space left on device\n"},
		{ID: 14, Type: preflightapi.EventStderr, Phase: "prepare", Data: "Filesystem      Size  Used Avail Use% Mounted on\n/dev/vdb         30G   30G     0 100% /cache\n"},
		{ID: 15, Type: preflightapi.EventCommandExited, ExitCode: &exit},
	}
	got := localAnalyzeRunFailureWithNetworkMode(preflightapi.StatusFailed, "go test ./...", &exit, events, "", "none")
	if got.Classification != preflightapi.ClassificationEnvironmentSetupFailed || !strings.Contains(got.Summary, "postgres:16-alpine") {
		t.Fatalf("analysis=%+v, want the missing image as environment setup", got)
	}
}

func TestLocalPreparationWithoutDiagnosticKeepsCodeFailurePastOutputLimit(t *testing.T) {
	exit := 1
	events := []preflightapi.RunEvent{
		{ID: 10, Type: preflightapi.EventCommandStarted},
		{ID: 11, Type: preflightapi.EventStdout, Phase: "prepare", Data: strings.Repeat("progress: generating sources\n", (1<<20)/29+1)},
		{ID: 12, Type: preflightapi.EventStderr, Phase: "prepare", Data: "src/widget.go:7:9: undefined: Foo\n"},
		{ID: 13, Type: preflightapi.EventStderr, Phase: "prepare", Message: preflightapi.CommandFailureScopeMessage, ExitCode: &exit},
		{ID: 14, Type: preflightapi.EventCommandExited, ExitCode: &exit},
	}
	got := localAnalyzeRunFailureWithNetworkMode(preflightapi.StatusFailed, "go test ./...", &exit, events, "", "none")
	if got.Classification != preflightapi.ClassificationBuildFailed {
		t.Fatalf("analysis=%+v, want build_failed past the detector's output limit", got)
	}
}

func TestLocalPreparationWithoutDiagnosticIgnoresWrapperUsageListing(t *testing.T) {
	exit := 1
	events := []preflightapi.RunEvent{
		{ID: 10, Type: preflightapi.EventCommandStarted},
		{ID: 11, Type: preflightapi.EventStderr, Phase: "prepare", Message: preflightapi.CommandFailureScopeMessage, ExitCode: &exit},
		{ID: 12, Type: preflightapi.EventStderr, Phase: "prepare", Data: "readyci: cache top-level usage:\n12K\t/cache/paths/artifact bundle too large\n"},
		{ID: 13, Type: preflightapi.EventCommandExited, ExitCode: &exit},
	}
	got := localAnalyzeRunFailureWithNetworkMode(preflightapi.StatusFailed, "go test ./...", &exit, events, "", "none")
	if got.Classification != preflightapi.ClassificationEnvironmentSetupFailed {
		t.Fatalf("analysis=%+v, want environment_setup_failed", got)
	}
}

func TestLocalPreparationWithoutDiagnosticIgnoresWrapperVariableText(t *testing.T) {
	exit := 1
	events := []preflightapi.RunEvent{
		{ID: 10, Type: preflightapi.EventCommandStarted},
		{ID: 11, Type: preflightapi.EventStderr, Phase: "prepare", Message: preflightapi.CommandFailureScopeMessage, ExitCode: &exit},
		{ID: 12, Type: preflightapi.EventStderr, Phase: "prepare", Data: "readyci: cache top-level usage:\n12K\t/cache/paths/note: DATABASE_URL must be set\n"},
		{ID: 13, Type: preflightapi.EventCommandExited, ExitCode: &exit},
	}
	got := localAnalyzeRunFailureWithNetworkMode(preflightapi.StatusFailed, "make build", &exit, events, "", "none")
	if got.Classification != preflightapi.ClassificationEnvironmentSetupFailed || got.Summary != "A preparation command failed without a recognizable error message." {
		t.Fatalf("analysis=%+v, want the no-diagnostic fallback", got)
	}
}

// A claim requeued after a failure marker starts a new invocation: its own
// preparation output is not the earlier attempt's wrapper report.
func TestLocalPreparationWithoutDiagnosticReadsTheFinalInvocation(t *testing.T) {
	exit := 1
	events := []preflightapi.RunEvent{
		{ID: 10, Type: preflightapi.EventCommandStarted},
		{ID: 11, Type: preflightapi.EventStderr, Phase: "prepare", Message: preflightapi.CommandFailureScopeMessage, ExitCode: &exit},
		{ID: 12, Type: preflightapi.EventCommandStarted},
		{ID: 13, Type: preflightapi.EventStderr, Phase: "prepare", Data: "DATABASE_URL must be set\n"},
		{ID: 14, Type: preflightapi.EventStderr, Phase: "prepare", Message: preflightapi.CommandFailureScopeMessage, ExitCode: &exit},
		{ID: 15, Type: preflightapi.EventCommandExited, ExitCode: &exit},
	}
	got := localAnalyzeRunFailureWithNetworkMode(preflightapi.StatusFailed, "make build", &exit, events, "", "none")
	if got.Summary != "A preparation command failed: required environment variable DATABASE_URL is not configured." {
		t.Fatalf("analysis=%+v, want the final invocation's missing variable", got)
	}
}

// Past the detector's output limit, an attributed lint error still names the
// code, as it does when the bounded preparation pass sees it.
func TestLocalPreparationWithoutDiagnosticKeepsLintFailurePastOutputLimit(t *testing.T) {
	exit := 1
	events := []preflightapi.RunEvent{
		{ID: 10, Type: preflightapi.EventCommandStarted},
		{ID: 11, Type: preflightapi.EventStdout, Phase: "prepare", Data: strings.Repeat("progress: generating sources\n", (1<<20)/29+1)},
		{ID: 12, Type: preflightapi.EventStdout, Phase: "prepare", Data: "> eslint --format compact src\n\nsrc/app.ts: line 3, col 7, Error - 'unused' is assigned a value but never used (no-unused-vars)\nsrc/app.ts:3:7: 'unused' is assigned a value but never used [Error/no-unused-vars]\n"},
		{ID: 13, Type: preflightapi.EventStderr, Phase: "prepare", Message: preflightapi.CommandFailureScopeMessage, ExitCode: &exit},
		{ID: 14, Type: preflightapi.EventCommandExited, ExitCode: &exit},
	}
	got := localAnalyzeRunFailureWithNetworkMode(preflightapi.StatusFailed, "go test ./...", &exit, events, "", "none")
	if got.Classification != preflightapi.ClassificationLintFailed {
		t.Fatalf("analysis=%s %q file=%q, want lint_failed past the output limit", got.Classification, got.Summary, got.PrimaryFile)
	}
}

func TestLocalPreparationWithoutDiagnosticIgnoresCleanupTestFailures(t *testing.T) {
	exit := 1
	events := []preflightapi.RunEvent{
		{ID: 10, Type: preflightapi.EventCommandStarted},
		{ID: 11, Type: preflightapi.EventStderr, Phase: "prepare", Message: preflightapi.CommandFailureScopeMessage, ExitCode: &exit},
		{ID: 12, Type: preflightapi.EventStdout, Phase: "command", Step: "cleanup", Data: "- renders a widget *** FAILED ***\n[ERROR] Failed to execute goal org.scalatest:scalatest-maven-plugin:2.2.0:test (test) on project widget: There are test failures -> [Help 1]\n"},
		{ID: 13, Type: preflightapi.EventCommandExited, ExitCode: &exit},
	}
	got := localAnalyzeRunFailureWithNetworkMode(preflightapi.StatusFailed, "mvn test", &exit, events, "", "none")
	if got.Classification != preflightapi.ClassificationEnvironmentSetupFailed {
		t.Fatalf("analysis=%+v, want the preparation failure", got)
	}
}

func TestLocalPreparationWithoutDiagnosticNamesNoVariableAcrossALogGap(t *testing.T) {
	exit := 1
	events := []preflightapi.RunEvent{
		{ID: 10, Type: preflightapi.EventCommandStarted},
		{ID: 11, Type: preflightapi.EventStderr, Phase: "prepare", Data: "DATABASE_"},
		{ID: 12, Type: preflightapi.EventLogTruncated, Message: "log queue overflowed"},
		{ID: 13, Type: preflightapi.EventStderr, Phase: "prepare", Data: "URL must be set\n"},
		{ID: 14, Type: preflightapi.EventStderr, Phase: "prepare", Message: preflightapi.CommandFailureScopeMessage, ExitCode: &exit},
		{ID: 15, Type: preflightapi.EventCommandExited, ExitCode: &exit},
	}
	got := localAnalyzeRunFailureWithNetworkMode(preflightapi.StatusFailed, "make build", &exit, events, "", "none")
	if got.Classification != preflightapi.ClassificationEnvironmentSetupFailed || strings.Contains(got.Summary, "DATABASE_URL") {
		t.Fatalf("analysis=%+v, want no variable named across the gap", got)
	}
}

func TestLocalPreparationWithoutDiagnosticNamesAnIntactVariableLine(t *testing.T) {
	exit := 1
	events := []preflightapi.RunEvent{
		{ID: 10, Type: preflightapi.EventCommandStarted},
		{ID: 11, Type: preflightapi.EventStderr, Phase: "prepare", Data: "DATABASE_URL must be set\n"},
		{ID: 12, Type: preflightapi.EventStderr, Phase: "prepare", Message: preflightapi.CommandFailureScopeMessage, ExitCode: &exit},
		{ID: 13, Type: preflightapi.EventLogTruncated, Message: "worker log queue full; stdout/stderr truncated"},
		{ID: 14, Type: preflightapi.EventCommandExited, ExitCode: &exit},
	}
	got := localAnalyzeRunFailureWithNetworkMode(preflightapi.StatusFailed, "make build", &exit, events, "", "none")
	if got.Summary != "A preparation command failed: required environment variable DATABASE_URL is not configured." {
		t.Fatalf("analysis=%+v, want the intact variable named after a later gap", got)
	}
}

// Output after preparation's failure marker comes from the wrapper's cleanup
// (or a process the step left behind), not from the failed step. It must not
// attribute a file or turn an unattributed preparation failure into a
// repository failure: the analysis matches the run without it.
func TestLocalPreparationAttributionIgnoresOutputAfterFailureMarker(t *testing.T) {
	code := 1
	events := func(output, later string) []preflightapi.RunEvent {
		events := []preflightapi.RunEvent{
			{ID: 1, RunID: "run_prepare", Type: preflightapi.EventStderr, Phase: "prepare", Data: output},
			{ID: 2, RunID: "run_prepare", Type: preflightapi.EventStderr, Phase: "prepare", Message: preflightapi.CommandFailureScopeMessage, ExitCode: &code},
		}
		if later != "" {
			events = append(events, preflightapi.RunEvent{ID: 3, RunID: "run_prepare", Type: preflightapi.EventStderr, Phase: "prepare", Data: later})
		}
		return append(events, preflightapi.RunEvent{ID: 4, RunID: "run_prepare", Type: preflightapi.EventCommandExited, ExitCode: &code})
	}
	for _, output := range []string{"> app@1.0.0 lint\n> eslint .\n", "src/app.js:3:1: error: Unexpected var no-var\neslint: lint failed\n"} {
		analyze := func(later string) preflightapi.RunFailureAnalysis {
			return localAnalyzeRunFailureWithNetworkMode(preflightapi.StatusFailed, "npm run lint && npm test", &code, events(output, later), "", "none")
		}
		want := analyze("")
		got := analyze("tar: lib/other.js:9: Cannot stat: No such file or directory\n")
		if got.Classification != want.Classification || got.PrimaryFile != want.PrimaryFile || got.Summary != want.Summary || got.AgentAction != want.AgentAction {
			t.Fatalf("%q: later output changed the analysis:\n got %s %q %q %s\nwant %s %q %q %s", output, got.Classification, got.PrimaryFile, got.Summary, got.AgentAction,
				want.Classification, want.PrimaryFile, want.Summary, want.AgentAction)
		}
	}
}

// A compiler diagnostic beyond the detector's output window keeps its code
// classification and source file, and cleanup stderr that arrives before it
// cannot replace them.
func TestLocalPreparationKeepsCompilerDiagnosticBeyondOutputLimit(t *testing.T) {
	code := 1
	progress := strings.Repeat(strings.Repeat("p", 1023)+"\n", 64)
	for _, later := range []string{"", "tar: lib/other.go:9:1: Cannot stat: No such file or directory\n"} {
		var events []preflightapi.RunEvent
		for id := int64(1); id <= 18; id++ {
			events = append(events, preflightapi.RunEvent{ID: id, RunID: "run_prepare", Type: preflightapi.EventStdout, Phase: "prepare", Data: progress})
		}
		events = append(events, preflightapi.RunEvent{ID: 20, RunID: "run_prepare", Type: preflightapi.EventStderr, Phase: "prepare", Message: preflightapi.CommandFailureScopeMessage, ExitCode: &code})
		if later != "" {
			events = append(events, preflightapi.RunEvent{ID: 21, RunID: "run_prepare", Type: preflightapi.EventStderr, Phase: "prepare", Data: later})
		}
		events = append(events,
			preflightapi.RunEvent{ID: 22, RunID: "run_prepare", Type: preflightapi.EventStdout, Phase: "prepare", Data: "./internal/app/main.go:12:5: cannot use v (variable of type int) as string value in assignment\n"},
			preflightapi.RunEvent{ID: 23, RunID: "run_prepare", Type: preflightapi.EventCommandExited, ExitCode: &code})
		got := localAnalyzeRunFailureWithNetworkMode(preflightapi.StatusFailed, "go build ./... && go test ./...", &code, events, "", "none")
		if got.Classification != preflightapi.ClassificationBuildFailed || got.AgentAction != preflightapi.AgentActionFixCode || got.PrimaryFile != "" ||
			!strings.HasPrefix(got.Summary, "./internal/app/main.go:12:5: ") {
			t.Fatalf("later=%q: analysis=%s %s file=%q summary=%q, want build_failed fix_code summarized by the compiler's record", later, got.Classification, got.AgentAction, got.PrimaryFile, got.Summary)
		}
	}
}

// Go compiler records in preparation: a toolchain record, whatever its
// wording, is a code failure summarized by the record, without a primary file;
// optimization notes (-gcflags=-m) share the record format but come from a
// successful build, so a later preparation failure stays a setup failure, as
// does -json build output, which the reader does not decode.
func TestLocalPreparationClassifiesGoCompilerRecords(t *testing.T) {
	code := 1
	notes := "# example.com/app\n./internal/app/main.go:5:6: can inline helper\n./internal/app/main.go:9:13: ... argument does not escape\n"
	for _, tc := range []struct {
		output, classification, action, record string
	}{
		{"src/empty.go:1:1: expected 'package', found 'EOF'\n", preflightapi.ClassificationBuildFailed, preflightapi.AgentActionFixCode, "src/empty.go"},
		{"main.go:3:12: pattern assets/*: no matching files found\n", preflightapi.ClassificationBuildFailed, preflightapi.AgentActionFixCode, "main.go"},
		{"# example.com/app\n./main.go:2:16: newline in string\n", preflightapi.ClassificationBuildFailed, preflightapi.AgentActionFixCode, "./main.go"},
		{"# example.com/app\n./main.go:3:15: constant 256 overflows uint8\n", preflightapi.ClassificationBuildFailed, preflightapi.AgentActionFixCode, "./main.go"},
		{"# example.test/dep\n.gomod/example.test/dep@v1.0.0/dep.go:3:4: undefined: missing\n", preflightapi.ClassificationEnvironmentSetupFailed, preflightapi.AgentActionReportSetup, ""},
		{`{"ImportPath":"example.com/app","Action":"build-output","Output":"# example.com/app\n"}` + "\n" +
			`{"ImportPath":"example.com/app","Action":"build-output","Output":"./widget.go:12:5: cannot use v (variable of type int) as string value in assignment\n"}` + "\n" +
			`{"ImportPath":"example.com/app","Action":"build-fail"}` + "\n",
			preflightapi.ClassificationEnvironmentSetupFailed, preflightapi.AgentActionReportSetup, ""},
		{notes + "DATABASE_URL must be set\n", preflightapi.ClassificationEnvironmentSetupFailed, preflightapi.AgentActionReportSetup, ""},
		{notes + "migration runner exited before applying schema\n", preflightapi.ClassificationEnvironmentSetupFailed, preflightapi.AgentActionReportSetup, ""},
		{notes + "./internal/app/main.go:7:14: \"expected database settings\" escapes to heap\nmigration runner exited before applying schema\n", preflightapi.ClassificationEnvironmentSetupFailed, preflightapi.AgentActionReportSetup, ""},
		{notes + "./internal/app/main.go:14:9: zero-copy string->[]byte conversion\nmigration runner exited before applying schema\n", preflightapi.ClassificationEnvironmentSetupFailed, preflightapi.AgentActionReportSetup, ""},
		{"+ go test ./...\n./internal/app/main.go:12:5: cannot use v (variable of type int) as string value in assignment\n", preflightapi.ClassificationBuildFailed, preflightapi.AgentActionFixCode, "./internal/app/main.go"},
		{"+ go test ./...\n./internal/app/main.go:12:5: cannot use v (variable of type int) as string value in assignment\n--- FAIL: TestValue (0.00s)\n", preflightapi.ClassificationTestFailed, preflightapi.AgentActionFixCode, ""},
		{notes + "./internal/app/main.go:12:5: cannot use v (variable of type int) as string value in assignment\n", preflightapi.ClassificationBuildFailed, preflightapi.AgentActionFixCode, "./internal/app/main.go"},
		{notes + "./internal/app/store.go:12:5: cannot use v (variable of type int) as string value in assignment\n", preflightapi.ClassificationBuildFailed, preflightapi.AgentActionFixCode, "./internal/app/store.go"},
		{notes + "# example.com/app/store\n./internal/store/store.go:7:9: multiple-value f() (value of type (int, error)) in single-value context\n", preflightapi.ClassificationBuildFailed, preflightapi.AgentActionFixCode, "./internal/store/store.go"},
		{"# example.com/app\n./internal/app/main.go:9:13: parameter x leaks to ~r0 with derefs=0:\n./internal/app/main.go:9:13:   flow: ~r0 = x:\n./internal/app/main.go:9:13:     from return x (return) at ./internal/app/main.go:10:2\nmigration runner exited before applying schema\n",
			preflightapi.ClassificationEnvironmentSetupFailed, preflightapi.AgentActionReportSetup, ""},
	} {
		events := []preflightapi.RunEvent{
			{ID: 1, RunID: "run_prepare", Type: preflightapi.EventStderr, Phase: "prepare", Data: tc.output},
			{ID: 2, RunID: "run_prepare", Type: preflightapi.EventStderr, Phase: "prepare", Message: preflightapi.CommandFailureScopeMessage, ExitCode: &code},
			{ID: 3, RunID: "run_prepare", Type: preflightapi.EventCommandExited, ExitCode: &code},
		}
		got := localAnalyzeRunFailureWithNetworkMode(preflightapi.StatusFailed, "go build -gcflags=-m ./... && ./migrate && go test ./...", &code, events, "", "none")
		if got.Classification != tc.classification || got.AgentAction != tc.action ||
			tc.classification != preflightapi.ClassificationTestFailed && got.PrimaryFile != "" ||
			tc.record != "" && !strings.HasPrefix(got.Summary, tc.record+":") {
			t.Fatalf("%q: analysis=%s %s file=%q summary=%q, want %s %s summarized by %q's record", tc.output, got.Classification, got.AgentAction, got.PrimaryFile, got.Summary, tc.classification, tc.action, tc.record)
		}
	}
}

// readyci runs logs --summary names the first project-relative evidence path.
// Cleanup stderr after preparation's failure marker is not evidence of the
// failure, so it cannot become that path, even when the diagnostic arrives
// later, beyond the detector's output window.
func TestRunLogsSummaryKeepsCleanupPathsOutOfPreparationFailures(t *testing.T) {
	code := 1
	progress := strings.Repeat(strings.Repeat("p", 1023)+"\n", 64)
	var events []preflightapi.RunEvent
	for id := int64(1); id <= 18; id++ {
		events = append(events, preflightapi.RunEvent{ID: id, RunID: "run_prepare", Type: preflightapi.EventStdout, Phase: "prepare", Data: progress})
	}
	events = append(events,
		preflightapi.RunEvent{ID: 20, RunID: "run_prepare", Type: preflightapi.EventStderr, Phase: "prepare", Message: preflightapi.CommandFailureScopeMessage, ExitCode: &code},
		preflightapi.RunEvent{ID: 21, RunID: "run_prepare", Type: preflightapi.EventStderr, Phase: "prepare", Data: "tar: lib/other.ts:9: Cannot stat: No such file or directory\n"},
		preflightapi.RunEvent{ID: 22, RunID: "run_prepare", Type: preflightapi.EventStdout, Phase: "prepare", Data: "src/app.ts:12:7 - error TS2322: Type 'string' is not assignable to type 'number'.\n"},
		preflightapi.RunEvent{ID: 23, RunID: "run_prepare", Type: preflightapi.EventCommandExited, ExitCode: &code})
	detail := preflightapi.RunDetail{
		Spec:    preflightapi.RunSpec{RunID: "run_prepare", Command: "npm run build && npm test", NetworkMode: "none"},
		Summary: preflightapi.RunSummary{RunID: "run_prepare", Status: preflightapi.StatusFailed, ExitCode: &code, Classification: preflightapi.ClassificationTypecheckFailed, PrimaryFile: "src/app.ts"},
	}
	report := buildRunLogsFailureSummaryReport(detail, events, false)
	if report.PrimaryFile != "src/app.ts" {
		t.Fatalf("summary named %q, want the diagnostic's src/app.ts", report.PrimaryFile)
	}
	for _, item := range report.Evidence {
		if strings.Contains(item.Text, "lib/other.ts") {
			t.Fatalf("cleanup output is failure evidence: %+v", report.Evidence)
		}
	}
}

// A preparation that runs out of space names the write error, not the last
// line it printed.
func TestLocalPreparationStorageExhaustionNamesTheWriteError(t *testing.T) {
	code := 1
	events := []preflightapi.RunEvent{
		{ID: 1, RunID: "run_prepare", Type: preflightapi.EventStderr, Phase: "prepare", Data: "write output: No space left on device\nCleanup complete\n"},
		{ID: 2, RunID: "run_prepare", Type: preflightapi.EventStderr, Phase: "prepare", Message: preflightapi.CommandFailureScopeMessage, ExitCode: &code},
		{ID: 3, RunID: "run_prepare", Type: preflightapi.EventStderr, Phase: "prepare", Data: "Filesystem      Size  Used Avail Use% Mounted on\n/dev/vdb        20G   20G     0 100% /cache\n"},
		{ID: 4, RunID: "run_prepare", Type: preflightapi.EventCommandExited, ExitCode: &code},
	}
	got := localAnalyzeRunFailureWithNetworkMode(preflightapi.StatusFailed, "make deps && make test", &code, events, "", "none")
	if !strings.Contains(got.Summary, "No space left on device") || len(got.Evidence) == 0 || got.Evidence[0].EventID != 1 || got.Evidence[0].Line != 1 {
		t.Fatalf("analysis=%s summary=%q evidence=%+v, want the write error", got.Classification, got.Summary, got.Evidence)
	}
}

// The summary names the service's file, else the file the local diagnosis
// attributed, never a path that merely appears in evidence, such as an
// optimization note or the record of a Go diagnostic whose working directory
// the log does not record.
func TestRunLogsSummaryPrefersDiagnosedFiles(t *testing.T) {
	code := 1
	goOutput := "# example.com/app/a\ninternal/a/a.go:5:6: can inline helper\n# example.com/app/b\ninternal/b/b.go:7:9: multiple-value f() (value of type (int, error)) in single-value context\n"
	tsOutput := "src/app.ts:12:7 - error TS2322: Type 'string' is not assignable to type 'number'.\n"
	for _, tc := range []struct {
		output, serviceFile string
		truncated           bool
		want                string
	}{
		{goOutput, "internal/c/c.go", false, "internal/c/c.go"},
		{goOutput, "internal/c/c.go", true, "internal/c/c.go"},
		{goOutput, "./internal/c/c.go", false, "./internal/c/c.go"},
		{goOutput, ".github/workflows/build.yml", false, ".github/workflows/build.yml"},
		{goOutput, "/usr/lib/python3.12/importlib/__init__.py", false, ""},
		{goOutput, "", false, ""},
		{tsOutput, "", false, "src/app.ts"},
		{tsOutput, "src/other.ts", false, "src/other.ts"},
	} {
		events := []preflightapi.RunEvent{
			{ID: 1, RunID: "run_prepare", Type: preflightapi.EventStderr, Phase: "prepare", Data: tc.output},
			{ID: 2, RunID: "run_prepare", Type: preflightapi.EventStderr, Phase: "prepare", Message: preflightapi.CommandFailureScopeMessage, ExitCode: &code},
			{ID: 3, RunID: "run_prepare", Type: preflightapi.EventCommandExited, ExitCode: &code},
		}
		detail := preflightapi.RunDetail{
			Spec:    preflightapi.RunSpec{RunID: "run_prepare", Command: "go build -gcflags=-m ./... && go test ./...", NetworkMode: "none"},
			Summary: preflightapi.RunSummary{RunID: "run_prepare", Status: preflightapi.StatusFailed, ExitCode: &code, Classification: preflightapi.ClassificationBuildFailed, PrimaryFile: tc.serviceFile},
		}
		if report := buildRunLogsFailureSummaryReport(detail, events, tc.truncated); report.PrimaryFile != tc.want {
			t.Fatalf("output=%q service=%q truncated=%t: summary named %q, want %q", tc.output, tc.serviceFile, tc.truncated, report.PrimaryFile, tc.want)
		}
	}
}

func TestLocalJobContainerSetupDiagnostic(t *testing.T) {
	message := "readyci job container: image unavailable: ruby@sha256:abc is not in this project's cache"
	command := "bundle exec rake test"
	for _, tc := range []struct {
		name, service, command string
		exit                   int
		observed               bool
		wantSetup              bool
	}{
		{"missing image", "", command, 76, true, true},
		{"service output", "db", command, 76, true, false},
		{"different exit", "", command, 1, true, false},
		{"compiled diagnostic only", "", "echo '" + message + "'; " + command, 76, false, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var events []preflightapi.RunEvent
			if tc.observed {
				events = []preflightapi.RunEvent{{Type: preflightapi.EventStderr, Service: tc.service, Data: message + "\n"}}
			}
			got := localAnalyzeRunFailure(preflightapi.StatusFailed, tc.command, &tc.exit, events, "")
			if (got.Classification == preflightapi.ClassificationEnvironmentSetupFailed) != tc.wantSetup ||
				tc.wantSetup && (got.AgentAction != preflightapi.AgentActionReportSetup || got.Summary != message) {
				t.Fatalf("diagnosis = %+v, want container setup failure %t", got, tc.wantSetup)
			}
		})
	}
}
