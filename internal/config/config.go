// Package config defines fallback chain configuration, harness flags, and
// SYNKLOR_* environment settings.
package config

// HarnessFlags switches the removable shell components on or off
// (Build to Delete).
type HarnessFlags struct {
	Council       bool `json:"council"`        // parallel multi-perspective review
	Middleware    bool `json:"middleware"`     // step-budget reminders inside the native loop
	ActiveContext bool `json:"active_context"` // active-context.md injection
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
