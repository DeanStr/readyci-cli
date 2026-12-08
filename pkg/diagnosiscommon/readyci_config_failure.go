package diagnosiscommon

import (
	"encoding/json"
	"strings"
)

// ReadyCIConfigFailureText reports whether lower-cased output shows Ready CI
// rejecting, or failing to find, its configuration. The service and the CLI's
// local diagnosis both use it, so the two cannot drift.
//
// A configuration error names the file as its source: "PATH/.readyci.yml:
// message". The CLI reports a missing file in its own voice: "readyci: no
// .readyci.yml found". The file name alone is not evidence. A repository's own
// formatter or linter lists the file like any other, with nothing after the
// name or with a position such as ".readyci.yml:12:3:", and that is the
// repository's check failing, not a rejected configuration.
func ReadyCIConfigFailureText(commandLower, lower string) bool {
	if strings.Contains(lower, `"readyci.cli.v1"`) && structuredConfigFailure(lower) {
		return true
	}
	lines := strings.Split(lower, "\n")
	doctor := ContainsAny(commandLower, "readyci doctor", "preflight doctor")
	for _, line := range lines {
		switch strings.TrimSpace(line) {
		case "doctor: readyci":
			doctor = true
		case "fail: --check requires .readyci.yml or .readyci.yaml":
			if doctor {
				return true
			}
		}
		if ContainsAny(line, ".readyci.yml: ", ".readyci.yaml: ") || cliMissingConfigLine(line) {
			return true
		}
	}
	// "yaml: " is the YAML decoder's own prefix. Without the space it also
	// matches a position reported in any .yaml file.
	markers := []string{"yaml: ", "invalid config", "unknown config key"}
	if !ContainsAny(lower, markers...) {
		return false
	}
	if ContainsAny(commandLower, "readyci config", "preflight config", "readyci setup", "preflight setup") {
		return true
	}
	for _, line := range lines {
		if ContainsAny(line, "readyci", "preflight") && ContainsAny(line, markers...) {
			return true
		}
	}
	return false
}

// The CLI can emit either one JSON line or an indented document amid other
// output. Only a complete Ready CI error envelope identifies its classification.
func structuredConfigFailure(output string) bool {
	for output != "" {
		line, rest, _ := strings.Cut(output, "\n")
		if strings.HasPrefix(strings.TrimSpace(line), "{") {
			var envelope struct {
				SchemaVersion string `json:"schema_version"`
				OK            *bool  `json:"ok"`
				Error         struct {
					Classification string `json:"classification"`
				} `json:"error"`
			}
			decoder := json.NewDecoder(strings.NewReader(output))
			err := decoder.Decode(&envelope)
			if err == nil && envelope.SchemaVersion == "readyci.cli.v1" && envelope.OK != nil && !*envelope.OK && envelope.Error.Classification == "config_invalid" {
				return true
			}
			if end := decoder.InputOffset(); end > 0 {
				// Decode consumed the whole object, including on a field type
				// error. Its nested objects are part of the same log record.
				_, rest, _ = strings.Cut(output[end:], "\n")
			} else if syntax, ok := err.(*json.SyntaxError); ok {
				// A new log record may start on the line where parsing failed.
				// Retry that line once, skipping all the preceding parsed lines.
				if start := strings.LastIndexByte(output[:syntax.Offset-1], '\n') + 1; start > 0 {
					rest = output[start:]
				}
			} else {
				// A truncated object consumed the rest of the input.
				return false
			}
		}
		output = rest
	}
	return false
}

// cliMissingConfigLine matches the CLI's errors that it has no configuration
// to read: "readyci: no .readyci.yml found", "readyci: no .readyci.yml or
// .readyci.yaml found" and "readyci: --check requires .readyci.yml". The
// notice "readyci: no .readyci.yml found; inferred 2 check(s): ..." continues
// past "found": the CLI then ran with inferred checks, so it is not an error.
func cliMissingConfigLine(line string) bool {
	const voice = "readyci: "
	index := strings.Index(line, voice)
	if index < 0 {
		return false
	}
	message := strings.TrimSpace(line[index+len(voice):])
	switch message {
	case "configuration required: add the repository's documented test command to .readyci.yml before running setup",
		"project id is required for a non-local ready ci api; set project in .readyci.yml, readyci_project_id, or --project":
		return true
	}
	if strings.HasPrefix(message, "no .readyci.y") && strings.HasSuffix(message, " found") {
		return true
	}
	return ContainsAny(message, " requires .readyci.yml", " requires .readyci.yaml")
}
