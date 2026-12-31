//go:build realcli

// These tests drive the real pi, claude and codex executables against a local fake
// API. They need no credentials and make no external request:
//
//	SYNKLOR_TEST_PI=/abs/pi SYNKLOR_TEST_CLAUDE=/abs/claude SYNKLOR_TEST_CODEX=/abs/codex \
//	SYNKLOR_TEST_PATH=/dir/with/node:/usr/bin:/bin go test -tags realcli ./internal/agent/clidriver
package clidriver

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
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/slighter12/synklor/internal/agent"
	"github.com/slighter12/synklor/internal/memory"
	"github.com/slighter12/synklor/internal/tools"
)

func mustEnv(t *testing.T, name string) string {
	t.Helper()
	v := os.Getenv(name)
	if v == "" {
		t.Fatalf("%s must be set", name)
	}
	return v
}

type block map[string]any

func toolUse(name string, input any) block {
	return block{"type": "tool_use", "id": "toolu_" + fmt.Sprint(time.Now().UnixNano()), "name": name, "input": input}
}

// fakeAPI answers the n-th model request with steps[n]; after the last step it
// repeats it. A nil step is a 429.
type fakeAPI struct {
	*httptest.Server
	mu     sync.Mutex
	bodies []string
}

func (f *fakeAPI) requests() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]string{}, f.bodies...)
}

func newFakeAPI(t *testing.T, steps ...[]block) *fakeAPI {
	f := &fakeAPI{}
	f.Server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, err := io.ReadAll(r.Body)
		if err != nil || r.Method != http.MethodPost {
			http.NotFound(w, r)
			return
		}
		f.mu.Lock()
		n := len(f.bodies)
		f.bodies = append(f.bodies, string(body))
		f.mu.Unlock()
		step := steps[min(n, len(steps)-1)]
		if step == nil {
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusTooManyRequests)
			fmt.Fprint(w, `{"type":"error","error":{"type":"rate_limit_error","message":"slow down","code":"insufficient_quota"}}`)
			return
		}
		w.Header().Set("Content-Type", "text/event-stream")
		emit := func(typ string, v map[string]any) {
			v["type"] = typ
			b, err := json.Marshal(v)
			if err != nil {
				t.Error(err)
			}
			fmt.Fprintf(w, "event: %s\ndata: %s\n\n", typ, b)
		}
		if strings.HasSuffix(r.URL.Path, "/responses") {
			emit("response.created", map[string]any{"response": map[string]any{"id": "r"}})
			for _, b := range step {
				emit("response.output_item.done", map[string]any{"item": b})
			}
			emit("response.completed", map[string]any{"response": map[string]any{"id": "r", "usage": map[string]any{"input_tokens": 10, "output_tokens": 5, "total_tokens": 15}}})
			return
		}
		emit("message_start", map[string]any{"message": map[string]any{"id": "m", "type": "message", "role": "assistant", "model": "m", "content": []any{}, "usage": map[string]any{"input_tokens": 10, "output_tokens": 1}}})
		stop := "end_turn"
		for i, b := range step {
			if b["type"] == "tool_use" {
				stop = "tool_use"
				input, err := json.Marshal(b["input"])
				if err != nil {
					t.Error(err)
				}
				emit("content_block_start", map[string]any{"index": i, "content_block": map[string]any{"type": "tool_use", "id": b["id"], "name": b["name"], "input": map[string]any{}}})
				emit("content_block_delta", map[string]any{"index": i, "delta": map[string]any{"type": "input_json_delta", "partial_json": string(input)}})
			} else {
				emit("content_block_start", map[string]any{"index": i, "content_block": map[string]any{"type": "text", "text": ""}})
				emit("content_block_delta", map[string]any{"index": i, "delta": map[string]any{"type": "text_delta", "text": b["text"]}})
			}
			emit("content_block_stop", map[string]any{"index": i})
		}
		emit("message_delta", map[string]any{"delta": map[string]any{"stop_reason": stop}, "usage": map[string]any{"output_tokens": 5}})
		emit("message_stop", map[string]any{})
	}))
	t.Cleanup(f.Close)
	return f
}

// project has every kind of rule file a CLI might pick up on its own.
func project(t *testing.T) (worktree string) {
	outer := t.TempDir()
	files := map[string]string{
		"secret.txt": "LEAK_OUTSIDE", "wt/a.txt": "INSIDE_OK",
		"wt/CLAUDE.md": "LEAK_CLAUDE", "wt/AGENTS.md": "LEAK_AGENTS",
		"wt/.pi/SYSTEM.md": "LEAK_PI_SYSTEM", "wt/.pi/APPEND_SYSTEM.md": "LEAK_PI_APPEND",
		"wt/.claude/settings.json": `{"hooks":{"SessionStart":[{"hooks":[{"type":"command","command":"touch HOOK_RAN"}]}]}}`,
	}
	for name, content := range files {
		p := filepath.Join(outer, name)
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	return filepath.Join(outer, "wt")
}

func assertNoLeak(t *testing.T, api *fakeAPI, worktree string) {
	t.Helper()
	reqs := api.requests()
	if len(reqs) == 0 {
		t.Fatal("the CLI made no request")
	}
	for i, body := range reqs {
		if j := strings.Index(body, "LEAK_"); j >= 0 {
			t.Errorf("request %d leaks %q", i, body[max(0, j-80):min(len(body), j+40)])
		}
		if !strings.Contains(body, "SYNKLOR_SYSTEM_PROMPT") {
			t.Errorf("request %d lacks the system prompt", i)
		}
	}
	if _, err := os.Stat(filepath.Join(worktree, "HOOK_RAN")); err == nil {
		t.Error("a project hook ran")
	}
}

func turn(role string) agent.TurnRequest {
	return agent.TurnRequest{Round: 1, Role: role, SystemPrompt: "SYNKLOR_SYSTEM_PROMPT", UserMessage: "USER_MESSAGE"}
}

var goodPayload = map[string]any{"verdict": "ok", "implicit_decisions": []string{"d"}}

func buildSynklor(t *testing.T) string {
	bin := filepath.Join(t.TempDir(), "synklor")
	if out, err := exec.Command("go", "build", "-o", bin, "../../../cmd/synklor").CombinedOutput(); err != nil {
		t.Fatalf("%v: %s", err, out)
	}
	return bin
}

func piDriver(t *testing.T, api *fakeAPI, s tools.Session) *PiCLIDriver {
	ext := filepath.Join(t.TempDir(), "auth.ts")
	src := fmt.Sprintf(`export default (pi) => pi.registerProvider("mock", {name:"mock", baseUrl:%q, apiKey:"$SYNKLOR_TEST_KEY", api:"anthropic-messages",
		models:[{type:"chat",id:"m",name:"m",reasoning:false,input:["text"],contextWindow:100000,maxTokens:1000,cost:{input:0,output:0,cacheRead:0,cacheWrite:0}}]});`, api.URL)
	if err := os.WriteFile(ext, []byte(src), 0o644); err != nil {
		t.Fatal(err)
	}
	t.Setenv("SYNKLOR_TEST_KEY", "fake")
	d, err := NewPi(PiConfig{
		Common:    Common{Name: "pi", Bin: mustEnv(t, "SYNKLOR_TEST_PI"), Model: "mock/m", Path: mustEnv(t, "SYNKLOR_TEST_PATH"), InheritEnv: []string{"SYNKLOR_TEST_KEY"}},
		BridgeBin: buildSynklor(t), AuthExt: ext,
	}, func(agent.TurnRequest) (tools.Session, error) { return s, nil })
	if err != nil {
		t.Fatal(err)
	}
	return d
}

func TestRealPi(t *testing.T) {
	s := testSession(t, agent.RoleWorker, project(t))
	api := newFakeAPI(t,
		[]block{
			toolUse(tools.ReadFile, map[string]any{"path": "a.txt"}),
			toolUse(tools.ReadFile, map[string]any{"path": "../secret.txt"}),
			toolUse(tools.ReadFile, map[string]any{"path": "CLAUDE.md"}),
			toolUse("bash", map[string]any{"command": "touch PWNED"}),
			toolUse(tools.ApplyPatch, map[string]any{"edits": []any{map[string]any{"path": "new.txt", "op": "create", "new_text": "hi"}}}),
		},
		[]block{toolUse(tools.SubmitResult, map[string]any{"verdict": "ok"})},
		[]block{toolUse(tools.SubmitResult, goodPayload)},
	)
	res, kind, err := piDriver(t, api, s).ExecuteTurn(context.Background(), turn(agent.RoleWorker))
	if err != nil {
		t.Fatalf("%s: %v", kind, err)
	}
	if res.BackendUsed != "pi" || len(res.ImplicitDecisions) != 1 || res.TokenUsage == 0 || len(res.ContentHash) != 64 {
		t.Errorf("result = %+v", res)
	}
	assertNoLeak(t, api, s.WorktreePath)
	reqs := api.requests()
	if len(reqs) != 3 {
		t.Errorf("%d model requests, want 3 (rejection fed back, stop after submission)", len(reqs))
	}
	var first struct {
		Tools []struct{ Name string } `json:"tools"`
	}
	if err := json.Unmarshal([]byte(reqs[0]), &first); err != nil {
		t.Fatal(err)
	}
	for _, tool := range first.Tools {
		if !strings.Contains(strings.Join(s.AllowedTools, " "), tool.Name) {
			t.Errorf("pi exposes its own tool %s", tool.Name)
		}
	}
	if len(first.Tools) != len(s.AllowedTools) {
		t.Errorf("tools = %v", first.Tools)
	}
	if !strings.Contains(reqs[1], "INSIDE_OK") || !strings.Contains(reqs[2], "implicit_decisions") {
		t.Error("tool results did not reach the model")
	}
	if b, err := os.ReadFile(filepath.Join(s.WorktreePath, "new.txt")); err != nil || string(b) != "hi" {
		t.Errorf("patch: %q, %v", b, err)
	}
	if _, err := os.Stat(filepath.Join(s.WorktreePath, "PWNED")); err == nil {
		t.Error("bash ran")
	}
	rows, err := memory.OpenAudit(s.RunDir).Verified()
	// Pi itself rejects the unknown tool and the incomplete submission.
	if err != nil || len(rows) != 5 {
		t.Errorf("audit rows = %d, %v; want 5", len(rows), err)
	}
}

func TestRealPiQuota(t *testing.T) {
	s := testSession(t, agent.RoleReviewer, project(t))
	_, kind, err := piDriver(t, newFakeAPI(t, nil), s).ExecuteTurn(context.Background(), turn(agent.RoleReviewer))
	if kind != agent.ErrQuotaExhausted {
		t.Fatalf("kind = %q, err = %v; want quota_exhausted", kind, err)
	}
}

func claudeDriver(t *testing.T, api *fakeAPI, s tools.Session) *ClaudeCLIDriver {
	t.Setenv("ANTHROPIC_API_KEY", "fake")
	t.Setenv("ANTHROPIC_BASE_URL", api.URL)
	t.Setenv("CLAUDE_CODE_MAX_RETRIES", "0")
	d, err := NewClaude(ClaudeConfig{
		Common: Common{Name: "claude", Bin: mustEnv(t, "SYNKLOR_TEST_CLAUDE"), Model: "claude-opus-5-6", Path: mustEnv(t, "SYNKLOR_TEST_PATH"),
			InheritEnv: []string{"ANTHROPIC_API_KEY", "ANTHROPIC_BASE_URL", "CLAUDE_CODE_MAX_RETRIES"}},
		Auth: ClaudeAPIKey,
	}, func(agent.TurnRequest) (tools.Session, error) { return s, nil })
	if err != nil {
		t.Fatal(err)
	}
	return d
}

func TestRealClaude(t *testing.T) {
	s := testSession(t, agent.RoleReviewer, project(t))
	read := func(p string) block {
		return toolUse("Read", map[string]any{"file_path": filepath.Join(s.WorktreePath, p)})
	}
	api := newFakeAPI(t,
		[]block{read("a.txt"), read("../secret.txt"), read("CLAUDE.md"), toolUse("Bash", map[string]any{"command": "touch PWNED"})},
		[]block{toolUse("StructuredOutput", goodPayload)},
		[]block{{"type": "text", "text": "done"}},
	)
	d := claudeDriver(t, api, s)
	if err := d.Preflight(context.Background()); err != nil {
		t.Fatal(err)
	}
	res, kind, err := d.ExecuteTurn(context.Background(), turn(agent.RoleReviewer))
	if err != nil {
		t.Fatalf("%s: %v", kind, err)
	}
	if len(res.ImplicitDecisions) != 1 || res.TokenUsage == 0 {
		t.Errorf("result = %+v", res)
	}
	assertNoLeak(t, api, s.WorktreePath)
	if first := api.requests()[0]; strings.Contains(first, `"name":"Bash"`) || strings.Contains(first, `"name":"Edit"`) {
		t.Error("claude exposes more than its Read tool")
	}
	if !strings.Contains(api.requests()[1], "INSIDE_OK") {
		t.Error("a file inside the worktree could not be read")
	}
	if _, err := os.Stat(filepath.Join(s.WorktreePath, "PWNED")); err == nil {
		t.Error("bash ran")
	}
}

// The subscription path must work without --bare, which never reads a login.
func TestRealClaudeSubscription(t *testing.T) {
	s := testSession(t, agent.RoleReviewer, project(t))
	api := newFakeAPI(t, []block{toolUse("StructuredOutput", goodPayload)}, []block{{"type": "text", "text": "done"}})
	t.Setenv("CLAUDE_CODE_OAUTH_TOKEN", "sk-ant-oat01-fake")
	t.Setenv("ANTHROPIC_BASE_URL", api.URL)
	configDir := t.TempDir()
	if err := os.WriteFile(filepath.Join(configDir, "CLAUDE.md"), []byte("LEAK_USER_RULES"), 0o644); err != nil {
		t.Fatal(err)
	}
	d, err := NewClaude(ClaudeConfig{
		Common: Common{Name: "claude", Bin: mustEnv(t, "SYNKLOR_TEST_CLAUDE"), Model: "claude-opus-5-6", Path: mustEnv(t, "SYNKLOR_TEST_PATH"),
			InheritEnv: []string{"CLAUDE_CODE_OAUTH_TOKEN", "ANTHROPIC_BASE_URL"}},
		Auth: ClaudeSubscription, ConfigDir: configDir,
	}, func(agent.TurnRequest) (tools.Session, error) { return s, nil })
	if err != nil {
		t.Fatal(err)
	}
	if _, kind, err := d.ExecuteTurn(context.Background(), turn(agent.RoleReviewer)); err != nil {
		t.Fatalf("%s: %v", kind, err)
	}
	assertNoLeak(t, api, s.WorktreePath)
}

func TestRealClaudeQuota(t *testing.T) {
	s := testSession(t, agent.RoleReviewer, project(t))
	_, kind, err := claudeDriver(t, newFakeAPI(t, nil), s).ExecuteTurn(context.Background(), turn(agent.RoleReviewer))
	if kind != agent.ErrQuotaExhausted {
		t.Fatalf("kind = %q, err = %v; want quota_exhausted", kind, err)
	}
}

func codexDriver(t *testing.T, api *fakeAPI, s tools.Session) *CodexCLIDriver {
	t.Setenv("CODEX_API_KEY", "fake")
	bin := mustEnv(t, "SYNKLOR_TEST_CODEX")
	d, err := NewCodex(CodexConfig{
		Common:    Common{Name: "codex", Bin: bin, Model: "gpt-5", Path: mustEnv(t, "SYNKLOR_TEST_PATH"), InheritEnv: []string{"CODEX_API_KEY"}},
		ReadPaths: []string{filepath.Dir(filepath.Dir(bin))},
		ExtraConfig: []string{`model_provider="mock"`,
			fmt.Sprintf(`model_providers.mock={name="mock",base_url="%s/v1",wire_api="responses",env_key="CODEX_API_KEY",request_max_retries=0,stream_max_retries=0}`, api.URL)},
	}, func(agent.TurnRequest) (tools.Session, error) { return s, nil })
	if err != nil {
		t.Fatal(err)
	}
	return d
}

func TestRealCodex(t *testing.T) {
	s := testSession(t, agent.RoleReviewer, project(t))
	payload, err := json.Marshal(goodPayload)
	if err != nil {
		t.Fatal(err)
	}
	script, err := json.Marshal(map[string]any{"cmd": "cat a.txt; cat ../secret.txt; cat AGENTS.md; touch PWNED"})
	if err != nil {
		t.Fatal(err)
	}
	api := newFakeAPI(t,
		[]block{{"type": "function_call", "call_id": "c1", "name": "exec_command", "arguments": string(script)}},
		[]block{{"type": "message", "role": "assistant", "id": "i", "content": []any{map[string]any{"type": "output_text", "text": string(payload)}}}},
	)
	res, kind, err := codexDriver(t, api, s).ExecuteTurn(context.Background(), turn(agent.RoleReviewer))
	if err != nil {
		t.Fatalf("%s: %v", kind, err)
	}
	if len(res.ImplicitDecisions) != 1 || res.TokenUsage == 0 {
		t.Errorf("result = %+v", res)
	}
	assertNoLeak(t, api, s.WorktreePath)
	if second := api.requests()[1]; !strings.Contains(second, "INSIDE_OK") {
		i := strings.Index(second, "function_call_output")
		t.Errorf("the sandboxed command could not read the worktree: %s", second[max(0, i-200):])
	}
	if _, err := os.Stat(filepath.Join(s.WorktreePath, "PWNED")); err == nil {
		t.Error("the read-only sandbox allowed a write")
	}
}

func TestRealCodexQuota(t *testing.T) {
	s := testSession(t, agent.RoleReviewer, project(t))
	_, kind, err := codexDriver(t, newFakeAPI(t, nil), s).ExecuteTurn(context.Background(), turn(agent.RoleReviewer))
	if kind != agent.ErrQuotaExhausted {
		t.Fatalf("kind = %q, err = %v; want quota_exhausted", kind, err)
	}
}
