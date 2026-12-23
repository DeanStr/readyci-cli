package diagnosiscommon

import (
	"regexp"
	"strings"

	"github.com/DeanStr/readyci-cli/pkg/textlimit"
)

// npm ends a failed command of its own with "npm error code CODE" and the
// reason on the lines after it. A failed package script reports ELIFECYCLE or
// the script's numeric exit status instead, which says nothing about npm.
var npmErrorCodeLine = regexp.MustCompile(`^npm (?:ERR!|error) code (E[A-Z][A-Z0-9_]*)$`)

// NPMCommandError returns a one-line summary of the last error npm reported
// for a command of its own, such as an install it refused, or "" when output
// holds none.
func NPMCommandError(output string) string {
	lines := strings.Split(output, "\n")
	for index := len(lines) - 1; index >= 0; index-- {
		match := npmErrorCodeLine.FindStringSubmatch(strings.TrimRight(stripANSISGR(lines[index]), "\r "))
		if match == nil || match[1] == "ELIFECYCLE" {
			continue
		}
		summary := "npm stopped with " + match[1]
		for _, next := range lines[index+1:] {
			next = strings.TrimSpace(stripANSISGR(next))
			reason, found := strings.CutPrefix(next, "npm error")
			if !found {
				reason, found = strings.CutPrefix(next, "npm ERR!")
			}
			if !found || reason != "" && !strings.HasPrefix(reason, " ") {
				break
			}
			if reason = strings.TrimSpace(reason); reason != "" && !strings.HasPrefix(reason, "code ") {
				summary += ": " + reason
				break
			}
		}
		return textlimit.PrefixUTF8WithinBytes(summary, 240)
	}
	return ""
}
