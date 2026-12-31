package main

import (
	"context"
	"fmt"
	"io"
	"os"
	"os/signal"
	"syscall"

	"github.com/slighter12/synklor/internal/tools"
)

var version = "dev"

const usage = `synklor - synchronized multi-model loop orchestrator

Usage:
  synklor [command]

Commands:
  start     Create a run and stop at its spec for approval
  status    List runs, or show one run and what it waits for
  approve   Record an approval without continuing the run
  resume    Continue a run, optionally with an answer or approval
  rollback  Return a run's worktree to its best tested version
  tool      Serve one tool call for an external agent (used by the CLI bridge)
  version   Print version information
  help      Show this help message
`

func main() {
	os.Exit(run(os.Args[1:], os.Stdout, os.Stderr))
}

func run(args []string, stdout, stderr io.Writer) int {
	return dispatch(args, os.Stdin, stdout, stderr)
}

func dispatch(args []string, stdin io.Reader, stdout, stderr io.Writer) int {
	if len(args) == 0 {
		return writeUsage(stdout)
	}

	switch args[0] {
	case "-h", "--help", "help":
		return writeUsage(stdout)
	case "version", "--version":
		if len(args) > 1 {
			if _, err := fmt.Fprintf(stderr, "synklor: unexpected argument %q for %s\n", args[1], args[0]); err != nil {
				return 1
			}
			return 2
		}
		if _, err := fmt.Fprintf(stdout, "synklor %s\n", version); err != nil {
			return 1
		}
		return 0
	case "tool":
		if len(args) != 2 {
			return fail(stderr, 2, "usage: synklor tool <name> < arguments.json")
		}
		if err := tools.ServeCall(os.Getenv(tools.SessionEnv), args[1], stdin, stdout); err != nil {
			return fail(stderr, 1, err.Error())
		}
		return 0
	case "start", "status", "approve", "resume", "rollback":
		ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
		defer stop()
		return runCommand(ctx, args[0], args[1:], stdout, stderr)
	default:
		if _, err := fmt.Fprintf(stderr, "synklor: unknown command %q (run 'synklor --help' for usage)\n", args[0]); err != nil {
			return 1
		}
		return 2
	}
}

func fail(stderr io.Writer, code int, msg string) int {
	if _, err := fmt.Fprintf(stderr, "synklor: %s\n", msg); err != nil {
		return 1
	}
	return code
}

func writeUsage(w io.Writer) int {
	if _, err := io.WriteString(w, usage); err != nil {
		return 1
	}
	return 0
}
