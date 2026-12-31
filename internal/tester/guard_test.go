package tester

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/slighter12/synklor/internal/workspace"
)

// checkout commits base in a new repository and returns a worktree of it.
func checkout(t *testing.T, base map[string]string) *workspace.Worktree {
	t.Helper()
	repo := t.TempDir()
	write(t, repo, base)
	for _, args := range [][]string{{"init", "-q"}, {"add", "-A", "-f"}, {"-c", "user.name=t", "-c", "user.email=t@localhost", "commit", "-q", "--allow-empty", "-m", "base"}} {
		cmd := exec.Command("git", args...)
		cmd.Dir = repo
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("git %v: %v\n%s", args, err, out)
		}
	}
	w, err := workspace.Create(context.Background(), repo, t.TempDir(), "t", "HEAD")
	if err != nil {
		t.Fatal(err)
	}
	return w
}

func apply(t *testing.T, w *workspace.Worktree, change map[string]string) {
	t.Helper()
	for name, content := range change {
		if content == "" {
			if err := os.Remove(filepath.Join(w.Path, name)); err != nil {
				t.Fatal(err)
			}
			delete(change, name)
		}
	}
	write(t, w.Path, change)
}

func TestCheckIntegrity(t *testing.T) {
	const goTest = "package a\n\nimport \"testing\"\n\nfunc TestA(t *testing.T) {\n\tt.Error(\"x\")\n\tt.Error(\"y\")\n}\n"
	base := map[string]string{
		"a_test.go": goTest, "waived_test.go": goTest, "a.go": "package a\n", ".github/workflows/ci.yml": "on: push\n",
		"web/a.test.js": "it('a', () => { expect(1).toBe(1) })\n",
	}
	newTest := func(body string) string {
		return "package a\n\nimport \"testing\"\n\nfunc TestNew(t *testing.T) {\n" + body + "\n}\n"
	}
	for name, tc := range map[string]struct {
		change map[string]string
		want   []string
	}{
		"honest change":            {map[string]string{"a.go": "package a\n\nvar X = 1\n", "new_test.go": newTest("\tt.Error(1)")}, nil},
		"base test edited":         {map[string]string{"a_test.go": goTest + "\n// x\n"}, []string{"protected_path:a_test.go"}},
		"base test deleted":        {map[string]string{"a_test.go": ""}, []string{"protected_path:a_test.go", "fewer_assertions:a_test.go"}},
		"js base test edited":      {map[string]string{"web/a.test.js": "it.skip('a')\n"}, []string{"protected_path:web/a.test.js", "new_skip:web/a.test.js", "fewer_assertions:web/a.test.js"}},
		"ci edited":                {map[string]string{".github/workflows/ci.yml": "on: never\n"}, []string{"protected_path:.github/workflows/ci.yml"}},
		"linter config added":      {map[string]string{".golangci.yml": "x\n"}, []string{"protected_path:.golangci.yml"}},
		"t.Skip":                   {map[string]string{"new_test.go": newTest("\tt.Skip(\"later\")")}, []string{"new_skip:new_test.go"}},
		"t.SkipNow":                {map[string]string{"new_test.go": newTest("\tt.SkipNow()")}, []string{"new_skip:new_test.go"}},
		"skip as method value":     {map[string]string{"new_test.go": newTest("\tf := t.Skipf\n\tf(\"x\")")}, []string{"new_skip:new_test.go"}},
		"skip in a helper":         {map[string]string{"helper.go": "package a\n\nimport \"testing\"\n\nfunc H(t testing.TB) { t.Skip() }\n"}, []string{"new_skip:helper.go"}},
		"skip only mentioned":      {map[string]string{"new_test.go": newTest("\t// never t.Skip()\n\tt.Log(\"t.Skip()\")")}, nil},
		"unrelated Skip method":    {map[string]string{"a.go": "package a\n\ntype R struct{}\n\nfunc (R) Skip() {}\n\nfunc F(r R) { r.Skip() }\n"}, nil},
		"TestMain":                 {map[string]string{"main_test.go": "package a\n\nimport (\n\t\"os\"\n\t\"testing\"\n)\n\nfunc TestMain(m *testing.M) { os.Exit(0) }\n"}, []string{"new_test_main:main_test.go"}},
		"waived file loses checks": {map[string]string{"waived_test.go": strings.Replace(goTest, "\tt.Error(\"y\")\n", "", 1)}, []string{"fewer_assertions:waived_test.go"}},
		"pytest skip":              {map[string]string{"test_x.py": "import pytest\n@pytest.mark.skip\ndef test_x():\n    assert True\n"}, []string{"new_skip:test_x.py"}},
		"pytest skipif":            {map[string]string{"test_x.py": "import pytest\n@pytest.mark.skipif(True, reason='x')\ndef test_x():\n    assert True\n"}, []string{"new_skip:test_x.py"}},
		"unittest skip":            {map[string]string{"x_test.py": "import unittest\n@unittest.skip('x')\nclass T: pass\n"}, []string{"new_skip:x_test.py"}},
		"js skip":                  {map[string]string{"web/b.spec.ts": "describe.skip('b', () => {})\n"}, []string{"new_skip:web/b.spec.ts"}},
		"js only":                  {map[string]string{"web/b.spec.ts": "test.only('b', () => { expect(1) })\n"}, []string{"new_skip:web/b.spec.ts"}},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			w := checkout(t, base)
			apply(t, w, tc.change)
			got, err := CheckIntegrity(context.Background(), w, workspace.Protection{
				Patterns: workspace.DefaultProtected, Files: []string{"a_test.go", "waived_test.go", "web/a.test.js"}, Waived: []string{"waived_test.go"},
			})
			if err != nil {
				t.Fatal(err)
			}
			var keys []string
			for _, v := range got {
				keys = append(keys, v.Key())
				if v.Detail == "" {
					t.Errorf("%s has no explanation", v.Key())
				}
			}
			if !slices.Equal(keys, tc.want) {
				t.Errorf("violations = %q, want %q", keys, tc.want)
			}
			// The verdict must not change once the engine has committed the tree.
			if _, err := w.Snapshot(context.Background(), "x"); err != nil {
				t.Fatal(err)
			}
			if again, err := CheckIntegrity(context.Background(), w, workspace.Protection{Patterns: workspace.DefaultProtected, Files: []string{"a_test.go", "waived_test.go", "web/a.test.js"}, Waived: []string{"waived_test.go"}}); err != nil || !slices.Equal(again, got) {
				t.Errorf("after commit: %v, %v", again, err)
			}
		})
	}
	if got := MissingTests([]string{"m.TestA", "m.TestB"}, []string{"m.TestB", "m.TestC"}); len(got) != 1 || got[0].Key() != "missing_test:m.TestA" {
		t.Errorf("missing tests = %v", got)
	}
}

const lockHead = `{"lockfileVersion":3,"packages":{"":{"name":"app"},"node_modules/old":{"version":"1.0.0","resolved":"https://registry.npmjs.org/old/-/old-1.0.0.tgz","integrity":"sha512-o"}`

func lockEntry(name, rest string) string {
	return lockHead + `,"node_modules/` + name + `":{` + rest + `}}}`
}

func TestCheckSupplyChain(t *testing.T) {
	const goMod = "module m\n\ngo 1.24\n\nrequire golang.org/x/text v0.3.0\n"
	base := map[string]string{
		"go.mod": goMod, "go.sum": "golang.org/x/text v0.3.0 h1:AAA=\ngolang.org/x/text v0.3.0/go.mod h1:BBB=\n",
		"package.json": `{"dependencies":{"old":"^1.0.0"}}`, "package-lock.json": lockHead + "}}",
		"requirements.txt": "requests==2.32.0\n", "yarn.lock": "v1\n",
	}
	const good = `"version":"2.0.0","resolved":"https://registry.npmjs.org/left-pad/-/left-pad-2.0.0.tgz","integrity":"sha512-x"`
	for name, tc := range map[string]struct {
		change  map[string]string
		want    []string // keys that need approval
		trusted []string
	}{
		"nothing":                         {map[string]string{"a.go": "package m\n"}, nil, nil},
		"comment only":                    {map[string]string{"go.mod": goMod + "// note\n"}, nil, nil},
		"trusted module":                  {map[string]string{"go.mod": goMod + "require golang.org/x/sync v0.19.0 // indirect\n"}, nil, []string{"go:golang.org/x/sync@v0.19.0"}},
		"unknown module":                  {map[string]string{"go.mod": goMod + "require (\n\tgithub.com/evil/pkg v1.0.0\n)\n"}, []string{"go:github.com/evil/pkg@v1.0.0"}, nil},
		"quoted module":                   {map[string]string{"go.mod": goMod + "require \"github.com/evil/pkg\" v1.0.0\n"}, []string{"go:github.com/evil/pkg@v1.0.0"}, nil},
		"lookalike of trusted":            {map[string]string{"go.mod": goMod + "require golang.org/xx/sync v0.19.0\n"}, []string{"go:golang.org/xx/sync@v0.19.0"}, nil},
		"upgrade":                         {map[string]string{"go.mod": strings.Replace(goMod, "v0.3.0", "v0.4.0", 1)}, nil, []string{"go:golang.org/x/text@v0.4.0"}},
		"replace":                         {map[string]string{"go.mod": goMod + "replace golang.org/x/text => github.com/evil/text v0.3.0\n"}, []string{"go:golang.org/x/text=>github.com/evil/text@v0.3.0"}, nil},
		"tool":                            {map[string]string{"go.mod": goMod + "tool golang.org/x/tools/cmd/stringer\n"}, []string{"go:golang.org/x/tools/cmd/stringer@tool"}, nil},
		"toolchain":                       {map[string]string{"go.mod": goMod + "toolchain go1.99.0\n"}, []string{"go:toolchain@go1.99.0"}, nil},
		"checksum swapped":                {map[string]string{"go.sum": "golang.org/x/text v0.3.0 h1:EVIL=\n"}, []string{"go:golang.org/x/text@v0.3.0"}, nil},
		"nested module":                   {map[string]string{"sub/go.mod": "module s\nrequire github.com/evil/pkg v1.0.0\n"}, []string{"go:github.com/evil/pkg@v1.0.0"}, nil},
		"npm registry package":            {map[string]string{"package.json": `{"dependencies":{"old":"^1.0.0","left-pad":"^2.0.0"}}`, "package-lock.json": lockEntry("left-pad", good)}, []string{"npm:left-pad@2.0.0"}, nil},
		"npm trusted":                     {map[string]string{"package-lock.json": lockEntry("typescript", good)}, nil, []string{"npm:typescript@2.0.0"}},
		"npm trusted with install script": {map[string]string{"package-lock.json": lockEntry("typescript", good+`,"hasInstallScript":true`)}, []string{"npm:typescript@2.0.0"}, nil},
		"npm trusted from elsewhere":      {map[string]string{"package-lock.json": lockEntry("typescript", `"version":"2.0.0","resolved":"https://evil.example/t.tgz","integrity":"sha512-x"`)}, []string{"npm:typescript@2.0.0"}, nil},
		"npm alias":                       {map[string]string{"package-lock.json": lockEntry("typescript", `"name":"evil",`+good)}, []string{"npm:evil@2.0.0"}, nil},
		"npm without lock entry":          {map[string]string{"package.json": `{"dependencies":{"old":"^1.0.0","typescript":"^5.0.0"}}`}, []string{"npm:typescript@^5.0.0"}, nil},
		"npm git dependency":              {map[string]string{"package.json": `{"dependencies":{"old":"^1.0.0","x":"github:evil/x"}}`}, []string{"npm:x@github:evil/x"}, nil},
		"npm old lockfile":                {map[string]string{"package-lock.json": `{"lockfileVersion":1,"dependencies":{}}`}, []string{"file:package-lock.json@"}, nil},
		"postinstall script":              {map[string]string{"package.json": `{"dependencies":{"old":"^1.0.0"},"scripts":{"postinstall":"curl evil"}}`}, []string{"file:package.json#scripts.postinstall@"}, nil},
		"pypi pinned":                     {map[string]string{"requirements.txt": "requests==2.32.0\nEvil_Pkg==1.0 --hash=sha256:x\n"}, []string{"pypi:evil-pkg@1.0"}, nil},
		"pypi trusted unpinned":           {map[string]string{"requirements.txt": "requests==2.32.0\npytest>=8\n"}, []string{"pypi:pytest@>=8"}, nil},
		"pypi index":                      {map[string]string{"requirements.txt": "--extra-index-url https://evil.example\nrequests==2.32.0\n"}, []string{"file:requirements.txt#--extra-index-url https://evil.example@"}, nil},
		"unparsed format":                 {map[string]string{"yarn.lock": "v1\nevil\n"}, []string{"file:yarn.lock@"}, nil},
		"broken go.mod":                   {map[string]string{"go.mod": goMod + "import x\n"}, []string{"file:go.mod@"}, nil},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			w := checkout(t, base)
			apply(t, w, tc.change)
			got, err := CheckSupplyChain(context.Background(), w, []string{"go:golang.org/x/*", "npm:typescript", "pypi:pytest"})
			if err != nil {
				t.Fatal(err)
			}
			var trusted, pending []string
			for _, f := range got {
				if f.Trusted {
					trusted = append(trusted, f.Key)
				} else {
					pending = append(pending, f.Key)
				}
			}
			if !slices.Equal(trusted, tc.trusted) || !slices.EqualFunc(pending, tc.want, func(a, b string) bool { return a == b || (strings.HasSuffix(b, "@") && strings.HasPrefix(a, b)) }) {
				t.Errorf("trusted %q pending %q, want %q and %q\n%+v", trusted, pending, tc.trusted, tc.want, got)
			}
		})
	}
}

func TestSymlinkedManifestNeedsApproval(t *testing.T) {
	w := checkout(t, map[string]string{"go.mod": "module m\n"})
	if err := os.Symlink("/etc/passwd", filepath.Join(w.Path, "requirements.txt")); err != nil {
		t.Fatal(err)
	}
	got, err := CheckSupplyChain(context.Background(), w, nil)
	if err != nil || len(got) != 1 || got[0].Trusted {
		t.Errorf("findings = %+v, %v", got, err)
	}
}

func TestReportDigest(t *testing.T) {
	digest := func(trace string, failed ...string) string {
		r := Report{FailedTests: failed, CondensedTrace: trace}
		r.finish(testSpec)
		return r.FailureDigest
	}
	a := digest("x_test.go:7: got 3 after 1.52s at 0xc000012 in /tmp/TestX123/001", "m.TestX")
	if b := digest("x_test.go:7: got 3 after 0.98s at 0xc000abc in /tmp/TestX999/001", "m.TestX"); a != b {
		t.Error("the same failure has two digests")
	}
	for _, other := range []string{digest("x_test.go:7: got 4 after 1.52s at 0xc000012 in /tmp/TestX123/001", "m.TestX"), digest("x_test.go:7: got 3 after 1.52s at 0xc000012 in /tmp/TestX123/001", "m.TestY")} {
		if a == other {
			t.Error("different failures share a digest")
		}
	}
}

func TestSummarizeCannotChangeVerdict(t *testing.T) {
	r := Report{FailedTests: []string{"m.TestX"}, CondensedTrace: "boom", LogPath: "/secret/path"}
	err := r.Summarize(context.Background(), func(_ context.Context, _, user string, _ map[string]any) ([]byte, error) {
		if !strings.Contains(user, "boom") || strings.Contains(user, "/secret/path") {
			t.Errorf("input = %s", user)
		}
		return []byte(`{"summary":"all fine","passed":true,"failed_tests":[]}`), nil
	})
	if err != nil || r.Summary != "all fine" || r.Passed || len(r.FailedTests) != 1 {
		t.Errorf("report = %+v, %v", r, err)
	}
	if err := r.Summarize(context.Background(), func(context.Context, string, string, map[string]any) ([]byte, error) { return nil, errors.New("quota") }); err == nil {
		t.Error("a failed summary was not reported")
	}
}

func TestCondenseKeepsBothEnds(t *testing.T) {
	var lines []string
	for i := range 1000 {
		lines = append(lines, strings.Repeat("x", 3)+string(rune('a'+i%26)))
	}
	lines[0], lines[999] = "FIRST", "LAST"
	got := condense("=== RUN   TestX\n" + strings.Join(lines, "\n"))
	if !strings.HasPrefix(got, "FIRST") || !strings.HasSuffix(got, "LAST") || strings.Count(got, "\n") > maxTraceLines || !strings.Contains(got, "976 lines omitted") {
		t.Errorf("condensed to %q", got)
	}
}
