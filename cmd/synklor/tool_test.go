package main

import (
	"bytes"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/slighter12/synklor/internal/agent"
	"github.com/slighter12/synklor/internal/tools"
)

func TestToolCommand(t *testing.T) {
	wt := t.TempDir()
	if err := os.WriteFile(filepath.Join(wt, "a.txt"), []byte("CONTENT"), 0o644); err != nil {
		t.Fatal(err)
	}
	session := filepath.Join(t.TempDir(), "session.json")
	if err := tools.SaveSession(session, tools.Session{
		Round: 1, Role: agent.RoleReviewer, Label: "r", WorktreePath: wt, RunDir: t.TempDir(),
		AllowedTools: []string{tools.ReadFile, tools.SubmitResult}, ResultSchema: map[string]any{"type": "object"},
	}); err != nil {
		t.Fatal(err)
	}
	call := func(args ...string) (int, string, string) {
		var stdout, stderr bytes.Buffer
		code := dispatch(args, strings.NewReader(`{"path":"a.txt"}`), &stdout, &stderr)
		return code, stdout.String(), stderr.String()
	}
	if code, _, stderr := call("tool", "read_file"); code != 1 || !strings.Contains(stderr, tools.SessionEnv) {
		t.Errorf("without a session: %d %q", code, stderr)
	}
	t.Setenv(tools.SessionEnv, session)
	if code, stdout, stderr := call("tool", "read_file"); code != 0 || !strings.Contains(stdout, "CONTENT") {
		t.Errorf("read_file: %d %q %q", code, stdout, stderr)
	}
	if code, stdout, _ := call("tool", "apply_patch"); code != 0 || !strings.Contains(stdout, `"is_error":true`) {
		t.Errorf("tool outside the session: %d %q", code, stdout)
	}
	if code, _, _ := call("tool"); code != 2 {
		t.Errorf("missing name: %d", code)
	}
}
