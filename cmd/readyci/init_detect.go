package main

import (
	"path/filepath"
	"strings"

	"github.com/DeanStr/readyci-cli/pkg/config"
)

type detectedCheck struct {
	Name                string
	Runtimes            []string
	RuntimeRequirements map[string]string
	Unresolved          []setupUnresolvedItem
	RustTargetPaths     []string
	Command             string
	Steps               []config.StepConfig
	Prepare             []string
	Services            []string
	Changes             string
	Timeout             string
	Docker              bool
	Network             string
	ConcurrencyGroup    string
	ConcurrencyLimit    int
	KeepFailed          bool
	// ImportedFrom is set for checks generated from an import candidate.
	ImportedFrom *config.CheckImportConfig
}

type detectedService struct {
	Name     string
	Type     string
	Version  string
	Env      map[string]string
	Health   config.ServiceHealthConfig
	LogPaths []string
}

func detectedProjectTemplateWithProfile(cwd, projectID, image string, profile string) string {
	return detectedProjectTemplateWithProfileOptions(cwd, projectID, image, profile, false)
}

func detectedProjectTemplateWithProfileOptions(cwd, projectID, image string, profile string, includeStandardHelpers bool) string {
	template, ok := basicDetectedProjectTemplate(cwd, projectID, image, profile, includeStandardHelpers)
	if ok {
		return template
	}
	return remoteCIProjectTemplate(projectID, image)
}

func basicDetectedProjectTemplate(cwd, projectID, image, profile string, includeStandardHelpers bool) (string, bool) {
	makeMap, err := setupRootMake(cwd)
	if err != nil {
		return "", false
	}
	proposal, err := renderRootProjectTemplate(cwd, projectID, image, profile, includeStandardHelpers, makeMap)
	return proposal.template, err == nil && proposal.template != ""
}

type setupRootProposal struct {
	template string
	items    []setupUnresolvedItem
}

func renderRootProjectTemplate(cwd, projectID, image, profile string, includeStandardHelpers bool, makeMap repoMakeMap) (setupRootProposal, error) {
	var checks []detectedCheck
	var affectedRules []config.AffectedRule
	var signals []string
	used := map[string]bool{}

	if fileExists(filepath.Join(cwd, "go.mod")) {
		checkName := uniqueCheckName("go", used)
		checks = append(checks, detectedCheck{
			Name:    checkName,
			Command: "go test ./...",
			Timeout: "20m",
		})
		affectedRules = appendDetectedAffectedRule(affectedRules, checkName, "go.mod", "go.sum", "**/*.go")
		signals = append(signals, "go.mod -> go test ./...")
	}
	if fileExists(filepath.Join(cwd, "Cargo.toml")) {
		checkName := uniqueCheckName("rust", used)
		checks = append(checks, detectedCheck{
			Name:    checkName,
			Command: "cargo test --workspace --all-targets",
			Timeout: "20m",
		})
		affectedRules = appendDetectedAffectedRule(affectedRules, checkName, "Cargo.toml", "Cargo.lock", "rust-toolchain", "rust-toolchain.toml", ".cargo/**", "**/*.rs")
		signals = append(signals, "Cargo.toml -> cargo test --workspace --all-targets")
	}
	script, nodeUndetermined := detectedNodeScript(cwd)
	if script != "" {
		command := nodeCheckCommand(cwd, script)
		checkName := uniqueCheckName("node", used)
		checks = append(checks, detectedCheck{
			Name:    checkName,
			Command: command,
			Timeout: "20m",
		})
		affectedRules = appendDetectedAffectedRule(affectedRules, checkName,
			"package.json",
			"package-lock.json",
			"pnpm-lock.yaml",
			"yarn.lock",
			"npm-shrinkwrap.json",
			"tsconfig*.json",
			"vite.config.*",
			"vitest.config.*",
			"playwright.config.*",
			"src/**",
			"public/**",
			"types/**",
			"app/**",
			"apps/**",
			"frontend/**",
			"packages/**",
			"services/**",
			"web/**",
		)
		signals = append(signals, "package.json scripts -> "+command)
	}
	for _, candidate := range []struct{ target, check, changes string }{
		{"check", "ci", ""}, {"check-ci", "ci", ""}, {"test", "test", ""}, {"check-touched", "affected", "working"}, {"web-check", "web", ""},
	} {
		if target, ok := makeMapTarget(makeMap, candidate.target); ok {
			checkName := uniqueCheckName(candidate.check, used)
			command := makeTargetCommand(target)
			checks = append(checks, detectedCheck{Name: checkName, Command: command, Changes: candidate.changes, Timeout: "20m"})
			affectedRules = appendDetectedAffectedRule(affectedRules, checkName, "**")
			signals = append(signals, "Makefile "+candidate.target+" target -> "+command)
		}
	}
	if len(checks) == 0 {
		if nodeUndetermined != "" {
			return setupRootProposal{}, cliConfigError("configuration required: "+nodeUndetermined+". Specify the test command in .readyci.yml", nil)
		}
		return setupRootProposal{}, nil
	}
	unmatchedChecks := make(config.CommandList, 0, len(checks))
	for _, check := range checks {
		unmatchedChecks = append(unmatchedChecks, check.Name)
	}
	if includeStandardHelpers {
		shellCheckName := uniqueCheckName("shell-syntax", used)
		opsCheckName := uniqueCheckName("ops-config", used)
		checks = append(checks,
			detectedCheck{
				Name:    shellCheckName,
				Command: "scripts/readyci-check-shell-syntax.sh",
				Timeout: "10m",
			},
			detectedCheck{
				Name:    opsCheckName,
				Command: "scripts/readyci-check-ops-config.sh",
				Timeout: "10m",
			},
		)
		affectedRules = appendDetectedAffectedRule(affectedRules, shellCheckName, "**/*.sh", "scripts/git-hooks/**")
		affectedRules = appendDetectedAffectedRule(affectedRules, opsCheckName,
			".github/workflows/**",
			"deploy/**",
			"ops/**",
			"infra/**",
			"docker-compose*.yml",
			"docker-compose*.yaml",
			"compose.yml",
			"compose.yaml",
			"Caddyfile",
		)
		signals = append(signals, "setup helpers -> shell-syntax and ops-config")
	}
	var items []setupUnresolvedItem
	if nodeUndetermined != "" {
		// The other entrypoints are still proposed. The item belongs to no
		// check, so it stays in the review whichever check is selected.
		item := setupUnresolvedItem{
			Kind: setupUnresolvedTestScopeUndetermined, Subject: "node", Source: "package.json",
			Detail: nodeUndetermined + ", so no Node check is proposed and the detected checks do not run the Node tests. Write their command as a check in .readyci.yml.",
		}
		items = append(items, item)
		signals = append(signals, item.Note())
	}
	for i := range checks {
		checks[i] = setupPrepareDetectedCheck(cwd, checks[i])
		items = append(items, checks[i].Unresolved...)
	}

	return setupRootProposal{template: renderDetectedProjectTemplate(projectID, image, profile, checks, affectedRules, signals, unmatchedChecks), items: items}, nil
}

func appendDetectedAffectedRule(rules []config.AffectedRule, check string, paths ...string) []config.AffectedRule {
	if strings.TrimSpace(check) == "" || len(paths) == 0 {
		return rules
	}
	return append(rules, config.AffectedRule{
		Paths:  paths,
		Checks: config.CommandList{check},
	})
}

func makeMapTarget(makeMap repoMakeMap, target string) (repoMakeTarget, bool) {
	// Root defaults must not select a bundled dependency or another component.
	// Preserve Make's normal file precedence while retaining the exact file in
	// the generated command. Nested entrypoints remain explicit import choices.
	for _, file := range []string{"GNUmakefile", "makefile", "Makefile"} {
		for _, candidate := range makeMap.Targets {
			if candidate.Path == file && candidate.Name == target && !candidate.Conditional {
				return candidate, true
			}
		}
	}
	return repoMakeTarget{}, false
}

func makeTargetCommand(target repoMakeTarget) string {
	dir := makeDirForPath(target.Path)
	command := "make -f " + shellQuoteArg(filepath.Base(target.Path)) + " -- " + shellQuoteArg(target.Name)
	if dir == "" {
		return command
	}
	return "make -C " + shellQuoteArg(dir) + " -f " + shellQuoteArg(filepath.Base(target.Path)) + " -- " + shellQuoteArg(target.Name)
}
