package main

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestAgentInstructionsPrintAndInstall(t *testing.T) {
	output, err := captureStdoutForCLITest(t, func() error {
		return agentInstructionsPrintCommand(nil)
	})
	if err != nil {
		t.Fatalf("agent instructions print: %v", err)
	}
	requireCLITestOutputContains(t, output, "name: readyci-verify", "readyci verify --json --progress=status", "references/advanced.md", "references/setup.md",
		"Leave out external reports, publishing and deployment unless explicitly requested.")
	output, err = captureStdoutForCLITest(t, func() error {
		return agentInstructionsPrintCommand([]string{"--target", "agents-md"})
	})
	if err != nil {
		t.Fatalf("agent AGENTS.md instructions print: %v", err)
	}
	requireCLITestOutputContains(t, output, agentInstructionsStart, "readyci agent plan --json", "--task-id", "--idempotency-key")
	output, err = captureStdoutForCLITest(t, func() error {
		return agentInstructionsPrintCommand([]string{"--target", "codex"})
	})
	if err != nil {
		t.Fatalf("agent codex instructions print: %v", err)
	}
	requireCLITestOutputContains(t, output, "Ready CI Verification", "--intent edit-loop", "repair", "readyci agent explain --json")
	output, err = captureStdoutForCLITest(t, func() error {
		return agentInstructionsPrintCommand([]string{"--target", "generic-shell"})
	})
	if err != nil {
		t.Fatalf("agent generic shell instructions print: %v", err)
	}
	requireCLITestOutputContains(t, output, "Ready CI Shell Contract", "Never store token values", "readyci agent artifacts plan --json")
	output, err = captureStdoutForCLITest(t, func() error {
		return agentInstructionsPrintCommand([]string{"--target", "slash-commands"})
	})
	if err != nil {
		t.Fatalf("agent slash command instructions print: %v", err)
	}
	requireCLITestOutputContains(t, output, "Ready CI Slash Commands", "/readyci-plan", "/readyci-verify", "/readyci-final", "/readyci-explain", "/readyci-fixtures")
	cliTestWorkingDirectoryMu.Lock()
	defer cliTestWorkingDirectoryMu.Unlock()
	repo := t.TempDir()
	previousDir, err := os.Getwd()
	if err != nil {
		t.Fatalf("get wd: %v", err)
	}
	if err := os.Chdir(repo); err != nil {
		t.Fatalf("chdir repo: %v", err)
	}
	defer func() {
		if err := os.Chdir(previousDir); err != nil {
			t.Fatalf("restore wd: %v", err)
		}
	}()
	if err := os.WriteFile("AGENTS.md", []byte("# Project\n"), 0o644); err != nil {
		t.Fatalf("write agents file: %v", err)
	}
	if err := os.WriteFile(".readyci.yml", []byte(`
project_id: proj_story
checks:
  ci:
    command: make ci
`), 0o644); err != nil {
		t.Fatalf("write config: %v", err)
	}
	output, err = captureStdoutForCLITest(t, func() error {
		return agentInstructionsInstallCommand(nil)
	})
	if err != nil {
		t.Fatalf("agent instructions install: %v", err)
	}
	requireCLITestOutputContains(t, output, "wrote .agents/skills/readyci-verify/SKILL.md", "wrote .claude/skills/readyci-verify/SKILL.md")
	agentsData, err := os.ReadFile("AGENTS.md")
	if err != nil {
		t.Fatalf("read AGENTS.md: %v", err)
	}
	requireCLITestOutputContains(t, string(agentsData), "# Project")
	if strings.Contains(string(agentsData), agentInstructionsStart) {
		t.Fatalf("default install modified AGENTS.md:\n%s", agentsData)
	}
	skillData, err := os.ReadFile(filepath.Join(".agents", "skills", "readyci-verify", "SKILL.md"))
	if err != nil {
		t.Fatalf("read portable skill: %v", err)
	}
	requireCLITestOutputContains(t, string(skillData), readyCIAgentSkill())
	skillData, err = os.ReadFile(filepath.Join(".claude", "skills", "readyci-verify", "SKILL.md"))
	if err != nil {
		t.Fatalf("read claude skill: %v", err)
	}
	requireCLITestOutputContains(t, string(skillData), readyCIAgentSkill())

	if _, err := captureStdoutForCLITest(t, func() error {
		return agentInstructionsInstallCommand(nil)
	}); err != nil {
		t.Fatalf("agent instructions reinstall: %v", err)
	}
	agentsData, err = os.ReadFile("AGENTS.md")
	if err != nil {
		t.Fatalf("read reinstalled AGENTS.md: %v", err)
	}
	if strings.Contains(string(agentsData), agentInstructionsStart) {
		t.Fatalf("default reinstall modified AGENTS.md:\n%s", agentsData)
	}

	output, err = captureStdoutForCLITest(t, func() error {
		return agentInstructionsInstallCommand([]string{"--target", "agents-md"})
	})
	if err != nil {
		t.Fatalf("agent AGENTS.md install: %v", err)
	}
	agentsData, err = os.ReadFile("AGENTS.md")
	if err != nil {
		t.Fatalf("read AGENTS.md: %v", err)
	}
	requireCLITestOutputContains(t, output, "wrote AGENTS.md")
	requireCLITestOutputContains(t, string(agentsData), agentInstructionsStart, "admin credentials", "--intent final-handoff", "run_id", "classification")

	output, err = captureStdoutForCLITest(t, func() error {
		return agentInstructionsInstallCommand([]string{"--target", "cursor-skill"})
	})
	if err != nil {
		t.Fatalf("agent cursor skill install: %v", err)
	}
	requireCLITestOutputContains(t, output, "wrote .cursor/skills/readyci-verify/SKILL.md")

	output, err = captureStdoutForCLITest(t, func() error {
		return agentInstructionsDoctorCommand([]string{"--json"})
	})
	if err != nil {
		t.Fatalf("agent instructions doctor: %v\n%s", err, output)
	}
	requireCLITestOutputContains(t, output, `"schema_version": "readyci.verification.v0alpha1"`, `"status": "ok"`, `"path": ".agents/skills/readyci-verify/SKILL.md"`, `"name": "skill_copies_match"`, `"name": "reporting_fields"`)

	output, err = captureStdoutForCLITest(t, func() error {
		return agentCommand([]string{"setup", "--claude=false"})
	})
	if err != nil {
		t.Fatalf("agent setup: %v\n%s", err, output)
	}
	requireCLITestOutputContains(t, output, "wrote .agents/skills/readyci-verify/SKILL.md", "verify my changes")

	skillOnlyRepo := t.TempDir()
	if err := os.Chdir(skillOnlyRepo); err != nil {
		t.Fatalf("chdir skill-only repo: %v", err)
	}
	output, err = captureStdoutForCLITest(t, func() error {
		return agentInstructionsInstallCommand([]string{"--target", "skill"})
	})
	if err != nil {
		t.Fatalf("agent skill-only install: %v\n%s", err, output)
	}
	requireCLITestOutputContains(t, output, "wrote .agents/skills/readyci-verify/SKILL.md")
	if _, err := os.Stat(filepath.Join(".claude", "skills", "readyci-verify", "SKILL.md")); err == nil {
		t.Fatalf("skill-only install wrote Claude compatibility skill")
	} else if !os.IsNotExist(err) {
		t.Fatalf("stat Claude skill: %v", err)
	}
	if _, err := os.Stat("AGENTS.md"); err == nil {
		t.Fatalf("skill-only install wrote AGENTS.md")
	} else if !os.IsNotExist(err) {
		t.Fatalf("stat AGENTS.md after skill-only install: %v", err)
	}

	setupRepo := t.TempDir()
	if err := os.Chdir(setupRepo); err != nil {
		t.Fatalf("chdir setup repo: %v", err)
	}
	if err := os.WriteFile(".readyci.yml", []byte(`
project_id: proj_setup
checks:
  ci:
    command: make ci
`), 0o644); err != nil {
		t.Fatalf("write setup config: %v", err)
	}
	output, err = captureStdoutForCLITest(t, func() error {
		return agentCommand([]string{"setup", "--claude=false"})
	})
	if err != nil {
		t.Fatalf("fresh agent setup: %v\n%s", err, output)
	}
	requireCLITestOutputContains(t, output, "wrote .agents/skills/readyci-verify/SKILL.md", "verify my changes")
	if strings.Contains(output, "file is not installed") {
		t.Fatalf("fresh skill-only setup reported optional files as missing:\n%s", output)
	}
	if _, err := os.Stat("AGENTS.md"); err == nil {
		t.Fatalf("fresh skill-only setup wrote AGENTS.md")
	} else if !os.IsNotExist(err) {
		t.Fatalf("stat AGENTS.md: %v", err)
	}
}

// A repository can ship a symbolic link at any path the installer writes. The
// installer runs in checkouts of other people's repositories, so a link must
// not carry its writes out of the checkout or into its .git.
func TestAgentInstructionInstallDoesNotWriteThroughLinksThatLeaveTheRepository(t *testing.T) {
	cliTestWorkingDirectoryMu.Lock()
	defer cliTestWorkingDirectoryMu.Unlock()
	outside := t.TempDir()
	victim := filepath.Join(outside, "profile")
	link := func(t *testing.T, target, name string) {
		t.Helper()
		if err := os.MkdirAll(filepath.Dir(name), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink(target, name); err != nil {
			t.Fatal(err)
		}
	}
	t.Run("protected path components", func(t *testing.T) {
		t.Chdir(t.TempDir())
		for _, path := range []string{"vendor/project/.git/notes", "vendor/.GiT"} {
			if _, err := instructionWritePath(path); err == nil || !strings.Contains(err.Error(), ".git") {
				t.Fatalf("destination %q: want refusal for Git metadata, got %v", path, err)
			}
		}
	})
	t.Run("parent traversal requires a directory", func(t *testing.T) {
		t.Chdir(t.TempDir())
		if err := os.WriteFile("guide.txt", []byte("instructions"), 0o644); err != nil {
			t.Fatal(err)
		}
		for _, path := range []string{"guide.txt/../AGENTS.md", "missing/../AGENTS.md", "guide.txt/."} {
			if dest, err := instructionWritePath(path); err == nil {
				t.Fatalf("invalid destination %q resolved to %q", path, dest)
			}
		}
	})
	t.Run("parent after an internal link", func(t *testing.T) {
		t.Chdir(t.TempDir())
		if err := os.MkdirAll("docs/project", 0o755); err != nil {
			t.Fatal(err)
		}
		link(t, "docs/project", "guide")
		destination, err := instructionWritePath("guide/notes.md")
		wantNotes, errAbs := filepath.Abs(filepath.Join("docs", "project", "notes.md"))
		if err != nil || errAbs != nil || destination != wantNotes {
			t.Fatalf("forward-slash path through a directory link = %q, want %q (%v, %v)", destination, wantNotes, err, errAbs)
		}
		destination, err = instructionWritePath("guide/../AGENTS.md")
		root, rootErr := filepath.EvalSymlinks(".")
		if rootErr != nil {
			t.Fatal(rootErr)
		}
		want, errAbs := filepath.Abs(filepath.Join(root, "docs", "AGENTS.md"))
		if err != nil || errAbs != nil || destination != want {
			t.Fatalf("resolved destination = %q, want %q (%v, %v)", destination, want, err, errAbs)
		}
	})
	t.Run("explicit absolute path follows the requested parent", func(t *testing.T) {
		root := t.TempDir()
		if err := os.MkdirAll(filepath.Join(root, "docs", "project"), 0o755); err != nil {
			t.Fatal(err)
		}
		link(t, "docs/project", filepath.Join(root, "guide"))
		if err := upsertMarkedBlock(root+"/guide/../AGENTS.md", "guide"); err != nil {
			t.Fatal(err)
		}
		body, err := os.ReadFile(filepath.Join(root, "docs", "AGENTS.md"))
		if err != nil || string(body) != "guide\n" {
			t.Fatalf("explicit instruction destination = %q, %v", body, err)
		}
	})
	// What `readyci agent setup` installs, without the health report it prints afterwards.
	install := func(agentsFile string, claude, agentsMD bool) error {
		_, err := captureStdoutForCLITest(t, func() error { return installAgentInstructions("all", agentsFile, claude, agentsMD) })
		return err
	}
	for name, test := range map[string]struct {
		arrange  func(t *testing.T)
		agentsMD bool
		refusal  string
	}{
		"skill directory outside": {
			arrange: func(t *testing.T) { link(t, outside, ".claude") },
			refusal: "refusing to write .claude/skills/readyci-verify/SKILL.md: a symbolic link leads it outside the working directory",
		},
		"skill references outside": {
			arrange: func(t *testing.T) { link(t, outside, ".agents/skills/readyci-verify/references") },
			refusal: "refusing to write .agents/skills/readyci-verify/references/setup.md: a symbolic link leads it outside",
		},
		"skill file outside": {
			arrange: func(t *testing.T) { link(t, victim, filepath.Join(".agents", "skills", "readyci-verify", "SKILL.md")) },
			refusal: "refusing to write .agents/skills/readyci-verify/SKILL.md: a symbolic link leads it outside",
		},
		"instruction file outside": {
			arrange:  func(t *testing.T) { link(t, victim, "AGENTS.md") },
			agentsMD: true,
			refusal:  "refusing to write AGENTS.md: a symbolic link leads it outside",
		},
		"link to a file that does not exist yet": {
			arrange:  func(t *testing.T) { link(t, filepath.Join(outside, "created"), "AGENTS.md") },
			agentsMD: true,
			refusal:  "AGENTS.md is a symbolic link that does not resolve",
		},
		"link out through a link that stays in": {
			arrange: func(t *testing.T) {
				link(t, outside, filepath.Join("vendor", "elsewhere"))
				link(t, filepath.Join("vendor", "elsewhere"), ".claude")
			},
			refusal: "refusing to write .claude/skills/readyci-verify/SKILL.md: a symbolic link leads it outside",
		},
		"repository metadata": {
			arrange: func(t *testing.T) {
				if err := os.MkdirAll(".git", 0o755); err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(filepath.Join(".git", "config"), []byte("[core]\n"), 0o644); err != nil {
					t.Fatal(err)
				}
				link(t, filepath.Join(".git", "config"), "AGENTS.md")
			},
			agentsMD: true,
			refusal:  "refusing to write AGENTS.md: a symbolic link leads it into .git",
		},
		"repository metadata with mixed case": {
			arrange: func(t *testing.T) {
				if err := os.Mkdir(".GiT", 0o755); err != nil {
					t.Fatal(err)
				}
				link(t, ".GiT", ".claude")
			},
			refusal: "a symbolic link leads it into .git",
		},
	} {
		t.Run(name, func(t *testing.T) {
			if err := os.WriteFile(victim, []byte("export KEEP=1\n"), 0o600); err != nil {
				t.Fatal(err)
			}
			t.Chdir(t.TempDir())
			test.arrange(t)
			err := install("AGENTS.md", true, test.agentsMD)
			if err == nil || !strings.Contains(err.Error(), test.refusal) {
				t.Fatalf("install error = %v, want %q", err, test.refusal)
			}
			// Nothing was written or created through the link.
			entries, readErr := os.ReadDir(outside)
			if readErr != nil || len(entries) != 1 || entries[0].Name() != "profile" {
				t.Fatalf("outside directory changed: %v %v", entries, readErr)
			}
			if data, readErr := os.ReadFile(victim); readErr != nil || string(data) != "export KEEP=1\n" {
				t.Fatalf("file outside the repository was rewritten: %q %v", data, readErr)
			}
			if data, readErr := os.ReadFile(filepath.Join(".git", "config")); readErr == nil && string(data) != "[core]\n" {
				t.Fatalf(".git/config was rewritten: %q", data)
			}
		})
	}

	// Links that stay inside the repository are how projects share one file between agents, and still work.
	t.Run("links inside the repository", func(t *testing.T) {
		t.Chdir(t.TempDir())
		if err := os.WriteFile("CLAUDE.md", []byte("# Project\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		link(t, "CLAUDE.md", "AGENTS.md")
		link(t, filepath.Join("..", ".agents", "skills"), filepath.Join(".claude", "skills"))
		if err := install("AGENTS.md", true, true); err != nil {
			t.Fatalf("install through links inside the repository: %v", err)
		}
		shared, err := os.ReadFile("CLAUDE.md")
		if err != nil || !strings.Contains(string(shared), agentInstructionsStart) || !strings.HasPrefix(string(shared), "# Project\n") {
			t.Fatalf("CLAUDE.md = %q %v", shared, err)
		}
		if info, err := os.Lstat("AGENTS.md"); err != nil || info.Mode()&os.ModeSymlink == 0 {
			t.Fatalf("AGENTS.md is no longer the project's link: %v", err)
		}
		skill, err := os.ReadFile(filepath.Join(".agents", "skills", "readyci-verify", "SKILL.md"))
		if err != nil || !strings.Contains(string(skill), "name: readyci-verify") {
			t.Fatalf("shared skill = %v", err)
		}
	})

	// A destination the caller writes as outside the directory is their choice, link or not.
	t.Run("explicit path outside", func(t *testing.T) {
		parent := t.TempDir()
		repo := filepath.Join(parent, "repo")
		if err := os.Mkdir(repo, 0o755); err != nil {
			t.Fatal(err)
		}
		t.Chdir(repo)
		for _, path := range []string{filepath.Join("..", "AGENTS.md"), filepath.Join(parent, "absolute.md")} {
			if err := install(path, false, true); err != nil {
				t.Fatalf("install to %s: %v", path, err)
			}
			if data, err := os.ReadFile(path); err != nil || !strings.Contains(string(data), agentInstructionsStart) {
				t.Fatalf("%s = %v", path, err)
			}
		}
	})
}

func TestAgentSetupBeforeConfiguration(t *testing.T) {
	for name, files := range map[string]map[string]string{
		"python":         {"test_sample.py": "def test_sample(): pass\n"},
		"delegated node": {"package.json": `{"scripts":{"test":"npm run suite"}}`},
		"inferable go":   {"go.mod": "module example.com/fixture\n"},
	} {
		t.Run(name, func(t *testing.T) {
			t.Chdir(t.TempDir())
			t.Setenv("READYCI_CONFIG_DIR", t.TempDir())
			t.Setenv("READYCI_API_TOKEN", "")
			t.Setenv("READYCI_PROJECT_ID", "")
			for file, data := range files {
				writeFileForRepoMapTest(t, file, data)
			}
			output, err := captureStdoutForCLITest(t, func() error { return agentSetupCommand(nil) })
			if err != nil {
				t.Fatalf("%v\n%s", err, output)
			}
			requireCLITestOutputContains(t, output, "readyci-verify", "READYCI_API_TOKEN", "READYCI_PROJECT_ID", "Set up Ready CI")
			if strings.Contains(output, "readyci verify --") {
				t.Fatal("suggested verification before setup")
			}
			if _, err := os.Lstat(".readyci.yml"); !os.IsNotExist(err) {
				t.Fatal("installer created project configuration")
			}
			report := buildAgentInstructionsDoctorReport("AGENTS.md")
			if report.Status != "ok" {
				t.Fatalf("missing configuration blocked installation: %+v", report)
			}
			for _, c := range report.Checks {
				if c.Name == "readyci_config" && c.Status == "warn" {
					return
				}
			}
			t.Fatal("doctor did not distinguish missing configuration")
		})
	}
}
