package agent

import (
	"context"
	"errors"
	"reflect"
	"strings"
	"testing"
	"time"
	"unicode/utf8"
)

type step struct {
	kind ErrorKind
	err  error
}

// scripted fails with each step in turn and then succeeds.
type scripted struct {
	name  string
	steps []step
	seen  []TurnRequest
}

func (s *scripted) Name() string { return s.name }

func (s *scripted) ExecuteTurn(_ context.Context, req TurnRequest) (*TurnResult, ErrorKind, error) {
	s.seen = append(s.seen, req)
	if n := len(s.seen); n <= len(s.steps) {
		return nil, s.steps[n-1].kind, s.steps[n-1].err
	}
	return &TurnResult{BackendUsed: s.name}, ErrNone, nil
}

func fails(kinds ...ErrorKind) []step {
	var out []step
	for _, k := range kinds {
		out = append(out, step{k, errors.New("boom " + string(k))})
	}
	return out
}

func TestFallback(t *testing.T) {
	forever := fails(ErrTransient, ErrTransient, ErrTransient, ErrTransient, ErrTransient)
	for name, tc := range map[string]struct {
		a, b         []step
		wantBackend  string
		wantKind     ErrorKind
		wantA, wantB int
		wantEvents   int
		wantResets   int
	}{
		"first works":               {nil, nil, "a", ErrNone, 1, 0, 0, 0},
		"quota switches":            {fails(ErrQuotaExhausted), nil, "b", ErrNone, 1, 1, 1, 1},
		"auth switches":             {fails(ErrAuthExpired), nil, "b", ErrNone, 1, 1, 1, 1},
		"transient stays":           {fails(ErrTransient, ErrTransient), nil, "a", ErrNone, 3, 0, 0, 2},
		"transient gives up":        {forever, nil, "", ErrTransient, 3, 0, 0, 2},
		"overflow condenses once":   {fails(ErrContextTooLong), nil, "a", ErrNone, 2, 0, 0, 1},
		"overflow twice fails":      {fails(ErrContextTooLong, ErrContextTooLong), nil, "", ErrContextTooLong, 2, 0, 0, 1},
		"schema corrected once":     {fails(ErrSchemaInvalid), nil, "a", ErrNone, 2, 0, 0, 1},
		"schema twice fails":        {fails(ErrSchemaInvalid, ErrSchemaInvalid), nil, "", ErrSchemaInvalid, 2, 0, 0, 1},
		"fatal never switches":      {fails(ErrFatal), nil, "", ErrFatal, 1, 0, 0, 0},
		"all exhausted":             {fails(ErrQuotaExhausted), fails(ErrAuthExpired), "", ErrAuthExpired, 1, 1, 1, 1},
		"quota after transient":     {fails(ErrTransient, ErrQuotaExhausted), nil, "b", ErrNone, 2, 1, 1, 2},
		"second backend may retry":  {fails(ErrQuotaExhausted), fails(ErrTransient), "b", ErrNone, 1, 2, 1, 2},
		"second backend fatal ends": {fails(ErrQuotaExhausted), fails(ErrFatal), "", ErrFatal, 1, 1, 1, 1},
	} {
		t.Run(name, func(t *testing.T) {
			a, b := &scripted{name: "a", steps: tc.a}, &scripted{name: "b", steps: tc.b}
			var events []SwitchEvent
			resets := 0
			f, err := NewFallbackRunner([]Runner{a, b}, []time.Duration{0, 0},
				func(context.Context) error { resets++; return nil },
				func(ev SwitchEvent) error { events = append(events, ev); return nil })
			if err != nil {
				t.Fatal(err)
			}
			req := TurnRequest{Role: RoleWorker, Round: 3, UserMessage: strings.Repeat("訊息", 101) + "ab"}
			res, kind, err := f.ExecuteTurn(context.Background(), req)
			if (err == nil) != (tc.wantBackend != "") || kind != tc.wantKind {
				t.Fatalf("kind = %q, err = %v", kind, err)
			}
			if err == nil && res.BackendUsed != tc.wantBackend {
				t.Errorf("backend = %s, want %s", res.BackendUsed, tc.wantBackend)
			}
			if len(a.seen) != tc.wantA || len(b.seen) != tc.wantB || len(events) != tc.wantEvents || resets != tc.wantResets {
				t.Errorf("a=%d b=%d events=%d resets=%d, want %d %d %d %d", len(a.seen), len(b.seen), len(events), resets, tc.wantA, tc.wantB, tc.wantEvents, tc.wantResets)
			}
			if len(events) > 0 && (events[0].From != "a" || events[0].To != "b" || events[0].Role != RoleWorker || events[0].Round != 3) {
				t.Errorf("event = %+v", events[0])
			}
			// A new backend starts from the original request.
			if len(b.seen) > 0 && !reflect.DeepEqual(b.seen[0], req) {
				t.Error("the second backend received an altered request")
			}
			if name == "all exhausted" != errors.Is(err, ErrChainExhausted) {
				t.Errorf("err = %v", err)
			}
			if name == "overflow condenses once" && (len(a.seen[1].UserMessage) >= len(req.UserMessage) || !utf8.ValidString(a.seen[1].UserMessage)) {
				t.Errorf("message was not condensed: %q", a.seen[1].UserMessage)
			}
			if name == "schema corrected once" && !strings.Contains(a.seen[1].UserMessage, "boom") {
				t.Error("the schema error was not fed back")
			}
		})
	}
}

func TestFallbackStopsWhenItCannotRecordOrReset(t *testing.T) {
	ok := func(context.Context) error { return nil }
	for name, tc := range map[string]struct {
		reset  func(context.Context) error
		record func(SwitchEvent) error
	}{
		"record": {ok, func(SwitchEvent) error { return errors.New("disk full") }},
		"reset":  {func(context.Context) error { return errors.New("git failed") }, func(SwitchEvent) error { return nil }},
	} {
		b := &scripted{name: "b"}
		f, err := NewFallbackRunner([]Runner{&scripted{name: "a", steps: fails(ErrQuotaExhausted)}, b}, nil, tc.reset, tc.record)
		if err != nil {
			t.Fatal(err)
		}
		if _, kind, err := f.ExecuteTurn(context.Background(), TurnRequest{}); err == nil || kind != ErrFatal || len(b.seen) != 0 {
			t.Errorf("%s: kind = %q, err = %v, second backend ran %d times", name, kind, err, len(b.seen))
		}
	}
	if _, err := NewFallbackRunner(nil, nil, ok, func(SwitchEvent) error { return nil }); err == nil {
		t.Error("empty chain accepted")
	}
}

func TestFallbackCancelDuringBackoff(t *testing.T) {
	a := &scripted{name: "a", steps: fails(ErrTransient)}
	f, err := NewFallbackRunner([]Runner{a}, []time.Duration{time.Hour}, func(context.Context) error { return nil }, func(SwitchEvent) error { return nil })
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Millisecond)
	defer cancel()
	if _, _, err := f.ExecuteTurn(ctx, TurnRequest{}); !errors.Is(err, context.DeadlineExceeded) || len(a.seen) != 1 {
		t.Fatalf("err = %v after %d attempts", err, len(a.seen))
	}
}

func TestClassify(t *testing.T) {
	// Texts marked "real" were captured from the CLIs or their fake API runs.
	for text, want := range map[string]ErrorKind{
		`error: 429 {"type":"error","error":{"type":"rate_limit_error","message":"mock"}}`:                        ErrQuotaExhausted, // real, pi 1.12.0
		`error: Quota exceeded. Check your plan and billing details.`:                                             ErrQuotaExhausted, // real, codex 0.180.0
		`error: unexpected status 401 Unauthorized: insufficient_quota, url: http://127.0.0.1:18083/v1/responses`: ErrAuthExpired,    // real, codex 0.180.0
		`Not logged in · Please run /login`:                                                                       ErrAuthExpired,    // real, claude 2.1.358
		`API Error: Request rejected (429) · slow down`:                                                           ErrQuotaExhausted, // real, claude 2.1.358
		`You've hit your usage limit`:                                                                             ErrQuotaExhausted,
		`error: 529 overloaded_error`:                                                                             ErrTransient,
		`fetch failed: ECONNREFUSED`:                                                                              ErrTransient,
		`error: 400 prompt is too long: 250000 tokens`:                                                            ErrContextTooLong,
		`Model "nope/zzz" not found. Use --list-models`:                                                           ErrFatal, // real, pi 1.12.0
		`error: 400 invalid_request_error: max_tokens is required`:                                                ErrFatal,
		``: ErrFatal,
	} {
		if got := ClassifyText(text); got != want {
			t.Errorf("ClassifyText(%q) = %q, want %q", text, got, want)
		}
	}
	for status, want := range map[int]ErrorKind{429: ErrQuotaExhausted, 402: ErrQuotaExhausted, 401: ErrAuthExpired, 403: ErrAuthExpired, 413: ErrContextTooLong, 408: ErrTransient, 500: ErrTransient, 502: ErrTransient, 503: ErrTransient, 529: ErrTransient, 404: ErrFatal, 400: ErrFatal} {
		if got := ClassifyHTTP(status, "x"); got != want {
			t.Errorf("ClassifyHTTP(%d) = %q, want %q", status, got, want)
		}
	}
}
