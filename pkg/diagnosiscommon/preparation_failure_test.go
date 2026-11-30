package diagnosiscommon

import (
	"encoding/base64"
	"fmt"
	"runtime"
	"strings"
	"testing"

	"github.com/DeanStr/readyci-cli/pkg/preflightapi"
)

const preparationFetchRecord = "Err:3 https://packages.example.test/snapshot noble-security InRelease\n503 Service Unavailable\n"

func TestPreparationFailureUsesFinalActualScope(t *testing.T) {
	zero, one, other := 0, 1, 2
	prepare := preflightapi.RunEvent{Type: "stderr", Phase: "prepare", Step: "install", Data: preparationFetchRecord}
	for _, tc := range []struct {
		name   string
		events []preflightapi.RunEvent
		want   bool
	}{
		{"failed preparation", []preflightapi.RunEvent{prepare, {Type: preflightapi.EventCommandExited, ExitCode: &one}}, true},
		{"terminal caller without command exit", []preflightapi.RunEvent{prepare}, true},
		{"successful preparation before unknown silent failure", []preflightapi.RunEvent{{Type: "stdout", Phase: "prepare", Data: "preparation completed successfully\n"}, {Type: preflightapi.EventCommandExited, ExitCode: &one}}, false},
		{"silent command phase newline", []preflightapi.RunEvent{prepare, {Type: "stdout", Phase: "command", Data: "\n"}, {Type: preflightapi.EventCommandExited, ExitCode: &one}}, false},
		{"post-run artifact warning", []preflightapi.RunEvent{prepare, {Type: "stderr", Data: "readyci: warning: artifact path \"report.xml\" matched no files after the run\n"}, {Type: preflightapi.EventCommandExited, ExitCode: &one}}, true},
		{"worker finalizer marker newline", []preflightapi.RunEvent{prepare, {Type: "stdout", Phase: "always", Data: "\n"}, {Type: preflightapi.EventCommandExited, ExitCode: &one}}, true},
		{"tagged artifact warning is command output", []preflightapi.RunEvent{prepare, {Type: "stderr", Phase: "command", Data: "readyci: warning: artifact path \"report.xml\" matched no files after the run\n"}, {Type: preflightapi.EventCommandExited, ExitCode: &one}}, false},
		{"arbitrary untagged warning", []preflightapi.RunEvent{prepare, {Type: "stderr", Data: "warning: cleanup did something\n"}, {Type: preflightapi.EventCommandExited, ExitCode: &one}}, false},
		{"later command", []preflightapi.RunEvent{prepare, {Type: "stdout", Phase: "command", Data: "FAILED tests/test_api.py::test_http503 - AssertionError\n"}, {Type: preflightapi.EventCommandExited, ExitCode: &one}}, false},
		{"later prepare step", []preflightapi.RunEvent{prepare, {Type: "stdout", Phase: "prepare", Step: "configure", Data: "configuration failed\n"}, {Type: preflightapi.EventCommandExited, ExitCode: &one}}, true},
		{"untagged later output", []preflightapi.RunEvent{prepare, {Type: "stdout", Data: "failed\n"}, {Type: preflightapi.EventCommandExited, ExitCode: &one}}, false},
		{"post output", []preflightapi.RunEvent{prepare, {Type: "stdout", Phase: "post", Data: "cleanup failed\n"}, {Type: preflightapi.EventCommandExited, ExitCode: &one}}, false},
		{"always output", []preflightapi.RunEvent{prepare, {Type: "stdout", Phase: "always", Data: "upload report failed\n"}, {Type: preflightapi.EventCommandExited, ExitCode: &one}}, false},
		{"successful last exit", []preflightapi.RunEvent{prepare, {Type: preflightapi.EventCommandExited, ExitCode: &zero}}, false},
		{"different exit phase", []preflightapi.RunEvent{prepare, {Type: preflightapi.EventCommandExited, Phase: "command", ExitCode: &one}}, false},
		{"different exit step", []preflightapi.RunEvent{prepare, {Type: preflightapi.EventCommandExited, Step: "tests", ExitCode: &one}}, false},
		{"different exit status", []preflightapi.RunEvent{prepare, {Type: preflightapi.EventCommandExited, ExitCode: &other}}, false},
		{"missing exit status", []preflightapi.RunEvent{prepare, {Type: preflightapi.EventCommandExited}}, false},
		{"later invocation", []preflightapi.RunEvent{prepare, {Type: preflightapi.EventCommandExited, ExitCode: &one}, {Type: preflightapi.EventCommandStarted}, {Type: "stdout", Phase: "command", Data: "tests failed\n"}, {Type: preflightapi.EventCommandExited, ExitCode: &one}}, false},
		{"only service output", []preflightapi.RunEvent{{Type: "stderr", Phase: "prepare", Service: "database", Data: preparationFetchRecord}}, false},
		{"lifecycle text", []preflightapi.RunEvent{{Type: preflightapi.EventRunFailed, Phase: "prepare", Message: preparationFetchRecord}}, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got := PreparationFailureFromEvents(tc.events, &one)
			if (got != nil) != tc.want {
				t.Fatalf("failure=%+v, want presence %t", got, tc.want)
			}
			if tc.name == "later prepare step" && got.DownloadFailure {
				t.Fatal("recovered earlier download failure replaced the final preparation step")
			}
		})
	}
	if PreparationFailureFromEvents([]preflightapi.RunEvent{prepare}, nil) != nil || PreparationFailureFromEvents([]preflightapi.RunEvent{prepare}, &zero) != nil {
		t.Fatal("no failed exit")
	}
}

func TestPreparationFailureDownloadFactsRespectBytesAndSources(t *testing.T) {
	one := 1
	for split := 1; split < len(preparationFetchRecord); split++ {
		events := []preflightapi.RunEvent{
			{Type: "stderr", Phase: "prepare", Data: preparationFetchRecord[:split]},
			{Type: "stderr", Phase: "prepare", DataBase64: base64.StdEncoding.EncodeToString([]byte(preparationFetchRecord[split:]))},
		}
		got := PreparationFailureFromEvents(events, &one)
		if got == nil || !got.DownloadFailure || !strings.Contains(got.Diagnostic, "503") || len(got.Evidence) != 1 {
			t.Fatalf("split=%d failure=%+v", split, got)
		}
	}
	for _, tc := range []struct {
		name   string
		events []preflightapi.RunEvent
	}{
		{"different streams", []preflightapi.RunEvent{{Type: "stdout", Phase: "prepare", Data: "Err:3 https://packages.example.test noble InRelease\n"}, {Type: "stderr", Phase: "prepare", Data: "503 Service Unavailable\n"}}},
		{"different steps", []preflightapi.RunEvent{{Type: "stderr", Phase: "prepare", Step: "one", Data: "Err:3 https://packages.example.test noble InRelease\n"}, {Type: "stderr", Phase: "prepare", Step: "two", Data: "503 Service Unavailable\n"}}},
		{"malformed middle", []preflightapi.RunEvent{{Type: "stderr", Phase: "prepare", Data: "Err:3 https://packages.example.test noble InRelease\n503 Ser"}, {Type: "stderr", Phase: "prepare", DataBase64: "!invalid"}, {Type: "stderr", Phase: "prepare", Data: "vice Unavailable\n"}}},
		{"oversized line", []preflightapi.RunEvent{{Type: "stderr", Phase: "prepare", Data: strings.Repeat(" ", 8192) + preparationFetchRecord}}},
		{"inspection bound", []preflightapi.RunEvent{{Type: "stderr", Phase: "prepare", Data: strings.Repeat("progress\n", (1<<20)/9+1) + preparationFetchRecord}}},
		{"service failure", []preflightapi.RunEvent{{Type: "stdout", Phase: "prepare", Data: "configuration failed\n"}, {Type: "stderr", Phase: "prepare", Service: "database", Data: preparationFetchRecord}}},
		{"bare HTTP status", []preflightapi.RunEvent{{Type: "stderr", Phase: "prepare", Data: "expected HTTP 503 but received 200\n"}}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got := PreparationFailureFromEvents(tc.events, &one)
			if got != nil && got.DownloadFailure {
				t.Fatalf("failure=%+v, want preparation without inferred download cause", got)
			}
		})
	}
}

func TestPreparationFailureRetainsObservedFactsAtInspectionBound(t *testing.T) {
	one := 1
	for _, large := range []preflightapi.RunEvent{
		{Type: "stderr", Phase: "prepare", Data: strings.Repeat("progress\n", 1<<17)},
		{Type: "stderr", Phase: "prepare", DataBase64: strings.Repeat("A", 2<<20)},
	} {
		got := PreparationFailureFromEvents([]preflightapi.RunEvent{{Type: "stderr", Phase: "prepare", Data: preparationFetchRecord}, large}, &one)
		if got == nil || !got.DownloadFailure || len(got.Evidence) != 1 || !strings.Contains(got.Diagnostic, "503") {
			t.Fatalf("already observed failure lost at bounded stop: %+v", got)
		}
	}
}

func TestPreparationDownloadDoesNotDependOnHostnameOrHTTP503(t *testing.T) {
	one := 1
	for _, output := range []string{
		"curl: (22) The requested URL returned error: 404\n",
		"wget https://artifacts.example.test/tool: HTTP/1.1 429 Too Many Requests\n",
		"Downloading dependency archive\ncurl: (6) Could not resolve host: artifacts.example.test\n",
		"npm ERR! code ECONNRESET\nnpm ERR! network connection reset\n",
	} {
		failure := PreparationFailureFromEvents([]preflightapi.RunEvent{{Type: "stderr", Phase: "prepare", Data: output}}, &one)
		if failure == nil || !failure.DownloadFailure {
			t.Fatalf("output=%q failure=%+v", output, failure)
		}
	}
}

func TestPreparationFailureIgnoresWrapperStderrAfterFailureMarker(t *testing.T) {
	one := 1
	marker := preflightapi.RunEvent{ID: 3, Type: preflightapi.EventStderr, Phase: "prepare", Message: preflightapi.CommandFailureScopeMessage, ExitCode: &one}
	wrapper := []preflightapi.RunEvent{
		{ID: 4, Type: preflightapi.EventStderr, Phase: "prepare", Data: "readyci: retained failed workspace at /cache/failed-runs/run_x/workspace.tar.gz\n"},
		{ID: 5, Type: preflightapi.EventStderr, Phase: "prepare", Data: "readyci: cache top-level usage:\n357M\t/cache/failed-runs\n/dev/vdb 30G 30G 0 100% /cache\n"},
		{ID: 6, Type: preflightapi.EventStderr, Phase: "prepare", Data: "curl: (22) The requested URL returned error: 503\n"},
	}
	exited := preflightapi.RunEvent{ID: 9, Type: preflightapi.EventCommandExited, ExitCode: &one}
	withWrapper := func(before []preflightapi.RunEvent, after ...preflightapi.RunEvent) []preflightapi.RunEvent {
		events := append(append(append([]preflightapi.RunEvent{}, before...), marker), wrapper...)
		return append(append(events, after...), exited)
	}
	for _, tc := range []struct {
		name   string
		events []preflightapi.RunEvent
		want   string
	}{
		{"repository stderr", withWrapper([]preflightapi.RunEvent{{ID: 1, Type: preflightapi.EventStderr, Phase: "prepare", Data: "image is missing: postgres:16-alpine\nprovision it first\n"}}), "image is missing: postgres:16-alpine"},
		{"unterminated stderr before marker", withWrapper([]preflightapi.RunEvent{{ID: 1, Type: preflightapi.EventStderr, Phase: "prepare", Data: "fatal: cannot read config"}}), "fatal: cannot read config"},
		{"late stdout from the command", withWrapper(nil, preflightapi.RunEvent{ID: 7, Type: preflightapi.EventStdout, Phase: "prepare", Data: "error: generator failed\n"}), "error: generator failed"},
		{"only wrapper output", withWrapper(nil), ""},
		{"output without an error keyword", withWrapper([]preflightapi.RunEvent{{ID: 1, Type: preflightapi.EventStderr, Phase: "prepare", Data: "localhost:5432 - no response\n"}}), ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got := PreparationFailureFromEvents(tc.events, &one)
			if tc.want == "" {
				// The marker still proves preparation failed. Evidence cites
				// what the command printed, never the wrapper's later lines.
				var printed []string
				for _, event := range tc.events {
					if event.ID < marker.ID && event.Data != "" {
						printed = append(printed, strings.TrimSpace(event.Data))
					}
				}
				if got == nil || !got.NoDiagnostic || got.Diagnostic != "" || got.DownloadFailure || len(got.Evidence) != len(printed)+1 || got.Evidence[len(printed)].EventID != marker.ID {
					t.Fatalf("failure=%+v, want no diagnostic, evidence %q then the marker", got, printed)
				}
				for i, text := range printed {
					if got.Evidence[i].Text != text {
						t.Fatalf("evidence[%d]=%q, want %q", i, got.Evidence[i].Text, text)
					}
				}
			} else if got == nil || got.NoDiagnostic || got.Diagnostic != tc.want || got.DownloadFailure || len(got.Evidence) != 1 || got.Evidence[0].Text != tc.want {
				t.Fatalf("failure=%+v, want diagnostic %q", got, tc.want)
			}
			if strings.Contains(got.Output, "/cache") || strings.Contains(got.Output, "503") {
				t.Fatalf("wrapper report leaked into the command output: %q", got.Output)
			}
			if got.StorageReport != "/dev/vdb 30G 30G 0 100% /cache\n" {
				t.Fatalf("storage report=%q, want only the df row", got.StorageReport)
			}
		})
	}
}

// The output scan stops at 1 MiB, but the marker still proves preparation
// failed when verbose progress output precedes it.
func TestPreparationFailureFindsMarkerAfterTheOutputLimit(t *testing.T) {
	one := 1
	events := []preflightapi.RunEvent{
		{ID: 1, Type: preflightapi.EventStdout, Phase: "prepare", Data: strings.Repeat("progress: resolving packages\n", (1<<20)/28+1)},
		{ID: 2, Type: preflightapi.EventStderr, Phase: "prepare", Message: preflightapi.CommandFailureScopeMessage, ExitCode: &one},
		{ID: 3, Type: preflightapi.EventCommandExited, ExitCode: &one},
	}
	got := PreparationFailureFromEvents(events, &one)
	if got == nil || !got.NoDiagnostic || len(got.Evidence) == 0 || got.Evidence[len(got.Evidence)-1].EventID != 2 {
		t.Fatalf("failure=%+v, want no diagnostic citing the marker", got)
	}
}

// An unterminated line split across many events must be dropped through its
// newline, not copied again for every event.
func TestPostFailureStorageRowsStaysLinearOnLongUnfinishedLines(t *testing.T) {
	one := 1
	events := []preflightapi.RunEvent{{Type: preflightapi.EventStderr, Phase: "prepare", Message: preflightapi.CommandFailureScopeMessage, ExitCode: &one}}
	for range 255 {
		events = append(events, preflightapi.RunEvent{Type: preflightapi.EventStderr, Phase: "prepare", Data: strings.Repeat("x", 4000)})
	}
	events = append(events, preflightapi.RunEvent{Type: preflightapi.EventStderr, Phase: "prepare", Data: "/dev/vdb 30G 30G 0 100% /cache\n"})
	var before, after runtime.MemStats
	runtime.ReadMemStats(&before)
	rows, _ := postFailureStorageRows(events, events[0], 1<<20)
	runtime.ReadMemStats(&after)
	if rows != "" {
		t.Fatalf("rows=%q, want the df row joined to the overlong line dropped with it", rows)
	}
	if allocated := after.TotalAlloc - before.TotalAlloc; allocated > 16<<20 {
		t.Fatalf("scan allocated %d bytes for a 1 MiB report", allocated)
	}
	events[len(events)-1].Data = "\n/dev/vdb 30G 30G 0 100% /cache\n"
	if rows, _ := postFailureStorageRows(events, events[0], 1<<20); rows != "/dev/vdb 30G 30G 0 100% /cache\n" {
		t.Fatalf("rows=%q, want the df row after the dropped line", rows)
	}
}

// The wrapper writes the failure marker after the failed command's stderr, so
// the marker ends that line; later wrapper output starts a new one.
func TestDiagnosticLinesEndStderrAtTheFailureMarker(t *testing.T) {
	one := 1
	events := []preflightapi.RunEvent{
		{Type: preflightapi.EventStderr, Phase: "command", Data: "error: No space left on device"},
		{Type: preflightapi.EventStderr, Phase: "command", Message: preflightapi.CommandFailureScopeMessage, ExitCode: &one},
		{Type: preflightapi.EventStderr, Phase: "command", Data: " readyci: failed to retain workspace in /cache: archive command failed\n"},
	}
	var lines []string
	ForEachDiagnosticLine(events, func(line DiagnosticLine) {
		if !line.Message {
			lines = append(lines, line.Text)
		}
	})
	want := []string{"error: No space left on device", " readyci: failed to retain workspace in /cache: archive command failed"}
	if strings.Join(lines, "|") != strings.Join(want, "|") {
		t.Fatalf("lines=%q, want %q", lines, want)
	}
}

// Dropped chunks leave a gap: the fragment before it does not join the next.
func TestDiagnosticLinesDropFragmentsAtALogGap(t *testing.T) {
	events := []preflightapi.RunEvent{
		{Type: preflightapi.EventStderr, Phase: "command", Data: "error: writing /ca"},
		{Type: preflightapi.EventLogTruncated, Message: "log queue overflowed"},
		{Type: preflightapi.EventStderr, Phase: "command", Data: "che/x\nnext line\n"},
	}
	var lines []string
	ForEachDiagnosticLine(events, func(line DiagnosticLine) {
		if !line.Message {
			lines = append(lines, line.Text)
		}
	})
	if strings.Join(lines, "|") != "next line" {
		t.Fatalf("lines=%q, want only the line after the gap", lines)
	}
}

// A log gap can cut a df row; the surviving fragments are not a row.
func TestPostFailureStorageRowsDropRowsCutByALogGap(t *testing.T) {
	one := 1
	marker := preflightapi.RunEvent{Type: preflightapi.EventStderr, Phase: "prepare", Message: preflightapi.CommandFailureScopeMessage, ExitCode: &one}
	events := []preflightapi.RunEvent{
		marker,
		{Type: preflightapi.EventStderr, Phase: "prepare", Data: "Filesystem Size Used Avail Use% Mounted on\n/dev/vdb 30G 30G 0 100% /ca"},
		{Type: preflightapi.EventLogTruncated, Message: "log queue overflowed"},
		{Type: preflightapi.EventStderr, Phase: "prepare", Data: "che\n/dev/vdc 60G 1G 59G 2% /tmp\n"},
	}
	if rows, _ := postFailureStorageRows(events, marker, 1<<20); rows != "/dev/vdc 60G 1G 59G 2% /tmp\n" {
		t.Fatalf("rows=%q, want only the row after the gap", rows)
	}
}

// Finish is authoritative: a marker whose exit code differs, such as before
// the wrapper was killed, cannot alone explain the run.
func TestPreparationMarkerMustMatchTheFinalExitCode(t *testing.T) {
	one, killed := 1, 137
	events := []preflightapi.RunEvent{
		{Type: preflightapi.EventStderr, Phase: "prepare", Message: preflightapi.CommandFailureScopeMessage, ExitCode: &one},
		{Type: preflightapi.EventStderr, Phase: "prepare", Data: "readyci: retained failed workspace at /cache/failed-runs/run_x/workspace.tar.gz\n"},
	}
	if got := PreparationFailureFromEvents(events, &killed); got != nil {
		t.Fatalf("failure=%+v: a marker for exit 1 explained a run that exited 137", got)
	}
	if got := PreparationFailureFromEvents(events, &one); got == nil || !got.NoDiagnostic {
		t.Fatalf("failure=%+v: a matching marker must still establish the failure", got)
	}
}

// The line reader tracks continuity: after a gap, a stream's first line may be
// a suffix until the stream sees a newline, but a line that begins after the
// dropped continuation's newline is intact.
func TestDiagnosticLinesMarkUncertainStarts(t *testing.T) {
	gap := preflightapi.RunEvent{Type: preflightapi.EventLogTruncated, Message: "log queue overflowed"}
	collect := func(events []preflightapi.RunEvent, clipped bool) []string {
		var lines []string
		if clipped {
			events = WithoutClippedLineStarts(events, events, true)
		}
		ForEachDiagnosticLine(events, func(line DiagnosticLine) {
			if !line.Message {
				lines = append(lines, fmt.Sprintf("%s:%t", line.Text, line.StartUncertain))
			}
		})
		return lines
	}
	for _, tc := range []struct {
		name    string
		events  []preflightapi.RunEvent
		clipped bool
		want    string
	}{
		{"continuation dropped, next line intact", []preflightapi.RunEvent{
			{Type: preflightapi.EventStderr, Phase: "prepare", Data: "loading fra"}, gap,
			{Type: preflightapi.EventStderr, Phase: "prepare", Data: "gment\nDATABASE_URL must be set\n"},
		}, false, "DATABASE_URL must be set:false"},
		{"nothing pending, first segment uncertain", []preflightapi.RunEvent{
			{Type: preflightapi.EventStderr, Phase: "prepare", Data: "loaded\n"}, gap,
			{Type: preflightapi.EventStderr, Phase: "prepare", Data: "API_KEY must be set\nnext\n"},
		}, false, "loaded:false|API_KEY must be set:true|next:false"},
		{"clipped tail without its possibly cut first line", []preflightapi.RunEvent{
			{Type: preflightapi.EventStderr, Phase: "prepare", Data: "KEY must be set\nwhole line\n"},
		}, true, ":false|whole line:false"},
	} {
		if got := strings.Join(collect(tc.events, tc.clipped), "|"); got != tc.want {
			t.Errorf("%s: lines %q, want %q", tc.name, got, tc.want)
		}
	}
}

// After a gap, a stream with nothing pending may resume mid-line: its first
// line can be the suffix of a longer variable name and must not name one. The
// next complete line still does.
func TestIntactEnvironmentConfigurationSkipsSuffixAfterGap(t *testing.T) {
	code := 1
	events := []preflightapi.RunEvent{
		{Type: preflightapi.EventStderr, Phase: "prepare", Data: "loaded\n"},
		{Type: preflightapi.EventLogTruncated, Message: "log queue overflowed"},
		{Type: preflightapi.EventStderr, Phase: "prepare", Data: "BASE_URL must be set\n"},
		{Type: preflightapi.EventCommandExited, Phase: "prepare", ExitCode: &code},
	}
	if got := MissingEnvironmentConfigurationFromIntactEvents(events, &code); got != nil && got.Variable != "" {
		t.Fatalf("named %q from a line that may be a suffix", got.Variable)
	}
	events = append(events[:3:3], preflightapi.RunEvent{Type: preflightapi.EventStderr, Phase: "prepare", Data: "API_KEY must be set\n"}, events[3])
	if got := MissingEnvironmentConfigurationFromIntactEvents(events, &code); got == nil || got.Variable != "API_KEY" {
		t.Fatalf("complete line after the resync = %+v, want API_KEY", got)
	}
}

// A clipped tail that retains the invocation's start keeps its first line
// intact; without that boundary the first line may be a suffix.
func TestIntactEnvironmentConfigurationKeepsRetainedInvocationStart(t *testing.T) {
	code := 1
	output := []preflightapi.RunEvent{
		{Type: preflightapi.EventStderr, Phase: "prepare", Data: "DATA_TOKEN is not set\n"},
		{Type: preflightapi.EventStderr, Phase: "prepare", Message: preflightapi.CommandFailureScopeMessage, ExitCode: &code},
		{Type: preflightapi.EventCommandExited, Phase: "prepare", ExitCode: &code},
	}
	started := append([]preflightapi.RunEvent{{Type: preflightapi.EventCommandStarted, Phase: "prepare"}}, output...)
	if got := MissingEnvironmentConfigurationFromIntactEvents(WithoutClippedLineStarts(started, started, true), &code); got == nil || got.Variable != "DATA_TOKEN" {
		t.Fatalf("clipped tail with its invocation start = %+v, want DATA_TOKEN", got)
	}
	if got := MissingEnvironmentConfigurationFromIntactEvents(WithoutClippedLineStarts(output, output, true), &code); got != nil && got.Variable != "" {
		t.Fatalf("clipped tail without its invocation start named %q", got.Variable)
	}
}

// A Go compile error is a toolchain record at a repository path that is not
// an optimization note. Once notes appear, a record also needs error wording.
// The first such diagnostic names the file, and only intact lines count.
func TestGoCompileErrorFromEvents(t *testing.T) {
	started := preflightapi.RunEvent{Type: preflightapi.EventCommandStarted}
	for _, tc := range []struct {
		name, output string
		boundary     bool
		clipped      bool
		want         string
	}{
		{"type error", "./internal/app/main.go:12:5: cannot use v (variable of type int) as string value in assignment\n", true, false, "./internal/app/main.go"},
		{"parser error", "src/empty.go:1:1: expected 'package', found 'EOF'\n", true, false, "src/empty.go"},
		{"unused variable", "# example.com/app\n./main.go:7:2: declared and not used: x\n", true, false, "./main.go"},
		{"optimization notes", "./main.go:5:6: can inline helper\n./main.go:9:13: ... argument does not escape\n./main.go:11:2: moved to heap: x\n", true, false, ""},
		{"inlining refusal", "./main.go:5:6: cannot inline run: function too complex: cost 90 exceeds budget 80\n", true, false, ""},
		{"escape flow", "./main.go:9:13: parameter x leaks to ~r0 with derefs=0:\n./main.go:9:13:   flow: ~r0 = x:\n./main.go:9:13:     from return x (return) at ./main.go:10:2\n", true, false, ""},
		{"closure capture", "./main.go:7:2: x capturing by value: x (addr=false assign=false width=8)\n", true, false, ""},
		{"zero-copy note", "./main.go:14:9: zero-copy string->[]byte conversion\n", true, false, ""},
		{"loop variable note", "./main.go:3:18: loop variable i now per-iteration, heap-allocated\n", true, false, ""},
		{"self-assignment note", "./main.go:6:4: p.next ignoring self-assignment in p.next = p.next\n", true, false, ""},
		{"devirtualization refusal", "./main.go:9:2: cannot devirtualize s.Do: shaped receiver go.shape.*uint8\n", true, false, ""},
		{"devirtualization refusal beside notes", "./main.go:5:6: can inline helper\n./main.go:9:2: cannot devirtualize s.Do: shaped receiver go.shape.*uint8\n", true, false, ""},
		{"cgo warning", "# example.com/app\n./main.go:5:2: warning: #warning legacy header [-Wcpp]\n", true, false, ""},
		{"cgo note", "./main.go:9:3: note: expanded from macro 'CHECK'\n", true, false, ""},
		{"cgo error", "# example.com/app\n./main.go:5:2: error: unknown type name 'widget_t'\n", true, false, "./main.go"},
		{"cgo error after a warning", "# example.com/app\n./main.go:5:2: warning: #warning legacy header [-Wcpp]\n./main.go:6:2: error: unknown type name 'widget_t'\n", true, false, "./main.go"},
		{"cgo error beside optimization notes", "# example.com/app\n./main.go:5:6: can inline helper\n./cgo.go:6:2: fatal error: widget.h: No such file or directory\n", true, false, "./cgo.go"},
		{"Go record after a cgo warning", "# example.com/app\n./main.go:5:2: warning: #warning legacy header [-Wcpp]\n./b.go:7:9: multiple-value f() (value of type (int, error)) in single-value context\n", true, false, "./b.go"},
		{"position-tagged report after a script heading", "# Applying database migrations\ninternal/store/migrate.go:47:5: starting migration\n", true, false, "internal/store/migrate.go"},

		{"single-component module header", "# example\n./main.go:3:2: multiple-value f() (value of type (int, error)) in single-value context\n", true, false, "./main.go"},
		{"test build header", "# example.com/app [example.com/app.test]\n./app_test.go:9:2: declared and not used: x\n", true, false, "./app_test.go"},
		{"command-line-arguments header", "# command-line-arguments\n./main.go:3:2: multiple-value f() (value of type (int, error)) in single-value context\n", true, false, "./main.go"},
		{"headerless embed failure", "main.go:3:12: pattern assets/*: no matching files found\n", true, false, "main.go"},
		{"headerless missing package", "main.go:4:2: package example.com/missing is not in std (/usr/local/go/src/example.com/missing)\n", true, false, "main.go"},
		{"linter record", "./internal/app/main.go:12:5: should omit comparison to bool constant (S1002)\n", true, false, "./internal/app/main.go"},
		{"vet report", "# example.com/app\n./internal/app/main.go:12:5: fmt.Printf format %d has arg s of wrong type string\n", true, false, "./internal/app/main.go"},
		{"cgo error without the go command's header", "./main.go:5:2: error: unknown type name 'widget_t'\n", true, false, "./main.go"},
		{"uintptr escape note", "./main.go:7:2: marking p as escaping uintptr\n", true, false, ""},
		{"parser error naming an identifier", "./main.go:4:2: expected ';', found isValid\n", true, false, "./main.go"},
		{"defer kind note", "./main.go:8:2: open-coded defer\n", true, false, ""},
		{"error in any wording", "# example.com/app\n./main.go:8:2: expression in defer must be function call\n", true, false, "./main.go"},
		{"constant overflow", "# example.com/app\n./main.go:3:15: constant 256 overflows uint8\n", true, false, "./main.go"},
		{"JSON build output", `{"ImportPath":"example.com/app","Action":"build-output","Output":"# example.com/app\n"}` + "\n" +
			`{"ImportPath":"example.com/app","Action":"build-output","Output":"./widget.go:12:5: cannot use v (variable of type int) as string value\n"}` + "\n", true, false, ""},
		{"JSON package without a header after a noted package", "# example.com/app/a\n./a/a.go:5:6: can inline helper\n" +
			`{"ImportPath":"example.com/app/b","Action":"build-output","Output":"./b/main.go:5:12: pattern assets/*: no matching files found\n"}` + "\n", true, false, ""},
		{"JSON package with notes", `{"ImportPath":"example.com/app","Action":"build-output","Output":"./main.go:5:6: can inline helper\n"}` + "\n" +
			`{"ImportPath":"example.com/app","Action":"build-output","Output":"./main.go:20:3: a note a later compiler adds\n"}` + "\n", true, false, ""},
		{"JSON test output", `{"Action":"output","Package":"example.com/app","Output":"./widget.go:12:5: cannot use v\n"}` + "\n", true, false, ""},
		{"path with spaces", "./entry point.go:2:13: cannot use x (variable of type int) as string value in assignment\n", true, false, "./entry point.go"},
		{"error quoting a note phrase", "./main.go:6:9: cannot use \"input does not escape\" (untyped string constant) as error value in return statement\n", true, false, "./main.go"},
		{"error quoting an escaped quote", "./main.go:6:9: cannot use \"a\\\" does not escape\" (untyped string constant) as int value\n", true, false, "./main.go"},
		{"note about a literal", "./main.go:7:14: ([]byte)(\"abc\") does not escape\n", true, false, ""},
		{"note quoting error wording", "./main.go:7:14: \"expected database settings\" escapes to heap\n", true, false, ""},
		{"note naming a variable with error wording", "./main.go:9:2: expected does not escape\n", true, false, ""},
		{"loop variable note with error wording", "./main.go:3:18: loop variable expected now per-iteration, heap-allocated\n", true, false, ""},
		{"explanation with error wording", "./main.go:9:13:   from expected (spill) at ./main.go:10:2\n", true, false, ""},
		{"prefixed output", "[build] ./main.go:2:15: undefined: missing\n", true, false, ""},
		{"path with spaces in a subdirectory", "./cmd/entry point.go:2:13: undefined: x\n", true, false, "./cmd/entry point.go"},
		{"line without a column", "./main.go:12: undefined: x\n", true, false, ""},
		{"vet prefix", "vet: ./internal/app/main.go:3:2: undefined: y\n", true, false, "./internal/app/main.go"},
		{"prove debug notes", "./main.go:8:6: Induction variable: limits [0,?), increment 1\n./main.go:9:10: Proved IsInBounds\n./main.go:12:3: Disproved Less64\n", true, false, ""},
		{"error in a package without notes", "# example.com/app/a\n./a/a.go:5:6: can inline helper\n# example.com/app/b\n./b/b.go:7:9: multiple-value f() (value of type (int, error)) in single-value context\n", true, false, "./b/b.go"},
		{"error in a package with notes", "# example.com/app/a\n./a/a.go:5:6: can inline helper\n./a/a.go:9:2: multiple-value f() (value of type (int, error)) in single-value context\n# example.com/app/b\n./b/b.go:3:6: can inline other\n", true, false, "./a/a.go"},
		{"unknown record beside notes", "./main.go:5:6: can inline helper\n./main.go:20:3: a report a later compiler adds\n", true, false, "./main.go"},
		{"error beside notes", "./main.go:5:6: can inline helper\n./main.go:12:5: cannot use v (variable of type int) as string value\n", true, false, "./main.go"},
		{"error in another file than a note", "./a.go:5:6: can inline helper\n./b.go:12:5: cannot use v (variable of type int) as string value\n", true, false, "./b.go"},
		{"test log without column", "main_test.go:12: cannot use the fixture database\n", true, false, ""},
		{"installed dependency", "/cache/go/pkg/mod/example.com/dep@v1.0.0/dep.go:3:4: cannot use x (variable of type int) as string value\n", true, false, ""},
		{"module cache inside the workspace", ".gomod/example.test/dep@v1.0.0/dep.go:3:4: cannot use x (variable of type int) as string value\n", true, false, ""},
		{"lexer error", "# example.com/app\n./main.go:2:16: newline in string\n", true, false, "./main.go"},
		{"unterminated literal", "./main.go:4:9: raw string literal not terminated\n", true, false, "./main.go"},
		{"clipped suffix", "ler.go:12:5: cannot use v (variable of type int) as string value\n", false, true, ""},
		{"clipped tail keeps a retained start", "handler.go:12:5: cannot use v (variable of type int) as string value\n", true, true, "handler.go"},
		{"clipped tail's next line", "ler.go:12:5: cannot use v\n./handler.go:14:2: cannot use w (variable of type int) as string value\n", false, true, "./handler.go"},
	} {
		events := []preflightapi.RunEvent{{Type: preflightapi.EventStderr, Phase: "prepare", Data: tc.output}}
		if tc.boundary {
			events = append([]preflightapi.RunEvent{started}, events...)
		}
		if tc.clipped {
			events = WithoutClippedLineStarts(events, events, true)
		}
		if got := goCompileErrorRecordPath(GoCompileErrorFromEvents(events, events[len(events)-1:])); got != tc.want {
			t.Errorf("%s: path %q, want %q", tc.name, got, tc.want)
		}
	}
}

// goCompileErrorRecordPath names the file of a recognized record, so tests
// can tell which record the recognizer chose.
func goCompileErrorRecordPath(record string) string {
	path, _, _ := parseGoCompilerRecord(record)
	return path
}

// The wrapper's filesystem rows are cited where they start, including a row
// split across chunks, so a storage diagnosis can show them.
func TestPostFailureStorageRowsCiteTheirLines(t *testing.T) {
	one := 1
	events := []preflightapi.RunEvent{
		{ID: 1, Type: preflightapi.EventStderr, Phase: "prepare", Message: preflightapi.CommandFailureScopeMessage, ExitCode: &one},
		{ID: 2, Type: preflightapi.EventStderr, Phase: "prepare", Data: "Filesystem Size Used Avail Use% Mounted on\n/dev/vdb 20G 20G 0 100%"},
		{ID: 3, Type: preflightapi.EventStderr, Phase: "prepare", Data: " /cache\n/dev/vdc 60G 1G 59G 2% /tmp\n"},
	}
	rows, evidence := postFailureStorageRows(events, events[0], 1<<20)
	if rows != "/dev/vdb 20G 20G 0 100% /cache\n/dev/vdc 60G 1G 59G 2% /tmp\n" {
		t.Fatalf("rows=%q", rows)
	}
	if len(evidence) != 2 || evidence[0].EventID != 2 || evidence[0].Line != 2 || evidence[0].Text != "/dev/vdb 20G 20G 0 100% /cache" ||
		evidence[1].EventID != 3 || evidence[1].Line != 2 {
		t.Fatalf("evidence=%+v, want rows cited at event 2 line 2 and event 3 line 2", evidence)
	}
}

// The worker reports workspace and scratch rows before /cache: the /cache row
// that supports a cache storage diagnosis is still cited within the cap.
func TestPostFailureStorageRowsCiteCacheFirst(t *testing.T) {
	one := 1
	report := "Filesystem Size Used Avail Use% Mounted on\n/dev/vda 20G 2G 18G 10% /workspace\n/dev/vda 20G 2G 18G 10% /workspace/.git\n" +
		"/dev/vdc 60G 1G 59G 2% /tmp\n/dev/vdc 60G 1G 59G 2% /var/tmp\n/dev/vdb 20G 20G 0 100% /cache\n"
	events := []preflightapi.RunEvent{
		{ID: 1, Type: preflightapi.EventStderr, Phase: "prepare", Message: preflightapi.CommandFailureScopeMessage, ExitCode: &one},
		{ID: 2, Type: preflightapi.EventStderr, Phase: "prepare", Data: report},
	}
	_, evidence := postFailureStorageRows(events, events[0], 1<<20)
	if len(evidence) != 4 || evidence[0].Text != "/dev/vdb 20G 20G 0 100% /cache" || evidence[0].Line != 6 {
		t.Fatalf("evidence=%+v, want the /cache row first within four rows", evidence)
	}
}

// A log gap can cut a record; the marker-selected scope omits the gap notice,
// so the reader restores it rather than flush the fragment as a whole line.
func TestGoCompileErrorFromEventsDropsRecordsAGapCut(t *testing.T) {
	one := 1
	events := []preflightapi.RunEvent{
		{ID: 1, Type: preflightapi.EventCommandStarted},
		{ID: 2, RunID: "run_prepare", Type: preflightapi.EventStderr, Phase: "prepare", Message: preflightapi.CommandFailureScopeMessage, ExitCode: &one},
		{ID: 3, RunID: "run_prepare", Type: preflightapi.EventStdout, Phase: "prepare", Data: "# example.com/app\n./internal/app/main.go:5:6: can inl"},
		{ID: 4, Type: preflightapi.EventLogTruncated, Message: "log queue overflowed"},
		{ID: 5, RunID: "run_prepare", Type: preflightapi.EventCommandExited, Phase: "prepare", ExitCode: &one},
	}
	if record := GoCompileErrorFromEvents(events, FinalCommandFailureEvents(events)); record != "" {
		t.Fatalf("a record cut by a log gap became %q", record)
	}
}

// The worker reports filesystem usage after the command exits, under the tags
// of the last step, such as an always step. Those rows corroborate the
// failure; an always step's own df output does not.
func TestPostFailureStorageRowsKeepTheWorkerReport(t *testing.T) {
	one := 1
	marker := preflightapi.RunEvent{ID: 1, RunID: "run_1", Type: preflightapi.EventStderr, Phase: "prepare", Message: preflightapi.CommandFailureScopeMessage, ExitCode: &one}
	for _, tc := range []struct {
		name, report string
		want         string
	}{
		{"worker report", "readyci: workspace filesystem usage after command failed (bytes):\nFilesystem 1B-blocks Used Available Capacity Mounted on\n/dev/vda 21474836480 2147483648 19327352832 10% /workspace\n" +
			"readyci: cache filesystem usage after command failed\nFilesystem Size Used Avail Use% Mounted on\n/dev/vdb 20G 20G 0 100% /cache\nreadyci: cache top-level usage:\n20G\t/cache/go\n",
			"/dev/vda 21474836480 2147483648 19327352832 10% /workspace\n/dev/vdb 20G 20G 0 100% /cache\n"},
		{"always step's own df", "Filesystem Size Used Avail Use% Mounted on\n/dev/vdb 20G 20G 0 100% /cache\n", ""},
	} {
		events := []preflightapi.RunEvent{marker, {ID: 2, RunID: "run_1", Type: preflightapi.EventStderr, Phase: "always", Step: "cleanup", Data: tc.report}}
		if rows, _ := postFailureStorageRows(events, marker, 1<<20); rows != tc.want {
			t.Errorf("%s: rows=%q, want %q", tc.name, rows, tc.want)
		}
	}
}

// A clipped tail's first line per stream may be a suffix: it is blanked, its
// newline kept so later lines keep their numbers, unless the invocation's
// start was retained.
func TestWithoutClippedLineStarts(t *testing.T) {
	scope := []preflightapi.RunEvent{
		{ID: 1, Type: preflightapi.EventStderr, Phase: "prepare", Data: "ler.go:12:5: undefined: x\nwhole line\n"},
		{ID: 2, Type: preflightapi.EventStdout, Phase: "prepare", Data: "partial"},
		{ID: 3, Type: preflightapi.EventStdout, Phase: "prepare", Data: " still partial\nnext\n"},
		{ID: 4, Type: preflightapi.EventStderr, Phase: "prepare", Data: "later stderr\n"},
	}
	got := WithoutClippedLineStarts(scope, scope, true)
	want := []string{"\nwhole line\n", "", "\nnext\n", "later stderr\n"}
	for index, event := range got {
		if event.Data != want[index] {
			t.Errorf("event %d data=%q, want %q", event.ID, event.Data, want[index])
		}
	}
	if scope[0].Data != "ler.go:12:5: undefined: x\nwhole line\n" {
		t.Fatal("blanking modified the caller's events")
	}
	started := append([]preflightapi.RunEvent{{Type: preflightapi.EventCommandStarted}}, scope...)
	if kept := WithoutClippedLineStarts(started, scope, true); kept[0].Data != scope[0].Data {
		t.Fatalf("a retained invocation start blanked %q", kept[0].Data)
	}
}

// Verbose preparation output costs the Go reader its scan, not a copy of every
// position-tagged record.
func TestGoCompileErrorFromEventsStaysBounded(t *testing.T) {
	one := 1
	var chunk strings.Builder
	for i := range 2000 {
		fmt.Fprintf(&chunk, "./internal/pkg%d/file.go:%d:2: some position-tagged report number %d\n", i%50, i, i)
	}
	events := []preflightapi.RunEvent{{ID: 1, Type: preflightapi.EventCommandStarted},
		{ID: 2, RunID: "r", Type: preflightapi.EventStderr, Phase: "prepare", Data: "# example.com/app\n"}}
	input := 0
	for id := int64(3); input < 4<<20; id++ {
		events = append(events, preflightapi.RunEvent{ID: id, RunID: "r", Type: preflightapi.EventStderr, Phase: "prepare", Data: chunk.String()})
		input += chunk.Len()
	}
	events = append(events, preflightapi.RunEvent{ID: 9999, RunID: "r", Type: preflightapi.EventStderr, Phase: "prepare", Message: preflightapi.CommandFailureScopeMessage, ExitCode: &one})
	scope := FinalCommandFailureEvents(events)
	var before, after runtime.MemStats
	runtime.GC()
	runtime.ReadMemStats(&before)
	record := GoCompileErrorFromEvents(events, scope)
	runtime.ReadMemStats(&after)
	if goCompileErrorRecordPath(record) != "./internal/pkg0/file.go" {
		t.Fatalf("record=%q, want the first record", record)
	}
	if allocated := after.TotalAlloc - before.TotalAlloc; allocated > uint64(8*input) {
		t.Fatalf("scan of %d bytes allocated %d bytes", input, allocated)
	}
}

// Verbose output from a later always step cannot crowd the worker's
// filesystem report out of the scan that corroborates a storage failure.
func TestPostFailureStorageRowsSurviveVerboseCleanup(t *testing.T) {
	one := 1
	marker := preflightapi.RunEvent{ID: 1, RunID: "run_1", Type: preflightapi.EventStderr, Phase: "prepare", Message: preflightapi.CommandFailureScopeMessage, ExitCode: &one}
	events := []preflightapi.RunEvent{marker}
	cleanup := strings.Repeat("cleaning cache entry\n", 3000)
	for id := int64(2); id < 40; id++ {
		events = append(events, preflightapi.RunEvent{ID: id, RunID: "run_1", Type: preflightapi.EventStderr, Phase: "always", Step: "cleanup", Data: cleanup})
	}
	events = append(events, preflightapi.RunEvent{ID: 40, RunID: "run_1", Type: preflightapi.EventStderr, Phase: "always", Step: "cleanup",
		Data: "readyci: cache filesystem usage after command failed\nFilesystem Size Used Avail Use% Mounted on\n/dev/vdb 20G 20G 0 100% /cache\n"})
	if rows, _ := postFailureStorageRows(events, marker, 1<<20); rows != "/dev/vdb 20G 20G 0 100% /cache\n" {
		t.Fatalf("rows=%q after verbose cleanup, want the worker's /cache row", rows)
	}
}

// Scope markers end lines, so a filesystem row never spans two scopes: a
// fragment the failed step left cannot join the next step's bytes into a
// row neither emitted.
func TestPostFailureStorageRowsDoNotJoinAcrossScopes(t *testing.T) {
	one := 1
	marker := preflightapi.RunEvent{ID: 1, RunID: "run_1", Type: preflightapi.EventStderr, Phase: "prepare", Message: preflightapi.CommandFailureScopeMessage, ExitCode: &one}
	events := []preflightapi.RunEvent{
		marker,
		{ID: 2, RunID: "run_1", Type: preflightapi.EventStderr, Phase: "prepare", Data: "/dev/vdb 20G 20G 0 100"},
		{ID: 3, RunID: "run_1", Type: preflightapi.EventStderr, Phase: "always", Step: "cleanup", Data: "% /cache\n"},
	}
	if rows, _ := postFailureStorageRows(events, marker, 1<<20); rows != "" {
		t.Fatalf("rows=%q joined across scopes", rows)
	}
}

// Stdout carries its own scope tags: a delayed stdout event between two
// stderr chunks of a filesystem row does not cut the row.
func TestPostFailureStorageRowsIgnoreStdoutScopes(t *testing.T) {
	one := 1
	marker := preflightapi.RunEvent{ID: 1, RunID: "run_1", Type: preflightapi.EventStderr, Phase: "prepare", Message: preflightapi.CommandFailureScopeMessage, ExitCode: &one}
	events := []preflightapi.RunEvent{
		marker,
		{ID: 2, RunID: "run_1", Type: preflightapi.EventStderr, Phase: "prepare", Data: "/dev/vdb 20G 20G 0 100"},
		{ID: 3, RunID: "run_1", Type: preflightapi.EventStdout, Phase: "command", Data: "late progress\n"},
		{ID: 4, RunID: "run_1", Type: preflightapi.EventStderr, Phase: "prepare", Data: "% /cache\n"},
	}
	if rows, _ := postFailureStorageRows(events, marker, 1<<20); rows != "/dev/vdb 20G 20G 0 100% /cache\n" {
		t.Fatalf("rows=%q, want the stderr row stdout interleaved with", rows)
	}
}

// A scan that stops at its limit never saw the line before the marker, so a
// failure without a diagnostic cites only the marker, not an early line.
func TestPreparationFailureCitesOnlyTheMarkerAfterACutScan(t *testing.T) {
	one := 1
	progress := strings.Repeat(strings.Repeat("p", 1023)+"\n", 64)
	var events []preflightapi.RunEvent
	for id := int64(1); id <= 18; id++ {
		events = append(events, preflightapi.RunEvent{ID: id, RunID: "r", Type: preflightapi.EventStdout, Phase: "prepare", Data: progress})
	}
	events = append(events,
		preflightapi.RunEvent{ID: 19, RunID: "r", Type: preflightapi.EventStdout, Phase: "prepare", Data: "applying database migrations\n"},
		preflightapi.RunEvent{ID: 20, RunID: "r", Type: preflightapi.EventStderr, Phase: "prepare", Message: preflightapi.CommandFailureScopeMessage, ExitCode: &one},
		preflightapi.RunEvent{ID: 21, RunID: "r", Type: preflightapi.EventCommandExited, ExitCode: &one})
	failure := PreparationFailureFromEvents(events, &one)
	if failure == nil || !failure.NoDiagnostic || len(failure.Evidence) != 1 || failure.Evidence[0].Text != preflightapi.CommandFailureScopeMessage {
		t.Fatalf("failure=%+v, want only the marker cited", failure)
	}
}

// A clipped tail can start mid-line on each stream, which the pipes deliver
// independently. A stream that retained an earlier prepare entry's output
// starts the failing entry intact, because the step marker ends its line;
// output retained on the other stream does not vouch for it.
func TestClippedTailKeepsTheFailingStepsFirstLine(t *testing.T) {
	one := 1
	for _, earlier := range []struct {
		name  string
		event *preflightapi.RunEvent
		found bool
	}{
		{"earlier stderr retained", &preflightapi.RunEvent{ID: 1, RunID: "r", Type: preflightapi.EventStderr, Phase: "prepare", Step: "prepare-1", Data: "ate migrations\n"}, true},
		{"only earlier stdout retained", &preflightapi.RunEvent{ID: 1, RunID: "r", Type: preflightapi.EventStdout, Phase: "prepare", Step: "prepare-1", Data: "building\n"}, false},
		{"earlier stderr retained without a newline", &preflightapi.RunEvent{ID: 1, RunID: "r", Type: preflightapi.EventStderr, Phase: "prepare", Step: "prepare-1", Data: "progress 45%"}, true},
		{"tail starts in the failing entry", nil, false},
	} {
		for _, tc := range []struct{ output, want string }{
			{"./internal/app/main.go:12:5: cannot use v (variable of type int) as string value in assignment\n", "go"},
			{"DATABASE_URL must be set\n", "DATABASE_URL"},
		} {
			var events []preflightapi.RunEvent
			if earlier.event != nil {
				events = append(events, *earlier.event)
			}
			events = append(events,
				preflightapi.RunEvent{ID: 2, RunID: "r", Type: preflightapi.EventStderr, Phase: "prepare", Step: "prepare-2", Data: tc.output},
				preflightapi.RunEvent{ID: 3, RunID: "r", Type: preflightapi.EventStderr, Phase: "prepare", Step: "prepare-2", Message: preflightapi.CommandFailureScopeMessage, ExitCode: &one},
				preflightapi.RunEvent{ID: 4, RunID: "r", Type: preflightapi.EventCommandExited, ExitCode: &one})
			events = WithoutClippedLineStarts(events, events, true)
			found := false
			if tc.want == "go" {
				found = GoCompileErrorFromEvents(events, FinalCommandFailureEvents(events)) != ""
			} else if missing := MissingEnvironmentConfigurationFromIntactEvents(events, &one); missing != nil {
				found = missing.Variable == tc.want
			}
			if found != earlier.found {
				t.Errorf("%s, output %q: found=%t, want %t", earlier.name, tc.output, found, earlier.found)
			}
		}
	}
}
