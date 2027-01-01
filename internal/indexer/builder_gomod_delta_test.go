//go:build !gortex_indexer_sharded || gortex_indexer_shard2

package indexer

import (
	"archive/zip"
	"context"
	"fmt"
	"io"
	"iter"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"sort"
	"strings"
	"testing"

	"golang.org/x/mod/sumdb/dirhash"

	"github.com/zzet/gortex/internal/graph"
	"github.com/zzet/gortex/internal/graph/store_sqlite"
	"github.com/zzet/gortex/internal/indexer/source"
)

// goModFixtureHead is the fixture's go.mod: a and b are direct requirements,
// and c is imported directly although it is marked indirect, so it has no
// dependency contract node.
const goModFixtureHead = `module example.com/m

go 1.22

require (
	example.org/a v1.0.0
	example.org/b v1.0.0
	example.org/c v1.0.0 // indirect
)
`

// goModFixture is a module whose files mostly import a. One imports b, one
// only a package below b, one c, and one a package below a/v2, which a covers
// for as long as nothing requires a/v2. One imports ab, which nothing requires
// and a does not cover.
func goModFixture() map[string]string {
	tree := map[string]string{
		"go.mod":         goModFixtureHead,
		"useb/b.go":      goModImporter("useb", "b", "example.org/b"),
		"usebsub/b.go":   goModImporter("usebsub", "sub", "example.org/b/sub"),
		"usec/c.go":      goModImporter("usec", "c", "example.org/c"),
		"useav2/a.go":    goModImporter("useav2", "x", "example.org/a/v2/x"),
		"useab/ab.go":    goModImporter("useab", "ab", "example.org/ab"),
		"plain/plain.go": "package plain\n\nfunc Plain() int { return 1 }\n",
	}
	for i := range 6 {
		tree[fmt.Sprintf("usea%d/a.go", i)] = goModImporter(fmt.Sprintf("usea%d", i), "a", "example.org/a")
	}
	return tree
}

func goModImporter(pkg, name, importPath string) string {
	return fmt.Sprintf("package %s\n\nimport %q\n\nfunc Use() int { return %s.Do() }\n", pkg, importPath, name)
}

// goModDirectImporters are the fixture files bound to a dependency contract:
// what any edit of go.mod re-derives when its entries cannot be told apart.
var goModDirectImporters = []string{
	"usea0/a.go", "usea1/a.go", "usea2/a.go", "usea3/a.go", "usea4/a.go", "usea5/a.go",
	"useav2/a.go", "useb/b.go", "usebsub/b.go",
}

// goModEdit is the fixture with old replaced by new in its go.mod.
func goModEdit(t *testing.T, pairs ...string) map[string]string {
	t.Helper()
	tree := goModFixture()
	for i := 0; i < len(pairs); i += 2 {
		if !strings.Contains(tree["go.mod"], pairs[i]) {
			t.Fatalf("the fixture's go.mod does not hold %q", pairs[i])
		}
		tree["go.mod"] = strings.Replace(tree["go.mod"], pairs[i], pairs[i+1], 1)
	}
	return tree
}

// goModLinks renders the module every import of the reader's graph is linked
// to, and the node its file's import edge lands on.
func goModLinks(r graph.Reader) []string {
	var out []string
	for _, edge := range r.AllEdges() {
		if edge.Kind == graph.EdgeDependsOnModule || edge.Kind == graph.EdgeImports {
			out = append(out, fmt.Sprintf("%s -%s-> %s", edge.From, edge.Kind, edge.To))
		}
	}
	sort.Strings(out)
	return out
}

// assertManifestParity compares the served view with a clean index of the
// target tree. What only a manifest's old content declared keeps its node in
// the composed view, with no edge on it, whichever files the build re-derives;
// those nodes are left out of the comparison, and nothing else is.
func assertManifestParity(t *testing.T, composed, flat graph.Reader) {
	t.Helper()
	builderSameStrings(t, "module links", goModLinks(composed), goModLinks(flat))
	builderSameStrings(t, "edges", builderRenderEdges(composed.AllEdges()), builderRenderEdges(flat.AllEdges()))
	nodes := slices.DeleteFunc(composed.AllNodes(), func(n *graph.Node) bool {
		return flat.GetNode(n.ID) == nil && slices.ContainsFunc(rootManifests(), func(m rootManifest) bool {
			return n.FilePath == builderGraphPath(builderRepoPrefix, m.path)
		}) && len(composed.GetInEdges(n.ID)) == 0 && len(composed.GetOutEdges(n.ID)) == 0
	})
	builderSameStrings(t, "nodes", builderRenderNodes(withoutTextFingerprints(nodes)), builderRenderNodes(withoutTextFingerprints(flat.AllNodes())))
}

// withoutTextFingerprints is nodes without the fingerprints of plain text
// files, requirements.txt among them. Any layer that holds an edited one stamps
// them, and a clean index does not.
func withoutTextFingerprints(nodes []*graph.Node) []*graph.Node {
	nodes = slices.Clone(nodes)
	for i, n := range nodes {
		if n.Kind != graph.KindFile || n.Meta["asset_kind"] != "text" {
			continue
		}
		file := *n
		file.Meta = maps.Clone(n.Meta)
		maps.DeleteFunc(file.Meta, func(key string, _ any) bool {
			return isFingerprintMeta(key) || key == contractDependencyInputMeta
		})
		nodes[i] = &file
	}
	return nodes
}

// TestAChangedGoModReDerivesOnlyTheImportersOfItsChangedModules pins that an
// edit of go.mod re-derives the files tied to the requirements it changed and
// no others, and that the served view still equals a clean index.
func TestAChangedGoModReDerivesOnlyTheImportersOfItsChangedModules(t *testing.T) {
	for _, tc := range []struct {
		name string
		edit []string
		want []string
	}{
		{
			name: "version changed, module also used through a subpackage",
			edit: []string{"example.org/b v1.0.0", "example.org/b v1.1.0"},
			want: []string{"useb/b.go", "usebsub/b.go"},
		},
		{
			name: "version changed on a module marked indirect",
			edit: []string{"example.org/c v1.0.0", "example.org/c v1.1.0"},
			want: []string{"usec/c.go"},
		},
		{
			name: "indirect marker dropped",
			edit: []string{" // indirect", ""},
			want: []string{"usec/c.go"},
		},
		{
			name: "module removed",
			edit: []string{"\texample.org/b v1.0.0\n", ""},
			want: []string{"useb/b.go", "usebsub/b.go"},
		},
		{
			name: "module added under the path of another",
			edit: []string{"\texample.org/b v1.0.0\n", "\texample.org/a/v2 v2.0.0\n\texample.org/b v1.0.0\n"},
			want: []string{"useav2/a.go"},
		},
		{
			name: "version changed on a module whose path starts another's name",
			edit: []string{"example.org/a v1.0.0", "example.org/a v1.1.0"},
			want: []string{
				"usea0/a.go", "usea1/a.go", "usea2/a.go", "usea3/a.go", "usea4/a.go", "usea5/a.go", "useav2/a.go",
			},
		},
		{
			name: "module added whose name another's path starts",
			edit: []string{"\texample.org/b v1.0.0\n", "\texample.org/ab v1.0.0\n\texample.org/b v1.0.0\n"},
			want: []string{"useab/ab.go"},
		},
		{
			name: "module added that nothing imports",
			edit: []string{"\texample.org/b v1.0.0\n", "\texample.org/b v1.0.0\n\texample.org/d v1.0.0\n"},
		},
		{
			name: "comments and grouping only",
			edit: []string{
				"\texample.org/c v1.0.0 // indirect\n)\n",
				")\n\n// The rest.\nrequire example.org/c v1.0.0 // indirect\n",
			},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c := buildClosureCase(t, goModFixture(), goModEdit(t, tc.edit...))
			if got := c.report.ClosureDependentPaths; !slices.Equal(got, tc.want) {
				t.Errorf("dependents = %v, want %v", got, tc.want)
			}
			assertManifestParity(t, c.composed, c.flat)
		})
	}
}

// TestAGoModAddedLinksTheImportersItCovers pins the edit that brings the first
// go.mod: the base has no node at its path to walk back from.
func TestAGoModAddedLinksTheImportersItCovers(t *testing.T) {
	treeA := goModFixture()
	delete(treeA, "go.mod")
	c := buildClosureCase(t, treeA, goModFixture())
	want := append(slices.Clone(goModDirectImporters), "usec/c.go")
	if got := c.report.ClosureDependentPaths; !slices.Equal(got, want) {
		t.Errorf("dependents = %v, want %v", got, want)
	}
	builderSameStrings(t, "module links", goModLinks(c.composed), goModLinks(c.flat))
}

// goModEdits are edits of the fixture's go.mod, or of the go.work beside it,
// and whether the requirements they change are all there is to them.
var goModEdits = []struct {
	name          string
	before, after []string
	// addBefore and addAfter are files only that side of the change holds.
	addBefore, addAfter map[string]string
	deleted             bool
	requirementsOnly    bool
}{
	{name: "requirement", after: goModBumpB, requirementsOnly: true},
	{
		name:             "requirement beside an unchanged replace",
		before:           goModReplace("example.org/a", "v1.0.0"),
		after:            append(goModReplace("example.org/a", "v1.0.0"), goModBumpB...),
		requirementsOnly: true,
	},
	{name: "release candidate of go", before: []string{"go 1.22", "go 1.23rc1"}, after: append([]string{"go 1.22", "go 1.23rc1"}, goModBumpB...), requirementsOnly: true},
	{name: "module path", after: []string{"module example.com/m", "module example.com/n"}},
	{name: "go version", after: []string{"go 1.22", "go 1.23"}},
	{name: "toolchain", after: []string{"go 1.22\n", "go 1.22\n\ntoolchain go1.23.1\n"}},
	{name: "exclude", after: []string{"go 1.22\n", "go 1.22\n\nexclude example.org/b v1.2.0\n"}},
	{name: "retract", after: []string{"go 1.22\n", "go 1.22\n\nretract v0.1.0\n"}},
	{name: "replace added", after: goModReplace("example.org/a", "v1.0.0")},
	{name: "replace version", before: goModReplace("example.org/a", "v1.0.0"), after: goModReplace("example.org/a", "v1.1.0")},
	{
		name:   "requirement a replace names",
		before: goModReplace("example.org/b", "v1.0.0"),
		after:  append(goModReplace("example.org/b", "v1.0.0"), goModBumpB...),
	},
	{name: "go.work added", after: goModBumpB, addAfter: goModWorkspace},
	{name: "go.work removed", after: goModBumpB, addBefore: goModWorkspace},
	{name: "go.work present", after: goModBumpB, addBefore: goModWorkspace, addAfter: goModWorkspace},
	{
		name:   "go version without the full module list",
		before: []string{"go 1.22", "go 1.16"},
		after:  append([]string{"go 1.22", "go 1.16"}, goModBumpB...),
	},
	{name: "no go version", before: []string{"go 1.22\n", ""}, after: append([]string{"go 1.22\n", ""}, goModBumpB...)},
	{
		name:   "module required twice",
		before: []string{"example.org/b v1.0.0", "example.org/b v1.0.0\n\texample.org/b v1.0.1"},
		after:  []string{"example.org/b v1.0.0", "example.org/b v1.1.0\n\texample.org/b v1.0.1"},
	},
	{
		// The graph's own reader of go.mod does not unquote a path.
		name:   "requirement the graph reads differently",
		before: []string{"example.org/c v1.0.0", `"example.org/c" v1.0.0`},
		after:  []string{"example.org/c v1.0.0", `"example.org/c" v1.1.0`},
	},
	{name: "new side does not parse", after: append([]string{"go 1.22", "go one"}, goModBumpB...)},
	{name: "old side does not parse", before: []string{"go 1.22", "go one"}, after: goModBumpB},
	{name: "deleted", deleted: true},
}

var (
	goModBumpB     = []string{"example.org/b v1.0.0", "example.org/b v1.1.0"}
	goModWorkspace = map[string]string{"go.work": "go 1.22\n\nuse .\n"}
)

func goModReplace(module, version string) []string {
	return []string{"go 1.22\n", "go 1.22\n\nreplace " + module + " => example.org/fork " + version + "\n"}
}

// TestOnlyAGoModEditOfRequirementsIsNarrowed pins which edits are compared
// requirement by requirement and which fall back to every node at go.mod.
func TestOnlyAGoModEditOfRequirementsIsNarrowed(t *testing.T) {
	for _, tc := range goModEdits {
		t.Run(tc.name, func(t *testing.T) {
			before, after := goModTrees(t, tc.before, tc.after, tc.addBefore, tc.addAfter, tc.deleted)
			dir := t.TempDir()
			builderWriteTree(t, dir, after)
			target, err := source.NewFilesystemSource(dir)
			if err != nil {
				t.Fatal(err)
			}
			defer target.Close()
			req := BuildRequest{
				Target:       target,
				readBaseFile: func(_ context.Context, rel string) ([]byte, error) { return []byte(before[rel]), nil },
			}
			for _, rel := range []string{"go.mod", "go.work"} {
				old, had := before[rel]
				switch body, has := after[rel]; {
				case had && !has:
					req.Changes = append(req.Changes, LayerPathChange{Path: rel, Kind: LayerPathDeleted})
				case has && !had:
					req.Changes = append(req.Changes, LayerPathChange{Path: rel, Kind: LayerPathAdded})
				case old != body:
					req.Changes = append(req.Changes, LayerPathChange{Path: rel, Kind: LayerPathModified})
				}
			}
			delta, err := readGoModDelta(context.Background(), req)
			if err != nil || delta == nil {
				t.Fatalf("delta = %v, %v", delta, err)
			}
			if delta.requirementsOnly != tc.requirementsOnly {
				t.Errorf("requirementsOnly = %v, want %v", delta.requirementsOnly, tc.requirementsOnly)
			}
		})
	}
}

func goModTrees(t *testing.T, before, after []string, addBefore, addAfter map[string]string, deleted bool) (treeA, treeB map[string]string) {
	t.Helper()
	treeA, treeB = goModEdit(t, before...), goModEdit(t, after...)
	maps.Copy(treeA, addBefore)
	maps.Copy(treeB, addAfter)
	if deleted {
		delete(treeB, "go.mod")
	}
	return treeA, treeB
}

// TestAGoModEditBeyondRequirementsReDerivesEveryImporter builds a layer for
// one edit of each reason not to narrow: another directive, a workspace, a
// content that does not parse, and no content.
func TestAGoModEditBeyondRequirementsReDerivesEveryImporter(t *testing.T) {
	built := 0
	for _, tc := range goModEdits {
		if !slices.Contains([]string{"replace added", "go.work present", "new side does not parse", "deleted"}, tc.name) {
			continue
		}
		built++
		t.Run(tc.name, func(t *testing.T) {
			treeA, treeB := goModTrees(t, tc.before, tc.after, tc.addBefore, tc.addAfter, tc.deleted)
			c := buildClosureCase(t, treeA, treeB)
			for _, want := range goModDirectImporters {
				if !slices.Contains(c.report.ClosureDependentPaths, want) {
					t.Errorf("%s is not re-derived: dependents %v", want, c.report.ClosureDependentPaths)
				}
			}
			builderSameStrings(t, "module links", goModLinks(c.composed), goModLinks(c.flat))
		})
	}
	if built != 4 {
		t.Fatalf("built %d of the edits, want 4", built)
	}
}

// TestADirtyGoModReDerivesOnlyTheImportersOfItsChangedModules is the same rule
// for an uncommitted edit, whose base state is HEAD's tree.
func TestADirtyGoModReDerivesOnlyTheImportersOfItsChangedModules(t *testing.T) {
	c := buildDirtyClosureCase(t, goModFixture(), goModEdit(t, "example.org/b v1.0.0", "example.org/b v1.1.0"))
	if got, want := c.report.ClosureDependentPaths, []string{"useb/b.go", "usebsub/b.go"}; !slices.Equal(got, want) {
		t.Errorf("dependents = %v, want %v", got, want)
	}
	assertManifestParity(t, c.composed, c.flat)
}

// buildDirtyClosureCase commits treeA, indexes it as the base corpus, and
// builds the working-tree layer of an uncommitted treeB over it.
func buildDirtyClosureCase(t *testing.T, treeA, treeB map[string]string) closureCase {
	t.Helper()
	builderIsolateGit(t)
	dir := builderTempDir(t, "repo")
	builderGit(t, dir, "init", "--initial-branch=main")
	builderWriteTree(t, dir, treeA)
	builderGit(t, dir, "add", "-A")
	builderGit(t, dir, "commit", "-m", "A")
	store := builderOpenStore(t, "base")
	builderIndex(t, store, dir)

	builderWriteTree(t, dir, treeB)
	generation, report, err := builderNewBuilder(store).BuildDirtyLayer(context.Background(), DirtyLayerRequest{
		Identity: builderDirtyIdentity(),
		Base:     store, CheckoutRoot: dir,
		RepoPrefix: builderRepoPrefix, WorkspaceID: builderRepoPrefix, ProjectID: builderRepoPrefix,
	})
	if err != nil {
		t.Fatal(err)
	}
	flat := builderOpenStore(t, "flat")
	builderIndex(t, flat, dir)
	return closureCase{store: store, report: report, composed: builderComposed(t, store, generation), flat: flat}
}

// TestADedicatedBaseAdvanceReDerivesOnlyTheImportersOfItsChangedModules is the
// same rule for an advance of a dedicated base, over a base that is itself a
// delta on the full one.
func TestADedicatedBaseAdvanceReDerivesOnlyTheImportersOfItsChangedModules(t *testing.T) {
	f := newDedicatedDeltaFixture(t)
	ctx := context.Background()
	advance := func(tree map[string]string) (ClaimedDedicatedDeltaRequest, BuildReport) {
		t.Helper()
		builderWriteTree(t, f.request.RootPath, tree)
		request := f.reserve(t, f.commit(t))
		id, report, err := f.builder.BuildClaimedDedicatedDelta(ctx, request)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := f.builder.Store.Catalog().AdoptDedicatedBaseGeneration(ctx, store_sqlite.AdoptDedicatedBaseGenerationRequest{Claim: request.Claim}); err != nil {
			t.Fatal(err)
		}
		view, err := f.materializer.MaterializeRefView(ctx, request.Claim.Desire.Authority.GraphID, id)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(view.Close)
		f.baseClaim, f.request.Identity.TreeOID = request.Claim, request.Claim.Desire.Identity.TreeOID
		f.base = commitLayerBase{Reader: view.Reader, corpus: f.builder.Store.AtGeneration(id)}
		return request, report
	}
	advance(goModFixture())
	request, report := advance(goModEdit(t, "example.org/b v1.0.0", "example.org/b v1.1.0"))
	if got, want := report.ClosureDependentPaths, []string{"useb/b.go", "usebsub/b.go"}; !slices.Equal(got, want) {
		t.Errorf("dependents = %v, want %v", got, want)
	}
	builderSameStrings(t, "module links", goModLinks(f.base), goModLinks(f.coldPositive(t, ctx, request)))
}

// TestAGoModWhoseOldContentIsNotAtHandReDerivesEveryImporter pins the build
// that cannot read its base state's files: nothing is narrowed then.
func TestAGoModWhoseOldContentIsNotAtHandReDerivesEveryImporter(t *testing.T) {
	// A build given a content source of its own, not a pair of trees.
	c := buildClosureCaseWithEvidenceFailure(t, goModFixture(),
		goModEdit(t, "example.org/b v1.0.0", "example.org/b v1.1.0"), "no/such.go")
	if got := c.report.ClosureDependentPaths; !slices.Equal(got, goModDirectImporters) {
		t.Errorf("dependents = %v, want %v", got, goModDirectImporters)
	}
	builderSameStrings(t, "module links", goModLinks(c.composed), goModLinks(c.flat))
}

// repoRowSpy is a store that records the rows of another repository its
// unscoped reads hand out.
type repoRowSpy struct {
	*store_sqlite.Store
	foreign map[string]int
}

func (s repoRowSpy) saw(read, path string) {
	if strings.HasPrefix(path, "other/") {
		s.foreign[read]++
	}
}

func (s repoRowSpy) NodesByKind(kind graph.NodeKind) iter.Seq[*graph.Node] {
	return func(yield func(*graph.Node) bool) {
		for n := range s.Store.NodesByKind(kind) {
			s.saw("NodesByKind", n.FilePath)
			if !yield(n) {
				return
			}
		}
	}
}

func (s repoRowSpy) GetNodesByIDs(ids []string) map[string]*graph.Node {
	nodes := s.Store.GetNodesByIDs(ids)
	for _, n := range nodes {
		s.saw("GetNodesByIDs", n.FilePath)
	}
	return nodes
}

func (s repoRowSpy) GetInEdgesByNodeIDs(ids []string) map[string][]*graph.Edge {
	rows := s.Store.GetInEdgesByNodeIDs(ids)
	for _, edges := range rows {
		for _, e := range edges {
			s.saw("GetInEdgesByNodeIDs", e.FilePath)
		}
	}
	return rows
}

// TestAGoModChangeReadsOnlyItsOwnRepository pins that a module every
// repository of a workspace uses costs the build of one of them that
// repository's rows: module and external symbol nodes are shared, so an
// ordinary read into them returns every repository's.
func TestAGoModChangeReadsOnlyItsOwnRepository(t *testing.T) {
	const (
		oldModule = "module::go:example.org/b@v1.0.0"
		symbol    = "ext::go:example.org/b::T.Size"
	)
	store := builderOpenStore(t, "base")
	nodes := []*graph.Node{
		{ID: oldModule, Name: "example.org/b", Kind: graph.KindModule},
		{ID: symbol, Name: "Size", Kind: graph.KindMethod, FilePath: "external::go:example.org/b"},
	}
	edges := []*graph.Edge{{From: symbol, To: oldModule, Kind: graph.EdgeDependsOnModule, FilePath: "external::go:example.org/b"}}
	for _, repo := range []string{builderRepoPrefix, "other"} {
		importer, caller := repo+"/useb/b.go", repo+"/through/t.go"
		node := func(id, file string, kind graph.NodeKind, meta map[string]any) {
			nodes = append(nodes, &graph.Node{ID: id, Name: id, Kind: kind, FilePath: file, RepoPrefix: repo, Meta: meta})
		}
		node(importer+"::import::example.org/b", importer, graph.KindImport, map[string]any{"path": "example.org/b"})
		node(caller+"::Use", caller, graph.KindFunction, nil)
		edges = append(edges,
			&graph.Edge{From: importer + "::import::example.org/b", To: oldModule, Kind: graph.EdgeDependsOnModule, FilePath: importer},
			&graph.Edge{From: caller + "::Use", To: symbol, Kind: graph.EdgeCalls, FilePath: caller, Line: 5},
		)
	}
	if err := store.AddBatchChecked(nodes, edges); err != nil {
		t.Fatal(err)
	}

	tree := goModEdit(t, "example.org/b v1.0.0", "example.org/b v1.1.0")
	delta := &goModDelta{before: newGoModSide([]byte(goModFixtureHead)), after: newGoModSide([]byte(tree["go.mod"]))}
	for name, compose := range map[string]func(repoRowSpy) LayerBase{
		"over the store": func(s repoRowSpy) LayerBase { return s },
		"over a layer on the store": func(s repoRowSpy) LayerBase {
			return commitLayerBase{Reader: graph.NewOverlaidViewWithLayer(s, graph.NewOverlayLayer())}
		},
	} {
		t.Run(name, func(t *testing.T) {
			spy := repoRowSpy{Store: store, foreign: map[string]int{}}
			out := map[string]struct{}{}
			req := BuildRequest{Base: compose(spy), RepoPrefix: builderRepoPrefix}
			if err := builderNewBuilder(store).collectGoModDependents(context.Background(), req, delta, out); err != nil {
				t.Fatal(err)
			}
			want := []string{builderRepoPrefix + "/through/t.go", builderRepoPrefix + "/useb/b.go"}
			if got := slices.Sorted(maps.Keys(out)); !slices.Equal(got, want) {
				t.Errorf("files = %v, want %v", got, want)
			}
			if len(spy.foreign) != 0 {
				t.Errorf("rows of another repository were read: %v", spy.foreign)
			}
		})
	}
}

// goModProxyModule is one module version a test's module proxy serves.
type goModProxyModule struct {
	path, version string
	files         map[string]string
}

// serveGoModules points the go command at a module proxy on disk that holds
// only mods, and returns the go.sum covering them.
func serveGoModules(t *testing.T, mods []goModProxyModule) string {
	t.Helper()
	root := builderTempDir(t, "proxy")
	var sums strings.Builder
	for _, m := range mods {
		versions := filepath.Join(root, filepath.FromSlash(m.path), "@v")
		if err := os.MkdirAll(versions, 0o755); err != nil {
			t.Fatal(err)
		}
		archive := filepath.Join(versions, m.version+".zip")
		writeGoModuleZip(t, archive, m)
		for name, body := range map[string]string{
			m.version + ".info": fmt.Sprintf(`{"Version":%q,"Time":"2024-01-01T00:00:00Z"}`, m.version),
			m.version + ".mod":  m.files["go.mod"],
		} {
			if err := os.WriteFile(filepath.Join(versions, name), []byte(body), 0o644); err != nil {
				t.Fatal(err)
			}
		}
		zipSum, err := dirhash.HashZip(archive, dirhash.Hash1)
		if err != nil {
			t.Fatal(err)
		}
		modSum, err := dirhash.Hash1([]string{"go.mod"}, func(string) (io.ReadCloser, error) {
			return io.NopCloser(strings.NewReader(m.files["go.mod"])), nil
		})
		if err != nil {
			t.Fatal(err)
		}
		fmt.Fprintf(&sums, "%s %s %s\n%s %s/go.mod %s\n", m.path, m.version, zipSum, m.path, m.version, modSum)
	}
	for name, value := range map[string]string{
		"GOPROXY":     "file:///" + strings.TrimPrefix(filepath.ToSlash(root), "/"),
		"GOMODCACHE":  builderTempDir(t, "modcache"),
		"GOFLAGS":     "-modcacherw",
		"GOSUMDB":     "off",
		"GONOSUMDB":   "",
		"GOPRIVATE":   "",
		"GOTOOLCHAIN": "local",
		"GOWORK":      "",
	} {
		t.Setenv(name, value)
	}
	return sums.String()
}

func writeGoModuleZip(t *testing.T, archive string, m goModProxyModule) {
	t.Helper()
	f, err := os.Create(archive)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	z := zip.NewWriter(f)
	for name, body := range m.files {
		entry, err := z.Create(m.path + "@" + m.version + "/" + name)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := io.WriteString(entry, body); err != nil {
			t.Fatal(err)
		}
	}
	if err := z.Close(); err != nil {
		t.Fatal(err)
	}
}

// TestAChangedModuleReachesFilesThatUseItWithoutImportingIt pins the type
// checker's half of the rule: a file can call a method of a changed module's
// type it got from another package, which only the external symbol's own link
// to the module records.
func TestAChangedModuleReachesFilesThatUseItWithoutImportingIt(t *testing.T) {
	module := func(path, version, body string, requires ...string) goModProxyModule {
		mod := "module " + path + "\n\ngo 1.22\n"
		for _, require := range requires {
			mod += "\nrequire " + require + "\n"
		}
		return goModProxyModule{path: path, version: version, files: map[string]string{"go.mod": mod, "x.go": body}}
	}
	const libB = "package b\n\ntype T struct{}\n\nfunc (T) Size() int { return 1 }\n\nfunc Do() int { return 1 }\n"
	sums := serveGoModules(t, []goModProxyModule{
		module("example.org/a", "v1.0.0", "package a\n\nfunc Do() int { return 1 }\n"),
		module("example.org/b", "v1.0.0", libB),
		module("example.org/b", "v1.1.0", libB+"\nfunc New() int { return 2 }\n"),
		module("example.org/w", "v1.0.0", "package w\n\nimport \"example.org/b\"\n\nfunc Get() b.T { return b.T{} }\n", "example.org/b v1.0.0"),
	})
	builderIsolateGit(t)
	t.Setenv("GORTEX_ENRICH_MIN_NODES", "1")

	tree := map[string]string{
		"go.mod":        "module example.com/m\n\ngo 1.22\n\nrequire (\n\texample.org/a v1.0.0\n\texample.org/b v1.0.0\n\texample.org/w v1.0.0\n)\n",
		"go.sum":        sums,
		"usea/a.go":     goModImporter("usea", "a", "example.org/a"),
		"useb/b.go":     goModImporter("useb", "b", "example.org/b"),
		"through/t.go":  "package through\n\nimport \"example.org/w\"\n\nfunc Use() int { return w.Get().Size() }\n",
		"onlyw/w.go":    "package onlyw\n\nimport \"example.org/w\"\n\nfunc Use() { _ = w.Get() }\n",
		"plain/none.go": "package plain\n\nfunc Plain() int { return 1 }\n",
	}
	dir := builderTempDir(t, "repo")
	builderGit(t, dir, "init", "--initial-branch=main")
	commit := func(message string) string {
		builderWriteTree(t, dir, tree)
		builderGit(t, dir, "add", "-A")
		builderGit(t, dir, "commit", "-m", message)
		return builderGit(t, dir, "rev-parse", "HEAD^{tree}")
	}
	baseTree := commit("A")
	store := builderOpenStore(t, "base")
	mgr := goTypesManager(t)
	builderIndexSemantic(mgr)(t, store, dir)
	const (
		size  = "ext::go:example.org/b::T.Size"
		oldID = "module::go:example.org/b@v1.0.0"
		newID = "module::go:example.org/b@v1.1.0"
	)
	if !goModHasEdge(store, "", size, graph.EdgeCalls) || !goModHasEdge(store, size, oldID, graph.EdgeDependsOnModule) {
		t.Fatal("the type checker did not bind through/t.go to b: the fixture does not cover the case")
	}

	tree["go.mod"] = strings.Replace(tree["go.mod"], "example.org/b v1.0.0", "example.org/b v1.1.0", 1)
	targetTree := commit("B")
	builder := builderNewBuilder(store)
	builder.Semantic = mgr
	generation, report, err := builder.BuildCommitLayer(context.Background(), CommitLayerRequest{
		Identity: GenerationIdentity{OwnerKind: "dedicated_graph", GraphID: "graph-gomod", LayerID: "layer-" + targetTree, CheckoutID: "checkout-gomod"},
		Base:     store, RepoDir: dir, BaseTreeOID: baseTree, TargetTreeOID: targetTree, RootPath: dir,
		RepoPrefix: builderRepoPrefix, WorkspaceID: builderRepoPrefix, ProjectID: builderRepoPrefix,
	})
	if err != nil {
		t.Fatal(err)
	}
	if got, want := report.ClosureDependentPaths, []string{"through/t.go", "useb/b.go"}; !slices.Equal(got, want) {
		t.Errorf("dependents = %v, want %v", got, want)
	}
	flat := builderOpenStore(t, "flat")
	builderIndexSemantic(goTypesManager(t))(t, flat, dir)
	composed := builderComposed(t, store, generation)
	builderSameStrings(t, "module links", goModLinks(composed), goModLinks(flat))
	for _, r := range []graph.Reader{composed, flat} {
		if !goModHasEdge(r, size, newID, graph.EdgeDependsOnModule) || goModHasEdge(r, "", oldID, graph.EdgeDependsOnModule) {
			t.Errorf("b's symbols are not linked to the new version only: %v", goModLinks(r))
		}
	}
}

// goModHasEdge reports an edge of kind onto to, from any node when from is "".
func goModHasEdge(r graph.Reader, from, to string, kind graph.EdgeKind) bool {
	return slices.ContainsFunc(r.GetInEdges(to), func(e *graph.Edge) bool {
		return e.Kind == kind && (from == "" || e.From == from)
	})
}
