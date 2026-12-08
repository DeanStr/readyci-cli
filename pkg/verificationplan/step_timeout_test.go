package verificationplan

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/DeanStr/readyci-cli/pkg/preflightapi"
)

func TestStepDeadlineKillsTermResistantChildrenAndRunsCleanup(t *testing.T) {
	for _, testCommand := range []string{
		"trap '' TERM; (sleep 8; printf leaked > leaked.txt) & wait",
		"bash -c 'trap \"\" TERM; sleep 8; printf leaked > leaked.txt' & wait",
	} {
		for _, shellOptions := range []string{"", "monitor"} {
			t.Run(shellOptions+"/"+testCommand, func(t *testing.T) {
				command, err := CommandForRunSpec(RunSpec{Steps: []preflightapi.RunStepSpec{
					{Name: "test", TimeoutSeconds: 1, Command: testCommand},
					{Name: "after", Command: "printf after > after.txt"},
					{Name: "cleanup", Command: "printf cleanup > cleanup.txt", Always: true},
				}})
				if err != nil {
					t.Fatal(err)
				}
				workdir := t.TempDir()
				ctx, cancel := context.WithTimeout(context.Background(), 12*time.Second)
				defer cancel()
				cmd := exec.CommandContext(ctx, "/bin/bash", "-lc", command)
				cmd.Dir = workdir
				cmd.Env = append(os.Environ(), "SHELLOPTS="+shellOptions)
				start := time.Now()
				out, err := cmd.CombinedOutput()
				if exit, ok := err.(*exec.ExitError); !ok || exit.ExitCode() != 124 {
					t.Fatalf("exit = %v, want timeout 124; output=%s", err, out)
				}
				if elapsed := time.Since(start); elapsed > 4*time.Second {
					t.Fatalf("one-second step exceeded termination grace: %s", elapsed)
				}
				if _, err := os.Stat(filepath.Join(workdir, "cleanup.txt")); err != nil {
					t.Fatalf("always step did not execute: %v", err)
				}
				for _, name := range []string{"after.txt", "leaked.txt"} {
					if _, err := os.Stat(filepath.Join(workdir, name)); !os.IsNotExist(err) {
						t.Fatalf("unexpected %s: %v", name, err)
					}
				}
			})
		}
	}
}

func TestNativeDeadlinePreservesAuthoredPathAndReportsTimeout(t *testing.T) {
	workdir := t.TempDir()
	path := t.TempDir()
	command, err := CommandForRunSpec(RunSpec{
		Env: map[string]string{"PATH": path},
		Steps: []preflightapi.RunStepSpec{
			{Name: "record", Command: "printf '%s' \"$PATH\" > path", TimeoutSeconds: 5},
			{Name: "expire", Command: "trap '' TERM; /bin/sleep 8", TimeoutSeconds: 1},
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 6*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, "/bin/bash", "-c", command)
	cmd.Dir = workdir
	output, err := cmd.CombinedOutput()
	if exit, ok := err.(*exec.ExitError); !ok || exit.ExitCode() != 124 {
		t.Fatalf("exit = %v, want deadline 124; output = %s", err, output)
	}
	if data, err := os.ReadFile(filepath.Join(workdir, "path")); err != nil || string(data) != path {
		t.Fatalf("step PATH = %q, err = %v", data, err)
	}
}

func TestStepDeadlineRejectsUnsupportedTimeoutBeforeRunningCommand(t *testing.T) {
	bin := t.TempDir()
	if err := os.WriteFile(filepath.Join(bin, "timeout"), []byte("#!/bin/bash\nprintf 'timeout (uutils coreutils) test\\n'\n"), 0700); err != nil {
		t.Fatal(err)
	}
	for _, seconds := range []int{0, 1} {
		cmd := exec.Command("/bin/bash", "--noprofile", "--norc", "-c", StepCommand("printf executed", seconds))
		cmd.Env = append(os.Environ(), "PATH="+bin)
		out, err := cmd.CombinedOutput()
		if seconds == 0 {
			if err != nil || string(out) != "executed" {
				t.Fatalf("untimed step requires timeout: output=%q err=%v", out, err)
			}
			continue
		}
		if exit, ok := err.(*exec.ExitError); !ok || exit.ExitCode() != 125 || !strings.Contains(string(out), "require GNU coreutils timeout") || strings.Contains(string(out), "executed") {
			t.Fatalf("unsupported timeout ran command or lost diagnostic: output=%q err=%v", out, err)
		}
	}
}

func TestStepDeadlineSelectsGNUTimeoutAlongsideUutils(t *testing.T) {
	var gnuTimeout string
	for _, candidate := range []string{"timeout", "gnutimeout"} {
		out, err := exec.Command(candidate, "--version").Output()
		if err == nil && strings.HasPrefix(string(out), "timeout (GNU coreutils) ") {
			gnuTimeout, err = exec.LookPath(candidate)
			if err != nil {
				t.Fatal(err)
			}
			break
		}
	}
	if gnuTimeout == "" {
		t.Fatal("test environment requires GNU coreutils timeout")
	}
	bin := t.TempDir()
	if err := os.WriteFile(filepath.Join(bin, "timeout"), []byte("#!/bin/bash\nprintf 'timeout (uutils coreutils) test\\n'\n"), 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(gnuTimeout, filepath.Join(bin, "gnutimeout")); err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"mktemp", "grep", "cat", "rm"} {
		path, err := exec.LookPath(name)
		if err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink(path, filepath.Join(bin, name)); err != nil {
			t.Fatal(err)
		}
	}
	cmd := exec.Command("/bin/bash", "--noprofile", "--norc", "-c", StepCommand("printf stdout; printf stderr >&2; exit 137", 10))
	cmd.Env = append(os.Environ(), "PATH="+bin)
	out, err := cmd.CombinedOutput()
	if exit, ok := err.(*exec.ExitError); !ok || exit.ExitCode() != 137 || string(out) != "stdoutstderr" {
		t.Fatalf("GNU timeout selection changed command exit or streams: output=%q err=%v", out, err)
	}
}

func TestStepDeadlinePreservesCommandExitAndLocale(t *testing.T) {
	for _, code := range []string{"0", "7", "137"} {
		command, err := CommandForRunSpec(RunSpec{Steps: []preflightapi.RunStepSpec{{Name: "test", TimeoutSeconds: 10, Command: "printf '%s' \"${LC_ALL-unset}\"; printf stderr >&2; exit " + code}}})
		if err != nil {
			t.Fatal(err)
		}
		cmd := exec.Command("/bin/bash", "-lc", command)
		cmd.Env = append(os.Environ(), "LC_ALL=C")
		out, err := cmd.CombinedOutput()
		if !strings.Contains(string(out), "Cstderr") {
			t.Fatalf("locale or stderr lost: %s", out)
		}
		if code == "0" && err != nil {
			t.Fatal(err)
		}
		if code != "0" {
			exit, ok := err.(*exec.ExitError)
			if !ok || strings.TrimSpace(code) != strings.TrimSpace(strings.TrimPrefix(exit.Error(), "exit status ")) {
				t.Fatalf("command exit %s was changed: %v", code, err)
			}
		}
	}
}

func TestStepHandoffPreservesRestrictivePrepareUmask(t *testing.T) {
	for _, seconds := range []int{0, 10} {
		script := "umask 0600\n" + StepCommand("umask", seconds)
		output, err := exec.Command("/bin/bash", "-c", script).CombinedOutput()
		if err != nil || strings.TrimSpace(string(output)) != "0600" {
			t.Fatalf("deadline %d: umask output %q, err %v", seconds, output, err)
		}
	}
}

func TestLongStepPreservesStdinAndExitStatus(t *testing.T) {
	for _, seconds := range []int{0, 30} {
		script := filepath.Join(t.TempDir(), "job")
		body := "#" + strings.Repeat("x", 140_000) + "\nIFS= read -r value && printf '%s' \"$value\" && exit 42"
		if err := os.WriteFile(script, []byte(StepCommand(body, seconds)), 0600); err != nil {
			t.Fatal(err)
		}
		cmd := exec.Command("/bin/bash", script)
		cmd.Stdin = strings.NewReader("step input\n")
		out, err := cmd.CombinedOutput()
		if exit, ok := err.(*exec.ExitError); !ok || exit.ExitCode() != 42 || string(out) != "step input" {
			t.Fatalf("timeout %d: exit %v, output %.500s", seconds, err, out)
		}
	}
}

func TestStepDeadlinePreservesStdin(t *testing.T) {
	cmd := exec.Command("/bin/bash", "-lc", StepCommand("read -r value; printf '%s' \"$value\"", 10))
	cmd.Stdin = strings.NewReader("step input\n")
	out, err := cmd.CombinedOutput()
	if err != nil || string(out) != "step input" {
		t.Fatalf("stdin was not preserved: output=%q err=%v", out, err)
	}
}

func TestContainerStepDeadlineEvidenceSurvivesTempCleanup(t *testing.T) {
	temp := t.TempDir()
	script := stepRunnerDefinition("grep -Fq 'timeout: sending signal' \"$__readyci_timeout_log\" && echo restart\n") +
		StepRunnerInvocation(`rm -f -- "$TMPDIR"/tmp.*
test "$(stat -c %b "$__readyci_job_state"/deadline.*)" -gt 0 || { echo "no reserved diagnostic space"; exit 1; }
sleep 30`, 1)
	cmd := exec.Command("/bin/bash", "-c", script)
	cmd.Env = append(os.Environ(), "TMPDIR="+temp, "__readyci_job_state="+t.TempDir())
	output, err := cmd.CombinedOutput()
	exit, ok := err.(*exec.ExitError)
	if !ok || exit.ExitCode() != 124 || !strings.Contains(string(output), "restart") {
		t.Fatalf("cleanup lost the supervisor evidence: %v, %s", err, output)
	}
}

func TestStepHandoffSurvivesStartupOpeningATraceDescriptor(t *testing.T) {
	root := t.TempDir()
	startup := filepath.Join(root, "bash-env")
	if err := os.WriteFile(startup, []byte(`exec 10>"$TRACE_FILE"`+"\n"), 0600); err != nil {
		t.Fatal(err)
	}
	for _, seconds := range []int{0, 10} {
		cmd := exec.Command("/bin/bash", "-c", "export BASH_ENV="+ShellQuoteArg(startup)+"\n"+
			StepCommand(`printf trace >&10; printf ran`, seconds))
		trace := filepath.Join(root, "trace-"+strconv.Itoa(seconds))
		cmd.Env = append(os.Environ(), "TRACE_FILE="+trace, "BASH_ENV=")
		if output, err := cmd.CombinedOutput(); err != nil || string(output) != "ran" {
			t.Fatalf("deadline %d: %v, %s", seconds, err, output)
		}
		if content, err := os.ReadFile(trace); err != nil || string(content) != "trace" {
			t.Fatalf("startup descriptor was lost: %v, %q", err, content)
		}
	}
}

func TestStepHandoffPreservesBashStartupArguments(t *testing.T) {
	startup := filepath.Join(t.TempDir(), "bash-env")
	if err := os.WriteFile(startup, []byte("set -- authored arguments\n"), 0600); err != nil {
		t.Fatal(err)
	}
	for _, seconds := range []int{0, 10} {
		cmd := exec.Command("/bin/bash", "-c", StepCommand(`printf "%s" "$*"`, seconds))
		cmd.Env = append(os.Environ(), "BASH_ENV="+startup)
		if output, err := cmd.CombinedOutput(); err != nil || string(output) != "authored arguments" {
			t.Fatalf("deadline %d: %v, %s", seconds, err, output)
		}
	}
}

func TestStepDeadlinePreservesUnexportedStartupVariables(t *testing.T) {
	startup := filepath.Join(t.TempDir(), "bash-env")
	if err := os.WriteFile(startup, []byte("echo unexpected-startup\n"), 0600); err != nil {
		t.Fatal(err)
	}
	for _, seconds := range []int{0, 10} {
		script := "unset BASH_ENV LC_ALL\nBASH_ENV=" + ShellQuoteArg(startup) + "\nLC_ALL=C\n" +
			StepCommand(`printf '%s' "${LC_ALL-unset}"`, seconds)
		if output, err := exec.Command("/bin/bash", "-c", script).CombinedOutput(); err != nil || string(output) != "unset" {
			t.Fatalf("deadline %d: %v, %q", seconds, err, output)
		}
	}
}

func TestStructuredStepsPreservePreparedRuntimeAndDependencyEnvironment(t *testing.T) {
	for _, timeout := range []int{0, 10} {
		t.Run(strconv.Itoa(timeout), func(t *testing.T) {
			root := t.TempDir()
			selected := filepath.Join(root, "prepared-bin")
			if err := os.Mkdir(selected, 0700); err != nil {
				t.Fatal(err)
			}
			for _, name := range []string{"yarn", "python"} {
				if err := os.WriteFile(filepath.Join(selected, name), []byte("#!/bin/sh\nprintf 'prepared-"+name+"\\n'\n"), 0700); err != nil {
					t.Fatal(err)
				}
			}
			defaults := filepath.Join(root, "image-default-bin")
			if err := os.Mkdir(defaults, 0700); err != nil {
				t.Fatal(err)
			}
			for _, name := range []string{"yarn", "python"} {
				if err := os.WriteFile(filepath.Join(defaults, name), []byte("#!/bin/sh\nprintf 'image-default-"+name+"\\n'\n"), 0700); err != nil {
					t.Fatal(err)
				}
			}
			// The producer's readyci-rust.sh prepends immutable image binaries.
			// A private login profile recreates that exact ordering behavior
			// without changing this machine's global image or user profile.
			if err := os.WriteFile(filepath.Join(root, ".bash_profile"), []byte("export PATH="+ShellQuoteArg(defaults)+":$PATH\n"), 0600); err != nil {
				t.Fatal(err)
			}
			command, err := CommandForRunSpec(RunSpec{PrepareCommands: []string{"export VIRTUAL_ENV=" + ShellQuoteArg(selected), "export PATH=" + ShellQuoteArg(selected) + ":$PATH"}, Steps: []preflightapi.RunStepSpec{{Name: "tests", Command: "yarn --version && python --version && test \"$VIRTUAL_ENV\" = " + ShellQuoteArg(selected), TimeoutSeconds: timeout}}})
			if err != nil {
				t.Fatal(err)
			}
			run := exec.Command("/bin/bash", "-lc", command)
			run.Dir = root
			run.Env = append(os.Environ(), "HOME="+root)
			output, err := run.CombinedOutput()
			if err != nil || !strings.Contains(string(output), "prepared-yarn") || !strings.Contains(string(output), "prepared-python") {
				t.Fatalf("nested step reset prepared runtime/dependency PATH: %v %s", err, output)
			}
		})
	}
}

func TestNativeStepPreservesAuthoredLineNumbers(t *testing.T) {
	for _, timeout := range []int{0, 10} {
		script := StepCommand("echo $LINENO\necho $LINENO", timeout)
		out, err := exec.Command("/bin/bash", "-c", script).CombinedOutput()
		if err != nil || string(out) != "1\n2\n" {
			t.Fatalf("timeout %d: %s (%v)", timeout, out, err)
		}
	}
}
