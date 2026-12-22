package main

import (
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"
)

// Detection is a static source inspection. Never execute repository Makefiles,
// scripts, package managers, or workflow actions to discover a command. Only
// root entrypoints are proposed; a workflow job is never chosen.
func setupDetectedProposal(root, projectID string, options setupOptions) (setupRootProposal, error) {
	makeMap, err := setupRootMake(root)
	if err != nil {
		return setupRootProposal{}, err
	}
	proposal, err := renderRootProjectTemplate(root, projectID, options.Image, options.Profile, options.WriteHelpers, makeMap)
	if err != nil {
		return setupRootProposal{}, err
	}
	if proposal.template == "" {
		return setupRootProposal{}, cliConfigError("configuration required: no supported root test entrypoint was found. Write .readyci.yml with the repository's test command, then review it with readyci setup --preview --check NAME", nil)
	}
	if setupHasWorkflows(root) {
		proposal.template += "\n# " + setupLocalScope + "\n"
	}
	return proposal, nil
}

const setupLocalScope = "Only the detected commands are included. GitHub Actions jobs are outside this scope."

func setupHasWorkflows(root string) bool {
	_, err := os.Lstat(filepath.Join(root, ".github", "workflows"))
	return !os.IsNotExist(err)
}

// Conditional root verification targets are declared scope, even when native
// detection cannot select them. A language default must not silently replace
// that scope. Read only logical root entrypoints; nested Makefiles are unrelated
// components, and internal links retain the root working directory.
func setupRootMake(root string) (repoMakeMap, error) {
	var makeMap repoMakeMap
	source, err := os.OpenRoot(root)
	if err != nil {
		return makeMap, err
	}
	defer source.Close()
	entries, err := fs.ReadDir(source.FS(), ".")
	if err != nil {
		return makeMap, err
	}
	targetFiles := map[string]string{}
	for _, file := range defaultMakefiles {
		// A case-insensitive lookup could otherwise invent a lowercase
		// path that does not exist on the worker.
		if !slices.ContainsFunc(entries, func(entry fs.DirEntry) bool { return entry.Name() == file }) {
			continue
		}
		resolved, err := resolveRepoMakeSource(source, file)
		if err != nil {
			continue
		}
		data, err := source.ReadFile(resolved)
		if err != nil {
			continue
		}
		targets := repoMakeTargetsFromSource(data, file)
		makeMap.Targets = append(makeMap.Targets, targets...)
		for _, target := range targets {
			if target.Name != "test" && target.Name != "check" && target.Name != "check-ci" {
				continue
			}
			// Match native detection's per-target file precedence. Keep checking
			// all declarations in that file so conditional overrides still block.
			if targetFiles[target.Name] == "" {
				targetFiles[target.Name] = file
			}
			if targetFiles[target.Name] != file {
				continue
			}
			if target.Conditional {
				return repoMakeMap{}, cliConfigError(fmt.Sprintf("configuration required: root Make entrypoint make:%s:%s is defined conditionally; configure its required variables and test scope in .readyci.yml", file, target.Name), nil)
			}
		}
	}
	return makeMap, nil
}

// RubyGems can select an executable version with _VERSION_.
func setupBundlerCommand(args []shellWord) []shellWord {
	if len(args) > 0 && !args[0].Dynamic && len(args[0].Text) > 2 && strings.HasPrefix(args[0].Text, "_") && strings.HasSuffix(args[0].Text, "_") {
		args = args[1:]
	}
	if len(args) > 1 && !args[0].Dynamic {
		switch args[0].Text {
		case "exec", "e", "ex", "exe":
			return bundleExecArgs(args[1:])
		}
	}
	return nil
}

// Bundler stops parsing its options at the executable. Leave the
// executable's own options and task arguments intact.
func bundleExecArgs(args []shellWord) []shellWord {
	for i := 0; i < len(args); i++ {
		flag, _, inline := strings.Cut(args[i].Text, "=")
		switch flag {
		case "--":
			return args[i+1:]
		case "--gemfile", "--retry", "-r":
			if !inline {
				i++
			}
		case "--keep-file-descriptors", "--no-keep-file-descriptors", "--verbose", "-V":
		default:
			return args[i:]
		}
	}
	return nil
}

// npm's test aliases apply to subcommands, never to the name after run.
func setupNodeSubcommandName(manager, name string) string {
	if manager == "npm" && (name == "t" || name == "tst") {
		return "test"
	}
	return name
}

// Skip only understood manager options. Unknown or dynamic options require
// explicit selection rather than guessing which later word is the command.
func setupNodeInvocationArgs(manager string, args []shellWord) []shellWord {
	return setupNodeCommandArgs(manager, args, false)
}

func setupNodeCommandArgs(manager string, args []shellWord, executor bool) []shellWord {
	for i := 0; i < len(args); i++ {
		arg := args[i].Text
		option, _, inline := strings.Cut(arg, "=")
		// A known selector takes exactly one operand. Preserve the
		// command for classification while package selection separately
		// rejects the unresolved value.
		selector := option == "--workspace" || option == "-w" || option == "--filter" || option == "-F" || setupNodeDirectoryOption(manager, option)
		if args[i].Dynamic && !(strings.HasPrefix(arg, "-") && inline) {
			// Preserve an unresolved executable (e.g. supplied by xargs)
			// so callers can distinguish it from an empty invocation.
			if executor {
				return args[i:]
			}
			return nil
		}
		if arg == "--" {
			return args[i+1:]
		}
		if !strings.HasPrefix(arg, "-") {
			return args[i:]
		}
		if manager == "npx" && (option == "-c" || option == "--call") {
			return args[i:] // The rest of the arguments belong to the shell.
		}
		takesValue, known := setupNodeOption(manager, option, arg)
		if !known {
			return nil
		}
		// An inline value such as --cache="$HOME/.npm" cannot replace
		// an understood option's name or consume the subcommand.
		if args[i].Dynamic && !takesValue {
			return nil
		}
		// npm consumes a separate literal boolean for switches such
		// as --audit false. It is not a package or a script operand.
		if manager == "npm" && !takesValue && !inline && strings.HasPrefix(option, "--") && i+1 < len(args) && !args[i+1].Dynamic {
			takesValue = args[i+1].Text == "true" || args[i+1].Text == "false"
		}
		if takesValue && !inline {
			if i+1 >= len(args) || args[i+1].Dynamic && !selector {
				return nil
			}
			i++
		}
	}
	return args[len(args):]
}

// An option may have different arity or be unavailable on another manager.
// Only skip an operand when the selected manager is known to consume it.
func setupNodeOption(manager, option, arg string) (takesValue, known bool) {
	switch option {
	case "--silent", "--quiet", "--verbose", "--offline", "--if-present", "-s":
		return false, true
	case "--help", "--usage", "--version", "--versions", "-h", "-v":
		return false, manager == "npm" && arg == option+"=false"
	case "--ignore-scripts":
		return false, manager == "npm" || manager == "pnpm" || manager == "yarn" || manager == "bun"
	case "--tag", "--access", "--omit", "--include", "--only", "--also", "--install-strategy":
		return true, manager == "npm"
	case "-D", "--save-dev", "--save-exact", "--dev":
		return false, manager == "npm" || manager == "yarn" || manager == "pnpm"
	case "--production", "--no-optional", "--prefer-offline", "--prod":
		return false, manager == "npm" || manager == "pnpm"
	case "--strict-peer-deps", "--no-strict-peer-deps", "--install-links", "--no-install-links",
		"--no-save", "--save", "--no-global", "--no-production", "--optional", "--no-package-lock",
		"--package-lock", "--no-audit", "--audit", "--no-fund", "--fund", "--legacy-peer-deps",
		"--no-legacy-peer-deps", "--no-progress", "--no-workspaces", "--workspaces", "--ws",
		"--global", "-g", "--no-ignore-scripts":
		return false, manager == "npm"
	case "--frozen-lockfile", "--no-frozen-lockfile":
		return false, manager == "pnpm" || manager == "yarn" || manager == "bun"
	case "--use-yarnrc":
		return true, manager == "yarn"
	case "--immutable", "--immutable-cache", "--check-cache":
		return false, manager == "yarn"
	case "-w", "--workspace", "--userconfig", "--cache", "--registry", "--loglevel", "--package":
		return true, manager == "npm" || manager == "npx"
	case "-p":
		return true, manager == "npx"
	case "--prefix", "--dir", "-C", "--cwd":
		return true, setupNodeDirectoryOption(manager, option)
	case "--filter", "-F":
		return true, manager == "pnpm"
	case "--ignore-workspace", "-r", "--recursive", "--workspace-root", "--parallel", "--stream", "--no-bail":
		return false, manager == "pnpm"
	case "-y", "--yes", "--no-install":
		return false, manager == "npx" || manager == "bunx"
	}
	if manager == "pnpm" && strings.HasPrefix(option, "--") {
		switch setupPnpmOptionKey(option) {
		case "lockfiledir", "pnpmfile", "globalpnpmfile":
			return true, true
		case "ignorepnpmfile", "ignoreworkspace", "gitbranchlockfile", "sharedworkspacelockfile", "nosharedworkspacelockfile":
			return false, true
		}
	}
	return false, false
}
