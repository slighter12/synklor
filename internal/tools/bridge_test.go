package tools

import (
	"bytes"
	"encoding/json"
	"path/filepath"
	"strings"
	"testing"

	"github.com/slighter12/synklor/internal/agent"
)

func TestServeCall(t *testing.T) {
	s := session(t, agent.RoleReviewer)
	path := filepath.Join(s.RunDir, "session.json")
	if err := SaveSession(path, s); err != nil {
		t.Fatal(err)
	}
	serve := func(name, args string) Reply {
		t.Helper()
		var out bytes.Buffer
		if err := ServeCall(path, name, strings.NewReader(args), &out); err != nil {
			t.Fatal(err)
		}
		var r Reply
		if err := json.Unmarshal(out.Bytes(), &r); err != nil {
			t.Fatal(err)
		}
		return r
	}
	if r := serve(ReadFile, `{"path":"../../etc/passwd"}`); !r.IsError {
		t.Errorf("escape: %+v", r)
	}
	if r := serve(ApplyPatch, `{"edits":[]}`); !r.IsError {
		t.Errorf("tool outside the role: %+v", r)
	}
	if o, err := LoadOutcome(path); err != nil || o.Done() {
		t.Errorf("outcome before submission = %+v, %v", o, err)
	}
	if r := serve(SubmitResult, `{"verdict":"approve","implicit_decisions":["a"]}`); !r.Done {
		t.Errorf("submit: %+v", r)
	}
	// A later process must see that the turn is over and must not overwrite it.
	if r := serve(SubmitResult, `{"verdict":"reject","implicit_decisions":[]}`); !r.IsError {
		t.Errorf("second submission: %+v", r)
	}
	if o, err := LoadOutcome(path); err != nil || !strings.Contains(string(o.Submitted), "approve") || len(o.ImplicitDecisions) != 1 {
		t.Errorf("outcome = %+v, %v", o, err)
	}
	// Reusing the path starts a fresh turn.
	if err := SaveSession(path, s); err != nil {
		t.Fatal(err)
	}
	if o, err := LoadOutcome(path); err != nil || o.Done() {
		t.Errorf("stale outcome = %+v, %v", o, err)
	}
	for _, p := range []string{"", filepath.Join(s.RunDir, "missing")} {
		if err := ServeCall(p, ReadFile, strings.NewReader("{}"), &bytes.Buffer{}); err == nil {
			t.Errorf("session %q accepted", p)
		}
	}
}
