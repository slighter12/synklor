package agent

import (
	"context"
	"errors"
	"fmt"
	"regexp"
	"strings"
)

// ErrorKind classifies why a turn failed and decides who may retry it.
type ErrorKind string

const (
	ErrNone           ErrorKind = ""
	ErrTransient      ErrorKind = "transient"        // network blip, 5xx, timeout: retry in place with backoff
	ErrQuotaExhausted ErrorKind = "quota_exhausted"  // 429 or plan limit: switch backend at the turn boundary
	ErrAuthExpired    ErrorKind = "auth_expired"     // credential rejected: switch backend at the turn boundary
	ErrContextTooLong ErrorKind = "context_overflow" // prompt too long: condense the user message and retry
	ErrSchemaInvalid  ErrorKind = "schema_invalid"   // no schema-valid submission
	ErrFatal          ErrorKind = "fatal"            // misconfiguration or local failure: retrying cannot help
)

// Roles an agent can take.
const (
	RolePlanner    = "planner"
	RoleReviewer   = "reviewer"
	RoleWorker     = "worker"
	RoleCritic     = "critic"
	RoleSummarizer = "tester_summarizer"
)

// TurnRequest is one complete agent turn.
type TurnRequest struct {
	RunID        string
	Round        int
	Role         string
	Label        string // distinguishes parallel agents of one role; names the result file
	WorktreePath string
	SystemPrompt string // role prompt plus active-context.md
	UserMessage  string
	AllowedTools []string
	ResultSchema map[string]any // schema submit_result must satisfy
	AllowRepoCtx bool           // false hides CLAUDE.md, AGENTS.md and similar files
}

// TurnResult is the outcome of a turn. Exactly one of SubmittedJSON, AskHuman
// and TestRequest is set.
type TurnResult struct {
	SubmittedJSON     []byte
	ImplicitDecisions []string
	AskHuman          *HumanQuestion
	TestRequest       *TestSpec
	BackendUsed       string
	ContentHash       string // SHA-256 of the worktree when the turn ended
	TokenUsage        int
}

// HumanQuestion is raised by ask_human.
type HumanQuestion struct {
	Question string   `json:"question"`
	Options  []string `json:"options,omitempty"`
	Context  string   `json:"context,omitempty"`
}

// TestSpec is raised by request_test.
type TestSpec struct {
	TargetPackage string `json:"target_package"`
	TestFilter    string `json:"test_filter,omitempty"`
	MeasureTiming bool   `json:"measure_timing,omitempty"`
}

// Runner executes one turn on one backend. A nil error implies ErrNone.
type Runner interface {
	Name() string
	ExecuteTurn(ctx context.Context, req TurnRequest) (*TurnResult, ErrorKind, error)
}

var testTarget = regexp.MustCompile(`^\.(/[A-Za-z0-9_][A-Za-z0-9_.\-]*)*(/\.\.\.)?$`)

// Validate keeps model-supplied values from turning into command-line options or
// paths outside the worktree.
func (s TestSpec) Validate() error {
	if !testTarget.MatchString(s.TargetPackage) {
		return fmt.Errorf("target_package %q must be relative to the worktree, such as ./... or ./internal/foo", s.TargetPackage)
	}
	if _, err := regexp.Compile(s.TestFilter); err != nil {
		return fmt.Errorf("test_filter: %w", err)
	}
	if strings.ContainsAny(s.TestFilter, "\x00\n") {
		return errors.New("test_filter must be a single line")
	}
	return nil
}
