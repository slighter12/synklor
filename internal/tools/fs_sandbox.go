package tools

import (
	"bufio"
	"bytes"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"regexp"
	"slices"
	"strings"

	"github.com/slighter12/synklor/internal/workspace"
)

const (
	maxReadBytes   = 64 << 10 // per read_file reply
	maxFileBytes   = 4 << 20  // largest file the tools open
	maxMatches     = 200
	maxLinkDepth   = 16
	maxMatchedLine = 300
)

// repoContextNames are instruction files other coding tools load by themselves.
// They are hidden when the target project's own rules must not steer the agents.
var repoContextNames = []string{
	"claude.md", "claude.local.md", "agents.md", "agents.override.md", "gemini.md",
	".cursorrules", ".windsurfrules", "copilot-instructions.md",
	".claude", ".codex", ".cursor", ".pi", ".agents",
}

// Sandbox gives file access confined to one worktree by os.Root.
type Sandbox struct {
	root         *os.Root
	allowRepoCtx bool
	protection   workspace.Protection
}

// OpenSandbox opens the worktree. Close must be called.
func OpenSandbox(worktree string, allowRepoCtx bool, p workspace.Protection) (*Sandbox, error) {
	if worktree == "" {
		return nil, errors.New("sandbox: worktree path is required")
	}
	if err := p.Validate(); err != nil {
		return nil, err
	}
	root, err := os.OpenRoot(worktree)
	if err != nil {
		return nil, fmt.Errorf("sandbox: %w", err)
	}
	return &Sandbox{root: root, allowRepoCtx: allowRepoCtx, protection: p}, nil
}

// Close releases the worktree handle.
func (s *Sandbox) Close() error { return s.root.Close() }

// hidden reports whether rel must be invisible to agents.
func (s *Sandbox) hidden(rel string) bool {
	return slices.ContainsFunc(strings.Split(strings.ToLower(rel), "/"), func(part string) bool {
		return part == ".git" || (!s.allowRepoCtx && slices.Contains(repoContextNames, part))
	})
}

// resolve cleans name and follows symlinks by hand, so that access rules apply to
// the real file and a link cannot alias a hidden or protected path. os.Root still
// enforces the boundary on every later operation. Missing components are kept.
func (s *Sandbox) resolve(name string) (string, error) {
	if !filepath.IsLocal(name) {
		return "", fmt.Errorf("path %q must be relative and stay inside the worktree", name)
	}
	pending := strings.Split(path.Clean(filepath.ToSlash(name)), "/")
	done := "."
	for links := 0; len(pending) > 0; {
		next := path.Join(done, pending[0])
		pending = pending[1:]
		info, err := s.root.Lstat(next)
		if errors.Is(err, fs.ErrNotExist) {
			done = path.Join(append([]string{next}, pending...)...)
			break
		}
		if err != nil {
			return "", err
		}
		if info.Mode()&fs.ModeSymlink == 0 {
			done = next
			continue
		}
		if links++; links > maxLinkDepth {
			return "", fmt.Errorf("path %q: too many symlinks", name)
		}
		target, err := workspace.Readlink(s.root, next)
		if err != nil {
			return "", err
		}
		joined := path.Join(done, target)
		if path.IsAbs(target) || !filepath.IsLocal(joined) {
			return "", fmt.Errorf("path %q: symlink leaves the worktree", name)
		}
		pending = append(strings.Split(joined, "/"), pending...)
		done = "."
	}
	if s.hidden(done) {
		return "", fmt.Errorf("path %q is not available", name)
	}
	return done, nil
}

func (s *Sandbox) load(rel string) (data []byte, err error) {
	info, err := s.root.Lstat(rel)
	if err != nil {
		return nil, err
	}
	if !info.Mode().IsRegular() {
		return nil, fmt.Errorf("%s is not a regular file", rel)
	}
	if info.Size() > maxFileBytes {
		return nil, fmt.Errorf("%s is larger than %d bytes", rel, maxFileBytes)
	}
	f, err := s.root.Open(rel)
	if err != nil {
		return nil, err
	}
	defer func() { err = errors.Join(err, f.Close()) }()
	return io.ReadAll(io.LimitReader(f, maxFileBytes))
}

// ReadFile returns numbered lines starting at line start (1-based).
func (s *Sandbox) ReadFile(name string, start, count int) (string, error) {
	rel, err := s.resolve(name)
	if err != nil {
		return "", err
	}
	data, err := s.load(rel)
	if err != nil {
		return "", err
	}
	if bytes.IndexByte(data, 0) >= 0 {
		return "", fmt.Errorf("%s is a binary file", name)
	}
	lines := strings.SplitAfter(string(data), "\n")
	if lines[len(lines)-1] == "" {
		lines = lines[:len(lines)-1]
	}
	if len(lines) == 0 {
		return "(empty file)", nil
	}
	start = max(start, 1)
	if start > len(lines) {
		return "", fmt.Errorf("%s has only %d lines", name, len(lines))
	}
	var out strings.Builder
	for i := start - 1; i < len(lines); i++ {
		if (count > 0 && i-start+1 >= count) || out.Len()+len(lines[i]) > maxReadBytes {
			if i == start-1 {
				return "", fmt.Errorf("%s: line %d is too long to show", name, start)
			}
			fmt.Fprintf(&out, "... (%d more lines; continue with start_line=%d)\n", len(lines)-i, i+1)
			break
		}
		fmt.Fprintf(&out, "%d\t%s", i+1, lines[i])
	}
	return out.String(), nil
}

// ListDir lists one directory; subdirectories end in "/".
func (s *Sandbox) ListDir(name string) (string, error) {
	rel, err := s.resolve(name)
	if err != nil {
		return "", err
	}
	entries, err := fs.ReadDir(s.root.FS(), rel)
	if err != nil {
		return "", err
	}
	var out strings.Builder
	for _, e := range entries {
		if s.hidden(path.Join(rel, e.Name())) {
			continue
		}
		out.WriteString(e.Name())
		if e.IsDir() {
			out.WriteByte('/')
		}
		out.WriteByte('\n')
	}
	if out.Len() == 0 {
		return "(empty directory)", nil
	}
	return out.String(), nil
}

// SearchText searches regular text files under name with an RE2 expression.
func (s *Sandbox) SearchText(expr, name string) (string, error) {
	re, err := regexp.Compile(expr)
	if err != nil {
		return "", err
	}
	rel, err := s.resolve(name)
	if err != nil {
		return "", err
	}
	var out strings.Builder
	matches, skipped := 0, 0
	err = fs.WalkDir(s.root.FS(), rel, func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if s.hidden(p) {
			if d.IsDir() {
				return fs.SkipDir
			}
			return nil
		}
		if !d.Type().IsRegular() {
			return nil
		}
		info, err := d.Info()
		if err != nil {
			return err
		}
		if info.Size() > maxFileBytes {
			skipped++
			return nil
		}
		data, err := s.load(p)
		if err != nil {
			return err
		}
		if bytes.IndexByte(data, 0) >= 0 {
			return nil
		}
		sc := bufio.NewScanner(bytes.NewReader(data))
		sc.Buffer(nil, maxFileBytes+1)
		for n := 1; sc.Scan(); n++ {
			if !re.Match(sc.Bytes()) {
				continue
			}
			if matches++; matches > maxMatches {
				return fs.SkipAll
			}
			fmt.Fprintf(&out, "%s:%d:%s\n", p, n, clip(sc.Text(), maxMatchedLine))
		}
		return sc.Err()
	})
	if err != nil {
		return "", err
	}
	if matches > maxMatches {
		fmt.Fprintf(&out, "(stopped after %d matches; narrow the search)\n", maxMatches)
	}
	if skipped > 0 {
		fmt.Fprintf(&out, "(%d files over %d bytes were not searched)\n", skipped, maxFileBytes)
	}
	if out.Len() == 0 {
		return "(no matches)", nil
	}
	return out.String(), nil
}

// Edit is one change of an apply_patch call.
type Edit struct {
	Path    string `json:"path"`
	Op      string `json:"op"` // create, update or delete
	OldText string `json:"old_text,omitempty"`
	NewText string `json:"new_text,omitempty"`
}

type pendingFile struct {
	original []byte // nil when the file did not exist
	content  []byte // nil when the file is deleted
}

// ApplyPatch validates every edit before it writes anything and undoes partial
// writes on failure. It returns the changed paths.
func (s *Sandbox) ApplyPatch(edits []Edit) ([]string, error) {
	files := map[string]*pendingFile{}
	var order []string
	for i, e := range edits {
		rel, err := s.resolve(e.Path)
		if err != nil {
			return nil, fmt.Errorf("edit %d: %w", i+1, err)
		}
		if reason := s.protection.Check(rel); reason != "" {
			return nil, fmt.Errorf("edit %d: %s is protected: %s", i+1, rel, reason)
		}
		f := files[rel]
		if f == nil {
			f = &pendingFile{}
			data, err := s.load(rel)
			switch {
			case err == nil:
				f.original = append([]byte{}, data...) // never nil, even for an empty file
				f.content = f.original
			case !errors.Is(err, fs.ErrNotExist):
				return nil, fmt.Errorf("edit %d: %w", i+1, err)
			}
			files[rel] = f
			order = append(order, rel)
		}
		if err := f.apply(e); err != nil {
			return nil, fmt.Errorf("edit %d: %s: %w", i+1, rel, err)
		}
	}
	for i, rel := range order {
		if err := s.store(rel, files[rel].content); err != nil {
			for _, done := range order[:i+1] {
				err = errors.Join(err, s.store(done, files[done].original))
			}
			return nil, fmt.Errorf("write %s: %w", rel, err)
		}
	}
	return order, nil
}

func (f *pendingFile) apply(e Edit) error {
	switch e.Op {
	case "create":
		if f.content != nil {
			return errors.New("already exists; use op \"update\"")
		}
		f.content = append([]byte{}, e.NewText...)
	case "update":
		if f.content == nil {
			return fs.ErrNotExist
		}
		if e.OldText == "" {
			return errors.New("old_text is required")
		}
		if n := bytes.Count(f.content, []byte(e.OldText)); n != 1 {
			return fmt.Errorf("old_text occurs %d times; it must match exactly once", n)
		}
		f.content = bytes.Replace(f.content, []byte(e.OldText), []byte(e.NewText), 1)
		if f.content == nil {
			f.content = []byte{}
		}
	case "delete":
		if f.content == nil {
			return fs.ErrNotExist
		}
		f.content = nil
	default:
		return fmt.Errorf("unknown op %q", e.Op)
	}
	return nil
}

// store makes rel hold content, or removes it when content is nil.
func (s *Sandbox) store(rel string, content []byte) (err error) {
	if content == nil {
		if err := s.root.Remove(rel); err != nil && !errors.Is(err, fs.ErrNotExist) {
			return err
		}
		return nil
	}
	// os.Root has no MkdirAll in Go 1.24.
	for i, c := range rel {
		if c == '/' {
			if err := s.root.Mkdir(rel[:i], 0o755); err != nil && !errors.Is(err, fs.ErrExist) {
				return err
			}
		}
	}
	f, err := s.root.OpenFile(rel, os.O_WRONLY|os.O_CREATE|os.O_TRUNC, 0o644)
	if err != nil {
		return err
	}
	defer func() { err = errors.Join(err, f.Close()) }()
	_, err = f.Write(content)
	return err
}

func clip(s string, n int) string {
	if len(s) <= n {
		return s
	}
	return strings.ToValidUTF8(s[:n], "") + "..."
}
