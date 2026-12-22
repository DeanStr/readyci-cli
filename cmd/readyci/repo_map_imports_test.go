package main

import (
	"context"
	"path/filepath"
	"testing"

	"github.com/DeanStr/readyci-cli/pkg/config"
)

func TestRepoMapParsesMultilineGitHubActionsMakeCommands(t *testing.T) {
	repo := chdirCLITestRepo(t, "repo-map-gha-multiline-make")
	writeFileForRepoMapTest(t, filepath.Join(repo, "Makefile"), `
check-ci:
	@echo ci
lint:
	@echo lint
`)
	writeFileForRepoMapTest(t, filepath.Join(repo, ".github", "workflows", "ci.yml"), `
name: ci
on: [push]
jobs:
  check:
    runs-on: ubuntu-latest
    steps:
      - run: |
          echo setup
          make missing-check
      - run: |
          make check-ci
          make lint
`)
	writeFileForRepoMapTest(t, filepath.Join(repo, ".readyci.yml"), `
project_id: airline
checks:
  ci:
    command: make check-ci
`)
	cfg, configPath, err := config.LoadProjectConfig(repo)
	if err != nil {
		t.Fatalf("load config: %v", err)
	}
	report := buildRepoMapReport(context.Background(), repo, cfg, configPath)
	if len(report.UndefinedMake) != 1 || report.UndefinedMake[0].Target != "missing-check" {
		t.Fatalf("undefined make = %+v, want only missing-check from multiline workflow block", report.UndefinedMake)
	}
}

func TestRepoMapIgnoresGitHubActionsMakeRedirections(t *testing.T) {
	repo := chdirCLITestRepo(t, "repo-map-gha-make-redirection")
	writeFileForRepoMapTest(t, filepath.Join(repo, "Makefile"), `
check-ci:
	@echo ci
lint:
	@echo lint
`)
	writeFileForRepoMapTest(t, filepath.Join(repo, ".github", "workflows", "ci.yml"), `
name: ci
on: [push]
jobs:
  check:
    runs-on: ubuntu-latest
    steps:
      - run: make check-ci > ci.log
      - run: make lint 2>&1
`)
	writeFileForRepoMapTest(t, filepath.Join(repo, ".readyci.yml"), `
project_id: airline
checks:
  ci:
    command: make check-ci
`)
	cfg, configPath, err := config.LoadProjectConfig(repo)
	if err != nil {
		t.Fatalf("load config: %v", err)
	}
	report := buildRepoMapReport(context.Background(), repo, cfg, configPath)
	if len(report.UndefinedMake) != 0 {
		t.Fatalf("undefined make = %+v, redirection operands should not be Make targets", report.UndefinedMake)
	}
}

func TestRepoMapParsesGitHubActionsCommentsAndBackgroundMake(t *testing.T) {
	repo := chdirCLITestRepo(t, "repo-map-gha-comments-background")
	writeFileForRepoMapTest(t, filepath.Join(repo, "Makefile"), `
serve:
	@echo serve
test:
	@echo test
`)
	writeFileForRepoMapTest(t, filepath.Join(repo, ".github", "workflows", "ci.yml"), `
name: ci
on: [push]
jobs:
  check:
    runs-on: ubuntu-latest
    steps:
      - run: |
          # setup before stale check
          make missing-check
      - run: make serve & make test
`)
	writeFileForRepoMapTest(t, filepath.Join(repo, ".readyci.yml"), `
project_id: airline
checks:
  ci:
    command: make test
`)
	cfg, configPath, err := config.LoadProjectConfig(repo)
	if err != nil {
		t.Fatalf("load config: %v", err)
	}
	report := buildRepoMapReport(context.Background(), repo, cfg, configPath)
	if len(report.UndefinedMake) != 1 || report.UndefinedMake[0].Target != "missing-check" {
		t.Fatalf("undefined make = %+v, want only missing-check after workflow comment", report.UndefinedMake)
	}
}

func TestRepoMapParsesGitHubActionsReadyCILineContinuations(t *testing.T) {
	repo := chdirCLITestRepo(t, "repo-map-gha-readyci-continuation")
	writeFileForRepoMapTest(t, filepath.Join(repo, ".github", "workflows", "ci.yml"), `
name: ci
on: [push]
jobs:
  check:
    runs-on: ubuntu-latest
    steps:
      - run: |
          readyci check --region fsn1 \
            old-db
`)
	writeFileForRepoMapTest(t, filepath.Join(repo, ".readyci.yml"), `
project_id: airline
checks:
  ci:
    command: make check-ci
`)
	cfg, configPath, err := config.LoadProjectConfig(repo)
	if err != nil {
		t.Fatalf("load config: %v", err)
	}
	report := buildRepoMapReport(context.Background(), repo, cfg, configPath)
	if len(report.UndefinedChecks) != 1 || report.UndefinedChecks[0].Check != "old-db" {
		t.Fatalf("undefined checks = %+v, want old-db from continued workflow command", report.UndefinedChecks)
	}
}

func TestRepoMapReadsGitHubActionsBlockRunCommands(t *testing.T) {
	repo := chdirCLITestRepo(t, "repo-map-gha-block-run")
	writeFileForRepoMapTest(t, filepath.Join(repo, "Makefile"), `
check-ci:
	@echo ci
`)
	writeFileForRepoMapTest(t, filepath.Join(repo, ".github", "workflows", "ci.yml"), `
name: ci
on: [push]
jobs:
  check-ci:
    runs-on: ubuntu-latest
    steps:
      - run: |
          echo setup
          readyci check ci
`)
	writeFileForRepoMapTest(t, filepath.Join(repo, ".readyci.yml"), `
project_id: airline
checks:
  ci:
    command: make check-ci
`)
	cfg, configPath, err := config.LoadProjectConfig(repo)
	if err != nil {
		t.Fatalf("load config: %v", err)
	}
	report := buildRepoMapReport(context.Background(), repo, cfg, configPath)
	found := false
	for _, ref := range report.CheckReferences {
		if ref.Source == "github-actions" && ref.Check == "ci" {
			found = true
		}
	}
	if !found {
		t.Fatalf("check references = %+v, want github-actions readyci check ci from block run", report.CheckReferences)
	}
}

func TestRepoMapReportsGitHubActionsCheckReferenceWorkflowLines(t *testing.T) {
	repo := chdirCLITestRepo(t, "repo-map-gha-reference-lines")
	workflow := `
name: ci
on: [push]
jobs:
  inline:
    runs-on: ubuntu-latest
    steps:
      - run: readyci check old-inline
  block:
    runs-on: ubuntu-latest
    steps:
      - run: |
          echo setup
          readyci check old-block
`
	writeFileForRepoMapTest(t, filepath.Join(repo, ".github", "workflows", "ci.yml"), workflow)
	writeFileForRepoMapTest(t, filepath.Join(repo, ".readyci.yml"), `
project_id: airline
checks:
  ci:
    command: make check-ci
`)
	cfg, configPath, err := config.LoadProjectConfig(repo)
	if err != nil {
		t.Fatalf("load config: %v", err)
	}
	report := buildRepoMapReport(context.Background(), repo, cfg, configPath)
	lines := map[string]int{}
	for _, undefined := range report.UndefinedChecks {
		for _, ref := range undefined.References {
			lines[undefined.Check] = ref.Line
		}
	}
	if lines["old-inline"] != lineContaining(workflow, "readyci check old-inline") {
		t.Fatalf("old-inline line = %d, want workflow line %d; refs=%+v", lines["old-inline"], lineContaining(workflow, "readyci check old-inline"), report.UndefinedChecks)
	}
	if lines["old-block"] != lineContaining(workflow, "readyci check old-block") {
		t.Fatalf("old-block line = %d, want workflow line %d; refs=%+v", lines["old-block"], lineContaining(workflow, "readyci check old-block"), report.UndefinedChecks)
	}
}

func TestRepoMapIgnoresCommentedReadyCICommands(t *testing.T) {
	repo := chdirCLITestRepo(t, "repo-map-comments")
	writeFileForRepoMapTest(t, filepath.Join(repo, "Makefile"), `
check-ci:
	@echo ci

# readyci check old-db
`)
	writeFileForRepoMapTest(t, filepath.Join(repo, ".github", "workflows", "ci.yml"), `
name: ci
on: [push]
jobs:
  check-ci:
    runs-on: ubuntu-latest
    steps:
      - run: |
          # readyci check old-db
          readyci check ci
`)
	writeFileForRepoMapTest(t, filepath.Join(repo, ".readyci.yml"), `
project_id: airline
checks:
  ci:
    command: make check-ci
`)
	cfg, configPath, err := config.LoadProjectConfig(repo)
	if err != nil {
		t.Fatalf("load config: %v", err)
	}
	report := buildRepoMapReport(context.Background(), repo, cfg, configPath)
	for _, undefined := range report.UndefinedChecks {
		if undefined.Check == "old-db" {
			t.Fatalf("undefined checks = %+v, should ignore commented commands", report.UndefinedChecks)
		}
	}
}

func TestRepoMapIgnoresCommentedGitHubActionsRunSteps(t *testing.T) {
	repo := chdirCLITestRepo(t, "repo-map-commented-gha-run")
	writeFileForRepoMapTest(t, filepath.Join(repo, ".github", "workflows", "ci.yml"), `
name: ci
on: [push]
jobs:
  check-ci:
    runs-on: ubuntu-latest
    steps:
      # - run: readyci check old-db
      - run: readyci check ci
`)
	writeFileForRepoMapTest(t, filepath.Join(repo, ".readyci.yml"), `
project_id: airline
checks:
  ci:
    command: make check-ci
`)
	cfg, configPath, err := config.LoadProjectConfig(repo)
	if err != nil {
		t.Fatalf("load config: %v", err)
	}
	report := buildRepoMapReport(context.Background(), repo, cfg, configPath)
	for _, undefined := range report.UndefinedChecks {
		if undefined.Check == "old-db" {
			t.Fatalf("undefined checks = %+v, should ignore commented workflow run step", report.UndefinedChecks)
		}
	}
}

func TestRepoMapIgnoresGitHubActionsExpressions(t *testing.T) {
	repo := chdirCLITestRepo(t, "repo-map-gha-expressions")
	writeFileForRepoMapTest(t, filepath.Join(repo, ".github", "workflows", "ci.yml"), `
name: ci
on: [push]
jobs:
  check:
    strategy:
      matrix:
        check: [ci]
        target: [check-ci]
        dir: [cli]
    runs-on: ubuntu-latest
    steps:
      - run: readyci check ${{ matrix.check }}
      - run: make ${{ matrix.target }}
      - run: make -C ${{ matrix.dir }} check
      - run: readyci check ${{ inputs.check }}
      - run: make ${{ inputs.target }}
      - run: make -C ${{ vars.dir }} check
`)
	writeFileForRepoMapTest(t, filepath.Join(repo, ".readyci.yml"), `
project_id: airline
checks:
  ci:
    command: make check-ci
`)
	cfg, configPath, err := config.LoadProjectConfig(repo)
	if err != nil {
		t.Fatalf("load config: %v", err)
	}
	report := buildRepoMapReport(context.Background(), repo, cfg, configPath)
	if len(report.UndefinedChecks) != 0 {
		t.Fatalf("undefined checks = %+v, want no check from a command that holds an expression", report.UndefinedChecks)
	}
	if len(report.UndefinedMake) != 0 {
		t.Fatalf("undefined make = %+v, want no reference from a command that holds an expression", report.UndefinedMake)
	}
}
