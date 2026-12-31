package main

import (
	"fmt"
	"io"
	"os"
)

var version = "dev"

const usage = `synklor - synchronized multi-model loop orchestrator

Usage:
  synklor [command]

Commands:
  version   Print version information
  help      Show this help message
`

func main() {
	os.Exit(run(os.Args[1:], os.Stdout, os.Stderr))
}

func run(args []string, stdout, stderr io.Writer) int {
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
	default:
		if _, err := fmt.Fprintf(stderr, "synklor: unknown command %q (run 'synklor --help' for usage)\n", args[0]); err != nil {
			return 1
		}
		return 2
	}
}

func writeUsage(w io.Writer) int {
	if _, err := io.WriteString(w, usage); err != nil {
		return 1
	}
	return 0
}
