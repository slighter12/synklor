package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"

	"github.com/slighter12/synklor/internal/config"
	"github.com/slighter12/synklor/internal/engine"
	"github.com/slighter12/synklor/internal/memory"
)

// Exit codes. Reaching a checkpoint is a success; a tripped breaker is not.
const (
	exitError  = 1
	exitUsage  = 2
	exitHalted = 3
)

const defaultStateDir = ".synklor"

var errUsage = errors.New("usage")

type stringList []string

func (l *stringList) String() string { return strings.Join(*l, ",") }

func (l *stringList) Set(v string) error {
	*l = append(*l, v)
	return nil
}

func runCommand(ctx context.Context, name string, args []string, stdout, stderr io.Writer) int {
	err := map[string]func(context.Context, []string, io.Writer, io.Writer) error{
		"start": start, "status": status, "approve": approve, "resume": resume, "rollback": rollback,
	}[name](ctx, args, stdout, stderr)
	var halted haltedError
	switch {
	case err == nil, errors.Is(err, flag.ErrHelp):
		return 0
	case errors.As(err, &halted):
		return exitHalted
	case errors.Is(err, errUsage):
		return fail(stderr, exitUsage, err.Error())
	}
	return fail(stderr, exitError, err.Error())
}

// haltedError reports a tripped breaker whose details were already printed.
type haltedError struct{ status engine.Status }

func (h haltedError) Error() string { return string(h.status) }

func newFlags(name, synopsis string, stderr io.Writer) (*flag.FlagSet, *string) {
	fs := flag.NewFlagSet(name, flag.ContinueOnError)
	fs.SetOutput(stderr)
	dir := os.Getenv(config.EnvStateDir)
	if dir == "" {
		dir = defaultStateDir
	}
	fs.Usage = func() {
		// The flag package has no way to report a failed write either.
		_, _ = fmt.Fprintf(stderr, "Usage: synklor %s %s\n", name, synopsis)
		fs.PrintDefaults()
	}
	return fs, fs.String("state-dir", dir, "directory with runs and worktrees (or "+config.EnvStateDir+")")
}

// parseWithID accepts the run id before or after the flags.
func parseWithID(fs *flag.FlagSet, args []string) (string, error) {
	id := ""
	if len(args) > 0 && !strings.HasPrefix(args[0], "-") {
		id, args = args[0], args[1:]
	}
	if err := fs.Parse(args); err != nil {
		return "", parseError(err)
	}
	rest := fs.Args()
	if id == "" && len(rest) > 0 {
		id, rest = rest[0], rest[1:]
	}
	if len(rest) > 0 {
		return "", fmt.Errorf("%w: unexpected argument %q", errUsage, rest[0])
	}
	return id, nil
}

func parseError(err error) error {
	if errors.Is(err, flag.ErrHelp) {
		return err
	}
	return fmt.Errorf("%w: %w", errUsage, err)
}

func start(ctx context.Context, args []string, stdout, stderr io.Writer) (err error) {
	fs, stateDir := newFlags("start", "--repo <dir> --mode review|implement --goal <text> [flags]", stderr)
	repo := fs.String("repo", "", "git repository to work on (required)")
	mode := fs.String("mode", "", "review or implement (required)")
	goal := fs.String("goal", "", "what the run should achieve (required)")
	base := fs.String("base", "HEAD", "commit to start from")
	configPath := fs.String("config", os.Getenv(config.EnvConfig), "configuration file (or "+config.EnvConfig+")")
	var criteria stringList
	fs.Var(&criteria, "criterion", "acceptance criterion; repeatable. Without any, the planner proposes them")
	if err := fs.Parse(args); err != nil {
		return parseError(err)
	}
	if fs.NArg() > 0 {
		return fmt.Errorf("%w: unexpected argument %q", errUsage, fs.Arg(0))
	}
	for name, v := range map[string]string{"repo": *repo, "mode": *mode, "goal": *goal, "config": *configPath} {
		if v == "" {
			return fmt.Errorf("%w: --%s is required", errUsage, name)
		}
	}
	_, raw, err := config.Load(*configPath)
	if err != nil {
		return err
	}
	e, err := engine.Start(ctx, engine.StartRequest{
		StateDir: *stateDir, Repo: *repo, Base: *base, Goal: *goal, Mode: memory.Mode(*mode), Criteria: criteria, Config: raw, Log: stderr,
	})
	if e == nil {
		return err
	}
	return finish(e, err, stdout)
}

// finish releases the run and prints where it stands.
func finish(e *engine.Engine, runErr error, stdout io.Writer) error {
	st := *e.State()
	if err := errors.Join(runErr, e.Close(), describe(stdout, e.RunDir(), &st, false)); err != nil {
		return err
	}
	switch st.Status {
	case engine.HaltedOscillation, engine.HaltedScopeCreep, engine.HaltedDeadlock, engine.PausedQuota:
		return haltedError{st.Status}
	}
	return nil
}

func withRun(ctx context.Context, stateDir, id string, stdout, stderr io.Writer, do func(*engine.Engine) error) error {
	if id == "" {
		return fmt.Errorf("%w: a run id is required", errUsage)
	}
	e, err := engine.Open(ctx, stateDir, id, stderr)
	if err != nil {
		return err
	}
	return finish(e, do(e), stdout)
}

func resume(ctx context.Context, args []string, stdout, stderr io.Writer) error {
	fs, stateDir := newFlags("resume", "<run-id> [flags]", stderr)
	var d engine.Decision
	fs.StringVar(&d.Message, "m", "", "answer, guidance or ruling")
	fs.BoolVar(&d.AllowScope, "allow-scope", false, "accept exactly the listed scope violations")
	fs.Var((*stringList)(&d.ApproveDeps), "approve-dep", "package to approve, as listed; repeatable")
	id, err := parseWithID(fs, args)
	if err != nil {
		return err
	}
	return withRun(ctx, *stateDir, id, stdout, stderr, func(e *engine.Engine) error { return e.Resume(ctx, d) })
}

func approve(ctx context.Context, args []string, stdout, stderr io.Writer) error {
	fs, stateDir := newFlags("approve", "<run-id> [--dep <package>]... [--scope]", stderr)
	var d engine.Decision
	fs.BoolVar(&d.AllowScope, "scope", false, "accept exactly the listed scope violations")
	fs.Var((*stringList)(&d.ApproveDeps), "dep", "package to approve, as listed; repeatable")
	id, err := parseWithID(fs, args)
	if err != nil {
		return err
	}
	return withRun(ctx, *stateDir, id, stdout, stderr, func(e *engine.Engine) error {
		switch e.State().Status {
		case engine.WaitingSpecApproval, engine.WaitingDepApproval, engine.HaltedScopeCreep:
			return e.Approve(ctx, d)
		}
		return fmt.Errorf("nothing is waiting for approval (status %s)", e.State().Status)
	})
}

func rollback(ctx context.Context, args []string, stdout, stderr io.Writer) error {
	fs, stateDir := newFlags("rollback", "<run-id>", stderr)
	id, err := parseWithID(fs, args)
	if err != nil {
		return err
	}
	return withRun(ctx, *stateDir, id, stdout, stderr, func(e *engine.Engine) error { return e.Rollback(ctx) })
}

func status(_ context.Context, args []string, stdout, stderr io.Writer) error {
	fs, stateDir := newFlags("status", "[<run-id>]", stderr)
	id, err := parseWithID(fs, args)
	if err != nil {
		return err
	}
	if id != "" {
		dir, err := engine.FindRun(*stateDir, id)
		if err != nil {
			return err
		}
		st, err := engine.LoadState(dir)
		if err != nil {
			return err
		}
		active, err := engine.Active(dir)
		if err != nil {
			return err
		}
		return describe(stdout, dir, st, active)
	}
	dirs, err := engine.ListRuns(*stateDir)
	if err != nil {
		return err
	}
	if len(dirs) == 0 {
		_, err := fmt.Fprintf(stdout, "no runs in %s\n", *stateDir)
		return err
	}
	for _, dir := range dirs {
		st, err := engine.LoadState(dir)
		if err != nil {
			return fmt.Errorf("%s: %w", dir, err)
		}
		goal, _, _ := strings.Cut(st.Goal, "\n")
		if _, err := fmt.Fprintf(stdout, "%s  %-9s  %-22s  round %d  %s\n", st.RunID, st.Mode, st.Status, st.Round, goal); err != nil {
			return err
		}
	}
	return nil
}

// describe prints the state of a run and the commands that move it on.
func describe(w io.Writer, dir string, st *engine.State, active bool) error {
	var b strings.Builder
	fmt.Fprintf(&b, "run:      %s (%s)\nstatus:   %s\n", st.RunID, st.Mode, st.Status)
	if st.Reason != "" {
		fmt.Fprintf(&b, "reason:   %s\n", st.Reason)
	}
	fmt.Fprintf(&b, "round:    %d, step %s\nfiles:    %s\n", st.Round, st.Step, dir)
	if hw := st.HighWater; hw != nil {
		fmt.Fprintf(&b, "best:     round %d, %.0f%% of the tests passed, commit %.12s\n", hw.Round, 100*hw.PassRate, hw.Commit)
	}
	resume := "synklor resume " + st.RunID
	switch st.Status {
	case engine.Running:
		if active {
			b.WriteString("next:     nothing; a process is working on it\n")
		} else {
			fmt.Fprintf(&b, "next:     the process died; %s\n", resume)
		}
	case engine.Completed:
		fmt.Fprintf(&b, "report:   %s\n", filepath.Join(dir, "report.md"))
		if st.Mode == memory.ModeImplement {
			fmt.Fprintf(&b, "branch:   %s\n", st.Worktree.Branch)
		}
	case engine.WaitingSpecApproval:
		fmt.Fprintf(&b, "next:     review or edit %s, then %s\n", filepath.Join(dir, "spec.json"), resume)
	case engine.WaitingDepApproval:
		for _, d := range st.PendingDep {
			fmt.Fprintf(&b, "package:  %s\n          from %s, declared in %s, install script: %t\n", d.Key, d.Source, d.Manifest, d.InstallScript)
			for _, r := range d.Risks {
				fmt.Fprintf(&b, "          risk: %s\n", r)
			}
		}
		fmt.Fprintf(&b, "next:     download approved packages into the shared cache first; the tester has no network\n")
		fmt.Fprintf(&b, "          %s --approve-dep '%s'\n          %s -m '<why not>'   (discards the round)\n", resume, st.PendingDep[0].Key, resume)
	case engine.WaitingHumanAnswer:
		for _, p := range st.Agents {
			if p.Question != nil {
				fmt.Fprintf(&b, "question: %s\n", p.Question.Question)
				if p.Question.Context != "" {
					fmt.Fprintf(&b, "          %s\n", p.Question.Context)
				}
				for _, o := range p.Question.Options {
					fmt.Fprintf(&b, "          - %s\n", o)
				}
			}
		}
		fmt.Fprintf(&b, "next:     %s -m '<answer>'\n", resume)
	case engine.HaltedOscillation:
		fmt.Fprintf(&b, "next:     synklor rollback %s\n          %s -m '<guidance>'\n", st.RunID, resume)
	case engine.HaltedScopeCreep:
		fmt.Fprintf(&b, "next:     %s --allow-scope\n          %s -m '<guidance>'   (discards the round)\n", resume, resume)
	case engine.HaltedDeadlock:
		fmt.Fprintf(&b, "next:     %s -m '<ruling>'\n", resume)
	default:
		fmt.Fprintf(&b, "next:     %s\n", resume)
	}
	_, err := io.WriteString(w, b.String())
	return err
}
