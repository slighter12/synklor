package native

import (
	"context"
	"errors"
	"fmt"

	"github.com/slighter12/synklor/internal/agent"
	"github.com/slighter12/synklor/internal/tools"
)

// Config describes one API backend. Every field except Effort is required;
// APIVersion only for the anthropic wire format.
type Config struct {
	Name       string
	API        string
	BaseURL    string
	Model      string
	APIKeyEnv  string // name of the variable holding the key, never the key itself
	APIVersion string // anthropic-version header
	Effort     string // passed through to the provider
	MaxTokens  int    // output limit per response
	MaxSteps   int    // model calls per turn
	Middleware bool   // remind the model when few steps are left
}

// SessionFunc supplies the tool session for a turn.
type SessionFunc func(agent.TurnRequest) (tools.Session, error)

// Agent is the native ReAct loop (track 1).
type Agent struct {
	cfg     Config
	session SessionFunc
}

// New validates cfg.
func New(cfg Config, session SessionFunc) (*Agent, error) {
	for name, v := range map[string]string{"name": cfg.Name, "model": cfg.Model, "api_key_env": cfg.APIKeyEnv} {
		if v == "" {
			return nil, fmt.Errorf("native backend %q: %s is required", cfg.Name, name)
		}
	}
	if cfg.API != APIAnthropic && cfg.API != APIOpenAI {
		return nil, fmt.Errorf("native backend %q: api must be %q or %q", cfg.Name, APIAnthropic, APIOpenAI)
	}
	if cfg.API == APIAnthropic && cfg.APIVersion == "" {
		return nil, fmt.Errorf("native backend %q: api_version is required for the anthropic api", cfg.Name)
	}
	if err := checkBaseURL(cfg.BaseURL); err != nil {
		return nil, fmt.Errorf("native backend %q: %w", cfg.Name, err)
	}
	if cfg.MaxTokens <= 0 || cfg.MaxSteps <= 0 {
		return nil, fmt.Errorf("native backend %q: max_tokens and max_steps must be positive", cfg.Name)
	}
	if session == nil {
		return nil, errors.New("native backend: session function is required")
	}
	return &Agent{cfg: cfg, session: session}, nil
}

// Name implements agent.Runner.
func (a *Agent) Name() string { return a.cfg.Name }

const (
	maxNudges = 2
	lowSteps  = 3
)

// ExecuteTurn implements agent.Runner.
func (a *Agent) ExecuteTurn(ctx context.Context, req agent.TurnRequest) (res *agent.TurnResult, kind agent.ErrorKind, err error) {
	key, err := a.cfg.apiKey()
	if err != nil {
		return nil, agent.ErrAuthExpired, err
	}
	s, err := a.session(req)
	if err != nil {
		return nil, agent.ErrFatal, err
	}
	box, err := tools.Open(s)
	if err != nil {
		return nil, agent.ErrFatal, err
	}
	defer func() {
		if closeErr := box.Close(); closeErr != nil {
			res, kind, err = nil, agent.ErrFatal, errors.Join(err, closeErr)
		}
	}()
	conv, err := newConversation(a.cfg, key, req.SystemPrompt, req.UserMessage, box.Definitions())
	if err != nil {
		return nil, agent.ErrFatal, err
	}

	total, nudges := 0, 0
	for step := 1; step <= a.cfg.MaxSteps; step++ {
		calls, tokens, err := conv.next(ctx)
		total += tokens
		if err != nil {
			var api *apiError
			if errors.As(err, &api) {
				return nil, api.kind, err
			}
			return nil, agent.ErrFatal, err
		}
		if len(calls) == 0 {
			if nudges++; nudges > maxNudges {
				break
			}
			conv.addUser("Nothing was submitted. Finish by calling the submit_result tool.")
			continue
		}
		results := make([]toolResult, 0, len(calls))
		for _, c := range calls {
			reply, err := box.Call(c.name, c.args)
			if err != nil {
				return nil, agent.ErrFatal, err
			}
			results = append(results, toolResult{id: c.id, reply: reply})
			if reply.Done {
				res, err := box.Outcome().TurnResult(s, a.cfg.Name, total)
				if err != nil {
					return nil, agent.ErrFatal, err
				}
				return res, agent.ErrNone, nil
			}
		}
		note := ""
		if left := a.cfg.MaxSteps - step; a.cfg.Middleware && left <= lowSteps && left > 0 {
			note = fmt.Sprintf("Harness note: %d steps left in this turn, including the one that calls submit_result.", left)
		}
		conv.addResults(results, note)
	}
	return nil, agent.ErrSchemaInvalid, fmt.Errorf("no result was submitted within %d steps", a.cfg.MaxSteps)
}
