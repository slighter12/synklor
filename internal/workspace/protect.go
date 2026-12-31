package workspace

import (
	"fmt"
	"path"
	"slices"
	"strings"
)

// DefaultProtected lists paths no agent may change: CI definitions and the
// configuration that decides what the checks enforce. A pattern ending in "/"
// covers a directory; a pattern without any other slash matches at every depth.
var DefaultProtected = []string{
	".github/", ".circleci/", ".buildkite/", ".gitlab-ci.yml", "Jenkinsfile", "azure-pipelines.yml",
	".golangci.*", ".eslintrc*", "eslint.config.*", ".pre-commit-config.yaml",
	"pytest.ini", "tox.ini", ".flake8", "ruff.toml", "jest.config.*", "vitest.config.*",
	".gitattributes", ".gitmodules",
}

var testPatterns = []string{
	"*_test.go", "testdata/", "test_*.py", "*_test.py", "conftest.py",
	"*.test.*", "*.spec.*", "__tests__/",
}

// IsTestFile reports whether rel looks like a test or a test fixture.
func IsTestFile(rel string) bool {
	return slices.ContainsFunc(testPatterns, func(p string) bool { return matchPattern(p, rel) })
}

// Protection decides which worktree paths are off limits.
type Protection struct {
	Patterns []string `json:"patterns"`
	Files    []string `json:"files"`            // exact paths, such as test files of the base commit
	Waived   []string `json:"waived,omitempty"` // exact paths a human released
}

// Validate rejects malformed patterns, which would otherwise never match.
func (p Protection) Validate() error {
	for _, pat := range p.Patterns {
		if _, err := path.Match(strings.TrimSuffix(pat, "/"), "x"); err != nil || strings.Trim(pat, "/") == "" {
			return fmt.Errorf("protected path pattern %q is invalid", pat)
		}
	}
	return nil
}

// Check returns why rel is protected, or "" when it may be changed. rel must be
// a clean slash-separated path. A .git component is protected unconditionally.
func (p Protection) Check(rel string) string {
	for _, part := range strings.Split(rel, "/") {
		if strings.EqualFold(part, ".git") {
			return "git metadata is never writable"
		}
	}
	if slices.Contains(p.Waived, rel) {
		return ""
	}
	if slices.Contains(p.Files, rel) {
		return "acceptance test of the base commit"
	}
	for _, pat := range p.Patterns {
		if matchPattern(pat, rel) {
			return fmt.Sprintf("matches protected pattern %q", pat)
		}
	}
	return ""
}

func matchPattern(pat, rel string) bool {
	dir := strings.HasSuffix(pat, "/")
	pat = strings.TrimSuffix(pat, "/")
	anchored := strings.Contains(pat, "/")
	parts := strings.Split(rel, "/")
	for i := range parts {
		if !dir && i != len(parts)-1 {
			continue
		}
		candidate := parts[i]
		if anchored {
			candidate = strings.Join(parts[:i+1], "/")
		}
		// Validate has rejected malformed patterns.
		if ok, err := path.Match(strings.TrimPrefix(pat, "/"), candidate); err == nil && ok && (!dir || i < len(parts)-1) {
			return true
		}
	}
	return false
}
