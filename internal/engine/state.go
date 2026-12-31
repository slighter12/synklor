// Package engine implements the outer loop orchestrator, parallel council review,
// and circuit breakers.
package engine

import (
	"bytes"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"time"

	"github.com/slighter12/synklor/internal/agent"
	"github.com/slighter12/synklor/internal/memory"
	"github.com/slighter12/synklor/internal/tester"
	"github.com/slighter12/synklor/internal/workspace"
)

// Status is what a run is doing or waiting for.
type Status string

const (
	Running             Status = "RUNNING"
	Completed           Status = "COMPLETED"
	Failed              Status = "FAILED"                // technical failure; resume repeats the step
	WaitingSpecApproval Status = "WAITING_SPEC_APPROVAL" // Checkpoint 1
	WaitingDepApproval  Status = "WAITING_DEP_APPROVAL"  // Checkpoint 2
	WaitingHumanAnswer  Status = "WAITING_HUMAN_ANSWER"  // Checkpoint 3
	HaltedOscillation   Status = "HALTED_OSCILLATION"    // Breaker 4
	HaltedScopeCreep    Status = "HALTED_SCOPE_CREEP"    // Breaker 5
	HaltedDeadlock      Status = "HALTED_DEADLOCK"       // Breaker 6
	PausedQuota         Status = "PAUSED_QUOTA"          // Breaker 6
	Ready               Status = "READY"                 // a decision was recorded; resume continues
)

// Step is the next piece of work. Every step can be repeated from its start after
// a crash.
type Step string

const (
	stepPlan      Step = "plan"
	stepApproval  Step = "approval"
	stepCouncil   Step = "council"
	stepSynthesis Step = "synthesis"
	stepBaseline  Step = "baseline"
	stepWorker    Step = "worker"
	stepGate      Step = "gate"
	stepTest      Step = "test"
	stepCritic    Step = "critic"
	stepFinish    Step = "finish"
)

// State is everything needed to continue a run in another process.
type State struct {
	RunID    string              `json:"run_id"`
	Goal     string              `json:"goal"`
	Mode     memory.Mode         `json:"mode"`
	Criteria []string            `json:"criteria,omitempty"` // given on the command line; the planner is skipped
	Worktree *workspace.Worktree `json:"worktree"`
	Created  time.Time           `json:"created"`

	Status Status `json:"status"`
	Reason string `json:"reason,omitempty"`
	Step   Step   `json:"step"`
	Round  int    `json:"round"` // 0 is planning; councils and worker rounds count up

	// Agents holds the progress of the current step's agents by label.
	Agents map[string]*Progress `json:"agents,omitempty"`

	// Stage A
	CouncilRounds int     `json:"council_rounds"`
	CouncilBudget int     `json:"council_budget"`
	Plan          *Report `json:"plan,omitempty"`   // the council's report
	Ruling        string  `json:"ruling,omitempty"` // a human settled the council's deadlock

	// Stage B
	WorkerRounds int             `json:"worker_rounds"`
	RoundBudget  int             `json:"round_budget"`
	Baseline     *tester.Report  `json:"baseline,omitempty"`
	RoundStart   string          `json:"round_start,omitempty"` // commit to return to when the round is rejected
	TurnStart    string          `json:"turn_start,omitempty"`  // commit to return to when a turn is repeated
	Feedback     []string        `json:"feedback,omitempty"`    // for the agents of the current round
	WorkerResult json.RawMessage `json:"worker_result,omitempty"`
	LastTest     *tester.Report  `json:"last_test,omitempty"`
	TestedHash   string          `json:"tested_hash,omitempty"`
	Verdict      *Report         `json:"verdict,omitempty"`
	Implicit     []string        `json:"implicit_decisions,omitempty"`

	// Breakers
	Seen        map[string]int     `json:"seen"` // tree hash -> round
	LastDigest  string             `json:"last_digest,omitempty"`
	DigestRound int                `json:"digest_round,omitempty"`
	Floor       float64            `json:"floor"` // pass rate that may not be undercut
	HighWater   *Peak              `json:"high_water,omitempty"`
	MaxFiles    int                `json:"max_files"`
	MaxLines    int                `json:"max_lines"`
	Violations  []tester.Violation `json:"violations,omitempty"` // pending at Breaker 5
	Waived      []string           `json:"waived,omitempty"`
	PendingDep  []tester.Finding   `json:"pending_deps,omitempty"` // pending at Checkpoint 2
	Approved    []string           `json:"approved_deps,omitempty"`
}

// Peak is the best tested version so far.
type Peak struct {
	Commit   string  `json:"commit"`
	TreeHash string  `json:"tree_hash"`
	Round    int     `json:"round"`
	PassRate float64 `json:"pass_rate"`
}

// Progress is the persistent part of one agent's work within a step.
type Progress struct {
	Role     string               `json:"role"`
	Notes    []string             `json:"notes,omitempty"` // test reports and answers since the first turn
	Tests    int                  `json:"tests"`
	Question *agent.HumanQuestion `json:"question,omitempty"`
	Result   json.RawMessage      `json:"result,omitempty"`
	Backend  string               `json:"backend,omitempty"`
}

const stateFile = "state.json"

func (s *State) save(runDir string) error {
	data, err := json.MarshalIndent(s, "", "  ")
	if err != nil {
		return err
	}
	return memory.WriteFileAtomic(filepath.Join(runDir, stateFile), append(data, '\n'), 0o644)
}

// LoadState reads the state of a run without taking its lock.
func LoadState(runDir string) (*State, error) {
	data, err := os.ReadFile(filepath.Join(runDir, stateFile))
	if err != nil {
		return nil, err
	}
	var s State
	dec := json.NewDecoder(bytes.NewReader(data))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&s); err != nil {
		return nil, fmt.Errorf("%s: %w", stateFile, err)
	}
	if s.RunID == "" || s.Worktree == nil {
		return nil, fmt.Errorf("%s is incomplete", stateFile)
	}
	return &s, nil
}

// pause stops the run at a checkpoint or breaker. It travels as an error so that
// it can interrupt any depth of a step.
type pause struct {
	status Status
	reason string
}

func (p *pause) Error() string { return string(p.status) + ": " + p.reason }
