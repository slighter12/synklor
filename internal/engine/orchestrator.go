package engine

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"log"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/slighter12/synklor/internal/agent"
	"github.com/slighter12/synklor/internal/config"
	"github.com/slighter12/synklor/internal/memory"
	"github.com/slighter12/synklor/internal/tester"
	"github.com/slighter12/synklor/internal/tools"
	"github.com/slighter12/synklor/internal/workspace"
)

const (
	configFile = "config.json"
	reportFile = "report.md"
	lockFile   = "synklor.lock"
	// maxDiffPrompt bounds the diff in the critic's prompt; the critic can read
	// the files themselves.
	maxDiffPrompt = 60 << 10
)

// Engine drives one run. It holds the run's lock from creation to Close.
type Engine struct {
	runDir    string
	cfg       *config.Config
	spec      memory.Spec
	st        *State
	ledger    *memory.Ledger
	tester    *tester.Runner
	chains    map[string][]agent.Runner
	baseTests []string
	lock      *workspace.Lock
	log       *log.Logger
	mu        sync.Mutex // guards st while reviewers run in parallel
	testMu    sync.Mutex // one test run at a time
}

func (e *Engine) logf(format string, args ...any) { e.log.Printf(format, args...) }

// State returns the current state. It must not be used while the engine runs.
func (e *Engine) State() *State { return e.st }

// RunDir returns the directory with the run's files.
func (e *Engine) RunDir() string { return e.runDir }

// Close releases the run.
func (e *Engine) Close() error { return e.lock.Release() }

// StartRequest describes a new run.
type StartRequest struct {
	StateDir string
	Repo     string
	Base     string
	Goal     string
	Mode     memory.Mode
	Criteria []string // acceptance criteria; without any, the planner proposes them
	Config   []byte
	Log      io.Writer
}

// Start creates a run and works until Checkpoint 1. Once the run exists, the
// Engine is returned even if its first step fails; that failure is part of the
// run's state and can be resumed.
func Start(ctx context.Context, r StartRequest) (*Engine, error) {
	e, err := newRun(ctx, r)
	if err != nil {
		return nil, err
	}
	return e, e.drive(ctx)
}

func newRun(ctx context.Context, r StartRequest) (_ *Engine, err error) {
	if strings.TrimSpace(r.Goal) == "" {
		return nil, errors.New("a goal is required")
	}
	if r.Mode != memory.ModeReview && r.Mode != memory.ModeImplement {
		return nil, fmt.Errorf("mode must be %q or %q", memory.ModeReview, memory.ModeImplement)
	}
	cfg, err := config.Parse(r.Config)
	if err != nil {
		return nil, err
	}
	stateDir, err := filepath.Abs(r.StateDir)
	if err != nil {
		return nil, err
	}
	repo, err := filepath.Abs(r.Repo)
	if err != nil {
		return nil, err
	}
	dirty, err := workspace.IsDirty(ctx, repo)
	if err != nil {
		return nil, fmt.Errorf("%s: %w", repo, err)
	}
	var suffix [3]byte
	if _, err := rand.Read(suffix[:]); err != nil {
		return nil, err
	}
	id := time.Now().UTC().Format("20060102-150405-") + hex.EncodeToString(suffix[:])
	e := &Engine{
		runDir: filepath.Join(stateDir, "runs", filepath.Base(repo), id), cfg: cfg,
		log: log.New(r.Log, "", log.Ltime),
	}
	if e.tester, err = tester.NewRunner(cfg.Tester); err != nil {
		return nil, err
	}
	if err := e.tester.Preflight(ctx); err != nil {
		return nil, err
	}
	if err := e.buildChains(ctx, cfg.Roles, cfg.Harness.Middleware); err != nil {
		return nil, err
	}

	if err := os.MkdirAll(filepath.Join(e.runDir, "logs"), 0o755); err != nil {
		return nil, err
	}
	defer func() {
		if err != nil {
			err = errors.Join(err, os.RemoveAll(e.runDir))
		}
	}()
	if e.lock, err = workspace.AcquireLock(filepath.Join(e.runDir, lockFile)); err != nil {
		return nil, err
	}
	defer func() {
		if err != nil {
			err = errors.Join(err, e.lock.Release())
		}
	}()
	if err := memory.WriteFileAtomic(filepath.Join(e.runDir, configFile), r.Config, 0o600); err != nil {
		return nil, err
	}
	w, err := workspace.Create(ctx, repo, filepath.Join(stateDir, "worktrees"), id, r.Base)
	if err != nil {
		return nil, err
	}
	e.ledger = memory.OpenLedger(e.runDir)
	e.st = &State{
		RunID: id, Goal: r.Goal, Mode: r.Mode, Criteria: r.Criteria, Worktree: w, Created: time.Now().UTC(),
		Status: Running, Step: stepPlan, Seen: map[string]int{},
		CouncilBudget: cfg.Limits.MaxCouncilRounds, RoundBudget: cfg.Limits.MaxRounds,
		MaxFiles: cfg.Limits.MaxDiffFiles, MaxLines: cfg.Limits.MaxDiffLines,
	}
	err = e.st.save(e.runDir)
	if err == nil {
		err = e.load(ctx)
	}
	if err != nil {
		return nil, errors.Join(err, w.Remove(ctx, true))
	}
	if dirty {
		e.logf("warning: %s has uncommitted changes; the run works on %s without them", repo, w.BaseCommit)
	}
	e.logf("run %s created in %s", id, e.runDir)
	return e, nil
}

// Open locks an existing run for a decision or for continuing it.
func Open(ctx context.Context, stateDir, id string, w io.Writer) (_ *Engine, err error) {
	runDir, err := FindRun(stateDir, id)
	if err != nil {
		return nil, err
	}
	e := &Engine{runDir: runDir, log: log.New(w, "", log.Ltime), ledger: memory.OpenLedger(runDir)}
	if e.lock, err = workspace.AcquireLock(filepath.Join(runDir, lockFile)); err != nil {
		return nil, err
	}
	defer func() {
		if err != nil {
			err = errors.Join(err, e.lock.Release())
		}
	}()
	if e.st, err = LoadState(runDir); err != nil {
		return nil, err
	}
	if e.cfg, _, err = config.Load(filepath.Join(runDir, configFile)); err != nil {
		return nil, err
	}
	if e.st.Status == Completed {
		return e, nil
	}
	if e.tester, err = tester.NewRunner(e.cfg.Tester); err != nil {
		return nil, err
	}
	if err := e.tester.Preflight(ctx); err != nil {
		return nil, err
	}
	if err := e.load(ctx); err != nil {
		return nil, err
	}
	return e, e.buildChains(ctx, e.spec.Roles, e.spec.Harness.Middleware)
}

// load reads the spec, or stands in for it while the planner is still working.
func (e *Engine) load(ctx context.Context) error {
	spec, err := memory.LoadSpec(e.runDir)
	if e.st.Step == stepPlan || e.st.Step == stepApproval {
		// The draft may be half edited; it is checked at approval.
		spec, err = e.draftSpec(), nil
	}
	if err != nil {
		return err
	}
	e.spec = spec
	files, err := e.st.Worktree.FilesAt(ctx, e.st.Worktree.BaseCommit)
	if err != nil {
		return err
	}
	e.baseTests = slices.DeleteFunc(files, func(f string) bool { return !workspace.IsTestFile(f) })
	return nil
}

func (e *Engine) draftSpec() memory.Spec {
	return memory.Spec{
		RunID: e.st.RunID, Goal: e.st.Goal, Mode: e.st.Mode, Roles: e.cfg.Roles, Harness: *e.cfg.Harness,
		AcceptanceCriteria: e.st.Criteria, ProtectedPaths: append(slices.Clone(workspace.DefaultProtected), e.cfg.ProtectedPaths...),
		AllowRepoContext: e.cfg.AllowRepoContext,
	}
}

// FindRun returns the directory of a run.
func FindRun(stateDir, id string) (string, error) {
	runs, err := ListRuns(stateDir)
	if err != nil {
		return "", err
	}
	for _, dir := range runs {
		if filepath.Base(dir) == id {
			return dir, nil
		}
	}
	return "", fmt.Errorf("run %q does not exist in %s", id, stateDir)
}

// ListRuns returns all run directories, oldest first.
func ListRuns(stateDir string) ([]string, error) {
	abs, err := filepath.Abs(stateDir)
	if err != nil {
		return nil, err
	}
	states, err := filepath.Glob(filepath.Join(abs, "runs", "*", "*", stateFile))
	if err != nil {
		return nil, err
	}
	dirs := make([]string, len(states))
	for i, s := range states {
		dirs[i] = filepath.Dir(s)
	}
	slices.SortFunc(dirs, func(a, b string) int { return strings.Compare(filepath.Base(a), filepath.Base(b)) })
	return dirs, nil
}

// Active reports whether a process is working on the run.
func Active(runDir string) (bool, error) {
	l, err := workspace.AcquireLock(filepath.Join(runDir, lockFile))
	if errors.Is(err, workspace.ErrLocked) {
		return true, nil
	}
	if err != nil {
		return false, err
	}
	return false, l.Release()
}

// Approve records d without continuing the run.
func (e *Engine) Approve(ctx context.Context, d Decision) error { return e.settle(e.decide(ctx, d)) }

// Resume applies d and works until the next checkpoint, breaker or the end.
func (e *Engine) Resume(ctx context.Context, d Decision) error {
	if err := e.settle(e.decide(ctx, d)); err != nil {
		return err
	}
	if e.st.Status != Ready { // more answers or approvals are needed
		return nil
	}
	return e.drive(ctx)
}

// settle turns a pause into the run's status. Any other error is returned.
func (e *Engine) settle(err error) error {
	var p *pause
	if !errors.As(err, &p) {
		return err
	}
	e.logf("%s: %s", p.status, p.reason)
	return e.update(func() { e.st.Status, e.st.Reason = p.status, p.reason })
}

// drive executes steps until the run is complete or has to stop. A step changes
// State.Step when it is done; until then it can be repeated.
func (e *Engine) drive(ctx context.Context) error {
	if err := e.update(func() { e.st.Status, e.st.Reason = Running, "" }); err != nil {
		return err
	}
	for e.st.Status == Running {
		err := ctx.Err()
		if err == nil {
			err = e.step(ctx)
		}
		var p *pause
		switch {
		case err == nil:
		case errors.As(err, &p):
			if err := e.settle(err); err != nil {
				return err
			}
		default:
			reason := err.Error()
			if ctx.Err() != nil {
				reason = "interrupted"
			}
			return errors.Join(err, e.update(func() { e.st.Status, e.st.Reason = Failed, reason }))
		}
	}
	return nil
}

func (e *Engine) step(ctx context.Context) error {
	switch e.st.Step {
	case stepPlan:
		return e.plan(ctx)
	case stepApproval:
		return &pause{WaitingSpecApproval, "review " + filepath.Join(e.runDir, "spec.json")}
	case stepCouncil:
		return e.readOnly(ctx, e.council)
	case stepSynthesis:
		return e.readOnly(ctx, e.synthesize)
	case stepBaseline:
		return e.baseline(ctx)
	case stepWorker:
		return e.work(ctx)
	case stepGate:
		if err := e.gate(ctx); err != nil {
			return err
		}
		return e.update(func() { e.st.Step = stepTest })
	case stepTest:
		return e.verify(ctx)
	case stepCritic:
		return e.readOnly(ctx, e.critique)
	case stepFinish:
		return e.finish(ctx)
	}
	return fmt.Errorf("unknown step %q", e.st.Step)
}

// readOnly makes sure that a step without write access really changed nothing;
// external CLIs read files with their own tools.
func (e *Engine) readOnly(ctx context.Context, step func(context.Context) error) error {
	before, err := workspace.Fingerprint(e.st.Worktree.Path)
	if err != nil {
		return err
	}
	stepErr := step(ctx)
	after, err := workspace.Fingerprint(e.st.Worktree.Path)
	if err != nil {
		return errors.Join(stepErr, err)
	}
	if before != after {
		return errors.Join(errors.New("the worktree changed during a read-only step"), stepErr)
	}
	return stepErr
}

func (e *Engine) plan(ctx context.Context) error {
	spec := e.draftSpec()
	if len(spec.AcceptanceCriteria) == 0 {
		err := e.readOnly(ctx, func(ctx context.Context) error {
			raw, err := e.runAgent(ctx, task{
				label: "planner", role: agent.RolePlanner, schema: planSchema,
				user: section("Goal", spec.Goal) + section("Mode", string(spec.Mode)) + strings.Join(e.st.Feedback, ""),
			})
			if err != nil {
				return err
			}
			var res struct {
				Criteria []string `json:"acceptance_criteria"`
			}
			if err := json.Unmarshal(raw, &res); err != nil {
				return err
			}
			spec.AcceptanceCriteria = res.Criteria
			return nil
		})
		if err != nil {
			return err
		}
	}
	if err := memory.SaveSpec(e.runDir, spec); err != nil {
		return err
	}
	return e.update(func() { e.st.Step = stepApproval })
}

// afterApproval chooses the first step of the approved spec.
func (e *Engine) afterApproval() error {
	if e.spec.Mode == memory.ModeImplement && !e.spec.Harness.Council {
		return e.update(func() { e.st.Step, e.st.Agents, e.st.Feedback = stepBaseline, nil, nil })
	}
	return e.nextCouncil()
}

// test runs the tester; parallel agents take turns.
func (e *Engine) test(ctx context.Context, spec agent.TestSpec, logName string) (*tester.Report, error) {
	e.testMu.Lock()
	defer e.testMu.Unlock()
	e.logf("testing %s", spec.TargetPackage)
	rep, err := e.tester.Run(ctx, e.st.Worktree.Path, spec, filepath.Join(e.runDir, "logs", logName))
	if err != nil {
		return nil, err
	}
	e.logf("tests passed: %t (%d of %d)", rep.Passed, rep.PassedCount, rep.Total)
	if !rep.Passed && len(e.chains[agent.RoleSummarizer]) > 0 {
		e.summarize(ctx, rep)
	}
	return rep, nil
}

var everything = agent.TestSpec{TargetPackage: "./...", MeasureTiming: true}

// baseline learns which tests exist and how they do before any change.
func (e *Engine) baseline(ctx context.Context) error {
	rep, err := e.test(ctx, everything, "test-round-0.log")
	if err != nil {
		return err
	}
	hash, err := workspace.Fingerprint(e.st.Worktree.Path)
	if err != nil {
		return err
	}
	if err := e.update(func() { e.st.Baseline, e.st.Seen[hash] = rep, 0 }); err != nil {
		return err
	}
	return e.nextRound(ctx)
}

func (e *Engine) work(ctx context.Context) error {
	w := e.st.Worktree
	// Whatever an interrupted turn left behind is not in any commit.
	reset := func(ctx context.Context) error { return w.ResetTo(ctx, e.st.TurnStart) }
	if err := reset(ctx); err != nil {
		return err
	}
	user := e.assignment()
	if e.st.Plan != nil {
		plan, err := toJSON(e.st.Plan)
		if err != nil {
			return err
		}
		user += section("Report of the council", plan)
	}
	if e.st.WorkerRounds == 1 {
		base, err := e.st.Baseline.ForModel()
		if err != nil {
			return err
		}
		user += section("Tests before any change", base)
	} else {
		user += section("State of the files", "They contain your work of the earlier rounds, unless stated otherwise below.")
	}
	user += strings.Join(e.st.Feedback, "")
	raw, err := e.runAgent(ctx, task{label: "worker", role: agent.RoleWorker, schema: workSchema, user: user, reset: reset})
	if err != nil {
		return err
	}
	return e.update(func() { e.st.WorkerResult, e.st.Step = raw, stepGate })
}

// verify runs all tests on the committed change and judges the outcome.
func (e *Engine) verify(ctx context.Context) error {
	w := e.st.Worktree
	commit, err := w.Snapshot(ctx, fmt.Sprintf("synklor: round %d", e.st.Round))
	if err != nil {
		return err
	}
	hash, err := workspace.Fingerprint(w.Path)
	if err != nil {
		return err
	}
	rep, err := e.test(ctx, everything, fmt.Sprintf("test-round-%d.log", e.st.Round))
	if err != nil {
		return err
	}
	data, err := json.MarshalIndent(rep, "", "  ")
	if err != nil {
		return err
	}
	dir := tools.RoundDir(e.runDir, e.st.Round)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return err
	}
	if err := memory.WriteFileAtomic(filepath.Join(dir, "test-report.json"), data, 0o644); err != nil {
		return err
	}
	if rep.Passed { // a run that stops early has no complete list of tests
		if err := e.haltOn(tester.MissingTests(e.st.Baseline.Tests, rep.Tests)); err != nil {
			return err
		}
	}
	facts, err := rep.ForModel()
	if err != nil {
		return err
	}
	if err := e.update(func() {
		e.st.LastTest, e.st.TestedHash = rep, hash
		e.st.Feedback = []string{section("Test report of your last version", facts)}
	}); err != nil {
		return err
	}
	if err := e.judge(ctx, rep, hash, commit); err != nil {
		return err
	}
	if !rep.Passed {
		return e.nextRound(ctx, e.st.Feedback...)
	}
	return e.update(func() { e.st.Step = stepCritic })
}

// critique lets the critic decide on a change whose tests passed. Its approval
// counts only for exactly the files that were tested.
func (e *Engine) critique(ctx context.Context) error {
	w := e.st.Worktree
	hash, err := workspace.Fingerprint(w.Path)
	if err != nil {
		return err
	}
	if !e.st.LastTest.Passed || hash != e.st.TestedHash {
		return errors.New("the files are not the ones that passed the tests")
	}
	diff, err := w.Diff(ctx, w.BaseCommit)
	if err != nil {
		return err
	}
	if len(diff) > maxDiffPrompt {
		diff = strings.ToValidUTF8(diff[:maxDiffPrompt], "") + "\n[diff truncated; read the files]"
	}
	audit, err := e.auditSummary(ctx)
	if err != nil {
		return err
	}
	facts, err := e.st.LastTest.ForModel()
	if err != nil {
		return err
	}
	raw, err := e.runAgent(ctx, task{label: "critic", role: agent.RoleCritic, schema: criticSchema,
		user: e.assignment() + section("Task", "Decide whether the change below satisfies every numbered acceptance criterion. "+
			"Give one entry in criteria for each number, with evidence from code or tests. Reject changes that fake a result, "+
			"for example by special-casing tests, and changes unrelated to the goal. Findings tell the worker what to do next.") +
			section("What the worker says", string(e.st.WorkerResult)) + section("Audit data", audit) +
			section("Test report", facts) + section("Diff against the base commit", diff)})
	if err != nil {
		return err
	}
	var rep Report
	if err := json.Unmarshal(raw, &rep); err != nil {
		return err
	}
	unmet := unmetCriteria(len(e.spec.AcceptanceCriteria), rep.Criteria)
	if err := e.update(func() { e.st.Verdict = &rep }); err != nil {
		return err
	}
	if rep.Verdict == approve && len(unmet) == 0 {
		return e.update(func() { e.st.Step = stepFinish })
	}
	e.logf("critic: %s, unmet criteria %v", rep.Verdict, unmet)
	feedback, err := toJSON(rep)
	if err != nil {
		return err
	}
	return e.nextRound(ctx, section("The critic did not accept your last version", feedback))
}

// unmetCriteria returns the numbers without a positive entry.
func unmetCriteria(n int, got []Criterion) []int {
	var unmet []int
	for i := 1; i <= n; i++ {
		met := slices.ContainsFunc(got, func(c Criterion) bool { return c.Number == i && c.Met })
		failed := slices.ContainsFunc(got, func(c Criterion) bool { return c.Number == i && !c.Met })
		if !met || failed {
			unmet = append(unmet, i)
		}
	}
	return unmet
}

// auditSummary states what the engine itself recorded, after checking that the
// log is intact.
func (e *Engine) auditSummary(ctx context.Context) (string, error) {
	rows, err := memory.OpenAudit(e.runDir).Verified()
	if err != nil {
		return "", err
	}
	calls := map[string]int{}
	var edited []string
	for _, r := range rows {
		if r.Agent != "worker" {
			continue
		}
		calls[r.Tool]++
		for _, f := range r.ChangedFiles {
			if !slices.Contains(edited, f) {
				edited = append(edited, f)
			}
		}
	}
	changes, err := e.st.Worktree.Changes(ctx, e.st.Worktree.BaseCommit)
	if err != nil {
		return "", err
	}
	for _, c := range changes {
		if !slices.Contains(edited, c.Path) {
			return "", fmt.Errorf("%s changed, but the audit log has no edit of it", c.Path)
		}
	}
	slices.Sort(edited)
	return toJSON(map[string]any{"worker_tool_calls": calls, "files_edited": edited, "files_changed": changes, "implicit_decisions": e.st.Implicit})
}

func (e *Engine) finish(ctx context.Context) error {
	w := e.st.Worktree
	if err := memory.WriteFileAtomic(filepath.Join(e.runDir, reportFile), []byte(e.report()), 0o644); err != nil {
		return err
	}
	// An interrupted finish may already have removed it.
	if _, err := os.Stat(w.Path); err == nil {
		if err := w.Remove(ctx, e.spec.Mode == memory.ModeReview); err != nil {
			return err
		}
	} else if !errors.Is(err, fs.ErrNotExist) {
		return err
	}
	e.logf("completed: %s", filepath.Join(e.runDir, reportFile))
	return e.update(func() { e.st.Status, e.st.Reason = Completed, "" })
}

// report renders the final result for humans.
func (e *Engine) report() string {
	var b strings.Builder
	st := e.st
	fmt.Fprintf(&b, "# Synklor run %s\n\n%s\n\n", st.RunID, section("Goal", st.Goal))
	write := func(title string, r *Report) {
		if r == nil {
			return
		}
		fmt.Fprintf(&b, "## %s: %s\n%s\n\n", title, r.Verdict, r.Summary)
		for _, f := range r.Findings {
			fmt.Fprintf(&b, "- **%s** %s", f.Severity, f.Title)
			if f.Path != "" {
				fmt.Fprintf(&b, " (`%s:%d`)", f.Path, f.Line)
			}
			fmt.Fprintf(&b, "\n  %s\n", strings.ReplaceAll(f.Detail, "\n", "\n  "))
		}
		for _, c := range r.Conflicts {
			fmt.Fprintf(&b, "- Conflict: %s: %s\n", c.Topic, c.Resolution)
		}
		for _, c := range r.Criteria {
			fmt.Fprintf(&b, "- Criterion %d met: %t. %s\n", c.Number, c.Met, c.Evidence)
		}
		b.WriteString("\n")
	}
	write("Council", st.Plan)
	if e.spec.Mode == memory.ModeImplement {
		write("Critic", st.Verdict)
		fmt.Fprintf(&b, "## Result\nBranch `%s`, %d worker rounds. Tests passed: %t (%d of %d, %d skipped).\n\n",
			st.Worktree.Branch, st.WorkerRounds, st.LastTest.Passed, st.LastTest.PassedCount, st.LastTest.Total, st.LastTest.SkippedCount)
		if len(st.Waived)+len(st.Approved) > 0 {
			fmt.Fprintf(&b, "Accepted violations: %s\nApproved packages: %s\n\n", strings.Join(st.Waived, ", "), strings.Join(st.Approved, ", "))
		}
	}
	b.WriteString("## Implicit decisions\n")
	for _, d := range st.Implicit {
		fmt.Fprintf(&b, "- %s\n", d)
	}
	if len(st.Implicit) == 0 {
		b.WriteString("None reported.\n")
	}
	return b.String()
}
