package tester

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"os"
	"path"
	"regexp"
	"slices"
	"strconv"
	"strings"

	"github.com/slighter12/synklor/internal/workspace"
)

// Finding is one package that the change brings into the build. All facts come
// from manifests and lockfiles, never from the agent that added it.
type Finding struct {
	Key           string   `json:"key"`       // ecosystem:name@version; what a human approves
	Ecosystem     string   `json:"ecosystem"` // go, npm, pypi, or file for formats that are not understood
	Name          string   `json:"name"`
	Version       string   `json:"version"`
	Source        string   `json:"source"`
	Manifest      string   `json:"manifest"`
	InstallScript bool     `json:"install_script"`
	Risks         []string `json:"risks,omitempty"`
	Trusted       bool     `json:"trusted"` // on the configured list and without any risk
}

// opaqueManifests can add packages in formats this gate does not parse. Any
// change to them needs a human.
var opaqueManifests = []string{
	"yarn.lock", "pnpm-lock.yaml", "pnpm-workspace.yaml", "bun.lock", "bun.lockb", ".npmrc", ".yarnrc", ".yarnrc.yml",
	"Pipfile", "Pipfile.lock", "poetry.lock", "uv.lock", "pdm.lock", "pyproject.toml", "setup.py", "setup.cfg", "pip.conf", "environment.yml",
	"Cargo.toml", "Cargo.lock", "Gemfile", "Gemfile.lock", "composer.json", "composer.lock",
	"pom.xml", "build.gradle", "build.gradle.kts", "settings.gradle", "gradle.lockfile", "go.work", "modules.txt",
}

var requirementsFile = regexp.MustCompile(`^(requirements|constraints)[\w.-]*\.(txt|in)$`)

// CheckSupplyChain lists the packages that the worktree adds or upgrades
// compared with the base commit. trusted holds names such as "go:golang.org/x/*".
func CheckSupplyChain(ctx context.Context, w *workspace.Worktree, trusted []string) (found []Finding, err error) {
	changes, err := w.Changes(ctx, w.BaseCommit)
	if err != nil {
		return nil, err
	}
	root, err := os.OpenRoot(w.Path)
	if err != nil {
		return nil, err
	}
	defer func() { err = errors.Join(err, root.Close()) }()

	read := func(rel string) (before, after []byte, err error) {
		if before, _, err = w.ReadAt(ctx, w.BaseCommit, rel); err != nil {
			return nil, nil, err
		}
		if _, err := root.Lstat(rel); err != nil {
			return before, nil, nil // deleted
		}
		after, err = readRegular(root, rel)
		return before, after, err
	}
	for _, c := range changes {
		base := path.Base(c.Path)
		parse := parserFor(base)
		if parse == nil && !slices.Contains(opaqueManifests, base) {
			continue
		}
		before, after, err := read(c.Path)
		if err != nil {
			return nil, err
		}
		if c.Status == "D" {
			continue // removes packages; a missing lockfile fails the build
		}
		if after == nil {
			found = append(found, opaque(c.Path, []byte(c.Path), "it is not a regular file"))
			continue
		}
		if parse == nil {
			found = append(found, opaque(c.Path, after, "this format is not parsed; review the file"))
			continue
		}
		now, err := parse(c.Path, after)
		if err != nil {
			found = append(found, opaque(c.Path, after, "it cannot be parsed: "+err.Error()))
			continue
		}
		old, err := parse(c.Path, before)
		if err != nil {
			old = nil // report everything as new
		}
		for _, f := range now {
			i := slices.IndexFunc(old, func(o Finding) bool { return o.Key == f.Key })
			if i >= 0 && old[i].Source == f.Source && old[i].InstallScript == f.InstallScript {
				continue
			}
			if i >= 0 {
				f.Risks = append(f.Risks, "the same version now has another source or checksum")
			}
			found = append(found, f)
		}
	}
	return merge(found, trusted), nil
}

func parserFor(base string) func(string, []byte) ([]Finding, error) {
	switch {
	case base == "go.mod":
		return parseGoMod
	case base == "go.sum":
		return parseGoSum
	case base == "package.json":
		return parsePackageJSON
	case base == "package-lock.json" || base == "npm-shrinkwrap.json":
		return parsePackageLock
	case requirementsFile.MatchString(base):
		return parseRequirements
	}
	return nil
}

// opaque binds the approval to the exact file content.
func opaque(rel string, content []byte, why string) Finding {
	sum := sha256.Sum256(content)
	f := Finding{Ecosystem: "file", Name: rel, Version: hex.EncodeToString(sum[:6]), Source: rel, Manifest: rel, Risks: []string{why}}
	f.Key = key(f)
	return f
}

func key(f Finding) string { return f.Ecosystem + ":" + f.Name + "@" + f.Version }

// merge joins duplicates, drops package.json ranges that a lockfile resolves, and
// applies the trust list.
func merge(found []Finding, trusted []string) []Finding {
	locked := map[string]bool{}
	for _, f := range found {
		if f.Ecosystem == "npm" && path.Base(f.Manifest) != "package.json" {
			locked[f.Name] = true
		}
	}
	var out []Finding
	for _, f := range found {
		if path.Base(f.Manifest) == "package.json" && len(f.Risks) == 1 && f.Risks[0] == riskUnlocked && locked[f.Name] {
			continue
		}
		if i := slices.IndexFunc(out, func(o Finding) bool { return o.Key == f.Key }); i >= 0 {
			for _, r := range f.Risks {
				if !slices.Contains(out[i].Risks, r) {
					out[i].Risks = append(out[i].Risks, r)
				}
			}
			out[i].InstallScript = out[i].InstallScript || f.InstallScript
			continue
		}
		out = append(out, f)
	}
	for i, f := range out {
		out[i].Trusted = len(f.Risks) == 0 && !f.InstallScript && slices.ContainsFunc(trusted, func(t string) bool {
			name := f.Ecosystem + ":" + f.Name
			prefix, wildcard := strings.CutSuffix(t, "*")
			return name == t || (wildcard && strings.HasPrefix(name, prefix))
		})
	}
	slices.SortFunc(out, func(a, b Finding) int { return strings.Compare(a.Key, b.Key) })
	return out
}

// parseGoMod understands the directives of go.mod. An unknown one is an error, so
// that future syntax cannot slip through.
func parseGoMod(rel string, data []byte) ([]Finding, error) {
	var out []Finding
	add := func(name, version string, risks ...string) {
		f := Finding{Ecosystem: "go", Name: name, Version: version, Source: "https://" + name, Manifest: rel, Risks: risks}
		f.Key = key(f)
		out = append(out, f)
	}
	block := ""
	for n, line := range strings.Split(string(data), "\n") {
		line, _, _ = strings.Cut(line, "//")
		words := strings.Fields(line)
		if len(words) == 0 {
			continue
		}
		if block != "" && words[0] == ")" {
			block = ""
			continue
		}
		verb := block
		if verb == "" {
			verb, words = words[0], words[1:]
			if len(words) == 1 && words[0] == "(" {
				block = verb
				continue
			}
		}
		for i, w := range words {
			if strings.HasPrefix(w, `"`) || strings.HasPrefix(w, "`") {
				u, err := strconv.Unquote(w)
				if err != nil {
					return nil, fmt.Errorf("line %d: %w", n+1, err)
				}
				words[i] = u
			}
		}
		switch verb {
		case "module", "go", "exclude", "retract", "godebug", "ignore":
		case "toolchain":
			if len(words) != 1 {
				return nil, fmt.Errorf("line %d: malformed toolchain", n+1)
			}
			add("toolchain", words[0], "selects a different Go toolchain")
		case "tool":
			if len(words) != 1 {
				return nil, fmt.Errorf("line %d: malformed tool", n+1)
			}
			add(words[0], "tool", "adds an executable tool")
		case "require":
			if len(words) != 2 {
				return nil, fmt.Errorf("line %d: malformed require", n+1)
			}
			add(words[0], words[1])
		case "replace":
			i := slices.Index(words, "=>")
			if i < 1 || i == len(words)-1 {
				return nil, fmt.Errorf("line %d: malformed replace", n+1)
			}
			add(strings.Join(words[:i], "@")+"=>"+words[i+1], strings.Join(words[i+2:], ""), "replaces the source of "+words[0])
		default:
			return nil, fmt.Errorf("line %d: unknown directive %q", n+1, verb)
		}
	}
	if block != "" {
		return nil, errors.New("unclosed block")
	}
	return out, nil
}

// parseGoSum yields the modules whose checksum the change introduces. A new sum
// for a version that already had one is caught because Source differs.
func parseGoSum(rel string, data []byte) ([]Finding, error) {
	var out []Finding
	for n, line := range strings.Split(string(data), "\n") {
		words := strings.Fields(line)
		if len(words) == 0 {
			continue
		}
		if len(words) != 3 {
			return nil, fmt.Errorf("line %d: malformed checksum", n+1)
		}
		if strings.HasSuffix(words[1], "/go.mod") {
			continue // needed for version selection only; no code of it is built
		}
		f := Finding{Ecosystem: "go", Name: words[0], Version: words[1], Source: words[2], Manifest: rel}
		f.Key = key(f)
		out = append(out, f)
	}
	return out, nil
}

const riskUnlocked = "no lockfile entry pins this package"

func parsePackageJSON(rel string, data []byte) ([]Finding, error) {
	if len(data) == 0 {
		return nil, nil
	}
	var p struct {
		Dependencies         map[string]string
		DevDependencies      map[string]string
		OptionalDependencies map[string]string
		PeerDependencies     map[string]string
		Scripts              map[string]string
		Overrides            json.RawMessage
		Resolutions          json.RawMessage
	}
	if err := json.Unmarshal(data, &p); err != nil {
		return nil, err
	}
	var out []Finding
	for _, deps := range []map[string]string{p.Dependencies, p.DevDependencies, p.OptionalDependencies, p.PeerDependencies} {
		for name, spec := range deps {
			f := Finding{Ecosystem: "npm", Name: name, Version: spec, Source: "package.json range", Manifest: rel, Risks: []string{riskUnlocked}}
			if strings.ContainsAny(spec, ":/") {
				f.Source, f.Risks = spec, append(f.Risks, "is not installed from the npm registry")
			}
			f.Key = key(f)
			out = append(out, f)
		}
	}
	for _, name := range []string{"preinstall", "install", "postinstall", "prepare"} {
		if cmd, ok := p.Scripts[name]; ok {
			f := opaque(rel+"#scripts."+name, []byte(cmd), "runs on install: "+cmd)
			f.InstallScript, f.Manifest = true, rel
			out = append(out, f)
		}
	}
	for name, raw := range map[string]json.RawMessage{"overrides": p.Overrides, "resolutions": p.Resolutions} {
		if len(raw) > 0 {
			f := opaque(rel+"#"+name, raw, "forces other versions of indirect packages")
			f.Manifest = rel
			out = append(out, f)
		}
	}
	return out, nil
}

func parsePackageLock(rel string, data []byte) ([]Finding, error) {
	if len(data) == 0 {
		return nil, nil
	}
	var lock struct {
		LockfileVersion int
		Packages        map[string]struct {
			Name             string
			Version          string
			Resolved         string
			Integrity        string
			Link             bool
			HasInstallScript bool
		}
	}
	if err := json.Unmarshal(data, &lock); err != nil {
		return nil, err
	}
	if lock.LockfileVersion != 2 && lock.LockfileVersion != 3 {
		return nil, fmt.Errorf("lockfileVersion %d is not supported", lock.LockfileVersion)
	}
	var out []Finding
	for where, p := range lock.Packages {
		i := strings.LastIndex(where, "node_modules/")
		if i < 0 {
			continue // the project itself or a workspace member
		}
		name := where[i+len("node_modules/"):]
		if p.Name != "" {
			name = p.Name // installed under an alias
		}
		f := Finding{Ecosystem: "npm", Name: name, Version: p.Version, Source: p.Resolved, Manifest: rel, InstallScript: p.HasInstallScript}
		if p.Link {
			f.Risks = append(f.Risks, "links to a local directory")
		} else {
			u, err := url.Parse(p.Resolved)
			if err != nil || u.Scheme != "https" || u.Host != "registry.npmjs.org" {
				f.Risks = append(f.Risks, "is not installed from the npm registry")
			}
			if p.Integrity == "" {
				f.Risks = append(f.Risks, "has no integrity hash")
			}
		}
		if p.HasInstallScript {
			f.Risks = append(f.Risks, "runs a script on install")
		}
		f.Key = key(f)
		out = append(out, f)
	}
	return out, nil
}

var (
	requirement = regexp.MustCompile(`^([A-Za-z0-9][A-Za-z0-9._-]*)(\[[^\]]*\])?\s*(.*)$`)
	pyNameSep   = regexp.MustCompile(`[-_.]+`)
)

func parseRequirements(rel string, data []byte) ([]Finding, error) {
	var out []Finding
	text := strings.ReplaceAll(strings.ReplaceAll(string(data), "\r\n", "\n"), "\\\n", " ")
	for _, line := range strings.Split(text, "\n") {
		if i := strings.Index(line, "#"); i == 0 || (i > 0 && (line[i-1] == ' ' || line[i-1] == '\t')) {
			line = line[:i]
		}
		if line = strings.TrimSpace(line); line == "" {
			continue
		}
		m := requirement.FindStringSubmatch(line)
		if m == nil { // -r, --index-url, a URL or a path
			f := opaque(rel+"#"+line, []byte(line), "changes where packages come from")
			f.Manifest = rel
			out = append(out, f)
			continue
		}
		spec, _, _ := strings.Cut(m[3], " --hash")
		spec, _, _ = strings.Cut(spec, ";")
		spec = strings.TrimSpace(spec)
		f := Finding{
			Ecosystem: "pypi", Name: strings.ToLower(pyNameSep.ReplaceAllString(m[1], "-")),
			Version: strings.TrimPrefix(spec, "=="), Source: "https://pypi.org", Manifest: rel,
		}
		switch {
		case strings.HasPrefix(spec, "@") || strings.ContainsAny(spec, ":/"):
			f.Source, f.Risks = spec, []string{"is not installed from PyPI"}
		case !strings.HasPrefix(spec, "==") || strings.ContainsAny(spec, "*,"):
			f.Risks = []string{"is not pinned to one version"}
		}
		f.Key = key(f)
		out = append(out, f)
	}
	return out, nil
}
