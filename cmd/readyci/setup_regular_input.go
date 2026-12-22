package main

import (
	"os"
	"path/filepath"
	"strings"
)

// Runtime inference must not follow a selected directory or manifest outside
// the uploaded repository, including through symlinked parent directories.
func importManifestExists(root, dir, manifest string) bool {
	return setupRegularInput(root, dir, manifest) == nil
}

// Preserve the difference between an absent input and one whose contents
// cannot be established inside the upload.
func setupRegularInput(root, dir, name string) error {
	if !filepath.IsLocal(dir) {
		return os.ErrInvalid
	}
	parts := strings.Split(filepath.Join(dir, name), string(filepath.Separator))
	current := root
	for i, part := range parts {
		current = filepath.Join(current, part)
		info, err := os.Lstat(current)
		if err != nil {
			return err
		}
		if i == len(parts)-1 && info.Mode().IsRegular() {
			return nil
		}
		if !info.IsDir() {
			return os.ErrInvalid
		}
	}
	return os.ErrInvalid
}
