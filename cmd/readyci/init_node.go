package main

import (
	"encoding/json"
	"os"
	"path"
	"path/filepath"
	"regexp"
	"sort"
	"strings"

	"gopkg.in/yaml.v3"
)

func detectedNodeScript(cwd string) (string, error) {
	pkg, ok := readNodePackage(cwd)
	if !ok {
		if _, err := os.Lstat(filepath.Join(cwd, "package.json")); os.IsNotExist(err) {
			return "", nil
		}
		return "", cliConfigError("configuration required: cannot inspect root package.json. Specify the test command in .readyci.yml", nil)
	}
	// Never replace an ambiguous test suite with a narrower script.
	for _, name := range []string{"test", "test:ci", "test:unit", "check"} {
		body := strings.TrimSpace(pkg.Scripts[name])
		if body == "" || body == `echo "Error: no test specified" && exit 1` || body == `echo 'Error: no test specified' && exit 1` {
			if pkg.Scripts["pre"+name] == "" && pkg.Scripts["post"+name] == "" {
				continue
			}
		} else if conventionalNodeTest(body, pkg.Scripts) {
			return name, nil
		}
		return "", cliConfigError("configuration required: cannot determine test scope for package.json scripts."+name+". Specify the test command in .readyci.yml", nil)
	}
	return "", nil
}

// Match complete literal commands. Delegation, shell control flow and runner
// options outside this small set require an explicit choice of test scope.
const nodeTestPaths = `( [a-zA-Z0-9_./][a-zA-Z0-9_./-]*)*$`

var nodeTestCommands = []*regexp.Regexp{
	regexp.MustCompile(`^(node --test|bun test|ava|playwright test)` + nodeTestPaths),
	regexp.MustCompile(`^vitest( run| --run)?( --coverage)?$`),
	regexp.MustCompile(`^jest( --ci| --runInBand| --coverage)*` + nodeTestPaths),
	regexp.MustCompile(`^mocha( --check-leaks| --(require|reporter) [a-zA-Z0-9_./][a-zA-Z0-9_./-]*)*` + nodeTestPaths),
}

func conventionalNodeTest(body string, scripts map[string]string) bool {
	commands := strings.Split(body, "&&")
	for _, prefix := range commands[:len(commands)-1] {
		switch cmd := strings.TrimSpace(prefix); cmd {
		case "pnpm lint", "pnpm typecheck", "pnpm test:types":
			if scripts[strings.TrimPrefix(cmd, "pnpm ")] == "" {
				return false
			}
		default:
			return false
		}
	}
	test := strings.TrimSpace(commands[len(commands)-1])
	if strings.HasPrefix(test, "pnpm vitest ") {
		if _, shadowed := scripts["vitest"]; shadowed {
			return false
		}
		test = strings.TrimPrefix(test, "pnpm ")
	}
	for _, pattern := range nodeTestCommands {
		if pattern.MatchString(test) {
			return true
		}
	}
	return false
}

func nodeCheckCommand(cwd, scriptName string) string {
	manager, install := rootNodeInstall(cwd)
	if manager == "pnpm" {
		return install + " && pnpm " + shellQuoteArg(scriptName)
	}
	return install + " && " + manager + " run " + shellQuoteArg(scriptName)
}

type nodePackageJSON struct {
	Scripts map[string]string `json:"scripts"`
	nodePackageManagers
	Workspaces      workspacePatterns `json:"workspaces"`
	Dependencies    map[string]string `json:"dependencies"`
	DevDependencies map[string]string `json:"devDependencies"`
}

type nodePackageManagers struct {
	PackageManager string `json:"packageManager"`
	DevEngines     struct {
		PackageManager json.RawMessage `json:"packageManager"`
	} `json:"devEngines"`
}

func (pkg nodePackageManagers) hasManager() bool {
	return strings.TrimSpace(pkg.PackageManager) != "" || len(pkg.DevEngines.PackageManager) != 0
}

type nodeDevelopmentManager struct{ Name, Version, OnFail string }

func (m nodeDevelopmentManager) advisory() bool { return m.OnFail == "warn" || m.OnFail == "ignore" }

// Entries in an array are alternatives. A shared name can still select
// the installer even when the version requires a decision.
func (pkg nodePackageManagers) developmentManager() (nodeDevelopmentManager, string) {
	data := pkg.DevEngines.PackageManager
	if len(data) == 0 {
		return nodeDevelopmentManager{}, ""
	}
	if data[0] != '[' {
		data = append(append([]byte{'['}, data...), ']')
	}
	var choices []nodeDevelopmentManager
	const invalid = "invalid development package manager"
	const ambiguous = "development package manager alternatives require explicit selection"
	if json.Unmarshal(data, &choices) != nil || len(choices) == 0 {
		return nodeDevelopmentManager{}, invalid
	}
	manager := choices[0]
	problem := ""
	for _, choice := range choices {
		if choice.Name == "" || strings.Contains(choice.Name, "@") {
			return nodeDevelopmentManager{}, invalid
		}
		if choice.Name != manager.Name {
			return nodeDevelopmentManager{}, ambiguous
		}
		if !choice.advisory() {
			manager.OnFail = ""
		}
		if choice.Version != manager.Version {
			manager.Version = ""
			problem = ambiguous
		}
	}
	return manager, problem
}

type workspacePatterns []string

func (patterns *workspacePatterns) UnmarshalJSON(data []byte) error {
	var list []string
	if err := json.Unmarshal(data, &list); err == nil {
		*patterns = cleanWorkspacePatterns(list)
		return nil
	}
	var object struct {
		Packages []string `json:"packages"`
	}
	if err := json.Unmarshal(data, &object); err == nil {
		*patterns = cleanWorkspacePatterns(object.Packages)
		return nil
	}
	return nil
}

type detectedNodePackage struct {
	Dir            string
	Rel            string
	ScriptName     string
	PackageManager string
	Manager        string
	LockfileRel    string
	manifest       nodePackageJSON
	HasPlaywright  bool
}

func detectNodePackages(cwd string) []detectedNodePackage {
	var packages []detectedNodePackage
	_ = filepath.WalkDir(cwd, func(path string, entry os.DirEntry, err error) error {
		if err != nil {
			return nil
		}
		if entry.IsDir() {
			if path != cwd && shouldSkipDetectDir(entry.Name()) {
				return filepath.SkipDir
			}
			return nil
		}
		if entry.Name() != "package.json" {
			return nil
		}
		if pkg, ok := nodePackageForDir(cwd, filepath.Dir(path)); ok {
			packages = append(packages, pkg)
		}
		return nil
	})
	sort.Slice(packages, func(i, j int) bool {
		if packages[i].Rel == "" {
			return true
		}
		if packages[j].Rel == "" {
			return false
		}
		return packages[i].Rel < packages[j].Rel
	})
	return packages
}

func nodePackageForDir(cwd, dir string) (detectedNodePackage, bool) {
	pkg, ok := readNodePackage(dir)
	if !ok {
		return detectedNodePackage{}, false
	}
	scriptName, ok := preferredNodeScript(pkg.Scripts)
	if !ok {
		return detectedNodePackage{}, false
	}
	rel := relPath(cwd, dir)
	if pkg.PackageManager == "" {
		pkg.PackageManager = nearestPackageManager(cwd, dir)
	}
	manager, lockfileRel := nearestNodeLockfile(cwd, dir, pkg.PackageManager)
	if manager == "" {
		manager = packageManagerName(pkg.PackageManager)
	}
	return detectedNodePackage{
		Dir:            dir,
		Rel:            rel,
		ScriptName:     scriptName,
		PackageManager: strings.TrimSpace(pkg.PackageManager),
		Manager:        manager,
		LockfileRel:    lockfileRel,
		manifest:       pkg,
		HasPlaywright:  hasAnyFile(dir, "playwright.config.ts", "playwright.config.js", "playwright.config.mjs", "playwright.config.cjs", "playwright.config.mts", "playwright.config.cts"),
	}, true
}

func readNodePackage(dir string) (nodePackageJSON, bool) {
	data, ok := setupReadRepositoryFile(dir, "package.json")
	if !ok {
		return nodePackageJSON{}, false
	}
	var pkg nodePackageJSON
	if err := json.Unmarshal(data, &pkg); err != nil {
		return nodePackageJSON{}, false
	}
	return pkg, true
}

func preferredNodeScript(scripts map[string]string) (string, bool) {
	for _, name := range []string{"check", "test", "test:ci", "test:unit", "build"} {
		if strings.TrimSpace(scripts[name]) != "" {
			return name, true
		}
	}
	return "", false
}

func nearestNodeLockfile(cwd, dir, packageManager string) (string, string) {
	preferred := packageManagerName(packageManager)
	if manager, lockRel, ok := nodeLockfileInDir(cwd, dir, preferred); ok {
		return manager, lockRel
	}
	if sameFilepath(dir, cwd) {
		return "", ""
	}
	for current := filepath.Dir(dir); ; current = filepath.Dir(current) {
		if nodeWorkspaceOwnsPackage(current, dir) {
			if manager, lockRel, ok := nodeLockfileInDir(cwd, current, preferred); ok {
				return manager, lockRel
			}
		}
		if sameFilepath(current, cwd) {
			break
		}
		parent := filepath.Dir(current)
		if parent == current {
			break
		}
	}
	return "", ""
}

func nodeLockfileInDir(cwd, dir, preferred string) (string, string, bool) {
	if preferred != "" {
		if lockRel, ok := lockfileForManager(cwd, dir, preferred); ok {
			return preferred, lockRel, true
		}
		return "", "", false
	}
	for _, manager := range []string{"pnpm", "yarn", "npm"} {
		if lockRel, ok := lockfileForManager(cwd, dir, manager); ok {
			return manager, lockRel, true
		}
	}
	return "", "", false
}

func nodeLockfileNames(manager string) []string {
	switch manager {
	case "npm":
		return []string{"npm-shrinkwrap.json", "package-lock.json"}
	case "pnpm":
		return []string{"pnpm-lock.yaml"}
	case "yarn":
		return []string{"yarn.lock"}
	}
	return nil
}

func lockfileForManager(cwd, dir, manager string) (string, bool) {
	for _, name := range nodeLockfileNames(manager) {
		if path := filepath.Join(dir, name); fileExists(path) {
			return relPath(cwd, path), true
		}
	}
	return "", false
}

func nodeWorkspaceOwnsPackage(root, dir string) bool {
	rel := relPath(root, dir)
	if rel == "" {
		return false
	}
	pkg, _ := readNodePackage(root)
	manager := packageManagerName(pkg.PackageManager)
	if manager == "" {
		manager, _, _ = nodeLockfileInDir(root, root, "")
	}
	pnpm := pnpmWorkspacePatterns(root)
	patterns := cleanWorkspacePatterns(pkg.Workspaces)
	if manager == "yarn" {
		patterns = yarnWorkspacePatterns(patterns, pkg.yarnVersion())
	}
	patterns = append(patterns, pnpm...)
	npm := manager == "npm" || manager == "" && len(pnpm) == 0
	return workspacePatternsInclude(patterns, rel, npm)
}

func pnpmWorkspacePatterns(dir string) []string {
	data, err := os.ReadFile(filepath.Join(dir, "pnpm-workspace.yaml"))
	if err != nil {
		return nil
	}
	patterns, _ := parsePnpmWorkspacePatterns(data)
	return patterns
}

func parsePnpmWorkspacePatterns(data []byte) ([]string, error) {
	var workspace struct {
		Packages []string `yaml:"packages"`
	}
	if err := yaml.Unmarshal(data, &workspace); err != nil {
		return nil, err
	}
	return cleanWorkspacePatterns(workspace.Packages), nil
}

func cleanWorkspacePatterns(values []string) []string {
	patterns := make([]string, 0, len(values))
	for _, value := range values {
		value = strings.Trim(strings.TrimSpace(value), `"'`)
		if value != "" {
			patterns = append(patterns, value)
		}
	}
	return patterns
}

func workspacePatternsInclude(patterns []string, rel string, npm bool) bool {
	rel = cleanWorkspacePatternPath(rel)
	matched := false
	for _, pattern := range patterns {
		negated := strings.HasPrefix(pattern, "!")
		if negated {
			pattern = strings.TrimSpace(strings.TrimPrefix(pattern, "!"))
		}
		if workspacePatternMatches(pattern, rel, npm) {
			// Modern Yarn and pnpm exclude matches regardless of order.
			if negated && !npm {
				return false
			}
			matched = !negated
		}
	}
	return matched
}

func workspacePatternMatches(pattern, rel string, npm bool) bool {
	// Package-manager globs use ! for negated classes. Go uses ^.
	pattern = strings.ReplaceAll(cleanWorkspacePatternPath(pattern), "[!", "[^")
	if pattern == "" || rel == "" {
		return false
	}
	return workspacePatternSegmentsMatch(strings.Split(pattern, "/"), strings.Split(rel, "/"), npm)
}

func workspacePatternSegmentsMatch(pattern, rel []string, npm bool) bool {
	// matched[i] records whether the pattern so far matches rel[:i].
	// Each globstar extends those prefixes without enumerating partitions.
	matched := make([]bool, len(rel)+1)
	matched[0] = true
	for _, segment := range pattern {
		if segment == "**" {
			for i, name := range rel {
				matched[i+1] = matched[i+1] || matched[i] && !strings.HasPrefix(name, ".")
			}
			continue
		}
		// npm requires an explicit leading dot. pnpm and Yarn
		// also allow a character class to match it.
		dot := strings.HasPrefix(segment, ".") || strings.HasPrefix(segment, "[.]") || !npm && strings.HasPrefix(segment, "[")
		// Walk backwards so each ordinary segment consumes exactly one name.
		for i := len(rel) - 1; i >= 0; i-- {
			matched[i+1] = false
			if matched[i] && (dot || !strings.HasPrefix(rel[i], ".")) {
				matched[i+1], _ = path.Match(segment, rel[i])
			}
		}
		matched[0] = false
	}
	return matched[len(rel)]
}

func cleanWorkspacePatternPath(value string) string {
	// Drop redundant separators and current-directory components without
	// collapsing a glob across ".." as path.Clean would.
	parts := strings.Split(filepath.ToSlash(strings.TrimSpace(value)), "/")
	clean := parts[:0]
	for _, part := range parts {
		if part != "" && part != "." {
			clean = append(clean, part)
		}
	}
	return strings.Join(clean, "/")
}

func nearestPackageManager(cwd, dir string) string {
	for current := dir; ; current = filepath.Dir(current) {
		if pkg, ok := readNodePackage(current); ok && pkg.hasManager() {
			if sameFilepath(current, dir) || nodeWorkspaceOwnsPackage(current, dir) {
				if declared := strings.TrimSpace(pkg.PackageManager); declared != "" {
					return declared
				}
				manager, _ := pkg.developmentManager()
				// An advisory hint must not replace a locked installation
				// with an unlocked one, including an owning workspace's lock.
				if manager.advisory() {
					if locked, _ := nearestNodeLockfile(cwd, dir, manager.Name); locked == "" {
						if other, _ := nearestNodeLockfile(cwd, dir, ""); other != "" {
							return other
						}
					}
				}
				return manager.Name
			}
		}
		if sameFilepath(current, cwd) {
			break
		}
		parent := filepath.Dir(current)
		if parent == current {
			break
		}
	}
	return ""
}

func packageManagerName(value string) string {
	value = strings.TrimSpace(value)
	if value == "" {
		return ""
	}
	name := strings.SplitN(value, "@", 2)[0]
	name = strings.TrimSpace(name)
	switch name {
	case "pnpm", "yarn", "npm":
		return name
	default:
		return ""
	}
}

// nodeYarnFrozenInstall installs from the lockfile with Yarn Classic or Berry.
const nodeYarnFrozenInstall = "if yarn --version | grep -q '^1\\.'; then yarn install --frozen-lockfile; else yarn install --immutable; fi"

// Both root detection and setup-jup use the selected manager's lockfile.
func rootNodeInstall(root string) (string, string) {
	preferred := packageManagerName(nearestPackageManager(root, root))
	manager, _, locked := nodeLockfileInDir(root, root, preferred)
	if !locked {
		manager = defaultString(preferred, "npm")
		return manager, manager + " install"
	}
	switch manager {
	case "pnpm":
		return manager, "pnpm install --frozen-lockfile"
	case "yarn":
		return manager, nodeYarnFrozenInstall
	default:
		return manager, "npm ci"
	}
}

func packageUses(pkg nodePackageJSON, name string) bool {
	if _, ok := pkg.Dependencies[name]; ok {
		return true
	}
	_, ok := pkg.DevDependencies[name]
	return ok
}
