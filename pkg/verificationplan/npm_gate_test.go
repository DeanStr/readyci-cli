package verificationplan

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"github.com/DeanStr/readyci-cli/pkg/config"
)

func TestNpmGateAgreesWithBash(t *testing.T) {
	if _, err := exec.LookPath("npm"); err != nil {
		if os.Getenv("CI") == "true" || os.Getenv("READYCI_RUN_ID") != "" {
			t.Fatal("the npm gate fixture requires npm on the CI runner")
		}
		t.Skip("npm is required to compare lifecycle behavior")
	}
	const fixtures = "testdata/npm-gate"
	data, err := os.ReadFile(filepath.Join(fixtures, "cases.json"))
	if err != nil {
		t.Fatal(err)
	}
	var cases []struct {
		Name, Command string
		Trace         []string
		Files         map[string]string
		Exit          int
	}
	if err := json.Unmarshal(data, &cases); err != nil {
		t.Fatal(err)
	}
	for _, tc := range cases {
		t.Run(tc.Name, func(t *testing.T) {
			cfg, err := config.ParseProjectConfig([]byte(fmt.Sprintf("version: 1\nchecks:\n  test:\n    steps:\n      - name: suite\n        command: %s\n    always:\n      - bash record cleanup\n", tc.Command)), "npm gate fixture")
			if err != nil {
				t.Fatal(err)
			}
			plan, err := ResolveCheck("test", cfg, ResolveOptions{})
			if err != nil {
				t.Fatal(err)
			}
			compiled, err := CommandForRunSpec(plan.Run)
			if err != nil {
				t.Fatal(err)
			}
			for name, command := range map[string]string{"bash": tc.Command + "\nstatus=$?\nbash record cleanup\nexit \"$status\"", "readyci": compiled} {
				t.Run(name, func(t *testing.T) {
					dir := t.TempDir()
					for _, file := range []string{"package.json", "record"} {
						data, err := os.ReadFile(filepath.Join(fixtures, file))
						if err != nil {
							t.Fatal(err)
						}
						if err := os.WriteFile(filepath.Join(dir, file), data, 0600); err != nil {
							t.Fatal(err)
						}
					}
					cmd := exec.Command("bash", "-c", command)
					cmd.Dir = dir
					cmd.Env = []string{"PATH=" + os.Getenv("PATH"), "HOME=" + t.TempDir(), "npm_config_offline=true"}
					output, err := cmd.CombinedOutput()
					var exitErr *exec.ExitError
					if err != nil && !errors.As(err, &exitErr) {
						t.Fatal(err)
					}
					if got := cmd.ProcessState.ExitCode(); got != tc.Exit {
						t.Fatalf("exit %d, want %d\n%s", got, tc.Exit, output)
					}
					trace, err := os.ReadFile(filepath.Join(dir, "trace"))
					if err != nil || !reflect.DeepEqual(strings.Fields(string(trace)), tc.Trace) {
						t.Fatalf("invocations %q, want %v (%v)\n%s", trace, tc.Trace, err, output)
					}
					for _, file := range []string{"prepared", "suite", "completed"} {
						data, err := os.ReadFile(filepath.Join(dir, file))
						want, present := tc.Files[file]
						if (!present && !errors.Is(err, os.ErrNotExist)) || (present && (err != nil || string(data) != want)) {
							t.Fatalf("retained %s = %q (%v), want %q (present %t)", file, data, err, want, present)
						}
					}
				})
			}
		})
	}
}
