package clidriver

import (
	"bufio"
	"bytes"
	"context"
	_ "embed"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"github.com/slighter12/synklor/internal/agent"
	"github.com/slighter12/synklor/internal/memory"
	"github.com/slighter12/synklor/internal/tools"
)

//go:embed bridge.ts
var bridgeSource []byte

// PiConfig configures the Pi backend.
type PiConfig struct {
	Common
	BridgeBin string // the synklor executable that serves `synklor tool`
	AuthExt   string // optional extension providing authentication (SYNKLOR_PI_AUTH_EXT)
	AgentDir  string // optional Pi config directory holding an existing login; isolated when empty
}

// PiCLIDriver runs one Pi process per turn. Its only tools are Synklor's.
type PiCLIDriver struct {
	cfg     PiConfig
	session SessionFunc
}

// NewPi validates cfg.
func NewPi(cfg PiConfig, session SessionFunc) (*PiCLIDriver, error) {
	if err := cfg.validate(); err != nil {
		return nil, err
	}
	if !filepath.IsAbs(cfg.BridgeBin) {
		return nil, fmt.Errorf("cli backend %q: bridge executable must be an absolute path", cfg.Name)
	}
	for name, p := range map[string]string{"auth_ext": cfg.AuthExt, "agent_dir": cfg.AgentDir} {
		if p == "" {
			continue
		}
		if !filepath.IsAbs(p) {
			return nil, fmt.Errorf("cli backend %q: %s must be an absolute path", cfg.Name, name)
		}
		if _, err := os.Stat(p); err != nil {
			return nil, fmt.Errorf("cli backend %q: %s: %w", cfg.Name, name, err)
		}
	}
	if session == nil {
		return nil, errors.New("pi: session function is required")
	}
	return &PiCLIDriver{cfg: cfg, session: session}, nil
}

// Name implements agent.Runner.
func (p *PiCLIDriver) Name() string { return p.cfg.Name }

// args returns the clean-room command line, verified against pi 1.12.0.
//
// -ne -ns -np -nc alone are not enough: they keep the bash, edit and write tools,
// still read SYSTEM.md and APPEND_SYSTEM.md from the agent directory, and follow a
// saved project trust decision.
func (p *PiCLIDriver) args(systemPrompt, bridge, agentDir string, allowed []string) []string {
	args := []string{
		"-p", "--mode", "json",
		"-ne", "-ns", "-np", "-nc", "--no-themes", "--no-mcp",
		"-na",                            // ignore .pi/ of the project even if it was trusted before
		"-nbt",                           // no built-in read, bash, edit or write
		"-t", strings.Join(allowed, ","), // allowlist of bridge tools
		"--no-session", "--offline",
		"--agent-dir", agentDir,
		"--system-prompt", systemPrompt, // a file path; replaces SYSTEM.md
		"--append-system-prompt", "", // replaces APPEND_SYSTEM.md
		"--model", p.cfg.Model,
		"-e", bridge,
	}
	if p.cfg.AuthExt != "" {
		args = append(args, "-e", p.cfg.AuthExt)
	}
	return args
}

// ExecuteTurn implements agent.Runner.
func (p *PiCLIDriver) ExecuteTurn(ctx context.Context, req agent.TurnRequest) (*agent.TurnResult, agent.ErrorKind, error) {
	s, err := p.session(req)
	if err != nil {
		return nil, agent.ErrFatal, err
	}
	dir, err := stateDir(s, p.cfg.Name)
	if err != nil {
		return nil, agent.ErrFatal, err
	}
	agentDir := p.cfg.AgentDir
	if agentDir == "" {
		agentDir = filepath.Join(dir, "agent")
		if err := os.MkdirAll(agentDir, 0o700); err != nil {
			return nil, agent.ErrFatal, err
		}
	}
	files, err := p.prepare(dir, s, req.SystemPrompt)
	if err != nil {
		return nil, agent.ErrFatal, err
	}

	home := filepath.Join(dir, "home")
	// Running outside the worktree gives project discovery nothing to find.
	run, err := runCLI(ctx, p.cfg.Common, home, home,
		map[string]string{"SYNKLOR_BRIDGE_CONFIG": files.config, "PI_OFFLINE": "1"},
		p.args(files.prompt, files.bridge, agentDir, s.AllowedTools), req.UserMessage)
	if err != nil {
		return nil, agent.ErrFatal, err
	}
	reported, tokens, err := parsePi(run.stdout)
	if err != nil {
		return nil, agent.ErrFatal, fmt.Errorf("%s: %w", p.cfg.Name, err)
	}
	outcome, err := tools.LoadOutcome(files.session)
	if err != nil {
		return nil, agent.ErrFatal, err
	}
	if !outcome.Done() {
		kind, err := failure(ctx, p.cfg.Name, reported, run)
		return nil, kind, err
	}
	res, err := outcome.TurnResult(s, p.cfg.Name, tokens)
	if err != nil {
		return nil, agent.ErrFatal, err
	}
	return res, agent.ErrNone, nil
}

type piFiles struct{ prompt, bridge, config, session string }

func (p *PiCLIDriver) prepare(dir string, s tools.Session, systemPrompt string) (piFiles, error) {
	f := piFiles{
		prompt: filepath.Join(dir, "system-prompt.md"), bridge: filepath.Join(dir, "bridge.ts"),
		config: filepath.Join(dir, "bridge.json"), session: filepath.Join(dir, "session.json"),
	}
	// The bridge process has its own working directory.
	var err error
	if s.RunDir, err = filepath.Abs(s.RunDir); err != nil {
		return f, err
	}
	if s.WorktreePath, err = filepath.Abs(s.WorktreePath); err != nil {
		return f, err
	}
	box, err := tools.Open(s)
	if err != nil {
		return f, err
	}
	config, err := json.Marshal(map[string]any{"bin": p.cfg.BridgeBin, "session": f.session, "tools": box.Definitions()})
	if err := errors.Join(err, box.Close()); err != nil {
		return f, err
	}
	return f, errors.Join(
		tools.SaveSession(f.session, s),
		memory.WriteFileAtomic(f.prompt, []byte(systemPrompt), 0o600),
		memory.WriteFileAtomic(f.bridge, bridgeSource, 0o600),
		memory.WriteFileAtomic(f.config, config, 0o600),
	)
}

// parsePi reads Pi's JSONL events. In JSON mode Pi exits 0 even when the model
// request failed, so the error has to come from the last assistant message.
func parsePi(stdout []byte) (reported string, tokens int, err error) {
	r := bufio.NewReader(bytes.NewReader(stdout))
	for {
		line, readErr := r.ReadBytes('\n')
		if len(bytes.TrimSpace(line)) > 0 {
			var ev struct {
				Type    string `json:"type"`
				Message struct {
					Role         string `json:"role"`
					StopReason   string `json:"stopReason"`
					ErrorMessage string `json:"errorMessage"`
					Usage        struct {
						Total int `json:"totalTokens"`
					} `json:"usage"`
				} `json:"message"`
			}
			if err := json.Unmarshal(line, &ev); err != nil {
				return "", 0, fmt.Errorf("unexpected output %q: %w", tail(string(line), 200), err)
			}
			if ev.Type == "message_end" && ev.Message.Role == "assistant" {
				tokens += ev.Message.Usage.Total
				reported = ""
				if ev.Message.StopReason == "error" || ev.Message.StopReason == "aborted" {
					reported = ev.Message.StopReason + ": " + ev.Message.ErrorMessage
				}
			}
		}
		if readErr != nil {
			return reported, tokens, nil // reading from memory only ends with EOF
		}
	}
}
