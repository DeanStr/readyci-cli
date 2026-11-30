package main

import (
	"regexp"
	"strings"

	"github.com/DeanStr/readyci-cli/pkg/diagnosiscommon"
	"github.com/DeanStr/readyci-cli/pkg/preflightapi"
)

var localDiagnosisFileLinePattern = regexp.MustCompile(`(?:^|[^A-Za-z0-9_./@-])([A-Za-z0-9_./@-]+\.[A-Za-z0-9_+-]+)(?::[0-9]+(?::[0-9]+)?|\([0-9]+,[0-9]+\))`)

var localDiagnosisPytestFailedPattern = regexp.MustCompile(`(?i)\bFAILED\s+([A-Za-z0-9_./-]+\.py)(?:::|\s|$)`)

var localDiagnosisPythonMissingModulePattern = regexp.MustCompile(`(?i)(?:modulenotfounderror:\s*)?no module named ['"]([^'"]+)['"]`)

var localDiagnosisTSDiagnosticPattern = regexp.MustCompile(`(?i)\bTS[0-9]{3,5}\b`)

var localDiagnosisAssertionPattern = regexp.MustCompile(`\b(?:expected|want)\b.*\b(?:got|received|actual)\b|\b(?:got|received|actual)\b.*\b(?:expected|want)\b|\b(?:expected|received)\s*:`)

var localDiagnosisMypyDiagnosticPattern = regexp.MustCompile(`(?im)^\s*(?:[A-Z]:)?[^:\n]+\.pyi?:[0-9]+(?::[0-9]+)?:\s+error:\s+`)

var localDiagnosisMypySummaryPattern = regexp.MustCompile(`(?im)^\s*found\s+[0-9]+\s+errors?\s+in\s+[0-9]+\s+files?\s+\(checked\s+[0-9]+\s+source\s+files?\)\s*$`)

var localDiagnosisPyrightDiagnosticPattern = regexp.MustCompile(`(?im)^\s*(?:[A-Z]:)?[^:\n]+\.pyi?:[0-9]+:[0-9]+\s+-\s+error:\s+`)

var localDiagnosisRegistryHTTPFailurePattern = regexp.MustCompile(`(?i)\b(?:(?:http(?:/[0-9.]+)?(?:\s+error)?|(?:response\s+)?status(?:\s+code)?(?:\s+does\s+not\s+indicate\s+success)?|npm\s+(?:err!|error))(?:\s*[:=]\s*|\s+)[45][0-9]{2}|(?:got|received|returned)\s+(?:an?\s+)?[45][0-9]{2}(?:\s+response)?|[45][0-9]{2}\s+(?:(?:client|server)\s+error:\s+)?(?:unauthorized|forbidden|not\s+found|gone|request\s+timeout|too\s+many\s+requests|internal\s+server\s+error|bad\s+gateway|service\s+unavailable|gateway\s+timeout))\b`)

var localDiagnosisCurlFailureCodePattern = regexp.MustCompile(`(?i)\bcurl:\s*\(([0-9]{1,3})\)`)

var localDiagnosisHTTP413Pattern = regexp.MustCompile(`\b(?:(?:http(?:/[0-9.]+)?|status(?:\s+code)?)(?:\s*:\s*|\s+)413|413\s+(?:request entity too large|payload too large|content too large))\b`)

var localLogDeliveryFailurePattern = regexp.MustCompile(`(?i)(?:^|; )log delivery incomplete:`)

var localArtifactUploadFailurePattern = regexp.MustCompile(`(?i)(?:^|; )artifact upload failed:`)

const localGoToolchainDownloadFailureMarker = "readyci: go toolchain download failed:"

func localAnalyzeRunFailure(status, command string, exitCode *int, events []preflightapi.RunEvent, failureReason string) preflightapi.RunFailureAnalysis {
	return localAnalyzeRunFailureWithNetworkMode(status, command, exitCode, events, failureReason, "")
}

func localAnalyzeRunFailureWithNetworkMode(status, command string, exitCode *int, events []preflightapi.RunEvent, failureReason, networkMode string) preflightapi.RunFailureAnalysis {
	status = strings.TrimSpace(status)
	primaryFailureReason := localPrimaryWorkerFailureReason(failureReason, events)
	switch {
	case status == preflightapi.StatusSucceeded:
		return preflightapi.RunFailureAnalysis{Classification: preflightapi.ClassificationSuccess, Confidence: 1, Retryable: false, AgentAction: preflightapi.AgentActionNone, Summary: "The run passed."}
	case localPendingRunStatus(status) && (exitCode == nil || *exitCode == 0):
		return preflightapi.RunFailureAnalysis{Classification: preflightapi.ClassificationPending, Confidence: 0.55, Retryable: false, AgentAction: preflightapi.AgentActionWait, Summary: "The run is not terminal yet."}
	case status == preflightapi.StatusTimedOut:
		return localFailureAnalysis(preflightapi.ClassificationTimeout, 0.7, "The run timed out.", primaryFailureReason)
	case status == preflightapi.StatusCancelled:
		return localFailureAnalysis(preflightapi.ClassificationCancelled, 0.7, "The run was cancelled.", primaryFailureReason)
	case status == preflightapi.StatusUploadExpired:
		return localFailureAnalysis(preflightapi.ClassificationSyncFailed, 0.7, "The source upload expired before the run could start.", primaryFailureReason)
	case status == preflightapi.StatusDenied:
		return localFailureAnalysis(preflightapi.ClassificationPolicyDenied, 0.8, "The run was denied by project policy.", primaryFailureReason)
	}

	evidence := localEvidenceFromEvents(events, 12)
	primaryEvidence := evidence
	primaryEvents := diagnosiscommon.WithoutServiceEvents(events)
	if len(primaryEvents) != len(events) {
		primaryEvidence = localEvidenceFromEvents(primaryEvents, 12)
	}
	lifecycleReason := ""
	for _, event := range events {
		if event.Service == "" && (event.Type == preflightapi.EventRunFailed || event.Type == preflightapi.EventCommandExited) {
			lifecycleReason += "\n" + localPrimaryWorkerFailureReason(event.Message, events)
		}
	}
	if scope := diagnosiscommon.FinalCommandFailureEvents(primaryEvents); len(scope) != 0 {
		for index, event := range primaryEvents {
			if &primaryEvents[index] == &scope[0] {
				break
			}
			if _, log := diagnosiscommon.EventStream(event); log {
				primaryEvidence = localEvidenceFromEvents(scope, 12)
				break
			}
		}
		primaryEvents = scope
	}
	observedText := primaryFailureReason + lifecycleReason + "\n" + localRunEventSearchText(primaryEvents)
	analysisText := command + "\n" + observedText
	analysisLower := strings.ToLower(analysisText)
	for _, reason := range strings.Split(failureReason, "; ") {
		if localContainsAny(strings.ToLower(reason), "firecracker shutdown failed", "remove firecracker cgroup", "terminate firecracker cgroup", "firecracker containment failure") {
			analysis := localFailureAnalysis(preflightapi.ClassificationWorkerInternalError, 0.7, localDefaultSummary(preflightapi.ClassificationWorkerInternalError), reason)
			analysis.Evidence = evidence
			return analysis
		}
	}
	if artifactFailureKind := localTerminalArtifactUploadFailureClassification(failureReason, events); artifactFailureKind != "" {
		analysis := localFailureAnalysis(artifactFailureKind, 0.65, localDefaultSummary(artifactFailureKind), failureReason)
		analysis.PrimaryFile = localPrimaryFileFromEvidence(evidence)
		analysis.Evidence = evidence
		return analysis
	}
	if localContainsAny(strings.ToLower(primaryFailureReason+lifecycleReason),
		"agent protocol closed before command_exit", "agent protocol decode failed before command_exit",
		"agent protocol received unexpected message", "agent command_exit missing exit_code", "agent command_exit invalid exit_code") {
		analysis := localFailureAnalysis(preflightapi.ClassificationWorkerInternalError, 0.7, localDefaultSummary(preflightapi.ClassificationWorkerInternalError), strings.TrimSpace(primaryFailureReason+lifecycleReason))
		analysis.Evidence = evidence
		return analysis
	}
	if diagnosiscommon.RuntimePreparationFailed(events, exitCode) {
		analysis := localFailureAnalysis(preflightapi.ClassificationEnvironmentSetupFailed, 1,
			"Required runtime preparation failed before repository commands started; inspect preparation logs.", "")
		analysis.Evidence = evidence
		return analysis
	}
	// Without a recorded failed command exit, a primary artifact-transfer
	// failure retains the existing delivery classification, even with prep logs.
	if strings.HasPrefix(strings.ToLower(primaryFailureReason), "artifact upload failed:") {
		kind := preflightapi.ClassificationSyncFailed
		if localArtifactLimitFailureText(strings.ToLower(primaryFailureReason)) {
			kind = preflightapi.ClassificationArtifactLimitExceeded
		}
		analysis := localFailureAnalysis(kind, 0.6, localDefaultSummary(kind), primaryFailureReason)
		analysis.Evidence = evidence
		return analysis
	}
	if failure := diagnosiscommon.EnvironmentPrerequisiteFailureFromEvents(events, exitCode); failure != nil &&
		(len(failure.SupportingEvidence) == 0 || primaryFailureReason == "") {
		analysis := localFailureAnalysis(preflightapi.ClassificationEnvironmentSetupFailed, 0.7,
			localDefaultSummary(preflightapi.ClassificationEnvironmentSetupFailed), failure.Summary)
		analysis.Evidence = failure.MergeEvidence(evidence, 12)
		return analysis
	}
	preparation := diagnosiscommon.PreparationFailureFromEvents(events, exitCode)
	tailEvents := events
	goCompileError := ""
	if failure := preparation; failure != nil {
		// Attribute files and summary evidence from what preparation printed
		// before its failure marker, like classification below; later output
		// comes from the wrapper's cleanup, not from the failed step.
		preparedEvents := diagnosiscommon.WithoutPostFailureStderr(primaryEvents)
		primaryEvidence = localEvidenceFromEvents(preparedEvents, 12)
		evidence = localEvidenceFromEvents(diagnosiscommon.WithoutPostFailureStderr(events), 12)
		goCompileError = diagnosiscommon.GoCompileErrorFromEvents(events, preparedEvents)
		observed := primaryFailureReason + "\n" + failure.Output + "\n" + failure.StorageReport
		observedKind, _ := localClassifyCommandFailure("", observed, exitCode)
		if observedKind == preflightapi.ClassificationConfigInvalid {
			analysis := localFailureAnalysis(observedKind, 0.65, localDefaultSummary(observedKind), primaryFailureReason)
			analysis.Evidence = failure.Evidence
			return analysis
		}
		// checks.<name>.prepare runs repository commands. Match hosted diagnosis
		// while requiring source attribution for lint and compiler diagnostics.
		observedLower := strings.ToLower(observed)
		if observedKind == preflightapi.ClassificationBuildFailed && localLintEvidenceText(observed) {
			observedKind = preflightapi.ClassificationLintFailed
		}
		if observedKind == preflightapi.ClassificationBuildFailed && goCompileError != "" {
			return localPreparationGoCompileErrorAnalysis(observedKind, primaryEvidence, goCompileError)
		}
		primaryFile := localPrimaryFile(failure.Output)
		if localPreparationRepositoryFailure(observedKind, observed, observedLower, primaryFile) {
			analysis := localFailureAnalysis(observedKind, 0.55, localDefaultSummary(observedKind), localPreferredEvidenceText(observedKind, primaryEvidence))
			analysis.Evidence = primaryEvidence
			analysis.PrimaryFile = primaryFile
			return analysis
		}
		if module := localMissingPythonModuleName(failure.Output); module != "" && !localAnalysisTextLooksTestFailure(failure.Output, strings.ToLower(observed)) {
			analysis := localFailureAnalysis(preflightapi.ClassificationDependencySetupFailed, 0.55, localDefaultSummary(preflightapi.ClassificationDependencySetupFailed), "Missing Python dependency: "+module+".")
			analysis.Evidence = failure.Evidence
			return analysis
		}
		downloadFailure := failure.DownloadFailure || observedKind == preflightapi.ClassificationDependencyDownloadFailed
		// Match hosted diagnosis: when nothing printed names the error, later
		// diagnoses of that output still apply before the fallback below.
		if !failure.NoDiagnostic || downloadFailure {
			kind := preflightapi.ClassificationEnvironmentSetupFailed
			summary := "Preparation output reports a failure."
			if downloadFailure {
				kind = preflightapi.ClassificationDependencyDownloadFailed
				summary = "Dependency download failed during preparation."
				if (failure.ReachabilityFailure || diagnosiscommon.RegistryEgressReachabilityFailureText(strings.ToLower(failure.Output))) && strings.EqualFold(strings.TrimSpace(networkMode), preflightapi.DefaultNetworkMode) {
					kind = preflightapi.ClassificationNetworkNotAllowed
					summary = "Preparation required a download, but this run used network_mode: none."
				}
			}
			if failure.Diagnostic != "" {
				summary += " " + failure.Diagnostic
			}
			analysis := localFailureAnalysis(kind, 0.8, localDefaultSummary(kind), summary)
			analysis.Evidence = failure.Evidence
			return analysis
		}
		// The marker proves the submitted command never ran, so the
		// diagnoses below see only what preparation printed, beyond the
		// detector's output limit but without the wrapper's later report.
		command = ""
		tailEvents = preparedEvents
		observedText = primaryFailureReason + lifecycleReason + "\n" + localRunEventSearchText(preparedEvents) + "\n" + failure.StorageReport
		analysisText = observedText
		analysisLower = strings.ToLower(analysisText)
	}
	// Refine only an ordinary command failure. A worker's recorded primary
	// failure reason retains precedence over a test runner's output.
	if primaryFailureReason == "" {
		if failure := diagnosiscommon.MavenTestFailureFromEvents(tailEvents, exitCode); failure != nil {
			analysis := localFailureAnalysis(preflightapi.ClassificationTestFailed, 0.65,
				localDefaultSummary(preflightapi.ClassificationTestFailed), failure.Summary)
			analysis.Evidence = append(failure.Evidence, evidence...)
			if len(analysis.Evidence) > 12 {
				analysis.Evidence = analysis.Evidence[:12]
			}
			return analysis
		}
	}
	if module := localMissingPythonModuleName(observedText); module != "" && !localAnalysisTextLooksTestFailure(analysisText, analysisLower) {
		analysis := localFailureAnalysis(preflightapi.ClassificationDependencySetupFailed, 0.55, failureReason, "Missing Python dependency: "+module+".")
		analysis.PrimaryFile = localPrimaryFile(observedText)
		analysis.Evidence = evidence
		return analysis
	}
	kind, confidence := localClassifyCommandFailure(command, analysisText, exitCode)
	if !localAnalysisTextLooksTestFailure(analysisText, analysisLower) && (kind == preflightapi.ClassificationDependencyDownloadFailed || kind == preflightapi.ClassificationLintFailed || kind == preflightapi.ClassificationBuildFailed || kind == preflightapi.ClassificationTestFailed) {
		if download := diagnosiscommon.BrowserDownloadFailureFromEvents(tailEvents); download != nil {
			kind, summary := preflightapi.ClassificationDependencyDownloadFailed, download.Summary
			if download.ReachabilityFailure && strings.EqualFold(strings.TrimSpace(networkMode), preflightapi.DefaultNetworkMode) {
				kind = preflightapi.ClassificationNetworkNotAllowed
				summary = "Browser installation required a download, but this run used network_mode: none."
			}
			analysis := localFailureAnalysis(kind, 0.65, localDefaultSummary(kind), summary)
			analysis.Evidence = append(download.Evidence, evidence...)
			if len(analysis.Evidence) > 12 {
				analysis.Evidence = analysis.Evidence[:12]
			}
			return analysis
		}
	}
	if strings.HasPrefix(strings.ToLower(primaryFailureReason), "artifact upload failed:") {
		kind = preflightapi.ClassificationSyncFailed
		confidence = 0.6
		if localArtifactLimitFailureText(strings.ToLower(primaryFailureReason)) {
			kind = preflightapi.ClassificationArtifactLimitExceeded
		}
	}
	if (kind == preflightapi.ClassificationDependencyDownloadFailed || kind == preflightapi.ClassificationTestFailed) &&
		!localExplicitAssertionFailureText(analysisLower) &&
		strings.EqualFold(strings.TrimSpace(networkMode), preflightapi.DefaultNetworkMode) &&
		localDependencyRegistryEgressFailureText(command, analysisLower, exitCode) {
		kind = preflightapi.ClassificationNetworkNotAllowed
		confidence = 0.65
	}
	if preparation != nil && preparation.NoDiagnostic && localUnattributedPreparationClassification(kind) {
		// Match the bounded preparation pass: lint evidence refines a build
		// failure before deciding whether the output attributes it.
		if kind == preflightapi.ClassificationBuildFailed && localLintEvidenceText(analysisText) {
			kind = preflightapi.ClassificationLintFailed
		}
		if kind == preflightapi.ClassificationBuildFailed && goCompileError != "" {
			return localPreparationGoCompileErrorAnalysis(kind, primaryEvidence, goCompileError)
		}
		if !localPreparationRepositoryFailure(kind, analysisText, analysisLower, localPrimaryFile(analysisText)) {
			return localPreparationWithoutDiagnosticAnalysis(preparation, events, exitCode, primaryFailureReason)
		}
	}
	fallbackSummary := localDefaultSummary(kind)
	if kind == preflightapi.ClassificationTestFailed && !localAnalysisTextLooksTestFailure(analysisText, analysisLower) {
		// Match hosted diagnosis: without failed-test output, a command that
		// stops on missing environment configuration needs setup. An empty
		// primary failure reason also means a reported Maven test failure
		// already returned above.
		if primaryFailureReason == "" {
			if failure := diagnosiscommon.MissingEnvironmentConfigurationFromEvents(tailEvents, exitCode); failure != nil {
				analysis := localFailureAnalysis(preflightapi.ClassificationEnvironmentSetupFailed, 0.7,
					localDefaultSummary(preflightapi.ClassificationEnvironmentSetupFailed), failure.Summary)
				analysis.Evidence = failure.MergeEvidence(evidence, 12)
				return analysis
			}
		}
		fallbackSummary = "The test command failed without reporting a test failure."
	}
	failureSummary := strings.TrimSpace(primaryFailureReason)
	summary := failureSummary
	evidenceSummary := localPreferredEvidenceText(kind, primaryEvidence)
	if kind == preflightapi.ClassificationNetworkNotAllowed &&
		strings.EqualFold(strings.TrimSpace(networkMode), preflightapi.DefaultNetworkMode) &&
		localDependencyRegistryEgressFailureText(command, analysisLower, exitCode) {
		summary = "A dependency or container image pull required network access, but this run used network_mode: none."
	} else if evidenceSummary != "" && !localSummarySupportsClassification(kind, failureSummary) {
		summary = evidenceSummary
	}
	if summary == "" {
		summary = evidenceSummary
	}
	if summary == "" {
		summary = localFirstEvidenceText(primaryEvidence)
	}
	if summary == "" {
		summary = failureSummary
	}
	analysis := localFailureAnalysis(kind, confidence, fallbackSummary, summary)
	analysis.PrimaryFile = localPrimaryFileFromEvidence(primaryEvidence)
	if kind == preflightapi.ClassificationTestFailed {
		if _, path := diagnosiscommon.PytestFailureSummary(primaryEvidence); path != "" {
			analysis.PrimaryFile = path
		}
	}
	if analysis.PrimaryFile == "" {
		analysis.PrimaryFile = localPrimaryFile(observedText)
	}
	analysis.Evidence = evidence
	return analysis
}

func retryableClassification(kind string) bool {
	return diagnosiscommon.RetryableClassification(kind)
}

func actionForClassification(kind string) string {
	return diagnosiscommon.AgentActionForClassification(kind)
}

func localClassifyCommandFailure(command, analysisText string, exitCode *int) (string, float64) {
	commandLower := strings.ToLower(command)
	analysisLower := strings.ToLower(analysisText)
	commandLooksTypecheck := localCommandLooksTypecheck(commandLower)
	commandLooksTest := localCommandLooksTest(commandLower)
	textLooksTestFailure := localAnalysisTextLooksTestFailure(analysisText, analysisLower)
	switch {
	case textLooksTestFailure && (commandLooksTest || localConcreteTestFailureText(analysisText, analysisLower)):
		return preflightapi.ClassificationTestFailed, 0.45
	case localReadyCIConfigFailureText(commandLower, analysisLower):
		return preflightapi.ClassificationConfigInvalid, 0.45
	case localDependencyDownloadFailureText(commandLower, analysisLower, exitCode):
		return preflightapi.ClassificationDependencyDownloadFailed, 0.45
	case strings.Contains(analysisLower, "missing go.sum entry") ||
		strings.Contains(analysisLower, "updates to go.mod needed"):
		return preflightapi.ClassificationDependencySetupFailed, 0.45
	case commandLooksTypecheck:
		return preflightapi.ClassificationTypecheckFailed, 0.45
	case localAnalysisTextLooksTypecheckFailure(analysisText, analysisLower):
		return preflightapi.ClassificationTypecheckFailed, 0.45
	case localCommandContainsToken(commandLower, "lint") ||
		strings.Contains(commandLower, "eslint") ||
		strings.Contains(commandLower, "golangci-lint") ||
		strings.Contains(commandLower, "ruff check") ||
		strings.Contains(commandLower, "shellcheck"):
		return preflightapi.ClassificationLintFailed, 0.45
	case commandLooksTest || textLooksTestFailure:
		return preflightapi.ClassificationTestFailed, 0.45
	case localCommandContainsToken(commandLower, "build"):
		return preflightapi.ClassificationBuildFailed, 0.45
	case exitCode == nil && strings.TrimSpace(analysisText) != "":
		return preflightapi.ClassificationInternalError, 0.35
	default:
		return preflightapi.ClassificationBuildFailed, 0.35
	}
}

// localUnattributedPreparationClassification matches hosted diagnosis: once
// the unexecuted command is excluded, these classifications name nothing
// specific about a failed preparation.
func localUnattributedPreparationClassification(kind string) bool {
	switch kind {
	case preflightapi.ClassificationTestFailed, preflightapi.ClassificationBuildFailed,
		preflightapi.ClassificationLintFailed, preflightapi.ClassificationTypecheckFailed,
		preflightapi.ClassificationInternalError:
		return true
	}
	return false
}

func localPreparationWithoutDiagnosticAnalysis(failure *diagnosiscommon.PreparationFailure, events []preflightapi.RunEvent, exitCode *int, primaryFailureReason string) preflightapi.RunFailureAnalysis {
	summary, evidence := "A preparation command failed without a recognizable error message.", failure.Evidence
	if primaryFailureReason == "" {
		// Only intact lines of what preparation printed may name a variable:
		// a log gap can cut a longer name into another.
		if missing := diagnosiscommon.MissingEnvironmentConfigurationFromIntactEvents(diagnosiscommon.WithoutPostFailureStderr(events), exitCode); missing != nil {
			summary = "A preparation command failed: required environment configuration is missing."
			if missing.Variable != "" {
				summary = "A preparation command failed: required environment variable " + missing.Variable + " is not configured."
			}
			evidence = missing.MergeEvidence(evidence, 12)
		}
	}
	analysis := localFailureAnalysis(preflightapi.ClassificationEnvironmentSetupFailed, 0.8,
		localDefaultSummary(preflightapi.ClassificationEnvironmentSetupFailed), summary)
	analysis.Evidence = evidence
	return analysis
}
