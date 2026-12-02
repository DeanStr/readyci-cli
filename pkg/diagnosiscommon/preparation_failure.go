package diagnosiscommon

import (
	"regexp"
	"strings"

	"github.com/DeanStr/readyci-cli/pkg/preflightapi"
	"github.com/DeanStr/readyci-cli/pkg/textlimit"
)

var preparationHTTPFailure = regexp.MustCompile(`(?i)\b(?:HTTP(?:/[0-9.]+)?(?: error)?[ :=]+[45][0-9]{2}|(?:status(?: code)?|URL returned error)[ :=]+[45][0-9]{2}|[45][0-9]{2}\s+(?:service unavailable|bad gateway|gateway timeout|not found|forbidden|unauthorized|too many requests|internal server error))\b`)
var preparationFetchOperation = regexp.MustCompile(`(?i)(?:\b(?:failed to (?:fetch|download|pull)|could not (?:fetch|download)|downloading|fetching|pulling|curl|wget)\b|\bErr:[0-9]+\s+https?://)`)

// PreparationFailure records observed preparation facts. Callers retain their
// classification policy and authoritative terminal/worker failure precedence.
type PreparationFailure struct {
	Diagnostic          string
	Evidence            []preflightapi.RunFailureEvidence
	DownloadFailure     bool
	ReachabilityFailure bool
	// NoDiagnostic means the wrapper's failure marker proves preparation
	// failed but no output line names the error. Evidence then cites the last
	// line the command printed, if any, and the marker.
	NoDiagnostic bool
	// Output is the failed command's own output. StorageReport keeps only the
	// filesystem usage rows from the wrapper's later report, which may
	// corroborate a storage failure but cannot name or classify one;
	// StorageEvidence cites those rows.
	Output          string
	StorageReport   string
	StorageEvidence []preflightapi.RunFailureEvidence
}

// SetupDiagnosis reports a preparation setup or download failure. An empty
// classification leaves later analysis to inspect the full preparation output.
func (failure *PreparationFailure) SetupDiagnosis(observedKind, networkMode string) (classification, summary string) {
	download := failure.DownloadFailure || observedKind == preflightapi.ClassificationDependencyDownloadFailed
	if failure.NoDiagnostic && !download {
		return "", ""
	}
	classification = preflightapi.ClassificationEnvironmentSetupFailed
	summary = "Preparation output reports a failure."
	if download {
		classification = preflightapi.ClassificationDependencyDownloadFailed
		summary = "Dependency download failed during preparation."
		if strings.EqualFold(strings.TrimSpace(networkMode), preflightapi.DefaultNetworkMode) &&
			(failure.ReachabilityFailure || RegistryEgressReachabilityFailureText(strings.ToLower(failure.Output))) {
			classification = preflightapi.ClassificationNetworkNotAllowed
			summary = "Preparation required a download, but this run used network_mode: none."
		}
	}
	if failure.Diagnostic != "" {
		summary += " " + failure.Diagnostic
	}
	return classification, summary
}

// UnattributedPreparationClassification reports classifications that need
// evidence from the command that actually failed in preparation.
func UnattributedPreparationClassification(kind string) bool {
	switch kind {
	case preflightapi.ClassificationTestFailed, preflightapi.ClassificationBuildFailed,
		preflightapi.ClassificationLintFailed, preflightapi.ClassificationTypecheckFailed,
		preflightapi.ClassificationInternalError:
		return true
	}
	return false
}

// UndiagnosedSummary falls back to the preparation marker, using intact output
// to identify missing configuration when a worker reason is absent.
func (failure *PreparationFailure) UndiagnosedSummary(events []preflightapi.RunEvent, exitCode *int, primaryFailureReason string) (string, []preflightapi.RunFailureEvidence) {
	summary := "A preparation command failed without a recognizable error message."
	if primaryFailureReason != "" {
		return summary, failure.Evidence
	}
	missing := MissingEnvironmentConfigurationFromIntactEvents(WithoutPostFailureStderr(events), exitCode)
	if missing == nil {
		return summary, failure.Evidence
	}
	summary = "A preparation command failed: required environment configuration is missing."
	if missing.Variable != "" {
		summary = "A preparation command failed: required environment variable " + missing.Variable + " is not configured."
	}
	return summary, missing.MergeEvidence(failure.Evidence, 12)
}

// PreparationFailureFromEvents requires a nonzero exit and the final actual
// output scope to be preparation. A submitted wrapper, service log or stale
// preparation warning cannot establish this fact. Download evidence must be an
// emitted fetch operation plus HTTP/transport failure, without hostname rules.
// Inspection is bounded and fragments never cross streams or damaged bytes.
// Stderr after the primary failure marker is the wrapper's own retention and
// storage reporting: only its filesystem usage rows reach StorageReport.
func PreparationFailureFromEvents(events []preflightapi.RunEvent, exitCode *int) *PreparationFailure {
	if exitCode == nil || *exitCode == 0 {
		return nil
	}
	_, _, exit := commandInvocation(events)
	if exit != nil && (exit.ExitCode == nil || *exit.ExitCode != *exitCode) {
		return nil
	}
	// The storage report needs the invocation's log gaps, which the selected
	// scope omits.
	invocationStart, invocationEnd, _ := commandInvocation(events)
	invocation := events[invocationStart:invocationEnd]
	events = FinalCommandFailureEvents(events)
	if len(events) == 0 || events[0].Phase != "prepare" {
		return nil
	}
	failure := &PreparationFailure{}
	// Find the marker before the bounded output scan, which can stop early.
	var failureMarker, lastCommandLine preflightapi.RunFailureEvidence
	for index, event := range events {
		// Finish is authoritative: a marker with another exit code, such as
		// one written before the wrapper was killed, cannot explain the run.
		if primaryCommandFailureEvent(event) && *event.ExitCode == *exitCode {
			failureMarker = preflightapi.RunFailureEvidence{EventID: event.ID, Seq: EventSequence(event, index), Stream: "stderr", Text: preflightapi.CommandFailureScopeMessage}
		}
	}
	var output strings.Builder
	type lineState struct {
		text, previous string
		discard        bool
		where          preflightapi.RunFailureEvidence
	}
	pending := map[string]lineState{}
	var order []string
	var lastDiagnostic preflightapi.RunFailureEvidence
	scanCut := false
	var download preflightapi.RunFailureEvidence
	afterFailureMarker := false
	inspect := func(text string, previous string, where preflightapi.RunFailureEvidence) {
		text = strings.TrimSpace(stripANSISGR(text))
		if text == "" || DefiniteTestNonFailureLine(text) {
			return
		}
		if afterFailureMarker && where.Stream == "stderr" {
			return
		}
		output.WriteString(text)
		output.WriteByte('\n')
		where.Text = textlimit.PrefixUTF8WithinBytes(text, 500)
		lastCommandLine = where
		lower := strings.ToLower(text)
		if ContainsAny(lower, "error", "failed", "cannot", "not found", "no such file", "unavailable", "denied", "missing", "no space left", "quota exceeded") {
			lastDiagnostic = where
		}
		window := previous + "\n" + text
		transport := RegistryTransportFailureText(lower)
		fetch := preparationFetchOperation.MatchString(window) || ContainsAny(strings.ToLower(window),
			"npm err!", "npm error", "err_pnpm", "warning: retrying after connection broken", "spurious network error", "reading http", "get \"http", "request to http")
		if (preparationHTTPFailure.MatchString(text) || transport) && fetch {
			download = where
			failure.ReachabilityFailure = RegistryEgressReachabilityFailureText(lower)
		}
	}
	finish := func() *PreparationFailure {
		failure.Output = output.String()
		// A separate pass keeps the rows when verbose output ends the scan.
		failure.StorageReport, failure.StorageEvidence = postFailureStorageRows(invocation, events[0], 1<<20)
		if download.Text != "" {
			failure.DownloadFailure = true
			failure.Diagnostic = textlimit.PrefixUTF8WithinBytes(download.Text, 180)
			failure.Evidence = []preflightapi.RunFailureEvidence{download}
		} else if lastDiagnostic.Text != "" {
			failure.Diagnostic = textlimit.PrefixUTF8WithinBytes(lastDiagnostic.Text, 180)
			failure.Evidence = []preflightapi.RunFailureEvidence{lastDiagnostic}
		} else if failureMarker.Text != "" {
			// The last printed line is evidence, not the diagnosis: it may be
			// an earlier success message from the same preparation scope. A
			// scan that stopped at its limit never saw that line, so only the
			// marker is cited.
			failure.NoDiagnostic = true
			if lastCommandLine.Text != "" && !scanCut {
				failure.Evidence = append(failure.Evidence, lastCommandLine)
			}
			failure.Evidence = append(failure.Evidence, failureMarker)
		} else {
			// Without the marker, an earlier successful preparation message
			// does not establish where a later silent command failed in an
			// incomplete log stream.
			return nil
		}
		return failure
	}
	remaining := 1 << 20
	for index, event := range events {
		if primaryCommandFailureEvent(event) {
			// The wrapper writes this marker to the command's stderr once the
			// failed command exits, so the command's own stderr precedes it.
			// Stdout is a separate pipe whose last lines can still follow.
			if line, known := pending["stderr"]; known && !afterFailureMarker {
				if !line.discard && line.text != "" {
					inspect(line.text, line.previous, line.where)
				}
				pending["stderr"] = lineState{}
			}
			afterFailureMarker = true
			continue
		}
		stream, log := EventStream(event)
		if !log || event.Service != "" || PostRunArtifactWarning(event) {
			continue
		}
		line, known := pending[stream]
		if !known {
			order = append(order, stream)
		}
		// Avoid decoding unbounded base64 merely to discover the inspection cap.
		if len(event.DataBase64) > (remaining+2)/3*4 {
			scanCut = true
			return finish()
		}
		data, err := event.DataBytes()
		if err != nil {
			pending[stream] = lineState{discard: true}
			continue
		}
		if len(data) > remaining {
			scanCut = true
			return finish()
		}
		remaining -= len(data)
		parts := strings.Split(string(data), "\n")
		for number, part := range parts {
			if line.text == "" && !line.discard {
				line.where = preflightapi.RunFailureEvidence{EventID: event.ID, Seq: EventSequence(event, index), Stream: stream, Line: number + 1}
			}
			if len(line.text)+len(part) > 8192 {
				line = lineState{discard: true}
			} else if !line.discard {
				line.text += part
			}
			// The final split part is an unfinished line, including an empty
			// suffix after a newline. Do not join it to another output source.
			if number == len(parts)-1 {
				break
			}
			if !line.discard {
				inspect(line.text, line.previous, line.where)
				line = lineState{previous: textlimit.PrefixUTF8WithinBytes(line.text, 8192)}
			} else {
				line = lineState{}
			}
		}
		pending[stream] = line
	}
	for _, stream := range order {
		line := pending[stream]
		if !line.discard && line.text != "" {
			inspect(line.text, line.previous, line.where)
		}
	}
	return finish()
}

// postFailureStorageRows returns the df data rows in the scope's stderr after
// its failure marker, reading at most limit bytes of that report and, under a
// separate budget, other steps' stderr for the worker's report, so verbose
// cleanup cannot crowd the report out. A log gap
// can cut a row, so the row it interrupts is dropped; after a gap the worker
// may drop more chunks unmarked, so no row is joined across events.
func postFailureStorageRows(events []preflightapi.RunEvent, scope preflightapi.RunEvent, limit int) (string, []preflightapi.RunFailureEvidence) {
	// The /cache rows support a cache storage diagnosis; the worker reports
	// workspace and scratch rows before them, so they are cited first.
	const maxEvidenceRows = 4
	var rows strings.Builder
	var cacheEvidence, otherEvidence []preflightapi.RunFailureEvidence
	var where preflightapi.RunFailureEvidence
	pendingInScope, workerReport := false, false
	keep := func(line string, inScope bool) {
		line = strings.TrimSpace(stripANSISGR(line))
		switch {
		case strings.HasPrefix(line, "readyci: ") && strings.Contains(line, "filesystem usage after command failed"):
			workerReport = true
			return
		case strings.HasPrefix(line, "Filesystem "):
			return
		case !FilesystemUsageRow(line):
			workerReport = false
			return
		case !inScope && !workerReport:
			return
		}
		rows.WriteString(line)
		rows.WriteByte('\n')
		where.Text = textlimit.PrefixUTF8WithinBytes(line, 500)
		fields := strings.Fields(line)
		if mount := fields[len(fields)-1]; mount == "/cache" || strings.HasPrefix(mount, "/cache/") {
			if len(cacheEvidence) < maxEvidenceRows {
				cacheEvidence = append(cacheEvidence, where)
			}
		} else if len(otherEvidence) < maxEvidenceRows {
			otherEvidence = append(otherEvidence, where)
		}
	}
	// Rows come from the failed scope's own stderr after its marker, and from
	// the worker's report after the command exits, which inherits the tags of
	// whatever step ran last, such as an always step. Other steps' output
	// cannot corroborate the failure.
	pending, discard, afterMarker, gap := "", false, false, false
	lastTags := scope.Phase + "\x00" + scope.Step
	// Other steps' output is read only to find the worker's report.
	otherLimit := 16 << 20
	for index, event := range events {
		if event.Type == preflightapi.EventLogTruncated {
			pending, discard, gap = "", true, true
			continue
		}
		if event.Service != "" || event.RunID != scope.RunID {
			continue
		}
		inScope := event.Phase == scope.Phase && event.Step == scope.Step
		if inScope && primaryCommandFailureEvent(event) {
			// The marker ends the line before it; its report starts fresh.
			pending, discard, afterMarker = "", false, true
			continue
		}
		stream, log := EventStream(event)
		if !afterMarker || !log || stream != "stderr" {
			continue
		}
		if tags := event.Phase + "\x00" + event.Step; tags != lastTags {
			// Scope markers end stderr lines, so a row never spans two of its
			// scopes: a fragment left by the previous scope lost its end, and
			// the worker's report starts within one scope. Stdout carries its
			// own tags and cannot interrupt a stderr row.
			if pending != "" {
				pending, discard = "", false
			}
			workerReport, lastTags = false, tags
		}
		budget := &limit
		if !inScope {
			budget = &otherLimit
		}
		if len(event.DataBase64) > (*budget+2)/3*4 {
			// Skipped bytes end the line they interrupt.
			pending, discard = "", true
			continue
		}
		data, err := event.DataBytes()
		if err != nil {
			continue
		}
		if len(data) > *budget {
			pending, discard = "", true
			continue
		}
		*budget -= len(data)
		chunk := string(data)
		for line := 1; ; line++ {
			if pending == "" && !discard {
				where = preflightapi.RunFailureEvidence{EventID: event.ID, Seq: EventSequence(event, index), Stream: stream, Line: line}
				pendingInScope = inScope
			}
			newline := strings.IndexByte(chunk, '\n')
			if newline < 0 {
				break
			}
			if !discard {
				keep(pending+chunk[:newline], pendingInScope)
			}
			pending, discard, chunk = "", false, chunk[newline+1:]
		}
		// df rows are short: drop an overlong line through its newline
		// rather than copying a growing prefix for every event.
		if !discard && (gap && chunk != "" || len(pending)+len(chunk) > 8192) {
			pending, discard = "", true
		} else if !discard {
			pending += chunk
		}
	}
	if !discard {
		keep(pending, pendingInScope)
	}
	evidence := append(cacheEvidence, otherEvidence...)
	return rows.String(), evidence[:min(len(evidence), maxEvidenceRows)]
}
