// Package clidriver implements clean-room external CLI drivers for Pi, Claude Code,
// and Codex.
//
// The CLIs run outside the tester's sandbox because they need the network and
// their own official credentials. They get an allowlisted environment and an
// isolated HOME, and Synklor never reads or copies those credentials.
package clidriver

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"

	"github.com/slighter12/synklor/internal/agent"
	"github.com/slighter12/synklor/internal/tools"
)

// Common holds what every CLI backend needs. Every field except InheritEnv is
// required.
type Common struct {
	Name       string
	Bin        string   // absolute path of the CLI
	Model      string   // passed to the CLI unchanged
	Path       string   // PATH for the CLI and its interpreter
	InheritEnv []string // variables to forward, such as an API key; each must be set
}

func (c Common) validate() error {
	for name, v := range map[string]string{"name": c.Name, "bin": c.Bin, "model": c.Model, "path": c.Path} {
		if v == "" {
			return fmt.Errorf("cli backend %q: %s is required", c.Name, name)
		}
	}
	if !filepath.IsAbs(c.Bin) {
		return fmt.Errorf("cli backend %q: bin must be an absolute path", c.Name)
	}
	return nil
}

// SessionFunc supplies the tool session for a turn.
type SessionFunc func(agent.TurnRequest) (tools.Session, error)

// stateDir returns the private directory of one agent of the run.
func stateDir(s tools.Session, backend string) (string, error) {
	dir, err := filepath.Abs(filepath.Join(s.RunDir, "cli", s.Label, backend))
	if err != nil {
		return "", err
	}
	return dir, os.MkdirAll(filepath.Join(dir, "home"), 0o700)
}

type cliResult struct {
	stdout []byte
	stderr string
	err    error // start failure or non-zero exit
}

func runCLI(ctx context.Context, c Common, dir, home string, set map[string]string, args []string, stdin string) (cliResult, error) {
	env, err := agent.BuildEnv(agent.EnvSpec{Path: c.Path, Home: home, Inherit: c.InheritEnv, Set: set})
	if err != nil {
		return cliResult{}, err
	}
	cmd := agent.Command(ctx, env, dir, c.Bin, args...)
	cmd.Stdin = strings.NewReader(stdin)
	stdout, stderr := &capped{max: 64 << 20}, &capped{max: 64 << 10}
	cmd.Stdout, cmd.Stderr = stdout, stderr
	err = agent.RunCommand(cmd)
	if stdout.overflow {
		return cliResult{}, fmt.Errorf("%s: output exceeds %d bytes", c.Name, stdout.max)
	}
	return cliResult{stdout: stdout.buf.Bytes(), stderr: strings.TrimSpace(stderr.buf.String()), err: err}, nil
}

// capped keeps the first max bytes and remembers whether more arrived.
type capped struct {
	buf      bytes.Buffer
	max      int
	overflow bool
}

func (c *capped) Write(p []byte) (int, error) {
	if room := c.max - c.buf.Len(); len(p) > room {
		c.overflow = true
		c.buf.Write(p[:room])
		return len(p), nil
	}
	return c.buf.Write(p)
}

var _ io.Writer = (*capped)(nil)

// failure classifies a turn that produced no outcome.
func failure(ctx context.Context, name, reported string, r cliResult) (agent.ErrorKind, error) {
	if ctx.Err() != nil {
		return agent.ErrTransient, fmt.Errorf("%s: %w", name, ctx.Err())
	}
	msg := reported
	if msg == "" {
		msg = r.stderr
	}
	if reported == "" && r.err == nil {
		return agent.ErrSchemaInvalid, fmt.Errorf("%s: the agent stopped without a result", name)
	}
	return agent.ClassifyText(msg), errors.Join(fmt.Errorf("%s: %s", name, tail(msg, 1000)), r.err)
}

func tail(s string, n int) string {
	if len(s) > n {
		return "..." + strings.ToValidUTF8(s[len(s)-n:], "")
	}
	return s
}

// submitPayload pushes the final answer of a CLI that has no tool bridge through
// the same audited and validated submit_result tool every other agent uses.
func submitPayload(s tools.Session, backend string, payload []byte, tokens int) (res *agent.TurnResult, kind agent.ErrorKind, err error) {
	s.AllowedTools = []string{tools.SubmitResult}
	box, err := tools.Open(s)
	if err != nil {
		return nil, agent.ErrFatal, err
	}
	defer func() {
		if closeErr := box.Close(); closeErr != nil {
			res, kind, err = nil, agent.ErrFatal, errors.Join(err, closeErr)
		}
	}()
	reply, err := box.Call(tools.SubmitResult, payload)
	if err != nil {
		return nil, agent.ErrFatal, err
	}
	if reply.IsError {
		return nil, agent.ErrSchemaInvalid, errors.New(reply.Text)
	}
	res, err = box.Outcome().TurnResult(s, backend, tokens)
	if err != nil {
		return nil, agent.ErrFatal, err
	}
	return res, agent.ErrNone, nil
}

// readOnlyRole rejects the worker: Claude Code and Codex would write files with
// their own tools, bypassing os.Root, ProtectedPaths and the audit log.
func readOnlyRole(name, role string) error {
	if role == agent.RoleWorker {
		return fmt.Errorf("%s: this backend cannot act as worker; use a native or pi backend", name)
	}
	return nil
}

// Instruction files the CLIs' own read tools must not open while the target
// project's rules are hidden; the same set as in package tools.
var (
	repoContextFiles = []string{"CLAUDE.md", "CLAUDE.local.md", "AGENTS.md", "AGENTS.override.md", "GEMINI.md", ".cursorrules", ".windsurfrules", "copilot-instructions.md"}
	repoContextDirs  = []string{".claude", ".codex", ".cursor", ".pi", ".agents"}
)
