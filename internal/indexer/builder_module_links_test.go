//go:build !gortex_indexer_sharded || gortex_indexer_shard2

package indexer

import (
	"context"
	"fmt"
	"io/fs"
	"maps"
	"slices"
	"strings"
	"testing"

	"github.com/zzet/gortex/internal/graph"
	"github.com/zzet/gortex/internal/graph/store_sqlite"
	"github.com/zzet/gortex/internal/graphview"
	"github.com/zzet/gortex/internal/indexer/source"
)

const npmFixtureManifest = `{
  "name": "app",
  "scripts": { "build": "tsc" },
  "dependencies": {
    "@acme/ui": "^1.0.0",
    "lodash": "^4.0.0"
  },
  "devDependencies": {
    "left-pad": "^1.0.0"
  }
}
`

// npmFixture is a package whose files import a package by its name, below its
// name, below a scoped name, from devDependencies, and one it does not
// declare. The last file imports only its neighbour.
func npmFixture() map[string]string {
	return map[string]string{
		"package.json":      npmFixtureManifest,
		"src/dev.ts":        npmImporter("left-pad"),
		"src/local.ts":      npmImporter("./whole"),
		"src/scoped.ts":     npmImporter("@acme/ui/button"),
		"src/sub.ts":        npmImporter("lodash/fp"),
		"src/undeclared.ts": npmImporter("react"),
		"src/whole.ts":      npmImporter("lodash"),
	}
}

func npmImporter(specifier string) string {
	return fmt.Sprintf("import { thing } from '%s';\n\nexport function use() {\n  return thing();\n}\n", specifier)
}

// npmLinkedImporters are the fixture files linked to a package it declares.
var npmLinkedImporters = []string{"src/dev.ts", "src/scoped.ts", "src/sub.ts", "src/whole.ts"}

// withManifestEdit is tree with old replaced by new in one of its files.
func withManifestEdit(t *testing.T, tree map[string]string, manifest, old, new string) map[string]string {
	t.Helper()
	if !strings.Contains(tree[manifest], old) {
		t.Fatalf("%s does not hold %q", manifest, old)
	}
	tree = maps.Clone(tree)
	tree[manifest] = strings.Replace(tree[manifest], old, new, 1)
	return tree
}

func assertRelinked(t *testing.T, c closureCase, want []string) {
	t.Helper()
	if got := c.report.ClosureDependentPaths; !slices.Equal(got, want) {
		t.Errorf("dependents = %v, want %v", got, want)
	}
	assertManifestParity(t, c.composed, c.flat)
}

// TestAChangedPackageJSONReDerivesTheImportersItRelinks pins that an edit of
// package.json re-derives the files whose imports it links to another module
// and no others, and that the served view equals a clean index.
func TestAChangedPackageJSONReDerivesTheImportersItRelinks(t *testing.T) {
	for _, tc := range []struct {
		name     string
		old, new string
		want     []string
	}{
		{name: "version changed", old: `"lodash": "^4.0.0"`, new: `"lodash": "^4.1.0"`, want: []string{"src/sub.ts", "src/whole.ts"}},
		{name: "scoped package changed", old: `"@acme/ui": "^1.0.0"`, new: `"@acme/ui": "^1.1.0"`, want: []string{"src/scoped.ts"}},
		{name: "development package changed", old: `"left-pad": "^1.0.0"`, new: `"left-pad": "^1.1.0"`, want: []string{"src/dev.ts"}},
		{name: "package added", old: `"lodash"`, new: `"react": "^18.0.0", "lodash"`, want: []string{"src/undeclared.ts"}},
		{name: "package removed", old: ",\n    \"lodash\": \"^4.0.0\"", want: []string{"src/sub.ts", "src/whole.ts"}},
		{name: "package replaced through an alias", old: `"lodash": "^4.0.0"`, new: `"lodash": "npm:lodash-es@^4.0.0"`, want: []string{"src/sub.ts", "src/whole.ts"}},
		{name: "repository takes the name of a package", old: `"name": "app"`, new: `"name": "lodash"`, want: []string{"src/sub.ts", "src/whole.ts"}},
		{name: "package moved between blocks", old: "    \"lodash\": \"^4.0.0\"\n  },\n  \"devDependencies\": {\n", new: "    \"left-pad\": \"^1.0.0\"\n  },\n  \"devDependencies\": {\n    \"lodash\": \"^4.0.0\",\n"},
		{name: "nothing about packages", old: `"tsc"`, new: `"tsc -b"`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			tree := npmFixture()
			assertRelinked(t, buildClosureCase(t, tree, withManifestEdit(t, tree, "package.json", tc.old, tc.new)), tc.want)
		})
	}
}

// TestAPackageJSONThatStopsOrStartsCountingRelinksEveryImporter pins the edits
// that leave one side without a manifest to read.
func TestAPackageJSONThatStopsOrStartsCountingRelinksEveryImporter(t *testing.T) {
	with := npmFixture()
	broken := withManifestEdit(t, with, "package.json", `"name": "app",`, `"name": "app"`)
	without := npmFixture()
	delete(without, "package.json")
	for _, tc := range []struct {
		name          string
		before, after map[string]string
	}{
		{name: "added", before: without, after: with},
		{name: "deleted", before: with, after: without},
		{name: "new side does not parse", before: with, after: broken},
		{name: "old side does not parse", before: broken, after: with},
	} {
		t.Run(tc.name, func(t *testing.T) {
			assertRelinked(t, buildClosureCase(t, tc.before, tc.after), npmLinkedImporters)
		})
	}
}

// TestEveryRootManifestReDerivesTheImportersItRelinks is the same rule for the
// other manifests whose packages an import can be linked to. The npm lockfiles
// stand beside a package.json that keeps its range, so an import is linked by
// both and only one of its links moves.
func TestEveryRootManifestReDerivesTheImportersItRelinks(t *testing.T) {
	python := map[string]string{
		"src/other.py": "import flask\n\n\ndef use():\n    return flask.run()\n",
		"src/use.py":   "import requests\n\n\ndef use():\n    return requests.run()\n",
	}
	for _, tc := range []struct {
		manifest, content string
		tree              map[string]string
		want              []string
	}{
		{
			manifest: "package-lock.json",
			content: `{
  "lockfileVersion": 3,
  "packages": {
    "": { "name": "app" },
    "node_modules/left-pad": { "version": "1.0.0" },
    "node_modules/lodash": { "version": "4.0.9" }
  }
}
`,
			tree: npmFixture(),
			want: []string{"src/sub.ts", "src/whole.ts"},
		},
		{
			manifest: "yarn.lock",
			content:  "# yarn lockfile v1\n\n\nleft-pad@^1.0.0:\n  version \"1.0.0\"\n\nlodash@^4.0.0:\n  version \"4.0.9\"\n",
			tree:     npmFixture(),
			want:     []string{"src/sub.ts", "src/whole.ts"},
		},
		{
			manifest: "pnpm-lock.yaml",
			content:  "lockfileVersion: '6.0'\n\npackages:\n\n  /left-pad@1.0.0:\n    dev: true\n\n  /lodash@4.0.9:\n    dev: false\n",
			tree:     npmFixture(),
			want:     []string{"src/sub.ts", "src/whole.ts"},
		},
		{
			manifest: "requirements.txt",
			content:  "flask==1.0.0\nrequests==4.0.9\n",
			tree:     python,
			want:     []string{"src/use.py"},
		},
		{
			manifest: "pyproject.toml",
			content:  "[project]\nname = \"app\"\ndependencies = [\"flask==1.0.0\", \"requests==4.0.9\"]\n",
			tree:     python,
			want:     []string{"src/use.py"},
		},
	} {
		t.Run(tc.manifest, func(t *testing.T) {
			tree := maps.Clone(tc.tree)
			tree[tc.manifest] = tc.content
			assertRelinked(t, buildClosureCase(t, tree, withManifestEdit(t, tree, tc.manifest, "4.0.9", "4.0.10")), tc.want)
		})
	}
}

// TestAPackageJSONEditLeavesTheImportersOfAnotherManifestAlone pins that an
// import linked by a manifest the change does not touch compares equal.
func TestAPackageJSONEditLeavesTheImportersOfAnotherManifestAlone(t *testing.T) {
	tree := goModFixture()
	maps.Copy(tree, npmFixture())
	assertRelinked(t, buildClosureCase(t, tree, withManifestEdit(t, tree, "package.json", `"lodash": "^4.0.0"`, `"lodash": "^4.1.0"`)),
		[]string{"src/sub.ts", "src/whole.ts"})
}

// TestADirtyPackageJSONReDerivesTheImportersItRelinks is the same rule for an
// uncommitted edit, removal or restoration.
func TestADirtyPackageJSONReDerivesTheImportersItRelinks(t *testing.T) {
	with := npmFixture()
	broken := withManifestEdit(t, with, "package.json", `"name": "app",`, `"name": "app"`)
	without := npmFixture()
	delete(without, "package.json")
	for _, tc := range []struct {
		name           string
		head, worktree map[string]string
		want           []string
	}{
		{name: "version changed", head: with, worktree: withManifestEdit(t, with, "package.json", `"lodash": "^4.0.0"`, `"lodash": "^4.1.0"`), want: []string{"src/sub.ts", "src/whole.ts"}},
		{name: "nothing about packages", head: with, worktree: withManifestEdit(t, with, "package.json", `"tsc"`, `"tsc -b"`)},
		{name: "removed", head: with, worktree: without, want: npmLinkedImporters},
		{name: "restored", head: without, worktree: with, want: npmLinkedImporters},
		{name: "no longer parses", head: with, worktree: broken, want: npmLinkedImporters},
		{name: "parses again", head: broken, worktree: with, want: npmLinkedImporters},
	} {
		t.Run(tc.name, func(t *testing.T) {
			assertRelinked(t, buildDirtyClosureCase(t, tc.head, tc.worktree), tc.want)
		})
	}
}

// TestAPackageJSONRemovedAndRestoredAcrossLayers pins builds whose base is a
// view of layers, as a linked worktree's are: the links to compare with are
// then the ones a layer below wrote, or the ones it took away.
func TestAPackageJSONRemovedAndRestoredAcrossLayers(t *testing.T) {
	builderIsolateGit(t)
	dir := builderTempDir(t, "repo")
	builderGit(t, dir, "init", "--initial-branch=main")
	with := npmFixture()
	without := npmFixture()
	delete(without, "package.json")
	bumped := withManifestEdit(t, with, "package.json", `"lodash": "^4.0.0"`, `"lodash": "^4.1.0"`)

	commit := func(tree map[string]string) string {
		t.Helper()
		builderWriteTree(t, dir, tree)
		builderGit(t, dir, "add", "-A")
		builderGit(t, dir, "commit", "-q", "-m", "c")
		return builderGit(t, dir, "rev-parse", "HEAD^{tree}")
	}
	headTree := commit(with)
	store := builderOpenStore(t, "base")
	builderIndex(t, store, dir)
	var committed graph.Reader = store.AtGeneration(0)

	check := func(name string, generation int64, report BuildReport, want []string) graph.Reader {
		t.Helper()
		if got := report.ClosureDependentPaths; !slices.Equal(got, want) {
			t.Errorf("%s: dependents = %v, want %v", name, got, want)
		}
		layer, err := graphview.NewGenerationLayer(store.AtGeneration(generation))
		if err != nil {
			t.Fatal(err)
		}
		view := graph.NewOverlaidViewWithLayer(committed, layer)
		flat := builderOpenStore(t, "flat")
		builderIndex(t, flat, dir)
		builderSameStrings(t, name+": module links", goModLinks(view), goModLinks(flat))
		builderSameStrings(t, name+": edges", builderRenderEdges(view.AllEdges()), builderRenderEdges(flat.AllEdges()))
		return view
	}
	advance := func(name string, tree map[string]string, want []string) {
		t.Helper()
		target := commit(tree)
		identity := builderDirtyIdentity()
		identity.LayerID = "layer-" + target
		generation, report, err := builderNewBuilder(store).BuildCommitLayer(context.Background(), CommitLayerRequest{
			Identity: identity, Base: commitLayerBase{Reader: committed},
			RepoDir: dir, BaseTreeOID: headTree, TargetTreeOID: target,
			RepoPrefix: builderRepoPrefix, WorkspaceID: builderRepoPrefix, ProjectID: builderRepoPrefix,
		})
		if err != nil {
			t.Fatal(err)
		}
		committed, headTree = check(name, generation, report, want), target
	}
	edit := func(name string, tree map[string]string, want []string) {
		t.Helper()
		builderWriteTree(t, dir, tree)
		generation, report, err := builderNewBuilder(store).BuildDirtyLayer(context.Background(), DirtyLayerRequest{
			Identity: builderDirtyIdentity(), Base: commitLayerBase{Reader: committed}, CheckoutRoot: dir,
			RepoPrefix: builderRepoPrefix, WorkspaceID: builderRepoPrefix, ProjectID: builderRepoPrefix,
		})
		if err != nil {
			t.Fatal(err)
		}
		check(name, generation, report, want)
	}

	advance("removed in a commit", without, npmLinkedImporters)
	edit("restored in the working tree", with, npmLinkedImporters)
	advance("restored in a commit, with another version", bumped, npmLinkedImporters)
	edit("version changed back in the working tree", with, []string{"src/sub.ts", "src/whole.ts"})
	edit("removed in the working tree", without, npmLinkedImporters)
}

// TestAPackageJSONWhoseOldContentIsNotAtHandReDerivesTheSameImporters pins a
// build that cannot read its base state's files: the base's links answer.
func TestAPackageJSONWhoseOldContentIsNotAtHandReDerivesTheSameImporters(t *testing.T) {
	tree := npmFixture()
	// A build given a content source of its own, not a pair of trees.
	assertRelinked(t, buildClosureCaseWithEvidenceFailure(t, tree,
		withManifestEdit(t, tree, "package.json", `"lodash": "^4.0.0"`, `"lodash": "^4.1.0"`), "no/such.go"),
		[]string{"src/sub.ts", "src/whole.ts"})
}

// TestRelinkedImportersAreCutFirst pins what a full cap drops: with more
// importers than the caps hold, the caller of a changed function is still
// re-derived and the file that function calls into is still read.
func TestRelinkedImportersAreCutFirst(t *testing.T) {
	tree := map[string]string{
		"package.json": npmFixtureManifest,
		"actx.ts":      "export function near() {\n  return 1;\n}\n",
		"core.go":      "package dedicated\n\nfunc Do() int { return help() }\n",
		"zcaller.go":   "package dedicated\n\nfunc Use() int { return Do() }\n",
		"zhelper.go":   "package dedicated\n\nfunc help() int { return 1 }\n",
	}
	for i := range 4 {
		tree[fmt.Sprintf("a%d.ts", i)] = "import { near } from './actx';\n" + npmImporter("lodash") + "\nexport const n = near();\n"
	}
	f := newDeltaWriteSetFixture(t, tree)
	f.builder.Config.AffectedByReresolveMax = 2
	f.builder.Config.DeclaredContextMax = 2
	edited := withManifestEdit(t, tree, "package.json", `"lodash": "^4.0.0"`, `"lodash": "^4.1.0"`)
	edited = withManifestEdit(t, edited, "core.go", "Do()", "Do(n int)")
	_, report := f.advance(t, edited)
	if got, want := report.ClosureDependentPaths, []string{"a0.ts", "zcaller.go"}; !slices.Equal(got, want) {
		t.Errorf("dependents = %v, want %v", got, want)
	}
	if got, want := report.ClosureDeclaredPaths, []string{"go.mod", "zhelper.go"}; !slices.Equal(got, want) {
		t.Errorf("declared context = %v, want %v", got, want)
	}
	if !report.ClosureDependentsTruncated || !report.ClosureDeclaredTruncated {
		t.Errorf("the build does not say it was cut: dependents %v, declared %v",
			report.ClosureDependentsTruncated, report.ClosureDeclaredTruncated)
	}
}

// TestAPackageJSONEditReDerivesNothingWithModulesOff pins the configuration
// that links no import: there is nothing to compare the manifests with.
func TestAPackageJSONEditReDerivesNothingWithModulesOff(t *testing.T) {
	tree := npmFixture()
	f := newDeltaWriteSetFixture(t, tree)
	off := false
	f.builder.Config.Coverage.Modules.Enabled = &off
	_, report := f.advance(t, withManifestEdit(t, tree, "package.json", `"lodash": "^4.0.0"`, `"lodash": "^4.1.0"`))
	if got := report.ClosureDependentPaths; len(got) != 0 {
		t.Errorf("dependents = %v, want none", got)
	}
}

// TestAPackageJSONChangeReadsOnlyItsOwnRepository is
// TestAGoModChangeReadsOnlyItsOwnRepository for the other manifests: every
// repository of a store has import nodes, and a build reads its own.
func TestAPackageJSONChangeReadsOnlyItsOwnRepository(t *testing.T) {
	const oldModule = "module::npm:lodash@^3.0.0"
	store := builderOpenStore(t, "base")
	var nodes []*graph.Node
	var edges []*graph.Edge
	for _, repo := range []string{builderRepoPrefix, "other"} {
		file := repo + "/src/whole.ts"
		id := file + "::import::lodash"
		nodes = append(nodes, &graph.Node{
			ID: id, Name: "lodash", Kind: graph.KindImport, FilePath: file, RepoPrefix: repo,
			Meta: map[string]any{"path": "lodash"},
		})
		edges = append(edges, &graph.Edge{From: id, To: repo + "/" + oldModule, Kind: graph.EdgeDependsOnModule, FilePath: file})
	}
	if err := store.AddBatchChecked(nodes, edges); err != nil {
		t.Fatal(err)
	}
	dir := builderTempDir(t, "repo")
	builderWriteTree(t, dir, npmFixture())
	target, err := source.NewFilesystemSource(dir)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = target.Close() })

	for name, compose := range map[string]func(repoRowSpy) LayerBase{
		"over the store": func(s repoRowSpy) LayerBase { return s },
		"over a layer on the store": func(s repoRowSpy) LayerBase {
			return commitLayerBase{Reader: graph.NewOverlaidViewWithLayer(s, graph.NewOverlayLayer())}
		},
	} {
		t.Run(name, func(t *testing.T) {
			spy := repoRowSpy{Store: store, foreign: map[string]int{}}
			out := map[string]struct{}{}
			req := BuildRequest{
				Base: compose(spy), Target: target, RepoPrefix: builderRepoPrefix,
				Changes: []LayerPathChange{{Path: "package.json", Kind: LayerPathModified}},
			}
			if err := builderNewBuilder(store).collectRelinkedImporters(context.Background(), req, out); err != nil {
				t.Fatal(err)
			}
			if got, want := slices.Sorted(maps.Keys(out)), []string{builderRepoPrefix + "/src/whole.ts"}; !slices.Equal(got, want) {
				t.Errorf("files = %v, want %v", got, want)
			}
			if len(spy.foreign) != 0 {
				t.Errorf("rows of another repository were read: %v", spy.foreign)
			}
		})
	}
}

// importLinkReads counts the reads of stored links a build asks its base for.
type importLinkReads struct {
	*store_sqlite.Store
	n *int
}

func (s importLinkReads) GetOutEdgesByNodeIDs(ids []string) map[string][]*graph.Edge {
	*s.n++
	return s.Store.GetOutEdgesByNodeIDs(ids)
}

// TestOnlyAManifestEditThatCanMoveALinkReadsTheImports pins that an edit which
// leaves the packages alone costs no read of the repository's imports, and
// that one whose old content is not known is not taken for such an edit.
func TestOnlyAManifestEditThatCanMoveALinkReadsTheImports(t *testing.T) {
	const lock = "# yarn lockfile v1\n\n\nlodash@^4.0.0:\n  version \"4.0.9\"\n"
	store := builderOpenStore(t, "base")
	file := builderRepoPrefix + "/src/whole.ts"
	if err := store.AddBatchChecked([]*graph.Node{{
		ID: file + "::import::lodash", Name: "lodash", Kind: graph.KindImport, FilePath: file, RepoPrefix: builderRepoPrefix,
		Meta: map[string]any{"path": "lodash"},
	}}, nil); err != nil {
		t.Fatal(err)
	}
	edited := func(old, new string) map[string]string {
		return withManifestEdit(t, map[string]string{"package.json": npmFixtureManifest}, "package.json", old, new)
	}
	same := edited(`"tsc"`, `"tsc -b"`)
	for _, tc := range []struct {
		name          string
		before, after map[string]string
		reads         bool
	}{
		{name: "a script", after: same},
		{name: "an entry on another line", after: edited(`"name": "app",`, "\n\"name\": \"app\",")},
		{name: "a version", after: edited("^4.0.0", "^4.1.0"), reads: true},
		{name: "the name of the repository", after: edited(`"app"`, `"lodash"`), reads: true},
		{name: "a script, and a version in the lockfile", reads: true,
			before: map[string]string{"package.json": npmFixtureManifest, "yarn.lock": lock},
			after:  map[string]string{"package.json": same["package.json"], "yarn.lock": strings.Replace(lock, "4.0.9", "4.0.10", 1)}},
		{name: "a script, the old content unknown", before: map[string]string{}, after: same, reads: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			before := tc.before
			if before == nil {
				before = map[string]string{"package.json": npmFixtureManifest}
			}
			dir := builderTempDir(t, "repo")
			builderWriteTree(t, dir, tc.after)
			target, err := source.NewFilesystemSource(dir)
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = target.Close() })
			var n int
			req := BuildRequest{
				Base: importLinkReads{Store: store, n: &n}, Target: target, RepoPrefix: builderRepoPrefix,
				readBaseFile: func(_ context.Context, rel string) ([]byte, error) {
					if content, ok := before[rel]; ok {
						return []byte(content), nil
					}
					return nil, fs.ErrNotExist
				},
			}
			for _, rel := range slices.Sorted(maps.Keys(tc.after)) {
				req.Changes = append(req.Changes, LayerPathChange{Path: rel, Kind: LayerPathModified})
			}
			if err := builderNewBuilder(store).collectRelinkedImporters(context.Background(), req, map[string]struct{}{}); err != nil {
				t.Fatal(err)
			}
			if (n > 0) != tc.reads {
				t.Errorf("read the stored links %d times, want any: %v", n, tc.reads)
			}
		})
	}
}
