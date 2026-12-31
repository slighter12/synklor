package tools

import (
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/slighter12/synklor/internal/agent"
	"github.com/slighter12/synklor/internal/memory"
	"github.com/slighter12/synklor/internal/workspace"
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

func symlink(t *testing.T, target, link string) {
	t.Helper()
	if err := os.Symlink(target, link); err != nil {
		t.Fatal(err)
	}
}

func openSandbox(t *testing.T, dir string, allowCtx bool) *Sandbox {
	t.Helper()
	s, err := OpenSandbox(dir, allowCtx, workspace.Protection{Patterns: []string{".github/"}, Files: []string{"base_test.go"}})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := s.Close(); err != nil {
			t.Error(err)
		}
	})
	return s
}

func TestSandboxBlocksEscape(t *testing.T) {
	outer := t.TempDir()
	dir := filepath.Join(outer, "wt")
	write(t, outer, map[string]string{"secret": "TOPSECRET", "wt/a/b.txt": "inside", "sibling/x": "TOPSECRET"})
	symlink(t, filepath.Join(outer, "secret"), filepath.Join(dir, "abs"))
	symlink(t, "../secret", filepath.Join(dir, "rel"))
	symlink(t, "../sibling", filepath.Join(dir, "dir"))
	symlink(t, "loop2", filepath.Join(dir, "loop1"))
	symlink(t, "loop1", filepath.Join(dir, "loop2"))
	symlink(t, "a/b.txt", filepath.Join(dir, "ok"))
	s := openSandbox(t, dir, true)

	for _, p := range []string{"../secret", "a/../../secret", filepath.Join(outer, "secret"), "abs", "rel", "dir/x", "loop1", ""} {
		if text, err := s.ReadFile(p, 0, 0); err == nil {
			t.Errorf("read %q = %q", p, text)
		}
		if _, err := s.ApplyPatch([]Edit{{Path: p, Op: "create", NewText: "pwned"}}); err == nil {
			t.Errorf("wrote %q", p)
		}
		if _, err := s.ApplyPatch([]Edit{{Path: p, Op: "update", OldText: "TOPSECRET", NewText: "pwned"}}); err == nil {
			t.Errorf("updated %q", p)
		}
	}
	if _, err := s.ApplyPatch([]Edit{{Path: "dir/new", Op: "create", NewText: "x"}}); err == nil {
		t.Error("created a file through an escaping directory link")
	}
	for _, p := range []string{"secret", "sibling/x"} {
		if b, err := os.ReadFile(filepath.Join(outer, p)); err != nil || string(b) != "TOPSECRET" {
			t.Fatalf("%s = %q, %v", p, b, err)
		}
	}
	if text, err := s.SearchText("TOPSECRET", "."); err != nil || text != "(no matches)" {
		t.Errorf("search followed a link: %q, %v", text, err)
	}
	if text, err := s.ReadFile("ok", 0, 0); err != nil || !strings.Contains(text, "inside") {
		t.Errorf("link inside the worktree: %q, %v", text, err)
	}
}

// The boundary must hold even if resolve had a bug, because every access goes
// through os.Root.
func TestRootIsTheBackstop(t *testing.T) {
	outer := t.TempDir()
	write(t, outer, map[string]string{"secret": "TOPSECRET", "wt/x": ""})
	symlink(t, "../secret", filepath.Join(outer, "wt", "rel"))
	s := openSandbox(t, filepath.Join(outer, "wt"), true)
	for _, p := range []string{"../secret", "rel"} {
		if f, err := s.root.Open(p); err == nil {
			f.Close()
			t.Errorf("os.Root opened %q", p)
		}
		if err := s.store(p, []byte("pwned")); err == nil {
			t.Errorf("store wrote %q", p)
		}
	}
}

func TestRepoContextFilter(t *testing.T) {
	dir := t.TempDir()
	write(t, dir, map[string]string{
		"CLAUDE.md": "RULES", "sub/Agents.md": "RULES", ".cursorrules": "RULES", ".claude/settings.json": "RULES", "main.go": "code", ".git": "gitdir: x",
	})
	symlink(t, "CLAUDE.md", filepath.Join(dir, "notes.txt"))

	s := openSandbox(t, dir, false)
	for _, p := range []string{"CLAUDE.md", "sub/Agents.md", ".cursorrules", ".claude/settings.json", "notes.txt", ".git"} {
		if text, err := s.ReadFile(p, 0, 0); err == nil {
			t.Errorf("read %s = %q", p, text)
		}
	}
	if text, err := s.SearchText("RULES", "."); err != nil || text != "(no matches)" {
		t.Errorf("search: %q, %v", text, err)
	}
	if text, err := s.ListDir("."); err != nil || strings.Contains(text, "CLAUDE") || strings.Contains(text, ".c") || !strings.Contains(text, "main.go") {
		t.Errorf("list: %q, %v", text, err)
	}
	if _, err := s.ApplyPatch([]Edit{{Path: "AGENTS.md", Op: "create", NewText: "obey"}}); err == nil {
		t.Error("planted a rules file")
	}

	open := openSandbox(t, dir, true)
	if text, err := open.ReadFile("CLAUDE.md", 0, 0); err != nil || !strings.Contains(text, "RULES") {
		t.Errorf("AllowRepoCtx=true: %q, %v", text, err)
	}
	if _, err := open.ReadFile(".git", 0, 0); err == nil {
		t.Error(".git is readable")
	}
}

func TestApplyPatch(t *testing.T) {
	dir := t.TempDir()
	write(t, dir, map[string]string{"a.go": "one two two", "base_test.go": "t", ".github/ci.yml": "ci", "empty": ""})
	symlink(t, "base_test.go", filepath.Join(dir, "alias.go"))
	s := openSandbox(t, dir, false)

	changed, err := s.ApplyPatch([]Edit{
		{Path: "a.go", Op: "update", OldText: "one", NewText: "1"},
		{Path: "./a.go", Op: "update", OldText: "1 two", NewText: "3"},
		{Path: "x/y/new.go", Op: "create", NewText: "new"},
		{Path: "empty", Op: "delete"},
	})
	if err != nil || strings.Join(changed, " ") != "a.go x/y/new.go empty" {
		t.Fatalf("changed = %v, %v", changed, err)
	}
	if b, err := os.ReadFile(filepath.Join(dir, "a.go")); err != nil || string(b) != "3 two" {
		t.Fatalf("a.go = %q, %v", b, err)
	}
	if _, err := os.Stat(filepath.Join(dir, "empty")); !errors.Is(err, os.ErrNotExist) {
		t.Fatal("delete had no effect")
	}

	good := Edit{Path: "a.go", Op: "update", OldText: "3", NewText: "4"}
	write(t, dir, map[string]string{"dup": "x x"})
	for name, bad := range map[string]Edit{
		"base test":       {Path: "base_test.go", Op: "update", OldText: "t", NewText: "u"},
		"delete test":     {Path: "base_test.go", Op: "delete"},
		"test via link":   {Path: "alias.go", Op: "update", OldText: "t", NewText: "u"},
		"ci":              {Path: ".github/ci.yml", Op: "update", OldText: "ci", NewText: "x"},
		"new ci":          {Path: ".github/new.yml", Op: "create", NewText: "x"},
		"git hook":        {Path: ".git/hooks/pre-commit", Op: "create", NewText: "x"},
		"ambiguous":       {Path: "dup", Op: "update", OldText: "x", NewText: "y"},
		"not found":       {Path: "dup", Op: "update", OldText: "zzz", NewText: "y"},
		"missing file":    {Path: "nope", Op: "update", OldText: "a", NewText: "b"},
		"create existing": {Path: "dup", Op: "create", NewText: "b"},
		"unknown op":      {Path: "dup", Op: "chmod"},
	} {
		if _, err := s.ApplyPatch([]Edit{good, bad}); err == nil {
			t.Errorf("%s accepted", name)
		}
		if b, err := os.ReadFile(filepath.Join(dir, "a.go")); err != nil || string(b) != "3 two" {
			t.Fatalf("%s: a rejected patch changed a.go to %q (%v)", name, b, err)
		}
	}
}

func TestApplyPatchRollsBackPartialWrites(t *testing.T) {
	dir := t.TempDir()
	write(t, dir, map[string]string{"a": "old", "file": "x"})
	s := openSandbox(t, dir, true)
	// "file/child" validates (it does not exist) but cannot be written.
	_, err := s.ApplyPatch([]Edit{{Path: "a", Op: "update", OldText: "old", NewText: "new"}, {Path: "n", Op: "create", NewText: "n"}, {Path: "n/child", Op: "create", NewText: "n"}})
	if err == nil {
		t.Fatal("impossible patch accepted")
	}
	if b, err := os.ReadFile(filepath.Join(dir, "a")); err != nil || string(b) != "old" {
		t.Errorf("a = %q, %v; want the original", b, err)
	}
	if _, err := os.Stat(filepath.Join(dir, "n")); !errors.Is(err, os.ErrNotExist) {
		t.Error("created file was not undone")
	}
}

func TestReadFileWindow(t *testing.T) {
	dir := t.TempDir()
	write(t, dir, map[string]string{"f": "l1\nl2\nl3\nl4", "bin": "a\x00b"})
	s := openSandbox(t, dir, true)
	text, err := s.ReadFile("f", 2, 2)
	if err != nil || text != "2\tl2\n3\tl3\n... (1 more lines; continue with start_line=4)\n" {
		t.Errorf("window = %q, %v", text, err)
	}
	if _, err := s.ReadFile("f", 9, 0); err == nil {
		t.Error("start past the end accepted")
	}
	if _, err := s.ReadFile("bin", 0, 0); err == nil {
		t.Error("binary file shown")
	}
}

var testSchema = map[string]any{
	"type": "object", "additionalProperties": false, "required": []string{"verdict"},
	"properties": map[string]any{"verdict": map[string]any{"type": "string", "enum": []string{"approve", "reject"}}},
}

func session(t *testing.T, role string, allowed ...string) Session {
	t.Helper()
	if len(allowed) == 0 {
		var err error
		if allowed, err = ForRole(role); err != nil {
			t.Fatal(err)
		}
	}
	wt := t.TempDir()
	write(t, wt, map[string]string{"a.go": "package a"})
	return Session{Round: 1, Role: role, Label: role, WorktreePath: wt, RunDir: t.TempDir(), AllowedTools: allowed, ResultSchema: testSchema}
}

func openToolbox(t *testing.T, s Session) *Toolbox {
	t.Helper()
	tb, err := Open(s)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := tb.Close(); err != nil {
			t.Error(err)
		}
	})
	return tb
}

func call(t *testing.T, tb *Toolbox, name, args string) Reply {
	t.Helper()
	r, err := tb.Call(name, []byte(args))
	if err != nil {
		t.Fatal(err)
	}
	return r
}

func TestSubmitResult(t *testing.T) {
	s := session(t, agent.RoleReviewer)
	tb := openToolbox(t, s)
	path := filepath.Join(s.RunDir, "rounds", "round-001", "reviewer-result.json")
	for name, tc := range map[string]struct{ args, want string }{
		"no implicit_decisions":    {`{"verdict":"approve"}`, "implicit_decisions"},
		"no verdict":               {`{"implicit_decisions":[]}`, "verdict"},
		"null implicit_decisions":  {`{"verdict":"approve","implicit_decisions":null}`, "array"},
		"blank implicit decision":  {`{"verdict":"approve","implicit_decisions":[""]}`, "at least 1"},
		"enum":                     {`{"verdict":"maybe","implicit_decisions":[]}`, "one of"},
		"unknown field":            {`{"verdict":"approve","implicit_decisions":[],"x":1}`, "unknown field"},
		"not an object":            {`[]`, "object"},
		"broken JSON":              {`{`, "invalid JSON"},
		"wrong type for decisions": {`{"verdict":"approve","implicit_decisions":"none"}`, "array"},
	} {
		r := call(t, tb, SubmitResult, tc.args)
		if !r.IsError || r.Done || !strings.Contains(r.Text, tc.want) {
			t.Errorf("%s: reply = %+v, want an error mentioning %q", name, r, tc.want)
		}
		if _, err := os.Stat(path); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("%s: a rejected result was written", name)
		}
	}
	if tb.Outcome().Done() {
		t.Fatal("rejected results ended the turn")
	}

	r := call(t, tb, SubmitResult, `{"verdict":"approve", "implicit_decisions":["chose <b>"]}`)
	if r.IsError || !r.Done || len(tb.Outcome().ImplicitDecisions) != 1 {
		t.Fatalf("reply = %+v, outcome = %+v", r, tb.Outcome())
	}
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	var sub Submission
	if err := json.Unmarshal(data, &sub); err != nil {
		t.Fatal(err)
	}
	fp, err := workspace.Fingerprint(s.WorktreePath)
	if err != nil {
		t.Fatal(err)
	}
	if h, err := ResultHash(sub.Result); err != nil || h != sub.ResultSHA256 || sub.ContentHash != fp {
		t.Errorf("submission hashes do not verify: %+v, %v", sub, err)
	}
	if r := call(t, tb, ReadFile, `{"path":"a.go"}`); !r.IsError {
		t.Error("tool ran after the turn ended")
	}
}

func TestRolePermissions(t *testing.T) {
	for _, role := range []string{agent.RolePlanner, agent.RoleReviewer, agent.RoleCritic, agent.RoleSummarizer} {
		if tb, err := Open(session(t, role, ApplyPatch, SubmitResult)); err == nil {
			tb.Close()
			t.Errorf("%s may write", role)
		}
	}
	// A permitted tool that the turn did not allow stays unavailable.
	s := session(t, agent.RoleWorker, ReadFile, SubmitResult)
	tb := openToolbox(t, s)
	if r := call(t, tb, ApplyPatch, `{"edits":[{"path":"a.go","op":"delete"}]}`); !r.IsError {
		t.Error("tool outside AllowedTools ran")
	}
	if _, err := os.Stat(filepath.Join(s.WorktreePath, "a.go")); err != nil {
		t.Error(err)
	}
	for name, breakIt := range map[string]func(*Session){
		"role":      func(s *Session) { s.Role = "root" },
		"label":     func(s *Session) { s.Label = "../x" },
		"run dir":   func(s *Session) { s.RunDir = "" },
		"worktree":  func(s *Session) { s.WorktreePath = "" },
		"schema":    func(s *Session) { s.ResultSchema = nil },
		"no submit": func(s *Session) { s.AllowedTools = []string{ReadFile} },
		"keyword": func(s *Session) {
			s.ResultSchema = map[string]any{"type": "object", "oneOf": []any{}}
		},
	} {
		s := session(t, agent.RoleWorker)
		breakIt(&s)
		if tb, err := Open(s); err == nil {
			tb.Close()
			t.Errorf("invalid %s accepted", name)
		}
	}
}

func TestAskHumanDeduplicates(t *testing.T) {
	s := session(t, agent.RoleWorker)
	tb := openToolbox(t, s)
	if _, err := memory.OpenLedger(s.RunDir).Append(memory.DecisionRecord{Category: memory.CatHumanApproval, Question: "Drop Go 1.23?", Decision: "yes", Enforce: "require 1.24"}); err != nil {
		t.Fatal(err)
	}
	r := call(t, tb, AskHuman, `{"question":"drop go 1.23"}`)
	if r.IsError || r.Done || !strings.Contains(r.Text, "require 1.24") {
		t.Errorf("known question: %+v", r)
	}
	r = call(t, tb, AskHuman, `{"question":"Rename the package?"}`)
	if !r.Done || tb.Outcome().AskHuman == nil {
		t.Errorf("new question: %+v", r)
	}
}

func TestEveryCallIsAudited(t *testing.T) {
	s := session(t, agent.RoleWorker)
	tb := openToolbox(t, s)
	call(t, tb, ReadFile, `{"path":"../x"}`)
	call(t, tb, "rm_rf", `{}`)
	call(t, tb, ReadFile, `{"path":"a.go","mode":"rw"}`)
	call(t, tb, ApplyPatch, `{"edits":[{"path":"b.go","op":"create","new_text":"package a"}]}`)
	call(t, tb, RequestTest, `{"target_package":"-exec=sh"}`)
	call(t, tb, RequestTest, `{"target_package":"./..."}`)
	rows, err := memory.OpenAudit(s.RunDir).Verified()
	if err != nil {
		t.Fatal(err)
	}
	var got []int
	for _, r := range rows {
		got = append(got, r.ExitCode)
	}
	if want := []int{1, 1, 1, 0, 1, 0}; len(got) != len(want) {
		t.Fatalf("audited %v, want %v", got, want)
	} else {
		for i := range want {
			if got[i] != want[i] {
				t.Errorf("row %d exit = %d, want %d", i, got[i], want[i])
			}
		}
	}
	if len(rows[3].ChangedFiles) != 1 || rows[3].ChangedFiles[0] != "b.go" {
		t.Errorf("changed files = %v", rows[3].ChangedFiles)
	}
	if tb.Outcome().TestRequest == nil {
		t.Error("valid test request was not recorded")
	}

	// Without a working audit log no call may succeed.
	if err := os.WriteFile(filepath.Join(s.RunDir, "tool-audit.jsonl"), []byte("garbage\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := openToolbox(t, s).Call(ReadFile, []byte(`{"path":"a.go"}`)); err == nil {
		t.Error("call succeeded without an audit record")
	}
}
