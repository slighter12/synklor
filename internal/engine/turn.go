package engine

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"slices"
	"strings"
	"time"

	"github.com/slighter12/synklor/internal/agent"
	"github.com/slighter12/synklor/internal/agent/clidriver"
	"github.com/slighter12/synklor/internal/agent/native"
	"github.com/slighter12/synklor/internal/config"
	"github.com/slighter12/synklor/internal/memory"
	"github.com/slighter12/synklor/internal/tester"
	"github.com/slighter12/synklor/internal/tools"
)

// buildRunner turns a backend description into a runner.
func (e *Engine) buildRunner(ctx context.Context, name string, b config.Backend, middleware bool) (agent.Runner, error) {
	common := clidriver.Common{Name: name, Bin: b.Bin, Model: b.Model, Path: b.Path, InheritEnv: b.InheritEnv}
	switch b.Type {
	case config.BackendNative:
		return native.New(native.Config{
			Name: name, API: b.API, BaseURL: b.BaseURL, Model: b.Model, APIKeyEnv: b.APIKeyEnv, APIVersion: b.APIVersion,
			Effort: b.Effort, MaxTokens: b.MaxTokens, MaxSteps: b.MaxSteps, Middleware: middleware,
		}, e.session)
	case config.BackendPi:
		self, err := os.Executable()
		if err != nil {
			return nil, err
		}
		return clidriver.NewPi(clidriver.PiConfig{
			Common: common, BridgeBin: self, AuthExt: os.Getenv(config.EnvPiAuthExt), AgentDir: b.AgentDir,
		}, e.session)
	case config.BackendClaude:
		d, err := clidriver.NewClaude(clidriver.ClaudeConfig{Common: common, Auth: b.Auth, ConfigDir: b.ConfigDir}, e.session)
		if err != nil {
			return nil, err
		}
		return d, d.Preflight(ctx)
	case config.BackendCodex:
		return clidriver.NewCodex(clidriver.CodexConfig{
			Common: common, CodexHome: b.CodexHome, ReadPaths: b.ReadPaths, NetworkAllow: b.NetworkAllow, ExtraConfig: b.ExtraConfig,
		}, e.session)
	}
	return nil, fmt.Errorf("backend %q: unknown type %q", name, b.Type)
}

// buildChains constructs every backend that roles refer to, so that a broken
// configuration stops the run before it costs anything.
func (e *Engine) buildChains(ctx context.Context, roles map[string][]string, middleware bool) error {
	if err := e.cfg.CheckRoles(roles); err != nil {
		return err
	}
	built := map[string]agent.Runner{}
	chains := map[string][]agent.Runner{}
	for role, names := range roles {
		for _, name := range names {
			b := e.cfg.Backends[name]
			if role == agent.RoleWorker && (b.Type == config.BackendClaude || b.Type == config.BackendCodex) {
				return fmt.Errorf("backend %q: %s cannot act as worker; use a native or pi backend", name, b.Type)
			}
			if built[name] == nil {
				r, err := e.buildRunner(ctx, name, b, middleware)
				if err != nil {
					return err
				}
				built[name] = timeLimited{r, time.Duration(e.cfg.Limits.TurnTimeoutSeconds) * time.Second}
			}
			chains[role] = append(chains[role], built[name])
		}
	}
	e.chains = chains
	return nil
}

// timeLimited bounds each attempt, so that a hanging backend counts as a
// transient failure of that backend.
type timeLimited struct {
	agent.Runner
	limit time.Duration
}

func (t timeLimited) ExecuteTurn(ctx context.Context, req agent.TurnRequest) (*agent.TurnResult, agent.ErrorKind, error) {
	limited, cancel := context.WithTimeout(ctx, t.limit)
	defer cancel()
	res, kind, err := t.Runner.ExecuteTurn(limited, req)
	if err != nil && limited.Err() != nil && ctx.Err() == nil {
		return nil, agent.ErrTransient, fmt.Errorf("turn exceeded %s: %w", t.limit, err)
	}
	return res, kind, err
}

// session gives a turn its tools.
func (e *Engine) session(req agent.TurnRequest) (tools.Session, error) {
	return tools.Session{
		Round: req.Round, Role: req.Role, Label: req.Label, WorktreePath: req.WorktreePath, RunDir: e.runDir,
		AllowedTools: req.AllowedTools, ResultSchema: req.ResultSchema, AllowRepoCtx: req.AllowRepoCtx,
		Protection: e.protection(),
	}, nil
}

// task is one agent's assignment within a step.
type task struct {
	label  string
	role   string
	user   string
	schema map[string]any
	reset  func(context.Context) error // undoes a failed attempt; nil for read-only roles
}

// runAgent works on t until the agent submits a result. Test requests and
// questions end a turn; the agent continues in a new turn with their outcome.
// Everything needed to continue later is in the state before anything waits.
func (e *Engine) runAgent(ctx context.Context, t task) (json.RawMessage, error) {
	allowed, err := tools.ForRole(t.role)
	if err != nil {
		return nil, err
	}
	reset := t.reset
	if reset == nil {
		reset = func(context.Context) error { return nil }
	}
	backoff := make([]time.Duration, len(e.cfg.Limits.BackoffSeconds))
	for i, s := range e.cfg.Limits.BackoffSeconds {
		backoff[i] = time.Duration(s) * time.Second
	}
	runner, err := agent.NewFallbackRunner(e.chains[t.role], backoff, reset, func(ev agent.SwitchEvent) error {
		e.logf("%s: %s -> %s (%s)", t.label, ev.From, ev.To, ev.Kind)
		_, err := e.ledger.Append(memory.FallbackDecision(ev))
		return err
	})
	if err != nil {
		return nil, err
	}

	p := e.progress(t)
	for {
		if p.Result != nil {
			return p.Result, nil
		}
		if p.Question != nil {
			return nil, &pause{WaitingHumanAnswer, t.label + " asks: " + p.Question.Question}
		}
		system, err := e.systemPrompt(t.role)
		if err != nil {
			return nil, err
		}
		canTest := p.Tests < e.cfg.Limits.MaxTestRequests
		e.logf("%s: turn starts (round %d)", t.label, e.st.Round)
		res, kind, err := runner.ExecuteTurn(ctx, agent.TurnRequest{
			RunID: e.st.RunID, Round: e.st.Round, Role: t.role, Label: t.label, WorktreePath: e.st.Worktree.Path,
			SystemPrompt: system,
			UserMessage:  fmt.Sprintf("Agent: %s, round %d\n\n%s%s", t.label, e.st.Round, t.user, strings.Join(p.Notes, "")),
			AllowedTools: slices.DeleteFunc(slices.Clone(allowed), func(n string) bool { return n == tools.RequestTest && !canTest }),
			ResultSchema: t.schema, AllowRepoCtx: e.spec.AllowRepoContext,
		})
		switch {
		case errors.Is(err, agent.ErrChainExhausted):
			return nil, &pause{PausedQuota, t.label + ": " + err.Error()}
		case err != nil:
			return nil, fmt.Errorf("%s: %s: %w", t.label, kind, err)
		}

		commit := ""
		if t.role == agent.RoleWorker {
			if commit, err = e.st.Worktree.Snapshot(ctx, fmt.Sprintf("synklor: round %d, not verified", e.st.Round)); err != nil {
				return nil, err
			}
		}
		err = e.update(func() {
			p.Backend = res.BackendUsed
			if commit != "" { // a repeated turn starts from here
				e.st.TurnStart = commit
			}
			switch {
			case res.AskHuman != nil:
				p.Question = res.AskHuman
			case res.TestRequest != nil:
				p.Tests++
				p.Notes = append(p.Notes, section("You requested a test of "+res.TestRequest.TargetPackage,
					"Continue from the current state of the files. If no report follows, the test did not run."))
			default:
				p.Result = res.SubmittedJSON
				for _, d := range res.ImplicitDecisions {
					e.st.Implicit = append(e.st.Implicit, fmt.Sprintf("%s (round %d): %s", t.label, e.st.Round, d))
				}
			}
		})
		if err != nil {
			return nil, err
		}
		if res.TestRequest != nil {
			report, err := e.requestedTest(ctx, t, *res.TestRequest, p.Tests)
			if err != nil {
				return nil, err
			}
			if err := e.update(func() { p.Notes = append(p.Notes, report) }); err != nil {
				return nil, err
			}
		}
	}
}

func (e *Engine) progress(t task) *Progress {
	e.mu.Lock()
	defer e.mu.Unlock()
	p := e.st.Agents[t.label]
	if p == nil {
		p = &Progress{Role: t.role}
		if e.st.Agents == nil {
			e.st.Agents = map[string]*Progress{}
		}
		e.st.Agents[t.label] = p
	}
	return p
}

// update changes the state and persists it. Parallel reviewers share it.
func (e *Engine) update(change func()) error {
	e.mu.Lock()
	defer e.mu.Unlock()
	change()
	return e.st.save(e.runDir)
}

// systemPrompt puts active-context.md behind the role prompt. It is compiled for
// every turn, so a decision reaches the agents at once.
func (e *Engine) systemPrompt(role string) (string, error) {
	prompt := rolePrompts[role] + "\n\n" + commonPrompt
	if !e.spec.Harness.ActiveContext || role == agent.RolePlanner {
		return prompt, nil
	}
	e.mu.Lock()
	defer e.mu.Unlock()
	active, err := memory.WriteActiveContext(e.runDir, e.cfg.Limits.ActiveContextBytes)
	return prompt + "\n\n" + active, err
}

// assignment repeats the goal in the user message when active-context.md, which
// otherwise carries it, is switched off.
func (e *Engine) assignment() string {
	if e.spec.Harness.ActiveContext {
		return ""
	}
	var criteria strings.Builder
	for i, c := range e.spec.AcceptanceCriteria {
		fmt.Fprintf(&criteria, "%d. %s\n", i+1, c)
	}
	return section("Goal", e.spec.Goal) + section("Acceptance criteria", criteria.String())
}

// requestedTest runs the tester for an agent. A worker's change passes the gate
// first: a weakened checker or an unapproved package must not run at all.
func (e *Engine) requestedTest(ctx context.Context, t task, spec agent.TestSpec, n int) (string, error) {
	if t.role == agent.RoleWorker {
		if err := e.gate(ctx); err != nil {
			return "", err
		}
	}
	rep, err := e.test(ctx, spec, fmt.Sprintf("test-round-%d-%s-%d.log", e.st.Round, t.label, n))
	if err != nil {
		return "", err
	}
	facts, err := rep.ForModel()
	return section("Test report", facts), err
}

// summarize adds the optional explanation to a failed report. It is a comfort,
// so its failure is noted in the report instead of stopping the run.
func (e *Engine) summarize(ctx context.Context, rep *tester.Report) {
	err := rep.Summarize(ctx, func(ctx context.Context, system, user string, schema map[string]any) ([]byte, error) {
		var last error
		for _, r := range e.chains[agent.RoleSummarizer] {
			res, _, err := r.ExecuteTurn(ctx, agent.TurnRequest{
				RunID: e.st.RunID, Round: e.st.Round, Role: agent.RoleSummarizer, Label: "summarizer", WorktreePath: e.st.Worktree.Path,
				SystemPrompt: system, UserMessage: user, AllowedTools: []string{tools.SubmitResult}, ResultSchema: schema,
			})
			if err == nil {
				return res.SubmittedJSON, nil
			}
			last = err
		}
		return nil, last
	})
	if err != nil {
		rep.Summary = "(no summary: " + err.Error() + ")"
	}
}
