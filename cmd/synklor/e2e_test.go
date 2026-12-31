package main

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"syscall"
	"testing"
	"time"
)

// TestMain lets the test binary stand in for the synklor binary, so that every
// command below runs in its own process.
func TestMain(m *testing.M) {
	if os.Getenv("SYNKLOR_TEST_AS_CLI") == "1" {
		main()
	}
	os.Exit(m.Run())
}

type cli struct {
	t   *testing.T
	env []string
}

func (c cli) command(args ...string) (*exec.Cmd, *bytes.Buffer) {
	cmd := exec.Command(os.Args[0], args...)
	cmd.Env = append(os.Environ(), c.env...)
	var out bytes.Buffer
	cmd.Stdout, cmd.Stderr = &out, &out
	return cmd, &out
}

func (c cli) run(wantCode int, args ...string) string {
	c.t.Helper()
	cmd, out := c.command(args...)
	err := cmd.Run()
	var exit *exec.ExitError
	if err != nil && !errors.As(err, &exit) {
		c.t.Fatal(err)
	}
	if code := cmd.ProcessState.ExitCode(); code != wantCode {
		c.t.Fatalf("synklor %q: exit code %d, want %d\n%s", args, code, wantCode, out)
	}
	return out.String()
}

func expect(t *testing.T, output string, want ...string) {
	t.Helper()
	for _, w := range want {
		if !strings.Contains(output, w) {
			t.Errorf("output lacks %q:\n%s", w, output)
		}
	}
}

const (
	goodAdd = "package calc\n\n// Add adds.\nfunc Add(a, b int) int { return a + b }\n"
	badAdd  = "package calc\n\n// Add adds.\nfunc Add(a, b int) int { return a - b }\n"
)

// The scripted model implements Mul in round 1, breaks Add in round 2, and
// documents Mul after the rollback.
func scripted(t *testing.T, block chan struct{}, reached chan struct{}) http.HandlerFunc {
	agentLine := regexp.MustCompile(`^Agent: (\S+), round (\d+)`)
	return func(w http.ResponseWriter, r *http.Request) {
		data, err := io.ReadAll(r.Body)
		if err != nil {
			t.Error(err)
			return
		}
		var req struct {
			Messages []struct{ Role, Content string }
		}
		if err := json.Unmarshal(data, &req); err != nil {
			t.Error(err)
			return
		}
		first := !slices.ContainsFunc(req.Messages, func(m struct{ Role, Content string }) bool { return m.Role == "assistant" })
		m := agentLine.FindStringSubmatch(req.Messages[1].Content)
		if m == nil {
			t.Error("no agent header")
			return
		}
		tool, args := "submit_result", map[string]any{"summary": "done", "implicit_decisions": []string{}}
		if m[1] == "critic" {
			verdict := map[bool]string{true: "approve", false: "reject"}[m[2] != "1"]
			args = map[string]any{"verdict": verdict, "summary": "judged", "findings": []any{}, "implicit_decisions": []string{},
				"criteria": []any{map[string]any{"number": 1, "met": m[2] != "1", "evidence": "read it"}}}
		} else if first {
			create := func(path, content string) map[string]any {
				return map[string]any{"path": path, "op": "create", "new_text": content}
			}
			tool = "apply_patch"
			edits := []any{
				create("mul.go", "package calc\n\nfunc Mul(a, b int) int { return a * b }\n"),
				create("mul_test.go", "package calc\n\nimport \"testing\"\n\nfunc TestMul(t *testing.T) {\n\tif Mul(2, 3) != 6 {\n\t\tt.Fatal(\"wrong\")\n\t}\n}\n"),
			}
			switch m[2] {
			case "2":
				edits = []any{map[string]any{"path": "calc.go", "op": "update", "old_text": "a + b", "new_text": "a - b"}}
			case "3":
				edits = []any{map[string]any{"path": "mul.go", "op": "update", "old_text": "func Mul", "new_text": "// Mul multiplies.\nfunc Mul"}}
			}
			args = map[string]any{"edits": edits}
		} else if m[1] == "worker" && m[2] == "1" {
			select {
			case reached <- struct{}{}:
			default:
			}
			select {
			case <-block:
			case <-r.Context().Done():
				return
			}
		}
		encoded, err := json.Marshal(args)
		if err != nil {
			t.Error(err)
		}
		if err := json.NewEncoder(w).Encode(map[string]any{"choices": []any{map[string]any{"finish_reason": "tool_calls", "message": map[string]any{
			"role": "assistant", "content": "", "tool_calls": []any{map[string]any{"id": "c", "type": "function", "function": map[string]any{"name": tool, "arguments": string(encoded)}}},
		}}}}); err != nil {
			t.Error(err)
		}
	}
}

func git(t *testing.T, dir string, args ...string) string {
	t.Helper()
	cmd := exec.Command("git", args...)
	cmd.Dir = dir
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("git %v: %v\n%s", args, err, out)
	}
	return string(out)
}

func setup(t *testing.T, url string) (c cli, repo string) {
	t.Helper()
	repo = filepath.Join(t.TempDir(), "calc")
	if err := os.Mkdir(repo, 0o755); err != nil {
		t.Fatal(err)
	}
	for name, content := range map[string]string{
		"go.mod": "module example.com/calc\n\ngo 1.24\n", "calc.go": goodAdd,
		"calc_test.go": "package calc\n\nimport \"testing\"\n\nfunc TestAdd(t *testing.T) {\n\tif Add(2, 3) != 5 {\n\t\tt.Fatal(\"wrong\")\n\t}\n}\n",
	} {
		if err := os.WriteFile(filepath.Join(repo, name), []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	git(t, repo, "init", "-q")
	git(t, repo, "add", "-A")
	git(t, repo, "-c", "user.name=t", "-c", "user.email=t@localhost", "commit", "-q", "-m", "base")

	out, err := exec.Command("go", "env", "-json", "GOROOT", "GOCACHE").Output()
	if err != nil {
		t.Fatal(err)
	}
	var goEnv struct{ GOROOT, GOCACHE string }
	if err := json.Unmarshal(out, &goEnv); err != nil {
		t.Fatal(err)
	}
	config, err := json.Marshal(map[string]any{
		"backends":  map[string]any{"m": map[string]any{"type": "native", "api": "openai", "base_url": url, "model": "m", "api_key_env": "SYNKLOR_TEST_KEY", "max_tokens": 1000, "max_steps": 10}},
		"roles":     map[string]any{"planner": []string{"m"}, "reviewer": []string{"m"}, "worker": []string{"m"}, "critic": []string{"m"}},
		"reviewers": []any{map[string]any{"name": "bugs", "focus": "correctness"}},
		"harness":   map[string]any{"council": false, "middleware": true, "active_context": true},
		"limits": map[string]any{"max_rounds": 5, "max_council_rounds": 1, "max_test_requests": 1, "max_diff_files": 10, "max_diff_lines": 100,
			"turn_timeout_seconds": 60, "active_context_bytes": 8000, "backoff_seconds": []int{}},
		"tester": map[string]any{
			"bwrap": "/usr/bin/bwrap", "path": goEnv.GOROOT + "/bin:/usr/bin:/bin", "timeout_seconds": 120, "max_log_bytes": 1 << 22,
			"env":    map[string]string{"GOCACHE": goEnv.GOCACHE, "GOFLAGS": "-buildvcs=false", "GOPROXY": "off", "GOTOOLCHAIN": "local"},
			"mounts": []any{map[string]any{"source": goEnv.GOROOT, "mode": "ro"}, map[string]any{"source": goEnv.GOCACHE, "mode": "overlay"}},
			"commands": []any{
				map[string]any{"name": "gofmt", "argv": []string{"gofmt", "-l", "."}, "format": "text", "fail_on_output": true},
				map[string]any{"name": "test", "argv": []string{"go", "test", "-json", "-run={filter}", "{package}"}, "format": "go-test-json"},
			},
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	configPath := filepath.Join(t.TempDir(), "config.json")
	if err := os.WriteFile(configPath, config, 0o600); err != nil {
		t.Fatal(err)
	}
	return cli{t, []string{"SYNKLOR_TEST_AS_CLI=1", "SYNKLOR_TEST_KEY=k", "SYNKLOR_CONFIG=" + configPath, "SYNKLOR_STATE_DIR=" + filepath.Join(t.TempDir(), "state")}}, repo
}

func TestCommandsAcrossProcesses(t *testing.T) {
	block, reached := make(chan struct{}), make(chan struct{}, 1)
	srv := httptest.NewServer(scripted(t, block, reached))
	defer srv.Close()
	c, repo := setup(t, srv.URL)

	out := c.run(0, "start", "--repo", repo, "--mode", "implement", "--goal", "add Mul", "--criterion", "Mul multiplies")
	expect(t, out, "WAITING_SPEC_APPROVAL", "spec.json")
	id := regexp.MustCompile(`run: +(\S+)`).FindStringSubmatch(out)[1]
	expect(t, c.run(0, "status"), id, "implement", "add Mul")
	expect(t, c.run(0, "approve", id), "READY", "synklor resume "+id)
	expect(t, c.run(1, "approve", id), "nothing is waiting for approval")

	// kill -9 in the middle of the worker's turn.
	cmd, output := c.command("resume", id)
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	select {
	case <-reached:
	case <-time.After(60 * time.Second):
		t.Errorf("the worker never started:\n%s", output)
	}
	expect(t, c.run(0, "status", id), "RUNNING", "a process is working on it")
	expect(t, c.run(1, "resume", id), "lock")
	if err := cmd.Process.Kill(); err != nil {
		t.Fatal(err)
	}
	if err := cmd.Wait(); err == nil {
		t.Error("the killed process reported success")
	}
	expect(t, c.run(0, "status", id), "RUNNING", "the process died")

	// The next process repeats the turn, and round 2 breaks a real Go test.
	close(block)
	expect(t, c.run(3, "resume", id), "HALTED_OSCILLATION", "pass rate fell from 100% to 50%", "synklor rollback "+id)
	expect(t, c.run(0, "rollback", id), "READY", "rolled back to round 1")
	expect(t, c.run(0, "resume", id), "COMPLETED", "branch:   synklor/"+id, "report.md")
	expect(t, c.run(0, "status", id), "COMPLETED")
	expect(t, c.run(1, "resume", id), "completed")
	expect(t, c.run(1, "rollback", id), "completed")

	if got := git(t, repo, "show", "synklor/"+id+":calc.go"); got != goodAdd || got == badAdd {
		t.Errorf("calc.go on the branch = %q", got)
	}
	expect(t, git(t, repo, "show", "synklor/"+id+":mul.go"), "// Mul multiplies.")
	if s := git(t, repo, "status", "--porcelain"); s != "" {
		t.Errorf("the checkout was modified: %s", s)
	}
	if s := git(t, repo, "worktree", "list"); strings.Contains(s, "synklor-") {
		t.Errorf("the worktree is still registered: %s", s)
	}
}

func TestInterruptIsResumable(t *testing.T) {
	block, reached := make(chan struct{}), make(chan struct{}, 1)
	srv := httptest.NewServer(scripted(t, block, reached))
	defer srv.Close()
	defer close(block)
	c, repo := setup(t, srv.URL)
	out := c.run(0, "start", "--repo", repo, "--mode", "implement", "--goal", "add Mul", "--criterion", "Mul multiplies")
	id := regexp.MustCompile(`run: +(\S+)`).FindStringSubmatch(out)[1]
	cmd, output := c.command("resume", id)
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	select {
	case <-reached:
	case <-time.After(60 * time.Second):
		t.Errorf("the worker never started:\n%s", output)
	}
	if err := cmd.Process.Signal(syscall.SIGINT); err != nil {
		t.Fatal(err)
	}
	if err := cmd.Wait(); err == nil {
		t.Error("an interrupted run reported success")
	}
	expect(t, c.run(0, "status", id), "FAILED", "interrupted", "synklor resume "+id)
}

func TestUsageErrors(t *testing.T) {
	c := cli{t, []string{"SYNKLOR_TEST_AS_CLI=1", "SYNKLOR_CONFIG=", "SYNKLOR_STATE_DIR=" + t.TempDir()}}
	for _, tc := range []struct {
		code int
		args []string
		want string
	}{
		{2, []string{"start"}, "is required"},
		{2, []string{"start", "--repo", ".", "--mode", "review", "--goal", "g"}, "--config is required"},
		{2, []string{"start", "--bogus"}, "bogus"},
		{1, []string{"start", "--repo", ".", "--mode", "review", "--goal", "g", "--config", "/nonexistent"}, "no such file"},
		{2, []string{"resume"}, "run id is required"},
		{2, []string{"resume", "x", "y"}, "unexpected argument"},
		{1, []string{"resume", "20260101-000000-abcdef"}, "does not exist"},
		{1, []string{"status", "../../etc"}, "does not exist"},
		{0, []string{"status"}, "no runs"},
		{0, []string{"start", "--help"}, "Usage: synklor start"},
	} {
		t.Run(fmt.Sprint(tc.args), func(t *testing.T) { expect(t, cli{t, c.env}.run(tc.code, tc.args...), tc.want) })
	}
}
