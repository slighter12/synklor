// Package config defines fallback chain configuration, harness flags, and
// SYNKLOR_* environment settings.
package config

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"slices"

	"github.com/slighter12/synklor/internal/agent"
)

// Environment variables read by Synklor itself.
const (
	EnvConfig    = "SYNKLOR_CONFIG"      // configuration file when --config is not given
	EnvStateDir  = "SYNKLOR_STATE_DIR"   // state directory when --state-dir is not given
	EnvPiAuthExt = "SYNKLOR_PI_AUTH_EXT" // Pi extension that provides a login
)

// Config is the content of the configuration file. There are no implied values:
// a missing required field is an error that names it.
type Config struct {
	Backends         map[string]Backend  `json:"backends"`
	Roles            map[string][]string `json:"roles"` // role -> backend names in fallback order
	Reviewers        []Reviewer          `json:"reviewers"`
	Harness          *HarnessFlags       `json:"harness"`
	Limits           Limits              `json:"limits"`
	Tester           Tester              `json:"tester"`
	ProtectedPaths   []string            `json:"protected_paths,omitempty"` // in addition to workspace.DefaultProtected
	AllowRepoContext bool                `json:"allow_repo_context,omitempty"`
}

// Backend types.
const (
	BackendNative = "native"
	BackendPi     = "pi"
	BackendClaude = "claude"
	BackendCodex  = "codex"
)

// Backend describes one way to run an agent. Which fields apply depends on Type;
// the driver of that type validates them.
type Backend struct {
	Type  string `json:"type"`
	Model string `json:"model"`

	// native
	API        string `json:"api,omitempty"`
	BaseURL    string `json:"base_url,omitempty"`
	APIKeyEnv  string `json:"api_key_env,omitempty"`
	APIVersion string `json:"api_version,omitempty"`
	Effort     string `json:"effort,omitempty"`
	MaxTokens  int    `json:"max_tokens,omitempty"`
	MaxSteps   int    `json:"max_steps,omitempty"`

	// pi, claude, codex
	Bin        string   `json:"bin,omitempty"`
	Path       string   `json:"path,omitempty"`
	InheritEnv []string `json:"inherit_env,omitempty"`

	AgentDir     string   `json:"agent_dir,omitempty"`     // pi
	Auth         string   `json:"auth,omitempty"`          // claude
	ConfigDir    string   `json:"config_dir,omitempty"`    // claude
	CodexHome    string   `json:"codex_home,omitempty"`    // codex
	ReadPaths    []string `json:"read_paths,omitempty"`    // codex
	NetworkAllow []string `json:"network_allow,omitempty"` // codex
	ExtraConfig  []string `json:"extra_config,omitempty"`  // codex
}

// Reviewer is one perspective of the council.
type Reviewer struct {
	Name  string `json:"name"`
	Focus string `json:"focus"`
}

// Limits bounds a run. All fields are required.
type Limits struct {
	MaxRounds          int   `json:"max_rounds"`         // worker rounds before HALTED_DEADLOCK
	MaxCouncilRounds   int   `json:"max_council_rounds"` // reviews before a tie becomes HALTED_DEADLOCK
	MaxTestRequests    int   `json:"max_test_requests"`  // request_test calls per agent and round
	MaxDiffFiles       int   `json:"max_diff_files"`
	MaxDiffLines       int   `json:"max_diff_lines"`
	TurnTimeoutSeconds int   `json:"turn_timeout_seconds"`
	ActiveContextBytes int   `json:"active_context_bytes"`
	BackoffSeconds     []int `json:"backoff_seconds"` // waits before retrying a transient error; [] disables retries
}

// Parse decodes and validates a configuration.
func Parse(data []byte) (*Config, error) {
	var c Config
	dec := json.NewDecoder(bytes.NewReader(data))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&c); err != nil {
		return nil, fmt.Errorf("config: %w", err)
	}
	if _, err := dec.Token(); !errors.Is(err, io.EOF) {
		return nil, errors.New("config: unexpected data after the configuration")
	}
	return &c, c.validate()
}

func (c *Config) validate() error {
	if c.Harness == nil {
		return errors.New("config: harness is required")
	}
	l := c.Limits
	for name, v := range map[string]int{
		"max_rounds": l.MaxRounds, "max_council_rounds": l.MaxCouncilRounds, "max_test_requests": l.MaxTestRequests,
		"max_diff_files": l.MaxDiffFiles, "max_diff_lines": l.MaxDiffLines,
		"turn_timeout_seconds": l.TurnTimeoutSeconds, "active_context_bytes": l.ActiveContextBytes,
	} {
		if v <= 0 {
			return fmt.Errorf("config: limits.%s must be positive", name)
		}
	}
	if l.BackoffSeconds == nil {
		return errors.New("config: limits.backoff_seconds is required; use [] to disable retries")
	}
	if slices.ContainsFunc(l.BackoffSeconds, func(s int) bool { return s < 0 }) {
		return errors.New("config: limits.backoff_seconds must not be negative")
	}
	if len(c.Reviewers) == 0 {
		return errors.New("config: at least one reviewer is required")
	}
	seen := map[string]bool{}
	for _, r := range c.Reviewers {
		if r.Name == "" || r.Focus == "" || seen[r.Name] {
			return fmt.Errorf("config: reviewer %q needs a unique name and a focus", r.Name)
		}
		seen[r.Name] = true
	}
	return c.CheckRoles(c.Roles)
}

// CheckRoles verifies that every required role has a chain of known backends.
func (c *Config) CheckRoles(roles map[string][]string) error {
	required := []string{agent.RolePlanner, agent.RoleReviewer, agent.RoleWorker, agent.RoleCritic}
	for _, role := range required {
		if len(roles[role]) == 0 {
			return fmt.Errorf("config: roles.%s needs at least one backend", role)
		}
	}
	for role, chain := range roles {
		if !slices.Contains(required, role) && role != agent.RoleSummarizer {
			return fmt.Errorf("config: unknown role %q", role)
		}
		for i, name := range chain {
			if _, ok := c.Backends[name]; !ok {
				return fmt.Errorf("config: roles.%s refers to unknown backend %q", role, name)
			}
			if slices.Contains(chain[:i], name) {
				return fmt.Errorf("config: roles.%s lists backend %q twice", role, name)
			}
		}
	}
	return nil
}

// Load reads the configuration file at path.
func Load(path string) (*Config, []byte, error) {
	if path == "" {
		return nil, nil, fmt.Errorf("a configuration file is required: use --config or %s", EnvConfig)
	}
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, nil, err
	}
	c, err := Parse(data)
	return c, data, err
}

// HarnessFlags switches the removable shell components on or off
// (Build to Delete).
type HarnessFlags struct {
	Council       bool `json:"council"`        // parallel multi-perspective review
	Middleware    bool `json:"middleware"`     // step-budget reminders inside the native loop
	ActiveContext bool `json:"active_context"` // active-context.md injection
}

// UnmarshalJSON requires every flag, so that a component is never on or off by
// accident.
func (h *HarnessFlags) UnmarshalJSON(data []byte) error {
	var raw struct {
		Council       *bool `json:"council"`
		Middleware    *bool `json:"middleware"`
		ActiveContext *bool `json:"active_context"`
	}
	dec := json.NewDecoder(bytes.NewReader(data))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&raw); err != nil {
		return fmt.Errorf("harness: %w", err)
	}
	if raw.Council == nil || raw.Middleware == nil || raw.ActiveContext == nil {
		return errors.New("harness: council, middleware and active_context must each be true or false")
	}
	*h = HarnessFlags{Council: *raw.Council, Middleware: *raw.Middleware, ActiveContext: *raw.ActiveContext}
	return nil
}

// Tester configures the isolated test runner. Every field except Env, Mounts and
// TrustedPackages is required.
type Tester struct {
	Bwrap           string            `json:"bwrap"` // absolute path of bubblewrap
	Path            string            `json:"path"`  // PATH inside the sandbox
	Env             map[string]string `json:"env,omitempty"`
	Mounts          []Mount           `json:"mounts,omitempty"`
	Commands        []TestCommand     `json:"commands"`
	TimeoutSeconds  int               `json:"timeout_seconds"` // for all commands together
	MaxLogBytes     int               `json:"max_log_bytes"`   // per command and stream; exceeding it fails the test
	TrustedPackages []string          `json:"trusted_packages,omitempty"`
}

// Mount modes.
const (
	MountReadOnly = "ro"
	MountOverlay  = "overlay" // writable inside the sandbox, discarded afterwards
)

// Mount makes a host directory visible at the same path inside the sandbox.
type Mount struct {
	Source string `json:"source"`
	Mode   string `json:"mode"`
}

// Output formats of a test command.
const (
	FormatText       = "text"
	FormatGoTestJSON = "go-test-json"
)

// TestCommand is one step, executed without a shell. In Argv, {package} is
// replaced by the requested target. An argument containing {filter} is left out
// when no filter was requested.
type TestCommand struct {
	Name         string   `json:"name"`
	Argv         []string `json:"argv"`
	Format       string   `json:"format"`
	FailOnOutput bool     `json:"fail_on_output,omitempty"` // for tools such as gofmt -l
}
