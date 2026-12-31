package clidriver

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"github.com/slighter12/synklor/internal/agent"
	"github.com/slighter12/synklor/internal/tools"
)

// CodexConfig configures the Codex backend.
type CodexConfig struct {
	Common
	CodexHome    string   // CODEX_HOME of an existing login; isolated when empty (then forward CODEX_API_KEY)
	ReadPaths    []string // extra readable directories; include Codex's own install directory if it is not under /usr
	NetworkAllow []string // domains the agent's commands may reach; none by default
	ExtraConfig  []string // additional -c key=value overrides, such as a model provider
}

// CodexCLIDriver runs `codex exec` for read-only roles. Like the Claude driver it
// has no tool bridge.
type CodexCLIDriver struct {
	cfg     CodexConfig
	session SessionFunc
}

// reservedCodexKeys are decided by the driver. Mixing sandbox_mode with permission
// profiles is unsupported, and enabling the network without features.network_proxy
// leaves the domain allowlist without any effect (verified: full access).
var reservedCodexKeys = []string{
	"sandbox_mode", "sandbox_workspace_write", "default_permissions", "permissions", "approval_policy",
	"features", "hooks", "mcp_servers", "project_doc_max_bytes", "web_search", "tools", "apps", "plugins", "skills", "profile",
}

// NewCodex validates cfg.
func NewCodex(cfg CodexConfig, session SessionFunc) (*CodexCLIDriver, error) {
	if err := cfg.validate(); err != nil {
		return nil, err
	}
	for _, kv := range cfg.ExtraConfig {
		key, _, ok := strings.Cut(kv, "=")
		root, _, _ := strings.Cut(strings.Trim(strings.TrimSpace(key), `"'`), ".")
		if !ok || slices.Contains(reservedCodexKeys, strings.Trim(root, `"' `)) {
			return nil, fmt.Errorf("cli backend %q: extra_config %q is not allowed", cfg.Name, kv)
		}
	}
	for _, p := range append(slices.Clone(cfg.ReadPaths), cfg.CodexHome) {
		if p != "" && !filepath.IsAbs(p) {
			return nil, fmt.Errorf("cli backend %q: %q must be an absolute path", cfg.Name, p)
		}
	}
	for _, d := range cfg.NetworkAllow {
		if d == "" || strings.ContainsAny(d, "\"\\\n") {
			return nil, fmt.Errorf("cli backend %q: invalid domain %q", cfg.Name, d)
		}
	}
	if session == nil {
		return nil, errors.New("codex: session function is required")
	}
	return &CodexCLIDriver{cfg: cfg, session: session}, nil
}

// Name implements agent.Runner.
func (c *CodexCLIDriver) Name() string { return c.cfg.Name }

// permissionConfig returns the profile as -c overrides: read-only workspace, no
// home directory, no network unless domains are allowed.
func (c *CodexCLIDriver) permissionConfig(allowRepoCtx bool) []string {
	workspace := []string{`"."="read"`}
	if !allowRepoCtx {
		for _, name := range repoContextFiles {
			workspace = append(workspace, fmt.Sprintf(`"**/%s"="deny"`, name))
		}
		for _, dir := range repoContextDirs {
			workspace = append(workspace, fmt.Sprintf(`"**/%s/**"="deny"`, dir))
		}
	}
	fs := []string{`":minimal"="read"`, `"glob_scan_max_depth"=8`}
	for _, p := range c.cfg.ReadPaths {
		fs = append(fs, fmt.Sprintf("%q=%q", p, "read"))
	}
	fs = append(fs, `":workspace_roots"={`+strings.Join(workspace, ",")+`}`)
	out := []string{
		`default_permissions="synklor"`,
		`permissions.synklor.filesystem={` + strings.Join(fs, ",") + `}`,
	}
	if len(c.cfg.NetworkAllow) > 0 {
		var domains []string
		for _, d := range c.cfg.NetworkAllow {
			domains = append(domains, fmt.Sprintf(`"%s"="allow"`, d))
		}
		out = append(out,
			"features.network_proxy=true",
			`permissions.synklor.network={enabled=true,domains={`+strings.Join(domains, ",")+`}}`)
	}
	return out
}

// args returns the clean-room command line, verified against codex 0.180.0.
//
// --ignore-user-config alone still loads AGENTS.md of the project; only
// project_doc_max_bytes=0 stops that.
func (c *CodexCLIDriver) args(worktree, schemaFile string, allowRepoCtx bool) []string {
	args := []string{
		"exec", "--json", "--ignore-user-config", "--ignore-rules", "--ephemeral",
		"--skip-git-repo-check", "--strict-config", "--color", "never",
		"--web-search", "disabled",
		"--output-schema", schemaFile,
		"-m", c.cfg.Model, "-C", worktree,
	}
	for _, f := range []string{"hooks", "apps", "plugins", "multi_agent", "browser_use", "computer_use"} {
		args = append(args, "--disable", f)
	}
	overrides := append([]string{`approval_policy="never"`}, c.permissionConfig(allowRepoCtx)...)
	if !allowRepoCtx {
		overrides = append(overrides, "project_doc_max_bytes=0")
	}
	for _, kv := range append(overrides, c.cfg.ExtraConfig...) {
		args = append(args, "-c", kv)
	}
	return append(args, "-") // prompt from stdin
}

// ExecuteTurn implements agent.Runner.
func (c *CodexCLIDriver) ExecuteTurn(ctx context.Context, req agent.TurnRequest) (*agent.TurnResult, agent.ErrorKind, error) {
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
	schemaJSON, err := json.Marshal(strictSchema(schema))
	if err != nil {
		return nil, agent.ErrFatal, err
	}
	schemaFile := filepath.Join(dir, "schema.json")
	if err := os.WriteFile(schemaFile, schemaJSON, 0o600); err != nil {
		return nil, agent.ErrFatal, err
	}
	codexHome := c.cfg.CodexHome
	if codexHome == "" {
		codexHome = filepath.Join(dir, "codex-home")
		if err := os.MkdirAll(codexHome, 0o700); err != nil {
			return nil, agent.ErrFatal, err
		}
	}
	worktree, err := filepath.Abs(s.WorktreePath)
	if err != nil {
		return nil, agent.ErrFatal, err
	}
	run, err := runCLI(ctx, c.cfg.Common, worktree, filepath.Join(dir, "home"),
		map[string]string{"CODEX_HOME": codexHome}, c.args(worktree, schemaFile, s.AllowRepoCtx),
		req.SystemPrompt+noBridgeNote+"\n\n---\n\n"+req.UserMessage)
	if err != nil {
		return nil, agent.ErrFatal, err
	}
	message, reported, tokens, err := parseCodex(run.stdout)
	if err != nil {
		return nil, agent.ErrFatal, fmt.Errorf("%s: %w", c.cfg.Name, err)
	}
	if reported != "" || message == "" {
		kind, err := failure(ctx, c.cfg.Name, reported, run)
		return nil, kind, err
	}
	return submitPayload(s, c.cfg.Name, []byte(message), tokens)
}

// strictSchema adapts a schema to OpenAI's strict mode, which wants closed objects
// and every property required. Dropped length and range limits are still enforced
// by submit_result.
func strictSchema(s map[string]any) map[string]any {
	out := map[string]any{}
	for _, key := range []string{"type", "description", "enum"} {
		if v, ok := s[key]; ok {
			out[key] = v
		}
	}
	if items, ok := s["items"].(map[string]any); ok {
		out["items"] = strictSchema(items)
	}
	if s["type"] == "object" {
		props := map[string]any{}
		required := []string{}
		declared, _ := s["properties"].(map[string]any)
		for name, p := range declared {
			if sub, ok := p.(map[string]any); ok {
				props[name] = strictSchema(sub)
				required = append(required, name)
			}
		}
		slices.Sort(required)
		out["properties"], out["required"], out["additionalProperties"] = props, required, false
	}
	return out
}

// parseCodex reads the JSONL events and returns the last agent message, or the
// error of a failed turn.
func parseCodex(stdout []byte) (message, reported string, tokens int, err error) {
	sc := bufio.NewScanner(bytes.NewReader(stdout))
	sc.Buffer(nil, len(stdout)+1)
	for sc.Scan() {
		if len(bytes.TrimSpace(sc.Bytes())) == 0 {
			continue
		}
		var ev struct {
			Type string `json:"type"`
			Item struct {
				Type string `json:"type"`
				Text string `json:"text"`
			} `json:"item"`
			Error struct {
				Message string `json:"message"`
			} `json:"error"`
			Usage struct {
				Input  int `json:"input_tokens"` // includes cached tokens
				Output int `json:"output_tokens"`
			} `json:"usage"`
		}
		if err := json.Unmarshal(sc.Bytes(), &ev); err != nil {
			return "", "", 0, fmt.Errorf("unexpected output %q: %w", tail(sc.Text(), 200), err)
		}
		switch ev.Type {
		case "item.completed":
			// Items of type "error" are warnings; turn.failed marks real failures.
			if ev.Item.Type == "agent_message" {
				message = ev.Item.Text
			}
		case "turn.completed":
			tokens += ev.Usage.Input + ev.Usage.Output
		case "turn.failed":
			reported = "error: " + ev.Error.Message
		}
	}
	return message, reported, tokens, sc.Err()
}
