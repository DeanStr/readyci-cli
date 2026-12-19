package main

import (
	"fmt"
	"regexp"
	"slices"
	"strings"

	"github.com/DeanStr/readyci-cli/pkg/diagnosiscommon"
	"github.com/DeanStr/readyci-cli/pkg/netpolicy"
	"github.com/DeanStr/readyci-cli/pkg/preflightapi"
)

const (
	networkAdvisoryLogLimit  = 1 << 20
	networkAdvisorySources   = 16
	networkAdvisoryLineLimit = 4096
	networkAdvisoryHostLimit = 3
)

// Resolver and connection errors name the host in these positions (Go, curl,
// Node.js, Python, Java, apt and wget). Only lines that also report a
// resolution or reachability failure are inspected.
var unreachableHostPatterns = []*regexp.Regexp{
	regexp.MustCompile(`\blookup ([a-z0-9.-]+)`),
	regexp.MustCompile(`could not resolve host:? ['‘"]?([a-z0-9.-]+)`),
	regexp.MustCompile(`\b(?:enotfound|eai_again) ([a-z0-9.-]+)`),
	regexp.MustCompile(`(?:failed to resolve|temporary failure resolving|unable to resolve host address) ['‘"]([a-z0-9.-]+)`),
	regexp.MustCompile(`unknownhostexception: ([a-z0-9.-]+)`),
	// Maven Surefire abbreviates UnknownHostException in its failure summary.
	regexp.MustCompile(`» unknownhost ([a-z0-9.-]+)`),
	regexp.MustCompile(`unknown host:? ['‘"]?([a-z0-9.-]+)`),
	regexp.MustCompile(`\bhost='([a-z0-9.-]+)'`),
	regexp.MustCompile(`\bresolving ([a-z0-9.-]+)\.{3} failed`),
}

// Names that cannot be public egress destinations, so an allowlist entry
// would not help.
var nonPublicHostSuffixes = []string{".local", ".localhost", ".internal", ".lan", ".home.arpa", ".svc", ".test", ".example", ".invalid"}

type commandAdvisories struct {
	network        string
	maven          string
	frameworkFrame bool
	git            string
}

// Inspect only bounded command output. These hints never establish a verdict
// or authorize widening the run's network policy.
func inspectCommandFailures(status, networkMode string, allowlist []string, events []preflightapi.RunEvent, primaryFile string) commandAdvisories {
	var hints commandAdvisories
	if status != preflightapi.StatusFailed && status != preflightapi.StatusTimedOut {
		return hints
	}
	permitted := map[string]bool{}
	for _, entry := range allowlist {
		if target, err := netpolicy.AllowlistTarget(entry); err == nil && target != "" {
			permitted[target] = true
		}
	}
	var hosts []string
	var maven string
	scanCommandOutputLines(events, func(line string) {
		line = strings.TrimSpace(diagnosiscommon.StripDiagnosticANSI(line))
		if strings.Contains(line, "fatal: ambiguous argument '") && strings.Contains(line, "...HEAD': unknown revision or path") {
			hints.git = "Git could not resolve the comparison range. Hosted snapshots have a synthetic baseline. sync.git_describe supplies version metadata only. The job needs the real comparison ref and merge history. For an authorized public checkout, see the setup reference on Git comparisons. Otherwise report missing inputs and keep the comparison enabled."
		}
		if strings.HasSuffix(primaryFile, ".java") && strings.Contains(line, "("+primaryFile+":") &&
			(strings.HasPrefix(line, "at java.") || strings.HasPrefix(line, "at sun.") ||
				strings.HasPrefix(line, "at jdk.internal.") || strings.HasPrefix(line, "at org.apache.maven.")) {
			hints.frameworkFrame = true
		}
		if networkMode != "none" && networkMode != "allowlist" {
			return
		}
		// Optional plugins may log many DNS exceptions before Maven reports
		// the failing goal. Prefer hosts in explicit errors over those traces.
		var source string
		if strings.HasPrefix(line, "[ERROR]") {
			switch {
			case strings.Contains(line, "» UnknownHost "):
				source = "Maven Surefire"
			case strings.Contains(line, "error: Error fetching URL:") && strings.Contains(line, "java.net.UnknownHostException:"):
				source = "Maven Javadoc"
			}
		}
		if source != "" && maven == "" {
			maven = source
			hosts = nil
		} else if source != "" && source != maven {
			maven = "Maven"
		}
		if (source == "" && maven != "") || len(hosts) == networkAdvisoryHostLimit {
			return
		}
		for _, host := range unreachableHosts(line) {
			if !permitted[host] && !slices.Contains(hosts, host) {
				hosts = append(hosts, host)
				if len(hosts) == networkAdvisoryHostLimit {
					break
				}
			}
		}
	})
	if len(hosts) == 0 {
		return hints
	}
	listed := strings.Join(hosts, ", ")
	reporter := "Command output"
	if maven != "" {
		reporter = maven
		hints.maven = maven + " reported a name resolution error for " + listed + "."
	}
	const secondary = " This secondary guidance does not replace the terminal failure."
	if networkMode == "none" {
		hints.network = fmt.Sprintf("%s reports unreachable hosts with networking disabled: %s. If required, fetch dependencies via network.warm_allowlist or use a check-specific allowlist.%s", reporter, listed, secondary)
	} else {
		hints.network = fmt.Sprintf("%s reports unreachable hosts outside the run's allowlist: %s. Confirm each host is required before adding it to the check's network_allowlist.%s", reporter, listed, secondary)
	}
	return hints
}

func unreachableHosts(line string) []string {
	lower := strings.ToLower(line)
	// Bundler names the compact index separately from the Gemfile source.
	if rest, ok := strings.CutPrefix(lower, "could not reach host "); ok {
		name, _, _ := strings.Cut(rest, " ")
		if host := publicHostname(name); host != "" {
			return []string{host}
		}
		return nil
	}
	if !diagnosiscommon.RegistryEgressReachabilityFailureText(lower) && !strings.Contains(lower, "unknownhost") && !strings.Contains(lower, "unknown host") {
		return nil
	}
	var hosts []string
	for _, pattern := range unreachableHostPatterns {
		for _, match := range pattern.FindAllStringSubmatch(lower, -1) {
			if host := publicHostname(match[1]); host != "" {
				hosts = append(hosts, host)
			}
		}
	}
	return hosts
}

func publicHostname(candidate string) string {
	host, err := netpolicy.AllowlistTarget(strings.Trim(candidate, ".-"))
	if err != nil || host == "" || !strings.Contains(host, ".") {
		return ""
	}
	label := host[strings.LastIndex(host, ".")+1:]
	if !strings.HasPrefix(label, "xn--") && strings.IndexFunc(label, func(r rune) bool { return r < 'a' || r > 'z' }) >= 0 {
		// Public IPv4 targets are valid allowlist entries too.
		if strings.Count(host, ".") != 3 || strings.Trim(host, "0123456789.") != "" {
			return ""
		}
	}
	for _, suffix := range nonPublicHostSuffixes {
		if strings.HasSuffix(host, suffix) {
			return ""
		}
	}
	return host
}

// scanCommandOutputLines visits complete lines of the run's own stdout and
// stderr. Chunks are joined only within one stream, phase and step; service
// output, lifecycle events and undecodable chunks are skipped. Inspection is
// bounded by total bytes, distinct sources and line length.
func scanCommandOutputLines(events []preflightapi.RunEvent, visit func(string)) {
	type source struct{ stream, phase, step string }
	partial := map[source]string{}
	var order []source
	remaining := networkAdvisoryLogLimit
	emit := func(line string) {
		if len(line) > networkAdvisoryLineLimit {
			line = line[:networkAdvisoryLineLimit]
		}
		visit(line)
	}
	for _, event := range events {
		if event.Service != "" || (event.Type != preflightapi.EventStdout && event.Type != preflightapi.EventStderr) {
			continue
		}
		key := source{event.Type, event.Phase, event.Step}
		if _, known := partial[key]; !known {
			if len(partial) >= networkAdvisorySources {
				continue
			}
			order = append(order, key)
		}
		if remaining == 0 {
			break
		}
		data, err := event.DataBytes()
		if err != nil {
			// Never join text across an undecodable chunk.
			partial[key] = ""
			continue
		}
		if len(data) > remaining {
			data = data[:remaining]
		}
		remaining -= len(data)
		lines := strings.Split(partial[key]+string(data), "\n")
		for _, line := range lines[:len(lines)-1] {
			emit(line)
		}
		tail := lines[len(lines)-1]
		if len(tail) > networkAdvisoryLineLimit {
			tail = tail[len(tail)-networkAdvisoryLineLimit:]
		}
		partial[key] = tail
	}
	for _, key := range order {
		if partial[key] != "" {
			emit(partial[key])
		}
	}
}

// A skipped test or a JVM stack frame is a poor edit target. Keep the
// recorded diagnosis and any concrete test failure intact.
func refineCommandRepair(repair *agentRepairPacket, hints commandAdvisories) {
	if repair.FailingTest != "" {
		return
	}
	summary := repair.Summary
	testFailed := repair.Classification == preflightapi.ClassificationTestFailed
	switch {
	case testFailed && hints.git != "" && strings.HasPrefix(summary, "SKIPPED "):
		repair.Summary = "Git could not resolve the comparison range."
	case (testFailed || repair.Classification == preflightapi.ClassificationBuildFailed) &&
		hints.maven != "" && hints.frameworkFrame && (strings.HasPrefix(summary, "at ") ||
		strings.Contains(summary, "at java.base/") || strings.Contains(summary, "java.net.")):
		repair.Summary = hints.maven
	default:
		return
	}
	repair.PrimaryFile = ""
	repair.TargetFiles = nil
}
