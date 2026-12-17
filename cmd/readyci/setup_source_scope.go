package main

import (
	"context"
	"encoding/json"
	"io/fs"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"

	"github.com/DeanStr/readyci-cli/internal/syncbundlebuild"
	"github.com/DeanStr/readyci-cli/pkg/config"
	"github.com/DeanStr/readyci-cli/pkg/syncbundle"

	"gopkg.in/yaml.v3"
)

// Different component inputs need registered verification authority for a
// combined proof. Requested checks can use independently sealed source views.
func sharedSourceScopeWarning(cfg config.ProjectConfig) string {
	var plans []affectedCheckPlan
	for _, name := range sortedCheckNames(cfg.Checks) {
		plan, err := resolveCheckRunPlan(name, cfg, checkResolveOptions{})
		if err != nil {
			// Ordinary check validation owns failures unrelated to source scope.
			return ""
		}
		plans = append(plans, affectedCheckPlan{Plan: plan})
	}
	if _, err := compatibleAffectedSessionBuildOptions(plans, syncbundlebuild.BuildOptions{ChangeMode: "working"}); err != nil {
		return "Different component upload scopes require an active trusted verification policy for combined readyci verify; readyci check executes the requested source views without a workspace-wide verification verdict."
	}
	return ""
}

// Reuse the upload filter so an explicit exclusion, .readyciignore and
// tracked versus untracked project settings agree with the selected check.
func setupPackageConfigReview(root string, plan checkRunPlan, paths []string, links ...string) []setupUnresolvedItem {
	if len(paths) == 0 && len(links) == 0 {
		return nil
	}
	ctx := context.Background()
	options := canonicalVerificationBuildOptions(plan.Options, "working")
	filter, err := syncbundlebuild.NewPathFilter(ctx, root, options)
	// The filter also knows deleted paths for affected selection. Confirm
	// that each input is actually in the index or eligible untracked set.
	candidates := map[string]bool{}
	inputs := append(slices.Clip(paths), links...)
	list := func(flags ...string) {
		if err != nil {
			return
		}
		args := append([]string{"-C", root, "--literal-pathspecs", "ls-files", "-z"}, flags...)
		var listed []byte
		listed, err = gitOutputBytes(ctx, append(append(args, "--"), inputs...)...)
		for _, path := range strings.Split(string(listed), "\x00") {
			candidates[path] = true
		}
	}
	// Git cannot combine --others with recursive submodule traversal.
	list("--cached", "--recurse-submodules")
	if options.ChangeMode != syncbundle.ChangeModeStaged && (options.IncludeUntracked == nil || *options.IncludeUntracked) {
		list("--others", "--exclude-standard")
	}
	var items []setupUnresolvedItem
	for _, path := range paths {
		reason := "Setup could not confirm the source for check " + plan.Name + " includes "
		if err == nil {
			included, checkErr := filter.Includes(path)
			if checkErr == nil {
				if included && candidates[path] {
					continue
				}
				reason = "The source for check " + plan.Name + " excludes "
			}
		}
		items = append(items, setupUnresolvedItem{Kind: setupUnresolvedPackageConfigExcluded, Subject: "package manager", Source: path, Detail: reason + strconv.Quote(path) + ". Review how its settings affect dependency installation and test selection. Keep credentials out of the upload."})
	}
	// Git does not upload empty directories. Require at least one
	// eligible file beneath a manifestless Yarn link target.
	for _, dir := range links {
		present := false
		if err == nil {
			for path := range candidates {
				if path == "" || dir != "." && !strings.HasPrefix(path, dir+"/") {
					continue
				}
				if included, checkErr := filter.Includes(path); checkErr == nil && included && (options.ChangeMode == syncbundle.ChangeModeStaged || setupRegularInput(root, filepath.Dir(path), filepath.Base(path)) == nil) {
					present = true
					break
				}
			}
		}
		if !present {
			items = append(items, setupUnresolvedItem{Kind: setupUnresolvedPackageConfigExcluded, Subject: "package manager", Source: dir, Detail: "Setup could not confirm any uploaded files for Yarn link target " + strconv.Quote(dir) + " in check " + plan.Name + "."})
		}
	}
	return items
}

// Static inspection reads working files. The index can select other
// declarations, including files deleted only from the working tree.
func setupStagedDeclarationReview(root string, plan checkRunPlan, paths []string, exclusions []setupUnresolvedItem) []setupUnresolvedItem {
	if plan.Options.ChangeMode != syncbundle.ChangeModeStaged || len(paths) == 0 {
		return nil
	}
	args := []string{"-C", root, "--literal-pathspecs", "ls-files", "-z", "-v", "--cached", "--modified", "--others", "--"}
	args = append(args, paths...)
	changed, err := gitOutputBytes(context.Background(), args...)
	if err != nil {
		return []setupUnresolvedItem{setupInspectionReview("could not compare runtime declarations with the staged source")}
	}
	var items []setupUnresolvedItem
	for _, record := range strings.Split(string(changed), "\x00") {
		// -v emits H for a normal cached entry, S for skip-worktree
		// and lowercase tags for assume-unchanged. The latter two can
		// hide drift from --modified, so require review of those paths.
		tag, path, ok := strings.Cut(record, " ")
		if !ok || tag == "H" {
			continue
		}
		if slices.ContainsFunc(exclusions, func(item setupUnresolvedItem) bool { return item.Source == path }) {
			continue
		}
		if tag == "S" || tag != strings.ToUpper(tag) {
			items = append(items, setupInspectionReview("Git index flags prevent confirming the staged runtime settings for "+path))
			continue
		}
		items = append(items, setupInspectionReview("working runtime settings differ from the staged source, so setup cannot confirm the staged requirements: "+path))
	}
	return items
}

// Classic expands each glob independently, so a separate negative
// pattern never subtracts packages from a positive match.
func classicYarnWorkspacePatterns(patterns []string) []string {
	return slices.DeleteFunc(patterns, func(pattern string) bool { return strings.HasPrefix(pattern, "!") })
}

func (inspection *setupRuntimeInspection) addYarnWorkspace(manifest string) {
	if inspection.yarnWorkspaces == nil {
		inspection.yarnWorkspaces = make(map[string]bool)
	}
	inspection.yarnWorkspaces[manifest] = true
	inspection.workspaceFiles = appendUniqueString(inspection.workspaceFiles, manifest)
}

// Installs and workspace dispatch can use every member even if a command
// only mentions the workspace root. Apply the same membership rules used
// for package ownership and feed the results to the check's upload filter.
func (inspection *setupRuntimeInspection) recordWorkspaceInputs(root, manifest string, staged bool) bool {
	// A shared package.json can describe different member sets to npm
	// and Yarn. Review each set using the manager that will install it.
	if slices.Contains(inspection.npmWorkspaces, manifest) {
		packages, ok := inspection.collectWorkspaceMembers(root, manifest, staged, true)
		if !ok || !inspection.recordLocalDependencies(root, packages, nil) {
			return false
		}
		if !inspection.yarnWorkspaces[manifest] && !slices.Contains(inspection.yarnInstallManifests, manifest) {
			return true
		}
	}
	_, ok := inspection.collectWorkspaceMembers(root, manifest, staged, false)
	return ok
}

// Return the npm manifests before resolving local file dependencies, which
// can be installed without being selectable via npm --workspace.
func (inspection *setupRuntimeInspection) collectWorkspaceMembers(root, manifest string, staged, npm bool) ([]string, bool) {
	dir := filepath.Dir(manifest)
	data, ok := setupReadRepositoryFile(root, manifest)
	if !ok {
		return nil, os.IsNotExist(setupRegularInput(root, dir, filepath.Base(manifest)))
	}
	var patterns []string
	pnpm := filepath.Base(manifest) == "pnpm-workspace.yaml"
	if pnpm {
		var err error
		patterns, err = parsePnpmWorkspacePatterns(data)
		if err != nil {
			return nil, false
		}
	} else {
		var pkg struct {
			Workspaces json.RawMessage `json:"workspaces"`
		}
		if json.Unmarshal(data, &pkg) != nil {
			return nil, false
		}
		patterns, ok = setupPackageWorkspacePatterns(pkg.Workspaces)
		if !ok {
			return nil, false
		}
	}
	var packages []string
	if npm {
		packages = []string{manifest}
		patterns = setupNpmWorkspacePatterns(patterns)
	} else if !pnpm && !inspection.yarnWorkspaces[manifest] {
		patterns = classicYarnWorkspacePatterns(patterns)
	}
	if len(patterns) == 0 {
		return packages, true
	}
	if !setupRuntimeWorkspacePatternsSupported(patterns) {
		return nil, false
	}
	workspace, err := os.OpenRoot(root)
	if err != nil {
		return nil, false
	}
	defer workspace.Close()
	member := func(name string) bool {
		base := filepath.Base(name)
		alternate := pnpm && (base == "package.json5" || base == "package.yaml")
		if base != "package.json" && !alternate || filepath.Dir(name) == dir {
			return false
		}
		rel, err := filepath.Rel(dir, filepath.Dir(name))
		return err == nil && filepath.IsLocal(rel) && workspacePatternsInclude(patterns, filepath.ToSlash(rel), npm)
	}
	if staged {
		// Sparse checkouts omit skip-worktree entries from both the
		// filesystem walk and ls-files --deleted. Inspect the index.
		cached, err := gitOutputBytes(context.Background(), "-C", root, "--literal-pathspecs", "ls-files", "-z", "--cached", "--", dir)
		if err != nil {
			return nil, false
		}
		for _, name := range strings.Split(string(cached), "\x00") {
			if !member(name) {
				continue
			}
			if _, err := workspace.Lstat(name); err != nil {
				if pnpm {
					inspection.selectPnpmManifest(root, filepath.Dir(name))
				} else {
					inspection.sourcePaths = appendUniqueString(inspection.sourcePaths, name)
				}
			}
		}
	}
	err = fs.WalkDir(workspace.FS(), filepath.ToSlash(dir), func(name string, entry fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if entry.IsDir() && (entry.Name() == "node_modules" || entry.Name() == ".git") {
			return fs.SkipDir
		}
		// WalkDir never descends into a symlink. A package manager can
		// still discover members at the link or beneath it. Avoid following
		// links as trusted paths and make that gap explicit instead.
		if entry.Type()&fs.ModeSymlink != 0 {
			rel, err := filepath.Rel(dir, name)
			if err != nil {
				return err
			}
			if setupWorkspaceLinkMatches(patterns, filepath.ToSlash(rel), npm) {
				if info, err := workspace.Stat(name); err != nil || info.IsDir() {
					inspection.uninspectableInputs = appendUniqueString(inspection.uninspectableInputs, name)
				}
			}
		}
		if member(name) {
			if pnpm {
				if selected := inspection.selectPnpmManifest(root, filepath.Dir(name)); selected != "" {
					inspection.pnpmInstallManifests = appendUniqueString(inspection.pnpmInstallManifests, selected)
				}
			} else {
				inspection.recordPackageInput(root, filepath.Dir(name), filepath.Base(name))
				if npm {
					packages = append(packages, filepath.FromSlash(name))
					return nil
				}
				if slices.Contains(inspection.yarnInstallManifests, manifest) {
					inspection.yarnInstallManifests = appendUniqueString(inspection.yarnInstallManifests, filepath.FromSlash(name))
				}
				if inspection.yarnWorkspaces[manifest] {
					inspection.addYarnWorkspace(filepath.FromSlash(name))
				}
			}
		}
		return nil
	})
	return packages, err == nil
}

// Yarn separates multiple patch files with & and may append locator
// parameters after ::. Built-in compatibility patches ship with Yarn.
func (inspection *setupRuntimeInspection) recordYarnPatches(root, dir, spec string) (string, bool) {
	source, paths, ok := strings.Cut(spec, "#")
	if !ok {
		return "", false
	}
	paths, _, _ = strings.Cut(paths, "::")
	for _, raw := range strings.Split(paths, "&") {
		value, err := url.PathUnescape(raw)
		value = strings.TrimPrefix(strings.TrimPrefix(value, "optional!"), "~")
		if strings.HasPrefix(value, "builtin<") && strings.HasSuffix(value, ">") {
			continue
		}
		path := filepath.Join(dir, value)
		if err != nil || value == "" || filepath.IsAbs(value) || !filepath.IsLocal(path) || !inspection.recordPackageInput(root, filepath.Dir(path), filepath.Base(path)) {
			return "", false
		}
	}
	// A patch wraps a URL-encoded package descriptor. Strip only
	// the package name, preserving any @ in the underlying source.
	descriptor, err := url.PathUnescape(source)
	_, target, ok := strings.Cut(strings.TrimPrefix(descriptor, "@"), "@")
	return target, err == nil && ok && target != ""
}

func setupLocalPackageArchive(value string) bool {
	lower := strings.ToLower(value)
	return !strings.Contains(value, ":") && !strings.HasPrefix(value, "@") && (strings.HasSuffix(lower, ".tgz") || strings.HasSuffix(lower, ".tar.gz") || strings.HasSuffix(lower, ".tar"))
}

// Package managers link local packages even when their directories are outside the
// workspace globs. Resolve each path relative to the declaring manifest.
func (inspection *setupRuntimeInspection) recordLocalDependencies(root string, projects, targets []string) bool {
	if len(projects) > 0 {
		return inspection.recordDependencyTree(root, projects, nil, slices.Contains(inspection.npmPeerProjects, projects[0]))
	}
	// Separate commands in the same check may choose different peer policies.
	var peers, others []string
	for _, target := range targets {
		if slices.Contains(inspection.npmPeerProjects, target) {
			peers = append(peers, target)
		} else {
			others = append(others, target)
		}
	}
	return inspection.recordDependencyTree(root, nil, peers, true) && inspection.recordDependencyTree(root, nil, others, false)
}

func (inspection *setupRuntimeInspection) recordDependencyTree(root string, projects, targets []string, includePeers bool) bool {
	// Only projects install their development dependencies. An explicit
	// target behaves like a dependency at every level of the traversal.
	manifests := append(projects, targets...)
	for i := 0; i < len(manifests); i++ {
		manifest := manifests[i]
		var pkg struct {
			Dependencies         map[string]string `json:"dependencies"`
			Resolutions          map[string]string `json:"resolutions"`
			Overrides            map[string]any    `json:"overrides"`
			DevDependencies      map[string]string `json:"devDependencies"`
			OptionalDependencies map[string]string `json:"optionalDependencies"`
			Peers                map[string]string `json:"peerDependencies"`
			PeerMeta             map[string]struct {
				Optional bool `json:"optional"`
			} `json:"peerDependenciesMeta"`
		}
		data, ok := setupReadRepositoryFile(root, manifest)
		if !ok || setupDecodePackageManifest(manifest, data, &pkg) != nil {
			return false
		}
		groups := []map[string]string{pkg.Dependencies, pkg.OptionalDependencies}
		if includePeers {
			for name, meta := range pkg.PeerMeta {
				if meta.Optional {
					delete(pkg.Peers, name)
				}
			}
			groups = append(groups, pkg.Peers)
		}
		if i == 0 && len(projects) > 0 && slices.Contains(inspection.npmWorkspaces, manifest) && len(pkg.Overrides) > 0 {
			specs := map[string]string{}
			if !collectNpmOverrides(pkg.Overrides, specs) {
				return false
			}
			groups = append(groups, specs)
		}
		if i < len(projects) {
			if !inspection.skipDevHooks {
				groups = append(groups, pkg.DevDependencies)
			}
			if slices.Contains(inspection.yarnInstallManifests, manifest) {
				groups = append(groups, pkg.Resolutions)
			}
		}
		for _, deps := range groups {
			if !inspection.recordDependencyGroup(root, filepath.Dir(manifest), deps, &manifests) {
				return false
			}
		}
	}
	return true
}

// The root npm override tree can nest package selectors. Only leaf
// specifications are installation inputs and all use the same base path.
func collectNpmOverrides(overrides map[string]any, specs map[string]string) bool {
	for _, value := range overrides {
		switch spec := value.(type) {
		case string:
			specs[spec] = spec
		case map[string]any:
			if !collectNpmOverrides(spec, specs) {
				return false
			}
		default:
			return false
		}
	}
	return true
}

type setupPnpmCatalogs struct {
	Default map[string]string            `yaml:"catalog"`
	Named   map[string]map[string]string `yaml:"catalogs"`
}

// pnpm resolves local catalog entries relative to the owning workspace,
// even when a nested member requested the dependency.
func (inspection *setupRuntimeInspection) pnpmCatalogSpec(root, dir, catalog, name string) (string, string, bool) {
	var owner string
	for _, file := range inspection.workspaceFiles {
		if filepath.Base(file) != "pnpm-workspace.yaml" {
			continue
		}
		if rel, err := filepath.Rel(filepath.Dir(file), dir); err == nil && filepath.IsLocal(rel) {
			if owner != "" && file != owner {
				return "", "", false
			}
			owner = file
		}
	}
	if owner == "" {
		return "", "", false
	}
	config, ok := inspection.pnpmCatalogs[owner]
	if !ok {
		data, readable := setupReadRepositoryFile(root, owner)
		if !readable || yaml.Unmarshal(data, &config) != nil {
			return "", "", false
		}
		if inspection.pnpmCatalogs == nil {
			inspection.pnpmCatalogs = make(map[string]setupPnpmCatalogs)
		}
		inspection.pnpmCatalogs[owner] = config
	}
	entries := config.Named[defaultString(catalog, "default")]
	if (catalog == "" || catalog == "default") && config.Default != nil {
		if entries != nil {
			return "", "", false
		}
		entries = config.Default
	}
	spec := strings.TrimSpace(entries[name])
	return spec, filepath.Dir(owner), spec != "" && !strings.HasPrefix(spec, "catalog:")
}

func (inspection *setupRuntimeInspection) recordDependencyGroup(root, dir string, deps map[string]string, queue *[]string) bool {
	for _, name := range sortedStringMapKeys(deps) {
		spec, base := deps[name], dir
		if catalog, ref := strings.CutPrefix(spec, "catalog:"); ref {
			var ok bool
			spec, base, ok = inspection.pnpmCatalogSpec(root, dir, catalog, name)
			if !ok {
				return false
			}
		}
		for strings.HasPrefix(spec, "patch:") {
			var ok bool
			spec, ok = inspection.recordYarnPatches(root, base, strings.TrimPrefix(spec, "patch:"))
			if !ok || strings.HasPrefix(spec, "catalog:") {
				return false
			}
		}
		value, file := strings.CutPrefix(spec, "file:")
		if !file {
			value, file = strings.CutPrefix(value, "link:")
		}
		if !file {
			value, file = strings.CutPrefix(value, "portal:")
		}
		if !file {
			// A relative workspace reference can name a directory outside
			// the workspace globs. Named aliases and ranges are not paths.
			value = strings.TrimPrefix(value, "workspace:")
		}
		// npm treats bare multi-segment paths as directories. A
		// two-part GitHub shorthand may have slashes in its ref.
		if !file && !strings.Contains(spec, ":") {
			path, _, _ := strings.Cut(spec, "#")
			file = strings.Count(path, "/") >= 2
		}
		if !file && !setupLocalPackageArchive(value) && value != "." && value != ".." && !strings.HasPrefix(value, "./") && !strings.HasPrefix(value, "../") && !filepath.IsAbs(value) {
			continue
		}
		path := filepath.Join(base, value)
		if value == "" || filepath.IsAbs(value) || !filepath.IsLocal(path) {
			return false
		}
		if setupLocalPackageArchive(value) {
			if !inspection.recordPackageInput(root, filepath.Dir(path), filepath.Base(path)) {
				return false
			}
			continue
		}
		target := filepath.Join(path, "package.json")
		if slices.Contains(*queue, target) {
			continue
		}
		if !inspection.recordPackageInput(root, path, "package.json") {
			// Yarn link: may reference an ordinary directory with no
			// manifest. A portal: still needs a package to traverse.
			if strings.HasPrefix(spec, "link:") && len(inspection.yarnInstallManifests) > 0 {
				workspace, err := os.OpenRoot(root)
				if err != nil {
					return false
				}
				info, err := workspace.Lstat(path)
				workspace.Close()
				if err == nil && info.IsDir() {
					inspection.yarnLinkDirectories = appendUniqueString(inspection.yarnLinkDirectories, filepath.ToSlash(path))
					continue
				}
			}
			return false
		}
		*queue = append(*queue, target)
	}
	return true
}

func setupWorkspaceLinkMatches(patterns []string, rel string, npm bool) bool {
	if workspacePatternsInclude(patterns, rel, npm) {
		return true
	}
	for _, pattern := range patterns {
		if strings.HasPrefix(pattern, "!") {
			continue
		}
		for i, ch := range pattern {
			if ch == '/' && workspacePatternMatches(pattern[:i], rel, npm) {
				return true
			}
		}
	}
	return false
}
