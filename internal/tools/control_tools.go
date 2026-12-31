package tools

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"os"
	"path/filepath"

	"github.com/slighter12/synklor/internal/agent"
	"github.com/slighter12/synklor/internal/memory"
	"github.com/slighter12/synklor/internal/workspace"
)

// Submission is the content of rounds/round-NNN/<label>-result.json.
type Submission struct {
	Agent        string          `json:"agent"`
	Round        int             `json:"round"`
	ResultSHA256 string          `json:"result_sha256"`
	ContentHash  string          `json:"content_hash"` // worktree fingerprint at submission
	Result       json.RawMessage `json:"result"`
}

// SubmissionSchema adds the mandatory implicit_decisions field to a role's schema
// and normalizes the result.
func SubmissionSchema(result map[string]any) (map[string]any, error) {
	s, err := normalizeSchema(result)
	if err != nil {
		return nil, err
	}
	if s["type"] != "object" {
		return nil, errors.New("result schema must describe an object")
	}
	props, _ := s["properties"].(map[string]any)
	props = maps.Clone(props)
	if props == nil {
		props = map[string]any{}
	}
	props["implicit_decisions"] = map[string]any{
		"type":        "array",
		"items":       map[string]any{"type": "string", "minLength": 1.0},
		"description": "Every choice you made that the user did not explicitly ask for. Use [] only if there were none.",
	}
	s["properties"] = props
	required, _ := s["required"].([]any)
	s["required"] = append(append([]any{}, required...), "implicit_decisions")
	return s, nil
}

// SaveSubmission validates payload and stores it as the agent's result for the
// round. Nothing is written when validation fails.
func SaveSubmission(s Session, payload []byte) (implicit []string, contentHash string, err error) {
	schema, err := SubmissionSchema(s.ResultSchema)
	if err != nil {
		return nil, "", err
	}
	if err := ValidateJSON(schema, payload); err != nil {
		return nil, "", &InvalidSubmissionError{err}
	}
	var fields struct {
		ImplicitDecisions []string `json:"implicit_decisions"`
	}
	if err := json.Unmarshal(payload, &fields); err != nil {
		return nil, "", err
	}
	contentHash, err = workspace.Fingerprint(s.WorktreePath)
	if err != nil {
		return nil, "", err
	}
	dir := RoundDir(s.RunDir, s.Round)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return nil, "", err
	}
	resultHash, err := ResultHash(payload)
	if err != nil {
		return nil, "", err
	}
	data, err := json.MarshalIndent(Submission{
		Agent: s.Label, Round: s.Round, ResultSHA256: resultHash, ContentHash: contentHash, Result: payload,
	}, "", "  ")
	if err != nil {
		return nil, "", err
	}
	return fields.ImplicitDecisions, contentHash, memory.WriteFileAtomic(filepath.Join(dir, s.Label+"-result.json"), data, 0o644)
}

// ResultHash digests a result independently of its formatting, so the hash can be
// recomputed from the stored file.
func ResultHash(result []byte) (string, error) {
	var v any
	if err := json.Unmarshal(result, &v); err != nil {
		return "", err
	}
	canonical, err := json.Marshal(v)
	if err != nil {
		return "", err
	}
	sum := sha256.Sum256(canonical)
	return hex.EncodeToString(sum[:]), nil
}

// localError marks a failure of the host rather than a mistake of the model.
type localError struct{ error }

func (e localError) Unwrap() error { return e.error }

// InvalidSubmissionError marks a payload the model can correct.
type InvalidSubmissionError struct{ err error }

func (e *InvalidSubmissionError) Error() string { return "result rejected:\n" + e.err.Error() }
func (e *InvalidSubmissionError) Unwrap() error { return e.err }

// RoundDir is the directory holding one round's results.
func RoundDir(runDir string, round int) string {
	return filepath.Join(runDir, "rounds", fmt.Sprintf("round-%03d", round))
}

func (t *Toolbox) submitResult(args []byte) (string, error) {
	implicit, contentHash, err := SaveSubmission(t.s, args)
	var invalid *InvalidSubmissionError
	if errors.As(err, &invalid) {
		return "", err
	}
	if err != nil {
		return "", localError{err}
	}
	t.outcome = Outcome{Submitted: append(json.RawMessage{}, args...), ImplicitDecisions: implicit, ContentHash: contentHash}
	return "result accepted", nil
}

func (t *Toolbox) askHuman(args []byte) (string, error) {
	var q agent.HumanQuestion
	if err := json.Unmarshal(args, &q); err != nil {
		return "", err
	}
	known, ok, err := t.ledger.Answer(q.Question)
	if err != nil {
		return "", localError{err}
	}
	if ok {
		return fmt.Sprintf("Already decided (%s): %s\nEnforce: %s", known.ID, known.Decision, known.Enforce), nil
	}
	t.outcome = Outcome{AskHuman: &q}
	return "question recorded; the run pauses for a human answer", nil
}

func (t *Toolbox) requestTest(args []byte) (string, error) {
	var spec agent.TestSpec
	if err := json.Unmarshal(args, &spec); err != nil {
		return "", err
	}
	if err := spec.Validate(); err != nil {
		return "", err
	}
	t.outcome = Outcome{TestRequest: &spec}
	return "test request accepted; the report arrives in your next turn", nil
}
