package diagnosiscommon

import (
	"regexp"
	"strconv"
	"strings"

	"github.com/DeanStr/readyci-cli/pkg/preflightapi"
	"github.com/DeanStr/readyci-cli/pkg/textlimit"
)

// A test runner's own record of one failed test: a complete output line in the
// runner's fixed format. A record names the test, so it can be reported as the
// failure when it is far from the end of the log.
var (
	// TAP, as node --test, tap, bats and prove print it. A subtest is indented.
	tapFailedTest    = regexp.MustCompile(`^\s*not ok [0-9]+(?: - \S| \S|$)`)
	tapDirective     = regexp.MustCompile(`(?i)\s#\s*(?:todo|skip)\b`)
	goFailedTest     = regexp.MustCompile(`^\s*--- FAIL: \S+ \([0-9]+(?:\.[0-9]+)?s\)$`)
	rustFailedTest   = regexp.MustCompile(`^test \S+(?: - [^\r\n]+)? \.\.\. FAILED$`)
	pytestFailedTest = regexp.MustCompile(`^FAILED [A-Za-z0-9_./-]+\.py::\S+(?: - .*)?$`)
	// RSpec lists each failed example after its summary, as a command that
	// reruns it.
	rspecFailedExample = regexp.MustCompile(`^rspec \S+:[0-9]+ # \S`)
	// Gradle's test logging: the class, any nested classes and the test,
	// joined by " > ". A failed task starts with "> Task" and is not a test.
	gradleFailedTest = regexp.MustCompile(`^[^\s>][^>\r\n]*(?: > [^>\r\n]+)+ FAILED$`)

	tapDetailLocation = regexp.MustCompile(`^\s+location: \S`)
	tapDetailError    = regexp.MustCompile(`^\s+error: \S`)
	goDetailLine      = regexp.MustCompile(`^\s+\S+\.go:[0-9]+: \S`)
)

const (
	testRunnerTAP = iota + 1
	testRunnerGo
	testRunnerOther
)

// FailedTestRecord reports whether line is a test runner's record of a failed
// test. A TAP result with a TODO or SKIP directive is not a failure.
func FailedTestRecord(line string) bool {
	return failedTestRecordRunner(line) != 0
}

func failedTestRecordRunner(line string) int {
	switch {
	case strings.Contains(line, "not ok ") || strings.HasSuffix(line, "not ok"):
		if tapFailedTest.MatchString(line) && !tapDirective.MatchString(line) {
			return testRunnerTAP
		}
	case strings.Contains(line, "--- FAIL: "):
		if goFailedTest.MatchString(line) {
			return testRunnerGo
		}
	case strings.HasPrefix(line, "test ") && strings.HasSuffix(line, "... FAILED"):
		if rustFailedTest.MatchString(line) {
			return testRunnerOther
		}
	case strings.HasPrefix(line, "FAILED "):
		if pytestFailedTest.MatchString(line) {
			return testRunnerOther
		}
	case strings.HasPrefix(line, "rspec "):
		if rspecFailedExample.MatchString(line) {
			return testRunnerOther
		}
	case strings.HasSuffix(line, " FAILED") && strings.Contains(line, " > "):
		if gradleFailedTest.MatchString(line) {
			return testRunnerOther
		}
	}
	return 0
}

// ReportedTestFailures holds the failed-test records found in a run's output.
type ReportedTestFailures struct {
	// Summary is the first record, with the number of further ones.
	Summary string
	// Evidence holds the first records in order, each followed by the lines
	// the runner printed to explain it.
	Evidence []preflightapi.RunFailureEvidence
	// Count is the number of failed tests. A runner also reports each suite
	// or parent test that holds a failed one; those records are not counted.
	Count int
	// TAP means the first record is a TAP result.
	TAP bool
}

const (
	maxReportedTestFailures       = 3
	maxReportedTestFailureDetails = 2
	// A runner prints a failed test's explanation directly after its record.
	reportedTestFailureDetailWindow = 24
)

// ReportedTestFailuresFromEvents finds failed-test records in what the check's
// command printed, for a run that exited nonzero. Service output, preparation
// output and lifecycle messages cannot hold one. With clipped set, events
// start somewhere inside the run, so the line each stream begins with may be
// the end of a longer line and is not read.
func ReportedTestFailuresFromEvents(events []preflightapi.RunEvent, exitCode *int, clipped bool) *ReportedTestFailures {
	if exitCode == nil || *exitCode == 0 {
		return nil
	}
	type source struct{ run, service, phase, step, stream string }
	started := make(map[source]bool)
	var found ReportedTestFailures
	// The record whose explanation is being read, and the lines left for it.
	var current struct {
		source  source
		runner  int
		window  int
		details int
		// A TAP block scalar puts the message on the line after "error: |-".
		errorFollows bool
	}
	// TAP prints a parent's result after its subtests, less indented. The
	// indentation of each stream's last failed result tells the two apart.
	tapIndent := make(map[source]int)
	ForEachDiagnosticLine(events, func(record DiagnosticLine) {
		if record.Message {
			return
		}
		event := events[record.EventIndex]
		stream, _ := EventStream(event)
		key := source{event.RunID, event.Service, event.Phase, event.Step, stream}
		first := !started[key]
		started[key] = true
		if event.Service != "" || (event.Phase != "" && event.Phase != "command") {
			return
		}
		if record.StartUncertain || clipped && first {
			return
		}
		text := strings.TrimRight(stripANSISGR(record.Text), "\r")
		where := preflightapi.RunFailureEvidence{
			EventID: event.ID, Seq: EventSequence(event, record.EventIndex), Stream: stream, Line: record.Line,
			Text: textlimit.PrefixUTF8WithinBytes(strings.TrimSpace(text), 500),
		}
		if runner := failedTestRecordRunner(text); runner != 0 {
			indent := len(text) - len(strings.TrimLeft(text, " \t"))
			switch runner {
			case testRunnerTAP:
				last, seen := tapIndent[key]
				tapIndent[key] = indent
				if seen && indent < last {
					// The parent of a failed subtest already recorded.
					current.window = 0
					return
				}
			case testRunnerGo:
				// Go prints a failed subtest, indented, after its parent.
				if indent > 0 && current.window > 0 && current.source == key && current.runner == testRunnerGo {
					if current.details < maxReportedTestFailureDetails {
						current.details++
						found.Evidence = append(found.Evidence, where)
					}
					return
				}
			}
			found.Count++
			current.window = 0
			if found.Count == 1 {
				found.TAP = runner == testRunnerTAP
			}
			if found.Count > maxReportedTestFailures {
				return
			}
			found.Evidence = append(found.Evidence, where)
			current.source, current.runner = key, runner
			current.window, current.details, current.errorFollows = reportedTestFailureDetailWindow, 0, false
			return
		}
		if current.window == 0 || current.source != key {
			return
		}
		current.window--
		detail := false
		switch current.runner {
		case testRunnerTAP:
			trimmed := strings.TrimSpace(text)
			switch {
			case trimmed == "...":
				current.window = 0
			case current.errorFollows:
				// Skip the blank lines a block scalar may start with.
				if trimmed != "" {
					detail, current.errorFollows = true, false
				}
			case tapDetailLocation.MatchString(text):
				detail = true
			case tapDetailError.MatchString(text):
				if value := strings.TrimSpace(strings.TrimPrefix(trimmed, "error:")); strings.HasPrefix(value, "|") || strings.HasPrefix(value, ">") {
					current.errorFollows = true
				} else {
					detail = true
				}
			}
		case testRunnerGo:
			detail = goDetailLine.MatchString(text)
		}
		if detail && current.details < maxReportedTestFailureDetails {
			current.details++
			found.Evidence = append(found.Evidence, where)
		}
	})
	if found.Count == 0 {
		return nil
	}
	found.Summary = textlimit.PrefixUTF8WithinBytes(found.Evidence[0].Text, 240)
	if more := found.Count - 1; more == 1 {
		found.Summary += " (and 1 more failed test)"
	} else if more > 1 {
		found.Summary += " (and " + strconv.Itoa(more) + " more failed tests)"
	}
	return &found
}
