package diagnosiscommon

import (
	"bytes"
	"strings"

	"github.com/DeanStr/readyci-cli/pkg/preflightapi"
)

// DiagnosticLine retains the first event and line containing an emitted output
// line. A lifecycle message is already a complete record and has Message set.
type DiagnosticLine struct {
	EventIndex int
	Line       int
	Text       string
	Message    bool
	// StartUncertain means the line begins where earlier bytes may be
	// missing: after a log gap, before the stream's next newline. Its text may
	// be the suffix of a longer line.
	StartUncertain bool
}

// ForEachDiagnosticLine reconstructs log bytes before diagnostic filtering.
// Chunks may split skipped-test records, ANSI escapes and source paths. Never
// join different streams, services, steps, phases, runs or command invocations.
// Unfinished lines are bounded; missing bytes discard through the next newline.
func ForEachDiagnosticLine(events []preflightapi.RunEvent, visit func(DiagnosticLine)) {
	const maxLineBytes = 8192
	const maxSources = 64
	type source struct{ run, service string }
	type lineState struct {
		data       []byte
		eventIndex int
		line       int
		started    bool
		discard    bool
		uncertain  bool
	}
	type outputState struct {
		phase, step string
		streams     [2]lineState
		// unsynced streams have not yet seen a newline since missing bytes.
		unsynced [2]bool
	}
	// After a gap every stream may resume mid-line until its next newline.
	gaps := false
	states := make(map[source]*outputState)
	var order []*outputState
	flushLine := func(line *lineState) {
		if line.started && !line.discard {
			visit(DiagnosticLine{EventIndex: line.eventIndex, Line: line.line, Text: string(line.data), StartUncertain: line.uncertain})
		}
		*line = lineState{}
	}
	flushState := func(state *outputState) {
		// An unterminated stdout/stderr suffix still has its original event
		// location. Emit those suffixes in the order their records began.
		first, second := &state.streams[0], &state.streams[1]
		if second.started && (!first.started || second.eventIndex < first.eventIndex) {
			first, second = second, first
		}
		flushLine(first)
		flushLine(second)
	}
	flushAll := func() {
		for _, state := range order {
			flushState(state)
		}
		states = make(map[source]*outputState)
		order = nil
	}
	for index, event := range events {
		if primaryCommandFailureEvent(event) {
			// Scope control metadata is not authored diagnostic text, but the
			// wrapper writes it after the failed command's stderr: it ends
			// that command's unterminated stderr line.
			if state := states[source{event.RunID, event.Service}]; state != nil {
				flushLine(&state.streams[1])
			}
			continue
		}
		if event.Type == preflightapi.EventLogTruncated {
			// Dropped chunks leave a gap, so a pending fragment does not run
			// into the next chunk: drop it and its continuation. A stream with
			// nothing pending may resume mid-line. The API stores no stdout or
			// stderr after a run's first notice, so later drops on the worker
			// leave no stored chunks to join and each notice marks every gap.
			gaps = true
			for _, state := range order {
				for stream := range state.streams {
					if line := &state.streams[stream]; line.started {
						line.data, line.discard = nil, true
					} else {
						state.unsynced[stream] = true
					}
				}
			}
		}
		switch event.Type {
		case preflightapi.EventRunScheduled, preflightapi.EventVMStarting,
			preflightapi.EventCommandStarted, preflightapi.EventCommandExited:
			// The supplied slice belongs to a run. A command boundary also
			// separates partial sidecar output from another invocation.
			if event.Service == "" {
				flushAll()
			} else if state := states[source{event.RunID, event.Service}]; state != nil {
				flushState(state)
			}
		}
		if event.Message != "" {
			visit(DiagnosticLine{EventIndex: index, Text: event.Message, Message: true})
		}
		stream, log := EventStream(event)
		if !log {
			continue
		}
		key := source{event.RunID, event.Service}
		state := states[key]
		if state == nil {
			if len(states) == maxSources {
				flushAll()
			}
			state = &outputState{phase: event.Phase, step: event.Step}
			state.unsynced = [2]bool{gaps, gaps}
			states[key] = state
			order = append(order, state)
		} else if state.phase != event.Phase || state.step != event.Step {
			flushState(state)
			state.phase, state.step = event.Phase, event.Step
		}
		streamIndex := 0
		if stream == "stderr" {
			streamIndex = 1
		}
		line := &state.streams[streamIndex]
		data, err := event.DataBytes()
		if err != nil {
			*line = lineState{discard: true}
			continue
		}
		lineNumber := 1
		for len(data) != 0 {
			if !line.started {
				line.started, line.eventIndex, line.line = true, index, lineNumber
				line.uncertain = state.unsynced[streamIndex]
			}
			end := bytes.IndexByte(data, '\n')
			part := data
			if end >= 0 {
				part = data[:end]
			}
			if len(line.data)+len(part) > maxLineBytes {
				line.data, line.discard = nil, true
			} else if !line.discard {
				line.data = append(line.data, part...)
			}
			if end < 0 {
				break
			}
			state.unsynced[streamIndex] = false
			flushLine(line)
			data = data[end+1:]
			lineNumber++
		}
	}
	flushAll()
}

// DiagnosticSearchText filters complete emitted records rather than treating
// transport chunk boundaries as authored newlines.
func DiagnosticSearchText(events []preflightapi.RunEvent) string {
	var text strings.Builder
	ForEachDiagnosticLine(events, func(line DiagnosticLine) {
		cleaned := FilterTestNonFailureLines(StripDiagnosticANSI(line.Text))
		if cleaned != "" {
			text.WriteString(cleaned)
			text.WriteByte('\n')
		}
	})
	return text.String()
}
