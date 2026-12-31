package workspace

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

func write(t *testing.T, dir string, files map[string]string) {
	t.Helper()
	for name, content := range files {
		p := filepath.Join(dir, name)
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
	}
}

func newRepo(t *testing.T, files map[string]string) string {
	t.Helper()
	dir := t.TempDir()
	write(t, dir, files)
	for _, args := range [][]string{{"init", "-q"}, {"add", "-A"}, {"commit", "-q", "-m", "base"}} {
		if _, err := git(context.Background(), dir, args...); err != nil {
			t.Fatal(err)
		}
	}
	return dir
}

func newWorktree(t *testing.T, files map[string]string) *Worktree {
	t.Helper()
	w, err := Create(context.Background(), newRepo(t, files), t.TempDir(), "r1", "HEAD")
	if err != nil {
		t.Fatal(err)
	}
	return w
}

func fingerprint(t *testing.T, dir string) string {
	t.Helper()
	h, err := Fingerprint(dir)
	if err != nil {
		t.Fatal(err)
	}
	return h
}

func TestWorktreeLifecycle(t *testing.T) {
	ctx := context.Background()
	w := newWorktree(t, map[string]string{"a.txt": "a\n", ".gitignore": "ignored\n"})
	if filepath.Base(w.Path) != "synklor-r1" {
		t.Fatalf("path = %s", w.Path)
	}
	if _, err := Create(ctx, w.RepoPath, filepath.Dir(w.Path), "r1", "HEAD"); err == nil {
		t.Fatal("duplicate worktree accepted")
	}

	write(t, w.Path, map[string]string{"a.txt": "b\n", "new.txt": "n\n", "ignored": "x\n"})
	changes, err := w.Changes(ctx, w.BaseCommit)
	if err != nil {
		t.Fatal(err)
	}
	want := []Change{{"a.txt", "M"}, {"ignored", "A"}, {"new.txt", "A"}}
	if !slices.Equal(changes, want) {
		t.Fatalf("changes = %v, want %v (ignored files must be visible)", changes, want)
	}
	peak, err := w.Snapshot(ctx, "peak")
	if err != nil {
		t.Fatal(err)
	}
	if again, err := w.Snapshot(ctx, "noop"); err != nil || again != peak {
		t.Fatalf("clean snapshot = %s, %v; want %s", again, err, peak)
	}
	if err := w.MarkHighWater(ctx, peak); err != nil {
		t.Fatal(err)
	}
	peakHash := fingerprint(t, w.Path)

	write(t, w.Path, map[string]string{"a.txt": "worse\n", "junk/x": "x"})
	if _, err := w.Snapshot(ctx, "worse"); err != nil {
		t.Fatal(err)
	}
	write(t, w.Path, map[string]string{"untracked": "x"})
	mark, err := w.HighWater(ctx)
	if err != nil || mark != peak {
		t.Fatalf("high water = %s, %v; want %s", mark, err, peak)
	}
	if err := w.ResetTo(ctx, mark); err != nil {
		t.Fatal(err)
	}
	if got := fingerprint(t, w.Path); got != peakHash {
		t.Fatal("reset did not restore the recorded tree")
	}
	files, lines, err := w.DiffSize(ctx, w.BaseCommit)
	if err != nil || files != 3 || lines != 4 {
		t.Fatalf("diff size = %d files, %d lines, %v", files, lines, err)
	}

	if err := w.Remove(ctx, false); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(w.Path); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("worktree still exists: %v", err)
	}
	if got, err := gitLine(ctx, w.RepoPath, "rev-parse", w.Branch); err != nil || got != peak {
		t.Fatalf("branch = %s, %v; the work must survive cleanup", got, err)
	}
	if out, err := gitLine(ctx, w.RepoPath, "tag"); err != nil || out != "" {
		t.Fatalf("tags left behind: %q, %v", out, err)
	}
}

func TestCreateRejects(t *testing.T) {
	ctx := context.Background()
	repo := newRepo(t, map[string]string{"a": "a"})
	for name, args := range map[string][4]string{
		"id traversal": {repo, t.TempDir(), "../x", "HEAD"},
		"unknown ref":  {repo, t.TempDir(), "ok", "nope"},
		"option ref":   {repo, t.TempDir(), "ok", "--all"},
		"empty ref":    {repo, t.TempDir(), "ok", ""},
		"not a repo":   {t.TempDir(), t.TempDir(), "ok", "HEAD"},
	} {
		if _, err := Create(ctx, args[0], args[1], args[2], args[3]); err == nil {
			t.Errorf("%s accepted", name)
		}
	}
}

func TestGitHooksNeverRun(t *testing.T) {
	ctx := context.Background()
	repo := newRepo(t, map[string]string{"a": "a"})
	marker := filepath.Join(t.TempDir(), "ran")
	for _, hook := range []string{"post-checkout", "pre-commit", "post-commit"} {
		p := filepath.Join(repo, ".git", "hooks", hook)
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte("#!/bin/sh\ntouch "+marker+"\n"), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	// Control: the hook does fire for plain git.
	if out, err := exec.Command("git", "-C", repo, "checkout", "-q", "-b", "control").CombinedOutput(); err != nil {
		t.Fatalf("%v: %s", err, out)
	}
	if err := os.Remove(marker); err != nil {
		t.Fatalf("control hook did not run: %v", err)
	}
	w, err := Create(ctx, repo, t.TempDir(), "r1", "HEAD")
	if err != nil {
		t.Fatal(err)
	}
	write(t, w.Path, map[string]string{"a": "b"})
	if _, err := w.Snapshot(ctx, "x"); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(marker); !errors.Is(err, os.ErrNotExist) {
		t.Fatal("a repository hook was executed")
	}
}

func TestFingerprintSensitivity(t *testing.T) {
	base := map[string]string{"a": "1", "d/b": "2"}
	dir := t.TempDir()
	write(t, dir, base)
	original := fingerprint(t, dir)
	if len(original) != 64 {
		t.Fatalf("not a SHA-256: %q", original)
	}
	for name, mutate := range map[string]func(dir string) error{
		"content":    func(d string) error { return os.WriteFile(filepath.Join(d, "a"), []byte("x"), 0o644) },
		"rename":     func(d string) error { return os.Rename(filepath.Join(d, "a"), filepath.Join(d, "c")) },
		"executable": func(d string) error { return os.Chmod(filepath.Join(d, "a"), 0o755) },
		"new link":   func(d string) error { return os.Symlink("a", filepath.Join(d, "l")) },
		"new hidden": func(d string) error { return os.WriteFile(filepath.Join(d, ".x"), nil, 0o644) },
	} {
		dir := t.TempDir()
		write(t, dir, base)
		if fingerprint(t, dir) != original {
			t.Fatal("equal trees have different fingerprints")
		}
		if err := mutate(dir); err != nil {
			t.Fatal(err)
		}
		if fingerprint(t, dir) == original {
			t.Errorf("%s: fingerprint did not change", name)
		}
	}
	links := func(target string) string {
		d := t.TempDir()
		if err := os.Mkdir(filepath.Join(d, "d"), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink(target, filepath.Join(d, "d", "l")); err != nil {
			t.Fatal(err)
		}
		return fingerprint(t, d)
	}
	if links("x") == links("y") {
		t.Error("symlink target is not part of the fingerprint")
	}
	write(t, dir, map[string]string{".git": "gitdir: elsewhere"})
	if fingerprint(t, dir) != original {
		t.Error(".git must not influence the fingerprint")
	}
}

func TestLock(t *testing.T) {
	path := filepath.Join(t.TempDir(), "synklor.lock")
	l, err := AcquireLock(path)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := AcquireLock(path); !errors.Is(err, ErrLocked) || !strings.Contains(err.Error(), "pid ") {
		t.Fatalf("second lock: %v, want ErrLocked naming the owner", err)
	}
	if err := l.Release(); err != nil {
		t.Fatal(err)
	}
	// A leftover file with a foreign PID must not block: the flock is what counts.
	if err := os.WriteFile(path, []byte("1\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	l, err = AcquireLock(path)
	if err != nil {
		t.Fatal(err)
	}
	if err := l.Release(); err != nil {
		t.Fatal(err)
	}
}

func TestProtection(t *testing.T) {
	p := Protection{Patterns: append([]string{"docs/api/"}, DefaultProtected...), Files: []string{"x_test.go", "y_test.go"}, Waived: []string{"y_test.go", ".git/config"}}
	if err := p.Validate(); err != nil {
		t.Fatal(err)
	}
	for _, rel := range []string{".git/hooks/pre-commit", "sub/.GIT/config", ".git", ".git/config", ".github/workflows/ci.yml", "x_test.go", ".golangci.yml", "sub/.eslintrc.json", "docs/api/v1/x.md"} {
		if p.Check(rel) == "" {
			t.Errorf("%s is not protected", rel)
		}
	}
	for _, rel := range []string{"main.go", "new_test.go", "y_test.go", "docs/apix", "x/docs/api/y", ".github", "gitx/a"} {
		if why := p.Check(rel); why != "" {
			t.Errorf("%s is protected: %s", rel, why)
		}
	}
	for _, bad := range []string{"", "/", "a["} {
		if (Protection{Patterns: []string{bad}}).Validate() == nil {
			t.Errorf("pattern %q accepted", bad)
		}
	}
}

func TestIsTestFile(t *testing.T) {
	for rel, want := range map[string]bool{
		"a/b_test.go": true, "testdata/x": true, "a/testdata/b/c": true, "test_x.py": true, "web/a.test.ts": true,
		"a.go": false, "contest.py": false, "testdata.go": false,
	} {
		if IsTestFile(rel) != want {
			t.Errorf("IsTestFile(%q) = %v", rel, !want)
		}
	}
}
