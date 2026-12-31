package clidriver

import (
	"context"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/slighter12/synklor/internal/agent"
	"github.com/slighter12/synklor/internal/memory"
	"github.com/slighter12/synklor/internal/tools"
)

func testSession(t *testing.T, role, worktree string) tools.Session {
	t.Helper()
	allowed, err := tools.ForRole(role)
	if err != nil {
		t.Fatal(err)
	}
	return tools.Session{
		Round: 1, Role: role, Label: role, WorktreePath: worktree, RunDir: t.TempDir(), AllowedTools: allowed,
		ResultSchema: map[string]any{
			"type": "object", "additionalProperties": false, "required": []string{"verdict"},
			"properties": map[string]any{"verdict": map[string]any{"type": "string", "minLength": 1}},
		},
	}
}

func fixed(s tools.Session) SessionFunc {
	return func(agent.TurnRequest) (tools.Session, error) { return s, nil }
}

// script installs an executable shell script standing in for a CLI.
func script(t *testing.T, body string) string {
	t.Helper()
	p := filepath.Join(t.TempDir(), "cli")
	if err := os.WriteFile(p, []byte("#!/bin/sh\n"+body), 0o755); err != nil {
		t.Fatal(err)
	}
	return p
}

func common(bin string) Common {
	return Common{Name: "x", Bin: bin, Model: "m", Path: "/usr/bin:/bin"}
}

const (
	piError = `{"type":"session","version":3}
{"type":"message_end","message":{"role":"assistant","stopReason":"error","errorMessage":"429 {\"type\":\"error\"}","usage":{"totalTokens":0}}}
{"type":"agent_settled","aborted":false}
`
	piStop = `{"type":"message_end","message":{"role":"assistant","stopReason":"stop","usage":{"totalTokens":15}}}
`
)

// Pi exits 0 although the request failed; the driver must not take that for an
// answer.
func TestPiFailuresBehindExitZero(t *testing.T) {
	for name, tc := range map[string]struct {
		body string
		want agent.ErrorKind
	}{
		"429 in the event stream": {"cat <<'E'\n" + piError + "E\n", agent.ErrQuotaExhausted},
		"recovered, no result":    {"cat <<'E'\n" + piError + piStop + "E\n", agent.ErrSchemaInvalid},
		"stops without result":    {"cat <<'E'\n" + piStop + "E\n", agent.ErrSchemaInvalid},
		"startup failure":         {"echo 'Model \"m\" not found' >&2; exit 1", agent.ErrFatal},
		"garbage":                 {"echo hello", agent.ErrFatal},
	} {
		s := testSession(t, agent.RoleReviewer, t.TempDir())
		d, err := NewPi(PiConfig{Common: common(script(t, tc.body)), BridgeBin: "/bin/false"}, fixed(s))
		if err != nil {
			t.Fatal(err)
		}
		if res, kind, err := d.ExecuteTurn(context.Background(), agent.TurnRequest{Role: agent.RoleReviewer}); err == nil || kind != tc.want {
			t.Errorf("%s: res = %+v, kind = %q, err = %v; want %q", name, res, kind, err, tc.want)
		}
	}
}

// The process sees only allowlisted variables, an isolated HOME and no project
// directory.
func TestPiCleanRoom(t *testing.T) {
	t.Setenv("SYNKLOR_TEST_SECRET", "leak")
	t.Setenv("SYNKLOR_TEST_KEY", "allowed")
	dump := filepath.Join(t.TempDir(), "dump")
	s := testSession(t, agent.RoleReviewer, t.TempDir())
	c := common(script(t, `{ env; pwd; for a; do echo "arg:$a"; done; cat; } > `+dump))
	c.InheritEnv = []string{"SYNKLOR_TEST_KEY"}
	d, err := NewPi(PiConfig{Common: c, BridgeBin: "/bin/false"}, fixed(s))
	if err != nil {
		t.Fatal(err)
	}
	if _, kind, err := d.ExecuteTurn(context.Background(), agent.TurnRequest{Role: agent.RoleReviewer, UserMessage: "USER_MESSAGE"}); kind != agent.ErrSchemaInvalid {
		t.Fatalf("kind = %q, err = %v", kind, err)
	}
	data, err := os.ReadFile(dump)
	if err != nil {
		t.Fatal(err)
	}
	got := string(data)
	home := "HOME=" + filepath.Join(s.RunDir, "cli", "reviewer", "x", "home")
	for _, want := range []string{home + "\n", "SYNKLOR_TEST_KEY=allowed", "USER_MESSAGE", "arg:-ne\n", "arg:-ns\n", "arg:-np\n", "arg:-nc\n", "arg:-na\n", "arg:-nbt\n", "arg:--no-mcp\n", "arg:--no-session\n", "arg:json\n", "arg:read_file,list_dir,search_text,request_test,ask_human,submit_result\n"} {
		if !strings.Contains(got, want) {
			t.Errorf("missing %q", want)
		}
	}
	for _, bad := range []string{"leak", os.Getenv("HOME") + "\n", s.WorktreePath} {
		if strings.Contains(got, bad) {
			t.Errorf("leaked %q", bad)
		}
	}
}

func TestPiMissingCredentialVariable(t *testing.T) {
	c := common("/bin/true")
	c.InheritEnv = []string{"SYNKLOR_TEST_NOT_SET"}
	d, err := NewPi(PiConfig{Common: c, BridgeBin: "/bin/false"}, fixed(testSession(t, agent.RoleReviewer, t.TempDir())))
	if err != nil {
		t.Fatal(err)
	}
	if _, _, err := d.ExecuteTurn(context.Background(), agent.TurnRequest{Role: agent.RoleReviewer}); err == nil || !strings.Contains(err.Error(), "SYNKLOR_TEST_NOT_SET") {
		t.Errorf("err = %v", err)
	}
}

func TestTurnTimeoutKillsCLI(t *testing.T) {
	d, err := NewPi(PiConfig{Common: common(script(t, "sleep 60 & wait")), BridgeBin: "/bin/false"}, fixed(testSession(t, agent.RoleReviewer, t.TempDir())))
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 200*time.Millisecond)
	defer cancel()
	start := time.Now()
	if _, kind, err := d.ExecuteTurn(ctx, agent.TurnRequest{Role: agent.RoleReviewer}); kind != agent.ErrTransient || err == nil {
		t.Errorf("kind = %q, err = %v", kind, err)
	}
	if time.Since(start) > 20*time.Second {
		t.Error("the CLI was not killed")
	}
}

func newClaude(t *testing.T, bin string, s tools.Session) *ClaudeCLIDriver {
	t.Helper()
	t.Setenv("ANTHROPIC_API_KEY", "fake")
	c := common(bin)
	c.InheritEnv = []string{"ANTHROPIC_API_KEY"}
	d, err := NewClaude(ClaudeConfig{Common: c, Auth: ClaudeAPIKey}, fixed(s))
	if err != nil {
		t.Fatal(err)
	}
	return d
}

func TestClaudeResults(t *testing.T) {
	for name, tc := range map[string]struct {
		body string
		want agent.ErrorKind
	}{
		"ok":                   {`echo '{"type":"result","subtype":"success","is_error":false,"structured_output":{"verdict":"ok","implicit_decisions":["d"]},"usage":{"input_tokens":3,"output_tokens":4}}'`, agent.ErrNone},
		"429 labelled success": {`echo '{"type":"result","subtype":"success","is_error":true,"api_error_status":429,"result":"API Error"}'; exit 1`, agent.ErrQuotaExhausted},
		"not logged in":        {`echo '{"type":"result","subtype":"success","is_error":true,"api_error_status":null,"api_error":"no_credential","result":"x"}'; exit 1`, agent.ErrAuthExpired},
		"no structured output": {`echo '{"type":"result","subtype":"success","is_error":false,"result":"hi"}'`, agent.ErrSchemaInvalid},
		"schema violation":     {`echo '{"type":"result","is_error":false,"structured_output":{"verdict":"ok"}}'`, agent.ErrSchemaInvalid},
		"sandbox refusal":      {`echo 'Error: sandbox required but unavailable: socat not installed'; exit 1`, agent.ErrFatal},
		"silent crash":         {`exit 3`, agent.ErrFatal},
	} {
		s := testSession(t, agent.RoleReviewer, t.TempDir())
		res, kind, err := newClaude(t, script(t, tc.body), s).ExecuteTurn(context.Background(), agent.TurnRequest{Role: agent.RoleReviewer})
		if kind != tc.want || (err == nil) != (tc.want == agent.ErrNone) {
			t.Errorf("%s: kind = %q, err = %v; want %q", name, kind, err, tc.want)
		}
		rows, auditErr := memory.OpenAudit(s.RunDir).Verified()
		if auditErr != nil {
			t.Fatal(auditErr)
		}
		if name == "ok" && (res == nil || res.TokenUsage != 7 || len(rows) != 1) {
			t.Errorf("ok: res = %+v, audit = %+v", res, rows)
		}
	}
}

func TestClaudePreflight(t *testing.T) {
	path := t.TempDir()
	d := func(version, path string) error {
		c := newClaude(t, script(t, "echo '"+version+" (Claude Code)'"), tools.Session{})
		c.cfg.Path = path
		return c.Preflight(context.Background())
	}
	for _, dep := range []string{"bwrap", "socat"} {
		if err := d("2.1.358", path); err == nil || !strings.Contains(err.Error(), dep) {
			t.Errorf("missing %s: %v", dep, err)
		}
		if err := os.WriteFile(filepath.Join(path, dep), nil, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	for version, ok := range map[string]bool{"2.1.358": true, "2.1.257": true, "3.0.0": true, "2.1.256": false, "2.0.999": false, "1.9.9": false, "unknown": false} {
		if err := d(version, path); (err == nil) != ok {
			t.Errorf("version %s: %v", version, err)
		}
	}
}

func TestClaudeIsFailClosed(t *testing.T) {
	d := newClaude(t, "/bin/true", tools.Session{})
	settings, err := d.settings(false)
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{`"failIfUnavailable":true`, `"allowUnsandboxedCommands":false`, `"enabled":true`, `"blockReadsOutsideWorkingDirectories":true`, `CLAUDE.md`} {
		if !strings.Contains(settings, want) {
			t.Errorf("settings lack %s: %s", want, settings)
		}
	}
	if open, err := d.settings(true); err != nil || strings.Contains(open, "CLAUDE.md") {
		t.Errorf("AllowRepoCtx is ignored: %s, %v", open, err)
	}
}

func TestClaudeAuthConfig(t *testing.T) {
	key := common("/bin/true")
	key.InheritEnv = []string{"ANTHROPIC_API_KEY"}
	for name, cfg := range map[string]ClaudeConfig{
		"no mode":                  {Common: key},
		"bare without key":         {Common: common("/bin/true"), Auth: ClaudeAPIKey},
		"subscription with key":    {Common: key, Auth: ClaudeSubscription, ConfigDir: "/x"},
		"subscription without dir": {Common: common("/bin/true"), Auth: ClaudeSubscription},
	} {
		if _, err := NewClaude(cfg, fixed(tools.Session{})); err == nil {
			t.Errorf("%s accepted", name)
		}
	}
	d, err := NewClaude(ClaudeConfig{Common: common("/bin/true"), Auth: ClaudeSubscription, ConfigDir: "/x"}, fixed(tools.Session{}))
	if err != nil {
		t.Fatal(err)
	}
	if args := d.args("p", "s", "j"); slices.Contains(args, "--bare") || !slices.Contains(args, "--safe-mode") {
		t.Errorf("args = %q; --bare cannot use a subscription", args)
	}
}

func TestReadOnlyDriversRejectWorker(t *testing.T) {
	s := testSession(t, agent.RoleWorker, t.TempDir())
	codex, err := NewCodex(CodexConfig{Common: common("/bin/true")}, fixed(s))
	if err != nil {
		t.Fatal(err)
	}
	for _, r := range []agent.Runner{newClaude(t, "/bin/true", s), codex} {
		if _, kind, err := r.ExecuteTurn(context.Background(), agent.TurnRequest{Role: agent.RoleWorker}); err == nil || kind != agent.ErrFatal {
			t.Errorf("%T accepted the worker role", r)
		}
	}
}

func TestCodexGuards(t *testing.T) {
	for _, bad := range []string{`sandbox_mode="read-only"`, `sandbox_workspace_write.network_access=true`, `permissions.synklor.network={enabled=true}`, `features.network_proxy=false`, ` "permissions".x=1`, `project_doc_max_bytes=1`, `mcp_servers.x={}`, `novalue`} {
		if _, err := NewCodex(CodexConfig{Common: common("/bin/true"), ExtraConfig: []string{bad}}, fixed(tools.Session{})); err == nil {
			t.Errorf("extra_config %q accepted", bad)
		}
	}
	build := func(cfg CodexConfig, allowCtx bool) string {
		cfg.Common = common("/bin/true")
		d, err := NewCodex(cfg, fixed(tools.Session{}))
		if err != nil {
			t.Fatal(err)
		}
		return strings.Join(d.args("/wt", "/schema", allowCtx), "\n")
	}
	plain := build(CodexConfig{}, false)
	for _, want := range []string{"--ignore-user-config", "--ignore-rules", "--ephemeral", "--strict-config", "project_doc_max_bytes=0", `default_permissions="synklor"`, `"**/AGENTS.md"="deny"`} {
		if !strings.Contains(plain, want) {
			t.Errorf("args lack %s", want)
		}
	}
	for _, bad := range []string{"--sandbox", "\n-s\n", "sandbox_mode", "network"} {
		if strings.Contains(plain, bad) {
			t.Errorf("args contain %q", bad)
		}
	}
	if net := build(CodexConfig{NetworkAllow: []string{"example.com"}}, false); !strings.Contains(net, "features.network_proxy=true") || !strings.Contains(net, `domains={"example.com"="allow"}`) {
		t.Errorf("a network allowlist without the proxy has no effect: %s", net)
	}
	if ctx := build(CodexConfig{}, true); strings.Contains(ctx, "project_doc_max_bytes") || strings.Contains(ctx, "deny") {
		t.Error("AllowRepoCtx is ignored")
	}
}

func TestCodexResults(t *testing.T) {
	for name, tc := range map[string]struct {
		body string
		want agent.ErrorKind
	}{
		"ok": {`cat <<'E'
{"type":"thread.started","thread_id":"t"}
{"type":"item.completed","item":{"type":"error","message":"just a warning","severity":"warning"}}
{"type":"item.completed","item":{"type":"agent_message","text":"{\"verdict\":\"ok\",\"implicit_decisions\":[]}"}}
{"type":"turn.completed","usage":{"input_tokens":10,"cached_input_tokens":5,"output_tokens":5}}
E`, agent.ErrNone},
		"quota": {`cat <<'E'
{"type":"error","message":"Quota exceeded. Check your plan and billing details."}
{"type":"turn.failed","error":{"message":"Quota exceeded. Check your plan and billing details."}}
E
exit 1`, agent.ErrQuotaExhausted},
		"dropped limits are still enforced": {`echo '{"type":"item.completed","item":{"type":"agent_message","text":"{\"verdict\":\"\",\"implicit_decisions\":[]}"}}'`, agent.ErrSchemaInvalid},
		"prose":                             {`echo '{"type":"item.completed","item":{"type":"agent_message","text":"looks good"}}'`, agent.ErrSchemaInvalid},
		"silent crash":                      {`exit 3`, agent.ErrFatal},
	} {
		s := testSession(t, agent.RoleReviewer, t.TempDir())
		d, err := NewCodex(CodexConfig{Common: common(script(t, tc.body))}, fixed(s))
		if err != nil {
			t.Fatal(err)
		}
		res, kind, err := d.ExecuteTurn(context.Background(), agent.TurnRequest{Role: agent.RoleReviewer})
		if kind != tc.want || (err == nil) != (tc.want == agent.ErrNone) {
			t.Errorf("%s: kind = %q, err = %v; want %q", name, kind, err, tc.want)
		}
		if name == "ok" && (res == nil || res.TokenUsage != 15) {
			t.Errorf("ok: %+v", res)
		}
	}
}
