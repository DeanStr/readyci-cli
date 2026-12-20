package main

import (
	"fmt"
	"path"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
)

func scanMakeReferencesInText(text, source, path string, archive bool) []repoMakeReference {
	var refs []repoMakeReference
	text = normalizeShellLineContinuations(text)
	for i, line := range strings.Split(text, "\n") {
		for _, snippet := range commandSnippetsForScan(line, source == "docs") {
			snippet = strings.TrimSpace(snippet)
			if snippet == "" || strings.HasPrefix(snippet, "#") {
				continue
			}
			for _, invocation := range makeInvocationsFromCommand(snippet) {
				target := strings.TrimSpace(invocation.Target)
				if target == "" || strings.Contains(target, "=") {
					continue
				}
				if !strings.HasPrefix(target, "remote-") && !strings.HasPrefix(target, "check-") {
					continue
				}
				refs = append(refs, repoMakeReference{Target: target, Dir: invocation.Dir, Source: source, Path: path, Line: i + 1, Context: strings.TrimSpace(line), Archive: archive})
			}
		}
	}
	return cleanMakeReferences(refs)
}

func cleanMakeReferences(refs []repoMakeReference) []repoMakeReference {
	seen := map[string]bool{}
	var out []repoMakeReference
	for _, ref := range refs {
		key := ref.Source + "\x00" + ref.Path + "\x00" + fmt.Sprint(ref.Line) + "\x00" + ref.Dir + "\x00" + ref.Target + "\x00" + ref.Context
		if seen[key] {
			continue
		}
		seen[key] = true
		out = append(out, ref)
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].Path == out[j].Path {
			if out[i].Line == out[j].Line {
				return out[i].Target < out[j].Target
			}
			return out[i].Line < out[j].Line
		}
		return out[i].Path < out[j].Path
	})
	return out
}

type makeInvocation struct {
	Dir    string
	Target string
}

func (invocation makeInvocation) Display() string {
	if invocation.Dir == "" {
		return invocation.Target
	}
	return invocation.Dir + ":" + invocation.Target
}

func makeTargetsFromCommand(command string) []string {
	invocations := makeInvocationsFromCommand(command)
	targets := make([]string, 0, len(invocations))
	for _, invocation := range invocations {
		targets = append(targets, invocation.Target)
	}
	return targets
}

func makeInvocationsFromCommand(command string) []makeInvocation {
	return makeInvocationsFromShellCommands(shellCommandsFromCommand(command))
}

func isMakeExecutable(name string) bool {
	switch filepath.Base(normalizeCommandInvocationToken(name)) {
	case "make", "gmake", "$(MAKE)":
		return true
	}
	return false
}

func makeInvocationsFromShellCommands(commands []shellCommand) []makeInvocation {
	var invocations []makeInvocation
	for _, command := range commands {
		executable := executableShellCommandFromCommand(command)
		args := executable.Args
		if len(args) == 0 || args[0].Dynamic || !isMakeExecutable(args[0].Text) || executable.DirDynamic {
			continue
		}
		invocation, ok := parseMakeArguments(executable.Dir, args[1:])
		if !ok {
			continue
		}
		for _, target := range invocation.targets {
			invocations = append(invocations, makeInvocation{Dir: normalizeMakeInvocationDir(invocation.dir), Target: target})
		}
	}
	return uniqueMakeInvocations(invocations)
}

var defaultMakefiles = []string{"GNUmakefile", "makefile", "Makefile"}

type makeArguments struct {
	dir, file  string
	targets    []string
	unresolved bool
}

// Make applies all -C options before resolving any goals. An unknown
// directory invalidates every target. Other unresolved arguments prevent
// automatic import but still let the repository map show literal targets.
func parseMakeArguments(dir string, args []shellWord) (makeArguments, bool) {
	m := makeArguments{dir: dir}
	options := true
	for i := 0; i < len(args); i++ {
		v := args[i].Text
		if args[i].Dynamic {
			if options && (strings.HasPrefix(v, "--directory=") || strings.HasPrefix(v, "-C")) {
				return m, false
			}
			m.unresolved = true
			continue
		}
		if !options || !strings.HasPrefix(v, "-") {
			if v != "" && !strings.Contains(v, "=") {
				m.targets = appendUniqueString(m.targets, v)
			}
			continue
		}
		switch v {
		case "--":
			options = false
			continue
		case "-j", "--jobs":
			if i+1 < len(args) && !args[i+1].Dynamic && makeStaticJobCount(args[i+1].Text) {
				i++
			}
			continue
		case "-l", "--load-average", "--max-load":
			if i+1 < len(args) && !args[i+1].Dynamic {
				if _, err := strconv.ParseFloat(args[i+1].Text, 64); err == nil {
					i++
				}
			}
			continue
		case "-I", "-W", "-o", "--include-dir", "--what-if", "--assume-new", "--assume-old", "--old-file", "--eval":
			i++
			if i >= len(args) || args[i].Dynamic {
				m.unresolved = true
			}
			continue
		}
		flag, value, inline := strings.Cut(v, "=")
		if strings.HasPrefix(v, "-C") || strings.HasPrefix(v, "-f") {
			flag, value, inline = v[:2], v[2:], len(v) > 2
		}
		switch flag {
		case "-C", "--directory", "-f", "--file", "--makefile":
		default:
			continue
		}
		directory := flag == "-C" || flag == "--directory"
		if !inline {
			i++
			if i >= len(args) || args[i].Dynamic {
				if directory {
					return m, false
				}
				m.unresolved = true
				m.file = "(dynamic Makefile)"
				continue
			}
			value = args[i].Text
		}
		if directory {
			var ok bool
			if m.dir, ok = resolveMakeDir(m.dir, value); !ok {
				return m, false
			}
		} else {
			if m.file != "" || value == "" {
				m.unresolved = true
			}
			m.file = value
		}
	}
	return m, true
}

func makeStaticJobCount(value string) bool {
	if value == "" {
		return false
	}
	for _, ch := range value {
		if ch < '0' || ch > '9' {
			return false
		}
	}
	count, err := strconv.Atoi(value)
	return err == nil && count > 0
}

func resolveMakeDir(base string, value string) (string, bool) {
	raw := strings.TrimSpace(strings.Trim(value, `"'`))
	if raw == "" || raw == "~" || strings.HasPrefix(raw, "~/") || filepath.IsAbs(raw) || path.IsAbs(filepath.ToSlash(raw)) {
		return "", false
	}
	value = path.Clean(filepath.ToSlash(raw))
	if value == "." {
		return normalizeAffectedPath(base), true
	}
	if base != "" && base != "." {
		value = path.Join(normalizeAffectedPath(base), value)
	}
	value = path.Clean(value)
	if value == ".." || strings.HasPrefix(value, "../") {
		return "", false
	}
	return normalizeAffectedPath(value), true
}

func normalizeMakeInvocationDir(dir string) string {
	dir = normalizeAffectedPath(dir)
	if dir == "." {
		return ""
	}
	return dir
}

func makeDirForPath(path string) string {
	dir := normalizeAffectedPath(filepath.Dir(filepath.ToSlash(path)))
	if dir == "." {
		return ""
	}
	return dir
}

func makeTargetKey(dir string, target string) string {
	return normalizeAffectedPath(dir) + "\x00" + target
}

func uniqueMakeInvocations(values []makeInvocation) []makeInvocation {
	seen := map[string]bool{}
	out := make([]makeInvocation, 0, len(values))
	for _, value := range values {
		key := makeTargetKey(value.Dir, value.Target)
		if value.Target == "" || seen[key] {
			continue
		}
		seen[key] = true
		out = append(out, value)
	}
	return out
}
