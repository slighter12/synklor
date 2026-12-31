// Package tester provides the consumer-isolated command runner, checker integrity
// guard, log dehydrator, and supply-chain gatekeeper.
package tester

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"os/exec"
	"os/user"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/slighter12/synklor/internal/agent"
	"github.com/slighter12/synklor/internal/config"
	"github.com/slighter12/synklor/internal/memory"
)

// Paths inside the sandbox.
const (
	sandboxWorkspace = "/workspace"
	sandboxHome      = "/home/tester"
)

// Runner executes the configured commands in bubblewrap. There is no unsandboxed
// mode: when bubblewrap does not work, nothing runs.
type Runner struct {
	cfg    config.Tester
	system []string // bwrap arguments for the operating system and the mounts
}

// NewRunner validates cfg.
func NewRunner(cfg config.Tester) (*Runner, error) {
	switch {
	case !filepath.IsAbs(cfg.Bwrap):
		return nil, errors.New("tester: bwrap must be an absolute path")
	case cfg.Path == "":
		return nil, errors.New("tester: path is required")
	case cfg.TimeoutSeconds <= 0:
		return nil, errors.New("tester: timeout_seconds must be positive")
	case cfg.MaxLogBytes <= 0:
		return nil, errors.New("tester: max_log_bytes must be positive")
	case len(cfg.Commands) == 0:
		return nil, errors.New("tester: at least one command is required")
	}
	for _, c := range cfg.Commands {
		if c.Name == "" || len(c.Argv) == 0 || c.Argv[0] == "" {
			return nil, errors.New("tester: every command needs a name and argv")
		}
		if c.Format != config.FormatText && c.Format != config.FormatGoTestJSON {
			return nil, fmt.Errorf("tester: command %s: format must be %q or %q", c.Name, config.FormatText, config.FormatGoTestJSON)
		}
		for _, a := range c.Argv {
			// A filter is chosen by a model and could otherwise become an option.
			if strings.HasPrefix(a, "{filter}") {
				return nil, fmt.Errorf("tester: command %s: write {filter} behind its option, such as -run={filter}", c.Name)
			}
		}
	}
	system, err := systemArgs()
	if err != nil {
		return nil, err
	}
	for _, m := range cfg.Mounts {
		args, err := mountArgs(m)
		if err != nil {
			return nil, err
		}
		system = append(system, args...)
	}
	return &Runner{cfg: cfg, system: system}, nil
}

// systemArgs exposes the read-only operating system and nothing personal.
func systemArgs() ([]string, error) {
	args := []string{
		"--unshare-all",                      // no network, no host processes, no host IPC
		"--unshare-user", "--disable-userns", // no nested namespaces
		"--cap-drop", "ALL",
		"--die-with-parent", "--new-session",
		"--ro-bind", "/usr", "/usr",
	}
	for _, dir := range []string{"/bin", "/sbin", "/lib", "/lib32", "/lib64"} {
		info, err := os.Lstat(dir)
		if errors.Is(err, fs.ErrNotExist) {
			continue
		}
		if err != nil {
			return nil, err
		}
		if info.Mode()&fs.ModeSymlink == 0 {
			args = append(args, "--ro-bind", dir, dir)
			continue
		}
		target, err := os.Readlink(dir)
		if err != nil {
			return nil, err
		}
		args = append(args, "--symlink", target, dir)
	}
	for _, p := range []string{"/etc/alternatives", "/etc/ld.so.cache", "/etc/ssl/certs", "/etc/ssl/openssl.cnf"} {
		args = append(args, "--ro-bind-try", p, p)
	}
	return append(args, "--proc", "/proc", "--dev", "/dev", "--tmpfs", "/tmp", "--dir", sandboxHome), nil
}

// mountArgs refuses mounts that would undo the isolation, above all the user's
// home directory.
func mountArgs(m config.Mount) ([]string, error) {
	if !filepath.IsAbs(m.Source) {
		return nil, fmt.Errorf("tester: mount %q must be an absolute path", m.Source)
	}
	src := filepath.Clean(m.Source)
	real, err := filepath.EvalSymlinks(src)
	if err != nil {
		return nil, fmt.Errorf("tester: mount: %w", err)
	}
	homes := []string{"/root", os.Getenv("HOME")}
	if u, err := user.Current(); err == nil {
		homes = append(homes, u.HomeDir)
	}
	for _, home := range homes {
		if home != "" && (within(home, src) || within(home, real)) {
			return nil, fmt.Errorf("tester: mount %s would expose the home directory", src)
		}
	}
	for _, dir := range []string{"/proc", "/sys", "/dev", "/run", "/var/run", "/etc", sandboxWorkspace} {
		if within(src, dir) || within(real, dir) {
			return nil, fmt.Errorf("tester: mount %s is not allowed", src)
		}
	}
	switch m.Mode {
	case config.MountReadOnly:
		return []string{"--ro-bind", real, src}, nil
	case config.MountOverlay:
		return []string{"--overlay-src", real, "--tmp-overlay", src}, nil
	}
	return nil, fmt.Errorf("tester: mount %s: mode must be %q or %q", src, config.MountReadOnly, config.MountOverlay)
}

// within reports whether path equals dir or lies below it.
func within(path, dir string) bool {
	rel, err := filepath.Rel(dir, path)
	return err == nil && filepath.IsLocal(rel)
}

// Preflight proves that the sandbox works on this host.
func (r *Runner) Preflight(ctx context.Context) error {
	dir, err := os.MkdirTemp("", "synklor-preflight-")
	if err != nil {
		return err
	}
	step := r.exec(ctx, dir, []string{"/usr/bin/true"})
	if err := errors.Join(step.err, os.Remove(dir)); err != nil {
		return fmt.Errorf("tester: bubblewrap cannot isolate commands on this host, so no test can run: %w: %s", err, bytes.TrimSpace(step.stderr))
	}
	return nil
}

type execution struct {
	stdout, stderr []byte
	overflow       bool
	err            error
	elapsed        time.Duration
}

// exec runs argv in a fresh sandbox. The worktree is an overlay, so nothing the
// command writes reaches the host, and .git is read-only even inside. The
// repository's git directory is not mounted: its config can hold credentials.
func (r *Runner) exec(ctx context.Context, worktree string, argv []string) (x execution) {
	env, err := agent.BuildEnv(agent.EnvSpec{Path: r.cfg.Path, Home: sandboxHome, Set: r.cfg.Env})
	if err != nil {
		return execution{err: err}
	}
	args := append(slices.Clone(r.system), "--overlay-src", worktree, "--tmp-overlay", sandboxWorkspace)
	gitPath := filepath.Join(worktree, ".git")
	if _, err := os.Lstat(gitPath); err == nil {
		args = append(args, "--ro-bind", gitPath, sandboxWorkspace+"/.git")
	} else if !errors.Is(err, fs.ErrNotExist) {
		return execution{err: err}
	}
	// The host's own files could name internal machines and accounts.
	files := []struct{ path, content string }{
		{"/etc/hosts", "127.0.0.1 localhost\n::1 localhost\n"},
		{"/etc/passwd", fmt.Sprintf("tester:x:%d:%d::%s:/bin/sh\n", os.Getuid(), os.Getgid(), sandboxHome)},
	}
	var extra []*os.File
	defer func() {
		for _, f := range extra {
			x.err = errors.Join(x.err, f.Close())
		}
	}()
	for _, f := range files {
		pr, pw, err := os.Pipe()
		if err != nil {
			return execution{err: err}
		}
		extra = append(extra, pr)
		_, err = pw.WriteString(f.content) // fits the pipe buffer
		if err := errors.Join(err, pw.Close()); err != nil {
			return execution{err: err}
		}
		args = append(args, "--ro-bind-data", fmt.Sprint(2+len(extra)), f.path)
	}
	args = append(append(args, "--chdir", sandboxWorkspace, "--"), argv...)

	cmd := agent.Command(ctx, env, "/", r.cfg.Bwrap, args...)
	cmd.ExtraFiles = extra
	stdout, stderr := &limited{max: r.cfg.MaxLogBytes}, &limited{max: r.cfg.MaxLogBytes}
	cmd.Stdout, cmd.Stderr = stdout, stderr
	start := time.Now()
	err = agent.RunCommand(cmd)
	return execution{stdout: stdout.buf.Bytes(), stderr: stderr.buf.Bytes(), overflow: stdout.overflow || stderr.overflow, err: err, elapsed: time.Since(start)}
}

// limited keeps the first max bytes. The buffer is not embedded: its ReadFrom
// would let io.Copy bypass the limit.
type limited struct {
	buf      bytes.Buffer
	max      int
	overflow bool
}

func (l *limited) Write(p []byte) (int, error) {
	if room := l.max - l.buf.Len(); len(p) > room {
		l.overflow = true
		l.buf.Write(p[:room])
		return len(p), nil
	}
	return l.buf.Write(p)
}

// Run executes the commands in order and stops at the first failure. The full
// output goes to logPath, a digest of it into the report. A failing test is a
// report, not an error; an error means that no verdict exists.
func (r *Runner) Run(ctx context.Context, worktree string, spec agent.TestSpec, logPath string) (*Report, error) {
	if err := spec.Validate(); err != nil {
		return nil, err
	}
	if !filepath.IsAbs(worktree) {
		return nil, errors.New("tester: worktree must be an absolute path")
	}
	runCtx, cancel := context.WithTimeout(ctx, time.Duration(r.cfg.TimeoutSeconds)*time.Second)
	defer cancel()

	rep := &Report{Passed: true, LogPath: logPath}
	var log bytes.Buffer
	for _, c := range r.cfg.Commands {
		argv := expand(c.Argv, spec)
		x := r.exec(runCtx, worktree, argv)
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		var exit *exec.ExitError
		timedOut := runCtx.Err() != nil
		if x.err != nil && !timedOut && !errors.As(x.err, &exit) {
			return nil, fmt.Errorf("tester: %s: %w", c.Name, x.err)
		}
		if bytes.HasPrefix(x.stderr, []byte("bwrap: ")) {
			return nil, fmt.Errorf("tester: %s: the sandbox failed: %s", c.Name, firstLine(x.stderr))
		}
		step := Step{Name: c.Name, DurationMS: x.elapsed.Milliseconds(), TimedOut: timedOut}
		if exit != nil {
			step.ExitCode = exit.ExitCode()
		}
		switch {
		case timedOut:
			step.Problem = fmt.Sprintf("killed after the time limit of %d s", r.cfg.TimeoutSeconds)
		case x.overflow:
			step.Problem = fmt.Sprintf("output exceeds %d bytes", r.cfg.MaxLogBytes)
		case x.err != nil:
			step.Problem = fmt.Sprintf("exit code %d", step.ExitCode)
		case c.FailOnOutput && len(bytes.TrimSpace(x.stdout)) > 0:
			step.Problem = "unexpected output"
		}
		fmt.Fprintf(&log, "$ %s\n%s", strings.Join(argv, " "), x.stdout)
		if len(x.stderr) > 0 {
			fmt.Fprintf(&log, "\n[stderr]\n%s", x.stderr)
		}
		fmt.Fprintf(&log, "\n[%s: exit %d, %d ms] %s\n\n", step.Name, step.ExitCode, step.DurationMS, step.Problem)
		rep.add(c, &step, x, spec)
		if step.Problem != "" {
			break
		}
	}
	rep.finish(spec)
	if err := os.MkdirAll(filepath.Dir(logPath), 0o755); err != nil {
		return nil, err
	}
	return rep, memory.WriteFileAtomic(logPath, log.Bytes(), 0o644)
}

func expand(argv []string, spec agent.TestSpec) []string {
	var out []string
	for _, a := range argv {
		if strings.Contains(a, "{filter}") && spec.TestFilter == "" {
			continue
		}
		out = append(out, strings.NewReplacer("{package}", spec.TargetPackage, "{filter}", spec.TestFilter).Replace(a))
	}
	return out
}

func firstLine(b []byte) string {
	line, _, _ := strings.Cut(strings.TrimSpace(string(b)), "\n")
	return line
}
