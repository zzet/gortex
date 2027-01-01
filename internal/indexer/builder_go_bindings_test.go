//go:build !gortex_indexer_sharded || gortex_indexer_shard1

package indexer

import (
	"context"
	"maps"
	"slices"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/zzet/gortex/internal/graph"
)

const (
	goBindingRoot  = "module example.test/app\n\ngo 1.23\n"
	goBindingFork  = "\nreplace example.test/lib => ./forks/a\n"
	goBindingOther = "\nreplace example.test/lib => ./forks/b\n"
	goBindingWork  = "go 1.23\n\nuse .\n"
)

// goBindingTree is a module whose main.go imports a package that either of two
// folders can provide, depending on go.mod and go.work alone: both folders
// declare another module path than the one imported. indirect/use.go reaches
// the package's type through via/via.go and doesn't import it. plain's Apply
// keeps a folder's own from ever being the only method of that name.
func goBindingTree(pairs ...string) map[string]string {
	lib := func(extra string) string {
		return "package config\n\ntype Settings struct{}\n\nfunc (s *Settings) Apply() int { return 1 }\n\n" +
			"func Load() *Settings { return &Settings{} }\n" + extra
	}
	return with(map[string]string{
		"go.mod":                   goBindingRoot,
		"main.go":                  "package main\n\nimport \"example.test/lib/config\"\n\nfunc main() { config.Load().Apply() }\n",
		"plain/plain.go":           "package plain\n\nfunc Plain() int { return 1 }\n\ntype Job struct{}\n\nfunc (Job) Apply() int { return 1 }\n",
		"useplain/use.go":          "package useplain\n\nimport \"example.test/app/plain\"\n\nfunc Use() int { return plain.Plain() }\n",
		"via/via.go":               "package via\n\nimport \"example.test/lib/config\"\n\nfunc Open() *config.Settings { return config.Load() }\n",
		"indirect/use.go":          "package indirect\n\nimport \"example.test/app/via\"\n\nfunc Use() int { return via.Open().Apply() }\n",
		"forks/a/go.mod":           "module example.test/fork-a\n\ngo 1.23\n",
		"forks/a/config/config.go": lib(""),
		"forks/b/go.mod":           "module example.test/fork-b\n\ngo 1.23\n",
		"forks/b/config/config.go": lib("\nfunc OnlyB() {}\n"),
	}, pairs...)
}

// assertGoBindingParity compares the links of a layer's view with a clean
// index. A layer keeps the node of an external symbol that nothing uses any
// more, with its link to its module, after any edit; those are left out.
func assertGoBindingParity(t *testing.T, composed, flat graph.Reader) {
	t.Helper()
	edges := slices.DeleteFunc(composed.AllEdges(), func(e *graph.Edge) bool {
		return e.Kind == graph.EdgeMemberOf && strings.HasPrefix(e.From, "dep::") &&
			flat.GetNode(e.From) == nil && len(composed.GetInEdges(e.From)) == 0
	})
	builderSameStrings(t, "edges", builderRenderEdges(edges), builderRenderEdges(flat.AllEdges()))
}

func goBindingWithout(tree map[string]string, paths ...string) map[string]string {
	out := maps.Clone(tree)
	for _, path := range paths {
		delete(out, path)
	}
	return out
}

// goBindingCases are edits of go.mod and go.work that move what an import of an
// unchanged file binds to, and the package main.go is bound to afterwards.
var goBindingCases = []struct {
	name          string
	before, after map[string]string
	want          string // repo-relative, or a target outside the repository
	external      bool
}{
	{
		name:   "replace added",
		before: goBindingTree(), after: goBindingTree("go.mod", goBindingRoot+goBindingFork),
		want: "forks/a/config/config.go",
	},
	{
		name:   "replace removed",
		before: goBindingTree("go.mod", goBindingRoot+goBindingFork), after: goBindingTree(),
		want: "external::example.test/lib/config", external: true,
	},
	{
		name:   "replace moved to another folder",
		before: goBindingTree("go.mod", goBindingRoot+goBindingFork), after: goBindingTree("go.mod", goBindingRoot+goBindingOther),
		want: "forks/b/config/config.go",
	},
	{
		name:   "required module replaced by a folder",
		before: goBindingTree("go.mod", goBindingRoot+"\nrequire example.test/lib v1.0.0\n"),
		after:  goBindingTree("go.mod", goBindingRoot+"\nrequire example.test/lib v1.0.0\n"+goBindingFork),
		want:   "forks/a/config/config.go",
	},
	{
		name:   "go.work added",
		before: goBindingTree("go.mod", goBindingRoot+goBindingFork),
		after:  goBindingTree("go.mod", goBindingRoot+goBindingFork, "go.work", goBindingWork+goBindingOther),
		want:   "forks/b/config/config.go",
	},
	{
		name:   "go.work moved to another folder",
		before: goBindingTree("go.work", goBindingWork+goBindingFork),
		after:  goBindingTree("go.work", goBindingWork+goBindingOther),
		want:   "forks/b/config/config.go",
	},
	{
		name:   "go.work removed",
		before: goBindingTree("go.mod", goBindingRoot+goBindingFork, "go.work", goBindingWork+goBindingOther),
		after:  goBindingTree("go.mod", goBindingRoot+goBindingFork),
		want:   "forks/a/config/config.go",
	},
	{
		name:   "go.work uses a module that replaces it",
		before: goBindingTree("forks/b/go.mod", "module example.test/fork-b\n\ngo 1.23\n\nreplace example.test/lib => ./\n", "go.work", goBindingWork),
		after:  goBindingTree("forks/b/go.mod", "module example.test/fork-b\n\ngo 1.23\n\nreplace example.test/lib => ./\n", "go.work", goBindingWork+"use ./forks/b\n"),
		want:   "forks/b/config/config.go",
	},
	{
		name:   "module path of a nested module",
		before: goBindingTree(), after: goBindingTree("forks/b/go.mod", "module example.test/lib\n\ngo 1.23\n"),
		want: "forks/b/config/config.go",
	},
	{
		name:   "folder added with its replace",
		before: goBindingWithout(goBindingTree("go.mod", goBindingRoot+goBindingFork), "forks/b/go.mod", "forks/b/config/config.go"),
		after:  goBindingTree("go.mod", goBindingRoot+goBindingOther),
		want:   "forks/b/config/config.go",
	},
	{
		name:   "folder deleted with its replace",
		before: goBindingTree("go.mod", goBindingRoot+goBindingFork),
		after:  goBindingWithout(goBindingTree("go.mod", goBindingRoot+goBindingOther), "forks/a/go.mod", "forks/a/config/config.go"),
		want:   "forks/b/config/config.go",
	},
	{
		name:   "importer edited with the replace",
		before: goBindingTree("go.mod", goBindingRoot+goBindingFork),
		after: goBindingTree("go.mod", goBindingRoot+goBindingOther,
			"main.go", "package main\n\nimport \"example.test/lib/config\"\n\nfunc main() { config.Load().Apply(); config.OnlyB() }\n"),
		want: "forks/b/config/config.go",
	},
}

// TestAGoBindingEditMatchesACleanIndex pins that a commit layer over an edit of
// go.mod or go.work serves the bindings of a clean index, for the files that
// import the moved package and for the ones that only use its types.
func TestAGoBindingEditMatchesACleanIndex(t *testing.T) {
	for _, tc := range goBindingCases {
		t.Run(tc.name, func(t *testing.T) {
			c := buildClosureCase(t, tc.before, tc.after)
			want := tc.want
			if !tc.external {
				want = builderRepoPrefix + "/" + want
			}
			file := builderRepoPrefix + "/main.go"
			require.Equal(t, []string{want}, goImportTargets(c.flat, file), "clean index")
			require.Equal(t, []string{want}, goImportTargets(c.composed, file), "layer")
			assertGoBindingParity(t, c.composed, c.flat)
			require.False(t, c.report.ClosureTruncated)
			require.NotContains(t, c.report.ClosureDependentPaths, "useplain/use.go")
		})
	}
}

// goBindingDirtyLayer commits and indexes before, writes after uncommitted, and
// returns the view of the layer built for it beside a clean index. limit caps
// the files taken along, zero for the default.
func goBindingDirtyLayer(t *testing.T, limit int, before, after map[string]string) (composed, flat graph.Reader, report BuildReport) {
	t.Helper()
	builderIsolateGit(t)
	dir := builderTempDir(t, "repo")
	builderGit(t, dir, "init", "--initial-branch=main")
	builderWriteTree(t, dir, before)
	builderGit(t, dir, "add", "-A")
	builderGit(t, dir, "commit", "-m", "A")
	store := builderOpenStore(t, "base")
	builderIndex(t, store, dir)

	builderWriteTree(t, dir, after)
	builder := builderNewBuilder(store)
	builder.Config.AffectedByReresolveMax = limit
	generation, report, err := builder.BuildDirtyLayer(context.Background(), DirtyLayerRequest{
		Identity: builderDirtyIdentity(),
		Base:     store, CheckoutRoot: dir,
		RepoPrefix: builderRepoPrefix, WorkspaceID: builderRepoPrefix, ProjectID: builderRepoPrefix,
	})
	require.NoError(t, err)
	clean := builderOpenStore(t, "flat")
	builderIndex(t, clean, dir)
	return builderComposed(t, store, generation), clean, report
}

// TestADirtyGoBindingEditMatchesACleanIndex is the same for uncommitted edits.
func TestADirtyGoBindingEditMatchesACleanIndex(t *testing.T) {
	for _, tc := range goBindingCases {
		t.Run(tc.name, func(t *testing.T) {
			composed, flat, _ := goBindingDirtyLayer(t, 0, tc.before, tc.after)
			assertGoBindingParity(t, composed, flat)
		})
	}
}

// TestAGoBindingEditThatMovesNothingReDerivesNothing pins that a manifest edit
// costs no importer when what it says about bindings stays the same.
func TestAGoBindingEditThatMovesNothingReDerivesNothing(t *testing.T) {
	for _, tc := range []struct{ name, before, after string }{
		{"go version", goBindingWork + goBindingFork, "go 1.24\n\nuse .\n" + goBindingFork},
		{"replace of a module nothing imports", goBindingWork + goBindingFork, goBindingWork + goBindingFork + "\nreplace example.test/other => ./forks/b\n"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c := buildClosureCase(t, goBindingTree("go.work", tc.before), goBindingTree("go.work", tc.after))
			require.Empty(t, c.report.ClosureDependentPaths)
			assertGoBindingParity(t, c.composed, c.flat)
		})
	}
}

// TestTheCapServesReboundImportersFirst pins that the importers of other
// requirements, which any replace edit offers, don't push out the ones it moves.
func TestTheCapServesReboundImportersFirst(t *testing.T) {
	const require1 = goBindingRoot + "\nrequire example.org/x v1.0.0\n"
	tree := func(goMod string) map[string]string {
		const body = "\n\nimport \"example.org/x\"\n\nfunc Use() int { return x.Do() }\n"
		return goBindingTree("go.mod", goMod, "aa/a.go", "package aa"+body, "ab/a.go", "package ab"+body)
	}
	_, _, report := goBindingDirtyLayer(t, 2, tree(require1+goBindingFork), tree(require1+goBindingOther))
	require.True(t, report.ClosureDependentsTruncated)
	require.Equal(t, []string{"main.go", "via/via.go"}, report.ClosureDependentPaths)
}
