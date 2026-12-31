package engine

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"

	"github.com/slighter12/synklor/internal/memory"
)

// The tests drive the real engine, git, tools and bubblewrap. Only the model is
// scripted: an HTTP server that speaks the OpenAI wire format.

func TestMain(m *testing.M) {
	if err := os.Setenv("SYNKLOR_TEST_API_KEY", "test"); err != nil {
		panic(err)
	}
	os.Exit(m.Run())
}

// ask is one model request.
type ask struct {
	backend string
	label   string
	round   int
	call    int // model calls already made in this turn
	system  string
	user    string
	last    string // latest message, such as a tool result
}

// say is the scripted answer: a tool call, or an HTTP error.
type say struct {
	tool   string
	args   any
	status int
}

func submit(fields map[string]any) say {
	if fields["implicit_decisions"] == nil {
		fields["implicit_decisions"] = []string{}
	}
	return say{tool: "submit_result", args: fields}
}

func review(verdict string) say {
	return submit(map[string]any{"verdict": verdict, "summary": "because", "findings": []any{}})
}

func synthesis(verdict string, conflicts ...any) say {
	return submit(map[string]any{"verdict": verdict, "summary": "merged", "findings": []any{}, "conflicts": append([]any{}, conflicts...)})
}

func critic(verdict string, met bool) say {
	return submit(map[string]any{"verdict": verdict, "summary": "judged", "findings": []any{},
		"criteria": []any{map[string]any{"number": 1, "met": met, "evidence": "seen"}}})
}

func patch(edits ...map[string]any) say {
	return say{tool: "apply_patch", args: map[string]any{"edits": edits}}
}

func create(path, content string) map[string]any {
	return map[string]any{"path": path, "op": "create", "new_text": content}
}

func replace(path, old, content string) map[string]any {
	return map[string]any{"path": path, "op": "update", "old_text": old, "new_text": content}
}

// results is what the fake test command prints: one event per test.
func results(tests ...string) string {
	var b strings.Builder
	for _, test := range tests {
		name, failed := strings.CutPrefix(test, "!")
		action := "pass"
		if failed {
			action = "fail"
		}
		fmt.Fprintf(&b, `{"Action":%q,"Package":"m","Test":%q}`+"\n", action, name)
	}
	return b.String()
}

type world struct {
	t        *testing.T
	repo     string
	stateDir string
	config   map[string]any
	script   func(ask) say

	mu   sync.Mutex
	asks []ask
}

var header = regexp.MustCompile(`^Agent: (\S+), round (\d+)`)

func newWorld(t *testing.T, files map[string]string, script func(ask) say) *world {
	t.Helper()
	w := &world{t: t, repo: filepath.Join(t.TempDir(), "project"), stateDir: filepath.Join(t.TempDir(), "state"), script: script}
	if files["results.jsonl"] == "" {
		files["results.jsonl"] = results("TestA", "TestB")
	}
	for name, content := range files {
		p := filepath.Join(w.repo, name)
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	w.git("init", "-q")
	w.git("add", "-A")
	w.git("-c", "user.name=t", "-c", "user.email=t@localhost", "commit", "-q", "-m", "base")

	srv := httptest.NewServer(http.HandlerFunc(w.serve))
	t.Cleanup(srv.Close)
	backend := func(name string) map[string]any {
		return map[string]any{"type": "native", "api": "openai", "base_url": srv.URL, "model": name, "api_key_env": "SYNKLOR_TEST_API_KEY", "max_tokens": 1000, "max_steps": 10}
	}
	chain := []string{"a", "b"}
	w.config = map[string]any{
		"backends": map[string]any{"a": backend("a"), "b": backend("b")},
		"roles":    map[string]any{"planner": chain, "reviewer": chain, "worker": chain, "critic": chain},
		"reviewers": []any{
			map[string]any{"name": "bugs", "focus": "correctness"}, map[string]any{"name": "security", "focus": "attacks"},
		},
		"harness": map[string]any{"council": true, "middleware": false, "active_context": true},
		"limits": map[string]any{
			"max_rounds": 4, "max_council_rounds": 1, "max_test_requests": 2, "max_diff_files": 10, "max_diff_lines": 200,
			"turn_timeout_seconds": 60, "active_context_bytes": 8000, "backoff_seconds": []int{},
		},
		"tester": map[string]any{
			"bwrap": "/usr/bin/bwrap", "path": "/usr/bin:/bin", "timeout_seconds": 30, "max_log_bytes": 1 << 20,
			"commands": []any{map[string]any{"name": "test", "argv": []string{"cat", "results.jsonl"}, "format": "go-test-json"}},
		},
	}
	return w
}

func (w *world) set(section, key string, v any) { w.config[section].(map[string]any)[key] = v }

func (w *world) git(args ...string) string {
	w.t.Helper()
	cmd := exec.Command("git", args...)
	cmd.Dir = w.repo
	out, err := cmd.CombinedOutput()
	if err != nil {
		w.t.Fatalf("git %v: %v\n%s", args, err, out)
	}
	return strings.TrimSpace(string(out))
}

func (w *world) serve(rw http.ResponseWriter, r *http.Request) {
	data, err := io.ReadAll(r.Body)
	if err != nil {
		w.t.Error(err)
		return
	}
	var req struct {
		Model    string
		Messages []struct{ Role, Content string }
	}
	if err := json.Unmarshal(data, &req); err != nil {
		w.t.Error(err)
		return
	}
	a := ask{backend: req.Model, system: req.Messages[0].Content, user: req.Messages[1].Content, last: req.Messages[len(req.Messages)-1].Content}
	for _, m := range req.Messages {
		if m.Role == "assistant" {
			a.call++
		}
	}
	m := header.FindStringSubmatch(a.user)
	if m == nil {
		w.t.Errorf("no agent header in %q", a.user)
		return
	}
	a.label = m[1]
	if a.round, err = strconv.Atoi(m[2]); err != nil {
		w.t.Error(err)
	}
	w.mu.Lock()
	w.asks = append(w.asks, a)
	w.mu.Unlock()
	s := w.script(a)
	if s.status != 0 {
		rw.WriteHeader(s.status)
		if _, err := io.WriteString(rw, `{"error":{"type":"x","message":"scripted failure"}}`); err != nil {
			w.t.Error(err)
		}
		return
	}
	args, err := json.Marshal(s.args)
	if err != nil {
		w.t.Error(err)
	}
	if err := json.NewEncoder(rw).Encode(map[string]any{
		"choices": []any{map[string]any{"finish_reason": "tool_calls", "message": map[string]any{"role": "assistant", "content": "", "tool_calls": []any{
			map[string]any{"id": fmt.Sprintf("c%d", a.call), "type": "function", "function": map[string]any{"name": s.tool, "arguments": string(args)}},
		}}}},
	}); err != nil {
		w.t.Error(err)
	}
}

// count returns how many turns an agent started, on any backend.
func (w *world) count(label string) int {
	w.mu.Lock()
	defer w.mu.Unlock()
	n := 0
	for _, a := range w.asks {
		if a.label == label && a.call == 0 {
			n++
		}
	}
	return n
}

// lastAsk returns the most recent first request of an agent.
func (w *world) lastAsk(label string) ask {
	w.t.Helper()
	w.mu.Lock()
	defer w.mu.Unlock()
	for _, a := range slices.Backward(w.asks) {
		if a.label == label && a.call == 0 {
			return a
		}
	}
	w.t.Fatalf("%s never ran", label)
	return ask{}
}

type testLog struct{ t *testing.T }

func (l testLog) Write(p []byte) (int, error) {
	l.t.Log(strings.TrimSpace(string(p)))
	return len(p), nil
}

// begin starts a run with one criterion and returns it at Checkpoint 1.
func (w *world) begin(mode memory.Mode) *State {
	w.t.Helper()
	return w.beginWith(mode, []string{"it WORKS"})
}

func (w *world) beginWith(mode memory.Mode, criteria []string) *State {
	w.t.Helper()
	raw, err := json.Marshal(w.config)
	if err != nil {
		w.t.Fatal(err)
	}
	e, err := Start(context.Background(), StartRequest{StateDir: w.stateDir, Repo: w.repo, Base: "HEAD", Goal: "reach the GOAL",
		Mode: mode, Criteria: criteria, Config: raw, Log: testLog{w.t}})
	if err != nil {
		w.t.Fatal(err)
	}
	return w.closed(e, WaitingSpecApproval)
}

func (w *world) closed(e *Engine, want Status) *State {
	w.t.Helper()
	if err := e.Close(); err != nil {
		w.t.Fatal(err)
	}
	st, err := LoadState(e.RunDir())
	if err != nil {
		w.t.Fatal(err)
	}
	if st.Status != want {
		w.t.Fatalf("status = %s (%s) at %s, want %s", st.Status, st.Reason, st.Step, want)
	}
	return st
}

// on opens the run like a new process would and applies do.
func (w *world) on(st *State, want Status, do func(*Engine) error) *State {
	w.t.Helper()
	e, err := Open(context.Background(), w.stateDir, st.RunID, testLog{w.t})
	if err != nil {
		w.t.Fatal(err)
	}
	if err := do(e); (err != nil) != (want == Failed) {
		w.t.Fatalf("err = %v, want status %s", err, want)
	}
	return w.closed(e, want)
}

func (w *world) resume(st *State, d Decision, want Status) *State {
	w.t.Helper()
	return w.on(st, want, func(e *Engine) error { return e.Resume(context.Background(), d) })
}

// refuse checks that a decision does not fit the state and changes nothing.
func (w *world) refuse(st *State, d Decision) {
	w.t.Helper()
	e, err := Open(context.Background(), w.stateDir, st.RunID, testLog{w.t})
	if err != nil {
		w.t.Fatal(err)
	}
	if err := e.Resume(context.Background(), d); err == nil {
		w.t.Errorf("decision %+v accepted in status %s", d, st.Status)
	}
	w.closed(e, st.Status)
}

func (w *world) decisions(st *State, cat memory.DecisionCategory) []memory.DecisionRecord {
	w.t.Helper()
	dir, err := FindRun(w.stateDir, st.RunID)
	if err != nil {
		w.t.Fatal(err)
	}
	rows, err := memory.OpenLedger(dir).All()
	if err != nil {
		w.t.Fatal(err)
	}
	return slices.DeleteFunc(rows, func(r memory.DecisionRecord) bool { return r.Category != cat })
}

func (w *world) file(st *State, name string) string {
	w.t.Helper()
	b, err := os.ReadFile(filepath.Join(st.Worktree.Path, name))
	if err != nil {
		w.t.Fatal(err)
	}
	return string(b)
}
