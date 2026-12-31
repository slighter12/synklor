package engine

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"

	"golang.org/x/sync/errgroup"

	"github.com/slighter12/synklor/internal/agent"
	"github.com/slighter12/synklor/internal/config"
	"github.com/slighter12/synklor/internal/memory"
)

const synthesizer = "synthesizer"

// reviewers returns the council, or a single reviewer with every focus when the
// council is switched off.
func (e *Engine) reviewers() []config.Reviewer {
	if e.spec.Harness.Council {
		return e.cfg.Reviewers
	}
	var focus []string
	for _, r := range e.cfg.Reviewers {
		focus = append(focus, r.Focus)
	}
	return []config.Reviewer{{Name: "general", Focus: strings.Join(focus, "; ")}}
}

func (e *Engine) nextCouncil(feedback ...string) error {
	return e.update(func() {
		e.st.CouncilRounds++
		e.st.Round++
		e.st.Agents = nil
		e.st.Feedback = feedback
		e.st.Step = stepCouncil
	})
}

// council runs all reviewers in parallel. One that fails or has to wait does not
// stop the others, and those that finished are not run again on resume.
func (e *Engine) council(ctx context.Context) error {
	reviewers := e.reviewers()
	waiting := make([]*pause, len(reviewers))
	var g errgroup.Group
	for i, r := range reviewers {
		g.Go(func() error {
			_, err := e.runAgent(ctx, task{
				label: "reviewer-" + r.Name, role: agent.RoleReviewer, schema: reviewSchema,
				user: e.assignment() + section("Your perspective", r.Name+": "+r.Focus) + section("Task", e.reviewTask()) + strings.Join(e.st.Feedback, ""),
			})
			if errors.As(err, &waiting[i]) {
				return nil
			}
			return err
		})
	}
	if err := g.Wait(); err != nil {
		return err
	}
	// A human answer can unblock a question at once, a quota cannot be hurried.
	for _, status := range []Status{WaitingHumanAnswer, PausedQuota} {
		for _, p := range waiting {
			if p != nil && p.status == status {
				return p
			}
		}
	}
	for _, p := range waiting {
		if p != nil {
			return p
		}
	}
	return e.update(func() { e.st.Step = stepSynthesis })
}

// synthesize merges the reviews into one report, or trips Breaker 6 when the
// council is split evenly and the evidence does not decide.
func (e *Engine) synthesize(ctx context.Context) error {
	var reviews strings.Builder
	approvals, rejections := 0, 0
	var single *Report
	for _, r := range e.reviewers() {
		label := "reviewer-" + r.Name
		p := e.st.Agents[label]
		if p == nil || p.Result == nil {
			return fmt.Errorf("the result of %s is missing", label)
		}
		var rep Report
		if err := json.Unmarshal(p.Result, &rep); err != nil {
			return fmt.Errorf("%s: %w", label, err)
		}
		if rep.Verdict == approve {
			approvals++
		} else {
			rejections++
		}
		single = &rep
		reviews.WriteString(section("Review by "+label, string(p.Result)))
	}
	if approvals+rejections == 1 {
		return e.concludeCouncil(single)
	}

	user := e.assignment() + section("Task", "Merge the reviews below into one report. Check disputed points in the code yourself. "+
		"Drop findings that turn out to be wrong and duplicates. List every contradiction between reviewers under conflicts; "+
		"set resolved to false if the evidence does not decide it.") + reviews.String()
	if e.st.Ruling != "" {
		user += section("A human settled the open conflicts", e.st.Ruling)
	}
	raw, err := e.runAgent(ctx, task{label: synthesizer, role: agent.RoleCritic, schema: synthSchema, user: user})
	if err != nil {
		return err
	}
	var rep Report
	if err := json.Unmarshal(raw, &rep); err != nil {
		return err
	}
	var open []string
	for _, c := range rep.Conflicts {
		if !c.Resolved {
			open = append(open, c.Topic)
		}
	}
	if approvals == rejections && len(open) > 0 && e.st.Ruling == "" {
		if e.st.CouncilRounds < e.st.CouncilBudget {
			return e.nextCouncil(section("The previous council was split", "Open conflicts: "+strings.Join(open, "; ")+
				". Reconsider your position in view of the other reviews."), reviews.String())
		}
		return &pause{HaltedDeadlock, fmt.Sprintf("the council is split %d to %d on: %s", approvals, rejections, strings.Join(open, "; "))}
	}
	for _, c := range rep.Conflicts {
		if !c.Resolved || strings.TrimSpace(c.Resolution) == "" {
			continue
		}
		if _, err := e.ledger.Append(memory.DecisionRecord{
			Round: e.st.Round, Category: memory.CatCouncilRuling, Question: c.Topic, Decision: c.Resolution, Enforce: "treat as settled",
		}); err != nil {
			return err
		}
	}
	return e.concludeCouncil(&rep)
}

func (e *Engine) concludeCouncil(rep *Report) error {
	next := stepBaseline
	if e.spec.Mode == memory.ModeReview {
		next = stepFinish
	}
	if next == stepBaseline && rep.Verdict == reject && e.st.Ruling == "" {
		if err := e.update(func() { e.st.Plan = rep }); err != nil {
			return err
		}
		return &pause{HaltedDeadlock, "the council advises against implementing this goal: " + rep.Summary}
	}
	return e.update(func() { e.st.Plan, e.st.Step, e.st.Feedback = rep, next, nil })
}
