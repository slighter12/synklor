package tools

import (
	"encoding/json"
	"errors"
	"fmt"
	"regexp"
	"slices"
	"strings"

	"github.com/slighter12/synklor/internal/agent"
	"github.com/slighter12/synklor/internal/memory"
	"github.com/slighter12/synklor/internal/workspace"
)

// Tool names.
const (
	ReadFile     = "read_file"
	ListDir      = "list_dir"
	SearchText   = "search_text"
	ApplyPatch   = "apply_patch"
	RequestTest  = "request_test"
	AskHuman     = "ask_human"
	SubmitResult = "submit_result"
)

var roleTools = map[string][]string{
	agent.RolePlanner:    {ReadFile, ListDir, SearchText, AskHuman, SubmitResult},
	agent.RoleReviewer:   {ReadFile, ListDir, SearchText, RequestTest, AskHuman, SubmitResult},
	agent.RoleWorker:     {ReadFile, ListDir, SearchText, ApplyPatch, RequestTest, AskHuman, SubmitResult},
	agent.RoleCritic:     {ReadFile, ListDir, SearchText, RequestTest, AskHuman, SubmitResult},
	agent.RoleSummarizer: {SubmitResult},
}

// ForRole returns the tools a role may use.
func ForRole(role string) ([]string, error) {
	names, ok := roleTools[role]
	if !ok {
		return nil, fmt.Errorf("unknown role %q", role)
	}
	return slices.Clone(names), nil
}

// Session is everything a toolbox needs. It is plain data, so it can also be
// handed to a tool bridge running in another process.
type Session struct {
	Round        int                  `json:"round"`
	Role         string               `json:"role"`
	Label        string               `json:"label"`
	WorktreePath string               `json:"worktree_path"`
	RunDir       string               `json:"run_dir"`
	AllowedTools []string             `json:"allowed_tools"`
	ResultSchema map[string]any       `json:"result_schema"`
	AllowRepoCtx bool                 `json:"allow_repo_ctx"`
	Protection   workspace.Protection `json:"protection"`
}

// Outcome is how a turn ended. At most one of Submitted, AskHuman and
// TestRequest is set.
type Outcome struct {
	Submitted         json.RawMessage      `json:"submitted,omitempty"`
	ImplicitDecisions []string             `json:"implicit_decisions,omitempty"`
	ContentHash       string               `json:"content_hash,omitempty"`
	AskHuman          *agent.HumanQuestion `json:"ask_human,omitempty"`
	TestRequest       *agent.TestSpec      `json:"test_request,omitempty"`
}

// Done reports whether the turn has ended.
func (o Outcome) Done() bool {
	return o.Submitted != nil || o.AskHuman != nil || o.TestRequest != nil
}

// Definition is a tool as advertised to a model.
type Definition struct {
	Name        string         `json:"name"`
	Description string         `json:"description"`
	Schema      map[string]any `json:"schema"`
}

// Reply is the result of one tool call as shown to the model.
type Reply struct {
	Text    string `json:"text"`
	IsError bool   `json:"is_error"`
	Done    bool   `json:"done"` // the turn is over
}

// Toolbox executes the tools of one turn and audits every call. It is not safe
// for concurrent use; parallel agents each open their own.
type Toolbox struct {
	s       Session
	sandbox *Sandbox
	ledger  *memory.Ledger
	audit   *memory.Audit
	defs    []Definition
	outcome Outcome
}

var validLabel = regexp.MustCompile(`^[a-z0-9][a-z0-9_-]{0,63}$`)

// Open validates s and opens its toolbox. Close must be called.
func Open(s Session) (*Toolbox, error) {
	if s.RunDir == "" {
		return nil, errors.New("tools: run directory is required")
	}
	if !validLabel.MatchString(s.Label) {
		return nil, fmt.Errorf("tools: invalid agent label %q", s.Label)
	}
	permitted, err := ForRole(s.Role)
	if err != nil {
		return nil, err
	}
	if !slices.Contains(s.AllowedTools, SubmitResult) {
		return nil, errors.New("tools: submit_result must be allowed")
	}
	submission, err := SubmissionSchema(s.ResultSchema)
	if err != nil {
		return nil, err
	}
	var defs []Definition
	for _, name := range s.AllowedTools {
		if !slices.Contains(permitted, name) {
			return nil, fmt.Errorf("tools: role %s may not use %s", s.Role, name)
		}
		def := Definition{Name: name, Description: descriptions[name]}
		if name == SubmitResult {
			def.Schema = submission
		} else if def.Schema, err = normalizeSchema(inputSchemas[name]); err != nil {
			return nil, err
		}
		defs = append(defs, def)
	}
	sandbox, err := OpenSandbox(s.WorktreePath, s.AllowRepoCtx, s.Protection)
	if err != nil {
		return nil, err
	}
	return &Toolbox{
		s: s, sandbox: sandbox, defs: defs,
		ledger: memory.OpenLedger(s.RunDir), audit: memory.OpenAudit(s.RunDir),
	}, nil
}

// Close releases the worktree handle.
func (t *Toolbox) Close() error { return t.sandbox.Close() }

// Definitions lists the tools in a stable order.
func (t *Toolbox) Definitions() []Definition { return t.defs }

// Outcome returns how the turn ended so far.
func (t *Toolbox) Outcome() Outcome { return t.outcome }

// Call runs one tool. Mistakes the model can correct are reported in the Reply;
// the error is reserved for host failures, such as an unwritable audit log, which
// must stop the turn.
func (t *Toolbox) Call(name string, args []byte) (Reply, error) {
	text, changed, err := t.dispatch(name, args)
	rec := memory.AuditRecord{Round: t.s.Round, Agent: t.s.Label, Tool: name, ChangedFiles: changed}
	reply := Reply{Text: text, Done: t.outcome.Done()}
	if err != nil {
		rec.ExitCode, rec.Error = 1, clip(err.Error(), 500)
		reply.Text, reply.IsError = err.Error(), true
	}
	if auditErr := t.audit.Append(rec, args); auditErr != nil {
		return Reply{}, errors.Join(fmt.Errorf("audit %s: %w", name, auditErr), err)
	}
	var local localError
	if errors.As(err, &local) {
		return Reply{}, fmt.Errorf("%s: %w", name, err)
	}
	return reply, nil
}

func (t *Toolbox) dispatch(name string, args []byte) (text string, changed []string, err error) {
	if t.outcome.Done() {
		return "", nil, errors.New("the turn has already ended")
	}
	i := slices.IndexFunc(t.defs, func(d Definition) bool { return d.Name == name })
	if i < 0 {
		return "", nil, fmt.Errorf("tool %q is not available to role %s", name, t.s.Role)
	}
	// submit_result reports its own, more specific error.
	if name != SubmitResult {
		if err := ValidateJSON(t.defs[i].Schema, args); err != nil {
			return "", nil, err
		}
	}
	var in struct {
		Path      string `json:"path"`
		StartLine int    `json:"start_line"`
		MaxLines  int    `json:"max_lines"`
		Pattern   string `json:"pattern"`
		Edits     []Edit `json:"edits"`
	}
	switch name {
	case ReadFile, ListDir, SearchText, ApplyPatch:
		if err := json.Unmarshal(args, &in); err != nil {
			return "", nil, err
		}
	}
	switch name {
	case ReadFile:
		text, err = t.sandbox.ReadFile(in.Path, in.StartLine, in.MaxLines)
	case ListDir:
		text, err = t.sandbox.ListDir(in.Path)
	case SearchText:
		text, err = t.sandbox.SearchText(in.Pattern, in.Path)
	case ApplyPatch:
		if changed, err = t.sandbox.ApplyPatch(in.Edits); err == nil {
			text = "applied: " + strings.Join(changed, ", ")
		}
	case RequestTest:
		text, err = t.requestTest(args)
	case AskHuman:
		text, err = t.askHuman(args)
	case SubmitResult:
		text, err = t.submitResult(args)
	}
	return text, changed, err
}

var descriptions = map[string]string{
	ReadFile:     "Read a text file of the worktree with line numbers.",
	ListDir:      "List a directory of the worktree. Use \".\" for the top level.",
	SearchText:   "Search file contents with an RE2 regular expression below a path.",
	ApplyPatch:   "Change files. All edits apply together or none does. For \"update\", old_text must occur exactly once in the file.",
	RequestTest:  "Ask the isolated tester to run the project's checks. This ends your turn; you continue with the report.",
	AskHuman:     "Ask the human for a decision only they can make. This pauses the run unless the question was already decided.",
	SubmitResult: "Submit your final result. This ends your turn.",
}

func str(desc string) map[string]any { return map[string]any{"type": "string", "description": desc} }

func object(required []string, props map[string]any) map[string]any {
	return map[string]any{"type": "object", "properties": props, "required": required, "additionalProperties": false}
}

var inputSchemas = map[string]map[string]any{
	ReadFile: object([]string{"path"}, map[string]any{
		"path":       str("Path relative to the worktree"),
		"start_line": map[string]any{"type": "integer", "minimum": 1},
		"max_lines":  map[string]any{"type": "integer", "minimum": 1},
	}),
	ListDir: object([]string{"path"}, map[string]any{"path": str("Directory relative to the worktree")}),
	SearchText: object([]string{"pattern", "path"}, map[string]any{
		"pattern": str("RE2 expression"),
		"path":    str("File or directory relative to the worktree"),
	}),
	ApplyPatch: object([]string{"edits"}, map[string]any{
		"edits": map[string]any{"type": "array", "minItems": 1, "items": object([]string{"path", "op"}, map[string]any{
			"path":     str("Path relative to the worktree"),
			"op":       map[string]any{"type": "string", "enum": []string{"create", "update", "delete"}},
			"old_text": str("Exact text to replace (update only)"),
			"new_text": str("Replacement text, or the full content for create"),
		})},
	}),
	RequestTest: object([]string{"target_package"}, map[string]any{
		"target_package": str("./... or a package path such as ./internal/foo"),
		"test_filter":    str("Regular expression selecting tests"),
		"measure_timing": map[string]any{"type": "boolean", "description": "Report per-test durations"},
	}),
	AskHuman: object([]string{"question"}, map[string]any{
		"question": map[string]any{"type": "string", "minLength": 1},
		"options":  map[string]any{"type": "array", "items": map[string]any{"type": "string"}},
		"context":  str("What the human needs to know to decide"),
	}),
}

// TurnResult converts a finished outcome. It fails when the turn has not ended.
func (o Outcome) TurnResult(s Session, backend string, tokens int) (*agent.TurnResult, error) {
	if !o.Done() {
		return nil, errors.New("the agent stopped without calling submit_result")
	}
	hash := o.ContentHash
	if hash == "" {
		var err error
		if hash, err = workspace.Fingerprint(s.WorktreePath); err != nil {
			return nil, err
		}
	}
	return &agent.TurnResult{
		SubmittedJSON: o.Submitted, ImplicitDecisions: o.ImplicitDecisions,
		AskHuman: o.AskHuman, TestRequest: o.TestRequest,
		BackendUsed: backend, ContentHash: hash, TokenUsage: tokens,
	}, nil
}
