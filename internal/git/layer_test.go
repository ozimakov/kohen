package git

import (
	"context"
	"os"
	"path/filepath"
	"testing"

	gogit "github.com/go-git/go-git/v5"
)

func TestFetchBasePaths(t *testing.T) {
	f := newFixture(t)
	writeFixtureFile(t, f.dir, "org/tls.yaml", "org")
	writeFixtureFile(t, f.dir, "org/logging.conf", "org")
	writeFixtureFile(t, f.dir, "team/tls.yaml", "team")
	writeFixtureFile(t, f.dir, "team/db/pool.yaml", "team")
	repo, err := gogit.PlainOpen(f.dir)
	if err != nil {
		t.Fatal(err)
	}
	wt, err := repo.Worktree()
	if err != nil {
		t.Fatal(err)
	}
	if err := wt.AddWithOptions(&gogit.AddOptions{All: true}); err != nil {
		t.Fatal(err)
	}
	if _, err := wt.Commit("shared", &gogit.CommitOptions{Author: sig()}); err != nil {
		t.Fatal(err)
	}

	c := NewClient(Options{AllowLocalTransport: true})
	ref := Reference{URL: f.dir, Path: "services/app/prod", BasePaths: []string{"org", "team/"}}
	res, err := c.Fetch(context.Background(), ref, nil)
	if err != nil {
		t.Fatal(err)
	}
	for file, want := range map[string]string{
		"app.yaml":     "version: 2\n", // only in path
		"logging.conf": "level=info\n", // path over org
		"tls.yaml":     "team",         // later base over earlier
		"db/pool.yaml": "team",
	} {
		got, err := os.ReadFile(filepath.Join(res.Dir, file))
		if err != nil || string(got) != want {
			t.Errorf("%s = %q, %v; want %q", file, got, err, want)
		}
	}
	if err := res.Cleanup(); err != nil {
		t.Fatal(err)
	}
	for _, dir := range []string{res.Dir, res.WorktreeDir} {
		if _, err := os.Stat(dir); !os.IsNotExist(err) {
			t.Errorf("%s is left after Cleanup: %v", dir, err)
		}
	}

	t.Setenv("TMPDIR", t.TempDir())
	for name, ref := range map[string]Reference{
		"missing base path": {URL: f.dir, Path: "org", BasePaths: []string{"team", "missing"}},
		"file as base path": {URL: f.dir, Path: "org", BasePaths: []string{"team/tls.yaml"}},
		"file as path":      {URL: f.dir, Path: "org/tls.yaml", BasePaths: []string{"team"}},
	} {
		if _, err := c.Fetch(context.Background(), ref, nil); err == nil {
			t.Errorf("%s: want an error", name)
		} else if reason, _ := ReasonOf(err); reason != ReasonPathNotFound {
			t.Errorf("%s: reason = %q, want %q", name, reason, ReasonPathNotFound)
		}
	}
	if left, _ := os.ReadDir(os.TempDir()); len(left) != 0 {
		t.Errorf("failed fetches left %v", left)
	}
}

// A symlink in one layer must not redirect what a later layer writes.
func TestLayerDoesNotWriteThroughSymlinks(t *testing.T) {
	outside, base, top := t.TempDir(), t.TempDir(), t.TempDir()
	for _, name := range []string{"dir", "file"} {
		if err := os.Symlink(filepath.Join(outside, name), filepath.Join(base, name)); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.Mkdir(filepath.Join(outside, "dir"), 0o755); err != nil {
		t.Fatal(err)
	}
	writeFixtureFile(t, outside, "file", "outside")
	writeFixtureFile(t, top, "dir/a", "top")
	writeFixtureFile(t, top, "file", "top")

	dir, err := layer([]string{base, top})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = os.RemoveAll(dir) }()
	for _, name := range []string{"dir/a", "file"} {
		if got, err := os.ReadFile(filepath.Join(dir, name)); err != nil || string(got) != "top" {
			t.Errorf("%s = %q, %v", name, got, err)
		}
	}
	if entries, _ := os.ReadDir(filepath.Join(outside, "dir")); len(entries) != 0 {
		t.Errorf("wrote outside the tree: %v", entries)
	}
	if got, _ := os.ReadFile(filepath.Join(outside, "file")); string(got) != "outside" {
		t.Errorf("changed a file outside the tree: %q", got)
	}
}

func TestLayerReplacesAcrossTypes(t *testing.T) {
	base, top := t.TempDir(), t.TempDir()
	writeFixtureFile(t, base, "a", "file")
	writeFixtureFile(t, base, "b/c", "nested")
	writeFixtureFile(t, top, "a/x", "nested")
	writeFixtureFile(t, top, "b", "file")
	dir, err := layer([]string{base, top})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = os.RemoveAll(dir) }()
	for name, want := range map[string]string{"a/x": "nested", "b": "file"} {
		if got, err := os.ReadFile(filepath.Join(dir, name)); err != nil || string(got) != want {
			t.Errorf("%s = %q, %v; want %q", name, got, err, want)
		}
	}
}
