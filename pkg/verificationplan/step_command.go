package verificationplan

import "strconv"

// StepTerminationGraceSeconds bounds shutdown after a step's deadline. The
// independent run deadline may end the VM before this grace or always steps.
const StepTerminationGraceSeconds = 1

// StepCommand renders one self-contained step with its deadline. Multi-step jobs
// share the runner definition and emit an invocation for each step.
func StepCommand(command string, timeoutSeconds int) string {
	return StepRunnerDefinition() + StepRunnerInvocation(command, timeoutSeconds)
}

// StepRunnerInvocation calls the job shell's step function. The command can be
// larger than an exec argument because the function stages it before exec.
func StepRunnerInvocation(command string, timeoutSeconds int) string {
	return stepRunnerInvocation(command, timeoutSeconds, false)
}

func stepRunnerInvocation(command string, timeoutSeconds int, cleanupRemains bool) string {
	call := "__readyci_run_step " + ShellQuoteArg(command) + " " + strconv.Itoa(timeoutSeconds)
	if timeoutSeconds > 0 && cleanupRemains {
		call += " restart-on-timeout"
	}
	return call + "\n"
}

// StepRunnerDefinition defines the native step runner once for all steps in a job.
func StepRunnerDefinition() string {
	return stepRunnerDefinition("")
}

// afterStep runs in the runner subshell while timeout's diagnostics are available.
func stepRunnerDefinition(afterStep string) string {
	// Only the name of the private command file crosses exec, including through
	// timeout. A NUL terminator distinguishes a complete
	// command from a short write and preserves trailing newlines and step stdin.
	// Keep the preamble on one shell line so eval preserves authored line numbers.
	const readStep = `IFS= read -r -d '' __readyci_step_text <"$__readyci_step_source" || exit 70; command -p rm -f -- "$__readyci_step_source" || exit 70; ` +
		`eval "unset __readyci_step_source __readyci_step_text; $__readyci_step_text"`
	shell := "/bin/bash --noprofile --norc -c " + ShellQuoteArg(readStep) + " /bin/bash"
	// timeout cancels its KILL escalation when its immediate child exits. Keep
	// this supervisor alive after TERM even if the customer shell exits first,
	// so TERM-resistant descendants are killed before an always step starts.
	// A caught trap (rather than ignored TERM) preserves the command's signal
	// handling; running it in the foreground also preserves its stdin.
	// Disable inherited job control so descendants stay in timeout's group.
	supervisor := `set +m
if [ "$1" = x ]; then export LC_ALL="$2"; else unset LC_ALL; fi
if [ "$3" = x ]; then export BASH_ENV="$4"; else unset BASH_ENV; fi
trap 'while :; do command -p sleep 1; done' TERM
` + shell + ` 2>&3
exit`
	makeLog := "command -p mktemp"
	reserveLog := ""
	stepTemplate := "/tmp/readyci-step.XXXXXXXX"
	removeLog := `command -p rm -f -- "$__readyci_timeout_log"`
	if afterStep != "" {
		// The container shares the runner's /tmp and its own control mount.
		// Keep an interrupted step's log in the runner-only directory until the
		// job ends, so cache publication can observe deadlines across subshells.
		makeLog = `command -p mktemp "$__readyci_job_state/deadline.XXXXXXXX"`
		// The guest's scratch ext4 also backs the container's temporary files.
		// Reserve a block for GNU timeout's short TERM and KILL messages before
		// running the step. Opening in append mode below preserves the extent.
		reserveLog = "command -p fallocate --keep-size --length 4096 -- \"$__readyci_timeout_log\" || exit 125\n"
		stepTemplate = "$__readyci_job_state/step.XXXXXXXX"
		removeLog = `if [ "$__readyci_timed_out" -eq 0 ]; then command -p rm -f -- "$__readyci_timeout_log"; fi`
	}
	return `__readyci_step_runner_path=$PATH
__readyci_run_step() (
__readyci_step_source=$(umask 077 && command -p mktemp "` + stepTemplate + `") || exit 70
trap 'command -p rm -f -- "$__readyci_step_source"' EXIT
builtin printf '%s\0' "$1" >| "$__readyci_step_source" || exit 70
export __readyci_step_source
if [ "$2" -le 0 ]; then
  ` + shell + `
  exit
fi
# GNU timeout owns the process group and the diagnostic format below.
# Ubuntu also ships it as gnutimeout when timeout is provided by uutils.
__readyci_timeout=
for __readyci_candidate in timeout gnutimeout; do
  __readyci_binary=$(PATH="$__readyci_step_runner_path" type -P "$__readyci_candidate") || continue
  case "$(LC_ALL=C "$__readyci_binary" --version 2>/dev/null)" in
    'timeout (GNU coreutils) '*) __readyci_timeout="$__readyci_binary"; break ;;
  esac
done
if [ -z "$__readyci_timeout" ]; then
  printf '%s\n' 'readyci: step deadlines require GNU coreutils timeout (timeout or gnutimeout)' >&2
  exit 125
fi
__readyci_timeout_log="$(umask 077 && ` + makeLog + `)" || exit 125
` + reserveLog + `# The child shell inherits only exported values, including exported empty strings.
__readyci_saved_env=()
for __readyci_name in LC_ALL BASH_ENV; do
  __readyci_attrs=$(builtin declare -p "$__readyci_name" 2>/dev/null) || __readyci_attrs=
  __readyci_attrs=${__readyci_attrs#declare -}
  if [[ ${__readyci_attrs%% *} == *x* && ${!__readyci_name+x} == x ]]; then
    __readyci_saved_env+=(x "${!__readyci_name}")
  else
    __readyci_saved_env+=('' '')
  fi
done
# Keep command stderr out of timeout's diagnostic channel and preserve its locale.
BASH_ENV= LC_ALL=C "$__readyci_timeout" --verbose --kill-after=` + strconv.Itoa(StepTerminationGraceSeconds) + `s "${2}s" /bin/bash --noprofile --norc -c ` + ShellQuoteArg(supervisor) + ` readyci-step "${__readyci_saved_env[@]}" 3>&2 2>> "$__readyci_timeout_log"
__readyci_step_status=$?
__readyci_timed_out=0
if { [ "$__readyci_step_status" -eq 124 ] || [ "$__readyci_step_status" -eq 137 ]; } &&
   LC_ALL=C command -p grep -Fq 'timeout: sending signal TERM to command' "$__readyci_timeout_log"; then
  __readyci_timed_out=1
  if [ "$__readyci_step_status" -eq 137 ]; then __readyci_step_status=124; fi
fi
` + afterStep + `command -p cat "$__readyci_timeout_log" >&2
` + removeLog + `
exit "$__readyci_step_status"
)
`
}
