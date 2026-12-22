package verificationplan

import (
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/DeanStr/readyci-cli/pkg/config"
	"github.com/DeanStr/readyci-cli/pkg/diagnosiscommon"
	"github.com/DeanStr/readyci-cli/pkg/preflightapi"
)

const jobContainerTestImage = "ruby:3.4-bookworm@sha256:80259ba83f866aaa43c689e11569dc950b2e508effca0799d50608f7c4ca6172"

func TestJobImageCacheUsesCanonicalReference(t *testing.T) {
	setup := func(image string) string {
		t.Helper()
		script, err := cachePathSetupScriptFor([]string{"vendor"}, nil, nil, "", image)
		if err != nil {
			t.Fatal(err)
		}
		return script
	}
	original := setup(jobContainerTestImage)
	for _, alias := range []string{"docker.io/library/" + jobContainerTestImage, strings.Replace(jobContainerTestImage, ":3.4-bookworm", "", 1)} {
		if setup(alias) != original {
			t.Errorf("cache differs for equivalent image %s", alias)
		}
	}
	for _, different := range []string{"", strings.Replace(jobContainerTestImage, "ruby:", "python:", 1), strings.Replace(jobContainerTestImage, "sha256:8", "sha256:0", 1)} {
		if setup(different) == original {
			t.Errorf("cache overlaps with %q", different)
		}
	}
	if _, err := cachePathSetupScriptFor([]string{"vendor"}, nil, nil, "", "ruby:latest"); err == nil {
		t.Error("accepted a mutable cache image")
	}
}

// jobContainerMatrixEnv stands for the variables a matrix variant gives a run.
var jobContainerMatrixEnv = map[string]string{"VARIANT": "two words"}

func jobContainerCommandFor(t *testing.T, yaml, check string, secrets bool) (string, error) {
	t.Helper()
	cfg, err := config.ParseProjectConfig([]byte(yaml), "jobcontainer")
	if err != nil {
		return "", err
	}
	plan, err := ResolveCheck(check, cfg, ResolveOptions{})
	if err != nil {
		return "", err
	}
	plan.Run.SecretsRequested = &secrets
	plan.Run, _ = applyVariantToRunSpec(plan, Variant{Env: jobContainerMatrixEnv})
	command, err := CommandForRunSpec(plan.Run)
	if err != nil {
		return "", err
	}
	if created, steps := CommandAndSteps(plan.Run, command); created != command || len(steps) != 0 {
		t.Fatalf("a job container check must be one compiled command, got steps %v", steps)
	}
	return command, nil
}

// The image the user names is in the command the plan seals. The worker is
// told nothing else: every authored command is an exec into one container
// that the compiled command starts, and only a dependency check may pull.
func TestJobContainerIsCompiledIntoTheRunCommand(t *testing.T) {
	yaml := `version: 1
image: ubuntu-24.04-ci-docker
network:
  mode: none
  warm_mode: allowlist
  warm_allowlist: [registry-1.docker.io]
checks:
  dependencies:
    docker: true
    container: ` + jobContainerTestImage + `
    command: bundle install
  test:
    docker: true
    container: ` + jobContainerTestImage + `
    prepare: bundle check
    steps:
      - name: unit
        env:
          SUITE: unit
        command: bundle exec rake test
`
	test, err := jobContainerCommandFor(t, yaml, "test", false)
	if err != nil {
		t.Fatal(err)
	}
	for _, expected := range []string{
		"docker run --detach --name readyci-job --hostname readyci-job --pull=never --user \"$(id -u):$(id -g)\" --security-opt no-new-privileges --network none",
		"--volume \"$__readyci_job_workspace:$__readyci_job_workspace\" --volume \"$HOME:$HOME\" --volume /tmp:/tmp",
		"--entrypoint /bin/sh " + jobContainerTestImage + " -c 'IFS= read -r idle <>\"$1\"' sh /run/readyci-control/hold",
		"image unavailable: " + jobContainerTestImage + " is not in this project",
		"return 76",
		// What the job gives a command is recorded once: the runner's variables passed in, then what the
		// matrix variant declares for the whole run, set by the image's own shell.
		`docker exec --workdir "$PWD" $__readyci_job_env "$(<"$__readyci_job_state/container")" /bin/sh -c '` + jobContainerCleanEnv + ` /bin/sh -c : && . "/run/readyci-input/lib" && export CI="${CI-true}" && . "/run/readyci-input/vars" && __readyci_job_record initial'`,
		// The file mode mask is the job's own, not the one Docker gives a process in the container.
		`umask >"$__readyci_job_state/state/initial.umask" || __readyci_job_staging_failed`,
		`cp "$__readyci_job_state/state/initial.$__readyci_job_name" "$__readyci_job_state/state/session.$__readyci_job_name"`,
		`cp "$__readyci_job_state/state/initial.$__readyci_job_name" "$__readyci_job_state/state/always.$__readyci_job_name"`,
		// Every command then starts from an empty environment and a recorded state, never from what the
		// image or the runner would add again.
		`docker exec --interactive --workdir "$PWD" "$(<"$__readyci_job_state/container")" /bin/sh -c 'exec ` + jobContainerCleanEnv + ` "$@"' /bin/sh __readyci_job_state=/run/readyci-control /bin/sh -c `,
		// What every command shares is written once, to the run's scratch space.
		`__readyci_job_stage lib `, `>"$__readyci_job_state/input/$1" || __readyci_job_staging_failed`,
		// A prepare entry continues from the previous command's state and leaves its own. Without that
		// state it does not run.
		"__readyci_job_load session || exit 70\n__readyci_job_entry() {\nbundle check\n",
		`__readyci_job_in 0; case "$__readyci_job_flow"`,
		// Its state is written out after it returns, not from an exit trap an entry of its own could replace.
		"__readyci_job_entry\n__readyci_job_leave \"$?\" session\n",
		`--volume "$__readyci_job_state/input:/run/readyci-input:ro" --volume "$__readyci_job_state/state:/run/readyci-control"`,
		`__readyci_job_exports <"$__readyci_job_state/$1.env"`,
		// An exit in an entry ends the phases that share its shell; a return ends only its own phase.
		`case "$__readyci_job_flow" in exit) exit "$__readyci_job_status" ;; return) return "$__readyci_job_status" ;; esac; (exit "$__readyci_job_status")`,
		// A step's own environment is set inside the container, after the state it starts from.
		"__readyci_job_load session || exit 70\nexport SUITE=unit || exit 70\nIFS=$__readyci_job_step_ifs\nunset __readyci_job_step_ifs\nbundle exec rake test\n",
	} {
		if !strings.Contains(test, expected) {
			t.Fatalf("test command omits %q:\n%s", expected, test)
		}
	}
	// Only the one recording exec passes the runner's variables; a command that got them again on every
	// exec would see a variable an earlier command unset.
	// Nor does the job's own shell export what the check or a step declares: its docker and timeout are
	// not looked up through a PATH written for the image.
	if strings.Count(test, "--cap-add") != 1 || !strings.Contains(test, "--read-only --cap-drop=ALL --cap-add=NET_ADMIN") {
		t.Fatal("only the runner's network setup helper may receive NET_ADMIN")
	}
	for _, forbidden := range []string{"docker pull", "docker.sock", "--privileged", "--interactive --workdir \"$PWD\" $__readyci_job_env",
		"\nexport VARIANT='two words' || exit 70\n", "    export SUITE=unit || exit 70\n"} {
		if strings.Contains(test, forbidden) {
			t.Fatalf("test command contains %q:\n%s", forbidden, test)
		}
	}
	if strings.Count(test, "$__readyci_job_env "+jobContainerID) != 1 {
		t.Fatalf("the runner's variables are passed to more than the recording exec:\n%s", test)
	}
	// The container exists before the first authored command, and the check's environment is set in it.
	if setup, first := strings.Index(test, "__readyci_job_container_setup\n__readyci_job_setup_status"), strings.Index(test, "__readyci_job_in 0;"); setup < 0 || first < setup {
		t.Fatalf("job container is not set up before the environment and the first command:\n%s", test)
	}

	// The dependency check is planned the way a session plans it: for its consumer, with the warm network.
	cfg, err := config.ParseProjectConfig([]byte(yaml), "jobcontainer")
	if err != nil {
		t.Fatal(err)
	}
	consumer, err := ResolveCheck("test", cfg, ResolveOptions{})
	if err != nil {
		t.Fatal(err)
	}
	warm, err := DependencyWarmPlansForChecks(cfg, []CheckPlan{consumer}, ResolveOptions{})
	if err != nil || len(warm) != 1 || warm[0].Name != "dependencies" || warm[0].Run.NetworkMode != "allowlist" {
		t.Fatalf("warm plans = %+v, %v", warm, err)
	}
	dependencies, err := CommandForRunSpec(warm[0].Run)
	if err != nil {
		t.Fatal(err)
	}
	for _, expected := range []string{"docker pull --quiet " + jobContainerTestImage, "image pull failed",
		"__readyci_job_retain " + jobContainerTestImage + " readyci-job-cache:check-", "--pull=never", "\nbundle install\n"} {
		if !strings.Contains(dependencies, expected) {
			t.Fatalf("dependency command omits %q:\n%s", expected, dependencies)
		}
	}
	marker := strings.Index(dependencies, "ln -sT -- "+preflightapi.CanonicalJobContainerImage(jobContainerTestImage))
	if marker < 0 || marker >= strings.Index(dependencies, "docker pull --quiet "+jobContainerTestImage) {
		t.Fatal("the exact missing digest must be recorded before Docker can start the pull")
	}
	// The dependency check runs with the warm network, so its container is not cut off from it.
	if strings.Contains(dependencies, "--network none") || strings.Contains(dependencies, "image unavailable") {
		t.Fatalf("dependency check cannot reach the registry or refuses to pull:\n%s", dependencies)
	}
}

func TestJobContainerDiagnosesStagingFailures(t *testing.T) {
	setup := jobContainerSetupScript(jobContainerOptions{Image: jobContainerTestImage}, "")
	cmd := exec.Command("/bin/bash", "-c", "mktemp() { return 1; }\n"+setup)
	out, err := cmd.CombinedOutput()
	if status, ok := err.(*exec.ExitError); !ok || status.ExitCode() != 76 || !strings.Contains(string(out), "readyci job container: failed to stage command inputs or state") {
		t.Fatalf("scratch failure: %v: %s", err, out)
	}
}

func TestJobContainerRetainsTwoGenerationsPerInstaller(t *testing.T) {
	script := jobContainerRetain + `
declare -A tags sources
docker() {
  case "$1 $2" in
    "image ls")
      if [[ $3 == --quiet ]]; then printf '%s' "${tags[$5]-}"; return; fi
      [[ ${fail_list:-} != yes ]] || return 1
      for ref in "${!tags[@]}"; do printf '%s %s %s\n' "${ref%:*}" "${ref##*:}" "${tags[$ref]}"; done;;
    "image inspect") printf '%s' "${sources[$5]}";;
    "image tag")
      [[ $4 != "${fail_tag:-}" ]] || return 1
      tags[$4]=${sources[$3]:-$3};;
    "image rm")
      if [[ $3 == cache/*:before-* ]]; then unset 'tags[$3]'; return 0; fi
      local ref="${3%:*}@sha256:${3##*-}"
      [[ -n ${tags[$3]} && -n ${sources[$ref]} ]] || return 1
      unset 'tags[$3]' 'sources[$ref]';;
    *) return 1;;
  esac
}
acquire() {
  __readyci_job_pulled_image=
  if [[ ! ${sources[$1]+seen} ]]; then
    sources[$1]=${1##*:}
    __readyci_job_pulled_image=$1
  fi
  __readyci_job_retain "$1" "cache:$2"
}
set -e
first=repo@sha256:$(printf '%064x' 1)
second=repo@sha256:$(printf '%064x' 2)
third=repo@sha256:$(printf '%064x' 3)
seed=repo@sha256:$(printf '%064x' 4)
sources[$seed]=${seed##*:}
acquire "$first" a
acquire "$first" b
acquire "$second" a
for destination in "cache/a:before-${third##*:}" "repo:readyci-job-pulled-${third##*:}" "cache:a-current"; do
  (
    fail_tag=$destination
    if acquire "$third" a; then exit 1; fi
    [[ ${tags[cache:a-current]} == "${second##*:}" && ${tags[cache/a:before-${second##*:}]} == "${first##*:}" ]]
  )
done
# If cleanup fails after the commit, the new pair is already complete.
(
  fail_list=yes
  if acquire "$third" a; then exit 1; fi
  [[ ${tags[cache:a-current]} == "${third##*:}" && ${tags[cache/a:before-${third##*:}]} == "${second##*:}" ]]
  unset fail_list
  acquire "$third" a
  [[ ! ${tags[cache/a:before-${second##*:}]+seen} ]]
)
acquire "$third" a
acquire "$third" a
[[ ${sources[$first]+seen} && ${tags[cache:a-current]} == "${third##*:}" && ${tags[cache/a:before-${third##*:}]} == "${second##*:}" ]]
acquire "$second" b
[[ ${sources[$first]+seen} ]]
acquire "$third" b
[[ ! ${sources[$first]+seen} && ${sources[$second]+seen} && ${sources[$third]+seen} ]]
acquire "$seed" a
acquire "$second" a
acquire "$third" a
[[ ${sources[$seed]+seen} && ${#tags[@]} == 6 ]]`
	if out, err := exec.Command("/bin/bash", "-c", script).CombinedOutput(); err != nil {
		t.Fatalf("retention across updates and installers: %v: %s", err, out)
	}
}

func TestJobContainerDependencyRequiresPersistentDockerStorage(t *testing.T) {
	setup := jobContainerSetupScript(jobContainerOptions{Image: jobContainerTestImage, Pull: true}, "")
	definitions, _, _ := strings.Cut(setup, "__readyci_job_in()")
	script := definitions + `
docker() {
  case "$1 $2" in
    'info --format') echo "$ROOT";;
    'image ls') return 0;;
    'image inspect'|'image tag') echo "$2";;
    *) exit 99;;
  esac
}
__readyci_job_container_start() { echo started; }
__readyci_job_container_setup
`
	for _, root := range []string{"/var/lib/readyci/docker-seed", "/cache/docker"} {
		cmd := exec.Command("/bin/bash", "-c", script)
		cmd.Env = append(os.Environ(), "ROOT="+root)
		output, err := cmd.CombinedOutput()
		if root == "/cache/docker" {
			if err != nil || !strings.Contains(string(output), "started") || strings.Contains(string(output), "tag\n") {
				t.Fatalf("persistent store: %v, %s", err, output)
			}
		} else if exit, ok := err.(*exec.ExitError); !ok || exit.ExitCode() != 76 || !strings.Contains(string(output), "increase the cache lane size") || strings.Contains(string(output), "started") {
			t.Fatalf("ephemeral store: %v, %s", err, output)
		}
	}
}

func TestJobContainerRetriesInterruptedAndFailedPullsOnExistingWorkers(t *testing.T) {
	setup := jobContainerSetupScript(jobContainerOptions{Image: jobContainerTestImage, Pull: true}, "")
	functions, _, _ := strings.Cut(setup, "__readyci_job_in()")
	pending := filepath.Join(t.TempDir(), "pending")
	functions = strings.ReplaceAll(functions, "/cache/"+preflightapi.DockerPendingJobPull, ShellQuoteArg(pending))
	script := functions + `
pending=$1
previous=registry.test/old@sha256:$(printf '%064x' 2)
ln -sT -- "$previous" "$pending" || exit 1
sync() {
  [ "$1" = -- ] && [ "$2" = "${pending%/*}" ] && [ -L "$pending" ] || return 1
  [ -f allow-sync ] || return 1
  command sync -- "$2" && touch synced
}
docker() {
  case "$1 $2" in
    'info --format') echo /cache/docker ;;
    'image inspect')
      if [ "${!#}" = "$previous" ] && [ ! -f retired ]; then return 0; fi
      echo 'Error: No such image: fixture' >&2; return 1 ;;
    'image ls') : ;;
    'image rm') [ "${!#}" = "$previous" ] && touch retired ;;
    pull*) test -L "$pending" && test -f synced || exit 29
      if [ ! -f attempted ]; then touch attempted; return 1; fi ;;
    *) return 1 ;;
  esac
}
__readyci_job_container_start() { :; }
__readyci_job_container_setup; status=$?
[ "$status" = 76 ] && [ -L "$pending" ] && [ ! -f attempted ] || exit 3
touch allow-sync
__readyci_job_container_setup; status=$?
[ "$status" = 76 ] && [ -f retired ] && [ -f attempted ] && [ ! -L "$pending" ] || exit 2
__readyci_job_container_setup && [ -L "$pending" ] && [ "$(readlink "$pending")" = "$__readyci_job_pulled_image" ]`
	run := exec.Command("/bin/bash", "-c", script, "test", pending)
	run.Dir = t.TempDir()
	if out, err := run.CombinedOutput(); err != nil {
		t.Fatalf("retry without worker-side recovery: %v\n%s", err, out)
	}
}

func TestJobContainerPullReportsCacheSpaceAfterRecovery(t *testing.T) {
	setup := jobContainerSetupScript(jobContainerOptions{Image: jobContainerTestImage, Pull: true}, "")
	definitions, _, _ := strings.Cut(setup, "__readyci_job_in()")
	rawError := "write /cache/docker/layers: no space left on device"
	for _, tc := range []struct {
		name, available, recovered, pullError, want string
	}{
		{"reserve restored", "1073741824", "yes", rawError, "insufficient free space to retain the image"},
		{"below reserve", "0", "yes", rawError, rawError},
		{"recovery failed", "1073741824", "no", rawError, rawError},
		{"inspection failed", "unavailable", "yes", rawError, rawError},
		{"registry failure", "1073741824", "yes", "registry unavailable", "registry unavailable"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			pending := filepath.Join(t.TempDir(), "pending")
			script := strings.ReplaceAll(definitions, "/cache/"+preflightapi.DockerPendingJobPull, ShellQuoteArg(pending)) + `
docker() {
  case "$1 $2" in
    "info --format") echo /cache/docker ;;
    "image inspect") echo 'No such image: fixture' >&2; return 1 ;;
    pull*) echo "$PULL_ERROR" >&2; return 1 ;;
    *) return 1 ;;
  esac
}
__preflight_recover_pending_image() {
  if [ -L "$1" ]; then [ "$RECOVERED" = yes ] && rm "$1"; fi
}
df() { printf 'Avail\n%s\n' "$AVAILABLE"; }
__readyci_job_container_setup`
			cmd := exec.Command("/bin/bash", "-c", script)
			cmd.Env = append(os.Environ(), "AVAILABLE="+tc.available, "RECOVERED="+tc.recovered, "PULL_ERROR="+tc.pullError)
			out, err := cmd.CombinedOutput()
			if exit, ok := err.(*exec.ExitError); !ok || exit.ExitCode() != 76 || !strings.Contains(string(out), tc.want) {
				t.Fatalf("pull failure = %v, %s", err, out)
			}
			if tc.want != tc.pullError && strings.Contains(string(out), tc.pullError) {
				t.Fatalf("recovered allocation failure still signals cache eviction: %s", out)
			}
		})
	}
}

func TestJobContainerMissingImageReportsTheActiveDockerStore(t *testing.T) {
	for _, tc := range []struct{ root, want string }{
		{"/cache/docker", "image unavailable:"},
		{"/run/readyci/docker-seed", "the persistent Docker store is unavailable"},
		{"", "Docker storage inspection failed"},
	} {
		t.Run(tc.root, func(t *testing.T) {
			// The setup stops before teardown, so its state directory stays
			// behind. On a runner that is the job's own /var/tmp.
			setup := strings.ReplaceAll(jobContainerSetupScript(jobContainerOptions{Image: jobContainerTestImage}, ""),
				"/var/tmp/readyci-job.", filepath.Join(t.TempDir(), "readyci-job."))
			script := `
docker() {
  case "$1" in
    image) return 1 ;;
    info) [ -n "$DOCKER_TEST_ROOT" ] && echo "$DOCKER_TEST_ROOT" ;;
    *) return 99 ;;
  esac
}
` + setup
			cmd := exec.Command("bash", "-c", script)
			cmd.Env = append(os.Environ(), "DOCKER_TEST_ROOT="+tc.root)
			output, err := cmd.CombinedOutput()
			exit, ok := err.(*exec.ExitError)
			if !ok || exit.ExitCode() != 76 || !strings.Contains(string(output), tc.want) {
				t.Fatalf("setup returned %v: %s", err, output)
			}
			code := exit.ExitCode()
			if summary := diagnosiscommon.JobContainerFailure(string(output), &code); summary != strings.TrimSpace(string(output)) {
				t.Fatalf("setup diagnosis %q lost the Docker storage diagnostic: %s", summary, output)
			}
		})
	}
}

func TestJobContainerJoinsTheServiceNetworkAndRestartsAfterAStepDeadline(t *testing.T) {
	command, err := jobContainerCommandFor(t, `version: 1
image: ubuntu-24.04-ci-docker
services:
  ReadyCI-Job:
    type: postgres
    version: "16"
    health:
      command: pg_isready -U postgres
  readyci-job-2:
    type: postgres
    version: "16"
    health:
      command: pg_isready -U postgres
checks:
  test:
    docker: true
    services: [ReadyCI-Job, readyci-job-2]
    container: `+jobContainerTestImage+`
    steps:
      - name: integration
        timeout: 30s
        command: bundle exec rake test:integration
`, "test", false)
	if err != nil {
		t.Fatal(err)
	}
	for _, expected := range []string{
		"--network readyci_services",
		"docker rm -fv readyci-job-3",
		"--name readyci-job-3 --hostname readyci-job-3",
		// The deadline kills the docker client, not the command inside the container. Only the
		// supervisor's own report of a signal counts: a command may exit 124 itself.
		// Each step with a deadline asks once, while the supervisor's report is still there.
		jobContainerAfterStep + "command -p cat \"$__readyci_timeout_log\" >&2\n",
		// What Ready CI tells a job about its services reaches the container.
		"CI|READYCI_*|CHECK_TOUCHED_FILES_FROM|DATABASE_URL|PGHOST|PGPORT|PGUSER|PGPASSWORD|PGDATABASE)",
	} {
		if !strings.Contains(command, expected) {
			t.Fatalf("command omits %q:\n%s", expected, command)
		}
	}
	if strings.Contains(command, "--network none") {
		t.Fatalf("a check with services was cut off from them:\n%s", command)
	}
}

func TestJobContainerRejectsWhatItCannotHonour(t *testing.T) {
	base := "version: 1\nimage: ubuntu-24.04-ci-docker\nchecks:\n  test:\n    command: bundle exec rake test\n    container: "
	for _, test := range []struct {
		name, yaml string
		secrets    bool
		want       string
	}{
		{name: "tag only", yaml: base + "ruby:3.4-bookworm\n    docker: true\n", want: "pinned by digest"},
		{name: "short digest", yaml: base + "ruby@sha256:80259ba8\n    docker: true\n", want: "pinned by digest"},
		{name: "other algorithm", yaml: base + "ruby@sha512:" + strings.Repeat("a", 128) + "\n    docker: true\n", want: "pinned by digest"},
		{name: "option injection", yaml: base + "\"--privileged@sha256:" + strings.Repeat("a", 64) + "\"\n    docker: true\n", want: "pinned by digest"},
		{name: "shell text", yaml: base + "\"ruby;id@sha256:" + strings.Repeat("a", 64) + "\"\n    docker: true\n", want: "pinned by digest"},
		{name: "without docker", yaml: base + jobContainerTestImage + "\n", want: "container requires docker: true"},
		{name: "ephemeral cache", yaml: base + jobContainerTestImage + "\n    docker: true\n    cache: {mode: ephemeral}\n", want: "docker runs require persistent cache"},
		{name: "inherited ephemeral cache", yaml: "cache: {mode: ephemeral}\n" + base + jobContainerTestImage + "\n    docker: true\n", want: "docker runs require persistent cache"},
		{name: "runtime requirements", yaml: base + jobContainerTestImage + "\n    docker: true\n    runtime_requirements:\n      node: \"24\"\n", want: "cannot be combined with runtime_requirements"},
		{name: "browser helper", yaml: base + jobContainerTestImage + "\n    docker: true\n    browser: chromium\n", want: "cannot be combined with browser"},
		{name: "project secrets", yaml: base + jobContainerTestImage + "\n    docker: true\n", secrets: true, want: "project secrets are not passed into a job container"},
		{name: "unmounted cache", yaml: base + jobContainerTestImage + "\n    docker: true\n    cache:\n      paths: [/var/tmp/bundle]\n", want: "outside the workspace, job home and /tmp mounts"},
	} {
		t.Run(test.name, func(t *testing.T) {
			command, err := jobContainerCommandFor(t, test.yaml, "test", test.secrets)
			if err == nil || !strings.Contains(err.Error(), test.want) {
				t.Fatalf("error = %v, want %q; command:\n%s", err, test.want, command)
			}
		})
	}
	// A check without the field never mentions a container.
	plain, err := jobContainerCommandFor(t, "version: 1\nchecks:\n  test:\n    command: go test ./...\n", "test", false)
	if err != nil || strings.Contains(plain, "docker") || strings.Contains(plain, "readyci_job") {
		t.Fatalf("plain command = %q, %v", plain, err)
	}
}

func TestJobContainerExportsSurviveNonPOSIXBash(t *testing.T) {
	script := jobContainerLibrary + `
set +o posix
unset AWKPATH AWKLIBPATH
export READYCI_FIXTURE="first
.
+last
"
export PATH=/fixture
__readyci_job_write_exports >"$1" || exit 1
unset READYCI_FIXTURE PATH
load() { __readyci_job_exports <"$1"; }
load "$1" && [[ ! -v AWKPATH && ! -v AWKLIBPATH && $PATH == /fixture && $READYCI_FIXTURE == $'first\n.\n+last\n' ]]`
	if out, err := exec.Command("/bin/bash", "-c", script, "test", filepath.Join(t.TempDir(), "exports")).CombinedOutput(); err != nil {
		t.Fatalf("restore Bash exports after the loader returns: %v: %s", err, out)
	}
}

func TestJobContainerRestoresExportOfShellManagedVariables(t *testing.T) {
	script := jobContainerLibrary + `
set -o noclobber
export SHELLOPTS BASHOPTS
__readyci_job_write_exports >"$1" || exit 1
set +o noclobber
export -n SHELLOPTS BASHOPTS
__readyci_job_exports <"$1" || exit 1
[[ :$SHELLOPTS: != *:noclobber:* ]] && /bin/sh -c 'test -n "$SHELLOPTS" && test -n "$BASHOPTS"'`
	if out, err := exec.Command("/bin/bash", "--posix", "-c", script, "test", filepath.Join(t.TempDir(), "exports")).CombinedOutput(); err != nil {
		t.Fatalf("restore shell-managed exports: %v: %s", err, out)
	}
}

func TestJobContainerStateRecordingPreservesAnAuthoredFailure(t *testing.T) {
	for _, status := range []int{0, 1, 23} {
		script := jobContainerLibrary + "\n__readyci_job_record() { return 1; }\n__readyci_job_leave \"$1\" session"
		output, err := exec.Command("/bin/sh", "-c", script, "test", strconv.Itoa(status)).CombinedOutput()
		expected := status
		if expected == 0 {
			expected = 70
		}
		exit, ok := err.(*exec.ExitError)
		if !ok || exit.ExitCode() != expected || !strings.Contains(string(output), "state this command left could not be recorded") {
			t.Fatalf("command status %d: wanted %d and a recording diagnostic, got %v, %s", status, expected, err, output)
		}
	}
}

func TestJobContainerPhaseMarkerFailurePreservesAnAuthoredFailure(t *testing.T) {
	for _, marker := range []string{"completed", "returned"} {
		for _, shell := range []string{"/bin/bash", "/bin/sh"} {
			for _, status := range []int{0, 23} {
				root := t.TempDir()
				if err := os.Mkdir(filepath.Join(root, marker), 0700); err != nil {
					t.Fatal(err)
				}
				container := &jobContainerOptions{}
				container.command("(exit "+strconv.Itoa(status)+")", jobContainerSession, nil, false)
				entry := strings.TrimPrefix(container.entries[0], ". \"/run/readyci-input/lib\" || exit 70\n")
				run := exec.Command(shell, "-c", jobContainerLibrary+"\n__readyci_job_load() { :; }\n__readyci_job_state=$PWD\n"+entry)
				run.Dir = root
				output, err := run.CombinedOutput()
				want := status
				if want == 0 {
					want = 70
				}
				if run.ProcessState == nil || run.ProcessState.ExitCode() != want || !strings.Contains(string(output), marker+" phase marker") {
					t.Fatalf("%s %s marker, authored status %d: wanted %d, got %v\n%s", shell, marker, status, want, err, output)
				}
			}
		}
	}
}

func TestJobContainerFailedRestartDiscardsThePreviousExecTarget(t *testing.T) {
	setup := jobContainerSetupScript(jobContainerOptions{Image: jobContainerTestImage}, "")
	definitions, _, _ := strings.Cut(setup, "__readyci_job_container_setup() {")
	// Both removal and replacement fail. Docker would still accept the old
	// container ID or name, so either would run cleanup alongside the timed-out job.
	script := definitions + `
__readyci_job_state=$1
echo previous-id >"$1/container"
docker() {
  case "$1" in
    exec) case " $* " in *" readyci-job "*|*" previous-id "*) echo stale-exec; return 0;; esac ;;
  esac
  return 1
}
__readyci_job_container_start && exit 2
` + jobContainerExec + "0"
	out, err := exec.Command("/bin/bash", "-c", script, "test", t.TempDir()).CombinedOutput()
	if exit, ok := err.(*exec.ExitError); !ok || exit.ExitCode() != 1 || strings.Contains(string(out), "stale-exec") {
		t.Fatalf("cleanup could use the failed container: %v\n%s", err, out)
	}
}

// Dependencies installed inside one image are not valid inside another, so the
// image that prepares a cache is part of the identity its consumers share.
func TestJobContainerImageIsPartOfTheSharedCacheIdentity(t *testing.T) {
	other := "ruby:3.5-bookworm@sha256:" + strings.Repeat("b", 64)
	config := func(image string) string {
		return `version: 1
image: ubuntu-24.04-ci-docker
network:
  mode: none
  warm_mode: allowlist
  warm_allowlist: [registry-1.docker.io]
cache:
  key_files: [Gemfile.lock]
  paths: [vendor/bundle]
checks:
  dependencies:
    docker: true
    container: ` + image + `
    command: bundle install
  test:
    docker: true
    container: ` + image + `
    command: bundle exec rake test
`
	}
	for _, test := range []struct {
		name, consumer     string
		noPaths, wantError bool
	}{
		{"different images", other, false, true},
		{"native consumer", "", false, false},
		{"same digest in another repository", strings.Replace(jobContainerTestImage, "ruby:", "mirror/ruby:", 1), false, true},
		{"canonical reference", "docker.io/library/" + jobContainerTestImage, false, false},
		{"different images without shared paths", other, true, false},
	} {
		t.Run(test.name, func(t *testing.T) {
			cfg, err := config2(config(jobContainerTestImage))
			if err != nil {
				t.Fatal(err)
			}
			check := cfg.Checks["test"]
			check.Container = test.consumer
			cfg.Checks["test"] = check
			if test.noPaths {
				cfg.Cache.Paths = nil
			}
			_, err = ResolveCheck("test", cfg, ResolveOptions{})
			if (err != nil) != test.wantError || err != nil && !strings.Contains(err.Error(), "same job image repository and digest") {
				t.Fatalf("ResolveCheck: %v", err)
			}
		})
	}
	t.Run("native consumer SDK", func(t *testing.T) {
		cfg, err := config2(config(jobContainerTestImage))
		if err != nil {
			t.Fatal(err)
		}
		check := cfg.Checks["test"]
		check.Container = ""
		check.RuntimeRequirements = map[string]string{"node": "24"}
		cfg.Checks["test"] = check
		consumer, err := ResolveCheck("test", cfg, ResolveOptions{})
		if err != nil {
			t.Fatal(err)
		}
		warm, err := DependencyWarmPlansForChecks(cfg, []CheckPlan{consumer}, ResolveOptions{})
		if err != nil || len(warm) != 1 {
			t.Fatalf("warm plans: %+v, %v", warm, err)
		}
		if len(warm[0].Run.RuntimeRequirements) != 0 || warm[0].Run.CacheRuntimeRequirements["node"] != "24" {
			t.Fatalf("container requested native runtimes or lost its cache identity: %+v", warm[0].Run)
		}
		nodes, _, err := NodesForPlans(warm, []CheckPlan{consumer}, BundleIdentity{}, ClientIdentity{})
		if err != nil || len(nodes) != 2 || nodes[1].Run.RuntimeRequirements["node"] != "24" {
			t.Fatalf("native consumer nodes: %+v, %v", nodes, err)
		}
	})
	namespace := regexp.MustCompile(`image-[0-9a-f]{24}-`)
	identities := map[string]string{}
	for _, image := range []string{jobContainerTestImage, other} {
		consumer, err := jobContainerCommandFor(t, config(image), "test", false)
		if err != nil {
			t.Fatal(err)
		}
		cfg, err := config2(config(image))
		if err != nil {
			t.Fatal(err)
		}
		plan, err := ResolveCheck("test", cfg, ResolveOptions{})
		if err != nil {
			t.Fatal(err)
		}
		warm, err := DependencyWarmPlansForChecks(cfg, []CheckPlan{plan}, ResolveOptions{})
		if err != nil || len(warm) != 1 {
			t.Fatalf("warm plans = %+v, %v", warm, err)
		}
		preparation, err := CommandForRunSpec(warm[0].Run)
		if err != nil {
			t.Fatal(err)
		}
		// The check that fills the cache and the check that reads it agree on where it is.
		found := namespace.FindString(consumer)
		if found == "" || namespace.FindString(preparation) != found {
			t.Fatalf("cache identity: consumer %q, preparation %q", found, namespace.FindString(preparation))
		}
		identities[image] = found
	}
	if identities[jobContainerTestImage] == identities[other] {
		t.Fatalf("two images share one dependency cache: %v", identities)
	}
	// A check that runs natively keeps the identity it had.
	native, err := jobContainerCommandFor(t, strings.ReplaceAll(strings.ReplaceAll(config(other), "    container: "+other+"\n", ""), "    docker: true\n", ""), "test", false)
	if err != nil || namespace.MatchString(native) {
		t.Fatalf("native cache identity changed: %v\n%s", err, native)
	}
}

func config2(yaml string) (config.ProjectConfig, error) {
	return config.ParseProjectConfig([]byte(yaml), "jobcontainer")
}

// A process a command leaves running keeps running, but its later output has
// nowhere to go once the command's exec has ended. The log says so at the
// command that started it, and only there.
func TestJobContainerSaysWhenACommandLeavesAProcessHoldingItsOutput(t *testing.T) {
	root, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	home := filepath.Join(root, "home")
	if err := os.MkdirAll(home, 0755); err != nil {
		t.Fatal(err)
	}
	// A background shell can hold the descriptor before it execs sleep.
	const note = "a process this command started is still running ("
	for _, image := range localJobContainerImages(t) {
		for name, test := range map[string]struct {
			check string
			notes int
		}{
			"an entry that leaves one": {`    prepare:
      - sleep 30 & echo "started dir=one"
      - echo "second dir=two"
    command: echo "command dir=three"
`, 1},
			"a step that leaves one": {`    steps:
      - name: server
        command: sleep 30 & echo "started dir=one"
      - name: after
        command: echo "after dir=two"
`, 1},
			"an explicitly exiting step with a trap": {`    steps:
      - name: server
        command: |
          trap 'echo "started dir=one"' EXIT
          sleep 30 & exit 0
      - name: after
        command: echo "after dir=two"
`, 1},
			// Output that already goes somewhere else is not lost, so there is nothing to say.
			"output sent to a file": {`    prepare:
      - sleep 30 >/dev/null 2>&1 & echo "started dir=one"
    command: echo "command dir=two"
`, 0},
			"a process that has finished": {`    prepare:
      - sleep 0 & wait; echo "started dir=one"
    command: sh -c 'echo "command dir=two"'; (echo "sub dir=three")
`, 0},
			"bookkeeping ignores the job PATH": {`    prepare:
      - |
        printf '%s\n' '#!/bin/sh' 'touch readlink-was-used' > readlink
        chmod +x readlink
        export PATH="$PWD:$PATH"
        echo "started dir=one"
    command: test ! -f readlink-was-used && echo "command dir=two"
`, 0},
		} {
			t.Run(strings.SplitN(image, "@", 2)[0]+"/"+name, func(t *testing.T) {
				workspace := filepath.Join(root, strconv.FormatInt(time.Now().UnixNano(), 36), "workspace")
				if err := os.MkdirAll(workspace, 0755); err != nil {
					t.Fatal(err)
				}
				output, status := runCompiledJobContainerCheck(t, "version: 1\nimage: ubuntu-24.04-ci-docker\nchecks:\n  test:\n    docker: true\n    container: "+image+"\n"+test.check, "test", workspace, home)
				if status != 0 || strings.Count(output, note) != test.notes || strings.Count(output, " dir=") < 2 {
					t.Fatalf("status %d, %d notes, want %d:\n%s", status, strings.Count(output, note), test.notes, output)
				}
				// The note comes with the command that left the process, before the next one runs.
				if test.notes == 1 && strings.Index(output, note) > strings.Index(output, " dir=two") {
					t.Fatalf("the note is not printed with the command it is about:\n%s", output)
				}
			})
		}
	}
}

// What is carried between entries is what a child process inherits. The one
// documented difference from a native check is state that lives only in the
// shell itself; this pins it, so closing the gap means changing the docs too.
func TestJobContainerDoesNotCarryStateThatOnlyAShellHolds(t *testing.T) {
	image := localJobContainerImage(t)
	root, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	home := filepath.Join(root, "home")
	if err := os.MkdirAll(home, 0755); err != nil {
		t.Fatal(err)
	}
	check := `    prepare:
      - LOCAL=kept
    command: echo "local=${LOCAL:-unset}"
`
	for variant, want := range map[string]string{"": "local=kept", "    docker: true\n    container: " + image + "\n": "local=unset"} {
		workspace := filepath.Join(root, strconv.Itoa(len(variant)), "workspace")
		if err := os.MkdirAll(workspace, 0755); err != nil {
			t.Fatal(err)
		}
		output, status := runCompiledJobContainerCheck(t, "version: 1\nimage: ubuntu-24.04-ci-docker\nchecks:\n  test:\n"+variant+check, "test", workspace, home)
		if status != 0 || !strings.Contains(output, want) {
			t.Fatalf("status %d, want %q:\n%s", status, want, output)
		}
	}
}

// localJobContainerImage returns a digest-pinned reference to an image this
// machine's Docker already has, with a shell, or skips. Nothing is pulled.
func localJobContainerImage(t *testing.T) string {
	t.Helper()
	return localJobContainerImages(t)[0]
}

// localJobContainerImages returns every candidate this machine has. Their
// /bin/sh differ (BusyBox ash in the Alpine images, dash in the Debian ones),
// and what a shell prints for its exported variables is the shell's own.
func localJobContainerImages(t *testing.T) []string {
	t.Helper()
	if _, err := exec.LookPath("docker"); err != nil {
		skipJobContainerTests(t, "docker unavailable")
	}
	endpoint, err := exec.Command("docker", "context", "inspect", "--format", `{{(index .Endpoints "docker").Host}}`).Output()
	if err != nil || !strings.HasPrefix(strings.TrimSpace(string(endpoint)), "unix:///") {
		skipJobContainerTests(t, "job container tests require a local Unix Docker endpoint")
	}
	// The compiled job gets a private HOME. Pin the caller's resolved socket
	// for fixture discovery, execution and cleanup before changing HOME.
	t.Setenv("DOCKER_CONTEXT", "")
	t.Setenv("DOCKER_HOST", strings.TrimSpace(string(endpoint)))
	var images []string
	for _, candidate := range []string{"redis:7-alpine", "postgres:16", "valkey/valkey:8.1", "alpine:3.22"} {
		output, err := exec.Command("docker", "image", "inspect", "--format", "{{range .RepoDigests}}{{println .}}{{end}}", candidate).Output()
		if err != nil {
			continue
		}
		for _, reference := range strings.Fields(string(output)) {
			if strings.Contains(reference, "@sha256:") {
				images = append(images, reference)
				break
			}
		}
	}
	if len(images) == 0 {
		skipJobContainerTests(t, "no local image with a registry digest")
	}
	// Rootless daemons, user namespace remapping and VM-backed Unix sockets
	// can expose a different filesystem or PID namespace from the test host.
	// Qualify the exact host bind and procfs access the runner requires.
	root := t.TempDir()
	probe, err := exec.Command("docker", "run", "--detach", "--network", "none", "--pull=never",
		"--user", fmt.Sprintf("%d:%d", os.Getuid(), os.Getgid()), "--mount", "type=bind,src="+root+",dst=/readyci-probe",
		"--entrypoint", "/bin/sh", images[0], "-c", "test -w /readyci-probe && exec sleep 30").Output()
	if err != nil {
		skipJobContainerTests(t, "Docker cannot start a job with the test host's user and bind mount: %v", err)
	}
	id := strings.TrimSpace(string(probe))
	defer func() { _ = exec.Command("docker", "rm", "-fv", id).Run() }()
	pidText, err := exec.Command("docker", "inspect", "--format", "{{.State.Pid}}", id).Output()
	pid, parseErr := strconv.Atoi(strings.TrimSpace(string(pidText)))
	if err != nil || parseErr != nil || pid <= 0 {
		skipJobContainerTests(t, "Docker cannot run with a writable bind mount for the test host's user")
	}
	proc := filepath.Join("/proc", strconv.Itoa(pid))
	own, err := os.Stat(root)
	if err != nil {
		t.Fatal(err)
	}
	mounted, err := os.Stat(filepath.Join(proc, "root/readyci-probe"))
	if err != nil || !os.SameFile(own, mounted) {
		skipJobContainerTests(t, "the Docker daemon does not expose the test host's bind root and PID namespace")
	}
	if _, err := os.ReadFile(filepath.Join(proc, "mountinfo")); err != nil {
		skipJobContainerTests(t, "the test host cannot inspect the Docker mount namespace: %v", err)
	}
	return images
}

// skipJobContainerTests skips on a machine that cannot run a job container.
// A check that exists to run these tests sets READYCI_REQUIRE_JOB_CONTAINER_TESTS,
// so that losing Docker there fails instead of passing with half the suite.
func skipJobContainerTests(t *testing.T, format string, args ...any) {
	t.Helper()
	if os.Getenv("READYCI_REQUIRE_JOB_CONTAINER_TESTS") == "1" {
		t.Fatalf("job container tests are required here: "+format, args...)
	}
	t.Skipf(format, args...)
}

// runCompiledJobContainerCheck runs the compiled command the way a runner
// does: one bash, in the workspace, with the job's environment.
func runCompiledJobContainerCheck(t *testing.T, yaml, check, workspace, home string, runnerPrelude ...string) (string, int) {
	t.Helper()
	command, err := jobContainerCommandFor(t, yaml, check, false)
	if err != nil {
		t.Fatal(err)
	}
	// On a runner the Docker daemon and /tmp are the run's own, so the script
	// uses a fixed container name and removes any container that has it. Here
	// they are the developer's: the same script runs under a name of this
	// test's own, and only what carries that name is removed afterwards.
	name := fmt.Sprintf("%s-test-%d-%d", jobContainerName, os.Getpid(), time.Now().UnixNano())
	command = strings.ReplaceAll(command, jobContainerName, name)
	if strings.Contains(command, "__preflight_setup_cache_paths()") {
		cache := filepath.Join(filepath.Dir(workspace), "cache")
		if err := os.MkdirAll(cache, 0700); err != nil {
			t.Fatal(err)
		}
		command = strings.ReplaceAll(command, "/cache", cache)
		runnerPrelude = append(runnerPrelude, "export READYCI_CACHE_LANE_ID=fixture")
	}
	t.Cleanup(func() {
		_ = exec.Command("docker", "rm", "-fv", name).Run()
		left, _ := filepath.Glob("/var/tmp/" + name + ".*")
		for _, path := range left {
			_ = os.RemoveAll(path)
		}
	})
	// A runner's job does not have Docker's default file mode mask, or this machine's. A mask that is
	// neither shows whether a command in the container gets the job's.
	// The worker stages the outer command, which may exceed the size of one argument.
	script := filepath.Join(t.TempDir(), "job")
	if err := os.WriteFile(script, []byte("umask 0007\n"+strings.Join(runnerPrelude, "\n")+"\n"+command), 0600); err != nil {
		t.Fatal(err)
	}
	run := exec.Command("/bin/bash", script)
	run.Stdin = strings.NewReader("job input\n")
	run.Dir = workspace
	run.Env = []string{"PATH=" + os.Getenv("PATH"), "HOME=" + home, "CI=true", "READYCI_RUN_ID=run_fixture",
		"DATABASE_URL=postgres://fixture", "GOCACHE=/cache/go/build", "READYCI_CACHE_DIR=/cache", "UNDECLARED=runner-only", "DOCKER_HOST=" + os.Getenv("DOCKER_HOST")}
	output, err := run.CombinedOutput()
	status := 0
	if exit, ok := err.(*exec.ExitError); ok {
		status = exit.ExitCode()
	} else if err != nil {
		t.Fatalf("compiled command could not run: %v\n%s", err, output)
	}
	return string(output), status
}

func TestJobContainerFinalTimeoutSkipsReplacement(t *testing.T) {
	image := localJobContainerImage(t)
	for _, spec := range []struct {
		name, steps string
	}{
		{"ordinary", "      - name: test\n"},
		{"last cleanup", "      - name: test\n        command: true\n      - name: cleanup\n        always: true\n"},
	} {
		t.Run(spec.name, func(t *testing.T) {
			config := "version: 1\nimage: ubuntu-24.04-ci-docker\nnetwork: {mode: none}\nchecks:\n  test:\n    docker: true\n    container: " + image +
				"\n    steps:\n" + spec.steps + "        timeout: 1s\n        command: sleep 30\n"
			countStarts := `docker() { if [[ $1 == run && $2 == --detach ]]; then echo job-started >&2; fi; command docker "$@"; }`
			output, status := runCompiledJobContainerCheck(t, config, "test", t.TempDir(), t.TempDir(), countStarts)
			if status != 124 || strings.Count(output, "job-started") != 1 {
				t.Fatalf("final timeout should tear down the only container, exit %d:\n%s", status, output)
			}
		})
	}
}

func TestJobContainerBootstrapsWithAnApplicationOnlyPath(t *testing.T) {
	image := localJobContainerImage(t)
	config := `version: 1
image: ubuntu-24.04-ci-docker
network: {mode: none}
checks:
  test:
    docker: true
    container: ` + image + `
    prepare: test "$PATH" = /opt/application/bin && export PREPARED=yes
    command: test "$PREPARED" = yes && test "$PATH" = /opt/application/bin && echo suite-ran
`
	imagePath := `docker() {
  if [[ $1 == run && $2 == --detach ]]; then
    shift 2
    command docker run --detach --env PATH=/opt/application/bin "$@"
  else
    command docker "$@"
  fi
}`
	output, status := runCompiledJobContainerCheck(t, config, "test", t.TempDir(), t.TempDir(), imagePath)
	if status != 0 || !strings.Contains(output, "suite-ran") {
		t.Fatalf("check with a restricted image PATH exited %d:\n%s", status, output)
	}
}

// The compiled command is executed against a real Docker daemon: this is the
// behaviour a runner gets, not a description of it.
func TestJobContainerCommandRunsInARealContainer(t *testing.T) {
	image := localJobContainerImage(t)
	// Docker creates a missing bind source as root, so both exist first, and
	// both are resolved: the runner's paths are real paths too.
	root, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	workspace, home := filepath.Join(root, "workspace"), filepath.Join(root, "home")
	for _, directory := range []string{filepath.Join(workspace, "sub"), home} {
		if err := os.MkdirAll(directory, 0755); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.WriteFile(filepath.Join(workspace, "marker.txt"), []byte("from the runner\n"), 0644); err != nil {
		t.Fatal(err)
	}
	header := "version: 1\nimage: ubuntu-24.04-ci-docker\nchecks:\n"

	// One container serves every entry and keeps its private scratch between them.
	output, status := runCompiledJobContainerCheck(t, header+`  test:
    docker: true
    container: `+image+`
    prepare:
      - echo prepared >/var/tmp/readyci-prepared
    command: >-
      if [ -d /proc/sys/net/ipv6/conf ]; then
      grep -q '^fd007263000000000000000000000001 .* lo$' /proc/net/if_inet6 &&
      grep -q '127.0.0.2' /proc/net/fib_trie || exit 1;
      fi;
      for path in /var/tmp/readyci-job.*; do test ! -e "$path" || exit 1; done;
      cat /var/tmp/readyci-prepared marker.txt && echo "uid=$(id -u) home=$HOME pwd=$PWD" &&
      echo "declared=$VARIANT run=$READYCI_RUN_ID db=$DATABASE_URL ci=$CI gocache=${GOCACHE:-unset} cache=${READYCI_CACHE_DIR:-unset} undeclared=${UNDECLARED:-unset}" &&
      echo written >sub/out.txt && echo home-file >"$HOME/from-container"
`, "test", workspace, home, "unset CI")
	if status != 0 {
		t.Fatalf("status %d:\n%s", status, output)
	}
	uid := strings.TrimSpace(mustOutput(t, "id", "-u"))
	for _, expected := range []string{
		"prepared\nfrom the runner\n",
		"uid=" + uid + " home=" + home + " pwd=" + workspace,
		// Declared and run variables arrive; the runner's own tool settings do not.
		"declared=two words run=run_fixture db=postgres://fixture ci=true gocache=unset cache=unset undeclared=unset",
	} {
		if !strings.Contains(output, expected) {
			t.Fatalf("output omits %q:\n%s", expected, output)
		}
	}
	// What the container writes in the workspace and the home is the job user's on the runner.
	for _, path := range []string{filepath.Join(workspace, "sub", "out.txt"), filepath.Join(home, "from-container")} {
		if info, err := os.Stat(path); err != nil || info.Mode().Perm()&0400 == 0 {
			t.Fatalf("%s: %v", path, err)
		}
	}
	if owner := strings.TrimSpace(mustOutput(t, "stat", "-c", "%u", filepath.Join(workspace, "sub", "out.txt"))); owner != uid {
		t.Fatalf("workspace file is owned by uid %s, not the job user %s", owner, uid)
	}

	// Native and container steps start a fresh shell. A configured IFS is an
	// environment entry at shell startup. An assignment in the command body
	// controls field splitting in that shell.
	for _, fields := range []string{"", "    docker: true\n    container: " + image + "\n"} {
		output, status = runCompiledJobContainerCheck(t, header+"  test:\n"+fields+`    prepare: 'export IFS=:'
    steps:
      - name: inherited
        command: 'value=a:b; set -- $value; echo step-count="$#"'
      - name: declared
        env: {IFS: '-'}
        command: 'value=a-b; set -- $value; echo declared-count="$#"; IFS=-; set -- $value; echo body-count="$#"'
    post: 'value=a:b; set -- $value; echo post-count="$#"'
`, "test", workspace, home)
		if status != 0 || !strings.Contains(output, "step-count=1") || !strings.Contains(output, "declared-count=1") ||
			!strings.Contains(output, "body-count=2") || !strings.Contains(output, "post-count=2") {
			t.Fatalf("fresh and inline shell state with fields %q: status %d, output %s", fields, status, output)
		}
	}

	// A failing command keeps its status, and the phases around it still run.
	output, status = runCompiledJobContainerCheck(t, header+`  test:
    docker: true
    container: `+image+`
    command: echo failing; exit 3
    always: echo always-ran-in-$(id -u)
`, "test", workspace, home)
	if status != 3 || !strings.Contains(output, "failing") || !strings.Contains(output, "always-ran-in-"+uid) {
		t.Fatalf("status %d:\n%s", status, output)
	}

	// A step that hits its deadline is killed with its container. The always
	// step then runs in a new one, where the first step's file no longer is.
	output, status = runCompiledJobContainerCheck(t, header+`  test:
    docker: true
    container: `+image+`
    cache: {paths: [vendor/bundle]}
    steps:
      - name: stuck
        timeout: 2s
        env:
          STEP_ONLY: from-step
        command: echo "step=$STEP_ONLY" && touch vendor/bundle/partial && echo left >/var/tmp/readyci-left && sleep 300
      - name: after
        always: true
        command: if [ -e /var/tmp/readyci-left ]; then echo container-kept; else echo container-replaced; fi; echo "leak=${STEP_ONLY:-none}"; test "$HOSTNAME" = "$(hostname)" && echo hostname-agrees
`, "test", workspace, home)
	if status != 124 || !strings.Contains(output, "step=from-step") || !strings.Contains(output, "container-replaced") || !strings.Contains(output, "leak=none") || !strings.Contains(output, "hostname-agrees") {
		t.Fatalf("status %d:\n%s", status, output)
	}

	// A step that exits 124 by itself did not hit its deadline: its container, and what it left there for
	// a diagnostic step, stay.
	output, status = runCompiledJobContainerCheck(t, header+`  test:
    docker: true
    container: `+image+`
    cache: {paths: [vendor/bundle]}
    steps:
      - name: own-status
        timeout: 30s
        command: test ! -e vendor/bundle/partial && echo prepared >vendor/bundle/package && echo left >/var/tmp/readyci-left && exit 124
      - name: diagnose
        always: true
        command: if [ -e /var/tmp/readyci-left ]; then echo container-kept; else echo container-replaced; fi
`, "test", workspace, home)
	if status != 124 || !strings.Contains(output, "container-kept") {
		t.Fatalf("status %d:\n%s", status, output)
	}
	output, status = runCompiledJobContainerCheck(t, header+`  test:
    docker: true
    container: `+image+`
    cache: {paths: [vendor/bundle]}
    command: cat vendor/bundle/package
`, "test", workspace, home)
	if status != 0 || !strings.Contains(output, "prepared") {
		t.Fatalf("authored exit 124 lost the prepared cache, status %d:\n%s", status, output)
	}

	// The local harness gives readyci-job a unique per-test prefix. Clear only
	// that job's temp files on the shared machine, then run its staged phases.
	output, status = runCompiledJobContainerCheck(t, header+`  test:
    docker: true
    container: `+image+`
    command: touch /tmp/readyci-job.scratch && rm -rf -- /tmp/readyci-job.*
    post: echo temp-post-ran
    always: echo temp-always-ran
`, "test", workspace, home)
	if status != 0 || !strings.Contains(output, "temp-post-ran") || !strings.Contains(output, "temp-always-ran") {
		t.Fatalf("temp cleanup broke staged phases: status %d:\n%s", status, output)
	}

	// An image the cache does not hold fails as setup, before any command, and is never pulled.
	missing := "readyci.invalid/never-pulled@sha256:" + strings.Repeat("0", 64)
	output, status = runCompiledJobContainerCheck(t, header+`  test:
    docker: true
    container: `+missing+`
    command: echo must-not-run
`, "test", workspace, home, `docker() { if [ "$1" = info ]; then echo /cache/docker; else command docker "$@"; fi; }`)
	if status != 76 || !strings.Contains(output, "readyci job container: image unavailable: "+missing) || strings.Contains(output, "must-not-run") {
		t.Fatalf("status %d:\n%s", status, output)
	}
}

// docker run returns once a container is started. On a busy runner its first
// process can still be the container runtime's own, and the job's user cannot
// look into that process's root. The mount check used to fail there without a
// word, about once in 60 starts on a production runner (run_77228622e934da9a).
// A container with almost no CPU makes the delay common.
func TestJobContainerMountCheckWaitsForASlowContainerToStart(t *testing.T) {
	image := localJobContainerImage(t)
	root := t.TempDir()
	for _, name := range []string{"workspace", "home", "input", "state", "vartmp"} {
		if err := os.Mkdir(filepath.Join(root, name), 0700); err != nil {
			t.Fatal(err)
		}
	}
	workspace, home := filepath.Join(root, "workspace"), filepath.Join(root, "home")
	code := jobContainerMountCheck + "\nHOME=$2/home\n__readyci_job_workspace=$2/workspace\n__readyci_job_state=$2\n__readyci_job_check_mounts \"$1\""
	for attempt := 1; attempt <= 10; attempt++ {
		id := strings.TrimSpace(mustOutput(t, "docker", "run", "--detach", "--cpus", "0.01", "--pull=never", "--user", fmt.Sprintf("%d:%d", os.Getuid(), os.Getgid()),
			"--volume", workspace+":"+workspace, "--volume", home+":"+home, "--volume", "/tmp:/tmp",
			"--volume", root+"/vartmp:/var/tmp", "--volume", root+"/input:/run/readyci-input:ro", "--volume", root+"/state:/run/readyci-control",
			"--entrypoint", "/bin/sh", image, "-c", "sleep 60"))
		output, err := exec.Command("/bin/bash", "-c", code, "test", id, root).CombinedOutput()
		_ = exec.Command("docker", "rm", "-fv", id).Run()
		if err != nil {
			t.Fatalf("start %d: the mount check rejected a container that was still starting: %v %s", attempt, err, output)
		}
	}
}

func TestJobContainerRejectsAnonymousVolumesUnderRunnerMounts(t *testing.T) {
	image := localJobContainerImage(t)
	root := t.TempDir()
	for _, name := range []string{"workspace", "home", "input", "input/bin", "state", "vartmp"} {
		if err := os.Mkdir(filepath.Join(root, name), 0700); err != nil {
			t.Fatal(err)
		}
	}
	workspace, home := filepath.Join(root, "workspace"), filepath.Join(root, "home")
	for _, path := range []string{workspace + "/test fixtures", home + "/.cache", "/tmp/output", "/var/tmp/build", "/run/readyci-control/lib", "/run/readyci-input/bin", "/workspace-other"} {
		t.Run(path, func(t *testing.T) {
			id := strings.TrimSpace(mustOutput(t, "docker", "run", "--detach", "--pull=never", "--user", fmt.Sprintf("%d:%d", os.Getuid(), os.Getgid()),
				"--volume", workspace+":"+workspace, "--volume", home+":"+home, "--volume", "/tmp:/tmp",
				"--volume", root+"/vartmp:/var/tmp", "--volume", root+"/input:/run/readyci-input:ro", "--volume", root+"/state:/run/readyci-control",
				"--volume", path, "--entrypoint", "/bin/sh", image, "-c", "sleep 60"))
			t.Cleanup(func() { _ = exec.Command("docker", "rm", "-fv", id).Run() })
			code := jobContainerMountCheck + "\nHOME=$2/home\n__readyci_job_workspace=$2/workspace\n__readyci_job_state=$2\n__readyci_job_check_mounts \"$1\""
			output, err := exec.Command("/bin/bash", "-c", code, "test", id, root).CombinedOutput()
			if path == "/workspace-other" {
				if err != nil {
					t.Fatalf("unrelated volume was rejected: %v %s", err, output)
				}
			} else if err == nil || !strings.Contains(string(output), "image volume shadows a runner mount at "+strings.ReplaceAll(path, " ", `\ `)) {
				t.Fatalf("shadowed mount %s: %v %s", path, err, output)
			}
		})
	}
}

func mustOutput(t *testing.T, name string, args ...string) string {
	t.Helper()
	output, err := exec.Command(name, args...).Output()
	if err != nil {
		t.Fatal(err)
	}
	return string(output)
}

// maxStepsJobContainerConfig is a check whose steps each have a deadline and
// a variable of their own: the largest wrapper a step compiles to.
func maxStepsJobContainerConfig(container string, steps int) string {
	var yaml strings.Builder
	yaml.WriteString("version: 1\nimage: ubuntu-24.04-ci-docker\nchecks:\n  test:\n" + container + "    steps:\n")
	for index := 0; index < steps; index++ {
		fmt.Fprintf(&yaml, "      - name: step-%d\n        timeout: 1m\n        env:\n          SUITE: unit\n        command: echo ok\n", index)
	}
	return yaml.String()
}

// The run command reaches the guest as one argument, which Linux limits to
// 128 KiB, so what a container adds to each command has to stay small: the
// text every command shares is written once, not repeated in each. With it
// repeated, 32 steps compiled to 116 KB where the native check is 48 KB.
func TestJobContainerAddsLittleToEachCommand(t *testing.T) {
	container := "    docker: true\n    container: " + jobContainerTestImage + "\n"
	size := func(yaml string) int {
		t.Helper()
		command, err := jobContainerCommandFor(t, yaml, "test", false)
		if err != nil {
			t.Fatal(err)
		}
		return len(command)
	}
	perStep := func(fields string) int {
		return (size(maxStepsJobContainerConfig(fields, preflightapi.MaxRunSteps)) - size(maxStepsJobContainerConfig(fields, 1))) / (preflightapi.MaxRunSteps - 1)
	}
	native, contained := perStep(""), perStep(container)
	t.Logf("a step with a deadline: %d bytes natively, %d in a container; %d steps in a container: %d bytes", native, contained,
		preflightapi.MaxRunSteps, size(maxStepsJobContainerConfig(container, preflightapi.MaxRunSteps)))
	if contained-native > 512 {
		t.Fatalf("a container adds %d bytes to each step (%d natively, %d in a container)", contained-native, native, contained)
	}
	entries := func(fields string, count int) string {
		return "version: 1\nimage: ubuntu-24.04-ci-docker\nchecks:\n  test:\n" + fields + "    prepare:\n" + strings.Repeat("      - echo ok\n", count) + "    command: echo ok\n"
	}
	perEntry := func(fields string) int {
		return (size(entries(fields, 32)) - size(entries(fields, 1))) / 31
	}
	native, contained = perEntry(""), perEntry(container)
	t.Logf("a prepare entry: %d bytes natively, %d in a container", native, contained)
	if contained-native > 512 {
		t.Fatalf("a container adds %d bytes to each prepare entry (%d natively, %d in a container)", contained-native, native, contained)
	}
}

// What a check declares for its commands is theirs. The job's own shell, which
// starts the container, is not run with it: a PATH written for the image names
// directories the runner does not have.
func TestConfiguredCheckEnvPrecedence(t *testing.T) {
	cfg, err := config.ParseProjectConfig([]byte(`version: 1
image: ubuntu-24.04-ci-docker
checks:
  test:
    env: {SHARED: "for all", VARIANT: "base", SUITE: "base"}
    docker: true
    container: `+jobContainerTestImage+`
    prepare: echo "$SHARED"
    steps:
      - name: test
        env: {SUITE: "step"}
        command: echo "$SHARED:$VARIANT:$SUITE"
`), "fixture")
	if err != nil {
		t.Fatal(err)
	}
	plan, err := ResolveCheck("test", cfg, ResolveOptions{})
	if err != nil {
		t.Fatal(err)
	}
	run, _ := applyVariantToRunSpec(plan, Variant{Env: map[string]string{"VARIANT": "matrix"}})
	if run.Env["SHARED"] != "for all" || run.Env["VARIANT"] != "matrix" || run.Steps[0].Env["SUITE"] != "step" {
		t.Fatalf("resolved environments: %v, %v", run.Env, run.Steps[0].Env)
	}
	script, err := CommandForRunSpec(run)
	if err != nil || !strings.Contains(script, "__readyci_job_stage vars ") ||
		!strings.Contains(script, "export VARIANT=matrix || exit 70") || !strings.Contains(script, "export SUITE=step || exit 70") {
		t.Fatalf("container environment was not bound into the command: %v", err)
	}
}

func TestJobContainerSetsTheChecksVariablesInsideTheContainerOnly(t *testing.T) {
	images := localJobContainerImages(t)
	root, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	home := filepath.Join(root, "home")
	workspace := filepath.Join(root, "workspace")
	for _, directory := range []string{home, workspace} {
		if err := os.MkdirAll(directory, 0755); err != nil {
			t.Fatal(err)
		}
	}
	previous := jobContainerMatrixEnv
	jobContainerMatrixEnv = map[string]string{"VARIANT": "it's two"}
	t.Cleanup(func() { jobContainerMatrixEnv = previous })
	for _, image := range images {
		t.Run(strings.SplitN(image, "@", 2)[0], func(t *testing.T) {
			output, status := runCompiledJobContainerCheck(t, `version: 1
image: ubuntu-24.04-ci-docker
checks:
  test:
    docker: true
    container: `+image+`
    env:
      PATH: /opt/toolchain/bin
      DOCKER_HOST: tcp://127.0.0.1:1
      DATABASE_URL: postgres://declared
      VARIANT: base
      SUITE: default
    prepare: echo "prepare path=$PATH suite=$SUITE"
    steps:
      - name: bounded
        timeout: 30s
        env: {SUITE: bounded}
        command: echo "step path=$PATH host=$DOCKER_HOST url=$DATABASE_URL variant=$VARIANT suite=$SUITE"
      - name: last
        always: true
        command: echo "last path=$PATH suite=$SUITE"
`, "test", workspace, home)
			for _, expected := range []string{"prepare path=/opt/toolchain/bin suite=default", "step path=/opt/toolchain/bin host=tcp://127.0.0.1:1 url=postgres://declared variant=it's two suite=bounded", "last path=/opt/toolchain/bin suite=default"} {
				if status != 0 || !strings.Contains(output, expected) {
					t.Fatalf("status %d, output omits %q:\n%s", status, expected, output)
				}
			}
		})
	}
}

func TestJobContainerTerminalEntryMayRemoveItsWorkingDirectory(t *testing.T) {
	const remove = "mkdir transient && cd transient && rmdir ../transient && echo finished"
	for _, tc := range []struct {
		name        string
		phases      commandPhases
		entry, want int
	}{
		{"command", commandPhases{Command: remove, Always: []string{"echo cleanup"}}, 0, 0},
		{"post", commandPhases{Command: "true", Post: []string{remove}}, 1, 0},
		{"always", commandPhases{Command: "true", Always: []string{remove}}, 1, 0},
		{"inherited", commandPhases{Prepare: []string{remove}, Command: "pwd"}, 0, 70},
	} {
		t.Run(tc.name, func(t *testing.T) {
			container := &jobContainerOptions{}
			tc.phases.Container = container
			if _, err := buildCommand(tc.phases, nil, nil, false); err != nil {
				t.Fatal(err)
			}
			// Run the staged entry with a Bash image shell. Supply its initial
			// directory directly so only the end-of-entry handoff is exercised.
			root := t.TempDir()
			entry := strings.TrimPrefix(container.entries[tc.entry], ". \"/run/readyci-input/lib\" || exit 70\n")
			run := exec.Command("/bin/bash", "-c", jobContainerLibrary+
				"\n__readyci_job_load() { printf '1\\n' >\"$__readyci_job_state/$1.pin\"; }\n__readyci_job_state=$PWD\n"+entry)
			run.Dir = root
			out, err := run.CombinedOutput()
			if run.ProcessState == nil || run.ProcessState.ExitCode() != tc.want || !strings.Contains(string(out), "finished") {
				t.Fatalf("entry status %v, want %d: %s", err, tc.want, out)
			}
		})
	}
}

func TestJobContainerRestoresTheSameDirectory(t *testing.T) {
	image := localJobContainerImage(t)
	for _, tc := range []struct {
		name, prepare, change string
		want                  int
	}{
		{"retargeted in prepare", " && ln -sfn b ../current", "true", 42},
		{"retargeted between steps", "", "ln -sfn b ../current", 42},
		{"replaced directory", "", "mv ../a ../original && mkdir ../a", 70},
		{"removed and recreated", "", "cd .. && rm a/failing-suite && rmdir a && mkdir a", 70},
	} {
		t.Run(tc.name, func(t *testing.T) {
			workspace := t.TempDir()
			// The same logical path now selects a passing suite. Mutate it either
			// before prepare records its directory or after it hands off to a step.
			yaml := "version: 1\nimage: ubuntu-24.04-ci-docker\nchecks:\n  test:\n    docker: true\n    container: " + image + `
    prepare: mkdir a b && touch a/failing-suite && ln -s a current && cd current` + tc.prepare + `
    steps:
      - name: switch
        command: ` + tc.change + `
      - name: test
        command: if [ -f failing-suite ]; then exit 42; fi; echo wrong-suite
`
			out, status := runCompiledJobContainerCheck(t, yaml, "test", workspace, t.TempDir())
			if status != tc.want || strings.Contains(out, "wrong-suite") {
				t.Fatalf("status %d, want %d without running the replacement suite:\n%s", status, tc.want, out)
			}
		})
	}
}

func TestJobContainerRunsLongEntries(t *testing.T) {
	image := localJobContainerImage(t)
	for _, field := range []string{"    command: |\n", "    steps:\n      - name: long\n        timeout: 30s\n        command: |\n"} {
		body := "          #" + strings.Repeat("x", 140_000) + "\n          IFS= read -r value && echo \"reached $value\" && exit 42\n"
		yaml := "version: 1\nimage: ubuntu-24.04-ci-docker\nchecks:\n  test:\n    docker: true\n    container: " + image + "\n" + field + body
		out, status := runCompiledJobContainerCheck(t, yaml, "test", t.TempDir(), t.TempDir())
		if status != 42 || !strings.Contains(out, "reached job input") {
			t.Fatalf("long container entry exited %d:\n%s", status, out)
		}
	}
}

func TestJobContainerReleasesThePreviousDirectory(t *testing.T) {
	image := localJobContainerImage(t)
	yaml := "version: 1\nimage: ubuntu-24.04-ci-docker\nchecks:\n  test:\n    docker: true\n    container: " + image + `
    prepare:
      - mkdir a b && cd a && trap '' TERM
      - cd ../b
    command: |
      for dir in /proc/[0-9]*/cwd; do
        if [ ../a -ef "$dir" ]; then sleep 1; fi
        if [ ../a -ef "$dir" ]; then echo "previous directory still held"; exit 1; fi
      done
      echo "previous directory released"
`
	out, status := runCompiledJobContainerCheck(t, yaml, "test", t.TempDir(), t.TempDir())
	if status != 0 || !strings.Contains(out, "previous directory released") {
		t.Fatalf("status %d:\n%s", status, out)
	}
}

// The same check is run natively and inside a container, and must reach its
// commands in the same directory with the same variables. A check whose
// prepare selects a package of a monorepo would otherwise test another one.
func TestJobContainerKeepsTheStateACheckHasNatively(t *testing.T) {
	images := localJobContainerImages(t)
	root, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	home := filepath.Join(root, "home")
	if err := os.MkdirAll(home, 0755); err != nil {
		t.Fatal(err)
	}
	show := `dir=$(basename "$PWD") flavor=${FLAVOR:-unset} variant=${VARIANT:-unset} ci=${CI:-unset}`
	cases := map[string]string{
		"command": `    prepare:
      - cd packages/a && export FLAVOR=vanilla
      - echo "prepare2 ` + show + `"
    command: echo "command ` + show + `" && cd .. && export FLAVOR=mint
    post: echo "post ` + show + `"
    always: echo "always ` + show + `"
`,
		// A failing entry stops its phase with its own status, and the always phase still runs.
		"failure in prepare": `    prepare:
      - cd packages/a && echo "prepare ` + show + `" && false
    command: echo "command ` + show + `"
    always: echo "always ` + show + `"
`,
		"exit status of the command": `    command: echo "command ` + show + `"; (exit 7)
    post: echo "post ` + show + `"
`,
		"steps": `    prepare:
      - cd packages/a && export FLAVOR=vanilla
    steps:
      - name: first
        env:
          FLAVOR: chocolate
        command: echo "first ` + show + `" && cd / && export LEAK=yes
      - name: second
        command: echo "second ` + show + ` leak=${LEAK:-none}"
      - name: last
        always: true
        command: echo "last ` + show + `"
    post: echo "post ` + show + `"
`,
		// Exiting prepare skips the command and must fail even when the shell exits zero.
		"exit in prepare": `    prepare:
      - cd packages/a && echo "prepare ` + show + `"
      - export FLAVOR=vanilla; if true; then exit 0; fi; echo "unreachable ` + show + `"
    command: echo "command ` + show + `"
    always:
      - echo "always1 ` + show + `"; exit 0
      - echo "always2 ` + show + `"
`,
		// A return ends only its own phase: the rest of prepare is skipped and the command still runs.
		// Taken for an exit, a check would pass without running its tests.
		"return in prepare": `    prepare:
      - cd packages/a && echo "prepare1 ` + show + `"; return 0; echo "unreachable ` + show + `"
      - echo "prepare2 ` + show + `"
    command: echo "command ` + show + `"; (exit 42)
    post: echo "post ` + show + `"
    always: echo "always ` + show + `"
`,
		"failing return in prepare": `    prepare:
      - echo "prepare1 ` + show + `"; return 3
      - echo "prepare2 ` + show + `"
    command: echo "command ` + show + `"
    always: echo "always ` + show + `"
`,
		"return in the command, post and always": `    command: echo "command ` + show + `"; return 0; echo "unreachable ` + show + `"
    post:
      - echo "post1 ` + show + `"; return 0
      - echo "post2 ` + show + `"
    always:
      - echo "always1 ` + show + `"; return 5
      - echo "always2 ` + show + `"
`,
		// A variable the run was given can be taken away again, and stays away.
		"unset in prepare": `    prepare:
      - unset VARIANT CI
      - echo "prepare2 ` + show + `"
    command: echo "command ` + show + `"
    post: echo "post ` + show + `"
    always: echo "always ` + show + `"
`,
		"unset shell defaults": `    prepare:
      - cd packages/a && unset PWD OLDPWD PATH SHLVL
    command: echo "pwd=${PWD-unset} old=${OLDPWD-unset} path=${PATH-unset} level=${SHLVL-unset}" && pwd -P
`,
		"declared PWD": `    env: {PWD: declared-value}
    prepare:
      - echo "prepare dir=$PWD actual=$(basename "$(pwd -P)")"
      - cd packages/a && export PWD=prepared-value
    command: echo "command dir=$PWD actual=$(basename "$(pwd -P)")"
`,
		"unset before steps": `    prepare:
      - export FLAVOR=vanilla
      - unset VARIANT FLAVOR
    steps:
      - name: only
        command: echo "only ` + show + `"
      - name: last
        always: true
        command: echo "last ` + show + `"
`,
		// The always entries are one shell too, started from what the job itself was given.
		"always entries share their own state": `    prepare:
      - cd packages/a && export FLAVOR=vanilla && unset VARIANT
    command: echo "command ` + show + `"
    always:
      - echo "always1 ` + show + `" && cd packages && export FLAVOR=cleanup
      - echo "always2 ` + show + `" && unset CI
      - echo "always3 ` + show + `"
`,
		// What a shell prints for a value must read back as that value in the next shell.
		"values that need quoting": `    prepare:
      - |
        export FLAVOR="$(printf 'two  spaces\nnew line\ttab %s %s' "it's" '"quoted" $HOME \\ * end')"
        export EMPTY=
    command: echo "command dir=$(printf '%s' "$FLAVOR" | cksum | tr ' ' '-') empty=${EMPTY-unset}"
    post: echo "post dir=$(printf '%s' "$FLAVOR" | wc -l | tr -d ' ')"
`,
		// An entry's own exit trap does not stop its state reaching the next entry.
		"an entry with its own exit trap": `    prepare:
      - trap 'echo trap-ran' EXIT; cd packages/a && export FLAVOR=vanilla
    command: echo "command ` + show + `"
`,
		"permissions mask": `    prepare:
      - umask 027
    command: echo "command dir=$(umask)"
    always: echo "always dir=$(umask)"
`,
		// With no entry touching it, a command creates files with the job's own mask.
		"the job's own permissions mask": `    command: echo "command dir=$(umask)" && touch made && echo "made dir=$(stat -c %a made)"
    always: echo "always dir=$(umask)"
`,
		"the job's own permissions mask in a step": `    steps:
      - name: make
        command: echo "step dir=$(umask)" && touch made && echo "made dir=$(stat -c %a made)"
      - name: last
        always: true
        command: echo "last dir=$(umask)"
`,
		// The directory before the last change is state too: "cd -" goes back to it.
		"the previous directory": `    prepare:
      - cd packages
      - cd a
    command: cd - >/dev/null; echo "command dir=$(basename "$PWD")"
    post: cd - >/dev/null; echo "post dir=$(basename "$PWD")"
`,
		"the previous directory in a step": `    prepare:
      - cd packages
      - cd a
    steps:
      - name: back
        command: cd - >/dev/null; echo "step dir=$(basename "$PWD")"
`,
		// A step's variables are for its command. The job's own tools are not looked up through them.
		"a step with its own PATH": `    steps:
      - name: narrow
        env:
          PATH: /opt/toolchain/bin
        command: echo "step dir=ran path=$PATH"
      - name: after
        command: echo "after dir=ran"
`,
		// What an entry does to its shell must not change what happens after it: its options and its
		// PATH are its own, and the next command still runs.
		"errexit and a PATH without the usual tools": `    prepare:
      - set -e; export PATH=/opt/toolchain/bin
    command: echo "command dir=ran path=$PATH"
`,
		"noclobber": `    prepare:
      - set -C; cd packages/a && export FLAVOR=vanilla
    command: echo "command ` + show + `"
`,
		"nounset and noglob": `    prepare:
      - set -u -f; cd packages/a && export FLAVOR=vanilla
    command: echo "command ` + show + `"
`,
	}
	for _, image := range images {
		for name, check := range cases {
			t.Run(strings.SplitN(image, "@", 2)[0]+"/"+name, func(t *testing.T) {
				results := map[string]string{}
				for _, variant := range []struct{ name, fields string }{
					{"native", ""},
					{"container", "    docker: true\n    container: " + image + "\n"},
				} {
					workspace := filepath.Join(root, strconv.Itoa(len(results))+"-"+strconv.FormatInt(time.Now().UnixNano(), 36), "workspace")
					if err := os.MkdirAll(filepath.Join(workspace, "packages", "a"), 0755); err != nil {
						t.Fatal(err)
					}
					output, status := runCompiledJobContainerCheck(t, "version: 1\nimage: ubuntu-24.04-ci-docker\nchecks:\n  test:\n"+variant.fields+check, "test", workspace, home)
					if name == "exit in prepare" && status != 70 {
						t.Fatalf("%s exited %d, want setup failure 70: %s", variant.name, status, output)
					}
					lines := []string{"status dir= " + strconv.Itoa(status)}
					for _, line := range strings.Split(output, "\n") {
						if strings.Contains(line, " dir=") {
							lines = append(lines, line)
						}
					}
					results[variant.name] = strings.Join(lines, "\n")
				}
				if results["native"] == "" || results["container"] != results["native"] {
					t.Fatalf("a container changes what the check sees.\nnative:\n%s\ncontainer:\n%s", results["native"], results["container"])
				}
				t.Logf("both:\n%s", results["native"])
			})
		}
	}
}

func TestJobContainerPreparationChecksFinalDockerReserve(t *testing.T) {
	command, err := buildCommand(commandPhases{
		Command: "true", Container: &jobContainerOptions{Image: jobContainerTestImage, Pull: true},
	}, []string{"vendor/bundle"}, nil, false)
	if err != nil {
		t.Fatal(err)
	}
	_, finish, ok := strings.Cut(command, "__readyci_log_failure_scope \"$__preflight_status\"\n")
	if !ok {
		t.Fatal("compiled command has no phase completion")
	}
	for _, tc := range []struct {
		available                   string
		authored, expected          int
		pulled, retained, discarded bool
	}{
		{"1073741824", 0, 0, true, true, false},
		{"1073741823", 0, 76, true, false, true},
		{"unknown", 0, 76, true, false, true},
		{"1073741823", 23, 23, true, false, true},
		{"1073741823", 0, 76, false, false, false},
		{"1073741824", 23, 23, false, true, false},
	} {
		script := `__preflight_status=$1
__preflight_cache_interrupted=0
__readyci_job_state=$PWD
echo current-container >container
__readyci_job_pulled_image=$3
docker() {
  case "$*" in
    "rm -fv current-container") return 0 ;;
    "image rm fresh-image") touch discarded ;;
    *) return 1 ;;
  esac
}
__readyci_job_retain() { [ "${finalized:-}" = yes ] && touch retained; }
__preflight_finalize_cache_paths() { finalized=yes; }
df() { [ "${finalized:-}" = yes ] && printf 'Avail\n%s\n' "$available"; }
available=$2
` + finish
		fresh := ""
		if tc.pulled {
			fresh = "fresh-image"
		}
		run := exec.Command("/bin/bash", "-c", script, "test", strconv.Itoa(tc.authored), tc.available, fresh)
		run.Dir = t.TempDir()
		out, err := run.CombinedOutput()
		if run.ProcessState == nil || run.ProcessState.ExitCode() != tc.expected {
			t.Fatalf("available %s, authored exit %d: want %d, got %v\n%s", tc.available, tc.authored, tc.expected, err, out)
		}
		for name, want := range map[string]bool{"retained": tc.retained, "discarded": tc.discarded} {
			_, err := os.Stat(filepath.Join(run.Dir, name))
			if (err == nil) != want {
				t.Errorf("available %s, authored exit %d, pulled %t: %s = %t, want %t", tc.available, tc.authored, tc.pulled, name, err == nil, want)
			}
		}
	}
}

func TestJobContainerKeepsReplacedCacheDirectoryUntilTeardown(t *testing.T) {
	image := localJobContainerImage(t)
	root := t.TempDir()
	workspace, home := filepath.Join(root, "workspace"), filepath.Join(root, "home")
	for _, dir := range []string{workspace, home} {
		if err := os.Mkdir(dir, 0700); err != nil {
			t.Fatal(err)
		}
	}
	output, status := runCompiledJobContainerCheck(t, `version: 1
image: ubuntu-24.04-ci-docker
checks:
  test:
    docker: true
    container: `+image+`
    cache: {paths: [deps]}
    prepare:
      - rm deps && mkdir deps && cd deps
      - echo prepared >suite
    command: test -f suite && echo tested >>suite
    post: test ! -L ../deps && echo post >>suite
`, "test", workspace, home)
	if status != 0 {
		t.Fatalf("check exited %d: %s", status, output)
	}
	target, err := os.Readlink(filepath.Join(workspace, "deps"))
	if err != nil {
		t.Fatal(err)
	}
	data, err := os.ReadFile(filepath.Join(target, "suite"))
	if err != nil || string(data) != "prepared\ntested\npost\n" {
		t.Fatalf("published suite = %q, %v", data, err)
	}
	if _, err := os.Stat(target + ".readyci-pending"); !os.IsNotExist(err) {
		t.Fatalf("completed cache still pending: %v", err)
	}
}

func TestJobContainerTeardownPrecedesFinalCachePublication(t *testing.T) {
	command, err := buildCommand(commandPhases{
		Command: "true", Container: &jobContainerOptions{Image: jobContainerTestImage},
	}, []string{"vendor/bundle"}, nil, true)
	if err != nil {
		t.Fatal(err)
	}
	_, finish, ok := strings.Cut(command, "__readyci_log_failure_scope \"$__preflight_status\"\n")
	if !ok {
		t.Fatal("compiled command has no phase completion")
	}
	for _, tc := range []struct {
		authored, removal, expected int
	}{
		{0, 0, 0}, {0, 1, 76}, {23, 0, 23}, {23, 1, 23}, {76, 1, 76},
	} {
		dir := t.TempDir()
		var markers strings.Builder
		writeRemoteLogPhaseMarkerFunction(&markers)
		script := markers.String() + `
__preflight_status=$1
__preflight_cache_interrupted=0
__readyci_job_state=$PWD
echo current-container >container
touch running pending
docker() {
  [ "$*" = "rm -fv current-container" ] && [ "$removal" = 0 ] && rm running
}
__preflight_finalize_cache_paths() { [ ! -e running ] || touch overlap; rm pending; }
df() { echo '/dev/test 99999999 1 99999998 1% /'; }
removal=$2
` + finish
		run := exec.Command("/bin/bash", "-c", script, "test", strconv.Itoa(tc.authored), strconv.Itoa(tc.removal))
		run.Dir = dir
		run.Env = []string{"PATH=" + os.Getenv("PATH"), "TMPDIR=" + t.TempDir(), "READYCI_RUN_ID=run_removal"}
		output, err := run.CombinedOutput()
		if tc.removal != 0 && !strings.Contains(string(output), "\x1eREADYCI_PHASE:always\x1e") {
			t.Fatalf("teardown diagnostic lacks a cleanup scope: %q", output)
		}
		if tc.removal != 0 && tc.authored != 0 && strings.Contains(string(output), "readyci job container: teardown failed") {
			t.Fatalf("secondary teardown emitted a primary setup diagnostic: %q", output)
		}
		_, archive := os.Stat(filepath.Join(dir, ".readyci", "failed-workspace.tar.gz"))
		if (archive == nil) != (tc.authored != 0 && tc.removal == 0) {
			t.Fatalf("authored %d, removal %d: unexpected retained archive stat %v\n%s", tc.authored, tc.removal, archive, output)
		}
		_, pending := os.Stat(filepath.Join(dir, "pending"))
		_, overlap := os.Stat(filepath.Join(dir, "overlap"))
		if run.ProcessState == nil || run.ProcessState.ExitCode() != tc.expected || os.IsNotExist(pending) != (tc.removal == 0) || !os.IsNotExist(overlap) {
			t.Fatalf("authored %d, removal %d: wanted exit %d, got %v, marker stat %v, overlap stat %v\n%s", tc.authored, tc.removal, tc.expected, err, pending, overlap, output)
		}
	}
}

func TestJobContainerImagePreflightPreservesPublishedCache(t *testing.T) {
	root := t.TempDir()
	cache := filepath.Join(root, "cache")
	if err := os.Mkdir(cache, 0700); err != nil {
		t.Fatal(err)
	}
	paths := []string{"vendor/bundle"}
	seed, err := cachePathSetupScriptFor(paths, nil, nil, "", jobContainerTestImage)
	if err != nil {
		t.Fatal(err)
	}
	job, err := buildCommand(commandPhases{
		Command: "true", CacheContainer: jobContainerTestImage, Container: &jobContainerOptions{Image: jobContainerTestImage},
	}, paths, nil, false)
	if err != nil {
		t.Fatal(err)
	}
	run := func(script string, want int) string {
		t.Helper()
		script = strings.ReplaceAll(script, "/cache", cache)
		script = strings.ReplaceAll(script, "/var/tmp/readyci-job.", filepath.Join(root, "readyci-job."))
		cmd := exec.Command("/bin/bash", "-c", script)
		cmd.Dir = root
		cmd.Env = []string{"PATH=" + os.Getenv("PATH"), "HOME=" + root, "READYCI_CACHE_LANE_ID=test"}
		out, err := cmd.CombinedOutput()
		if cmd.ProcessState == nil || cmd.ProcessState.ExitCode() != want {
			t.Fatalf("wanted exit %d: %v\n%s", want, err, out)
		}
		return string(out)
	}
	run(seed+"\n__preflight_setup_cache_paths && echo prepared >vendor/bundle/package && __preflight_finalize_cache_paths", 0)
	target, err := os.Readlink(filepath.Join(root, "vendor/bundle"))
	if err != nil {
		t.Fatal(err)
	}
	for range 2 {
		run("docker() { return 1; }\n"+job, 76)
	}
	data, err := os.ReadFile(filepath.Join(target, "package"))
	if err != nil || string(data) != "prepared\n" {
		t.Fatalf("failed image lookups damaged the published cache: %q, %v", data, err)
	}
	if _, err := os.Stat(target + ".readyci-pending"); !os.IsNotExist(err) {
		t.Fatalf("image lookup opened a cache generation: %v", err)
	}
	// Once Docker can start the image, the run must already have a pending generation.
	out := run(`docker() {
    case "$1" in
      image|rm) return 0 ;;
      run) [ -d "$(readlink vendor/bundle).readyci-pending" ] && echo 'launch observed pending' >&2 ;;
    esac
    return 1
}
`+job, 76)
	if !strings.Contains(out, "launch observed pending") {
		t.Fatalf("cache was unprotected at container start:\n%s", out)
	}
}
