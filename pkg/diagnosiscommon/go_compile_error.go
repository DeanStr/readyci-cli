package diagnosiscommon

import (
	"strings"

	"github.com/DeanStr/readyci-cli/pkg/preflightapi"
)

// GoCompileErrorFromEvents returns the first Go toolchain diagnostic at a
// repository source path in scope, the failing command's scope taken from
// events, or "". Each prepare entry logs as its own step, so the scope holds
// only the entry that failed, and a file:line:column: record it printed at a
// repository path is the type checker's, parser's, vet's or a linter's report
// on that code, whatever its wording. Optimization notes and cgo's warnings
// share the format but fail nothing. It returns the record, not its file: the
// go command prints paths relative to its working directory, which the log
// does not record.
//
// Only intact lines count: a log gap may cut a record. A clipped tail's first
// line on each stream is removed before diagnosis (WithoutClippedLineStarts).
func GoCompileErrorFromEvents(events, scope []preflightapi.RunEvent) string {
	// Marker-selected scopes omit log gap notices; the reader needs them to
	// drop a record a gap cut, which would otherwise end the log looking whole.
	scope = WithoutPostFailureStderr(finalCommandFailureEventsWithLogGaps(events, scope))
	record := ""
	ForEachDiagnosticLine(scope, func(line DiagnosticLine) {
		if record != "" || line.Message || line.StartUncertain || !strings.Contains(line.Text, ".go:") {
			return
		}
		text := line.Text
		if strings.Contains(text, "\x1b") {
			text = StripDiagnosticANSI(text)
		}
		if path, message, ok := parseGoCompilerRecord(text); ok && RepositorySourcePath(path) && !goCompilerNote(message) {
			record = strings.TrimSpace(text)
		}
	})
	return record
}

// goCompilerNotePrefixes and goCompilerNoteFragments recognize the reports a
// successful build prints in the diagnostic format: optimization notes
// (-gcflags=-m), the -d debug flags' reports, and cgo's C compiler warnings
// and notes. Indented -m=2 explanations follow the position, as no diagnostic
// does.
var goCompilerNotePrefixes = []string{
	"can inline ", "cannot inline ", "inlining call to ", "cannot devirtualize ", "devirtualizing ",
	"moved to heap: ", "leaking param", "leaking closure", "marking ", "zero-copy ", "loop variable ",
	"open-coded defer", "stack-allocated defer", "heap-allocated defer",
	"Found ", "Proved ", "Disproved ", "Induction variable", "warning: ", "note: ",
}

var goCompilerNoteFragments = []string{
	" escapes to heap", " does not escape", " leaks to ", " capturing by ", " ignoring self-assignment",
}

// goCompilerNote reports a record a successful build prints. A fragment
// counts outside quoted source text: an error may quote a literal holding a
// note's phrase.
func goCompilerNote(message string) bool {
	if strings.TrimLeft(message, " \t") != message {
		return true
	}
	for _, prefix := range goCompilerNotePrefixes {
		if strings.HasPrefix(message, prefix) {
			return true
		}
	}
	return ContainsAny(withoutQuotedText(message), goCompilerNoteFragments...)
}

// withoutQuotedText removes "..." and `...` spans, honoring backslash
// escapes inside double quotes.
func withoutQuotedText(message string) string {
	if !strings.ContainsAny(message, "\"`") {
		return message
	}
	var kept strings.Builder
	var quote byte
	for index := 0; index < len(message); index++ {
		switch char := message[index]; {
		case quote == 0 && (char == '"' || char == '`'):
			quote = char
		case quote == 0:
			kept.WriteByte(char)
		case quote == '"' && char == '\\':
			index++
		case char == quote:
			quote = 0
		}
	}
	return kept.String()
}
