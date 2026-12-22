package main

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/DeanStr/readyci-cli/pkg/config"
)

// These regressions retain the failure shapes observed in the popular50 audit:
// FastAPI 3070b5105fe02c4afdba5e3aea6c2cf2e3796c7f has no root Makefile;
// dotnet/runtime 3f6df375404f08acaf9162206aa59174d6b5fefb contains bundled
// zstd Makefiles; Svelte 40bb08482f4857d91221638dec544a532bc35389 has a
// non-test check script. The product must not infer repository-wide tests from
// an absent command, an unrelated component, or a build-only script.
func TestSetupSelectionDoesNotInventMakeCommand(t *testing.T) {
	repo := t.TempDir()
	writeFileForRepoMapTest(t, filepath.Join(repo, "pyproject.toml"), "[project]\nname = 'app'\n")
	template := detectedProjectTemplateWithProfile(repo, "fixture", "", "remote-ci")
	cfg, err := config.ParseProjectConfig([]byte(template), "detected")
	if err != nil {
		t.Fatal(err)
	}
	if len(cfg.Checks) != 0 {
		t.Fatalf("unrecognized project received runnable guesses: %+v", cfg.Checks)
	}
}

func TestSetupSelectionLeavesNestedMakeTargetUnselected(t *testing.T) {
	repo := t.TempDir()
	path := "src/native/external/zstd/Makefile"
	writeFileForRepoMapTest(t, filepath.Join(repo, filepath.FromSlash(path)), "check:\n\t./test-zstd\n")
	template := detectedProjectTemplateWithProfile(repo, "fixture", "", "remote-ci")
	cfg, err := config.ParseProjectConfig([]byte(template), "detected")
	if err != nil {
		t.Fatal(err)
	}
	if len(cfg.Checks) != 0 {
		t.Fatalf("component target became a repository default: %+v", cfg.Checks)
	}
}

func TestSetupSelectionPinnedPopular50Regressions(t *testing.T) {
	data, err := os.ReadFile("testdata/setup-selection/popular50.json")
	if err != nil {
		t.Fatal(err)
	}
	var fixtures []struct {
		Repository      string            `json:"repository"`
		Commit          string            `json:"commit"`
		Files           map[string]string `json:"files"`
		ExpectedCheck   string            `json:"expected_check"`
		ExpectedCommand string            `json:"expected_command"`
	}
	if err := json.Unmarshal(data, &fixtures); err != nil {
		t.Fatal(err)
	}
	for _, fixture := range fixtures {
		t.Run(fixture.Repository, func(t *testing.T) {
			if len(fixture.Commit) != 40 {
				t.Fatal("fixture must retain its exact upstream pin")
			}
			repo := t.TempDir()
			for name, content := range fixture.Files {
				writeFileForRepoMapTest(t, filepath.Join(repo, filepath.FromSlash(name)), content)
			}
			template := detectedProjectTemplateWithProfile(repo, "fixture", "", "remote-ci")
			cfg, err := config.ParseProjectConfig([]byte(template), "detected")
			if err != nil {
				t.Fatal(err)
			}
			if fixture.ExpectedCheck == "" {
				if len(cfg.Checks) != 0 {
					t.Fatalf("unexpected runnable guesses: %+v", cfg.Checks)
				}
			} else if got := cfg.Checks[fixture.ExpectedCheck].Command; got != fixture.ExpectedCommand {
				t.Fatalf("selected command = %q, want %q", got, fixture.ExpectedCommand)
			}
		})
	}
}

func TestSetupSelectionExecutesTheSelectedRootMakefile(t *testing.T) {
	repo := t.TempDir()
	writeFileForRepoMapTest(t, filepath.Join(repo, "Makefile"), "check:\n\tgo test ./...\n")
	writeFileForRepoMapTest(t, filepath.Join(repo, "GNUmakefile"), "all:\n\tprintf wrong-file\n")
	template := detectedProjectTemplateWithProfile(repo, "fixture", "", "remote-ci")
	cfg, err := config.ParseProjectConfig([]byte(template), "detected")
	if err != nil {
		t.Fatal(err)
	}
	if got := cfg.Checks["ci"].Command; got != "make -f Makefile -- check" {
		t.Fatalf("selected Makefile command = %q", got)
	}
}

func TestSetupSelectionDoesNotTreatNodeBuildAsTests(t *testing.T) {
	repo := t.TempDir()
	writeFileForRepoMapTest(t, filepath.Join(repo, "package.json"), `{"scripts":{"build":"tsc -b"}}`)
	if template, ok := basicDetectedProjectTemplate(repo, "fixture", "", "remote-ci", false); ok {
		t.Fatalf("build-only project received automatic tests:\n%s", template)
	}
}

func TestSetupSelectionDoesNotEvaluateMakeDuringDetection(t *testing.T) {
	repo := t.TempDir()
	writeFileForRepoMapTest(t, filepath.Join(repo, "Makefile"), "PROBE := $(shell touch detection-executed)\ncheck:\n\tgo test ./...\n")
	_ = detectedProjectTemplateWithProfile(repo, "fixture", "", "remote-ci")
	if _, err := os.Stat(filepath.Join(repo, "detection-executed")); !os.IsNotExist(err) {
		t.Fatalf("Make was evaluated during detection: %v", err)
	}
}

func TestSetupSelectionFailsBeforeWritingUnknownProject(t *testing.T) {
	chdirCLITestRepo(t, "unknown-project")
	t.Setenv("READYCI_CONFIG_DIR", t.TempDir())
	t.Setenv("READYCI_API_TOKEN", "")
	_, err := buildSetupReport(setupOptions{APIURL: "http://127.0.0.1:1", ProjectID: "fixture", Detect: true, WriteConfig: true})
	if err == nil || !strings.Contains(err.Error(), "configuration required") {
		t.Fatalf("unsupported project: %v", err)
	}
	if _, err := os.Stat(".readyci.yml"); !os.IsNotExist(err) {
		t.Fatalf("unsupported selection wrote a configuration: %v", err)
	}
}
