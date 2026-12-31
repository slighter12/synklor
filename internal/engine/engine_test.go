package engine

import (
	"context"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/slighter12/synklor/internal/memory"
)

func TestReviewRunsCouncilInParallel(t *testing.T) {
	t.Parallel()
	var arrived sync.WaitGroup
	arrived.Add(2)
	w := newWorld(t, map[string]string{"a.go": "package m\n"}, func(a ask) say {
		if a.label == synthesizer {
			return synthesis(approve)
		}
		arrived.Done()
		both := make(chan struct{})
		go func() { arrived.Wait(); close(both) }()
		select {
		case <-both: // both reviewers are waiting for an answer at once
		case <-time.After(10 * time.Second):
			t.Error("the reviewers do not run in parallel")
		}
		return submit(map[string]any{"verdict": approve, "summary": "fine", "findings": []any{}, "implicit_decisions": []string{"assumed Linux"}})
	})
	head := w.git("rev-parse", "HEAD")
	st := w.resume(w.begin(memory.ModeReview), Decision{}, Completed)

	a := w.lastAsk("reviewer-bugs")
	for _, want := range []string{"reach the GOAL", "it WORKS"} {
		if !strings.Contains(a.system, want) || strings.Contains(a.user, want) {
			t.Errorf("%q must be in the active context only", want)
		}
	}
	if u := w.lastAsk(synthesizer).user; !strings.Contains(u, "Review by reviewer-bugs") || !strings.Contains(u, "Review by reviewer-security") {
		t.Error("the critic did not see all reviews")
	}
	dir, err := FindRun(w.stateDir, st.RunID)
	if err != nil {
		t.Fatal(err)
	}
	if b, err := os.ReadFile(filepath.Join(dir, "report.md")); err != nil || !strings.Contains(string(b), "assumed Linux") {
		t.Errorf("report = %s, %v", b, err)
	}
	if _, err := os.Stat(st.Worktree.Path); !os.IsNotExist(err) {
		t.Error("the worktree was not removed")
	}
	if w.git("branch", "--list", "synklor/*") != "" || w.git("rev-parse", "HEAD") != head || w.git("status", "--porcelain") != "" {
		t.Error("a review left traces in the repository")
	}
}

func TestHarnessComponentsCanBeRemoved(t *testing.T) {
	t.Parallel()
	w := newWorld(t, map[string]string{}, func(ask) say { return review(approve) })
	w.set("harness", "council", false)
	w.set("harness", "active_context", false)
	st := w.resume(w.begin(memory.ModeReview), Decision{}, Completed)
	a := w.lastAsk("reviewer-general")
	if len(w.asks) != 1 || strings.Contains(a.system, "Active context") || !strings.Contains(a.user, "reach the GOAL") || !strings.Contains(a.user, "it WORKS") {
		t.Errorf("%d requests, last %+v", len(w.asks), a)
	}
	dir, err := FindRun(w.stateDir, st.RunID)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Join(dir, "active-context.md")); !os.IsNotExist(err) {
		t.Error("active-context.md was written although it is switched off")
	}
}

func TestImplementClosedLoop(t *testing.T) {
	t.Parallel()
	good, bad := results("TestA", "TestB"), results("TestA", "!TestB")
	w := newWorld(t, map[string]string{}, func(a ask) say {
		switch a.label {
		case "planner":
			return submit(map[string]any{"acceptance_criteria": []string{"planned criterion"}})
		case synthesizer:
			return synthesis(approve)
		case "critic":
			if a.round == 3 {
				return critic(approve, false) // approval without the criterion does not count
			}
			return critic(approve, true)
		case "worker":
			switch {
			case a.call > 0:
				return submit(map[string]any{"summary": "done"})
			case a.round == 2: // breaks a test
				return patch(create("new.txt", "v1"), replace("results.jsonl", good, bad))
			case a.round == 3:
				return patch(replace("results.jsonl", bad, good))
			}
			return patch(replace("new.txt", "v1", "v2"))
		}
		return review(approve)
	})
	st := w.beginPlanned(memory.ModeImplement)
	st = w.resume(st, Decision{}, Completed)

	if st.WorkerRounds != 3 || w.count("critic") != 2 {
		t.Errorf("%d rounds, %d critic turns; a red round must not reach the critic", st.WorkerRounds, w.count("critic"))
	}
	var third string
	for _, a := range w.asks {
		if a.label == "worker" && a.round == 3 && a.call == 0 {
			third = a.user
		}
	}
	if !strings.Contains(third, `"failed_tests":["m.TestB"]`) {
		t.Error("the failure was not reported to the worker")
	}
	if !strings.Contains(w.lastAsk("worker").user, "did not accept") || !strings.Contains(w.lastAsk("critic").user, "+v2") {
		t.Error("the critic's feedback or the diff is missing")
	}
	if got := w.git("show", st.Worktree.Branch+":new.txt"); got != "v2" {
		t.Errorf("branch holds %q", got)
	}
	if st.HighWater == nil || st.HighWater.Round != 4 || st.HighWater.PassRate != 1 {
		t.Errorf("high water = %+v", st.HighWater)
	}
	if w.git("status", "--porcelain") != "" {
		t.Error("the source checkout was touched")
	}
}

// beginPlanned starts without criteria, so the planner has to propose them.
func (w *world) beginPlanned(mode memory.Mode) *State {
	w.t.Helper()
	st := w.beginWith(mode, nil)
	dir, err := FindRun(w.stateDir, st.RunID)
	if err != nil {
		w.t.Fatal(err)
	}
	spec, err := memory.LoadSpec(dir)
	if err != nil || !slices.Equal(spec.AcceptanceCriteria, []string{"planned criterion"}) {
		w.t.Fatalf("spec = %+v, %v", spec, err)
	}
	return st
}

func TestSpecApproval(t *testing.T) {
	t.Parallel()
	w := newWorld(t, map[string]string{}, func(a ask) say {
		if a.label == synthesizer {
			return synthesis(approve)
		}
		return review(approve)
	})
	st := w.begin(memory.ModeReview)
	dir, err := FindRun(w.stateDir, st.RunID)
	if err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(dir, "spec.json")
	original, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	edit := func(old, new string) {
		if err := os.WriteFile(path, []byte(strings.Replace(string(original), old, new, 1)), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	w.refuse(st, Decision{Message: "looks good"})
	for old, new := range map[string]string{`"it WORKS"`: ``, `"a"`: `"nope"`, `"council": true,`: ``, `"mode": "review"`: `"mode": "implement"`} {
		edit(old, new)
		w.refuse(st, Decision{})
		if locked, err := memory.SpecLocked(dir); err != nil || locked {
			t.Fatalf("a broken spec was locked (%v)", err)
		}
	}
	edit("it WORKS", "it was EDITED")
	st = w.on(st, Ready, func(e *Engine) error { return e.Approve(context.Background(), Decision{}) })
	if len(w.asks) != 0 {
		t.Error("approve already started the council")
	}
	st = w.resume(st, Decision{}, Completed)
	if !strings.Contains(w.lastAsk("reviewer-bugs").system, "it was EDITED") {
		t.Error("the human's edit was ignored")
	}
	if len(w.decisions(st, memory.CatHumanApproval)) != 1 {
		t.Error("the approval is not in the ledger")
	}
	w.refuse(st, Decision{})
}

// implement returns a script with a cooperative council and critic.
func implement(worker func(ask) say) func(ask) say {
	return func(a ask) say {
		switch a.label {
		case "worker":
			return worker(a)
		case "critic":
			return critic(approve, true)
		case synthesizer:
			return synthesis(approve)
		}
		return review(approve)
	}
}

func done() say { return submit(map[string]any{"summary": "done"}) }

func TestCheckpoint2Dependencies(t *testing.T) {
	t.Parallel()
	const mod = "module m\n\ngo 1.24\n"
	script := implement(func(a ask) say {
		switch {
		case a.round == 2 && a.call == 0 && !strings.Contains(a.user, "You requested a test"):
			return patch(replace("go.mod", mod, mod+"\nrequire github.com/x/y v1.0.0\n\nrequire golang.org/x/sync v0.19.0\n"))
		case a.round == 2 && a.call == 1:
			return say{tool: "request_test", args: map[string]any{"target_package": "./..."}}
		case a.round == 3 && a.call == 0:
			return patch(create("own.txt", "no dependency"))
		}
		return done()
	})
	files := func() map[string]string { return map[string]string{"go.mod": mod} }

	w := newWorld(t, files(), script)
	w.set("tester", "trusted_packages", []string{"go:golang.org/x/*"})
	st := w.resume(w.begin(memory.ModeImplement), Decision{}, WaitingDepApproval)
	if len(st.PendingDep) != 1 || st.PendingDep[0].Key != "go:github.com/x/y@v1.0.0" || st.Step != stepWorker {
		t.Fatalf("pending = %+v at %s", st.PendingDep, st.Step)
	}
	if logs, err := filepath.Glob(filepath.Join(w.stateDir, "runs", "*", st.RunID, "logs", "test-round-2*")); err != nil || len(logs) != 0 {
		t.Errorf("the unapproved package was built: %v, %v", logs, err)
	}
	w.refuse(st, Decision{})
	w.refuse(st, Decision{ApproveDeps: []string{"github.com/x/y@v9.9.9"}})
	w.refuse(st, Decision{AllowScope: true})
	st = w.resume(st, Decision{ApproveDeps: []string{"github.com/x/y@v1.0.0"}}, Completed)
	if grants := w.decisions(st, memory.CatDependencyGrant); len(grants) != 2 {
		t.Errorf("grants = %+v", grants)
	}

	w = newWorld(t, files(), script)
	w.set("tester", "trusted_packages", []string{"go:golang.org/x/*"})
	st = w.resume(w.begin(memory.ModeImplement), Decision{}, WaitingDepApproval)
	st = w.resume(st, Decision{Message: "use the STDLIB"}, Completed)
	if !strings.Contains(w.lastAsk("worker").user, "use the STDLIB") || w.git("show", st.Worktree.Branch+":go.mod") != strings.TrimSpace(mod) {
		t.Error("the rejected round was not discarded")
	}
}

func TestCheckpoint3Questions(t *testing.T) {
	t.Parallel()
	w := newWorld(t, map[string]string{}, func(a ask) say {
		switch a.label {
		case "reviewer-bugs", "reviewer-security":
			if !strings.Contains(a.user, "The human answered: use POSTGRES") {
				return say{tool: "ask_human", args: map[string]any{"question": "Which database?", "options": []string{"sqlite", "postgres"}}}
			}
			return review(approve)
		case "worker":
			if a.call == 0 && !strings.Contains(a.user, "blue") {
				return patch(create("half.txt", "kept"))
			}
			if a.call == 1 {
				return say{tool: "ask_human", args: map[string]any{"question": "Which color?"}}
			}
			return done()
		}
		return implement(nil)(a)
	})
	st := w.resume(w.begin(memory.ModeImplement), Decision{}, WaitingHumanAnswer)
	w.refuse(st, Decision{})
	// One answer serves both reviewers; the worker asks later.
	st = w.resume(st, Decision{Message: "use POSTGRES"}, WaitingHumanAnswer)
	if !strings.Contains(w.lastAsk("worker").system, "use POSTGRES") {
		t.Error("the answer is not in the worker's active context")
	}
	if w.file(st, "half.txt") != "kept" {
		t.Error("work from before the question is gone")
	}
	st = w.resume(st, Decision{Message: "blue"}, Completed)
	if n := len(w.decisions(st, memory.CatHumanApproval)); n != 3 {
		t.Errorf("%d approvals in the ledger, want spec and two answers", n)
	}
}

func TestBreaker4AndRollback(t *testing.T) {
	t.Parallel()
	base := results("TestA", "TestB")
	good, worse := results("TestA", "TestB", "TestC"), results("TestA", "!TestB", "TestC")
	w := newWorld(t, map[string]string{}, func(a ask) say {
		if a.label == "critic" {
			return critic(map[bool]string{true: approve, false: reject}[a.round >= 4], a.round >= 4)
		}
		return implement(func(a ask) say {
			switch {
			case a.call > 0:
				return done()
			case a.round == 2:
				return patch(replace("results.jsonl", base, good))
			case a.round == 3:
				return patch(replace("results.jsonl", good, worse), create("junk.txt", "x"))
			}
			return patch(create("better.txt", "x"))
		})(a)
	})
	st := w.resume(w.begin(memory.ModeImplement), Decision{}, HaltedOscillation)
	if !strings.Contains(st.Reason, "pass rate fell from 100% to 67%") || !strings.Contains(st.Reason, "differ from it in 2 files") || st.HighWater.Round != 2 {
		t.Errorf("reason = %q, high water %+v", st.Reason, st.HighWater)
	}
	w.refuse(st, Decision{})
	e, err := Open(context.Background(), w.stateDir, st.RunID, testLog{t})
	if err != nil {
		t.Fatal(err)
	}
	e.st.HighWater.TreeHash = "something else"
	if err := e.Rollback(context.Background()); err == nil {
		t.Error("a version with another fingerprint was accepted")
	}
	w.closed(e, HaltedOscillation)
	st = w.on(st, Ready, func(e *Engine) error { return e.Rollback(context.Background()) })
	if w.file(st, "results.jsonl") != good {
		t.Error("the best version was not restored")
	}
	if _, err := os.Stat(filepath.Join(st.Worktree.Path, "junk.txt")); !os.IsNotExist(err) {
		t.Error("a file of the bad round survived")
	}
	st = w.resume(st, Decision{}, Completed)
	if !strings.Contains(w.lastAsk("worker").user, "reset to round 2") || w.git("ls-tree", "--name-only", st.Worktree.Branch, "better.txt") == "" {
		t.Error("the run did not continue from the rollback")
	}
}

func TestBreaker4Repetition(t *testing.T) {
	t.Parallel()
	base, bad := results("TestA", "TestB"), results("TestA", "!TestB")
	for name, tc := range map[string]struct {
		worker func(ask) say
		want   string
		again  Status // without a better idea the run stops again, but only after new work
	}{
		"same failure": {func(a ask) say {
			if a.call > 0 {
				return done()
			}
			if a.round == 2 {
				return patch(replace("results.jsonl", base, bad))
			}
			return patch(create("try"+string(rune('0'+a.round)), "x"))
		}, "same way twice", HaltedOscillation},
		"no change": {func(a ask) say {
			if a.round == 2 && a.call == 0 {
				return patch(create("x", "x"))
			}
			return done()
		}, "identical to those of round 2", HaltedOscillation},
		"back and forth": {func(a ask) say {
			switch {
			case a.call > 0:
				return done()
			case a.round == 2:
				return patch(create("x", "1"))
			case a.round == 3:
				return patch(replace("x", "1", "2"))
			}
			return patch(replace("x", "2", "1"))
		}, "identical to those of round 2", HaltedDeadlock},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			w := newWorld(t, map[string]string{}, func(a ask) say {
				if a.label == "critic" {
					return critic(reject, false)
				}
				return implement(tc.worker)(a)
			})
			st := w.resume(w.begin(memory.ModeImplement), Decision{}, HaltedOscillation)
			if !strings.Contains(st.Reason, tc.want) {
				t.Errorf("reason = %q", st.Reason)
			}
			before := w.count("worker")
			w.resume(st, Decision{Message: "try HARDER"}, tc.again)
			if w.count("worker") == before || !strings.Contains(w.lastAsk("worker").system, "try HARDER") {
				t.Error("the guidance did not reach a new round")
			}
		})
	}
}

func TestBreaker5Scope(t *testing.T) {
	t.Parallel()
	const skipping = "package m\n\nimport \"testing\"\n\nfunc TestNew(t *testing.T) { t.Skip() }\n"
	const baseTest = "package m\n"
	for name, tc := range map[string]struct {
		edit map[string]any
		want string
	}{
		"skip":         {create("new_test.go", skipping), "new_skip:new_test.go"},
		"size":         {create("big.txt", strings.Repeat("x\n", 300)), "scope_exceeded:diff"},
		"missing test": {replace("results.jsonl", results("TestA", "TestB"), results("TestA")), "missing_test:m.TestB"},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			start := func() (*world, *State) {
				w := newWorld(t, map[string]string{"old_test.go": baseTest}, implement(func(a ask) say {
					if a.round == 2 && a.call == 0 {
						return patch(tc.edit)
					}
					return done()
				}))
				st := w.resume(w.begin(memory.ModeImplement), Decision{}, HaltedScopeCreep)
				if len(st.Violations) != 1 || st.Violations[0].Key() != tc.want {
					t.Fatalf("violations = %+v", st.Violations)
				}
				return w, st
			}
			w, st := start()
			w.refuse(st, Decision{})
			w.refuse(st, Decision{AllowScope: true, Message: "both"})
			if w.count("critic") != 0 {
				t.Error("a violation reached the critic")
			}
			st = w.resume(st, Decision{AllowScope: true}, Completed)
			if len(w.decisions(st, memory.CatScopeConstraint)) != 1 {
				t.Error("the waiver is not in the ledger")
			}

			w, st = start()
			st = w.resume(st, Decision{Message: "do NOT"}, Completed)
			if diff := w.git("diff", "--stat", st.Worktree.BaseCommit, st.Worktree.Branch); diff != "" {
				t.Errorf("the discarded round is still there: %s", diff)
			}
		})
	}
	t.Run("base test", func(t *testing.T) {
		t.Parallel()
		var refusal string
		w := newWorld(t, map[string]string{"old_test.go": baseTest}, implement(func(a ask) say {
			if a.call == 0 {
				return patch(replace("old_test.go", baseTest, "package m // weakened\n"))
			}
			refusal = a.last
			return done()
		}))
		w.resume(w.begin(memory.ModeImplement), Decision{}, Completed)
		if !strings.Contains(refusal, "ERROR") || !strings.Contains(refusal, "acceptance test of the base commit") {
			t.Errorf("tool answered %q", refusal)
		}
	})
	t.Run("waiver covers only what was shown", func(t *testing.T) {
		t.Parallel()
		w := newWorld(t, map[string]string{}, implement(func(a ask) say {
			if a.call == 0 && !strings.Contains(a.user, "You requested a test") {
				return patch(create("big.txt", strings.Repeat("x\n", 300)), create("first_test.go", skipping))
			}
			if a.call == 1 {
				return say{tool: "request_test", args: map[string]any{"target_package": "."}}
			}
			if a.call == 0 {
				return patch(create("more.txt", "x\n"), create("new_test.go", skipping))
			}
			return done()
		}))
		st := w.resume(w.begin(memory.ModeImplement), Decision{}, HaltedScopeCreep)
		if len(st.Violations) != 2 {
			t.Errorf("violations = %+v", st.Violations)
		}
		st = w.resume(st, Decision{AllowScope: true}, HaltedScopeCreep)
		if len(st.Violations) != 2 || st.Violations[0].Key() != "new_skip:new_test.go" {
			t.Errorf("violations = %+v", st.Violations)
		}
	})
}

func TestBreaker6CouncilDeadlock(t *testing.T) {
	t.Parallel()
	script := func(a ask) say {
		switch a.label {
		case "reviewer-bugs":
			return review(approve)
		case "reviewer-security":
			return review(reject)
		}
		if strings.Contains(a.user, "take the SAFE way") {
			return synthesis(reject, map[string]any{"topic": "caching", "resolved": true, "resolution": "no cache"})
		}
		return synthesis(approve, map[string]any{"topic": "caching", "resolved": false, "resolution": ""})
	}
	w := newWorld(t, map[string]string{}, script)
	w.set("limits", "max_council_rounds", 2)
	st := w.resume(w.begin(memory.ModeReview), Decision{}, HaltedDeadlock)
	if !strings.Contains(st.Reason, "split 1 to 1 on: caching") || st.CouncilRounds != 2 || !strings.Contains(w.lastAsk("reviewer-bugs").user, "council was split") {
		t.Errorf("reason = %q after %d councils", st.Reason, st.CouncilRounds)
	}
	w.refuse(st, Decision{})
	reviews := w.count("reviewer-bugs")
	st = w.resume(st, Decision{Message: "take the SAFE way"}, Completed)
	if st.Plan.Verdict != reject || w.count("reviewer-bugs") != reviews {
		t.Errorf("verdict = %s; reviewers ran again: %t", st.Plan.Verdict, w.count("reviewer-bugs") != reviews)
	}
	if n := len(w.decisions(st, memory.CatCouncilRuling)); n != 2 {
		t.Errorf("%d rulings in the ledger", n)
	}
}

func TestBreaker6MaxRounds(t *testing.T) {
	t.Parallel()
	w := newWorld(t, map[string]string{}, func(a ask) say {
		if a.label == "critic" {
			return critic(map[bool]string{true: approve, false: reject}[a.round > 3], a.round > 3)
		}
		return implement(func(a ask) say {
			if a.call == 0 {
				return patch(create("f"+string(rune('0'+a.round)), "x"))
			}
			return done()
		})(a)
	})
	w.set("limits", "max_rounds", 2)
	st := w.resume(w.begin(memory.ModeImplement), Decision{}, HaltedDeadlock)
	if st.WorkerRounds != 2 {
		t.Errorf("%d rounds", st.WorkerRounds)
	}
	st = w.resume(st, Decision{Message: "go on"}, Completed)
	if u := w.lastAsk("worker").user; st.WorkerRounds != 3 || !strings.Contains(u, "go on") || !strings.Contains(u, "did not accept") {
		t.Errorf("round %d: %s", st.WorkerRounds, u)
	}
}

func TestQuotaPauseKeepsFinishedWork(t *testing.T) {
	t.Parallel()
	var mu sync.Mutex
	exhausted := true
	w := newWorld(t, map[string]string{}, func(a ask) say {
		mu.Lock()
		defer mu.Unlock()
		switch {
		case a.label == synthesizer:
			return synthesis(approve)
		case a.label == "reviewer-security" && exhausted, a.backend == "a":
			return say{status: 429}
		}
		return review(approve)
	})
	st := w.resume(w.begin(memory.ModeReview), Decision{}, PausedQuota)
	if st.Agents["reviewer-bugs"].Result == nil || st.Agents["reviewer-bugs"].Backend != "b" {
		t.Errorf("the finished review was lost: %+v", st.Agents["reviewer-bugs"])
	}
	if n := len(w.decisions(st, memory.CatFallbackEvent)); n != 2 {
		t.Errorf("%d fallback events", n)
	}
	mu.Lock()
	exhausted = false
	mu.Unlock()
	before := w.count("reviewer-bugs")
	w.resume(st, Decision{}, Completed)
	if w.count("reviewer-bugs") != before {
		t.Error("a finished reviewer ran again")
	}
}

func TestInterferenceIsDetected(t *testing.T) {
	t.Parallel()
	for name, tc := range map[string]struct {
		label string
		want  string
	}{
		"during a review":       {"reviewer-bugs", "changed during a read-only step"},
		"behind the audit log":  {"worker", "the audit log has no edit of it"},
		"between test and vote": {"critic", "changed during a read-only step"},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			var path string
			w := newWorld(t, map[string]string{}, nil)
			w.script = func(a ask) say {
				if a.label == tc.label {
					if err := os.WriteFile(filepath.Join(path, "intruder"), []byte("x"), 0o644); err != nil {
						t.Error(err)
					}
				}
				return implement(func(ask) say { return done() })(a)
			}
			st := w.begin(memory.ModeImplement)
			path = st.Worktree.Path
			if st = w.resume(st, Decision{}, Failed); !strings.Contains(st.Reason, tc.want) {
				t.Errorf("reason = %q", st.Reason)
			}
		})
	}
}

func TestFailedStepCanBeRepeated(t *testing.T) {
	t.Parallel()
	var mu sync.Mutex
	broken := true
	w := newWorld(t, map[string]string{}, func(a ask) say {
		mu.Lock()
		defer mu.Unlock()
		if a.label == "worker" && broken {
			if a.call == 0 {
				return patch(create("partial.txt", "x"))
			}
			return say{status: 400}
		}
		return implement(func(ask) say { return done() })(a)
	})
	st := w.resume(w.begin(memory.ModeImplement), Decision{}, Failed)
	mu.Lock()
	broken = false
	mu.Unlock()
	st = w.resume(st, Decision{}, Completed)
	if st.WorkerRounds != 1 || w.count("reviewer-bugs") != 1 || w.git("ls-tree", "--name-only", st.Worktree.Branch, "partial.txt") != "" {
		t.Error("the step was not repeated from its start")
	}
}

func TestRunIsLocked(t *testing.T) {
	t.Parallel()
	w := newWorld(t, map[string]string{}, func(ask) say { return review(approve) })
	st := w.begin(memory.ModeReview)
	e, err := Open(context.Background(), w.stateDir, st.RunID, testLog{t})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := Open(context.Background(), w.stateDir, st.RunID, testLog{t}); err == nil {
		t.Error("two processes opened the same run")
	}
	if active, err := Active(e.RunDir()); err != nil || !active {
		t.Errorf("active = %t, %v", active, err)
	}
	if err := e.Rollback(context.Background()); err == nil {
		t.Error("rolled back a run that changed nothing")
	}
	w.closed(e, WaitingSpecApproval)
}
