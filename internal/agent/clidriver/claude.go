package clidriver

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"runtime"
	"slices"
	"strconv"

	"github.com/slighter12/synklor/internal/agent"
	"github.com/slighter12/synklor/internal/tools"
)

// Ways the Claude Code CLI may authenticate.
const (
	ClaudeAPIKey       = "api_key"      // --bare; ANTHROPIC_API_KEY must be in InheritEnv
	ClaudeSubscription = "subscription" // --safe-mode; uses the CLI's own login in ConfigDir
)

// ClaudeConfig configures the Claude Code backend.
type ClaudeConfig struct {
	Common
	Auth      string
	ConfigDir string // CLAUDE_CONFIG_DIR of an existing login; required for ClaudeSubscription
}

// ClaudeCLIDriver runs `claude -p` for read-only roles. It has no tool bridge:
// the agent reads files with Claude's own confined Read tool and answers with
// structured output, so it can neither ask a human nor request a test.
type ClaudeCLIDriver struct {
	cfg     ClaudeConfig
	session SessionFunc
}

// NewClaude validates cfg.
func NewClaude(cfg ClaudeConfig, session SessionFunc) (*ClaudeCLIDriver, error) {
	if err := cfg.validate(); err != nil {
		return nil, err
	}
	hasKey := slices.Contains(cfg.InheritEnv, "ANTHROPIC_API_KEY")
	switch cfg.Auth {
	case ClaudeAPIKey:
		if !hasKey {
			return nil, fmt.Errorf("cli backend %q: --bare never reads a login; add ANTHROPIC_API_KEY to inherit_env", cfg.Name)
		}
	case ClaudeSubscription:
		if hasKey {
			return nil, fmt.Errorf("cli backend %q: ANTHROPIC_API_KEY would override the subscription login; remove it from inherit_env", cfg.Name)
		}
		if !filepath.IsAbs(cfg.ConfigDir) {
			return nil, fmt.Errorf("cli backend %q: config_dir must be an absolute path", cfg.Name)
		}
	default:
		return nil, fmt.Errorf("cli backend %q: auth must be %q or %q", cfg.Name, ClaudeAPIKey, ClaudeSubscription)
	}
	if session == nil {
		return nil, errors.New("claude: session function is required")
	}
	return &ClaudeCLIDriver{cfg: cfg, session: session}, nil
}

// Name implements agent.Runner.
func (c *ClaudeCLIDriver) Name() string { return c.cfg.Name }

var (
	claudeVersion    = regexp.MustCompile(`^(\d+)\.(\d+)\.(\d+)`)
	minClaudeVersion = []int{2, 1, 257} // first with permissions.blockReadsOutsideWorkingDirectories
)

// Preflight checks what the fail-closed settings depend on. An older CLI ignores
// blockReadsOutsideWorkingDirectories without a word.
func (c *ClaudeCLIDriver) Preflight(ctx context.Context) (err error) {
	home, err := os.MkdirTemp("", "synklor-claude-")
	if err != nil {
		return err
	}
	defer func() { err = errors.Join(err, os.RemoveAll(home)) }()
	common := c.cfg.Common
	common.InheritEnv = nil
	r, err := runCLI(ctx, common, home, home, nil, []string{"--version"}, "")
	if err := errors.Join(err, r.err); err != nil {
		return fmt.Errorf("%s: claude --version: %w", c.cfg.Name, err)
	}
	m := claudeVersion.FindSubmatch(r.stdout)
	if m == nil {
		return fmt.Errorf("%s: cannot read the version from %q", c.cfg.Name, r.stdout)
	}
	var have []int
	for _, part := range m[1:] {
		n, err := strconv.Atoi(string(part))
		if err != nil {
			return err
		}
		have = append(have, n)
	}
	if slices.Compare(have, minClaudeVersion) < 0 {
		return fmt.Errorf("%s: claude %v is too old; %v or later is required", c.cfg.Name, have, minClaudeVersion)
	}
	if runtime.GOOS == "linux" {
		for _, dep := range []string{"bwrap", "socat"} {
			if !onPath(c.cfg.Path, dep) {
				return fmt.Errorf("%s: Claude's sandbox needs %s, which is not on the backend's path; the CLI would refuse to start", c.cfg.Name, dep)
			}
		}
	}
	return nil
}

func onPath(path, bin string) bool {
	return slices.ContainsFunc(filepath.SplitList(path), func(dir string) bool {
		info, err := os.Stat(filepath.Join(dir, bin))
		return err == nil && info.Mode().IsRegular() && info.Mode()&0o111 != 0
	})
}

// settings returns the fail-closed session settings. With an invalid sandbox
// block the CLI refuses to start (verified), so a typo cannot disable it.
func (c *ClaudeCLIDriver) settings(allowRepoCtx bool) (string, error) {
	deny := []string{"Read(./.git)", "Read(./.git/**)"}
	if !allowRepoCtx {
		for _, name := range repoContextFiles {
			deny = append(deny, "Read(./**/"+name+")")
		}
		for _, dir := range repoContextDirs {
			deny = append(deny, "Read(./**/"+dir+"/**)")
		}
	}
	b, err := json.Marshal(map[string]any{
		"sandbox": map[string]any{"enabled": true, "failIfUnavailable": true, "allowUnsandboxedCommands": false},
		"permissions": map[string]any{
			"blockReadsOutsideWorkingDirectories": true,
			"disableBypassPermissionsMode":        "disable",
			"deny":                                deny,
		},
	})
	return string(b), err
}

// args returns the clean-room command line, verified against claude 2.1.358.
func (c *ClaudeCLIDriver) args(promptFile, settings, schema string) []string {
	clean := "--bare"
	if c.cfg.Auth == ClaudeSubscription {
		clean = "--safe-mode"
	}
	return []string{
		"-p", clean,
		"--output-format", "json",
		"--json-schema", schema,
		"--settings", settings,
		"--setting-sources", "", // no user, project or local settings
		"--strict-mcp-config",
		"--tools", "Read",
		"--permission-mode", "dontAsk",
		"--no-session-persistence",
		"--system-prompt-file", promptFile,
		"--model", c.cfg.Model,
	}
}

// ExecuteTurn implements agent.Runner.
func (c *ClaudeCLIDriver) ExecuteTurn(ctx context.Context, req agent.TurnRequest) (*agent.TurnResult, agent.ErrorKind, error) {
	if err := readOnlyRole(c.cfg.Name, req.Role); err != nil {
		return nil, agent.ErrFatal, err
	}
	s, err := c.session(req)
	if err != nil {
		return nil, agent.ErrFatal, err
	}
	dir, err := stateDir(s, c.cfg.Name)
	if err != nil {
		return nil, agent.ErrFatal, err
	}
	schema, err := tools.SubmissionSchema(s.ResultSchema)
	if err != nil {
		return nil, agent.ErrFatal, err
	}
	schemaJSON, err := json.Marshal(schema)
	if err != nil {
		return nil, agent.ErrFatal, err
	}
	settings, err := c.settings(s.AllowRepoCtx)
	if err != nil {
		return nil, agent.ErrFatal, err
	}
	prompt := filepath.Join(dir, "system-prompt.md")
	if err := os.WriteFile(prompt, []byte(req.SystemPrompt+noBridgeNote), 0o600); err != nil {
		return nil, agent.ErrFatal, err
	}

	home := filepath.Join(dir, "home")
	configDir := filepath.Join(home, ".claude")
	if c.cfg.Auth == ClaudeSubscription {
		configDir = c.cfg.ConfigDir
	}
	run, err := runCLI(ctx, c.cfg.Common, s.WorktreePath, home, map[string]string{
		"CLAUDE_CONFIG_DIR":                        configDir,
		"DISABLE_AUTOUPDATER":                      "1",
		"CLAUDE_CODE_DISABLE_NONESSENTIAL_TRAFFIC": "1",
		"CLAUDE_CODE_DISABLE_AUTO_MEMORY":          "1",
	}, c.args(prompt, settings, string(schemaJSON)), req.UserMessage)
	if err != nil {
		return nil, agent.ErrFatal, err
	}

	payload, tokens, kind, err := parseClaude(run.stdout)
	if err != nil {
		return nil, kind, fmt.Errorf("%s: %w", c.cfg.Name, err)
	}
	if payload == nil {
		kind, err := failure(ctx, c.cfg.Name, "", run)
		return nil, kind, err
	}
	return submitPayload(s, c.cfg.Name, payload, tokens)
}

const noBridgeNote = "\n\nIn this session you can only read files of the working directory. " +
	"You cannot request tests or ask a human; put open questions into your result. " +
	"Your final answer is the structured result itself."

// parseClaude reads the single result object. A failed run still says
// "subtype":"success" (verified), so only is_error is trusted. A nil payload means
// that the CLI printed no result at all.
func parseClaude(stdout []byte) (payload []byte, tokens int, kind agent.ErrorKind, err error) {
	var r struct {
		Type       string          `json:"type"`
		IsError    bool            `json:"is_error"`
		Status     int             `json:"api_error_status"`
		APIError   string          `json:"api_error"`
		Result     string          `json:"result"`
		Structured json.RawMessage `json:"structured_output"`
		Usage      struct {
			Input      int `json:"input_tokens"`
			CacheRead  int `json:"cache_read_input_tokens"`
			CacheWrite int `json:"cache_creation_input_tokens"`
			Output     int `json:"output_tokens"`
		} `json:"usage"`
	}
	if len(stdout) == 0 {
		return nil, 0, agent.ErrNone, nil
	}
	if err := json.Unmarshal(stdout, &r); err != nil || r.Type != "result" {
		// Startup refusals are plain text on stdout or stderr.
		return nil, 0, agent.ErrFatal, fmt.Errorf("unexpected output: %s", tail(string(stdout), 500))
	}
	tokens = r.Usage.Input + r.Usage.CacheRead + r.Usage.CacheWrite + r.Usage.Output
	if r.IsError {
		kind := agent.ClassifyText(r.Result)
		if r.Status != 0 {
			kind = agent.ClassifyHTTP(r.Status, r.Result)
		} else if r.APIError == "no_credential" {
			kind = agent.ErrAuthExpired
		}
		return nil, tokens, kind, errors.New(tail(r.Result, 1000))
	}
	if len(r.Structured) == 0 || string(r.Structured) == "null" {
		return nil, tokens, agent.ErrSchemaInvalid, errors.New("the result has no structured_output")
	}
	return r.Structured, tokens, agent.ErrNone, nil
}
