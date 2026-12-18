package syncbundle

import (
	"fmt"
	"regexp"
	"strings"
)

const GitDescribePath = ".git/readyci/git-describe"

// Treat the description as untrusted build input, never as proof of origin.
// Allow common release tag prefixes and pre-release suffixes, but no shell
// metacharacters, whitespace or extra lines.
var versionDescription = regexp.MustCompile(`^[A-Za-z0-9._+/-]*[0-9][A-Za-z0-9._+/-]*-[0-9]+-g([0-9a-f]{4,64})(-dirty)?$`)

func validateGitDescribe(manifest Manifest) error {
	description := manifest.Git.Describe
	if manifest.SourcePolicy != nil && manifest.SourcePolicy.GitDescribe != (description != "") {
		return fmt.Errorf("git_describe does not match the declared source policy")
	}
	if description == "" {
		return nil
	}
	if len(description) > 256 {
		return fmt.Errorf("git_describe exceeds 256 bytes")
	}
	match := versionDescription.FindStringSubmatch(description)
	if match == nil || !validGitCommit(manifest.Git.Head) || !strings.HasPrefix(manifest.Git.Head, match[1]) {
		return fmt.Errorf("git_describe requires a safe version tag, distance and abbreviated Git HEAD")
	}
	return nil
}
