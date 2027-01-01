//go:build !gortex_indexer_sharded || gortex_indexer_shard1

package indexer

import (
	"context"
	"fmt"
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

// TestAGoBindingEditReplacesCompilerLinks pins, over an index that the Go
// compiler confirmed, that a replace which moves an unchanged importer leaves no
// link into the old folder, for every kind of layer and in both directions. Two
// calls of one name share a line in main.go, and both it and indirect/use.go,
// which doesn't import the module, call a method of a type from core, which lib
// itself doesn't import.
func TestAGoBindingEditReplacesCompilerLinks(t *testing.T) {
	builderIsolateGit(t)
	t.Setenv("GORTEX_ENRICH_MIN_NODES", "1")
	tree := func(folder string) map[string]string {
		files := map[string]string{
			"go.mod": "module example.test/app\n\ngo 1.23\n\nrequire example.test/lib v0.0.0\n\nreplace example.test/lib => ./forks/" + folder + "/lib\n",
			"main.go": "package main\n\nimport \"example.test/lib\"\n\ntype name struct{}\n\nfunc (name) String() string { return \"\" }\n\n" +
				"func named() (int, name) { return 0, name{} }\n\n" +
				"func main() {\n\t_, n := named()\n\tlib.String(n.String())\n\tlib.Load().Apply()\n\tlib.Load().Box().Open().Ping()\n}\n",
			"via/via.go":      "package via\n\nimport \"example.test/lib\"\n\nfunc Open() *lib.Settings { return lib.Load() }\n",
			"indirect/use.go": "package indirect\n\nimport \"example.test/app/via\"\n\nfunc Use() int { return via.Open().Apply() + via.Open().Box().Open().Ping() }\n",
			"plain/plain.go":  "package plain\n\ntype Job struct{}\n\nfunc (Job) Apply() int { return 1 }\n\nfunc (Job) Ping() int { return 1 }\n\nfunc (Job) String() string { return \"\" }\n",
		}
		for _, fork := range []string{"forks/a/lib/", "forks/b/lib/"} {
			files[fork+"go.mod"] = "module example.test/lib\n\ngo 1.23\n"
			files[fork+"lib.go"] = "package lib\n\nimport \"example.test/lib/inner\"\n\ntype Settings struct{}\n\nfunc (*Settings) Apply() int { return 1 }\n\n" +
				"func (*Settings) Box() *inner.Box { return nil }\n\nfunc Load() *Settings { return &Settings{} }\n\nfunc String(s string) string { return s }\n"
			files[fork+"inner/inner.go"] = "package inner\n\nimport \"example.test/lib/core\"\n\ntype Box struct{}\n\nfunc (*Box) Open() *core.Item { return nil }\n"
			files[fork+"core/core.go"] = "package core\n\ntype Item struct{}\n\nfunc (*Item) Ping() int { return 1 }\n"
		}
		return files
	}
	mgr := goTypesManager(t)
	index := semanticIndexOver(mgr, builderGoRegistry)
	// calls renders the calls of the application, with who confirmed them or
	// without.
	calls := func(r graph.Reader, confirmed bool) []string {
		var out []string
		for _, e := range r.AllEdges() {
			if e.Kind != graph.EdgeCalls || graph.IsUnresolvedTarget(e.To) {
				continue
			}
			if confirmed {
				out = append(out, semanticRenderEdge(e))
			} else {
				out = append(out, fmt.Sprintf("%s:%d -> %s", e.From, e.Line, e.To))
			}
		}
		slices.Sort(out)
		return out
	}
	for _, move := range [][2]string{{"a", "b"}, {"b", "a"}} {
		dir := builderTempDir(t, "repo")
		builderGit(t, dir, "init", "--initial-branch=main")
		builderWriteTree(t, dir, tree(move[0]))
		builderGit(t, dir, "add", "-A")
		builderGit(t, dir, "commit", "-m", "A")
		baseTree := builderGit(t, dir, "rev-parse", "HEAD^{tree}")
		store := builderOpenStore(t, "base")
		index(t, store, dir)
		builderWriteTree(t, dir, tree(move[1]))
		clean := builderOpenStore(t, "clean")
		index(t, clean, dir)
		builder := builderNewBuilderOver(store, builderGoRegistry)
		builder.Semantic = mgr
		oldCalls := calls(store, false)
		require.Contains(t, oldCalls, fmt.Sprintf("repo/indirect/use.go::Use:5 -> repo/forks/%s/lib/core/core.go::Item.Ping", move[0]))

		for _, compiler := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s to %s, uncommitted, compiler=%t", move[0], move[1], compiler), func(t *testing.T) {
				identity := builderDirtyIdentity()
				identity.LayerID = fmt.Sprintf("dirty-%t", compiler)
				generation, report, err := builder.BuildDirtyLayer(t.Context(), DirtyLayerRequest{
					Identity: identity, Base: store, CheckoutRoot: dir, deferEnrichment: !compiler,
					RepoPrefix: builderRepoPrefix, WorkspaceID: builderRepoPrefix, ProjectID: builderRepoPrefix,
				})
				require.NoError(t, err)
				require.Subset(t, report.ClosureDependentPaths, []string{"main.go", "via/via.go", "indirect/use.go"})
				view := builderComposed(t, store, generation)
				if compiler {
					require.Equal(t, []string{"go"}, report.Enrichment.Ran)
					builderSameStrings(t, "calls", calls(view, true), calls(clean, true))
					return
				}
				// Nobody confirms a call here, so some are missing. None may be wrong.
				got := calls(view, false)
				require.Subset(t, calls(clean, false), got)
				require.Contains(t, got, fmt.Sprintf("repo/main.go::main:13 -> repo/forks/%s/lib/lib.go::String", move[1]))
			})
		}
		builderGit(t, dir, "add", "-A")
		builderGit(t, dir, "commit", "-m", "B")
		t.Run(fmt.Sprintf("%s to %s, committed", move[0], move[1]), func(t *testing.T) {
			generation, report, err := builder.BuildCommitLayer(t.Context(), CommitLayerRequest{
				Identity: builderDirtyIdentity(), Base: store, RepoDir: dir,
				BaseTreeOID: baseTree, TargetTreeOID: builderGit(t, dir, "rev-parse", "HEAD^{tree}"),
				RepoPrefix: builderRepoPrefix, WorkspaceID: builderRepoPrefix, ProjectID: builderRepoPrefix,
			})
			require.NoError(t, err)
			require.True(t, report.CommittedTypecheck.Ran)
			builderSameStrings(t, "calls", calls(builderComposed(t, store, generation), true), calls(clean, true))
		})
	}
}

// TestAGoBindingEditMovesCallersOfANestedModule pins, over an index that the Go
// compiler confirmed, the links of files that a replace moves between two copies
// of a module, each holding a nested module of its own. main.go also imports the
// nested one, whose import stays where it was. The types of in and alias
// implement an interface of the module that no file of the application names. The
// writers in pack come from the standard library, and only their type's name
// equals the one in zapio.
func TestAGoBindingEditMovesCallersOfANestedModule(t *testing.T) {
	builderIsolateGit(t)
	t.Setenv("GORTEX_ENRICH_MIN_NODES", "1")
	t.Setenv("GOPROXY", "off")
	tree := func(copied string, workspace bool) map[string]string {
		const use = "func %s() {\n\tlib.String(\"a\")\n\tlib.Load().Apply()\n}\n"
		files := map[string]string{
			"go.work":    "go 1.23\n\nuse ./app\n",
			"app/go.mod": "module example.test/app\n\ngo 1.23\n\nrequire example.test/lib v0.0.0\n",
			"app/main.go": "package main\n\nimport (\n\t\"example.test/lib\"\n\t\"example.test/lib/exp/slog\"\n)\n\n" +
				fmt.Sprintf(use, "main") + "\nfunc log() { slog.New() }\n",
			"app/other.go": "package main\n\nimport \"example.test/lib\"\n\n" + fmt.Sprintf(use, "other"),
			"app/in/in.go": "package in\n\nimport \"example.test/lib/core\"\n\ntype Head struct{}\n\nfunc (Head) MarshalIt(core.Encoder) error { return nil }\n" +
				"\ntype File struct{}\n\nfunc (File) Write([]byte) (int, error) { return 0, nil }\n\nfunc (File) Close() error { return nil }\n" +
				"\ntype Pipe struct{}\n\nfunc (Pipe) Write([]byte) (int, error) { return 0, nil }\n\nfunc (Pipe) Close() error { return nil }\n",
			"app/alias/alias.go": "package alias\n\nimport (\n\t\"example.test/app/in\"\n\t\"example.test/lib/core\"\n)\n\ntype Head = in.Head\n\nfunc Use(e core.Encoder) { _ = Head{}.MarshalIt(e) }\n",
			"app/plain/plain.go": "package plain\n\ntype Job struct{}\n\nfunc (Job) Apply() int { return 1 }\n\nfunc (Job) String() string { return \"\" }\n",
			"app/pack/pack.go": "package pack\n\nimport (\n\t\"archive/tar\"\n\t\"io\"\n\t\"mime/multipart\"\n\n\t\"example.test/lib\"\n)\n\n" +
				"func Pack(f io.Writer, v []byte) {\n\tlib.String(\"a\")\n\ttw := tar.NewWriter(f)\n\t_, _ = tw.Write(v)\n\t_ = tw.Close()\n" +
				"\tform := multipart.NewWriter(f)\n\t_ = form.Close()\n\t_, _ = f.Write(v)\n}\n",
		}
		// More methods of these names than a layer reads in full, ahead of zapio's.
		crowd := "package aaa\n"
		for i := range 260 {
			crowd += fmt.Sprintf("\ntype T%[1]d struct{}\n\nfunc (T%[1]d) Write([]byte) (int, error) { return 0, nil }\n\nfunc (T%[1]d) Close() error { return nil }\n", i)
		}
		files["app/aaa/crowd.go"] = crowd
		if workspace {
			files["go.work"] += "\nreplace example.test/lib => ./copies/" + copied + "/lib\n"
		} else {
			files["app/go.mod"] += "\nreplace example.test/lib => ../copies/" + copied + "/lib\n"
		}
		for _, dir := range []string{"copies/a/lib/", "copies/b/lib/"} {
			files[dir+"go.mod"] = "module example.test/lib\n\ngo 1.23\n"
			files[dir+"lib.go"] = "package lib\n\ntype Settings struct{}\n\nfunc (*Settings) Apply() int { return 1 }\n\nfunc Load() *Settings { return &Settings{} }\n\nfunc String(s string) string { return s }\n"
			files[dir+"core/core.go"] = "package core\n\ntype Encoder interface{ Add(string) }\n\ntype Marshaler interface{ MarshalIt(Encoder) error }\n"
			files[dir+"zapio/writer.go"] = "package zapio\n\nimport \"example.test/lib\"\n\ntype Writer struct{ Log lib.Settings }\n\nfunc (w *Writer) Write(bs []byte) (n int, err error) { return 0, nil }\n\nfunc (w *Writer) Close() error { return nil }\n"
			files[dir+"exp/go.mod"] = "module example.test/lib/exp\n\ngo 1.23\n"
			files[dir+"exp/slog/slog.go"] = "package slog\n\nfunc New() int { return 1 }\n"
		}
		return files
	}
	mgr := goTypesManager(t)
	index := semanticIndexOver(mgr, builderGoRegistry)
	links := func(r graph.Reader) []string {
		var out []string
		for _, e := range r.AllEdges() {
			if strings.HasPrefix(e.FilePath, builderRepoPrefix+"/app/") && strings.Contains(e.To, "/copies/") {
				out = append(out, semanticRenderEdge(e))
			}
		}
		slices.Sort(out)
		return out
	}
	for _, workspace := range []bool{false, true} {
		for _, move := range [][2]string{{"a", "b"}, {"b", "a"}} {
			t.Run(fmt.Sprintf("%s to %s, workspace=%t", move[0], move[1], workspace), func(t *testing.T) {
				dir := builderTempDir(t, "repo")
				builderGit(t, dir, "init", "--initial-branch=main")
				builderWriteTree(t, dir, tree(move[0], workspace))
				builderGit(t, dir, "add", "-A")
				builderGit(t, dir, "commit", "-m", "A")
				baseTree := builderGit(t, dir, "rev-parse", "HEAD^{tree}")
				store, clean := builderOpenStore(t, "base"), builderOpenStore(t, "clean")
				index(t, store, dir)
				builderWriteTree(t, dir, tree(move[1], workspace))
				index(t, clean, dir)
				want := links(clean)
				require.True(t, slices.ContainsFunc(want, func(link string) bool {
					return strings.Contains(link, "app/alias/alias.go::Head") && strings.Contains(link, "copies/"+move[1]+"/lib/core/core.go::Marshaler")
				}), want)
				builder := builderNewBuilderOver(store, builderGoRegistry)
				builder.Semantic = mgr

				identity := builderDirtyIdentity()
				identity.LayerID = "dirty"
				generation, report, err := builder.BuildDirtyLayer(t.Context(), DirtyLayerRequest{
					Identity: identity, Base: store, CheckoutRoot: dir,
					RepoPrefix: builderRepoPrefix, WorkspaceID: builderRepoPrefix, ProjectID: builderRepoPrefix,
				})
				require.NoError(t, err)
				require.Equal(t, []string{"go"}, report.Enrichment.Ran)
				builderSameStrings(t, "dirty links", links(builderComposed(t, store, generation)), want)

				builderGit(t, dir, "add", "-A")
				builderGit(t, dir, "commit", "-m", "B")
				generation, report, err = builder.BuildCommitLayer(t.Context(), CommitLayerRequest{
					Identity: builderDirtyIdentity(), Base: store, RepoDir: dir,
					BaseTreeOID: baseTree, TargetTreeOID: builderGit(t, dir, "rev-parse", "HEAD^{tree}"),
					RepoPrefix: builderRepoPrefix, WorkspaceID: builderRepoPrefix, ProjectID: builderRepoPrefix,
				})
				require.NoError(t, err)
				require.True(t, report.CommittedTypecheck.Ran)
				builderSameStrings(t, "committed links", links(builderComposed(t, store, generation)), want)
			})
		}
	}
}
