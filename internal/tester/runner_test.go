package tester

import (
	"context"
	"encoding/json"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/slighter12/synklor/internal/agent"
	"github.com/slighter12/synklor/internal/config"
)

// These tests run the real bubblewrap. Without it they fail on purpose: a skipped
// isolation test would look like a proven one.

func shell(script string) config.Tester {
	return config.Tester{
		Bwrap: "/usr/bin/bwrap", Path: "/usr/bin:/bin", TimeoutSeconds: 30, MaxLogBytes: 1 << 20,
		Commands: []config.TestCommand{{Name: "sh", Argv: []string{"/bin/sh", "-c", script}, Format: config.FormatText}},
	}
}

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

func runTests(t *testing.T, cfg config.Tester, wt string, spec agent.TestSpec) (*Report, string) {
	t.Helper()
	r, err := NewRunner(cfg)
	if err != nil {
		t.Fatal(err)
	}
	if spec.TargetPackage == "" {
		spec.TargetPackage = "./..."
	}
	logPath := filepath.Join(t.TempDir(), "logs", "test-round-1.log")
	rep, err := r.Run(context.Background(), wt, spec, logPath)
	if err != nil {
		t.Fatal(err)
	}
	log, err := os.ReadFile(logPath)
	if err != nil {
		t.Fatal(err)
	}
	return rep, string(log)
}

func TestSandboxIsolation(t *testing.T) {
	t.Setenv("SYNKLOR_TEST_SECRET", "leak")
	home, err := os.UserHomeDir()
	if err != nil {
		t.Fatal(err)
	}
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer l.Close()
	_, port, err := net.SplitHostPort(l.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	wt := t.TempDir()
	write(t, wt, map[string]string{"a.txt": "original", ".git": "gitdir: /somewhere"})

	cfg := shell(`echo "BEGIN""-OUTPUT"
echo "user-home:$(ls -A ` + home + ` 2>&1 | head -1)"
echo "home:$HOME $(ls -A $HOME | wc -l)"
echo "net:$(tail -n +3 /proc/net/dev | cut -d: -f1 | tr -d ' ' | tr '\n' ,)"
if (exec 3<>/dev/tcp/127.0.0.1/` + port + `) 2>/dev/null; then echo host-port:open; else echo host-port:closed; fi
if echo x 2>/dev/null > .git; then echo git:writable; else echo git:ro; fi
if rm .git 2>/dev/null; then echo git:removable; else echo git:kept; fi
if echo x 2>/dev/null > /usr/x; then echo usr:writable; else echo usr:ro; fi
echo changed > a.txt; echo new > b.txt; echo "inside:$(cat a.txt)"
grep CapEff /proc/self/status
echo "pids:$(ls -d /proc/[0-9]* | wc -l)"
if unshare -U true 2>/dev/null; then echo userns:allowed; else echo userns:denied; fi
echo "whoami:$(id -un)"
env`)
	cfg.Commands[0].Argv[0] = "/bin/bash" // /dev/tcp
	cfg.Env = map[string]string{"SYNKLOR_ALLOWED": "yes"}
	rep, log := runTests(t, cfg, wt, agent.TestSpec{})
	if !rep.Passed {
		t.Fatalf("report = %+v\n%s", rep, log)
	}
	// The log starts with the script, which mentions every possible answer.
	_, log, ok := strings.Cut(log, "BEGIN-OUTPUT\n")
	if !ok {
		t.Fatal("no output")
	}
	for _, want := range []string{
		"user-home:ls: cannot access", "home:/home/tester 0\n", "net:lo,\n", "host-port:closed", "git:ro", "git:kept", "usr:ro",
		"inside:changed", "CapEff:\t0000000000000000", "userns:denied", "whoami:tester", "SYNKLOR_ALLOWED=yes",
	} {
		if !strings.Contains(log, want) {
			t.Errorf("missing %q", want)
		}
	}
	if strings.Contains(log, "leak") {
		t.Error("the host environment leaked")
	}
	if t.Failed() {
		t.Log(log)
	}
	if b, err := os.ReadFile(filepath.Join(wt, "a.txt")); err != nil || string(b) != "original" {
		t.Errorf("a write reached the host: %q, %v", b, err)
	}
	if _, err := os.Stat(filepath.Join(wt, "b.txt")); err == nil {
		t.Error("a new file reached the host")
	}
}

func TestSandboxTimeoutKillsEverything(t *testing.T) {
	const marker = "86399.25" // recognizable sleep duration
	cfg := shell("setsid sleep " + marker + " & sleep " + marker)
	cfg.TimeoutSeconds = 1
	start := time.Now()
	rep, _ := runTests(t, cfg, t.TempDir(), agent.TestSpec{})
	if rep.Passed || !rep.Steps[0].TimedOut || !strings.Contains(rep.CondensedTrace, "time limit") {
		t.Errorf("report = %+v", rep)
	}
	if time.Since(start) > 15*time.Second {
		t.Error("the kill took too long")
	}
	deadline := time.Now().Add(5 * time.Second)
	for {
		procs, err := filepath.Glob("/proc/[0-9]*/cmdline")
		if err != nil {
			t.Fatal(err)
		}
		alive := slices.ContainsFunc(procs, func(p string) bool {
			b, err := os.ReadFile(p)
			return err == nil && strings.HasPrefix(string(b), "sleep\x00"+marker)
		})
		if !alive {
			return
		}
		if time.Now().After(deadline) {
			t.Fatal("a process survived the time limit")
		}
		time.Sleep(20 * time.Millisecond)
	}
}

func TestNoVerdictWithoutSandbox(t *testing.T) {
	marker := filepath.Join(t.TempDir(), "ran")
	broken := filepath.Join(t.TempDir(), "bwrap")
	if err := os.WriteFile(broken, []byte("#!/bin/sh\necho 'bwrap: setting up uid map: Permission denied' >&2\nexit 1\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	for _, bin := range []string{broken, "/nonexistent/bwrap"} {
		cfg := shell("touch " + marker)
		cfg.Bwrap = bin
		r, err := NewRunner(cfg)
		if err != nil {
			t.Fatal(err)
		}
		if err := r.Preflight(context.Background()); err == nil {
			t.Errorf("%s: preflight passed", bin)
		}
		if rep, err := r.Run(context.Background(), t.TempDir(), agent.TestSpec{TargetPackage: "."}, filepath.Join(t.TempDir(), "log")); err == nil {
			t.Errorf("%s: got a verdict: %+v", bin, rep)
		}
	}
	if _, err := os.Stat(marker); err == nil {
		t.Error("the command ran outside the sandbox")
	}
	r, err := NewRunner(shell("true"))
	if err != nil {
		t.Fatal(err)
	}
	if err := r.Preflight(context.Background()); err != nil {
		t.Errorf("preflight with the real bubblewrap: %v", err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if _, err := r.Run(ctx, t.TempDir(), agent.TestSpec{TargetPackage: "."}, filepath.Join(t.TempDir(), "log")); err == nil {
		t.Error("a cancelled run produced a verdict")
	}
}

func TestRunnerConfig(t *testing.T) {
	home, err := os.UserHomeDir()
	if err != nil {
		t.Fatal(err)
	}
	link := filepath.Join(t.TempDir(), "link")
	if err := os.Symlink(home, link); err != nil {
		t.Fatal(err)
	}
	for name, breakIt := range map[string]func(*config.Tester){
		"relative bwrap":  func(c *config.Tester) { c.Bwrap = "bwrap" },
		"no path":         func(c *config.Tester) { c.Path = "" },
		"no timeout":      func(c *config.Tester) { c.TimeoutSeconds = 0 },
		"no log limit":    func(c *config.Tester) { c.MaxLogBytes = 0 },
		"no commands":     func(c *config.Tester) { c.Commands = nil },
		"unknown format":  func(c *config.Tester) { c.Commands[0].Format = "" },
		"bare filter":     func(c *config.Tester) { c.Commands[0].Argv = []string{"go", "test", "{filter}"} },
		"home mount":      func(c *config.Tester) { c.Mounts = []config.Mount{{Source: home, Mode: "ro"}} },
		"parent of home":  func(c *config.Tester) { c.Mounts = []config.Mount{{Source: filepath.Dir(home), Mode: "overlay"}} },
		"link to home":    func(c *config.Tester) { c.Mounts = []config.Mount{{Source: link, Mode: "ro"}} },
		"root mount":      func(c *config.Tester) { c.Mounts = []config.Mount{{Source: "/", Mode: "ro"}} },
		"run mount":       func(c *config.Tester) { c.Mounts = []config.Mount{{Source: "/run", Mode: "ro"}} },
		"missing mount":   func(c *config.Tester) { c.Mounts = []config.Mount{{Source: "/nonexistent", Mode: "ro"}} },
		"writable mount":  func(c *config.Tester) { c.Mounts = []config.Mount{{Source: t.TempDir(), Mode: "rw"}} },
		"relative source": func(c *config.Tester) { c.Mounts = []config.Mount{{Source: "x", Mode: "ro"}} },
	} {
		cfg := shell("true")
		breakIt(&cfg)
		if _, err := NewRunner(cfg); err == nil {
			t.Errorf("%s accepted", name)
		}
	}
}

func TestStepsStopAtFirstFailure(t *testing.T) {
	cfg := shell("")
	step := func(name, script string, failOnOutput bool) config.TestCommand {
		return config.TestCommand{Name: name, Argv: []string{"/bin/sh", "-c", script}, Format: config.FormatText, FailOnOutput: failOnOutput}
	}
	cfg.Commands = []config.TestCommand{step("one", "echo fine", false), step("fmt", "echo bad.go", true), step("never", "echo NEVER", false)}
	rep, log := runTests(t, cfg, t.TempDir(), agent.TestSpec{})
	if rep.Passed || len(rep.Steps) != 2 || strings.Contains(log, "NEVER") || !strings.Contains(rep.CondensedTrace, "bad.go") {
		t.Errorf("report = %+v", rep)
	}
	cfg = shell("yes | head -c 100000")
	cfg.MaxLogBytes = 1000
	if rep, log := runTests(t, cfg, t.TempDir(), agent.TestSpec{}); rep.Passed || len(log) > 2000 || !strings.Contains(rep.CondensedTrace, "exceeds") {
		t.Errorf("log flood: %+v", rep.Steps)
	}
	cfg = shell("echo src/app.py:12: AssertionError; exit 3")
	if rep, _ := runTests(t, cfg, t.TempDir(), agent.TestSpec{}); rep.Passed || rep.Steps[0].ExitCode != 3 || !slices.Equal(rep.Locations, []string{"src/app.py:12"}) {
		t.Errorf("exit code: %+v", rep)
	}
}

var testSpec = agent.TestSpec{TargetPackage: "./..."}

// goConfig runs the composite Go check with the host toolchain and a throwaway
// view of its build cache.
func goConfig(t *testing.T) config.Tester {
	t.Helper()
	out, err := exec.Command("go", "env", "-json", "GOROOT", "GOCACHE").Output()
	if err != nil {
		t.Fatal(err)
	}
	var env struct{ GOROOT, GOCACHE string }
	if err := json.Unmarshal(out, &env); err != nil {
		t.Fatal(err)
	}
	return config.Tester{
		Bwrap: "/usr/bin/bwrap", Path: env.GOROOT + "/bin:/usr/bin:/bin", TimeoutSeconds: 120, MaxLogBytes: 8 << 20,
		Env:    map[string]string{"GOCACHE": env.GOCACHE, "GOFLAGS": "-buildvcs=false", "GOPROXY": "off", "GOTOOLCHAIN": "local"},
		Mounts: []config.Mount{{Source: env.GOROOT, Mode: config.MountReadOnly}, {Source: env.GOCACHE, Mode: config.MountOverlay}},
		Commands: []config.TestCommand{
			{Name: "gofmt", Argv: []string{"gofmt", "-l", "."}, Format: config.FormatText, FailOnOutput: true},
			{Name: "test", Argv: []string{"go", "test", "-json", "-count=1", "-run={filter}", "{package}"}, Format: config.FormatGoTestJSON},
		},
	}
}

func TestGoReports(t *testing.T) {
	cfg := goConfig(t)
	base := map[string]string{
		"go.mod":      "module example.com/m\n\ngo 1.24\n",
		"a.go":        "package m\n\nfunc Add(a, b int) int { return a + b }\n",
		"a_test.go":   "package m\n\nimport \"testing\"\n\nfunc TestAdd(t *testing.T) {\n\tif got := Add(1, 2); got != 3 {\n\t\tt.Fatalf(\"got %d\", got)\n\t}\n}\n\nfunc TestTable(t *testing.T) {\n\tt.Run(\"zero\", func(t *testing.T) {\n\t\tif Add(0, 0) != 0 {\n\t\t\tt.Error(\"nonzero\")\n\t\t}\n\t})\n}\n",
		"b/b.go":      "package b\n",
		"c/c_test.go": "package c\n\nimport \"testing\"\n\nfunc TestC(t *testing.T) { t.Skip(\"later\") }\n",
	}
	for name, tc := range map[string]struct {
		change map[string]string
		spec   agent.TestSpec
		check  func(r *Report) bool
	}{
		"pass": {nil, agent.TestSpec{MeasureTiming: true}, func(r *Report) bool {
			return r.Passed && r.Total == 3 && r.PassedCount == 2 && r.SkippedCount == 1 && len(r.Slowest) == 3 && len(r.Tests) == 3 && r.FailureDigest == ""
		}},
		"filter":               {nil, agent.TestSpec{TestFilter: "^TestAdd$"}, func(r *Report) bool { return r.Passed && slices.Equal(r.Tests, []string{"example.com/m.TestAdd"}) }},
		"filter without match": {nil, agent.TestSpec{TestFilter: "Nope"}, func(r *Report) bool { return !r.Passed && strings.Contains(r.CondensedTrace, "no test matched") }},
		"test fails": {map[string]string{"a.go": "package m\n\nfunc Add(a, b int) int { return a - b }\n"}, agent.TestSpec{}, func(r *Report) bool {
			return !r.Passed && slices.Equal(r.FailedTests, []string{"example.com/m.TestAdd"}) && r.PassedCount == 1 &&
				slices.Equal(r.Locations, []string{"a_test.go:7"}) && strings.Contains(r.CondensedTrace, "got -1")
		}},
		"subtest fails": {map[string]string{"a.go": "package m\n\nfunc Add(a, b int) int { return a + b + 1 }\n"}, agent.TestSpec{TestFilter: "TestTable"}, func(r *Report) bool {
			return !r.Passed && slices.Equal(r.FailedTests, []string{"example.com/m.TestTable/zero"})
		}},
		"build fails": {map[string]string{"a.go": "package m\n\nfunc Add(a, b int) int { return x }\n"}, agent.TestSpec{}, func(r *Report) bool {
			return !r.Passed && strings.Contains(r.CondensedTrace, "undefined: x") && slices.Contains(r.Locations, "a.go:3")
		}},
		"not formatted": {map[string]string{"b/b.go": "package   b\n"}, agent.TestSpec{}, func(r *Report) bool {
			return !r.Passed && len(r.Steps) == 1 && strings.Contains(r.CondensedTrace, "b/b.go")
		}},
		"exit code hidden by TestMain": {map[string]string{
			"a.go":         "package m\n\nfunc Add(a, b int) int { return a - b }\n",
			"main_test.go": "package m\n\nimport (\n\t\"os\"\n\t\"testing\"\n)\n\nfunc TestMain(m *testing.M) {\n\tm.Run()\n\tos.Exit(0)\n}\n",
		}, agent.TestSpec{}, func(r *Report) bool { return !r.Passed && slices.Contains(r.FailedTests, "example.com/m.TestAdd") }},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			wt := t.TempDir()
			write(t, wt, base)
			write(t, wt, tc.change)
			rep, log := runTests(t, cfg, wt, tc.spec)
			if !tc.check(rep) {
				t.Errorf("report = %+v\n%s", rep, log)
			}
			if len(rep.CondensedTrace) > maxTraceBytes+3 {
				t.Errorf("trace has %d bytes", len(rep.CondensedTrace))
			}
		})
	}
}
