package verificationplan

import (
	"fmt"
	"slices"
	"sort"
	"strings"

	"github.com/DeanStr/readyci-cli/pkg/preflightapi"
)

type commandPhases struct {
	CacheDependencyCheck     string
	CacheRuntimeRequirements map[string]string
	Env                      map[string]string
	Prepare                  []string
	Command                  string
	Steps                    []preflightapi.RunStepSpec
	Post                     []string
	Always                   []string
	// Container, when set, runs every authored command inside a job container.
	Container *jobContainerOptions
	// CacheContainer is the image that prepares the cached paths.
	CacheContainer string
}

// CommandFailureScopeLogFunction records the first nonzero scope before later
// always steps run. It is diagnostic metadata, not a terminal attestation.
const CommandFailureScopeLogFunction = `__readyci_log_failure_scope() {
  if [ "$1" -ne 0 ]; then
    printf '\036READYCI_FAILURE:%s\036\n' "$1" >&2
  fi
}
`

// CommandForRunSpec assembles the single shell command a run executes,
// wrapping prepare/post/always phases and steps as needed.
func CommandForRunSpec(options RunSpec) (string, error) {
	if err := preflightapi.ValidateRuntimeEnv(options.RuntimeRequirements, options.Env, options.Steps); err != nil {
		return "", err
	}
	if len(options.Env) > 0 {
		if err := validateEntry(options.Env); err != nil {
			return "", fmt.Errorf("run environment: %w", err)
		}
	}
	if err := validateJobContainer(options); err != nil {
		return "", err
	}
	if options.StandaloneCommand {
		if runRequiresCommandWrapper(options) || len(options.Steps) > 0 {
			return "", fmt.Errorf("a stored standalone command cannot be wrapped")
		}
		return options.Command, nil
	}
	if strings.TrimSpace(options.Command) != "" && len(options.Steps) > 0 {
		return strings.TrimSpace(options.Command), nil
	}
	cacheRequirements := options.CacheRuntimeRequirements
	if cacheRequirements == nil {
		cacheRequirements = options.RuntimeRequirements
	}
	var container *jobContainerOptions
	if options.Container != "" {
		resolved := jobContainerOptionsFor(options)
		container = &resolved
	}
	return buildCommand(commandPhases{
		Container:                container,
		CacheContainer:           options.CacheContainer,
		CacheRuntimeRequirements: cacheRequirements,
		CacheDependencyCheck:     options.CacheDependencyCheck,
		Env:                      options.Env,
		Prepare:                  options.PrepareCommands,
		Command:                  options.Command,
		Steps:                    options.Steps,
		Post:                     options.PostCommands,
		Always:                   options.AlwaysCommands,
	}, options.CachePaths, options.CacheKeyFiles, options.KeepFailed)
}

// CommandAndSteps decides whether a run carries structured steps, a single
// wrapped command, or both.
func CommandAndSteps(options RunSpec, command string) (string, []preflightapi.RunStepSpec) {
	steps := CloneRunSteps(options.Steps)
	if len(steps) == 0 {
		return command, nil
	}
	if runRequiresCommandWrapper(options) {
		return command, nil
	}
	if strings.TrimSpace(options.Command) != "" {
		if canonicalStepsOnlyCommand(command, steps) {
			return command, steps
		}
		return command, nil
	}
	return "", steps
}

func runRequiresCommandWrapper(options RunSpec) bool {
	return len(options.Env) > 0 ||
		len(trimCommandList(options.PrepareCommands)) > 0 ||
		len(trimCommandList(options.PostCommands)) > 0 ||
		len(trimCommandList(options.AlwaysCommands)) > 0 ||
		len(options.CachePaths) > 0 ||
		options.KeepFailed ||
		options.Container != ""
}

func canonicalStepsOnlyCommand(command string, steps []preflightapi.RunStepSpec) bool {
	canonical, err := buildCommand(commandPhases{Steps: steps}, nil, nil, false)
	return err == nil && command == canonical
}

func buildCommand(phases commandPhases, cachePaths, cacheKeyFiles []string, keepFailed bool) (string, error) {
	phases.Prepare = trimCommandList(phases.Prepare)
	phases.Command = strings.TrimSpace(phases.Command)
	phases.Steps = normalizeRunSteps(phases.Steps)
	phases.Post = trimCommandList(phases.Post)
	phases.Always = trimCommandList(phases.Always)
	envScript := RunEnvScript(phases.Env, phases.Container == nil)
	cacheScript, err := cachePathSetupScriptFor(cachePaths, cacheKeyFiles, phases.CacheRuntimeRequirements, phases.CacheDependencyCheck, phases.CacheContainer)
	if err != nil {
		return "", err
	}
	if cacheScript == "" && envScript == "" && !keepFailed && phases.Container == nil && len(phases.Prepare) == 0 && len(phases.Steps) == 0 && len(phases.Post) == 0 && len(phases.Always) == 0 {
		return phases.Command, nil
	}
	afterStep := ""
	lastContainerCleanup := -1
	if phases.Container != nil {
		// The phases, markers and deadlines stay in the job's own shell. Only
		// what the user wrote moves into the container, and so does what the
		// user declared for it: a check's or a step's variables are set there
		// and not exported here, where docker and timeout are looked up.
		// Each command keeps the relation to earlier ones that it has natively.
		afterPrepare := phases.Command != "" || len(phases.Post) > 0 ||
			slices.ContainsFunc(phases.Steps, func(step preflightapi.RunStepSpec) bool { return !step.Always })
		for index := range phases.Prepare {
			phases.Prepare[index] = phases.Container.command(phases.Prepare[index], jobContainerSession, nil, afterPrepare || index+1 < len(phases.Prepare))
		}
		if phases.Command != "" {
			phases.Command = phases.Container.command(phases.Command, jobContainerSession, nil, len(phases.Post) > 0)
		}
		for index := range phases.Steps {
			scope := jobContainerStep
			if phases.Steps[index].Always {
				scope = jobContainerAlwaysStep
				lastContainerCleanup = index
			}
			phases.Steps[index].Command = phases.Container.command(phases.Steps[index].Command, scope, phases.Steps[index].Env, false)
			phases.Steps[index].Env = nil
		}
		for index := range phases.Post {
			phases.Post[index] = phases.Container.command(phases.Post[index], jobContainerSession, nil, index+1 < len(phases.Post))
		}
		for index := range phases.Always {
			phases.Always[index] = phases.Container.command(phases.Always[index], jobContainerAlways, nil, index+1 < len(phases.Always))
			lastContainerCleanup = len(phases.Steps)
		}
		afterStep = jobContainerAfterStep
	}

	var script strings.Builder
	writeRemoteLogPhaseMarkerFunction(&script)
	cacheSetup := ""
	if cacheScript != "" {
		script.WriteString(cacheScript)
		interrupted := `[ "$1" -eq 124 ]`
		if phases.Container != nil {
			// A container command may return 124 itself. The runner retains
			// deadline logs only for interrupted steps, including always steps.
			interrupted = `compgen -G "$__readyci_job_state/deadline.*" >/dev/null`
		}
		script.WriteString("\n__preflight_cache_was_interrupted() { [ \"$1\" -ge 128 ] || " + interrupted + "; }\n")
		cacheSetup = "\n__preflight_setup_cache_paths\n__preflight_setup_status=$?\n" +
			"if [ \"$__preflight_setup_status\" -ne 0 ]; then exit \"$__preflight_setup_status\"; fi\n__preflight_cache_interrupted=0\n"
	}
	checkEnv := ""
	if phases.Container != nil {
		script.WriteString(jobContainerSetupScript(*phases.Container, cacheSetup))
	} else {
		script.WriteString(cacheSetup)
		if envScript != "" {
			// Limit check settings to the shells running authored phases. Runner
			// finalization and failed-workspace retention use the original environment.
			script.WriteString("__preflight_check_environment() {\n" + envScript + "}\n")
			checkEnv = "__preflight_check_environment\n"
		}
	}
	afterEntry := func(status string) {
		if cacheScript == "" {
			return
		}
		// Record each interruption before another entry can mask it. The outer
		// shell observes the subshell result again before finalizing the cache.
		fmt.Fprintf(&script, "  if __preflight_cache_was_interrupted \"$%s\"; then __preflight_cache_interrupted=1; fi\n", status)
		// A container can still hold a replaced cache directory as its working
		// directory. Its finalizer copies and relinks paths after teardown.
		if phases.Container == nil {
			writeCachePublication(&script, status)
		}
	}
	if len(phases.Prepare) > 0 {
		writeCommandFunction(&script, "__preflight_prepare", phases.Prepare, afterEntry, "prepare")
	}
	if len(phases.Steps) > 0 {
		script.WriteString(stepRunnerDefinition(afterStep))
		for index, step := range phases.Steps {
			// Named cleanup runs after all ordinary steps, regardless of declaration order.
			cleanupRemains := lastContainerCleanup >= 0 && (!step.Always || index < lastContainerCleanup)
			writeStepFunction(&script, fmt.Sprintf("__preflight_step_%d", index), step, cleanupRemains)
		}
	} else {
		writeCommandFunction(&script, "__preflight_command", []string{phases.Command}, afterEntry, "")
	}
	if len(phases.Post) > 0 {
		writeCommandFunction(&script, "__preflight_post", phases.Post, afterEntry, "")
	}
	if len(phases.Always) > 0 {
		writeCommandFunction(&script, "__preflight_always", phases.Always, afterEntry, "")
	}
	script.WriteString("__preflight_run_phases() {\n")
	if len(phases.Prepare) > 0 {
		// Close the reader before authored code. A sourced script may open
		// any descriptor and expect it to persist into the command. Open the
		// writer only for the handoff, after prepare returns successfully.
		script.WriteString(`  __readyci_log_phase prepare
  exec 9<&- || return 70
  __preflight_prepare
  __preflight_status=$?
  if [ "$__preflight_status" -ne 0 ]; then return "$__preflight_status"; fi
  if [ ! -f "$__readyci_prepare_marker" ] || [ -L "$__readyci_prepare_marker" ]; then
    echo 'readyci: prepare removed or replaced its handoff marker' >&2
    return 70
  fi
  builtin printf 'ready\n' >>"$__readyci_prepare_marker" || return 70
`)
	}
	script.WriteString("  __readyci_log_phase command\n")
	if len(phases.Steps) > 0 {
		for index, step := range phases.Steps {
			if step.Always {
				continue
			}
			writeStepInvocation(&script, fmt.Sprintf("__preflight_step_%d", index), step)
			script.WriteString("  __preflight_status=$?\n")
			afterEntry("__preflight_status")
			script.WriteString("  if [ \"$__preflight_status\" -ne 0 ]; then return \"$__preflight_status\"; fi\n")
		}
	} else {
		script.WriteString("  __preflight_command\n")
		script.WriteString("  __preflight_status=$?\n")
		script.WriteString("  if [ \"$__preflight_status\" -ne 0 ]; then return \"$__preflight_status\"; fi\n")
	}
	if len(phases.Post) > 0 {
		script.WriteString("  __readyci_log_phase post\n")
		script.WriteString("  __preflight_post\n")
		script.WriteString("  __preflight_status=$?\n")
		script.WriteString("  if [ \"$__preflight_status\" -ne 0 ]; then return \"$__preflight_status\"; fi\n")
	}
	script.WriteString("  return 0\n")
	script.WriteString("}\n")
	if len(phases.Prepare) > 0 {
		// Keep the marker outside ordinary /tmp/* cleanup and hold the
		// original reader across the whole run, including command cleanup.
		script.WriteString(`__preflight_status=70
if __readyci_prepare_marker=$(command -p mktemp /tmp/.readyci-prepare.XXXXXXXXXX); then
readonly __readyci_prepare_marker
{
`)
	}
	writeCommandInvocation(&script, "__preflight_run_phases", "command", checkEnv)
	script.WriteString("__preflight_status=$?\n")
	if len(phases.Prepare) > 0 {
		script.WriteString(`if [ "$__preflight_status" -eq 0 ] && { ! IFS= read -r __readyci_handoff <&9 || [ "$__readyci_handoff" != ready ]; }; then
  echo 'readyci: prepare ended before the check command. Remove exit or exec from prepare, or run it in a child shell.' >&2
  __preflight_status=70
fi
} 9<"$__readyci_prepare_marker"
command -p rm -f -- "$__readyci_prepare_marker"
else
  echo 'readyci: could not create prepare marker' >&2
fi
`)
	}
	afterEntry("__preflight_status")
	script.WriteString("__readyci_log_failure_scope \"$__preflight_status\"\n")
	if len(phases.Steps) > 0 {
		for index, step := range phases.Steps {
			if !step.Always {
				continue
			}
			script.WriteString("(\n")
			script.WriteString(checkEnv)
			script.WriteString("__readyci_log_phase command\n")
			writeStepInvocation(&script, fmt.Sprintf("__preflight_step_%d", index), step)
			script.WriteString(")\n")
			script.WriteString("__preflight_always_step_status=$?\n")
			afterEntry("__preflight_always_step_status")
			script.WriteString("if [ \"$__preflight_status\" -eq 0 ] && [ \"$__preflight_always_step_status\" -ne 0 ]; then __readyci_log_failure_scope \"$__preflight_always_step_status\"; __preflight_status=$__preflight_always_step_status; fi\n")
		}
	}
	if len(phases.Always) > 0 {
		writeCommandInvocation(&script, "__preflight_always", "always", checkEnv)
		script.WriteString("__preflight_always_status=$?\n")
		afterEntry("__preflight_always_status")
		script.WriteString("if [ \"$__preflight_status\" -eq 0 ] && [ \"$__preflight_always_status\" -ne 0 ]; then __readyci_log_failure_scope \"$__preflight_always_status\"; __preflight_status=$__preflight_always_status; fi\n")
	}
	if phases.Container != nil {
		// Wait for every container process to stop before syncing cache paths or retaining the workspace.
		script.WriteString("__readyci_log_phase always\n__readyci_log_step 'job container teardown'\n")
		script.WriteString("if ! docker rm -fv " + jobContainerID + " >/dev/null; then\n")
		script.WriteString("  if [ \"$__preflight_status\" -eq 0 ]; then\n")
		script.WriteString("    echo 'readyci job container: teardown failed' >&2\n")
		script.WriteString("    __readyci_log_failure_scope " + jobContainerUnavailableStatus + "\n    exit " + jobContainerUnavailableStatus + "\n  fi\n")
		script.WriteString("  echo 'readyci: job container removal also failed after the check failed' >&2\n")
		script.WriteString("  exit \"$__preflight_status\"\nfi\n")
	}
	if cacheScript != "" {
		// A completed test failure is not an interrupted cache write. Publish
		// and sync the final cache state without changing that test's outcome;
		// otherwise its pending markers erase an already warmed SDK on the next
		// offline run. A step timeout/signal may leave this outer wrapper alive;
		// its sticky phase latch and failed persistence keep the cache pending.
		script.WriteString("if [ \"$__preflight_cache_interrupted\" -eq 0 ]; then\n")
		script.WriteString("  if __preflight_finalize_cache_paths; then\n")
		script.WriteString("    __preflight_cache_finalize_status=0\n  else\n    __preflight_cache_finalize_status=$?\n  fi\n")
		script.WriteString("  if [ \"$__preflight_status\" -eq 0 ] && [ \"$__preflight_cache_finalize_status\" -ne 0 ]; then __preflight_status=$__preflight_cache_finalize_status; fi\nfi\n")
	}
	if phases.Container != nil && phases.Container.Pull {
		// Cache publication also consumes lane space. Check the same reserve
		// the next guest requires after all of the job's writes have finished.
		script.WriteString(jobContainerFinishImage(*phases.Container))
	}
	if keepFailed {
		script.WriteString(failedWorkspaceRetentionScript())
	}
	script.WriteString("exit \"$__preflight_status\"\n")
	return script.String(), nil
}

func normalizeRunSteps(steps []preflightapi.RunStepSpec) []preflightapi.RunStepSpec {
	out := make([]preflightapi.RunStepSpec, 0, len(steps))
	for _, step := range steps {
		step.Name = strings.TrimSpace(step.Name)
		step.Command = strings.TrimSpace(step.Command)
		if step.Name == "" || step.Command == "" {
			continue
		}
		step.Env = copyStringMap(step.Env)
		out = append(out, step)
	}
	return out
}

func trimCommandList(values []string) []string {
	out := make([]string, 0, len(values))
	for _, value := range values {
		value = strings.TrimSpace(value)
		if value != "" {
			out = append(out, value)
		}
	}
	return out
}

func writeRemoteLogPhaseMarkerFunction(script *strings.Builder) {
	script.WriteString("__readyci_log_phase() {\n")
	script.WriteString("  printf '\\036READYCI_PHASE:%s\\036\\n' \"$1\"\n")
	script.WriteString("  printf '\\036READYCI_PHASE:%s\\036\\n' \"$1\" >&2\n")
	script.WriteString("  __readyci_log_step ''\n")
	script.WriteString("}\n")
	script.WriteString("__readyci_log_step() {\n")
	script.WriteString("  printf '\\036READYCI_STEP:%s\\036\\n' \"$1\"\n")
	script.WriteString("  printf '\\036READYCI_STEP:%s\\036\\n' \"$1\" >&2\n")
	script.WriteString("}\n")
	script.WriteString(CommandFailureScopeLogFunction)
}

// writeCommandFunction runs commands in order, stopping at the first that
// fails. With entryStep, each command logs under its own step, entryStep-N
// (from 1), so a failure scope holds only the failing command's output, not
// an earlier command's tolerated errors.
func writeCommandFunction(script *strings.Builder, label string, commands []string, afterEntry func(string), entryStep string) {
	script.WriteString(label)
	script.WriteString("() {\n")
	for index, command := range commands {
		if entryStep != "" {
			fmt.Fprintf(script, "  __readyci_log_step %s-%d\n", entryStep, index+1)
		}
		script.WriteString(command)
		script.WriteString("\n")
		script.WriteString("  __preflight_phase_status=$?\n")
		afterEntry("__preflight_phase_status")
		script.WriteString("  if [ \"$__preflight_phase_status\" -ne 0 ]; then return \"$__preflight_phase_status\"; fi\n")
	}
	script.WriteString("}\n")
}

// Cache functions run in subshells so their own diagnostics cannot overwrite
// the authored command status. A failed command keeps its original exit code;
// a successful command cannot hide a failed persistence handoff.
func writeCachePublication(script *strings.Builder, status string) {
	script.WriteString("  if __preflight_publish_cache_paths; then\n    __preflight_cache_publish_status=0\n  else\n    __preflight_cache_publish_status=$?\n  fi\n")
	fmt.Fprintf(script, "  if [ \"$%s\" -eq 0 ] && [ \"$__preflight_cache_publish_status\" -ne 0 ]; then %s=$__preflight_cache_publish_status; fi\n", status, status)
}

func writeCommandInvocation(script *strings.Builder, label, phase, checkEnv string) {
	script.WriteString("(\n")
	script.WriteString(checkEnv)
	script.WriteString("__readyci_log_phase ")
	script.WriteString(ShellQuoteArg(phase))
	script.WriteString("\n")
	script.WriteString(label)
	script.WriteString("\n)\n")
}

func writeStepFunction(script *strings.Builder, label string, step preflightapi.RunStepSpec, cleanupRemains bool) {
	script.WriteString(label)
	script.WriteString("() {\n")
	script.WriteString("  (\n")
	script.WriteString(RunEnvScript(step.Env, true))
	script.WriteString(stepRunnerInvocation(step.Command, step.TimeoutSeconds, cleanupRemains))
	script.WriteString("  )\n")
	script.WriteString("}\n")
}

func writeStepInvocation(script *strings.Builder, label string, step preflightapi.RunStepSpec) {
	script.WriteString("  __readyci_log_step ")
	script.WriteString(ShellQuoteArg(step.Name))
	script.WriteString("\n")
	script.WriteString("  ")
	script.WriteString(label)
	script.WriteString("\n")
}

// RunEnvScript applies declared variables in the shell that will execute the
// command. A shell can make variables readonly, so each export must succeed.
func RunEnvScript(env map[string]string, native bool) string {
	var script strings.Builder
	for _, key := range sortedStringMapKeys(env) {
		value := ShellQuoteArg(env[key])
		if native && key == "PKG_CONFIG_PATH" {
			// A check may supply native dependency paths while the worker's
			// selected Python must keep its own development metadata first.
			prefix := preflightapi.SelectedPythonPkgConfigEnv
			if env[key] == "" {
				value = `"${` + prefix + `:-}"`
			} else {
				value = `"${` + prefix + `:+$` + prefix + `:}"` + value
			}
		}
		script.WriteString("export " + key + "=" + value + " || exit 70\n")
	}
	return script.String()
}

func sortedStringMapKeys(values map[string]string) []string {
	keys := make([]string, 0, len(values))
	for key := range values {
		keys = append(keys, key)
	}
	sort.Strings(keys)
	return keys
}
