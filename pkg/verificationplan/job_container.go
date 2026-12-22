package verificationplan

import (
	"crypto/sha256"
	"errors"
	"fmt"
	"strconv"
	"strings"

	"github.com/DeanStr/readyci-cli/pkg/preflightapi"
)

// A job container runs a check's authored commands inside an image the user
// names by digest (ADR 0015). It is compiled into the run command here, where
// prepare entries, steps and cache paths already are, so the command a plan
// seals names the image, and neither the worker nor the run API needs to know
// about it. The runner starts one container for the run and every authored
// command is a `docker exec` into it, so what one command installs is there
// for the next.
//
// Natively, prepare entries, the command and post entries are one shell: a
// directory change or an export in one holds for the next, and a step starts
// from that state. Here each is its own shell in the container, so that state
// is carried between them explicitly. Without it a check would run from the
// repository root with the variable unset, which can be a different test suite.
//
// What is carried is what a child process inherits: the environment, the
// working directory and the file mode mask. Each command starts with exactly
// the state it is handed and nothing the image or the runner would add again,
// so a variable an earlier command unset stays unset. A step gets what it gets
// natively. Between prepare entries, the command and post entries, and between
// always entries, state that only a shell holds (an unexported variable, an
// option, a function) does not carry, and the user documentation says so.
//
// Two things keep the job's shell and the command's shell out of each other's
// way. The variables a check or a step declares are set inside the container
// and never exported on the runner, whose own tools (docker, timeout) must not
// be looked up through a PATH written for another image. And what runs around
// a command inside the container does not depend on what the command did to
// its shell: its options are switched off first and nothing is looked up
// through its PATH.
//
// What every command shares is written once, to a file in the run's scratch
// space, so a command carries little more than its own text. A guest image
// whose agent predates the long-command capability takes the run command as
// one argument, which Linux limits to 128 KiB.
//
// The worker never pulls. A dependency check that names the image pulls it,
// under that check's own network policy, into the Docker data root on the
// project's cache lane. Every other check starts it with --pull=never and
// fails as an unavailable service image does when it is missing.

const (
	jobContainerName = "readyci-job"
	// jobContainerUnavailableStatus is the status service setup failures use,
	// so a missing image is diagnosed as setup, not as a failing test.
	jobContainerUnavailableStatus = "76"
	// The runner's variables a containerized command still needs: what Ready CI
	// tells a job about its run and its services. Tool and cache locations are
	// the runner's own and mean nothing inside another image.
	jobContainerRunnerEnvPattern = "CI|READYCI_*|CHECK_TOUCHED_FILES_FROM|DATABASE_URL|PGHOST|PGPORT|PGUSER|PGPASSWORD|PGDATABASE"
)

// jobContainerOptions is what the compiled command needs to know about the
// check besides its commands.
type jobContainerOptions struct {
	Image string
	// Pull lets a dependency check fetch and retain its image on the cache lane.
	Pull       bool
	cacheOwner string
	// NetworkNone gives the container no network of its own when the check has
	// none and uses no services.
	NetworkNone bool
	// Services joins the run's service network, where service names resolve.
	Services []preflightapi.RunServiceSpec
	// Env is what the configuration declares for the whole check. It is set
	// inside the container, where the check's commands run.
	Env map[string]string
	// Entry scripts are staged in order before the first command runs.
	entries []string
}

func validateJobContainer(options RunSpec) error {
	if options.Container == "" {
		return nil
	}
	if !preflightapi.ValidJobContainerImage(options.Container) {
		return errors.New("container requires a valid image reference pinned by digest")
	}
	if !options.Docker {
		return errors.New("container requires docker: true and a Docker runner image")
	}
	if strings.TrimSpace(options.CacheMode) == "ephemeral" {
		return errors.New("docker runs require persistent cache")
	}
	if len(options.RuntimeRequirements) > 0 {
		return errors.New("container cannot be combined with runtime_requirements: the image decides its tool versions")
	}
	if options.SecretsRequested != nil && *options.SecretsRequested {
		return errors.New("project secrets are not passed into a job container")
	}
	paths, err := NormalizeCachePaths(options.CachePaths)
	if err != nil {
		return err
	}
	for _, path := range paths {
		if strings.HasPrefix(path, "/") && !strings.HasPrefix(path, "/workspace/") &&
			!strings.HasPrefix(path, "/home/readyci/") && !strings.HasPrefix(path, "/tmp/") {
			return errors.New("job container cache path " + strconv.Quote(path) + " is outside the workspace, job home and /tmp mounts")
		}
	}
	return nil
}

func jobContainerOptionsFor(options RunSpec) jobContainerOptions {
	return jobContainerOptions{
		Image:       options.Container,
		Pull:        options.ContainerPull,
		cacheOwner:  options.CacheDependencyCheck,
		NetworkNone: strings.TrimSpace(options.NetworkMode) == "none" && len(options.Services) == 0,
		Services:    options.Services,
		Env:         copyStringMap(options.Env),
	}
}

// jobContainerScope is how an authored command relates to the ones before it.
type jobContainerScope int

const (
	// jobContainerSession commands (prepare entries, the command, post
	// entries) continue from the previous one's state and leave theirs for
	// the next.
	jobContainerSession jobContainerScope = iota
	// jobContainerAlways entries do the same among themselves, starting from
	// the job's own state: natively the always phase is a shell of its own.
	jobContainerAlways
	// jobContainerStep commands start from the session's state and keep what
	// they change to themselves, as a step's own shell does.
	jobContainerStep
	// jobContainerAlwaysStep commands start from the job's own state.
	jobContainerAlwaysStep
)

// A state records the environment, directory identity and file mode mask in
// the run's mounted scratch space. "initial" is what
// the job itself gives a command and is never rewritten; "session" and
// "always" start as copies of it.
const (
	jobContainerInitialState = "initial"
	jobContainerSessionState = "session"
	jobContainerAlwaysState  = "always"
)

// jobContainerLibrary is what every command in the container shares. It is
// plain POSIX shell, read by the image's own /bin/sh.
//
// __readyci_job_load restores the recorded environment and working directory.
// A live reference pins the directory across execs. Try its logical name,
// then its physical name, checking the directory actually entered each time.
// Restore the recorded PWD and OLDPWD exports after validating the directory.
//
// __readyci_job_leave ends a command with its own status. The command may
// have set options (errexit, noclobber, nounset, noglob, xtrace) or a PATH
// without the usual tools; none of that may decide whether its state is
// recorded or whether the next command runs. State is written out as a step
// of the command, not as an exit trap, which a trap of the command's own
// would replace. A command that calls exit never gets here, and leaves
// nothing to record for: no later command starts from its state.
//
// __readyci_job_note says so when a command leaves a process behind that
// still holds the command's output. Natively such a process keeps writing to
// the job's log. Here the log is the stream of this one exec: the process
// keeps running in the container, and what it prints after the exec ends
// goes nowhere, which is easy to miss when it is a server whose output would
// explain a failing test. The process is found by what makes its output get
// lost: its standard output or error is this shell's own pipe. The processes
// are listed before the subshell that examines them exists. It is a note,
// not a failure, and it is skipped where the descriptors in /proc are inaccessible.
const jobContainerLibrary = `__readyci_job_lost() {
  echo "readyci job container: $1" >&2
  if [ "${2:-0}" -ne 0 ]; then exit "$2"; fi
  exit 70
}
# PID 1 holds the workspace open for the life of the container. Each state
# that leaves it needs at most one other holder. Descriptor 7 identifies our
# holder even if a process dies and its PID is recycled. The FIFO is open at
# both ends, so its reader blocks until released. The reader can inherit a
# command's ignored TERM signal, so release it with KILL.
__readyci_job_pin_live() {
  [ "$2" = 1 ] || [ "$__readyci_job_state/$1.env" -ef "/proc/$2/fd/7" ]
}
__readyci_job_hold() {
  (IFS= read -r __readyci_job_release) <>"$__readyci_job_state/hold" >/dev/null 2>&1 &
  __readyci_job_pin=$!
}
__readyci_job_record() (
  # Resolve the open directory itself, even when the shell cached a logical
  # name that now points elsewhere. The marker preserves newlines in its name.
  __readyci_job_physical=$(cd -P -- /proc/self/cwd && pwd -P && printf '.') || exit 1
  __readyci_job_physical=${__readyci_job_physical%??}
  IFS= read -r __readyci_job_old_pin <"$__readyci_job_state/$1.pin" && __readyci_job_pin_live "$1" "$__readyci_job_old_pin" || exit 1
  __readyci_job_pin=$__readyci_job_old_pin
  if ! [ . -ef "/proc/$__readyci_job_pin/cwd" ]; then
    if [ . -ef /proc/1/cwd ]; then
      __readyci_job_pin=1
    else
      __readyci_job_hold 7<"$__readyci_job_state/$1.env" || exit 1
    fi
    printf '%s\n' "$__readyci_job_pin" >"$__readyci_job_state/$1.pin" || exit 1
    if [ "$__readyci_job_old_pin" != 1 ]; then kill -KILL "$__readyci_job_old_pin" || exit 1; fi
  fi
  export __readyci_job_physical
  __readyci_job_write_exports >"$__readyci_job_state/$1.env" && umask >"$__readyci_job_state/$1.umask"
)
__readyci_job_write_exports() {
  # Store exports as data. A plus prefixes each value line, including empty
  # and trailing lines. A dot ends each value and then the whole record.
  # Some awk implementations add their own exports to ENVIRON. Read the
  # inherited bytes from procfs. od works with NULs on GNU and BusyBox;
  # the final dot is emitted only after the complete read succeeded.
  { command -p od -A n -v -t u1 /proc/self/environ && printf '.\n'; } |
    LC_ALL=C command -p awk '
      $1 == "." { if (entry != "") exit 1; print "."; complete=1; next }
      {
        for (i=1; i<=NF; i++) {
          if ($i != 0) { entry = entry sprintf("%c", $i); continue }
          sep = index(entry, "=")
          name = substr(entry, 1, sep-1)
          if (sep && name ~ /^[A-Za-z_][A-Za-z0-9_]*$/ && (name !~ /^__readyci_/ || name == "__readyci_job_physical")) {
            value = substr(entry, sep+1)
            gsub(/\n/, "\n+", value)
            print name "\n+" value "\n."
          }
          entry = ""
        }
      }
      END { if (!complete) exit 1 }
    '
}
__readyci_job_exports() {
  while IFS= read -r __readyci_job_name; do
    case "$__readyci_job_name" in
      .) return 0 ;;
      __readyci_job_physical) ;;
      ''|[0-9]*|*[!a-zA-Z0-9_]*|__readyci_*) return 1 ;;
    esac
    IFS= read -r __readyci_job_line || return 1
    case "$__readyci_job_line" in +*) ;; *) return 1 ;; esac
    __readyci_job_value=${__readyci_job_line#+}
    while :; do
      IFS= read -r __readyci_job_line || return 1
      case "$__readyci_job_line" in
        .) break ;;
        +*) __readyci_job_value="$__readyci_job_value
${__readyci_job_line#+}" ;;
        *) return 1 ;;
      esac
    done
    if ! command export "$__readyci_job_name=$__readyci_job_value" 2>/dev/null; then
      # Shell-managed read-only values belong to the new shell. Preserve
      # their export attribute. Every other assignment failure is fatal.
      if (command unset "$__readyci_job_name") 2>/dev/null; then return 1; fi
      command export "$__readyci_job_name" || return 1
    fi
  done
  return 1
}
__readyci_job_cd() {
  [ -n "$1" ] && cd -- "$1" && [ . -ef "/proc/$__readyci_job_pin/cwd" ]
}
__readyci_job_load() {
  # env -i clears inherited exports, but the new image shell initializes
  # these again. Restore only what the previous command left exported.
  unset PWD OLDPWD PATH SHLVL
  __readyci_job_exports <"$__readyci_job_state/$1.env" || __readyci_job_lost 'the state the previous command left cannot be restored'
  IFS= read -r __readyci_job_pin <"$__readyci_job_state/$1.pin" && __readyci_job_pin_live "$1" "$__readyci_job_pin" || __readyci_job_lost 'the previous working directory is no longer held'
  __readyci_job_had_pwd=${PWD+x}
  __readyci_job_pwd=${PWD-}
  __readyci_job_had=${OLDPWD+x}
  __readyci_job_value=${OLDPWD-}
  __readyci_job_cd "$__readyci_job_pwd" 2>/dev/null || __readyci_job_cd "$__readyci_job_physical" || __readyci_job_lost 'the previous working directory cannot be restored'
  if [ -n "$__readyci_job_had_pwd" ]; then PWD=$__readyci_job_pwd; else unset PWD; fi
  if [ -n "$__readyci_job_had" ]; then OLDPWD=$__readyci_job_value; else unset OLDPWD; fi
  IFS= read -r __readyci_job_value <"$__readyci_job_state/$1.umask" && umask "$__readyci_job_value" || __readyci_job_lost 'the state the previous command left cannot be restored'
  unset __readyci_job_name __readyci_job_line __readyci_job_had_pwd __readyci_job_pwd __readyci_job_had __readyci_job_value __readyci_job_physical __readyci_job_pin
}
__readyci_job_mark() {
  command : >"$__readyci_job_state/$1" || __readyci_job_lost "could not record the $1 phase marker" "$2"
}
__readyci_job_leave() {
  { set +efuCx; } 2>/dev/null
  if [ -n "${2-}" ]; then
    __readyci_job_record "$2" || __readyci_job_lost 'the state this command left could not be recorded' "$1"
  fi
  if [ "$#" -gt 1 ]; then __readyci_job_mark returned "$1"; fi
  exit "$1"
}
__readyci_job_note() {
  set -- /proc/[0-9]*/fd/1 /proc/[0-9]*/fd/2
  (
    for __readyci_job_fd in "$@"; do
      __readyci_job_pid=${__readyci_job_fd#/proc/}
      __readyci_job_pid=${__readyci_job_pid%%/*}
      [ "$__readyci_job_pid" = "$$" ] && continue
      if [ "$__readyci_job_fd" -ef "/proc/$$/fd/1" ] || [ "$__readyci_job_fd" -ef "/proc/$$/fd/2" ]; then
        __readyci_job_name=
        IFS= read -r __readyci_job_name <"/proc/$__readyci_job_pid/comm" 2>/dev/null
        echo "readyci job container: a process this command started is still running (${__readyci_job_name:-unknown}). What it prints from now on is not in this log; send its output to a file to keep it." >&2
        break
      fi
    done
  )
  return 0
}
`

// jobContainerExec is how the job's shell runs a script in the container: with
// an empty environment, so the script's state is only what it loads.
const jobContainerID = `"$(<"$__readyci_job_state/container")"`
const jobContainerCleanEnv = `"$(command -v env || command -p -v env)" -i`
const jobContainerExec = `docker exec --interactive --workdir "$PWD" ` + jobContainerID + ` /bin/sh -c 'exec ` + jobContainerCleanEnv + ` "$@"' /bin/sh __readyci_job_state=/run/readyci-control /bin/sh -c "$__readyci_job_dispatch" /bin/sh `

// Docker can overlay an image's anonymous volume on a subtree of a bind
// mount. Check the actual mounts before running a command against that tree.
const jobContainerMountCheck = `__readyci_job_check_mounts() (
  local pid point id parent device root flags rest i
  local -a targets=("$__readyci_job_workspace" "$HOME" /tmp /var/tmp /run/readyci-input /run/readyci-control)
  local -a sources=("$__readyci_job_workspace" "$HOME" /tmp "$__readyci_job_state/vartmp" "$__readyci_job_state/input" "$__readyci_job_state/state")
  local -a seen=()
  if [ -n "$__readyci_job_cache_mount" ]; then targets+=(/cache/paths); sources+=(/cache/paths); fi
  pid=$(docker container inspect --format '{{.State.Pid}}' "$1") && [[ $pid =~ ^[1-9][0-9]*$ ]] || { echo 'readyci job container: the container is not running' >&2; return 1; }
  # docker run returns once the container is started, and on a busy runner its
  # first process can still be the container runtime's own, whose root this
  # user may not look into. Wait for the image's process before comparing.
  for i in {1..100}; do
    if [[ -d /proc/$pid/root/ ]] || ! [[ -d /proc/$pid ]]; then break; fi
    sleep 0.1
  done
  [[ -d /proc/$pid/root/ ]] || { echo "readyci job container: could not look into the container's mounts" >&2; return 1; }
  # The guest owns the local daemon. Read the kernel's resolved mount points
  # and confirm that the container sees the same bind roots as the runner.
  while read -r id parent device root point flags rest; do
    printf -v point '%b' "$point"
    for i in "${!targets[@]}"; do
      if [[ $point == "${targets[i]}" ]]; then
        [[ "${sources[i]}" -ef "/proc/$pid/root$point" ]] || { printf 'readyci job container: the mount at %q is not the runner directory it should be\n' "$point" >&2; return 1; }
        if [[ $point == /run/readyci-input && ,$flags, != *,ro,* ]]; then echo 'readyci job container: the sealed commands are mounted writable' >&2; return 1; fi
        seen[i]=1
        continue 2
      fi
    done
    for root in "${targets[@]}"; do
      if [[ $point == "$root/"* ]]; then
        printf 'readyci job container: image volume shadows a runner mount at %q\n' "$point" >&2
        return 1
      fi
    done
  done <"/proc/$pid/mountinfo" || { echo "readyci job container: could not read the container's mounts" >&2; return 1; }
  [[ ${#seen[@]} == ${#targets[@]} ]] || { echo 'readyci job container: a runner mount is missing from the container' >&2; return 1; }
)
`

// Keep the current and preceding image per dependency check in this lane.
// A digest pulled into the lane gets a tag in its source repository. Removing
// that tag also retires Docker's named digest when the last installer lets go.
const jobContainerRetain = `__readyci_job_retain() {
  local image=$1 tag=$2 old id pulled=${__readyci_job_pulled_image:-} marker images repo name owner
  local namespace=${2%:*} history=${2%:*}/${2##*:}
  local -A retained=() current=()
  old=$(docker image ls --quiet --no-trunc "$tag-current") || return 1
  id=$(docker image inspect --format '{{.Id}}' "$image") && [ -n "$id" ] || return 1
  if [ -n "$old" ] && [ "$old" != "$id" ]; then
    # Stage the incoming generation's predecessor without touching the
    # active pair. Publishing current below commits both with one tag write.
    docker image tag "$old" "$history:before-${id#sha256:}" || return 1
  fi
  if [ -n "$pulled" ]; then
    marker="${pulled%@*}:readyci-job-pulled-${pulled##*:}"
    docker image tag "$image" "$marker" || return 1
    __readyci_job_pulled_image=$marker
  fi
  docker image tag "$image" "$tag-current" || return 1
  __readyci_job_pulled_image=

  images=$(docker image ls --no-trunc --format '{{.Repository}} {{.Tag}} {{.ID}}') || return 1
  while read -r repo name id; do
    if [[ $repo == "$namespace" && $name == *-current ]]; then
      current[${name%-current}]=${id#sha256:}
      retained[$id]=1
    fi
  done <<<"$images"
  while read -r repo name id; do
    if [[ $repo == "$namespace/"* && $name == before-* ]]; then
      owner=${repo#"$namespace/"}
      if [[ ${current[$owner]-} == "${name#before-}" ]]; then
        retained[$id]=1
      else
        docker image rm "$repo:$name" >/dev/null || return 1
      fi
    fi
  done <<<"$images"
  while read -r repo name id; do
    if [[ $name =~ ^readyci-job-pulled-[0-9a-f]{64}$ && ! ${retained[$id]+yes} ]]; then
      docker image rm "$repo:$name" >/dev/null || return 1
    fi
  done <<<"$images"
}
`

// JobContainerRecoverPendingImage reconciles an interrupted pull before another
// dependency check can use the lane. Only the link text is read from the lane. Docker supplies the image's tags
// and resolves the pinned reference locally. A committed or independently
// tagged image can be shared by another installer.
const JobContainerRecoverPendingImage = `__preflight_recover_pending_image() (
  pending=$1
  [ -L "$pending" ] || return 0
  image=$(readlink -- "$pending") || return 1
  digest=${image##*@sha256:}
  case "$digest" in ''|*[!a-f0-9]*) return 1 ;; esac
  [ "$image" != "$digest" ] && [ "${#digest}" -eq 64 ] || return 1
  export DOCKER_HOST=unix:///var/run/docker.sock LC_ALL=C
  if tags=$(docker image inspect --format '{{range .RepoTags}}{{println .}}{{end}}' -- "$image" 2>&1); then
    owned="${image%@*}:readyci-job-pulled-$digest"
    familiar=${owned#docker.io/}
    case "$owned" in
      docker.io/library/*)
        remainder=${familiar#library/}
        case "$remainder" in */*) : ;; *) familiar=$remainder ;; esac ;;
    esac
    target=$image
    for tag in $tags; do
      # The containerd store also lists digest-only names in RepoTags.
      case "$tag" in *@sha256:*) continue ;; esac
      [ "$tag" = "$owned" ] || [ "$tag" = "$familiar" ] || { rm -- "$pending"; return $?; }
      target=$tag
    done
    docker image rm -- "$target" >/dev/null || return 1
  else
    case "$tags" in
      *'No such image:'*|*'No such object:'*) : ;;
      *) echo 'readyci: could not inspect the pending Docker image pull' >&2; return 1 ;;
    esac
  fi
  rm -- "$pending"
)`

const jobContainerCacheAvailable = `$(set -o pipefail; LC_ALL=C df -B1 --output=avail /cache | awk 'NR == 2 {print $1}')`
const jobContainerInsufficientSpace = "readyci job container: insufficient free space to retain the image; increase the cache lane size"

// Publish retention tags only when the lane can carry the image into the
// next run. Until then its previous tags still name the last two generations.
func jobContainerFinishImage(options jobContainerOptions) string {
	tag := fmt.Sprintf("readyci-job-cache:check-%x", sha256.Sum256([]byte(options.cacheOwner)))
	return fmt.Sprintf(`__readyci_image_status=0
if ! __readyci_available=`+jobContainerCacheAvailable+` || [[ ! $__readyci_available =~ ^[0-9]+$ ]]; then
  echo 'readyci job container: Docker storage inspection failed' >&2
  __readyci_image_status=%s
elif [ "$__readyci_available" -lt %d ]; then
  echo '`+jobContainerInsufficientSpace+`' >&2
  __readyci_image_status=%s
elif ! __readyci_job_retain %s %s; then
  echo 'readyci job container: could not retain the image in the cache lane' >&2
  __readyci_image_status=%s
fi
if [ "$__readyci_image_status" -ne 0 ]; then
  if [ -n "$__readyci_job_pulled_image" ] && ! docker image rm "$__readyci_job_pulled_image" >/dev/null; then
    echo 'readyci job container: could not discard the newly pulled image' >&2
  else
    __readyci_job_pulled_image=
  fi
  if [ "$__preflight_status" -eq 0 ]; then __preflight_status=$__readyci_image_status; fi
fi
if [ -n "${__readyci_job_pending_pull:-}" ] && [ -z "$__readyci_job_pulled_image" ] && ! rm -f -- "$__readyci_job_pending_pull"; then
  echo 'readyci job container: could not clear the pending image pull' >&2
  if [ "$__preflight_status" -eq 0 ]; then __preflight_status=%s; fi
fi
`, jobContainerUnavailableStatus, preflightapi.DockerPersistentStoreReserveBytes, jobContainerUnavailableStatus,
		ShellQuoteArg(options.Image), tag, jobContainerUnavailableStatus, jobContainerUnavailableStatus)
}

// Configure the isolated network namespace using the runner's iproute2.
// Only this short-lived helper can administer the network. Its filesystem
// contains the runner executable and its libraries, with no job image, mounts
// or image entrypoint involved. Remove the image after each namespace setup.
const jobContainerLoopback = `__readyci_job_loopback() (
  set -o pipefail
  local id=$1 image linkage status
  linkage=$(LC_ALL=C ldd /usr/sbin/ip) || return 1
  image=$(
    { echo usr/sbin/ip; awk '/=> \// {print substr($3,2)} $1 ~ /^\// {print substr($1,2)}' <<<"$linkage"; } |
      tar -C / -chf - --verbatim-files-from -T - | docker image import --message "$id" -
  ) || return 1
  docker run --rm --interactive --pull=never --read-only --cap-drop=ALL --cap-add=NET_ADMIN --security-opt no-new-privileges \
    --network "container:$id" --entrypoint /usr/sbin/ip "$image" -batch - <<'READYCI_LOOPBACK'
addr replace 127.0.0.2/32 dev lo scope host noprefixroute
addr replace ::1/128 dev lo
addr replace fd00:7263::1/128 dev lo nodad noprefixroute
READYCI_LOOPBACK
  status=$?
  docker image rm "$image" >/dev/null || return 1
  return "$status"
)
`

// jobContainerSetupScript defines the functions that start the container and
// run an entry in it, writes the library every command shares, and records
// the state the first command starts from. It runs in the job's own bash,
// after cache paths are linked and before any authored command. What the
// check declares is not exported there: the image's shell sets it when that
// first state is recorded.
func jobContainerSetupScript(options jobContainerOptions, cacheSetup string) string {
	image := ShellQuoteArg(options.Image)
	network := ""
	containerName := jobContainerName
	switch {
	case len(options.Services) > 0:
		network = " --network readyci_services"
		// Docker publishes both the name and the hostname. Keep service DNS unambiguous after a restart.
		aliases := make(map[string]bool, len(options.Services))
		for _, service := range options.Services {
			aliases[strings.ToLower(service.Name)] = true
		}
		for suffix := 2; aliases[containerName]; suffix++ {
			containerName = fmt.Sprintf("%s-%d", jobContainerName, suffix)
		}
	case options.NetworkNone:
		network = " --network none"
	}
	var script strings.Builder
	script.WriteString("__readyci_job_workspace=\"$PWD\"\n")
	if options.Pull {
		script.WriteString(JobContainerRecoverPendingImage)
		script.WriteByte('\n')
		script.WriteString(jobContainerRetain)
		script.WriteString("__readyci_job_pulled_image=\n__readyci_job_pending_pull=\n")
	}
	script.WriteString(jobContainerMountCheck)
	script.WriteString(jobContainerLoopback)
	// A restart after a step deadline uses the same definition, so the mounts
	// and the user cannot differ between the two.
	script.WriteString("__readyci_job_container_start() {\n")
	// Invalidate the previous ID before removal. A failed replacement must
	// never dispatch cleanup steps to the process that exceeded its deadline.
	script.WriteString("  : >\"$__readyci_job_state/container\" || return 1\n")
	script.WriteString("  docker rm -fv " + containerName + " >/dev/null 2>&1\n")
	// Only this child of the reserved scratch mount is exposed as /var/tmp.
	// Replacing a container also drops its private temporary build files.
	script.WriteString(`  if [ -d "$__readyci_job_state/vartmp" ]; then
    find "$__readyci_job_state/vartmp" -type d -exec chmod u+rwx -- {} \; && rm -rf -- "$__readyci_job_state/vartmp" || return 1
  fi
  mkdir -m 1777 -- "$__readyci_job_state/vartmp" || return 1
`)
	script.WriteString("  __readyci_job_cache_mount=\n")
	// Cache paths are links into the lane; they resolve only if it is mounted.
	script.WriteString("  if [ -d /cache/paths ]; then __readyci_job_cache_mount='--volume /cache/paths:/cache/paths'; fi\n")
	script.WriteString("  local id loopback_sysctl=''\n  if [ -d /proc/sys/net/ipv6/conf ]; then loopback_sysctl='--sysctl net.ipv6.conf.lo.disable_ipv6=0'; fi\n")
	// Cleanup restores the recorded environment, including Docker's HOSTNAME.
	// Give every replacement the same kernel hostname as the initial container.
	script.WriteString("  id=$(docker run --detach --name " + containerName + " --hostname " + containerName + " --pull=never --user \"$(id -u):$(id -g)\" --security-opt no-new-privileges" + network +
		" --no-healthcheck $loopback_sysctl --volume \"$__readyci_job_workspace:$__readyci_job_workspace\" --volume \"$HOME:$HOME\" --volume /tmp:/tmp --volume \"$__readyci_job_state/vartmp:/var/tmp\" --volume \"$__readyci_job_state/input:/run/readyci-input:ro\" --volume \"$__readyci_job_state/state:/run/readyci-control\" $__readyci_job_cache_mount" +
		" --workdir \"$__readyci_job_workspace\" --env HOME=\"$HOME\" --entrypoint /bin/sh " + image + " -c 'IFS= read -r idle <>\"$1\"' sh /run/readyci-control/hold) || return 1\n")
	script.WriteString("  __readyci_job_check_mounts \"$id\" || { docker rm -fv \"$id\" >/dev/null; return 1; }\n")
	script.WriteString("  if [ -n \"$loopback_sysctl\" ]; then __readyci_job_loopback \"$id\" || { echo 'readyci job container: loopback setup failed' >&2; docker rm -fv \"$id\" >/dev/null; return 1; }; fi\n")
	script.WriteString("  printf '%s\\n' \"$id\" >\"$__readyci_job_state/container\"\n")
	script.WriteString("}\n")
	script.WriteString("__readyci_job_container_setup() {\n")
	const pending = "/cache/" + preflightapi.DockerPendingJobPull
	const inspectDockerRoot = "docker_root=$(docker info --format '{{.DockerRootDir}}') || { echo 'readyci job container: Docker storage inspection failed' >&2; return " + jobContainerUnavailableStatus + "; }\n"
	if options.Pull {
		script.WriteString("  local docker_root\n  " + inspectDockerRoot)
		script.WriteString("  if [ \"$docker_root\" != /cache/docker ]; then echo 'readyci job container: image preparation requires persistent Docker storage; increase the cache lane size' >&2; return " + jobContainerUnavailableStatus + "; fi\n")
		script.WriteString("  __preflight_recover_pending_image " + pending + " || { echo 'readyci job container: could not recover the pending image pull' >&2; return " + jobContainerUnavailableStatus + "; }\n")
	}
	script.WriteString("  if ! docker image inspect " + image + " >/dev/null 2>&1; then\n")
	if options.Pull {
		pinned := ShellQuoteArg(preflightapi.CanonicalJobContainerImage(options.Image))
		script.WriteString("    __readyci_job_pending_pull=" + pending + "\n")
		script.WriteString("    ln -sT -- " + pinned + " \"$__readyci_job_pending_pull\" && sync -- \"${__readyci_job_pending_pull%/*}\" || { echo 'readyci job container: could not record the pending image pull' >&2; return " + jobContainerUnavailableStatus + "; }\n")
		script.WriteString("    printf '%s\\n' " + ShellQuoteArg("readyci job container: pulling "+options.Image) + " >&2\n")
		// A recovered pull allocation is not evidence that the whole lane is
		// exhausted. Report the original error unless rollback and a fresh
		// free-space observation both establish the lane can be reused.
		fmt.Fprintf(&script, `    local pull_error __readyci_available
    if ! pull_error=$(docker pull --quiet %s 2>&1); then
      if ! __preflight_recover_pending_image "$__readyci_job_pending_pull"; then
        echo 'readyci job container: could not recover the pending image pull' >&2
      elif [[ ${pull_error,,} == *'no space left on device'* || ${pull_error,,} == *enospc* ]] &&
          __readyci_available=%s && [[ $__readyci_available =~ ^[0-9]+$ ]] && [ "$__readyci_available" -ge %d ]; then
        echo '%s' >&2
        return %s
      fi
      printf '%%s\n' "$pull_error" >&2
      echo 'readyci job container: image pull failed' >&2
      return %s
    fi
`, image, jobContainerCacheAvailable, preflightapi.DockerPersistentStoreReserveBytes, jobContainerInsufficientSpace,
			jobContainerUnavailableStatus, jobContainerUnavailableStatus)
		script.WriteString("    __readyci_job_pulled_image=" + pinned + "\n")
	} else {
		script.WriteString("    local docker_root\n    " + inspectDockerRoot)
		script.WriteString("    if [ \"$docker_root\" != /cache/docker ]; then echo 'readyci job container: the persistent Docker store is unavailable; check the cache lane capacity' >&2; return " + jobContainerUnavailableStatus + "; fi\n")
		script.WriteString("    printf '%s\\n' " + ShellQuoteArg("readyci job container: image unavailable: "+options.Image+" is not in this project's cache. Name it in the dependency check's container field, which pulls it.") + " >&2\n")
		script.WriteString("    return " + jobContainerUnavailableStatus + "\n")
	}
	script.WriteString("  fi\n")
	// Open cache generations after image preparation succeeds, before any
	// process from the image has access to the writable cache mount.
	script.WriteString(cacheSetup)
	script.WriteString("  __readyci_job_container_start || { printf '%s\\n' 'readyci job container: start failed' >&2; return " + jobContainerUnavailableStatus + "; }\n")
	script.WriteString("}\n")
	// A prepare, command, post or always entry runs through this function. It
	// reports how the entry ended: with an exit, with a return, or by reaching
	// its end. The phase function that called it then does the same.
	script.WriteString("__readyci_job_in() {\n")
	script.WriteString("  rm -f \"$__readyci_job_state/state/completed\" \"$__readyci_job_state/state/returned\" || __readyci_job_staging_failed\n")
	script.WriteString("  " + jobContainerExec + "\"$1\"\n")
	script.WriteString("  __readyci_job_status=$?\n")
	script.WriteString("  __readyci_job_flow=\n")
	script.WriteString("  if [ ! -e \"$__readyci_job_state/state/returned\" ]; then\n    __readyci_job_flow=exit\n")
	script.WriteString("  elif [ ! -e \"$__readyci_job_state/state/completed\" ]; then\n    __readyci_job_flow=return\n  fi\n")
	script.WriteString("  return \"$__readyci_job_status\"\n")
	script.WriteString("}\n")
	script.WriteString("__readyci_job_staging_failed() { echo 'readyci job container: failed to stage command inputs or state' >&2; exit " + jobContainerUnavailableStatus + "; }\n")
	script.WriteString("__readyci_job_state=\"$(mktemp -d /var/tmp/readyci-job.XXXXXXXX)\" || __readyci_job_staging_failed\n")
	script.WriteString("mkdir -m 0700 -- \"$__readyci_job_state/input\" \"$__readyci_job_state/state\" || __readyci_job_staging_failed\n")
	script.WriteString("mkfifo -m 0600 -- \"$__readyci_job_state/state/hold\" || __readyci_job_staging_failed\n")
	// A step runs in a child shell, which inherits variables but not functions.
	script.WriteString("export __readyci_job_state\n")
	script.WriteString("__readyci_job_stage() { printf '%s' \"$2\" >\"$__readyci_job_state/input/$1\" || __readyci_job_staging_failed; }\n")
	script.WriteString("__readyci_job_stage lib " + ShellQuoteArg(jobContainerLibrary) + "\n")
	// Source a literal assignment, then evaluate its value outside the sourced
	// file, preserving sh -c semantics (including return, $0 and stdin).
	const entry = `. "/run/readyci-input/entry-$1" && [ -n "${__readyci_job_text-}" ] || exit 70; shift; eval "unset __readyci_job_text; $__readyci_job_text"`
	// Observe the exec's original output pipes after the authored shell and
	// its EXIT trap finish, including when it calls exit or exec itself.
	dispatch := `. "/run/readyci-input/lib" || exit 70
/bin/sh -c ` + ShellQuoteArg(entry) + ` "$0" "$@"
__readyci_job_status=$?
__readyci_job_note
exit "$__readyci_job_status"`
	script.WriteString("export __readyci_job_dispatch=" + ShellQuoteArg(dispatch) + "\n")
	for index, entry := range options.entries {
		assignment := "__readyci_job_text=" + ShellQuoteArg(entry)
		script.WriteString("__readyci_job_stage entry-" + strconv.Itoa(index) + " " + ShellQuoteArg(assignment) + "\n")
	}
	script.WriteString("__readyci_job_stage vars " + ShellQuoteArg(RunEnvScript(options.Env, false)) + "\n")
	script.WriteString("__readyci_job_env='--env __readyci_job_state=/run/readyci-control'\n")
	script.WriteString("for __readyci_job_name in $(compgen -e); do\n")
	script.WriteString("  case \"$__readyci_job_name\" in\n")
	script.WriteString("    READYCI_CACHE_DIR) continue ;;\n")
	script.WriteString("    " + jobContainerRunnerEnvPattern + ") __readyci_job_env=\"$__readyci_job_env --env $__readyci_job_name\" ;;\n")
	script.WriteString("  esac\ndone\n")
	script.WriteString("__readyci_job_container_setup\n")
	script.WriteString("__readyci_job_setup_status=$?\n")
	script.WriteString("if [ $__readyci_job_setup_status -ne 0 ]; then exit $__readyci_job_setup_status; fi\n")
	// What the job gives a command is recorded once, by the image's own shell:
	// the image's environment, the runner's variables passed in, and then what
	// the check declares, which wins as an export does natively. Commands start
	// from a recorded state and from nothing else. The file mode mask is the
	// job's own, as it is for a native command: a runner's is not Docker's
	// default.
	initial := "\"$__readyci_job_state/state/" + jobContainerInitialState
	script.WriteString("printf '1\\n' >" + initial + ".pin\" || __readyci_job_staging_failed\n")
	script.WriteString("docker exec --workdir \"$PWD\" $__readyci_job_env " + jobContainerID + " /bin/sh -c " +
		ShellQuoteArg(jobContainerCleanEnv+` /bin/sh -c : && . "/run/readyci-input/lib" && export CI="${CI-true}" && . "/run/readyci-input/vars" && __readyci_job_record initial`) +
		" || { printf '%s\\n' 'readyci job container: the image could not record its environment; it needs /bin/sh, env, od and awk' >&2; exit " + jobContainerUnavailableStatus + "; }\n")
	script.WriteString("umask >" + initial + ".umask\" || __readyci_job_staging_failed\n")
	script.WriteString("for __readyci_job_name in env pin umask; do\n")
	for _, state := range []string{jobContainerSessionState, jobContainerAlwaysState} {
		script.WriteString("  cp " + initial + ".$__readyci_job_name\" \"$__readyci_job_state/state/" + state + ".$__readyci_job_name\" || __readyci_job_staging_failed\n")
	}
	script.WriteString("done\n")
	return script.String()
}

// command compiles an authored command, run by the image's own shell.
// The shell starts with an empty environment and takes its state from the
// scope's files. stepEnv is what a step declares for itself; it is set after
// that state, as a step's own environment is set after its shell inherits the
// job's, and it is set here and nowhere on the runner.
//
// Prepare, command, post and always entries are, natively, lines of one shell
// function. An `exit` in one ends every phase that shares its shell, and a
// `return` ends only the function, so the rest of that phase is skipped and
// the run goes on: a `return 0` in prepare must not skip the tests. The entry
// therefore runs as a function here too and records how far it got. The job's
// shell then does what the entry would have done to it.
//
// A step's text is passed to a child shell of the job's, which has none of
// its functions, so a step is the exec itself.
func (options *jobContainerOptions) command(command string, scope jobContainerScope, stepEnv map[string]string, recordState bool) string {
	index := strconv.Itoa(len(options.entries))
	inline := scope == jobContainerSession || scope == jobContainerAlways
	state := jobContainerInitialState
	switch scope {
	case jobContainerSession, jobContainerStep:
		state = jobContainerSessionState
	case jobContainerAlways:
		state = jobContainerAlwaysState
	}
	var script strings.Builder
	if !inline {
		// Native step shells initialize IFS after inheriting the caller's exports.
		script.WriteString("__readyci_job_step_ifs=$IFS\n")
	}
	// Without its state a command would run from the wrong directory with the
	// wrong variables, so it does not run at all.
	script.WriteString(". \"/run/readyci-input/lib\" || exit 70\n__readyci_job_load " + state + " || exit 70\n")
	script.WriteString(RunEnvScript(stepEnv, false))
	if !inline {
		script.WriteString("IFS=$__readyci_job_step_ifs\nunset __readyci_job_step_ifs\n")
		// A step's status is its command's.
		script.WriteString(command + "\n")
		options.entries = append(options.entries, script.String())
		return jobContainerExec + index
	}
	// The marker is reached only when the entry ran to its end and did not
	// return early; leaving is reached unless the entry called exit.
	script.WriteString("__readyci_job_entry() {\n" + command + "\n__readyci_job_status=$?\n__readyci_job_mark completed \"$__readyci_job_status\"\nreturn \"$__readyci_job_status\"\n}\n")
	// An inline entry always reports whether it returned. Save its shell
	// state only when another entry or step inherits it.
	if !recordState {
		state = "''"
	}
	script.WriteString("__readyci_job_entry\n__readyci_job_leave \"$?\" " + state + "\n")
	options.entries = append(options.entries, script.String())
	return "__readyci_job_in " + index + "; " +
		"case \"$__readyci_job_flow\" in exit) exit \"$__readyci_job_status\" ;; return) return \"$__readyci_job_status\" ;; esac; " +
		"(exit \"$__readyci_job_status\")"
}

// jobContainerAfterStep runs in the job's bash when a step with a deadline
// has ended. A deadline kills the docker client, not the command inside the
// container, so the container is replaced before an always step can run. A
// command can exit 124 on its own, and then keeps its container: only
// timeout's own diagnostic says that it signalled the command.
const jobContainerAfterStep = `if [ "$__readyci_timed_out" -eq 1 ] && [ "${3:-}" = restart-on-timeout ]; then
  __readyci_job_container_start || printf '%s\n' 'readyci job container: restart after a step deadline failed' >&2
fi
`
