package memory

import (
	"encoding/json"
	"errors"
	"fmt"
	"path/filepath"
	"strings"
	"time"

	"github.com/slighter12/synklor/internal/agent"
)

// DecisionCategory classifies a ledger row.
type DecisionCategory string

const (
	CatHumanApproval   DecisionCategory = "human_approval"   // operation or design a human agreed to
	CatDependencyGrant DecisionCategory = "dependency_grant" // package allowed into the build
	CatScopeConstraint DecisionCategory = "scope_constraint" // added constraint or scope change
	CatCouncilRuling   DecisionCategory = "council_ruling"   // resolution of a reviewer conflict
	CatFallbackEvent   DecisionCategory = "fallback_event"   // backend switch
)

// DecisionRecord is one row of decisions.jsonl.
type DecisionRecord struct {
	ID        string           `json:"id"`
	Round     int              `json:"round"`
	Timestamp time.Time        `json:"timestamp"`
	Category  DecisionCategory `json:"category"`
	Question  string           `json:"question,omitempty"`
	Decision  string           `json:"decision"`
	Enforce   string           `json:"enforce"`
}

// Ledger is the second memory layer. It offers no way to change or remove a row.
type Ledger struct{ path string }

// OpenLedger returns the decision ledger of a run.
func OpenLedger(runDir string) *Ledger {
	return &Ledger{path: filepath.Join(runDir, "decisions.jsonl")}
}

// Append validates r, assigns its ID and timestamp and writes it.
func (l *Ledger) Append(r DecisionRecord) (DecisionRecord, error) {
	switch r.Category {
	case CatHumanApproval, CatDependencyGrant, CatScopeConstraint, CatCouncilRuling, CatFallbackEvent:
	default:
		return r, fmt.Errorf("ledger: unknown category %q", r.Category)
	}
	if strings.TrimSpace(r.Decision) == "" || strings.TrimSpace(r.Enforce) == "" {
		return r, errors.New("ledger: decision and enforce are required")
	}
	err := appendRow(l.path, func(last []byte) (any, error) {
		next := 1
		if last != nil {
			var prev DecisionRecord
			if err := json.Unmarshal(last, &prev); err != nil {
				return nil, fmt.Errorf("ledger: last row: %w", err)
			}
			if _, err := fmt.Sscanf(prev.ID, "D%d", &next); err != nil {
				return nil, fmt.Errorf("ledger: last row id %q: %w", prev.ID, err)
			}
			next++
		}
		r.ID = fmt.Sprintf("D%04d", next)
		r.Timestamp = time.Now().UTC()
		return r, nil
	})
	return r, err
}

// All returns every decision in order.
func (l *Ledger) All() ([]DecisionRecord, error) { return readRows[DecisionRecord](l.path) }

// Answer returns the latest decision recorded for question, ignoring case,
// spacing and trailing punctuation.
func (l *Ledger) Answer(question string) (DecisionRecord, bool, error) {
	rows, err := l.All()
	if err != nil {
		return DecisionRecord{}, false, err
	}
	want := normalizeQuestion(question)
	for i := len(rows) - 1; i >= 0; i-- {
		if rows[i].Question != "" && normalizeQuestion(rows[i].Question) == want {
			return rows[i], true, nil
		}
	}
	return DecisionRecord{}, false, nil
}

func normalizeQuestion(q string) string {
	return strings.TrimRight(strings.Join(strings.Fields(strings.ToLower(q)), " "), "?？.。!！ ")
}

// FallbackDecision describes a backend switch as a ledger row.
func FallbackDecision(ev agent.SwitchEvent) DecisionRecord {
	return DecisionRecord{
		Round:    ev.Round,
		Category: CatFallbackEvent,
		Decision: fmt.Sprintf("%s switched from %s to %s after %s: %s", ev.Role, ev.From, ev.To, ev.Kind, ev.Reason),
		Enforce:  "none",
	}
}
