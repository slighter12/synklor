package workspace

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"strings"

	"github.com/slighter12/synklor/internal/agent"
)

// git runs git with an allowlisted environment and without any user-level or
// repository-level hook that could execute code.
func git(ctx context.Context, dir string, args ...string) ([]byte, error) {
	if dir == "" {
		return nil, errors.New("git: directory is required")
	}
	env, err := agent.BuildEnv(agent.EnvSpec{
		Path: os.Getenv("PATH"),
		Home: "/nonexistent",
		Set: map[string]string{
			"GIT_CONFIG_GLOBAL":   os.DevNull,
			"GIT_CONFIG_NOSYSTEM": "1",
			"GIT_TERMINAL_PROMPT": "0",
			"GIT_AUTHOR_NAME":     "synklor",
			"GIT_AUTHOR_EMAIL":    "synklor@localhost",
			"GIT_COMMITTER_NAME":  "synklor",
			"GIT_COMMITTER_EMAIL": "synklor@localhost",
			"LC_ALL":              "C",
		},
	})
	if err != nil {
		return nil, err
	}
	full := append([]string{
		"-c", "core.hooksPath=" + os.DevNull,
		"-c", "core.fsmonitor=false",
		"-c", "commit.gpgsign=false",
		"-c", "tag.gpgsign=false",
		"-c", "core.quotePath=false",
	}, args...)
	cmd := agent.Command(ctx, env, dir, "git", full...)
	var stdout, stderr bytes.Buffer
	cmd.Stdout, cmd.Stderr = &stdout, &stderr
	if err := agent.RunCommand(cmd); err != nil {
		return nil, fmt.Errorf("git %s: %w: %s", args[0], err, strings.TrimSpace(stderr.String()))
	}
	return stdout.Bytes(), nil
}

func gitLine(ctx context.Context, dir string, args ...string) (string, error) {
	out, err := git(ctx, dir, args...)
	return strings.TrimSpace(string(out)), err
}

func splitNUL(b []byte) []string {
	s := strings.TrimSuffix(string(b), "\x00")
	if s == "" {
		return nil
	}
	return strings.Split(s, "\x00")
}
