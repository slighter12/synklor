package memory

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"github.com/slighter12/synklor/internal/config"
)

func validSpec() Spec {
	return Spec{
		RunID: "r1", Goal: "Fix the parser", Mode: ModeImplement,
		Roles:              map[string][]string{"worker": {"a", "b"}},
		Harness:            config.HarnessFlags{Council: true},
		AcceptanceCriteria: []string{"tests pass"}, ProtectedPaths: []string{"docs/"},
	}
}

func TestSpecLock(t *testing.T) {
	dir := t.TempDir()
	s := validSpec()
	if err := SaveSpec(dir, s); err != nil {
		t.Fatal(err)
	}
	s.Goal = "Fix the parser and lexer"
	if err := SaveSpec(dir, s); err != nil {
		t.Fatalf("a draft must stay editable: %v", err)
	}
	locked, err := LockSpec(dir)
	if err != nil || locked.Goal != s.Goal {
		t.Fatalf("LockSpec = %+v, %v", locked, err)
	}
	if err := SaveSpec(dir, s); !errors.Is(err, ErrSpecLocked) {
		t.Fatalf("write after lock: %v, want ErrSpecLocked", err)
	}
	if _, err := LockSpec(dir); !errors.Is(err, ErrSpecLocked) {
		t.Fatalf("second lock: %v, want ErrSpecLocked", err)
	}
	path := filepath.Join(dir, "spec.json")
	info, err := os.Stat(path)
	if err != nil || info.Mode().Perm() != 0o444 {
		t.Fatalf("mode = %v, %v; want read-only", info.Mode(), err)
	}
	if _, err := LoadSpec(dir); err != nil {
		t.Fatal(err)
	}

	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if err := WriteFileAtomic(path, []byte(strings.Replace(string(data), "lexer", "loader", 1)), 0o444); err != nil {
		t.Fatal(err)
	}
	if _, err := LoadSpec(dir); err == nil {
		t.Fatal("a tampered locked spec was accepted")
	}
}

func TestLockSpecValidatesHumanEdits(t *testing.T) {
	for name, edit := range map[string][2]string{
		"unknown field": {`"goal"`, `"gaol"`},
		"bad mode":      {`"implement"`, `"yolo"`},
		"empty goal":    {`"Fix the parser"`, `" "`},
	} {
		dir := t.TempDir()
		if err := SaveSpec(dir, validSpec()); err != nil {
			t.Fatal(err)
		}
		path := filepath.Join(dir, "spec.json")
		data, err := os.ReadFile(path)
		if err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte(strings.Replace(string(data), edit[0], edit[1], 1)), 0o644); err != nil {
			t.Fatal(err)
		}
		if _, err := LockSpec(dir); err == nil {
			t.Errorf("%s: locked", name)
		}
		if locked, err := SpecLocked(dir); err != nil || locked {
			t.Errorf("%s: locked = %v, %v after a failed lock", name, locked, err)
		}
	}
}

func TestLedgerAppendOnly(t *testing.T) {
	dir := t.TempDir()
	l := OpenLedger(dir)
	first, err := l.Append(DecisionRecord{Category: CatHumanApproval, Question: "Use  SQLite?", Decision: "yes", Enforce: "use SQLite"})
	if err != nil || first.ID != "D0001" || first.Timestamp.IsZero() {
		t.Fatalf("first = %+v, %v", first, err)
	}
	before, err := os.ReadFile(filepath.Join(dir, "decisions.jsonl"))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := OpenLedger(dir).Append(DecisionRecord{Category: CatScopeConstraint, Decision: strings.Repeat("long ", 3000), Enforce: "e"}); err != nil {
		t.Fatal(err)
	}
	third, err := l.Append(DecisionRecord{Category: CatScopeConstraint, Decision: "d", Enforce: "e"})
	if err != nil || third.ID != "D0003" {
		t.Fatalf("third = %+v, %v", third, err)
	}
	after, err := os.ReadFile(filepath.Join(dir, "decisions.jsonl"))
	if err != nil || !strings.HasPrefix(string(after), string(before)) {
		t.Fatal("existing rows changed")
	}
	if got, ok, err := l.Answer("use sqlite"); err != nil || !ok || got.ID != "D0001" {
		t.Fatalf("Answer = %+v, %v, %v", got, ok, err)
	}
	if _, ok, err := l.Answer("use postgres"); err != nil || ok {
		t.Fatalf("unknown question answered: %v, %v", ok, err)
	}
	for _, bad := range []DecisionRecord{
		{Category: "other", Decision: "d", Enforce: "e"},
		{Category: CatHumanApproval, Enforce: "e"},
		{Category: CatHumanApproval, Decision: "d"},
	} {
		if _, err := l.Append(bad); err == nil {
			t.Errorf("accepted %+v", bad)
		}
	}
}

func TestLedgerRefusesCorruptTail(t *testing.T) {
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "decisions.jsonl"), []byte(`{"id":"D0001"`), 0o644); err != nil {
		t.Fatal(err)
	}
	l := OpenLedger(dir)
	if _, err := l.Append(DecisionRecord{Category: CatHumanApproval, Decision: "d", Enforce: "e"}); err == nil {
		t.Error("appended after a truncated row")
	}
	if _, err := l.All(); err == nil {
		t.Error("truncated row was ignored")
	}
}

func TestAuditChain(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "tool-audit.jsonl")
	var wg sync.WaitGroup
	for i := range 20 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			// A handle per goroutine mimics separate bridge processes.
			if err := OpenAudit(dir).Append(AuditRecord{Agent: "w", Tool: fmt.Sprint("t", i), ChangedFiles: []string{"a<b"}}, []byte("args")); err != nil {
				t.Error(err)
			}
		}()
	}
	wg.Wait()
	rows, err := OpenAudit(dir).Verified()
	if err != nil || len(rows) != 20 {
		t.Fatalf("rows = %d, %v", len(rows), err)
	}
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	lines := strings.SplitAfter(string(data), "\n")
	// A forger who recomputes the hash of the edited row still breaks its successor.
	forged := rows[1]
	forged.Tool = "forged"
	if forged.Hash, err = forged.computeHash(); err != nil {
		t.Fatal(err)
	}
	forgedLine, err := json.Marshal(forged)
	if err != nil {
		t.Fatal(err)
	}
	for name, tampered := range map[string]string{
		"edited":    strings.Replace(string(data), `"exit_code":0`, `"exit_code":1`, 1),
		"removed":   strings.Join(lines[1:], ""),
		"rehashed":  lines[0] + string(forgedLine) + "\n" + strings.Join(lines[2:], ""),
		"reordered": lines[1] + lines[0] + strings.Join(lines[2:], ""),
	} {
		if err := os.WriteFile(path, []byte(tampered), 0o644); err != nil {
			t.Fatal(err)
		}
		if _, err := OpenAudit(dir).Verified(); err == nil {
			t.Errorf("%s log passed verification", name)
		}
	}
}

func TestCompileContext(t *testing.T) {
	var ds []DecisionRecord
	for i := range 50 {
		ds = append(ds, DecisionRecord{ID: fmt.Sprintf("D%04d", i+1), Category: CatScopeConstraint, Decision: fmt.Sprint("decision-", i+1, "\nx"), Enforce: "rule"})
	}
	ds = append(ds, DecisionRecord{ID: "D0051", Category: CatFallbackEvent, Decision: "switched", Enforce: "none"})
	s := validSpec()
	full, err := CompileContext(s, ds, 1<<20)
	if err != nil {
		t.Fatal(err)
	}
	if again, err := CompileContext(s, ds, 1<<20); err != nil || again != full {
		t.Fatal("compilation is not deterministic")
	}
	for _, want := range []string{"Fix the parser", "1. tests pass", "docs/", "decision-1 x", "decision-50 x"} {
		if !strings.Contains(full, want) {
			t.Errorf("missing %q", want)
		}
	}
	if strings.Contains(full, "switched") {
		t.Error("fallback events must not reach the prompt")
	}

	short, err := CompileContext(s, ds, 600)
	if err != nil {
		t.Fatal(err)
	}
	if len(short) > 600 || !strings.Contains(short, "decision-50 x") || strings.Contains(short, "decision-1 x") || !strings.Contains(short, "older decisions omitted") {
		t.Errorf("bounded context is wrong (%d bytes):\n%s", len(short), short)
	}
	if _, err := CompileContext(s, ds, 40); err == nil {
		t.Error("a spec that does not fit must be an error")
	}
	if _, err := CompileContext(s, ds, 0); err == nil {
		t.Error("missing limit accepted")
	}
}
