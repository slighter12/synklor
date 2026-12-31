package native

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/slighter12/synklor/internal/agent"
	"github.com/slighter12/synklor/internal/memory"
	"github.com/slighter12/synklor/internal/tools"
)

type call struct {
	name, args string
}

// reply is one scripted API answer.
type reply struct {
	status int
	body   string // raw body for errors
	calls  []call
	stop   string // overrides the stop reason
}

type fakeAPI struct {
	*httptest.Server
	mu       sync.Mutex
	requests []map[string]any
	headers  []http.Header
}

func serve(t *testing.T, api string, replies ...reply) *fakeAPI {
	t.Helper()
	f := &fakeAPI{}
	f.Server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		data, err := io.ReadAll(r.Body)
		if err != nil {
			t.Error(err)
		}
		var body map[string]any
		if err := json.Unmarshal(data, &body); err != nil {
			t.Error(err)
		}
		f.mu.Lock()
		n := len(f.requests)
		f.requests = append(f.requests, body)
		f.headers = append(f.headers, r.Header)
		f.mu.Unlock()
		if n >= len(replies) {
			t.Errorf("unexpected request %d", n+1)
			http.Error(w, "no more replies", http.StatusTeapot)
			return
		}
		rep := replies[n]
		if rep.status != 0 {
			w.WriteHeader(rep.status)
			fmt.Fprint(w, rep.body)
			return
		}
		var out any
		if api == APIAnthropic {
			if r.URL.Path != "/v1/messages" {
				t.Errorf("path = %s", r.URL.Path)
			}
			content := []any{map[string]any{"type": "thinking", "thinking": "", "signature": "SIG<&>"}}
			stop := "end_turn"
			for i, c := range rep.calls {
				stop = "tool_use"
				content = append(content, map[string]any{"type": "tool_use", "id": fmt.Sprintf("t%d-%d", n, i), "name": c.name, "input": json.RawMessage(c.args)})
			}
			if rep.stop != "" {
				stop = rep.stop
			}
			out = map[string]any{"content": content, "stop_reason": stop, "usage": map[string]any{"input_tokens": 100, "output_tokens": 10}}
		} else {
			if r.URL.Path != "/chat/completions" {
				t.Errorf("path = %s", r.URL.Path)
			}
			msg := map[string]any{"role": "assistant", "content": nil, "opaque": "KEEP"}
			stop := "stop"
			var calls []any
			for i, c := range rep.calls {
				stop = "tool_calls"
				calls = append(calls, map[string]any{"id": fmt.Sprintf("t%d-%d", n, i), "type": "function", "function": map[string]any{"name": c.name, "arguments": c.args}})
			}
			if calls != nil {
				msg["tool_calls"] = calls
			}
			if rep.stop != "" {
				stop = rep.stop
			}
			out = map[string]any{"choices": []any{map[string]any{"message": msg, "finish_reason": stop}}, "usage": map[string]any{"total_tokens": 110}}
		}
		if err := json.NewEncoder(w).Encode(out); err != nil {
			t.Error(err)
		}
	}))
	t.Cleanup(f.Close)
	return f
}

type fixture struct {
	session tools.Session
	agent   *Agent
}

func newFixture(t *testing.T, name, api, url string, tweak func(*Config)) fixture {
	t.Helper()
	wt := t.TempDir()
	if err := os.WriteFile(filepath.Join(wt, "a.txt"), []byte("FILE_CONTENT"), 0o644); err != nil {
		t.Fatal(err)
	}
	s := tools.Session{
		Round: 1, Role: agent.RoleWorker, Label: "worker", WorktreePath: wt, RunDir: t.TempDir(),
		AllowedTools: []string{tools.ReadFile, tools.ApplyPatch, tools.RequestTest, tools.AskHuman, tools.SubmitResult},
		ResultSchema: map[string]any{"type": "object", "required": []string{"summary"}, "properties": map[string]any{"summary": map[string]any{"type": "string"}}},
	}
	t.Setenv("SYNKLOR_TEST_API_KEY", "test-key")
	cfg := Config{Name: name, API: api, BaseURL: url, Model: "m", APIKeyEnv: "SYNKLOR_TEST_API_KEY", APIVersion: "2026-10-21", MaxTokens: 1000, MaxSteps: 5}
	if tweak != nil {
		tweak(&cfg)
	}
	a, err := New(cfg, func(agent.TurnRequest) (tools.Session, error) { return s, nil })
	if err != nil {
		t.Fatal(err)
	}
	return fixture{s, a}
}

const submitOK = `{"summary":"done","implicit_decisions":["x"]}`

func TestLoop(t *testing.T) {
	for _, api := range []string{APIAnthropic, APIOpenAI} {
		t.Run(api, func(t *testing.T) {
			srv := serve(t, api,
				reply{calls: []call{{tools.ReadFile, `{"path":"a.txt"}`}, {tools.ReadFile, `{"path":"../x"}`}}},
				reply{}, // plain text: gets a nudge
				reply{calls: []call{{tools.SubmitResult, `{"summary":"no decisions"}`}}},
				reply{calls: []call{{tools.SubmitResult, submitOK}, {tools.ApplyPatch, `{"edits":[{"path":"late","op":"create"}]}`}}},
			)
			f := newFixture(t, "n", api, srv.URL, func(c *Config) { c.Middleware = true })
			res, kind, err := f.agent.ExecuteTurn(context.Background(), agent.TurnRequest{SystemPrompt: "SYS", UserMessage: "USER"})
			if err != nil {
				t.Fatalf("%s: %v", kind, err)
			}
			if string(res.SubmittedJSON) != submitOK || res.BackendUsed != "n" || res.TokenUsage != 440 || len(res.ImplicitDecisions) != 1 {
				t.Errorf("result = %+v", res)
			}
			if _, err := os.Stat(filepath.Join(f.session.WorktreePath, "late")); err == nil {
				t.Error("a call after the submission was executed")
			}
			if got := srv.headers[0].Get("X-Api-Key") + srv.headers[0].Get("Authorization"); got != map[string]string{APIAnthropic: "test-key", APIOpenAI: "Bearer test-key"}[api] {
				t.Errorf("credential header = %q", got)
			}
			// Each request extends the previous one without touching it.
			for i := 1; i < len(srv.requests); i++ {
				prev, err1 := json.Marshal(srv.requests[i-1]["messages"])
				next, err2 := json.Marshal(srv.requests[i]["messages"])
				if err1 != nil || err2 != nil {
					t.Fatal(err1, err2)
				}
				if !strings.HasPrefix(string(next), strings.TrimSuffix(string(prev), "]")) {
					t.Errorf("request %d rewrote history", i+1)
				}
			}
			last, err := json.Marshal(srv.requests[3])
			if err != nil {
				t.Fatal(err)
			}
			for _, want := range []string{"SYS", "USER", "FILE_CONTENT", "must be relative", "Nothing was submitted", "implicit_decisions", "Harness note: 2 steps left", map[string]string{APIAnthropic: "signature", APIOpenAI: "KEEP"}[api]} {
				if !strings.Contains(string(last), want) {
					t.Errorf("last request lacks %q", want)
				}
			}
		})
	}
}

func TestLoopMiddlewareOff(t *testing.T) {
	srv := serve(t, APIAnthropic, reply{calls: []call{{tools.ReadFile, `{"path":"a.txt"}`}}}, reply{calls: []call{{tools.SubmitResult, submitOK}}})
	f := newFixture(t, "n", APIAnthropic, srv.URL, func(c *Config) { c.MaxSteps = 3 })
	if _, _, err := f.agent.ExecuteTurn(context.Background(), agent.TurnRequest{}); err != nil {
		t.Fatal(err)
	}
	if b, err := json.Marshal(srv.requests[1]); err != nil || strings.Contains(string(b), "Harness note") {
		t.Errorf("reminder injected with middleware off (%v)", err)
	}
}

func TestLoopTerminalTools(t *testing.T) {
	srv := serve(t, APIAnthropic, reply{calls: []call{{tools.RequestTest, `{"target_package":"./..."}`}}})
	res, _, err := newFixture(t, "n", APIAnthropic, srv.URL, nil).agent.ExecuteTurn(context.Background(), agent.TurnRequest{})
	if err != nil || res.TestRequest == nil || res.SubmittedJSON != nil || len(res.ContentHash) != 64 {
		t.Errorf("request_test: %+v, %v", res, err)
	}
	srv = serve(t, APIAnthropic, reply{calls: []call{{tools.AskHuman, `{"question":"Which DB?"}`}}})
	res, _, err = newFixture(t, "n", APIAnthropic, srv.URL, nil).agent.ExecuteTurn(context.Background(), agent.TurnRequest{})
	if err != nil || res.AskHuman == nil || res.AskHuman.Question != "Which DB?" {
		t.Errorf("ask_human: %+v, %v", res, err)
	}
}

func TestLoopErrors(t *testing.T) {
	quota := `{"error":{"type":"rate_limit_error","message":"Quota exhausted"}}`
	patch := []call{{tools.ApplyPatch, `{"edits":[{"path":"cut","op":"create","new_text":"half"}]}`}}
	idle := reply{}
	for name, tc := range map[string]struct {
		replies []reply
		want    agent.ErrorKind
	}{
		"429":            {[]reply{{status: 429, body: quota}}, agent.ErrQuotaExhausted},
		"401":            {[]reply{{status: 401, body: `{}`}}, agent.ErrAuthExpired},
		"503 html":       {[]reply{{status: 503, body: "<html>"}}, agent.ErrTransient},
		"too long":       {[]reply{{status: 400, body: `{"error":{"type":"invalid_request_error","message":"prompt is too long: 1 > 0"}}`}}, agent.ErrContextTooLong},
		"max_tokens":     {[]reply{{calls: patch, stop: "max_tokens"}}, agent.ErrFatal},
		"refusal":        {[]reply{{stop: "refusal"}}, agent.ErrFatal},
		"never submits":  {[]reply{idle, idle, idle}, agent.ErrSchemaInvalid},
		"out of steps":   {[]reply{{calls: []call{{tools.ReadFile, `{"path":"a.txt"}`}}}, {calls: []call{{tools.ReadFile, `{"path":"a.txt"}`}}}, {calls: []call{{tools.ReadFile, `{"path":"a.txt"}`}}}, {calls: []call{{tools.ReadFile, `{"path":"a.txt"}`}}}, {calls: []call{{tools.ReadFile, `{"path":"a.txt"}`}}}}, agent.ErrSchemaInvalid},
		"quota mid-loop": {[]reply{{calls: []call{{tools.ReadFile, `{"path":"a.txt"}`}}}, {status: 429, body: quota}}, agent.ErrQuotaExhausted},
	} {
		srv := serve(t, APIAnthropic, tc.replies...)
		f := newFixture(t, "n", APIAnthropic, srv.URL, nil)
		res, kind, err := f.agent.ExecuteTurn(context.Background(), agent.TurnRequest{})
		if err == nil || res != nil || kind != tc.want {
			t.Errorf("%s: kind = %q, err = %v; want %q", name, kind, err, tc.want)
		}
		if _, err := os.Stat(filepath.Join(f.session.WorktreePath, "cut")); err == nil {
			t.Errorf("%s: a tool call of a truncated message was executed", name)
		}
	}
}

func TestNewRejectsIncompleteConfig(t *testing.T) {
	good := Config{Name: "n", API: APIAnthropic, BaseURL: "https://api.example.com", Model: "m", APIKeyEnv: "K", APIVersion: "v", MaxTokens: 1, MaxSteps: 1}
	session := func(agent.TurnRequest) (tools.Session, error) { return tools.Session{}, nil }
	if _, err := New(good, session); err != nil {
		t.Fatal(err)
	}
	for name, breakIt := range map[string]func(*Config){
		"name": func(c *Config) { c.Name = "" }, "model": func(c *Config) { c.Model = "" }, "key env": func(c *Config) { c.APIKeyEnv = "" },
		"api": func(c *Config) { c.API = "x" }, "version": func(c *Config) { c.APIVersion = "" }, "url": func(c *Config) { c.BaseURL = "" },
		"plain http": func(c *Config) { c.BaseURL = "http://api.example.com" }, "tokens": func(c *Config) { c.MaxTokens = 0 }, "steps": func(c *Config) { c.MaxSteps = 0 },
	} {
		cfg := good
		breakIt(&cfg)
		if _, err := New(cfg, session); err == nil {
			t.Errorf("missing %s accepted", name)
		}
	}
}

func TestSubscriptionTokenIsRefused(t *testing.T) {
	srv := serve(t, APIAnthropic) // any request fails the test
	f := newFixture(t, "n", APIAnthropic, srv.URL, nil)
	for _, key := range []string{"sk-ant-oat01-abc", ""} {
		t.Setenv("SYNKLOR_TEST_API_KEY", key)
		if _, kind, err := f.agent.ExecuteTurn(context.Background(), agent.TurnRequest{}); err == nil || kind != agent.ErrAuthExpired || strings.Contains(err.Error(), "abc") {
			t.Errorf("key %q: kind = %q, err = %v", key, kind, err)
		}
	}
}

// A backend that runs out of quota in the middle of its loop hands the whole turn
// to the next backend, and the switch ends up in decisions.jsonl.
func TestQuotaFallbackIsSeamlessAndRecorded(t *testing.T) {
	first := serve(t, APIAnthropic,
		reply{calls: []call{{tools.ApplyPatch, `{"edits":[{"path":"partial","op":"create","new_text":"x"}]}`}}},
		reply{status: 429, body: `{"error":{"type":"rate_limit_error","message":"Quota Exhausted"}}`})
	second := serve(t, APIOpenAI, reply{calls: []call{{tools.SubmitResult, submitOK}}})
	a := newFixture(t, "primary", APIAnthropic, first.URL, nil)
	b := newFixture(t, "backup", APIOpenAI, second.URL, nil)
	b.agent.session = a.agent.session // same run

	ledger := memory.OpenLedger(a.session.RunDir)
	partial := filepath.Join(a.session.WorktreePath, "partial")
	r, err := agent.NewFallbackRunner([]agent.Runner{a.agent, b.agent}, []time.Duration{0},
		func(context.Context) error { return os.Remove(partial) },
		func(ev agent.SwitchEvent) error {
			_, err := ledger.Append(memory.FallbackDecision(ev))
			return err
		})
	if err != nil {
		t.Fatal(err)
	}
	res, kind, err := r.ExecuteTurn(context.Background(), agent.TurnRequest{Role: agent.RoleWorker, Round: 2, SystemPrompt: "SYS", UserMessage: "USER"})
	if err != nil || res.BackendUsed != "backup" {
		t.Fatalf("result = %+v, kind = %q, err = %v", res, kind, err)
	}
	if _, err := os.Stat(partial); err == nil {
		t.Error("partial work of the failed backend survived")
	}
	if msgs, err := json.Marshal(second.requests[0]["messages"]); err != nil || strings.Contains(string(msgs), "partial") || !strings.Contains(string(msgs), "USER") {
		t.Errorf("the backup did not start a fresh turn: %s", msgs)
	}
	rows, err := ledger.All()
	if err != nil || len(rows) != 1 {
		t.Fatalf("ledger = %+v, %v", rows, err)
	}
	if d := rows[0]; d.Category != memory.CatFallbackEvent || d.Round != 2 || !strings.Contains(d.Decision, "primary") || !strings.Contains(d.Decision, "backup") || !strings.Contains(d.Decision, "quota_exhausted") {
		t.Errorf("row = %+v", d)
	}
}

// A redirect target must never see the key.
func TestRedirectIsNotFollowed(t *testing.T) {
	target := serve(t, APIAnthropic) // any request fails the test
	srv := httptest.NewServer(http.RedirectHandler(target.URL+"/v1/messages", http.StatusTemporaryRedirect))
	defer srv.Close()
	if _, kind, err := newFixture(t, "n", APIAnthropic, srv.URL, nil).agent.ExecuteTurn(context.Background(), agent.TurnRequest{}); err == nil || kind != agent.ErrFatal {
		t.Errorf("kind = %q, err = %v", kind, err)
	}
}
