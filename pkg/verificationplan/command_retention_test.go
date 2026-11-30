package verificationplan

import (
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

// Retention runs after the failed command in the same output scope, so its
// own tar errors must not read as the job's failure in diagnosis.
func TestFailedWorkspaceRetentionReportsItsOwnArchiveFailures(t *testing.T) {
	for _, tc := range []struct {
		name, tarScript, want string
		retained              bool
		// limitKiB bounds the shell's address space when set.
		limitKiB int
	}{
		{
			name:      "out of space",
			tarScript: "echo 'tar: ./big: Cannot write: No space left on device' >&2\necho 'tar: Error is not recoverable: exiting now' >&2\nexit 2\n",
			want:      "readyci: failed to retain workspace artifact: out of space",
		},
		{
			name:      "other archive failure",
			tarScript: "echo 'tar: ./locked: Cannot open: Permission denied' >&2\nexit 2\n",
			want:      "readyci: failed to retain workspace artifact: archive command failed",
		},
		{
			// Eviction trusts out of space, so a file name cannot claim it.
			name:      "file name mentions ENOSPC",
			tarScript: "echo 'tar: ./ENOSPC.fixture: Cannot open: Permission denied' >&2\necho 'tar: ./No space left on device.txt: Cannot open: Permission denied' >&2\nexit 2\n",
			want:      "readyci: failed to retain workspace artifact: archive command failed",
		},
		{
			// Many unreadable files each produce an error; the job's exit
			// code must survive any amount of archive output.
			name:      "unbounded archive errors",
			tarScript: "yes 'tar: ./locked: Cannot open: Permission denied' | head -c 200000000 >&2\nexit 2\n",
			want:      "readyci: failed to retain workspace artifact: archive command failed",
			limitKiB:  131072,
		},
		{
			name: "archive written",
			// The archive path follows -czf; write it like tar would.
			tarScript: "while [ $# -gt 0 ]; do if [ \"$1\" = -czf ]; then : > \"$2\"; fi; shift; done\n",
			want:      "readyci: retained failed workspace artifact",
			retained:  true,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			workspace, scratch, bin := t.TempDir(), t.TempDir(), t.TempDir()
			writeExecutable(t, filepath.Join(bin, "tar"), "#!/bin/sh\n"+tc.tarScript)
			// Report ample space so the archive is attempted on any test host.
			writeExecutable(t, filepath.Join(bin, "df"), "#!/bin/sh\necho 'Filesystem 1024-blocks Used Available Capacity Mounted on'\necho '/dev/test 99999999 1 99999998 1% /'\n")
			script := "__preflight_status=23\n" + failedWorkspaceRetentionScript() + "\nexit $__preflight_status\n"
			if tc.limitKiB > 0 {
				script = fmt.Sprintf("ulimit -v %d\n%s", tc.limitKiB, script)
			}
			command := exec.Command("bash", "-c", script)
			command.Env = append(os.Environ(),
				"PATH="+bin+string(os.PathListSeparator)+os.Getenv("PATH"),
				"READYCI_WORKSPACE_DIR="+workspace,
				"READYCI_RUN_ID=run_retention",
				"READYCI_CACHE_LANE_ID=",
				"TMPDIR="+scratch,
			)
			output, err := command.CombinedOutput()
			text := string(output)
			var exit *exec.ExitError
			if !errors.As(err, &exit) || exit.ExitCode() != 23 {
				t.Fatalf("retention script error %v, want the job's exit 23: %s", err, textlimitTail(text))
			}
			if !strings.Contains(text, tc.want) {
				t.Fatalf("output %q does not contain %q", textlimitTail(text), tc.want)
			}
			for _, raw := range []string{"No space left on device", "Permission denied", "tar:", "ENOSPC"} {
				if strings.Contains(text, raw) {
					t.Fatalf("retention leaked raw archive error %q: %q", raw, textlimitTail(text))
				}
			}
			_, statErr := os.Stat(filepath.Join(workspace, ".readyci", "failed-workspace.tar.gz"))
			if tc.retained != (statErr == nil) {
				t.Fatalf("retained artifact exists=%v, want %v", statErr == nil, tc.retained)
			}
			if leftovers, _ := filepath.Glob(filepath.Join(scratch, "readyci-failed-workspace-*")); len(leftovers) != 0 {
				t.Fatalf("retention left a partial archive: %v", leftovers)
			}
		})
	}
}

// textlimitTail keeps failure messages readable when output is large.
func textlimitTail(text string) string {
	if len(text) > 2000 {
		return "..." + text[len(text)-2000:]
	}
	return text
}

func writeExecutable(t *testing.T, path, content string) {
	t.Helper()
	if err := os.WriteFile(path, []byte(content), 0o755); err != nil {
		t.Fatal(err)
	}
}
