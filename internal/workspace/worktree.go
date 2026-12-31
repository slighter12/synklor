package workspace

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
)

var validID = regexp.MustCompile(`^[a-z0-9][a-z0-9-]{0,62}$`)

// Worktree is an isolated checkout named synklor-<id> on branch synklor/<id>.
type Worktree struct {
	ID         string `json:"id"`
	RepoPath   string `json:"repo_path"`
	Path       string `json:"path"`
	Branch     string `json:"branch"`
	BaseCommit string `json:"base_commit"`
	CommonDir  string `json:"common_dir"` // the repository's shared .git directory
}

// Create adds a worktree for repoPath at baseRef under parentDir. Uncommitted
// changes of the source checkout are not carried over.
func Create(ctx context.Context, repoPath, parentDir, id, baseRef string) (*Worktree, error) {
	if !validID.MatchString(id) {
		return nil, fmt.Errorf("worktree: invalid id %q", id)
	}
	if repoPath == "" || parentDir == "" || baseRef == "" {
		return nil, errors.New("worktree: repository, parent directory and base ref are required")
	}
	repo, err := gitLine(ctx, repoPath, "rev-parse", "--show-toplevel")
	if err != nil {
		return nil, fmt.Errorf("worktree: %s is not a git repository: %w", repoPath, err)
	}
	common, err := gitLine(ctx, repo, "rev-parse", "--path-format=absolute", "--git-common-dir")
	if err != nil {
		return nil, err
	}
	base, err := gitLine(ctx, repo, "rev-parse", "--verify", "--end-of-options", baseRef+"^{commit}")
	if err != nil {
		return nil, fmt.Errorf("worktree: base ref: %w", err)
	}
	parent, err := filepath.Abs(parentDir)
	if err != nil {
		return nil, err
	}
	if err := os.MkdirAll(parent, 0o755); err != nil {
		return nil, err
	}
	w := &Worktree{
		ID:         id,
		RepoPath:   repo,
		Path:       filepath.Join(parent, "synklor-"+id),
		Branch:     "synklor/" + id,
		BaseCommit: base,
		CommonDir:  common,
	}
	if _, err := git(ctx, repo, "worktree", "add", "-b", w.Branch, w.Path, base); err != nil {
		return nil, err
	}
	return w, nil
}

// Remove deletes the checkout and its high-water tag. The branch, which holds
// the committed work, is deleted only when deleteBranch is set.
func (w *Worktree) Remove(ctx context.Context, deleteBranch bool) error {
	_, err := git(ctx, w.RepoPath, "worktree", "remove", "--force", w.Path)
	if err != nil {
		return err
	}
	tag, err := gitLine(ctx, w.RepoPath, "tag", "--list", w.highWaterTag())
	if err != nil {
		return err
	}
	if tag != "" {
		if _, err := git(ctx, w.RepoPath, "tag", "-d", tag); err != nil {
			return err
		}
	}
	if deleteBranch {
		_, err = git(ctx, w.RepoPath, "branch", "-D", w.Branch)
	}
	return err
}

// Snapshot commits the complete tree, ignored files included, and returns HEAD.
// It creates no commit when nothing changed.
func (w *Worktree) Snapshot(ctx context.Context, message string) (string, error) {
	if _, err := git(ctx, w.Path, "add", "-A", "-f"); err != nil {
		return "", err
	}
	status, err := git(ctx, w.Path, "status", "--porcelain")
	if err != nil {
		return "", err
	}
	if len(status) > 0 {
		if _, err := git(ctx, w.Path, "commit", "-q", "-m", message); err != nil {
			return "", err
		}
	}
	return gitLine(ctx, w.Path, "rev-parse", "HEAD")
}

// ResetTo discards everything after commit, untracked files included.
func (w *Worktree) ResetTo(ctx context.Context, commit string) error {
	if _, err := git(ctx, w.Path, "reset", "-q", "--hard", commit); err != nil {
		return err
	}
	_, err := git(ctx, w.Path, "clean", "-q", "-ffdx")
	return err
}

func (w *Worktree) highWaterTag() string { return "synklor-" + w.ID + "-high-water" }

// MarkHighWater points the run's high-water tag at commit.
func (w *Worktree) MarkHighWater(ctx context.Context, commit string) error {
	_, err := git(ctx, w.Path, "tag", "-f", w.highWaterTag(), commit)
	return err
}

// HighWater resolves the commit recorded by MarkHighWater.
func (w *Worktree) HighWater(ctx context.Context) (string, error) {
	return gitLine(ctx, w.Path, "rev-parse", "--verify", "refs/tags/"+w.highWaterTag()+"^{commit}")
}

// Change is one path that differs from a commit. Status is A, M, D or T.
type Change struct {
	Path   string `json:"path"`
	Status string `json:"status"`
}

// Changes lists every path that differs from commit. Renames appear as a
// deletion plus an addition; untracked and ignored files count as additions.
func (w *Worktree) Changes(ctx context.Context, commit string) ([]Change, error) {
	out, err := git(ctx, w.Path, "diff", "--name-status", "-z", "--no-renames", "--no-ext-diff", commit, "--")
	if err != nil {
		return nil, err
	}
	fields := splitNUL(out)
	if len(fields)%2 != 0 {
		return nil, fmt.Errorf("git diff: malformed name-status output")
	}
	var changes []Change
	for i := 0; i < len(fields); i += 2 {
		changes = append(changes, Change{Path: fields[i+1], Status: fields[i]})
	}
	out, err = git(ctx, w.Path, "ls-files", "--others", "-z")
	if err != nil {
		return nil, err
	}
	for _, p := range splitNUL(out) {
		changes = append(changes, Change{Path: p, Status: "A"})
	}
	slices.SortFunc(changes, func(a, b Change) int { return strings.Compare(a.Path, b.Path) })
	return changes, nil
}

// DiffSize returns the number of files and lines that differ from commit.
// Callers snapshot first; untracked files are not counted.
func (w *Worktree) DiffSize(ctx context.Context, commit string) (files, lines int, err error) {
	out, err := git(ctx, w.Path, "diff", "--numstat", "-z", "--no-renames", "--no-ext-diff", commit, "--")
	if err != nil {
		return 0, 0, err
	}
	for _, row := range splitNUL(out) {
		cols := strings.SplitN(row, "\t", 3)
		if len(cols) != 3 {
			return 0, 0, fmt.Errorf("git diff: malformed numstat row %q", row)
		}
		files++
		for _, c := range cols[:2] {
			if c == "-" { // binary file
				continue
			}
			n, err := strconv.Atoi(c)
			if err != nil {
				return 0, 0, fmt.Errorf("git diff: numstat: %w", err)
			}
			lines += n
		}
	}
	return files, lines, nil
}

// Diff returns the unified diff against commit.
func (w *Worktree) Diff(ctx context.Context, commit string) (string, error) {
	out, err := git(ctx, w.Path, "diff", "--no-ext-diff", "--no-textconv", commit, "--")
	return string(out), err
}

// FilesAt lists all files tracked at commit.
func (w *Worktree) FilesAt(ctx context.Context, commit string) ([]string, error) {
	out, err := git(ctx, w.Path, "ls-tree", "-r", "-z", "--name-only", "--full-tree", commit)
	return splitNUL(out), err
}

// ReadAt returns the content of path at commit; ok is false when it is absent.
func (w *Worktree) ReadAt(ctx context.Context, commit, path string) (data []byte, ok bool, err error) {
	names, err := git(ctx, w.Path, "ls-tree", "-z", "--name-only", "--full-tree", commit, "--", ":(literal)"+path)
	if err != nil {
		return nil, false, err
	}
	if len(names) == 0 {
		return nil, false, nil
	}
	data, err = git(ctx, w.Path, "cat-file", "blob", commit+":"+path)
	return data, err == nil, err
}

// IsDirty reports whether the checkout at dir has uncommitted changes.
func IsDirty(ctx context.Context, dir string) (bool, error) {
	out, err := git(ctx, dir, "status", "--porcelain")
	return len(out) > 0, err
}
