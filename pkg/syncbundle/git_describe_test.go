package syncbundle

import (
	"strings"
	"testing"
)

func TestGitDescribeScopeIsolation(t *testing.T) {
	digest := "sha256:" + strings.Repeat("a", 64)
	yes := SourcePolicyBinding{Digest: digest, GitDescribe: true}
	no := SourcePolicyBinding{Digest: digest}
	policy, err := NormalizeSourcePolicyBinding(SourcePolicyBinding{Digest: digest, Scopes: []SourcePolicyBinding{yes, no}})
	if err != nil || !policy.GitDescribe || len(policy.Scopes) != 2 {
		t.Fatalf("policy: %+v %v", policy, err)
	}
	manifest := Manifest{Version: FormatVersion, SourcePolicy: &policy, Git: GitMetadata{Head: strings.Repeat("a", 40), Describe: "v1.2.3-4-gaaaaaaa"}}
	if err := ValidateManifest(manifest); err != nil {
		t.Fatal(err)
	}
	var first string
	for _, scope := range policy.Scopes {
		projected, err := ProjectSource(manifest, nil, scope)
		if err != nil {
			t.Fatal(err)
		}
		if err := ValidateManifest(projected.Manifest); err != nil {
			t.Fatal(err)
		}
		if scope.GitDescribe != (projected.Manifest.Git.Describe != "") || first == projected.Manifest.SnapshotDigest {
			t.Fatalf("bad projection %+v", projected.Manifest)
		}
		first = projected.Manifest.SnapshotDigest
	}
	for _, bad := range []string{"", "v1-1-gbbbbbbb", "v1-2-gaaaaaaa\n", "v1$(id)-2-gaaaaaaa", strings.Repeat("a", 257) + "1-1-gaaaaaaa"} {
		manifest.Git.Describe = bad
		if err := ValidateManifest(manifest); err == nil {
			t.Errorf("accepted %q", bad)
		}
	}
}
