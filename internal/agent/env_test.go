package agent

import (
	"bytes"
	"context"
	"os/exec"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"
)

func TestBuildEnv(t *testing.T) {
	t.Setenv("SYNKLOR_TEST_SECRET", "leak")
	t.Setenv("SYNKLOR_TEST_ALLOWED", "yes")
	env, err := BuildEnv(EnvSpec{Path: "/bin", Home: "/iso", Inherit: []string{"SYNKLOR_TEST_ALLOWED"}, Set: map[string]string{"A": "1"}})
	if err != nil {
		t.Fatal(err)
	}
	want := []string{"A=1", "HOME=/iso", "PATH=/bin", "SYNKLOR_TEST_ALLOWED=yes"}
	if !slices.Equal(env, want) {
		t.Fatalf("env = %q, want exactly %q", env, want)
	}
}

func TestBuildEnvRejects(t *testing.T) {
	t.Setenv("SYNKLOR_TEST_EMPTY", "")
	for name, spec := range map[string]EnvSpec{
		"no path":         {Home: "/h"},
		"no home":         {Path: "/bin"},
		"missing inherit": {Path: "/bin", Home: "/h", Inherit: []string{"SYNKLOR_TEST_DOES_NOT_EXIST"}},
		"empty inherit":   {Path: "/bin", Home: "/h", Inherit: []string{"SYNKLOR_TEST_EMPTY"}},
		"override home":   {Path: "/bin", Home: "/h", Set: map[string]string{"HOME": "/root"}},
		"bad name":        {Path: "/bin", Home: "/h", Set: map[string]string{"A=B": "1"}},
	} {
		if env, err := BuildEnv(spec); err == nil {
			t.Errorf("%s: got %q, want error", name, env)
		}
	}
}

func TestCommandDoesNotInheritEnvironment(t *testing.T) {
	t.Setenv("SYNKLOR_TEST_SECRET", "leak")
	cmd := Command(context.Background(), nil, t.TempDir(), "/usr/bin/env")
	var out bytes.Buffer
	cmd.Stdout = &out
	if err := RunCommand(cmd); err != nil {
		t.Fatal(err)
	}
	if strings.Contains(out.String(), "leak") {
		t.Fatalf("host environment leaked: %s", out.String())
	}
}

func alive(t *testing.T, pid int) bool {
	t.Helper()
	// A killed orphan may stay a zombie until init reaps it.
	state, err := exec.Command("ps", "-o", "stat=", "-p", strconv.Itoa(pid)).Output()
	return err == nil && syscall.Kill(pid, 0) == nil && !strings.HasPrefix(strings.TrimSpace(string(state)), "Z")
}

func TestRunCommandKillsGroup(t *testing.T) {
	for name, tc := range map[string]struct {
		script  string
		timeout time.Duration
		wantErr bool
	}{
		"timeout":               {"sleep 60 & echo $!; wait", 300 * time.Millisecond, true},
		"orphan of clean exit":  {"sleep 60 & echo $!", 30 * time.Second, false},
		"orphan holding stdout": {"sleep 60 & echo $!; exit 0", 30 * time.Second, false},
	} {
		t.Run(name, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(context.Background(), tc.timeout)
			defer cancel()
			cmd := Command(ctx, []string{"PATH=/usr/bin:/bin"}, t.TempDir(), "sh", "-c", tc.script)
			var out bytes.Buffer
			cmd.Stdout = &out
			start := time.Now()
			err := RunCommand(cmd)
			if (err != nil) != tc.wantErr {
				t.Fatalf("err = %v, want error %v", err, tc.wantErr)
			}
			if d := time.Since(start); d > 20*time.Second {
				t.Fatalf("took %s", d)
			}
			pid, err := strconv.Atoi(strings.TrimSpace(out.String()))
			if err != nil {
				t.Fatal(err)
			}
			for deadline := time.Now().Add(2 * time.Second); alive(t, pid); time.Sleep(10 * time.Millisecond) {
				if time.Now().After(deadline) {
					t.Fatalf("grandchild %d survived", pid)
				}
			}
		})
	}
}

func TestTestSpecValidate(t *testing.T) {
	for _, ok := range []string{".", "./...", "./internal/foo", "./internal/foo/..."} {
		if err := (TestSpec{TargetPackage: ok}).Validate(); err != nil {
			t.Errorf("%q: %v", ok, err)
		}
	}
	for _, bad := range []string{"", "-exec=/bin/sh", "./../x", "../x", "/etc", "./a b", "./-x", "fmt", "./.../x"} {
		if err := (TestSpec{TargetPackage: bad}).Validate(); err == nil {
			t.Errorf("%q accepted", bad)
		}
	}
	if err := (TestSpec{TargetPackage: ".", TestFilter: "("}).Validate(); err == nil {
		t.Error("invalid filter accepted")
	}
}
