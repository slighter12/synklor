package memory

import (
	"errors"
	"fmt"
	"path/filepath"
	"slices"
	"strings"
)

// CompileContext renders the third memory layer from the first two. The output
// depends only on its inputs, so an unchanged run keeps a stable prompt prefix.
//
// maxBytes bounds the result. The goal, the criteria and the protected paths are
// always complete; when decisions do not fit, the oldest are dropped and their
// number is stated. Failing to fit the mandatory part is an error.
func CompileContext(s Spec, decisions []DecisionRecord, maxBytes int) (string, error) {
	if maxBytes <= 0 {
		return "", errors.New("active context: a positive size limit is required")
	}
	var head strings.Builder
	fmt.Fprintf(&head, "# Active context\n\n## Goal (%s)\n%s\n\n## Acceptance criteria\n", s.Mode, strings.TrimSpace(s.Goal))
	for i, c := range s.AcceptanceCriteria {
		fmt.Fprintf(&head, "%d. %s\n", i+1, oneLine(c))
	}
	if len(s.ProtectedPaths) > 0 {
		fmt.Fprintf(&head, "\n## Protected paths\n%s\n", strings.Join(s.ProtectedPaths, ", "))
	}

	// Backend switches say nothing about the task.
	var lines []string
	for _, d := range decisions {
		if d.Category == CatFallbackEvent {
			continue
		}
		line := fmt.Sprintf("- [%s] ", d.ID)
		if d.Question != "" {
			line += oneLine(d.Question) + " => "
		}
		lines = append(lines, line+oneLine(d.Decision)+" | enforce: "+oneLine(d.Enforce)+"\n")
	}
	if len(lines) == 0 {
		if head.Len() > maxBytes {
			return "", fmt.Errorf("active context: spec needs %d bytes, limit is %d", head.Len(), maxBytes)
		}
		return head.String(), nil
	}

	head.WriteString("\n## Decisions in force\n")
	const omitted = "- (%d older decisions omitted, see decisions.jsonl)\n"
	budget := maxBytes - head.Len() - len(fmt.Sprintf(omitted, len(lines)))
	if budget < 0 {
		return "", fmt.Errorf("active context: spec needs %d bytes, limit is %d", head.Len(), maxBytes)
	}
	var kept []string
	for _, line := range slices.Backward(lines) {
		if budget -= len(line); budget < 0 {
			break
		}
		kept = append(kept, line)
	}
	slices.Reverse(kept)
	if n := len(lines) - len(kept); n > 0 {
		fmt.Fprintf(&head, omitted, n)
	}
	head.WriteString(strings.Join(kept, ""))
	return head.String(), nil
}

// WriteActiveContext compiles active-context.md for a run and returns its text.
func WriteActiveContext(runDir string, maxBytes int) (string, error) {
	s, err := LoadSpec(runDir)
	if err != nil {
		return "", err
	}
	decisions, err := OpenLedger(runDir).All()
	if err != nil {
		return "", err
	}
	text, err := CompileContext(s, decisions, maxBytes)
	if err != nil {
		return "", err
	}
	return text, WriteFileAtomic(filepath.Join(runDir, "active-context.md"), []byte(text), 0o644)
}

func oneLine(s string) string { return strings.Join(strings.Fields(s), " ") }
