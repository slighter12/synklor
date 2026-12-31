package agent

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"regexp"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"
)

// ErrChainExhausted reports that every backend of a fallback chain ran out of
// quota or credentials.
var ErrChainExhausted = errors.New("all backends of the fallback chain are exhausted")

// SwitchEvent describes a move to the next backend.
type SwitchEvent struct {
	Role   string
	Round  int
	From   string
	To     string
	Kind   ErrorKind
	Reason string
}

// FallbackRunner runs a turn on the first backend of a chain that can complete
// it. It only ever restarts whole turns; a running agent loop keeps its backend.
type FallbackRunner struct {
	chain   []Runner
	backoff []time.Duration
	reset   func(ctx context.Context) error
	record  func(SwitchEvent) error
}

// NewFallbackRunner builds a chain. backoff holds the wait before each in-place
// retry of a transient error. reset undoes the partial work of a failed attempt
// before the turn is run again. record persists a switch before it happens.
func NewFallbackRunner(chain []Runner, backoff []time.Duration, reset func(context.Context) error, record func(SwitchEvent) error) (*FallbackRunner, error) {
	if len(chain) == 0 {
		return nil, errors.New("fallback: at least one backend is required")
	}
	if reset == nil || record == nil {
		return nil, errors.New("fallback: reset and record are required")
	}
	return &FallbackRunner{chain: chain, backoff: backoff, reset: reset, record: record}, nil
}

// Name lists the chain.
func (f *FallbackRunner) Name() string {
	names := make([]string, len(f.chain))
	for i, r := range f.chain {
		names[i] = r.Name()
	}
	return strings.Join(names, ">")
}

// ExecuteTurn implements Runner.
func (f *FallbackRunner) ExecuteTurn(ctx context.Context, req TurnRequest) (*TurnResult, ErrorKind, error) {
	var failures []error
	for i, r := range f.chain {
		res, kind, err := f.attempt(ctx, r, req)
		if err == nil {
			return res, ErrNone, nil
		}
		err = fmt.Errorf("%s: %w", r.Name(), err)
		if ctx.Err() != nil || (kind != ErrQuotaExhausted && kind != ErrAuthExpired) {
			return nil, kind, err
		}
		failures = append(failures, err)
		if i+1 == len(f.chain) {
			return nil, kind, errors.Join(append([]error{ErrChainExhausted}, failures...)...)
		}
		ev := SwitchEvent{Role: req.Role, Round: req.Round, From: r.Name(), To: f.chain[i+1].Name(), Kind: kind, Reason: err.Error()}
		if err := f.record(ev); err != nil {
			return nil, ErrFatal, fmt.Errorf("record fallback: %w", err)
		}
		if err := f.reset(ctx); err != nil {
			return nil, ErrFatal, fmt.Errorf("reset turn: %w", err)
		}
	}
	panic("unreachable")
}

// attempt runs the turn on one backend, including the retries that stay on it.
func (f *FallbackRunner) attempt(ctx context.Context, r Runner, req TurnRequest) (*TurnResult, ErrorKind, error) {
	transient, condensed, corrected := 0, false, false
	for {
		res, kind, err := r.ExecuteTurn(ctx, req)
		if err == nil {
			return res, ErrNone, nil
		}
		if ctx.Err() != nil {
			return nil, kind, err
		}
		switch {
		case kind == ErrTransient && transient < len(f.backoff):
			timer := time.NewTimer(f.backoff[transient])
			select {
			case <-ctx.Done():
				timer.Stop()
				return nil, kind, errors.Join(err, ctx.Err())
			case <-timer.C:
			}
			transient++
		case kind == ErrContextTooLong && !condensed:
			req.UserMessage = condense(req.UserMessage)
			condensed = true
		case kind == ErrSchemaInvalid && !corrected:
			req.UserMessage += "\n\nYour previous attempt was discarded: " + err.Error()
			corrected = true
		default:
			return nil, kind, err
		}
		if err := f.reset(ctx); err != nil {
			return nil, ErrFatal, fmt.Errorf("reset turn: %w", err)
		}
	}
}

// condense keeps the first and last quarter of an oversized message. The task
// itself is in the system prompt and is never shortened.
func condense(s string) string {
	quarter := len(s) / 4
	head, tail := quarter, len(s)-quarter
	for head > 0 && !utf8.RuneStart(s[head]) {
		head--
	}
	for tail < len(s) && !utf8.RuneStart(s[tail]) {
		tail++
	}
	return fmt.Sprintf("%s\n\n[... %d bytes removed because the prompt was too long; use the tools to read what you need ...]\n\n%s", s[:head], tail-head, s[tail:])
}

// ClassifyHTTP maps an API error response to an ErrorKind.
func ClassifyHTTP(status int, message string) ErrorKind {
	switch {
	case status == http.StatusTooManyRequests, status == http.StatusPaymentRequired:
		return ErrQuotaExhausted
	case status == http.StatusUnauthorized, status == http.StatusForbidden:
		return ErrAuthExpired
	case status == http.StatusRequestEntityTooLarge:
		return ErrContextTooLong
	case status == http.StatusRequestTimeout, status >= 500:
		return ErrTransient
	case status == http.StatusBadRequest && contextOverflow.MatchString(message):
		return ErrContextTooLong
	}
	return ErrFatal
}

var (
	httpStatus      = regexp.MustCompile(`(?i)(?:^|status:? |error:? |\()([45]\d\d)\b`)
	contextOverflow = regexp.MustCompile(`(?i)prompt is too long|context.?(length|window)|maximum context|too many tokens`)
	quotaMessage    = regexp.MustCompile(`(?i)quota|rate.?limit|usage limit|hit your .*limit|too many requests|billing|credit balance`)
	authMessage     = regexp.MustCompile(`(?i)unauthori[sz]ed|authenticat|invalid.*api key|api key.*(invalid|not found|missing)|no api key|not logged in|token.*expired|expired.*token|/login`)
	networkMessage  = regexp.MustCompile(`(?i)overloaded|timed? ?out|econnre|enotfound|eai_again|socket hang up|fetch failed|connection (error|reset|refused)|network error|stream disconnected|bad gateway|service unavailable`)
)

// ClassifyText maps the error text of an external CLI to an ErrorKind. A status
// code in the text wins over keywords.
func ClassifyText(msg string) ErrorKind {
	if m := httpStatus.FindStringSubmatch(msg); m != nil {
		if status, err := strconv.Atoi(m[1]); err == nil {
			return ClassifyHTTP(status, msg)
		}
	}
	switch {
	case contextOverflow.MatchString(msg):
		return ErrContextTooLong
	case quotaMessage.MatchString(msg):
		return ErrQuotaExhausted
	case authMessage.MatchString(msg):
		return ErrAuthExpired
	case networkMessage.MatchString(msg):
		return ErrTransient
	}
	return ErrFatal
}
