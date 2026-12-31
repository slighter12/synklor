package agent

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"syscall"
	"time"
)

// pipeGrace bounds how long Wait lingers on pipes held open by orphans.
const pipeGrace = time.Second

// Command prepares a child process in its own process group. Cancelling ctx
// SIGKILLs the whole group. env must come from BuildEnv.
func Command(ctx context.Context, env []string, dir, name string, args ...string) *exec.Cmd {
	cmd := exec.CommandContext(ctx, name, args...)
	cmd.Dir = dir
	// A nil Env would make os/exec inherit the full host environment.
	cmd.Env = append([]string{}, env...)
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	cmd.Cancel = func() error { return killGroup(cmd.Process.Pid) }
	cmd.WaitDelay = pipeGrace
	return cmd
}

// RunCommand runs a command built by Command and leaves no group member behind,
// including background children of a leader that exited normally.
func RunCommand(cmd *exec.Cmd) error {
	if err := cmd.Start(); err != nil {
		return err
	}
	err := cmd.Wait()
	if killErr := killGroup(cmd.Process.Pid); killErr != nil && !errors.Is(killErr, os.ErrProcessDone) {
		return errors.Join(err, killErr)
	}
	if errors.Is(err, exec.ErrWaitDelay) {
		// The leader succeeded; only an orphan (now killed) held the pipes.
		return nil
	}
	return err
}

func killGroup(pid int) error {
	err := syscall.Kill(-pid, syscall.SIGKILL)
	if errors.Is(err, syscall.ESRCH) {
		return os.ErrProcessDone
	}
	return err
}
