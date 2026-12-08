package main

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
)

// instructionWritePath resolves the destination and refuses a destination inside the working
// directory that symbolic links would move out of it or into Git metadata.
// Instruction files are written at fixed relative paths, and a repository can
// ship a link at any of them: `.claude` pointing at a home directory, or
// `AGENTS.md` at a shell profile. A link that stays inside the repository, such
// as AGENTS.md to CLAUDE.md or .claude/skills to .agents/skills, is followed as
// before. A path that is written as absolute, or as leaving the directory, is
// the caller's own choice and is not checked.
func instructionWritePath(path string) (string, error) {
	separator := string(filepath.Separator)
	cleaned := filepath.Clean(path)
	if filepath.IsAbs(cleaned) || cleaned == ".." || strings.HasPrefix(cleaned, ".."+separator) {
		return path, nil
	}
	root, err := os.Getwd()
	if err != nil {
		return "", err
	}
	if root, err = filepath.EvalSymlinks(root); err != nil {
		return "", err
	}
	resolved := root
	parts := strings.Split(filepath.FromSlash(path), separator)
	for index, part := range parts {
		if part == "" && index < len(parts)-1 {
			continue
		}
		if part == ".." || part == "." || part == "" {
			// Join would erase this traversal, including through a file
			// or a directory that does not exist.
			parent, err := os.Stat(resolved)
			if err != nil {
				return "", err
			}
			if !parent.IsDir() {
				return "", fmt.Errorf("refusing to write %s: %s is not a directory", path, resolved)
			}
		}
		next := filepath.Join(resolved, part)
		info, err := os.Lstat(next)
		if errors.Is(err, os.ErrNotExist) {
			resolved = next
			continue
		}
		if err != nil {
			return "", err
		}
		if info.Mode()&os.ModeSymlink != 0 {
			// A link to nothing is refused too: writing through it would create its target.
			if next, err = filepath.EvalSymlinks(next); err != nil {
				return "", fmt.Errorf("refusing to write %s: %s is a symbolic link that does not resolve", path, filepath.Join(parts[:index+1]...))
			}
		}
		resolved = next
	}
	relative, err := filepath.Rel(root, resolved)
	if err != nil {
		return "", err
	}
	if relative == ".." || strings.HasPrefix(relative, ".."+separator) {
		return "", fmt.Errorf("refusing to write %s: a symbolic link leads it outside the working directory", path)
	}
	for part := range strings.SplitSeq(relative, separator) {
		if strings.EqualFold(part, ".git") {
			return "", fmt.Errorf("refusing to write %s: a symbolic link leads it into .git", path)
		}
	}
	return resolved, nil
}

func upsertMarkedBlock(path, block string) error {
	path, err := instructionWritePath(path)
	if err != nil {
		return cliConfigError(err.Error(), err)
	}
	data, err := os.ReadFile(path)
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	content := string(data)
	block = strings.TrimRight(block, "\n") + "\n"
	start := strings.Index(content, agentInstructionsStart)
	end := strings.Index(content, agentInstructionsEnd)
	if start >= 0 && end >= start {
		end += len(agentInstructionsEnd)
		next := content[:start] + strings.TrimRight(block, "\n") + content[end:]
		if !strings.HasSuffix(next, "\n") {
			next += "\n"
		}
		return os.WriteFile(path, []byte(next), 0o644)
	}
	if strings.TrimSpace(content) != "" && !strings.HasSuffix(content, "\n\n") {
		if strings.HasSuffix(content, "\n") {
			content += "\n"
		} else {
			content += "\n\n"
		}
	}
	return os.WriteFile(path, []byte(content+block), 0o644)
}
