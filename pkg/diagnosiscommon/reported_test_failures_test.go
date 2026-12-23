package diagnosiscommon

import (
	"strings"
	"testing"

	"github.com/DeanStr/readyci-cli/pkg/preflightapi"
)

func TestFailedTestRecord(t *testing.T) {
	for line, want := range map[string]bool{
		"not ok 24 - audioCache paths":                             true,
		"    not ok 3 - keeps the newest files":                    true,
		"not ok 7":                                                 true,
		"not ok 2 loads the config":                                true,
		"not ok 4 - flaky upload # TODO fix the race":              false,
		"not ok 5 - windows only # SKIP not on this system":        false,
		"ok 1 - starts":                                            false,
		"# the server is not ok 3 times":                           false,
		"result was not ok because of a timeout":                   false,
		"--- FAIL: TestParse (0.01s)":                              true,
		"    --- FAIL: TestParse/empty_input (0.00s)":              true,
		"--- FAIL: TestParse":                                      false,
		"--- PASS: TestParse (0.01s)":                              false,
		"test parser::tests::reads_header ... FAILED":              true,
		"test src/lib.rs - parse (line 12) ... FAILED":             true,
		"test parser::tests::reads_header ... ok":                  false,
		"test result: FAILED. 0 passed; 1 failed":                  false,
		"FAILED tests/test_api.py::test_login - assert 401 == 200": true,
		"FAILED tests/test_api.py::TestAuth::test_logout":          true,
		"FAILED (failures=1)":                                      false,
		"FAILED to connect":                                        false,
	} {
		if got := FailedTestRecord(line); got != want {
			t.Errorf("FailedTestRecord(%q) = %v, want %v", line, got, want)
		}
	}
}

func reportedFailureTexts(found *ReportedTestFailures) []string {
	if found == nil {
		return nil
	}
	texts := make([]string, 0, len(found.Evidence))
	for _, item := range found.Evidence {
		texts = append(texts, item.Text)
	}
	return texts
}

// The shape of run_a31db9bbacea5966: one subtest of Node's test runner fails,
// between application log lines, long before the totals.
const nodeTestFailure = `TAP version 13
# Subtest: audioCache paths
    # Subtest: deletes one track
    ok 2 - deletes one track
      ---
      duration_ms: 0.971587
      type: 'test'
      ...
    # Subtest: keeps the newest files
    not ok 3 - keeps the newest files
      ---
      duration_ms: 1.687783
      type: 'test'
      location: '/workspace/dist-test/test/unit/audioCache.test.js:40:24'
      failureType: 'testCodeFailure'
      error: |-
        Expected values to be strictly equal:

        1 !== 2

      code: 'ERR_ASSERTION'
      stack: |-
        TestContext.<anonymous> (/workspace/dist-test/test/unit/audioCache.test.js:55:26)
      ...
    1..3
not ok 24 - audioCache paths
  ---
  duration_ms: 5.015477
  type: 'suite'
  location: '/workspace/dist-test/test/unit/audioCache.test.js:12:26'
  failureType: 'subtestsFailed'
  error: '1 subtest failed'
  code: 'ERR_TEST_FAILURE'
  ...
# 2026-12-22T07:35:40.783Z app log: Error: Unable to acquire a connection
ok 25 - waveform
`

func TestReportedTestFailuresFromNodeTestRunner(t *testing.T) {
	exit := 1
	// Chunk boundaries fall inside lines.
	var events []preflightapi.RunEvent
	for offset, id := 0, int64(1); offset < len(nodeTestFailure); offset, id = offset+97, id+1 {
		end := min(offset+97, len(nodeTestFailure))
		events = append(events, preflightapi.RunEvent{ID: id, Type: preflightapi.EventStdout, Phase: "command", Data: nodeTestFailure[offset:end]})
	}
	found := ReportedTestFailuresFromEvents(events, &exit, false)
	// The suite's own result, "not ok 24", reports the same failed test.
	want := []string{
		"not ok 3 - keeps the newest files",
		"location: '/workspace/dist-test/test/unit/audioCache.test.js:40:24'",
		"Expected values to be strictly equal:",
	}
	if got := reportedFailureTexts(found); strings.Join(got, "\n") != strings.Join(want, "\n") {
		t.Fatalf("evidence =\n%s\nwant\n%s", strings.Join(got, "\n"), strings.Join(want, "\n"))
	}
	if found.Count != 1 || found.Summary != "not ok 3 - keeps the newest files" {
		t.Fatalf("count = %d, summary = %q", found.Count, found.Summary)
	}
	if first := found.Evidence[0]; first.EventID == 0 || first.Stream != "stdout" || first.Line == 0 {
		t.Fatalf("record has no location in the log: %+v", first)
	}
}

func TestReportedTestFailuresFromGoRustAndPytest(t *testing.T) {
	exit := 1
	for name, test := range map[string]struct {
		output string
		want   []string
	}{
		"go": {
			output: "=== RUN   TestParse\n--- FAIL: TestParse (0.00s)\n    parse_test.go:14: got 1, want 2\n    parse_test.go:15: input \"x\"\n    parse_test.go:16: third line\nFAIL\nFAIL\texample.com/parse\t0.004s\n",
			want:   []string{"--- FAIL: TestParse (0.00s)", "parse_test.go:14: got 1, want 2", "parse_test.go:15: input \"x\""},
		},
		"go subtest": {
			output: "--- FAIL: TestParse (0.00s)\n    --- FAIL: TestParse/empty (0.00s)\n        parse_test.go:14: got 1, want 2\n    --- FAIL: TestParse/long (0.00s)\n--- FAIL: TestOther (0.00s)\n",
			want:   []string{"--- FAIL: TestParse (0.00s)", "--- FAIL: TestParse/empty (0.00s)", "parse_test.go:14: got 1, want 2", "--- FAIL: TestOther (0.00s)"},
		},
		"tap siblings after a parent": {
			output: "    not ok 1 - a\nnot ok 1 - suite one\nnot ok 2 - plain test\n    not ok 1 - b\n    not ok 2 - c\nnot ok 3 - suite two\n",
			want:   []string{"not ok 1 - a", "not ok 2 - plain test", "not ok 1 - b"},
		},
		"rust": {
			output: "test parser::reads_header ... ok\ntest parser::reads_body ... FAILED\n\nfailures:\n",
			want:   []string{"test parser::reads_body ... FAILED"},
		},
		"pytest": {
			output: "=========== short test summary info ===========\nFAILED tests/test_api.py::test_login - assert 401 == 200\n1 failed, 3 passed in 0.12s\n",
			want:   []string{"FAILED tests/test_api.py::test_login - assert 401 == 200"},
		},
	} {
		found := ReportedTestFailuresFromEvents([]preflightapi.RunEvent{{ID: 9, Type: preflightapi.EventStdout, Phase: "command", Data: test.output}}, &exit, false)
		if got := reportedFailureTexts(found); strings.Join(got, "\n") != strings.Join(test.want, "\n") {
			t.Errorf("%s: evidence = %q, want %q", name, got, test.want)
		}
	}
}

func TestReportedTestFailuresKeepsTheFirstRecordsAndCountsTheRest(t *testing.T) {
	exit := 1
	var output strings.Builder
	for _, name := range []string{"A", "B", "C", "D", "E"} {
		output.WriteString("--- FAIL: Test" + name + " (0.00s)\n")
	}
	found := ReportedTestFailuresFromEvents([]preflightapi.RunEvent{{Type: preflightapi.EventStdout, Phase: "command", Data: output.String()}}, &exit, false)
	if found == nil || found.Count != 5 || len(found.Evidence) != 3 || found.Summary != "--- FAIL: TestA (0.00s) (and 4 more failed tests)" {
		t.Fatalf("found = %+v", found)
	}
}

func TestReportedTestFailuresIgnoresWhatIsNotTheCommandsOwnFailure(t *testing.T) {
	exit, zero := 1, 0
	record := "not ok 1 - starts\n"
	command := preflightapi.RunEvent{Type: preflightapi.EventStdout, Phase: "command", Data: record}
	for name, test := range map[string]struct {
		events  []preflightapi.RunEvent
		exit    *int
		clipped bool
	}{
		"passing run":        {events: []preflightapi.RunEvent{command}, exit: &zero},
		"unknown exit":       {events: []preflightapi.RunEvent{command}},
		"service output":     {events: []preflightapi.RunEvent{{Type: preflightapi.EventStdout, Phase: "command", Service: "postgres", Data: record}}, exit: &exit},
		"preparation output": {events: []preflightapi.RunEvent{{Type: preflightapi.EventStdout, Phase: "prepare", Data: record}}, exit: &exit},
		"lifecycle message":  {events: []preflightapi.RunEvent{{Type: preflightapi.EventRunFailed, Message: "not ok 1 - starts"}}, exit: &exit},
		// The first line of a clipped log may be the end of "... was not ok 1 - starts".
		"clipped first line": {events: []preflightapi.RunEvent{command}, exit: &exit, clipped: true},
		"todo and skip":      {events: []preflightapi.RunEvent{{Type: preflightapi.EventStdout, Phase: "command", Data: "not ok 1 - later # TODO\nnot ok 2 - other # SKIP\n"}}, exit: &exit},
	} {
		if found := ReportedTestFailuresFromEvents(test.events, test.exit, test.clipped); found != nil {
			t.Errorf("%s: found %+v", name, found)
		}
	}
	// Only the clipped line is unread: the next line of that stream counts.
	clipped := []preflightapi.RunEvent{{Type: preflightapi.EventStdout, Phase: "command", Data: "ok 1 - starts\nnot ok 2 - stops\n"}}
	if found := ReportedTestFailuresFromEvents(clipped, &exit, true); found == nil || found.Evidence[0].Text != "not ok 2 - stops" {
		t.Fatalf("second line of a clipped log was not read: %+v", found)
	}
}

func TestFailedTestRecordReadsRSpecAndGradle(t *testing.T) {
	for line, want := range map[string]bool{
		"rspec ./spec/job_spec.rb:401 # Job #location returns the job location in code": true,
		"rspec ./spec/job_spec.rb":                              false,
		"rspec --format documentation # all of them":            false,
		"DmlTests > insert stage generates insert proto FAILED": true,
		"OuterTest > Inner > handles an empty list() FAILED":    true,
		"> Task :firebase-firestore:testDebugUnitTest FAILED":   false,
		"DmlTests > insert stage generates insert proto PASSED": false,
		"BUILD FAILED":    false,
		"upload > FAILED": false,
	} {
		if got := FailedTestRecord(line); got != want {
			t.Errorf("FailedTestRecord(%q) = %t, want %t", line, got, want)
		}
	}
}

func TestNPMCommandErrorNamesNpmsOwnFailure(t *testing.T) {
	for output, want := range map[string]string{
		"npm error code EALLOWREMOTE\nnpm error Fetching packages of type \"remote\" have been disabled\nnpm error Refusing to fetch x\n":         "npm stopped with EALLOWREMOTE: Fetching packages of type \"remote\" have been disabled",
		"npm ERR! code EUSAGE\nnpm ERR!\nnpm ERR! `npm ci` can only install packages when your package.json and package-lock.json are in sync.\n": "npm stopped with EUSAGE: `npm ci` can only install packages when your package.json and package-lock.json are in sync.",
		"npm error code ERESOLVE\n":                                                "npm stopped with ERESOLVE",
		"npm error code ELIFECYCLE\nnpm error errno 1\n":                           "",
		"npm error Lifecycle script `test` failed with error:\nnpm error code 1\n": "",
		"expected 'npm error code EUNKNOWNCONFIG' to be reported":                  "",
	} {
		if got := NPMCommandError(output); got != want {
			t.Errorf("NPMCommandError(%q) = %q, want %q", output, got, want)
		}
	}
}
