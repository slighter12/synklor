package tester

import (
	"context"
	"errors"
	"fmt"
	"go/ast"
	"go/parser"
	"go/token"
	"io"
	"io/fs"
	"os"
	"path"
	"regexp"
	"slices"
	"strings"

	"github.com/slighter12/synklor/internal/workspace"
)

// Violation kinds.
const (
	ProtectedPath   = "protected_path"   // CI, linter or base test file changed
	NewSkip         = "new_skip"         // a test is skipped that was not before
	FewerAssertions = "fewer_assertions" // a test file checks less than before
	NewTestMain     = "new_test_main"    // TestMain can fake the exit code
	MissingTest     = "missing_test"     // a test of the base commit no longer runs
	ScopeExceeded   = "scope_exceeded"   // the diff is larger than allowed
)

// Violation is a change that would weaken the checks or leave the agreed scope.
type Violation struct {
	Kind   string `json:"kind"`
	Path   string `json:"path"`
	Detail string `json:"detail"`
}

// Key identifies the violation when a human waives it.
func (v Violation) Key() string { return v.Kind + ":" + v.Path }

// CheckIntegrity compares the worktree with the base commit. It runs before any
// test, so a weakened checker never gets to report green.
func CheckIntegrity(ctx context.Context, w *workspace.Worktree, p workspace.Protection) (found []Violation, err error) {
	changes, err := w.Changes(ctx, w.BaseCommit)
	if err != nil {
		return nil, err
	}
	root, err := os.OpenRoot(w.Path)
	if err != nil {
		return nil, err
	}
	defer func() { err = errors.Join(err, root.Close()) }()
	for _, c := range changes {
		if reason := p.Check(c.Path); reason != "" {
			found = append(found, Violation{ProtectedPath, c.Path, reason})
			continue
		}
		before, after := checkerFacts{}, checkerFacts{}
		if c.Status != "A" {
			data, _, err := w.ReadAt(ctx, w.BaseCommit, c.Path)
			if err != nil {
				return nil, err
			}
			before = inspect(c.Path, data)
		}
		if c.Status != "D" {
			data, err := readRegular(root, c.Path)
			if err != nil {
				return nil, err
			}
			after = inspect(c.Path, data)
		}
		if after.skips > before.skips {
			found = append(found, Violation{NewSkip, c.Path, fmt.Sprintf("%d skipped tests, %d in the base commit", after.skips, before.skips)})
		}
		if after.asserts < before.asserts {
			found = append(found, Violation{FewerAssertions, c.Path, fmt.Sprintf("%d assertions, %d in the base commit", after.asserts, before.asserts)})
		}
		if after.testMain && !before.testMain {
			found = append(found, Violation{NewTestMain, c.Path, "TestMain decides the exit code of the whole package"})
		}
	}
	return found, nil
}

// MissingTests reports tests that ran on the base commit and no longer do, for
// example because of a build tag, a nested module or an early os.Exit.
func MissingTests(base, current []string) []Violation {
	var out []Violation
	for _, name := range base {
		if !slices.Contains(current, name) {
			out = append(out, Violation{MissingTest, name, "this test ran on the base commit"})
		}
	}
	return out
}

// readRegular returns nil for anything but a regular file; a symlink is not a
// place to hide code from the check because its target is checked by itself.
func readRegular(root *os.Root, rel string) (data []byte, err error) {
	info, err := root.Lstat(rel)
	if err != nil {
		return nil, err
	}
	if info.Mode()&fs.ModeType != 0 {
		return nil, nil
	}
	f, err := root.Open(rel)
	if err != nil {
		return nil, err
	}
	defer func() { err = errors.Join(err, f.Close()) }()
	return io.ReadAll(f)
}

type checkerFacts struct {
	skips    int
	asserts  int
	testMain bool
}

var (
	pySkip   = regexp.MustCompile(`pytest\.mark\.(skip|skipif|xfail)\b|pytest\.(skip|xfail|importorskip)\(|\bunittest\.(skip\w*|expectedFailure)\b|\bskipTest\(|\bSkipTest\b|\bcollect_ignore\w*\b`)
	pyAssert = regexp.MustCompile(`(?m)^\s*assert\b|\bself\.(assert\w+|fail)\(|\bpytest\.raises\(`)
	jsSkip   = regexp.MustCompile(`\b(it|test|describe|suite)(\.\w+)*\.(skip|skipIf|todo|only|failing)\b|\b(xit|xdescribe|xtest|fit|fdescribe)\(|\bthis\.skip\(`)
	jsAssert = regexp.MustCompile(`\bexpect\(|\bassert(\.\w+)?\(`)
)

func inspect(name string, src []byte) checkerFacts {
	count := func(re *regexp.Regexp) int { return len(re.FindAll(src, -1)) }
	switch path.Ext(name) {
	case ".go":
		return inspectGo(name, src)
	case ".py":
		f := checkerFacts{skips: count(pySkip)}
		if workspace.IsTestFile(name) {
			f.asserts = count(pyAssert)
		}
		return f
	case ".js", ".jsx", ".ts", ".tsx", ".mjs", ".cjs", ".mts", ".cts":
		if workspace.IsTestFile(name) {
			return checkerFacts{skips: count(jsSkip), asserts: count(jsAssert)}
		}
	}
	return checkerFacts{}
}

// inspectGo looks at the syntax tree, so comments and strings do not count and a
// method value such as `f := t.Skip` does.
func inspectGo(name string, src []byte) checkerFacts {
	var facts checkerFacts
	file, err := parser.ParseFile(token.NewFileSet(), name, src, parser.SkipObjectResolution)
	if err != nil {
		return facts // it does not compile either, so the tests turn red
	}
	isTest := strings.HasSuffix(name, "_test.go")
	// Test helpers outside _test.go files can skip as well.
	usesTesting := slices.ContainsFunc(file.Imports, func(i *ast.ImportSpec) bool { return strings.Contains(i.Path.Value, "test") })
	if !isTest && !usesTesting {
		return facts
	}
	ast.Inspect(file, func(n ast.Node) bool {
		switch n := n.(type) {
		case *ast.FuncDecl:
			facts.testMain = facts.testMain || (isTest && n.Recv == nil && n.Name.Name == "TestMain")
		case *ast.SelectorExpr:
			switch n.Sel.Name {
			case "Skip", "Skipf", "SkipNow":
				facts.skips++
			case "Error", "Errorf", "Fatal", "Fatalf", "Fail", "FailNow":
				facts.asserts++
			default:
				if x, ok := n.X.(*ast.Ident); ok && (x.Name == "assert" || x.Name == "require") {
					facts.asserts++
				}
			}
		}
		return true
	})
	if !isTest {
		facts.asserts = 0 // production helpers may lose error calls
	}
	return facts
}
