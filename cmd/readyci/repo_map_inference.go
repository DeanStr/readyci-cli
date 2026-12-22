package main

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"github.com/DeanStr/readyci-cli/pkg/config"
)

func scanRepoCargo(ctx context.Context, cwd string) *repoCargoMap {
	if !fileExists(filepath.Join(cwd, "Cargo.toml")) {
		return nil
	}
	cargoCtx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	report, err := buildCargoAffectedReport(cargoCtx, cwd, "rust-")
	if err != nil || len(report.Packages) == 0 {
		return nil
	}
	out := repoCargoMap{WorkspaceRoot: report.WorkspaceRoot}
	for _, pkg := range report.Packages {
		out.Packages = append(out.Packages, repoCargoPackageMap{
			Name:       pkg.Name,
			Path:       pkg.Path,
			Check:      pkg.Check,
			Dependents: append([]string(nil), pkg.Dependents...),
		})
	}
	for _, rule := range report.Rules {
		out.Rules = append(out.Rules, repoCargoRuleMap{
			Paths:  append([]string(nil), rule.Paths...),
			Checks: append([]string(nil), rule.Checks...),
		})
	}
	return &out
}

func scanRepoGoModules(cwd string) []repoGoModuleMap {
	modules := detectGoModules(cwd)
	out := make([]repoGoModuleMap, 0, len(modules))
	for _, module := range modules {
		out = append(out, repoGoModuleMap{Path: displayRel(module)})
	}
	return out
}

func scanRepoNodePackages(cwd string) []repoNodePackageMap {
	var out []repoNodePackageMap
	for _, pkg := range detectNodePackages(cwd) {
		raw := pkg.manifest
		packageManager := strings.TrimSpace(pkg.PackageManager)
		if packageManager == "" {
			packageManager = strings.TrimSpace(pkg.Manager)
		}
		scripts := sortedStringMapKeys(raw.Scripts)
		contracts := make([]string, 0)
		for _, name := range scripts {
			command := strings.ToLower(raw.Scripts[name])
			if strings.Contains(name, "contract") || strings.Contains(command, "openapi") {
				contracts = append(contracts, name)
			}
		}
		out = append(out, repoNodePackageMap{
			Path:            displayRel(pkg.Rel),
			PackageManager:  packageManager,
			Lockfile:        pkg.LockfileRel,
			PreferredScript: pkg.ScriptName,
			Scripts:         scripts,
			ContractScripts: contracts,
			HasVite:         isLikelyVitePackage(pkg),
			HasReact:        packageUses(raw, "react"),
			HasPlaywright:   pkg.HasPlaywright,
		})
	}
	return out
}

func scanRepoOpenAPI(cwd string, nodes []repoNodePackageMap, cfg config.ProjectConfig) []repoOpenAPIMap {
	var sources []string
	for _, rel := range []string{"docs/api/openapi.yaml", "docs/api/openapi.yml", "openapi.yaml", "openapi.yml"} {
		if fileExists(filepath.Join(cwd, filepath.FromSlash(rel))) {
			sources = append(sources, rel)
		}
	}
	var out []repoOpenAPIMap
	for _, source := range sources {
		item := repoOpenAPIMap{Source: source}
		for _, node := range nodes {
			if len(node.ContractScripts) > 0 {
				item.GeneratedConsumers = appendUniqueString(item.GeneratedConsumers, node.Path)
			}
		}
		for _, name := range sortedCheckNames(cfg.Checks) {
			lowerName := strings.ToLower(name)
			lowerCommand := strings.ToLower(cfg.Checks[name].Command)
			if strings.Contains(lowerName, "spec") || strings.Contains(lowerName, "contract") || strings.Contains(lowerCommand, "openapi") || strings.Contains(lowerCommand, "spectral") {
				item.CheckCandidates = appendUniqueString(item.CheckCandidates, name)
			}
		}
		out = append(out, item)
	}
	return out
}

func scanRepoOpsPaths(cwd string) []string {
	var out []string
	for _, rel := range []string{"deploy", "ops", "infra", ".github/workflows"} {
		if info, err := os.Stat(filepath.Join(cwd, filepath.FromSlash(rel))); err == nil && info.IsDir() {
			out = appendUniqueString(out, rel)
		}
	}
	for _, pattern := range []string{"Dockerfile", "docker-compose*.yml", "docker-compose*.yaml", "compose.yml", "compose.yaml", "Caddyfile"} {
		matches, err := filepath.Glob(filepath.Join(cwd, filepath.FromSlash(pattern)))
		if err != nil {
			continue
		}
		for _, match := range matches {
			if info, statErr := os.Stat(match); statErr == nil && !info.IsDir() {
				out = appendUniqueString(out, relPath(cwd, match))
			}
		}
	}
	sort.Strings(out)
	return out
}

func scanRepoShellPaths(cwd string) []string {
	var out []string
	_ = filepath.WalkDir(cwd, func(path string, entry os.DirEntry, err error) error {
		if err != nil || path == cwd {
			return nil
		}
		if entry.IsDir() {
			switch entry.Name() {
			case ".git", "node_modules", "target", "dist", "coverage", "vendor":
				return filepath.SkipDir
			}
			return nil
		}
		rel := relPath(cwd, path)
		rel = filepath.ToSlash(rel)
		if strings.HasSuffix(rel, ".sh") || strings.HasPrefix(rel, "scripts/git-hooks/") {
			out = appendUniqueString(out, rel)
			if len(out) >= 50 {
				return filepath.SkipAll
			}
		}
		return nil
	})
	sort.Strings(out)
	return out
}

// timeout consumes its options and one duration before the executable.
func timeoutCommand(args []shellWord) []shellWord {
	for len(args) > 0 && !args[0].Dynamic && strings.HasPrefix(args[0].Text, "-") {
		option := args[0].Text
		args = args[1:]
		if option == "--" {
			break
		}
		switch option {
		case "-s", "--signal", "-k", "--kill-after":
			if len(args) == 0 {
				return nil
			}
			args = args[1:]
		}
	}
	if len(args) == 0 {
		return nil
	}
	return args[1:]
}

// Why a step that publishes is refused instead of left out.
const ()

func repoSignalsFromMap(report repoMapReport) []repoMapSignal {
	var signals []repoMapSignal
	add := func(kind, path string, confidence float64, evidence ...string) {
		signals = append(signals, repoMapSignal{Kind: kind, Path: path, Confidence: confidence, Evidence: uniqueStrings(evidence)})
	}
	if len(report.Make.Targets) > 0 {
		add("make-wrappers", "Makefile", 0.83, fmt.Sprintf("%d target(s)", len(report.Make.Targets)))
	}
	if len(report.GitHubActions.Workflows) > 0 {
		add("github-actions", ".github/workflows", 0.78, fmt.Sprintf("%d workflow(s)", len(report.GitHubActions.Workflows)))
	}
	if report.Cargo != nil {
		add("cargo-workspace", "Cargo.toml", 0.9, fmt.Sprintf("%d package(s)", len(report.Cargo.Packages)))
	}
	for _, module := range report.GoModules {
		add("go-module", module.Path, 0.78, relJoin(module.Path, "go.mod"))
	}
	for _, node := range report.NodePackages {
		add("node-package", node.Path, 0.82, "script="+node.PreferredScript)
	}
	for _, openapi := range report.OpenAPI {
		add("openapi-spec", openapi.Source, 0.86, openapi.GeneratedConsumers...)
	}
	for _, opsPath := range report.OpsPaths {
		add("ops-path", opsPath, 0.72, opsPath)
	}
	for _, shellPath := range report.ShellPaths {
		add("shell-script", shellPath, 0.72, shellPath)
	}
	return signals
}

func undefinedRepoChecks(cfg config.ProjectConfig, refs []repoCheckReference) []repoUndefinedCheck {
	byCheck := map[string][]repoCheckReference{}
	for _, ref := range refs {
		check := strings.TrimSpace(ref.Check)
		if ref.Archive || check == "" || isDynamicCheckReference(check) {
			continue
		}
		if _, ok := cfg.Checks[check]; ok {
			continue
		}
		byCheck[check] = append(byCheck[check], ref)
	}
	var out []repoUndefinedCheck
	for check, refs := range byCheck {
		out = append(out, repoUndefinedCheck{Check: check, References: refs})
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Check < out[j].Check })
	return out
}

func undefinedRepoMakeTargets(makeMap repoMakeMap, refs []repoMakeReference) []repoUndefinedMake {
	defined := map[string]bool{}
	for _, target := range makeMap.Targets {
		defined[makeTargetKey(makeDirForPath(target.Path), target.Name)] = true
	}
	byTarget := map[string][]repoMakeReference{}
	for _, ref := range refs {
		if ref.Archive || ref.Target == "" || defined[makeTargetKey(ref.Dir, ref.Target)] {
			continue
		}
		key := makeTargetKey(ref.Dir, ref.Target)
		byTarget[key] = append(byTarget[key], ref)
	}
	var out []repoUndefinedMake
	for _, refs := range byTarget {
		target := refs[0].Target
		if refs[0].Dir != "" {
			target = refs[0].Dir + ":" + target
		}
		out = append(out, repoUndefinedMake{Target: target, References: refs})
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Target < out[j].Target })
	return out
}

func unreferencedRepoChecks(cfg config.ProjectConfig, configPath string, refs []repoCheckReference) []string {
	cfg = repoMapUsageConfig(cfg, configPath)
	used := map[string]bool{}
	for _, ref := range refs {
		if ref.Archive {
			continue
		}
		used[ref.Check] = true
	}
	for _, rule := range cfg.Affected.Rules {
		for _, check := range rule.Checks {
			used[check] = true
		}
	}
	for _, check := range cfg.Affected.UnmatchedChecks {
		used[check] = true
	}
	for _, test := range cfg.Affected.Tests {
		for _, check := range test.Checks {
			used[check] = true
		}
	}
	for parent, children := range cfg.Affected.Subsumes {
		used[parent] = true
		for _, child := range children {
			used[child] = true
		}
	}
	var out []string
	for _, name := range sortedCheckNames(cfg.Checks) {
		if !used[name] {
			out = append(out, name)
		}
	}
	return out
}

func repoMapUsageConfig(cfg config.ProjectConfig, configPath string) config.ProjectConfig {
	expanded, warnings, err := expandAffectedConfigForConfigPath(cfg, configPath)
	if err == nil && affectedProfileExpansionError(cfg, expanded, warnings) == nil {
		cfg = expanded
	}
	return projectConfigWithCheckWhenRules(cfg)
}
