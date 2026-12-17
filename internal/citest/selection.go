package citest

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"path"
	"path/filepath"
	"reflect"
	"regexp"
	"slices"
	"strings"
	"unicode/utf8"
)

type Event struct {
	Name, Base, Head, Ref, Author string
	Full                          bool
	Labels                        []string
	PullRequest                   *PullRequest
	MetadataError                 string
}

// PullRequest is event metadata, distinct from Head: CI tests the synthetic
// merge checkout, whose second parent must be this PR's source revision.
type PullRequest struct {
	Number              int
	Head, Base, BaseRef string
}

const (
	manifestSchema = 2
	ScopeStandard  = "standard"
	ScopeDocsOnly  = "docs-only"
	DocsOnlyReason = "Every changed file is verified Markdown under docs/ with no product checks required."
)

type Manifest struct {
	Schema    int                 `json:"schema"`
	Head      string              `json:"head"`
	Base      string              `json:"base"`
	Mode      string              `json:"mode"`
	Scope     string              `json:"scope"`
	Deep      bool                `json:"deep"`
	Reason    string              `json:"reason"`
	EmptyOK   bool                `json:"empty_ok"`
	Toolchain string              `json:"toolchain"`
	Module    string              `json:"module"`
	Packages  map[string][]string `json:"packages"`
	Census    map[string][]string `json:"census"`
	Targets   []Target            `json:"targets"`
	Matrix    Matrix              `json:"matrix"`
	MacOS     MacOSSelection      `json:"macos"`
	SHA256    string              `json:"sha256,omitempty"`
}

func (m Manifest) Seal() string {
	m.SHA256 = ""
	data, _ := json.Marshal(m)
	sum := sha256.Sum256(data)
	return hex.EncodeToString(sum[:])
}
func DecodeManifest(data []byte) (Manifest, error) {
	var m Manifest
	var fields map[string]json.RawMessage
	if err := json.Unmarshal(data, &fields); err != nil {
		return m, err
	}
	keys := []string{"schema", "head", "base", "mode", "scope", "deep", "reason", "empty_ok", "toolchain", "module", "packages", "census", "targets", "matrix", "macos", "sha256"}
	if len(fields) != len(keys) {
		return m, fmt.Errorf("incomplete test selection manifest")
	}
	for _, key := range keys {
		raw, ok := fields[key]
		if !ok || bytes.Equal(bytes.TrimSpace(raw), []byte("null")) {
			return m, fmt.Errorf("missing or null manifest field %s", key)
		}
	}
	decoder := json.NewDecoder(bytes.NewReader(data))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(&m); err != nil {
		return m, err
	}
	return m, nil
}

type Planner struct {
	Root    string
	Env     []string
	command commandFunc
}

func NewPlanner(root string) *Planner {
	if abs, err := filepath.Abs(root); err == nil {
		root = abs
	}
	return &Planner{Root: root, Env: os.Environ(), command: metadataCommand}
}

// exec runs a metadata command (git) in the checkout under test. It is not
// built through internal/gitcmd: this planner runs only in CI, against
// Gortex's own checkout, never inside a repository Gortex indexes.
func (p *Planner) exec(ctx context.Context, env []string, args ...string) (string, error) {
	fn := p.command
	if fn == nil {
		fn = metadataCommand
	}
	out, err := fn(ctx, p.Root, baseEnv(env), args...)
	if err == nil && !utf8.Valid(out) {
		err = fmt.Errorf("non-UTF8 metadata")
	}
	return strings.TrimSpace(string(out)), err
}

type Change struct {
	Status string
	Paths  []string
}

var commitSHA = regexp.MustCompile(`^[0-9a-f]{40,64}$`)

// testedMergeBase selects only the verified integration's first parent for
// changed-file discovery. Dependency discovery and manifest validation still
// use the checked-out merge, including changes that arrived on main meanwhile.
func (p *Planner) testedMergeBase(ctx context.Context, event Event) (string, error) {
	if event.MetadataError != "" {
		return "", fmt.Errorf("unavailable pull-request metadata: %s", event.MetadataError)
	}
	pr := event.PullRequest
	if pr == nil || pr.Number <= 0 || pr.BaseRef != "main" || event.Author == "" || event.Ref != fmt.Sprintf("refs/pull/%d/merge", pr.Number) {
		return "", fmt.Errorf("unverified pull-request merge event")
	}
	if !commitSHA.MatchString(event.Base) || !commitSHA.MatchString(event.Head) || !commitSHA.MatchString(pr.Head) || pr.Base != event.Base {
		return "", fmt.Errorf("invalid or inconsistent pull-request revisions")
	}
	actual, err := p.exec(ctx, p.Env, "git", "rev-parse", "HEAD")
	if err != nil {
		return "", err
	}
	if actual != event.Head {
		return "", fmt.Errorf("checkout does not match the event revision")
	}
	text, err := p.exec(ctx, p.Env, "git", "show", "--no-patch", "--format=%P", event.Head)
	if err != nil {
		return "", err
	}
	parents := strings.Fields(text)
	if len(parents) != 2 || !commitSHA.MatchString(parents[0]) || !commitSHA.MatchString(parents[1]) {
		return "", fmt.Errorf("tested pull-request revision is not a two-parent merge")
	}
	if parents[1] != pr.Head {
		return "", fmt.Errorf("tested merge second parent does not match the pull-request head")
	}
	// A normal base advance preserves ancestry. Rewrites or unrelated metadata
	// are uncertain, so retain the full-suite fallback rather than guessing.
	if _, err := p.exec(ctx, p.Env, "git", "merge-base", "--is-ancestor", event.Base, parents[0]); err != nil {
		return "", fmt.Errorf("tested merge base is not descended from the event base: %w", err)
	}
	return parents[0], nil
}

func (p *Planner) Changes(ctx context.Context, base, head string) ([]Change, error) {
	if !commitSHA.MatchString(base) || !commitSHA.MatchString(head) {
		return nil, fmt.Errorf("missing or invalid comparison revisions")
	}
	for _, rev := range []string{base, head} {
		out, err := p.exec(ctx, p.Env, "git", "rev-parse", "--verify", rev+"^{commit}")
		if err != nil {
			return nil, err
		}
		if out != rev {
			return nil, fmt.Errorf("comparison revision is not an exact commit")
		}
	}
	actual, err := p.exec(ctx, p.Env, "git", "rev-parse", "HEAD")
	if err != nil {
		return nil, err
	}
	if actual != head {
		return nil, fmt.Errorf("checkout does not match the event revision")
	}
	ancestor, err := p.exec(ctx, p.Env, "git", "merge-base", base, head)
	if err != nil {
		return nil, err
	}
	// Do not trim status output: trailing whitespace can be part of a path.
	fn := p.command
	if fn == nil {
		fn = metadataCommand
	}
	out, err := fn(ctx, p.Root, baseEnv(p.Env), "git", "diff", "--name-status", "-z", "--find-renames", ancestor, head, "--")
	if err != nil {
		return nil, err
	}
	if !utf8.Valid(out) {
		return nil, fmt.Errorf("non-UTF8 Git paths")
	}
	return parseChanges(out)
}
func parseChanges(out []byte) ([]Change, error) {
	changes := []Change{}
	fields := strings.Split(string(out), "\x00")
	for len(fields) > 0 && fields[0] != "" {
		status := fields[0]
		fields = fields[1:]
		n := 1
		if strings.HasPrefix(status, "R") || strings.HasPrefix(status, "C") {
			n = 2
		}
		if len(fields) < n {
			return nil, fmt.Errorf("incomplete NUL-delimited Git diff")
		}
		for _, name := range fields[:n] {
			if name == "" {
				return nil, fmt.Errorf("empty Git path")
			}
		}
		changes = append(changes, Change{status, append([]string{}, fields[:n]...)})
		fields = fields[n:]
	}
	if len(fields) != 1 || fields[0] != "" {
		return nil, fmt.Errorf("invalid Git diff terminator")
	}
	return changes, nil
}
func ordinaryChange(c Change) error {
	if len(c.Paths) != 1 || (c.Status != "A" && c.Status != "M") {
		return fmt.Errorf("full fallback for %s: %s", c.Status, strings.Join(c.Paths, " -> "))
	}
	name := c.Paths[0]
	if ordinaryDocumentationPath(name) {
		return nil // filesystem and metadata qualification still required by Select
	}
	if !strings.HasSuffix(name, ".go") || strings.HasPrefix(name, "scripts/") || strings.HasPrefix(name, ".github/") || strings.HasPrefix(name, "internal/citest/") {
		return fmt.Errorf("full fallback for %s: %s", c.Status, name)
	}
	return nil
}

// A zero input marks an embedded, cgo or inconsistently classified file.
type goInput struct {
	owner    string
	testOnly bool
}

type Graph struct {
	Module        string
	Census        map[string][]string
	reverse       map[string]set // production imports, including dependencies of test helpers
	testConsumers map[string]set // internal and external tests of root packages
	owners        map[string]goInput
	testEmbeds    map[string]set
	trackedTests  set
	packageDirs   map[string]packageDirectory
	builds        int
	documentation map[string]string // verified path to owning package; empty for unowned docs
}

type packageDirectory struct {
	owner  string // empty if different import paths mapped to this directory
	builds int
}
type goPackage struct {
	ImportPath, Dir                                                                                                               string
	Module                                                                                                                        *struct{ Main bool }
	Incomplete                                                                                                                    bool
	Error                                                                                                                         json.RawMessage
	DepsErrors                                                                                                                    []json.RawMessage
	Imports, TestImports, XTestImports, GoFiles, CgoFiles, TestGoFiles, XTestGoFiles, EmbedFiles, TestEmbedFiles, XTestEmbedFiles []string
	TestEmbedPatterns, XTestEmbedPatterns                                                                                         []string
}

func decodePackages(text string) ([]goPackage, error) {
	d := json.NewDecoder(strings.NewReader(text))
	rows := []goPackage{}
	for {
		var row goPackage
		err := d.Decode(&row)
		if err == io.EOF {
			break
		}
		if err != nil {
			return nil, err
		}
		if row.ImportPath == "" || row.Dir == "" || row.Incomplete || len(row.Error) > 0 && !bytes.Equal(row.Error, []byte("null")) || len(row.DepsErrors) > 0 {
			return nil, fmt.Errorf("incomplete Go dependency graph")
		}
		rows = append(rows, row)
	}
	if len(rows) == 0 {
		return nil, fmt.Errorf("empty Go package census")
	}
	return rows, nil
}
func addEdge(edges map[string]set, from, to string) {
	if edges[from] == nil {
		edges[from] = set{}
	}
	edges[from].add(to)
}
func (p *Planner) Discover(ctx context.Context) (Graph, error) {
	var g Graph
	if envValue(baseEnv(p.Env), "GOFLAGS") != "" || envValue(baseEnv(p.Env), "GOEXPERIMENT") != "" || envValue(baseEnv(p.Env), "GOWORK") != "" && envValue(baseEnv(p.Env), "GOWORK") != "off" {
		return g, fmt.Errorf("unsupported GOFLAGS, GOEXPERIMENT or workspace context")
	}
	policy, err := LoadPolicy()
	if err != nil {
		return g, err
	}
	mod, err := os.CreateTemp(p.Root, ".ci-selection-*.mod")
	if err != nil {
		return g, err
	}
	name := mod.Name()
	defer func() { _ = os.Remove(name) }()
	if err := mod.Close(); err != nil {
		return g, err
	}
	sum := strings.TrimSuffix(name, ".mod") + ".sum"
	defer func() { _ = os.Remove(sum) }()
	data, err := os.ReadFile(filepath.Join(p.Root, "go.mod"))
	if err != nil {
		return g, err
	}
	if err = os.WriteFile(name, data, 0600); err != nil {
		return g, err
	}
	data, err = os.ReadFile(filepath.Join(p.Root, "go.sum"))
	if err == nil {
		if err = os.WriteFile(sum, data, 0600); err != nil {
			return g, err
		}
	} else if !os.IsNotExist(err) {
		return g, err
	}
	flags := []string{"-mod=readonly", "-modfile=" + name}
	args := append([]string{"go", "list"}, flags...)
	module, err := p.exec(ctx, p.Env, append(args, "-m")...)
	if err != nil {
		return g, err
	}
	if module == "" || strings.Contains(module, "\n") {
		return g, fmt.Errorf("ambiguous module identity")
	}
	g = Graph{
		Module: module, Census: map[string][]string{},
		reverse: map[string]set{}, testConsumers: map[string]set{},
		owners: map[string]goInput{}, testEmbeds: map[string]set{}, packageDirs: map[string]packageDirectory{},
	}
	root, err := filepath.Abs(p.Root)
	if err != nil {
		return g, err
	}
	root, err = filepath.EvalSymlinks(root)
	if err != nil {
		return g, err
	}
	for _, target := range policy.Targets {
		var previous []string
		for _, race := range []bool{false, true} {
			env := withEnv(baseEnv(p.Env), map[string]string{"GOOS": target.GOOS, "GOARCH": target.GOARCH, "CGO_ENABLED": "1", "GOWORK": "off"})
			listing := append([]string{"go", "list"}, flags...)
			if race {
				listing = append(listing, "-race")
			}
			out, err := p.exec(ctx, env, append(append([]string{}, listing...), "-json", "./...")...)
			if err != nil {
				return g, err
			}
			rows, err := decodePackages(out)
			if err != nil {
				return g, err
			}
			tests := set{}
			for _, row := range rows {
				for _, imports := range [][]string{row.TestImports, row.XTestImports} {
					for _, dep := range imports {
						tests.add(dep)
						addEdge(g.testConsumers, dep, row.ImportPath)
					}
				}
			}
			depArgs := append(append([]string{}, listing...), "-deps", "-json", "./...")
			depArgs = append(depArgs, tests.sorted()...)
			out, err = p.exec(ctx, env, depArgs...)
			if err != nil {
				return g, err
			}
			deps, err := decodePackages(out)
			if err != nil {
				return g, err
			}
			for _, row := range deps {
				for _, dep := range row.Imports {
					addEdge(g.reverse, dep, row.ImportPath)
				}
			}
			g.builds++
			census := set{}
			for _, row := range rows {
				if row.Module == nil || !row.Module.Main || census.has(row.ImportPath) {
					return g, fmt.Errorf("invalid root Go package census")
				}
				census.add(row.ImportPath)
				dir, err := filepath.EvalSymlinks(row.Dir)
				if err != nil {
					return g, err
				}
				relative, err := filepath.Rel(root, dir)
				if err != nil || relative == ".." || strings.HasPrefix(relative, ".."+string(filepath.Separator)) {
					return g, fmt.Errorf("package outside checkout")
				}
				key := filepath.ToSlash(relative)
				pkg := g.packageDirs[key]
				if pkg.builds == 0 {
					pkg.owner = row.ImportPath
				} else if pkg.owner != row.ImportPath {
					pkg.owner = ""
				}
				pkg.builds++
				g.packageDirs[key] = pkg
				own := func(files []string, input goInput) {
					for _, file := range files {
						name := path.Join(key, filepath.ToSlash(file))
						if prior, ok := g.owners[name]; ok && prior != input {
							g.owners[name] = goInput{}
						} else {
							g.owners[name] = input
						}
					}
				}
				own(row.EmbedFiles, goInput{})
				own(row.TestEmbedFiles, goInput{})
				own(row.XTestEmbedFiles, goInput{})
				own(row.CgoFiles, goInput{})
				own(row.GoFiles, goInput{owner: row.ImportPath})
				test := goInput{owner: row.ImportPath, testOnly: true}
				own(row.TestGoFiles, test)
				own(row.XTestGoFiles, test)
				for _, patterns := range [][]string{row.TestEmbedPatterns, row.XTestEmbedPatterns} {
					for _, pattern := range patterns {
						addEdge(g.testEmbeds, key, strings.TrimPrefix(pattern, "all:"))
					}
				}
			}
			current := census.sorted()
			if previous != nil && !slices.Equal(previous, current) {
				return g, fmt.Errorf("race-specific package census requires full testing")
			}
			previous = current
		}
		g.Census[target.Runner] = previous
	}
	return g, nil
}

var specialDirective = regexp.MustCompile(`(?m)^//(?:go:generate|go:embed| Code generated.*DO NOT EDIT)`)

// Without -test, go list reports test embed patterns but may omit the
// resolved files. A pattern can match the file or a directory containing it.
func (g Graph) embeddedByTest(name string) bool {
	for dir, patterns := range g.testEmbeds {
		rel := name
		if dir != "." {
			var ok bool
			rel, ok = strings.CutPrefix(name, dir+"/")
			if !ok {
				continue
			}
		}
		for ; rel != "."; rel = path.Dir(rel) {
			for pattern := range patterns {
				if match, err := path.Match(pattern, rel); err != nil || match {
					return true
				}
			}
		}
	}
	return false
}

// Match the files read by TestDocsAdapterCountMatchesRegistry and
// TestDoctorProbesEveryAdapterThatExposesInspect. The root README already
// requires full testing. The doctor scan visits one directory per adapter.
func cliAuditInput(name string) bool {
	switch name {
	case "docs/agents.md", "docs/skills.md":
		return true
	}
	rel, ok := strings.CutPrefix(name, "internal/agents/")
	return ok && strings.Count(rel, "/") == 1 && strings.HasSuffix(rel, ".go") && !strings.HasSuffix(rel, "_test.go")
}

func (g Graph) Select(root string, changes []Change) (map[string][]string, error) {
	selected, tests := set{}, set{}
	var cliInput string
	for _, change := range changes {
		if err := ordinaryChange(change); err != nil {
			return nil, err
		}
		path := change.Paths[0]
		if cliInput == "" && cliAuditInput(path) {
			cliInput = path
		}
		if ordinaryDocumentationPath(path) {
			if err := g.validateDocumentation(root, path); err != nil {
				return nil, err
			}
			if owner := g.documentation[path]; owner != "" {
				selected.add(owner)
			}
			continue
		}
		input := g.owners[path]
		if input.owner == "" || input.testOnly != strings.HasSuffix(path, "_test.go") || g.embeddedByTest(path) {
			return nil, fmt.Errorf("unmapped, inconsistent, unsupported build-tag, embedded, or cgo input: %s", path)
		}
		file := filepath.Join(root, filepath.FromSlash(path))
		if input.testOnly {
			info, err := os.Lstat(file)
			if err != nil || !info.Mode().IsRegular() || !g.trackedTests.has(path) {
				return nil, fmt.Errorf("test input is not a regular tracked file: %s", path)
			}
		}
		data, err := os.ReadFile(file)
		if err != nil {
			return nil, err
		}
		if !utf8.Valid(data) || specialDirective.Match(data) {
			return nil, fmt.Errorf("generated, embedded or invalid UTF-8 input: %s", path)
		}
		if input.testOnly {
			tests.add(input.owner)
		} else {
			selected.add(input.owner)
		}
	}
	// Finish production propagation before adding test consumers. A package
	// reached both ways must still propagate to its own importers.
	production := make([]string, 0, len(selected))
	for name := range selected {
		production = append(production, name)
	}
	for i := 0; i < len(production); i++ {
		for importer := range g.reverse[production[i]] {
			if !selected.has(importer) {
				selected.add(importer)
				production = append(production, importer)
			}
		}
	}
	for _, name := range production {
		for consumer := range g.testConsumers[name] {
			selected.add(consumer)
		}
	}
	// Compute test-import cuts before adding the changed tests themselves.
	// Test-only edits can also bypass the graph schema audit, which reads
	// test sources directly. The daemon log audit only reads production Go.
	cutTestImport := len(selected) > len(production)
	for owner := range tests {
		selected.add(owner)
	}
	var sourceAudits []string
	if cutTestImport {
		sourceAudits = []string{g.Module + "/internal/graph", g.Module + "/internal/daemon"}
	} else if g.skipsTestOwnerImporters(tests, selected) {
		sourceAudits = []string{g.Module + "/internal/graph"}
	}
	var cliAudit string
	if cliInput != "" {
		cliAudit = g.Module + cliPackageSuffix
	}
	byTarget := make(map[string][]string, len(g.Census))
	for target, names := range g.Census {
		if cliAudit != "" {
			if _, ok := slices.BinarySearch(names, cliAudit); !ok {
				return nil, fmt.Errorf("missing CLI audit package on %s for %s", target, cliInput)
			}
		}
		// With Go changes, an audit on an otherwise empty target could
		// mask the rescue of packages that only build on macOS.
		includeAudits := (len(sourceAudits) > 0 || cliAudit != "") && (len(selected) == 0 || slices.ContainsFunc(names, selected.has))
		if includeAudits {
			for _, pkg := range sourceAudits {
				if _, ok := slices.BinarySearch(names, pkg); !ok {
					return nil, fmt.Errorf("missing source audit package %s on %s", pkg, target)
				}
			}
		}
		out := []string{}
		for _, name := range names {
			if selected.has(name) || includeAudits && (name == cliAudit || slices.Contains(sourceAudits, name)) {
				out = append(out, name)
				delete(tests, name)
			}
		}
		byTarget[target] = out
	}
	if len(tests) != 0 {
		return nil, fmt.Errorf("test owner missing from package census: %s", tests.sorted()[0])
	}
	return byTarget, nil
}

func (g Graph) skipsTestOwnerImporters(tests, selected set) bool {
	for owner := range tests {
		for _, importers := range []set{g.reverse[owner], g.testConsumers[owner]} {
			for importer := range importers {
				if !selected.has(importer) {
					return true
				}
			}
		}
	}
	return false
}

func (p *Planner) trackedTestInputs(ctx context.Context, head string, changes []Change) (set, error) {
	verified := set{}
	for _, change := range changes {
		name := change.Paths[0]
		if !strings.HasSuffix(name, "_test.go") {
			continue
		}
		if err := p.checkTrackedBlob(ctx, head, name); err != nil {
			return nil, err
		}
		verified.add(name)
	}
	return verified, nil
}

func (p *Planner) Plan(ctx context.Context, event Event) (Manifest, error) {
	policy, err := LoadPolicy()
	if err != nil {
		return Manifest{}, err
	}
	// Every full plan is deep except a plain push to main, which leaves the
	// deep-only work (the macOS watcher race job and the bench harness
	// packages) to nightly, manual and ci:full runs.
	m := Manifest{Schema: manifestSchema, Head: event.Head, Base: event.Base, Mode: "full", Scope: ScopeStandard, Deep: true, Packages: map[string][]string{}, Census: map[string][]string{}, Targets: policy.Targets, Matrix: policy.FullMatrix()}
	var changes []Change
	var comparisonBase string
	changesKnown := false
	verifiedDocs := false
	switch {
	case event.Name == "push" && !event.Full:
		m.Deep = false
		m.Reason = "full suite for push; the macOS watcher race job and bench harness tests run nightly, on manual runs and under ci:full"
	case event.Name != "pull_request":
		m.Reason = "full suite for " + event.Name
	case event.Full || slices.Contains(event.Labels, "ci:full"):
		m.Reason = "explicit full-suite override"
	case event.Author == "dependabot[bot]":
		m.Reason = "full suite for Dependabot dependency updates"
	default:
		comparisonBase, err = p.testedMergeBase(ctx, event)
		if err == nil {
			m.Base = comparisonBase
			changes, err = p.Changes(ctx, comparisonBase, event.Head)
			changesKnown = err == nil
		}
		if err == nil {
			for _, c := range changes {
				if err = ordinaryChange(c); err != nil {
					break
				}
			}
		}
		if err == nil {
			var g Graph
			g, err = p.Discover(ctx)
			if err == nil {
				g.documentation, err = p.documentationInputs(ctx, event.Head, changes, g)
			}
			if err == nil {
				g.trackedTests, err = p.trackedTestInputs(ctx, event.Head, changes)
			}
			if err == nil {
				var selected map[string][]string
				selected, err = g.Select(p.Root, changes)
				if err == nil {
					m.Toolchain, err = p.exec(ctx, p.Env, "go", "env", "GOVERSION")
					if err == nil {
						m.Mode = "affected"
						m.Module = g.Module
						m.Census = g.Census
						m.Packages = selected
						m.EmptyOK = true
						for _, names := range selected {
							if len(names) != 0 {
								m.EmptyOK = false
								break
							}
						}
						m.Matrix = policy.SelectedMatrix(m.Module, m.Packages)
						m.Reason = "production changes, their importers and test consumers, test-only owners and applicable source audits"
						for _, change := range changes {
							name := change.Paths[0]
							if owner := g.documentation[name]; owner != "" {
								m.Reason += fmt.Sprintf("; %s owned by %s", name, owner)
							}
						}
						if m.EmptyOK {
							verifiedDocs = g.onlyProductIndependentDocs(changes)
							m.Reason = "explicit empty package selection; standard CI checks still required"
						}
					}
				}
			}
		}
		if err != nil {
			m.Reason = err.Error()
		}
	}
	if m.Mode == "affected" {
		m.Deep = false
	} else {
		m.Matrix = policy.fullMatrixFor(m.Deep)
	}
	m.MacOS = p.planMacOS(ctx, event, comparisonBase, changes, changesKnown)
	planned := m.Matrix
	m.Matrix = policy.planMatrix(planned, m.MacOS.Selected)
	if len(m.Matrix.Include) == 0 && len(planned.Include) > 0 {
		// Every selected package builds only on macOS: running nothing would
		// pass a change that no job tested.
		m.MacOS.Selected = true
		m.MacOS.Reason = "selected packages have test jobs only on macOS; " + m.MacOS.Reason
		m.Matrix = planned
	}
	if verifiedDocs && !m.MacOS.Selected && len(m.Matrix.Include) == 0 {
		m.Scope = ScopeDocsOnly
		m.Reason = DocsOnlyReason
	}
	if err := ctx.Err(); err != nil {
		return Manifest{}, err
	}
	m.SHA256 = m.Seal()
	return m, nil
}
func (p *Planner) Validate(ctx context.Context, m Manifest, target string, packages []string) ([]string, error) {
	policy, err := LoadPolicy()
	if err != nil {
		return nil, err
	}
	if m.SHA256 != m.Seal() {
		return nil, fmt.Errorf("test selection integrity check failed")
	}
	if m.Schema != manifestSchema || (m.Mode != "full" && m.Mode != "affected") || (m.Mode == "affected" && m.Deep) || m.Reason == "" || m.MacOS.Reason == "" {
		return nil, fmt.Errorf("invalid test selection manifest")
	}
	if !m.ValidJobScope() {
		return nil, fmt.Errorf("invalid test selection scope")
	}
	if !slices.Equal(m.Targets, policy.Targets) {
		return nil, fmt.Errorf("selection policy does not match checkout")
	}
	head, err := p.exec(ctx, p.Env, "git", "rev-parse", "HEAD")
	if err != nil {
		return nil, err
	}
	if head != m.Head {
		return nil, fmt.Errorf("stale test selection revision")
	}
	if m.Mode == "full" {
		if m.EmptyOK || len(m.Packages) != 0 || len(m.Census) != 0 || m.Module != "" || m.Toolchain != "" || !slices.Equal(m.Matrix.Include, policy.planMatrix(policy.fullMatrixFor(m.Deep), m.MacOS.Selected).Include) {
			return nil, fmt.Errorf("incomplete full-suite manifest")
		}
		return nil, nil
	}
	var native *Target
	for i := range policy.Targets {
		if policy.Targets[i].Runner == target {
			native = &policy.Targets[i]
		}
	}
	if native == nil {
		return nil, fmt.Errorf("unknown selection target")
	}
	version, err := p.exec(ctx, p.Env, "go", "env", "GOVERSION")
	if err != nil {
		return nil, err
	}
	if version != m.Toolchain {
		return nil, fmt.Errorf("native Go toolchain does not match selection")
	}
	module, err := p.exec(ctx, p.Env, "go", "list", "-m")
	if err != nil {
		return nil, err
	}
	if module != m.Module {
		return nil, fmt.Errorf("module identity does not match selection")
	}
	actual, err := p.exec(ctx, p.Env, "go", "env", "GOOS", "GOARCH", "CGO_ENABLED")
	if err != nil {
		return nil, err
	}
	if actual != native.GOOS+"\n"+native.GOARCH+"\n1" || envValue(p.Env, "GOFLAGS") != "" || envValue(baseEnv(p.Env), "GOEXPERIMENT") != "" {
		return nil, fmt.Errorf("native build context changed; use CI_FULL_TESTS=true to run full")
	}
	if len(m.Census) != len(policy.Targets) || len(m.Packages) != len(policy.Targets) {
		return nil, fmt.Errorf("incomplete target census")
	}
	hasSelected := false
	for _, t := range policy.Targets {
		names, ok := m.Census[t.Runner]
		sel, selOK := m.Packages[t.Runner]
		if !ok || !selOK || sel == nil || len(names) == 0 || !slices.Equal(names, newSet(names).sorted()) || !slices.Equal(sel, newSet(sel).sorted()) {
			return nil, fmt.Errorf("invalid selected package census")
		}
		all := newSet(names)
		hasSelected = hasSelected || len(sel) > 0
		for _, name := range sel {
			if !all.has(name) {
				return nil, fmt.Errorf("selected package outside census")
			}
		}
	}
	if m.EmptyOK == hasSelected {
		return nil, fmt.Errorf("explicit empty selection disagrees with selected packages")
	}
	actualPackages := append([]string{}, packages...)
	slices.Sort(actualPackages)
	if !slices.Equal(actualPackages, m.Census[target]) {
		return nil, fmt.Errorf("native package census changed; refusing incomplete selection")
	}
	if !reflect.DeepEqual(m.Matrix, policy.planMatrix(policy.SelectedMatrix(m.Module, m.Packages), m.MacOS.Selected)) {
		return nil, fmt.Errorf("selected matrix does not cover selected packages")
	}
	if len(m.Matrix.Include) == 0 && hasSelected {
		return nil, fmt.Errorf("selected packages have no test jobs")
	}
	return append([]string{}, m.Packages[target]...), nil
}

// ValidJobScope checks the same scheduling fields in the sealed manifest and
// in the plan outputs consumed by CI result. EmptyOK alone proves no scope.
func (m Manifest) ValidJobScope() bool {
	switch m.Scope {
	case ScopeStandard:
		return strings.TrimSpace(m.Reason) != "" && m.Reason != DocsOnlyReason
	case ScopeDocsOnly:
		return m.Reason == DocsOnlyReason && m.Mode == "affected" && m.EmptyOK && !m.Deep && !m.MacOS.Selected && len(m.Matrix.Include) == 0
	default:
		return false
	}
}

func (m Manifest) Summary() string {
	var b strings.Builder
	fmt.Fprintf(&b, "## Test selection\n\nMode: **%s**\n\nScope: **%s**\n\n%s\n\nTest jobs: **%d**\n\n", m.Mode, m.Scope, m.Reason, len(m.Matrix.Include))
	if m.Mode == "full" {
		deep := "included"
		if !m.Deep {
			deep = "omitted (run nightly, manually or with ci:full)"
		}
		fmt.Fprintf(&b, "Deep-only work (macOS watcher race job, bench harness tests): **%s**\n\n", deep)
	}
	keys := make([]string, 0, len(m.Packages))
	for key := range m.Packages {
		keys = append(keys, key)
	}
	slices.Sort(keys)
	for _, target := range keys {
		names := m.Packages[target]
		fmt.Fprintf(&b, "### %s: %d / %d packages\n\n", target, len(names), len(m.Census[target]))
		if len(names) == 0 {
			b.WriteString("- No selected packages.\n")
		}
		for _, name := range names {
			fmt.Fprintf(&b, "- `%s`\n", name)
		}
		b.WriteByte('\n')
	}
	macOS := "omitted"
	if m.MacOS.Selected {
		macOS = "selected"
	}
	fmt.Fprintf(&b, "macOS test partitions: **%s** (%s)\n\n", macOS, m.MacOS.Reason)
	for i, match := range m.MacOS.Matched {
		if i == 20 {
			fmt.Fprintf(&b, "- ... %d more in test-selection.json\n", len(m.MacOS.Matched)-i)
			break
		}
		fmt.Fprintf(&b, "- `%s`: %s\n", match.Path, match.Rule)
	}
	if len(m.MacOS.Matched) > 0 {
		b.WriteByte('\n')
	}
	if m.Scope == ScopeDocsOnly {
		b.WriteString("Product builds, lint, runtime smoke and benchmarks are skipped. Planning, CI result and separate security checks remain enabled.\n")
	} else {
		b.WriteString("Full lint, builds, the macOS build and security checks remain enabled.\nAffected-run coverage is partial and is not uploaded as whole-repository coverage.\n")
	}
	return b.String()
}
