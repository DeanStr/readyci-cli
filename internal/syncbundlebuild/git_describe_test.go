package syncbundlebuild

import (
	"bytes"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/DeanStr/readyci-cli/pkg/syncbundle"
)

func TestGitDescribeTiedToSnapshotAndDelta(t *testing.T) {
	repo := t.TempDir()
	initRepo(t, repo)
	write := func(name, value string) {
		t.Helper()
		if err := os.WriteFile(filepath.Join(repo, name), []byte(value), 0644); err != nil {
			t.Fatal(err)
		}
	}
	write("pkg", "initial")
	runGitTest(t, repo, "add", "pkg")
	runGitTest(t, repo, "commit", "-m", "init")
	opts := BuildOptions{GitDescribe: true}
	snapshot := func(opts BuildOptions) syncbundle.Manifest {
		t.Helper()
		m, err := SnapshotWithOptions(t.Context(), repo, opts)
		if err != nil {
			t.Fatal(err)
		}
		return m
	}
	if m := snapshot(BuildOptions{}); m.Git.Describe != "" {
		t.Fatal("unexpected description")
	}
	if _, err := SnapshotWithOptions(t.Context(), repo, opts); err == nil || !strings.Contains(err.Error(), "reachable version tag") {
		t.Fatalf("missing tags: %v", err)
	}
	runGitTest(t, repo, "config", "core.abbrev", "5")
	runGitTest(t, repo, "tag", "v1.2.3-rc1")
	runGitTest(t, repo, "commit", "--allow-empty", "-m", "next")
	write(".readyci.yml", "config")
	var full, base, delta, merged bytes.Buffer
	before, err := BuildWithOptions(t.Context(), repo, &full, opts)
	if err != nil {
		t.Fatal(err)
	}
	if d := before.Manifest.Git.Describe; d != "v1.2.3-rc1-1-g"+before.Manifest.Git.Head {
		t.Fatalf("description: %s", d)
	}
	if _, err := syncbundle.WriteBaselineBundle(&full, &base); err != nil {
		t.Fatal(err)
	}
	runGitTest(t, repo, "tag", "v1.2.3")
	after := snapshot(opts)
	if !strings.HasPrefix(after.Git.Describe, "v1.2.3-0-g") || after.SnapshotDigest == before.Manifest.SnapshotDigest || after.BaselineKey != before.Manifest.BaselineKey {
		t.Fatal("tag change must invalidate the workspace and preserve the reusable baseline")
	}
	opts.OmitBaseline = true
	if _, err := BuildWithOptions(t.Context(), repo, &delta, opts); err != nil {
		t.Fatal(err)
	}
	if got, err := syncbundle.RehydrateDeltaBundle(&base, &delta, &merged); err != nil || got.Git.Describe != after.Git.Describe || got.SnapshotDigest != after.SnapshotDigest {
		t.Fatalf("merged %q: %v", got.Git.Describe, err)
	}
	write("pkg", "changed")
	if !strings.HasSuffix(snapshot(opts).Git.Describe, "-dirty") {
		t.Fatal("tracked change is clean")
	}
	opts.ChangeMode = "staged"
	if snapshot(opts).Git.Describe != after.Git.Describe {
		t.Fatal("unstaged edit affected staged version")
	}
	runGitTest(t, repo, "add", "pkg")
	if !strings.HasSuffix(snapshot(opts).Git.Describe, "-dirty") {
		t.Fatal("staged change is clean")
	}
	write(".git/shallow", after.Git.Head+"\n")
	if _, err := SnapshotWithOptions(t.Context(), repo, opts); err == nil || !strings.Contains(err.Error(), "--unshallow") {
		t.Fatalf("shallow: %v", err)
	}
}
