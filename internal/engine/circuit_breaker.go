package engine

import (
	"context"
	"errors"
	"fmt"
	"path/filepath"
	"slices"
	"strings"

	"github.com/slighter12/synklor/internal/memory"
	"github.com/slighter12/synklor/internal/tester"
	"github.com/slighter12/synklor/internal/workspace"
)

// protection is what no agent may change in this run.
func (e *Engine) protection() workspace.Protection {
	p := workspace.Protection{Patterns: e.spec.ProtectedPaths, Files: e.baseTests, Waived: slices.Clone(e.spec.ReleasedPaths)}
	for _, key := range e.st.Waived {
		if path, ok := strings.CutPrefix(key, tester.ProtectedPath+":"); ok {
			p.Waived = append(p.Waived, path)
		}
	}
	return p
}

// gate checks the committed change before any of it runs: Breaker 5, then
// Checkpoint 2.
func (e *Engine) gate(ctx context.Context) error {
	w := e.st.Worktree
	found, err := tester.CheckIntegrity(ctx, w, e.protection())
	if err != nil {
		return err
	}
	files, lines, err := w.DiffSize(ctx, w.BaseCommit)
	if err != nil {
		return err
	}
	if files > e.st.MaxFiles || lines > e.st.MaxLines {
		found = append(found, tester.Violation{Kind: tester.ScopeExceeded, Path: "diff",
			Detail: fmt.Sprintf("%d files and %d lines changed, allowed are %d and %d", files, lines, e.st.MaxFiles, e.st.MaxLines)})
	}
	if err := e.haltOn(found); err != nil {
		return err
	}

	deps, err := tester.CheckSupplyChain(ctx, w, e.cfg.Tester.TrustedPackages)
	if err != nil {
		return err
	}
	var pending []tester.Finding
	for _, d := range deps {
		switch {
		case slices.Contains(e.st.Approved, d.Key):
		case d.Trusted:
			if err := e.grant(d, "on the trusted_packages list"); err != nil {
				return err
			}
		default:
			pending = append(pending, d)
		}
	}
	if len(pending) == 0 {
		return nil
	}
	if err := e.update(func() { e.st.PendingDep = pending }); err != nil {
		return err
	}
	keys := make([]string, len(pending))
	for i, d := range pending {
		keys[i] = d.Key
	}
	return &pause{WaitingDepApproval, "new packages need approval: " + strings.Join(keys, ", ")}
}

func (e *Engine) grant(d tester.Finding, why string) error {
	_, err := e.ledger.Append(memory.DecisionRecord{
		Round: e.st.Round, Category: memory.CatDependencyGrant,
		Decision: fmt.Sprintf("allow %s from %s (%s)", d.Key, d.Source, why), Enforce: "only this version",
	})
	return errors.Join(err, e.update(func() { e.st.Approved = append(e.st.Approved, d.Key) }))
}

// haltOn stops the run unless a human waived every violation.
func (e *Engine) haltOn(found []tester.Violation) error {
	found = slices.DeleteFunc(found, func(v tester.Violation) bool { return slices.Contains(e.st.Waived, v.Key()) })
	if len(found) == 0 {
		return nil
	}
	if err := e.update(func() { e.st.Violations = found }); err != nil {
		return err
	}
	var parts []string
	for _, v := range found {
		parts = append(parts, fmt.Sprintf("%s (%s)", v.Key(), v.Detail))
	}
	return &pause{HaltedScopeCreep, strings.Join(parts, "; ")}
}

// passRate returns the share of tests that passed. known is false when the run
// ended before any test did, for example at the formatter.
func passRate(r *tester.Report) (rate float64, known bool) {
	if r.Passed {
		return 1, true
	}
	ran := r.Total - r.SkippedCount
	if ran <= 0 {
		return 0, false
	}
	// A package that does not build has no tests to count but is not a pass.
	return min(float64(r.PassedCount)/float64(ran), float64(r.PassedCount)/float64(r.PassedCount+1)), true
}

// judge records a tested version, raises the high-water mark, and trips Breaker 4
// when the run goes in circles or backwards.
func (e *Engine) judge(ctx context.Context, rep *tester.Report, treeHash, commit string) error {
	rate, known := passRate(rep)
	if known && (rep.Passed || rate > 0) && (e.st.HighWater == nil || rep.Passed || rate > e.st.HighWater.PassRate) {
		if err := e.st.Worktree.MarkHighWater(ctx, commit); err != nil {
			return err
		}
		if err := e.update(func() {
			e.st.HighWater = &Peak{Commit: commit, TreeHash: treeHash, Round: e.st.Round, PassRate: rate}
		}); err != nil {
			return err
		}
	}

	var problems []string
	// A first round without any change is for the critic to judge: the goal may
	// already have been reached.
	if round, seen := e.st.Seen[treeHash]; seen && round != e.st.Round && (round != 0 || e.st.WorkerRounds > 1) {
		problems = append(problems, fmt.Sprintf("the files are identical to those of round %d", round))
	}
	if !rep.Passed && rep.FailureDigest == e.st.LastDigest && e.st.DigestRound != e.st.Round {
		problems = append(problems, "the tests failed in the same way twice in a row")
	}
	if known && rate < e.st.Floor {
		problems = append(problems, fmt.Sprintf("the pass rate fell from %.0f%% to %.0f%%", 100*e.st.Floor, 100*rate))
	}
	if err := e.update(func() {
		e.st.Seen[treeHash] = e.st.Round
		e.st.LastDigest, e.st.DigestRound = rep.FailureDigest, e.st.Round
		if known {
			e.st.Floor = max(e.st.Floor, rate)
		}
	}); err != nil {
		return err
	}
	if len(problems) == 0 {
		return nil
	}
	reason := strings.Join(problems, "; ")
	if hw := e.st.HighWater; hw != nil {
		files, lines, err := e.st.Worktree.DiffSize(ctx, hw.Commit)
		if err != nil {
			return err
		}
		reason += fmt.Sprintf(". The best version is round %d (%.0f%% passed); the current files differ from it in %d files and %d lines", hw.Round, 100*hw.PassRate, files, lines)
	}
	return &pause{HaltedOscillation, reason}
}

// forgetHistory lets a human's new guidance start without old alarms. The
// high-water mark stays.
func (s *State) forgetHistory() {
	s.Seen, s.LastDigest, s.Floor = map[string]int{}, "", 0
}

// nextRound starts a worker round, or trips Breaker 6 when none is left.
func (e *Engine) nextRound(ctx context.Context, feedback ...string) error {
	if e.st.WorkerRounds >= e.st.RoundBudget {
		if err := e.update(func() { e.st.Feedback = feedback }); err != nil {
			return err
		}
		return &pause{HaltedDeadlock, fmt.Sprintf("no accepted result after %d rounds", e.st.WorkerRounds)}
	}
	head, err := e.st.Worktree.Snapshot(ctx, "synklor: round start")
	if err != nil {
		return err
	}
	return e.update(func() {
		e.st.WorkerRounds++
		e.st.Round++
		e.st.Agents = nil
		e.st.RoundStart, e.st.TurnStart = head, head
		e.st.Feedback = feedback
		e.st.Verdict = nil
		e.st.Step = stepWorker
	})
}

// discardRound throws away what the current round changed.
func (e *Engine) discardRound(ctx context.Context) error {
	return e.st.Worktree.ResetTo(ctx, e.st.RoundStart)
}

// Decision is what a human says to a waiting run.
type Decision struct {
	Message     string
	ApproveDeps []string
	AllowScope  bool
}

// decide applies d to a stopped run and leaves it ready to continue.
func (e *Engine) decide(ctx context.Context, d Decision) error {
	d.Message = strings.TrimSpace(d.Message)
	st := e.st
	if len(d.ApproveDeps) > 0 && st.Status != WaitingDepApproval {
		return fmt.Errorf("no package is waiting for approval (status %s)", st.Status)
	}
	if d.AllowScope && st.Status != HaltedScopeCreep {
		return fmt.Errorf("no scope violation is pending (status %s)", st.Status)
	}
	var err error
	switch st.Status {
	case Completed:
		return errors.New("the run is completed")
	case WaitingSpecApproval:
		if d.Message != "" {
			return fmt.Errorf("edit %s instead of sending a message, then approve or resume", filepath.Join(e.runDir, "spec.json"))
		}
		err = e.approveSpec(ctx)
	case WaitingDepApproval:
		err = e.decideDeps(ctx, d)
	case WaitingHumanAnswer:
		err = e.answer(d.Message)
	case HaltedScopeCreep:
		err = e.decideScope(ctx, d)
	case HaltedOscillation:
		if d.Message == "" {
			return errors.New("give new guidance with -m, or go back with `synklor rollback` first")
		}
		if err = e.guide(memory.CatScopeConstraint, "", d.Message); err == nil {
			feedback := append(slices.Clone(st.Feedback), section("Human guidance", d.Message))
			if err = e.update(st.forgetHistory); err == nil {
				err = e.nextRound(ctx, feedback...)
			}
		}
	case HaltedDeadlock:
		err = e.decideDeadlock(ctx, d.Message)
	default: // RUNNING after a crash, READY, FAILED, PAUSED_QUOTA
		if d.Message != "" {
			err = e.guide(memory.CatScopeConstraint, "", d.Message)
			if err == nil {
				err = e.update(func() { st.Feedback = append(st.Feedback, section("Human guidance", d.Message)) })
			}
		}
	}
	if err != nil {
		return err
	}
	stillWaiting := (st.Status == WaitingDepApproval && len(st.PendingDep) > 0) || (st.Status == WaitingHumanAnswer && e.openQuestion() != nil)
	if stillWaiting {
		return nil
	}
	return e.update(func() { st.Status, st.Reason = Ready, "" })
}

func (e *Engine) guide(cat memory.DecisionCategory, question, message string) error {
	_, err := e.ledger.Append(memory.DecisionRecord{Round: e.st.Round, Category: cat, Question: question, Decision: message, Enforce: "follow for the rest of the run"})
	return err
}

func (e *Engine) approveSpec(ctx context.Context) error {
	draft, err := memory.LoadSpec(e.runDir)
	if err != nil {
		return err
	}
	// Check everything a human could have broken before locking it for good.
	if draft.RunID != e.st.RunID || draft.Mode != e.st.Mode {
		return errors.New("spec.json: run_id and mode must not change")
	}
	if err := (workspace.Protection{Patterns: draft.ProtectedPaths}).Validate(); err != nil {
		return err
	}
	if _, err := memory.CompileContext(draft, nil, e.cfg.Limits.ActiveContextBytes); err != nil && draft.Harness.ActiveContext {
		return err
	}
	if err := e.buildChains(ctx, draft.Roles, draft.Harness.Middleware); err != nil {
		return err
	}
	locked, err := memory.SpecLocked(e.runDir)
	if err != nil {
		return err
	}
	if e.spec = draft; !locked { // it is after a crash right behind the lock
		if e.spec, err = memory.LockSpec(e.runDir); err != nil {
			return err
		}
	}
	if err := e.guide(memory.CatHumanApproval, "", "approved spec.json"); err != nil {
		return err
	}
	return e.afterApproval()
}

func (e *Engine) decideDeps(ctx context.Context, d Decision) error {
	if len(d.ApproveDeps) == 0 && d.Message == "" {
		return errors.New("approve packages with --approve-dep, or reject them with a message (-m)")
	}
	for _, want := range d.ApproveDeps {
		i := slices.IndexFunc(e.st.PendingDep, func(f tester.Finding) bool {
			return f.Key == want || strings.TrimPrefix(f.Key, f.Ecosystem+":") == want
		})
		if i < 0 {
			return fmt.Errorf("%q is not waiting for approval; %s", want, e.st.Reason)
		}
		if err := e.grant(e.st.PendingDep[i], "approved by a human"); err != nil {
			return err
		}
		if err := e.update(func() { e.st.PendingDep = slices.Delete(e.st.PendingDep, i, i+1) }); err != nil {
			return err
		}
	}
	if d.Message == "" || len(e.st.PendingDep) == 0 {
		if len(e.st.PendingDep) > 0 {
			return e.update(func() { e.st.Reason = fmt.Sprintf("%d more packages need approval", len(e.st.PendingDep)) })
		}
		return nil
	}
	var rejected []string
	for _, f := range e.st.PendingDep {
		rejected = append(rejected, f.Key)
	}
	msg := "rejected " + strings.Join(rejected, ", ") + ": " + d.Message
	return e.rejectRound(ctx, msg, func() { e.st.PendingDep = nil })
}

func (e *Engine) decideScope(ctx context.Context, d Decision) error {
	if d.AllowScope == (d.Message != "") {
		return errors.New("either accept the listed violations with --allow-scope, or discard the round with guidance (-m)")
	}
	if d.Message != "" {
		return e.rejectRound(ctx, d.Message, func() { e.st.Violations = nil })
	}
	files, lines, err := e.st.Worktree.DiffSize(ctx, e.st.Worktree.BaseCommit)
	if err != nil {
		return err
	}
	var keys []string
	for _, v := range e.st.Violations {
		keys = append(keys, v.Key())
	}
	if _, err := e.ledger.Append(memory.DecisionRecord{
		Round: e.st.Round, Category: memory.CatScopeConstraint, Decision: "accepted " + strings.Join(keys, ", "), Enforce: "nothing beyond these",
	}); err != nil {
		return err
	}
	return e.update(func() {
		for _, v := range e.st.Violations {
			if v.Kind == tester.ScopeExceeded { // further growth needs a new decision
				e.st.MaxFiles, e.st.MaxLines = max(e.st.MaxFiles, files), max(e.st.MaxLines, lines)
			} else {
				e.st.Waived = append(e.st.Waived, v.Key())
			}
		}
		e.st.Violations = nil
	})
}

// rejectRound discards the round and starts the next one with the human's reason.
func (e *Engine) rejectRound(ctx context.Context, message string, clear func()) error {
	if err := e.guide(memory.CatScopeConstraint, "", message); err != nil {
		return err
	}
	if err := e.discardRound(ctx); err != nil {
		return err
	}
	if err := e.update(func() {
		clear()
		e.st.forgetHistory()
	}); err != nil {
		return err
	}
	return e.nextRound(ctx, section("A human discarded your previous changes", message))
}

func (e *Engine) decideDeadlock(ctx context.Context, message string) error {
	if message == "" {
		return errors.New("a ruling is required: use -m")
	}
	if e.st.Step == stepSynthesis {
		if err := e.guide(memory.CatCouncilRuling, "", message); err != nil {
			return err
		}
		if e.st.Plan != nil { // the council rejected the goal, the human wants it anyway
			return e.update(func() { e.st.Ruling, e.st.Step = message, stepBaseline })
		}
		return e.update(func() {
			e.st.Ruling = message
			delete(e.st.Agents, synthesizer)
		})
	}
	if err := e.guide(memory.CatScopeConstraint, "", message); err != nil {
		return err
	}
	feedback := append(slices.Clone(e.st.Feedback), section("Human guidance", message))
	if err := e.update(func() {
		e.st.RoundBudget += e.cfg.Limits.MaxRounds
		e.st.forgetHistory()
	}); err != nil {
		return err
	}
	return e.nextRound(ctx, feedback...)
}

// openQuestion returns the first agent that waits for an answer.
func (e *Engine) openQuestion() *Progress {
	var labels []string
	for label, p := range e.st.Agents {
		if p.Question != nil {
			labels = append(labels, label)
		}
	}
	if len(labels) == 0 {
		return nil
	}
	return e.st.Agents[slices.Min(labels)]
}

// answer records the reply to the oldest question; agents that asked the same
// thing get it too.
func (e *Engine) answer(message string) error {
	if message == "" {
		return errors.New("an answer is required: use -m")
	}
	p := e.openQuestion()
	if p == nil {
		return errors.New("no question is open")
	}
	question := p.Question.Question
	if err := e.guide(memory.CatHumanApproval, question, message); err != nil {
		return err
	}
	return e.update(func() {
		for _, a := range e.st.Agents {
			if a.Question != nil && a.Question.Question == question {
				a.Notes = append(a.Notes, section("You asked: "+question, "The human answered: "+message))
				a.Question = nil
			}
		}
		if next := e.openQuestion(); next != nil {
			e.st.Reason = next.Role + " asks: " + next.Question.Question
		}
	})
}

// Rollback returns the worktree to the best tested version, or to the base commit
// when there is none, and verifies the result.
func (e *Engine) Rollback(ctx context.Context) error {
	switch e.st.Status {
	case Completed:
		return errors.New("the run is completed; its worktree no longer exists")
	case WaitingSpecApproval:
		return errors.New("nothing has been changed yet")
	}
	if e.st.WorkerRounds == 0 {
		return errors.New("no worker round has run yet")
	}
	w := e.st.Worktree
	target, want := w.BaseCommit, ""
	name := "the base commit"
	if hw := e.st.HighWater; hw != nil {
		tagged, err := w.HighWater(ctx)
		if err != nil {
			return err
		}
		if tagged != hw.Commit {
			return fmt.Errorf("the high-water tag points to %s, but round %d was recorded as %s", tagged, hw.Round, hw.Commit)
		}
		target, want = hw.Commit, hw.TreeHash
		name = fmt.Sprintf("round %d (%.0f%% passed)", hw.Round, 100*hw.PassRate)
	}
	if err := w.ResetTo(ctx, target); err != nil {
		return err
	}
	got, err := workspace.Fingerprint(w.Path)
	if err != nil {
		return err
	}
	if want != "" && got != want {
		return fmt.Errorf("after the rollback the files do not match the fingerprint of round %d", e.st.HighWater.Round)
	}
	if err := e.guide(memory.CatScopeConstraint, "", "rolled back to "+name); err != nil {
		return err
	}
	feedback := []string{section("Rollback", "The files were reset to "+name+". Try a different approach from there.")}
	if e.st.LastTest != nil && !e.st.LastTest.Passed {
		facts, err := e.st.LastTest.ForModel()
		if err != nil {
			return err
		}
		feedback = append(feedback, section("Test report of the abandoned version", facts))
	}
	if err := e.update(func() {
		e.st.forgetHistory()
		e.st.Violations, e.st.PendingDep = nil, nil
		if e.st.WorkerRounds >= e.st.RoundBudget {
			e.st.RoundBudget += e.cfg.Limits.MaxRounds
		}
	}); err != nil {
		return err
	}
	if err := e.nextRound(ctx, feedback...); err != nil {
		return err
	}
	return e.update(func() { e.st.Status, e.st.Reason = Ready, "rolled back to "+name })
}
