//go:build !gortex_indexer_sharded || gortex_indexer_shard2

package indexer

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
	"go.uber.org/zap"

	"github.com/zzet/gortex/internal/config"
	"github.com/zzet/gortex/internal/graph"
	"github.com/zzet/gortex/internal/graph/store_sqlite"
	"github.com/zzet/gortex/internal/parser"
	"github.com/zzet/gortex/internal/search"
)

func TestGoCapturedSelectorSuppliesOnlyItsPackage(t *testing.T) {
	const file = "p/use_test.go"
	caller := &graph.Node{ID: file + "::use", Name: "use", FilePath: file, Kind: graph.KindFunction}
	target := &graph.Node{ID: "p/lib.go::F", Name: "F", FilePath: "p/lib.go", Kind: graph.KindFunction}
	for _, tc := range []struct {
		meta  map[string]any
		call  string
		taken bool
	}{
		{map[string]any{"go_selector": "lib::F"}, "F", false},
		{map[string]any{"go_import": "lib::F"}, "F", false},
		{map[string]any{"go_selector": "lib::F"}, "extern::other::F", false},
		{map[string]any{"go_import": "lib::F"}, "extern::other::F", false},
		{map[string]any{"go_selector": "lib::F"}, "extern::lib::F", true},
		{map[string]any{"go_import": "lib::F"}, "extern::lib::F", true},
		{nil, "extern::lib::F", true},
	} {
		g := graph.New()
		e := &graph.Edge{From: caller.ID, To: target.ID, Kind: graph.EdgeCalls, FilePath: file, Line: 3, Origin: graph.OriginASTResolved, Meta: tc.meta}
		g.AddBatch([]*graph.Node{caller, target}, []*graph.Edge{e})
		reuse, _, _ := captureIncrementalState(g, file)
		pending := &graph.Edge{From: caller.ID, To: graph.UnresolvedMarker + tc.call, Kind: graph.EdgeCalls, FilePath: file, Line: 3}
		require.NotEmpty(t, reuse)
		require.Equal(t, tc.taken, lookupReuseVal(reuse, pending) != nil, "%s, noted %v", tc.call, tc.meta)

		// The daemon also carries a binding over by its line in the function.
		stage := &incrementalBatchStage{
			graphPath: file, priorNodes: []*graph.Node{caller}, reuse: reuse,
			result: &parser.ExtractionResult{Nodes: []*graph.Node{caller}, Edges: []*graph.Edge{pending}},
		}
		view := incrementalPriorView{outByNode: map[string][]*graph.Edge{caller.ID: {e}}}
		carried := stagePriorBindings(g, []*incrementalBatchStage{stage}, view, nil)
		require.Equal(t, tc.taken, len(carried) == 1, "by line: %s, noted %v", tc.call, tc.meta)
	}
}

// Two packages can have a function of one name, and one caller can use both.
// After a save, a call of a package outside the project must not lead to the
// function of the project, and the calls of the project keep their links when
// lines move.
func TestGoCallsOfTwoPackagesKeepTheirPackage(t *testing.T) {
	const (
		webFile = "package web\n\nfunc Error(code int, err error) error { return err }\n"
		serve   = `package app

import (
	"example.com/shop/web"
	"example.org/log"
)

func Serve(err error) error {
	log.Print(log.Error(err))
	if err == nil {
		return web.Error(400, err)
	}
	return web.Error(500, err)
}
`
	)
	root := t.TempDir()
	webPath, servePath := filepath.Join(root, "web", "errors.go"), filepath.Join(root, "app", "serve.go")
	require.NoError(t, os.MkdirAll(filepath.Dir(webPath), 0o755))
	require.NoError(t, os.MkdirAll(filepath.Dir(servePath), 0o755))
	writeFile(t, filepath.Join(root, "go.mod"), "module example.com/shop\n\ngo 1.22\n")
	writeFile(t, webPath, webFile)
	writeFile(t, servePath, serve)

	cm := newTestConfigManager(t)
	cm.Global().ReplaceRepos([]config.RepoEntry{{Name: "repo", Path: root}})
	store, err := store_sqlite.Open(filepath.Join(t.TempDir(), "store.sqlite"))
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, store.Close()) })
	mi := NewMultiIndexer(graph.Store(store), newTestRegistry(), search.NewNull(), cm, zap.NewNop())
	t.Cleanup(func() { require.NoError(t, mi.Close(context.Background())) })
	_, err = mi.IndexAll()
	require.NoError(t, err)

	verify := func(phase string, moved int) {
		t.Helper()
		var own []int
		for _, e := range store.GetOutEdges("repo/app/serve.go::Serve") {
			if e.Kind != graph.EdgeCalls || e.To != "repo/web/errors.go::Error" {
				continue
			}
			own = append(own, e.Line)
			require.Equal(t, graph.OriginASTResolved, e.Origin, "%s: line %d", phase, e.Line)
		}
		require.ElementsMatch(t, []int{11 + moved, 13 + moved}, own, "%s: lines with a call of web.Error", phase)
	}
	verify("new index", 0)

	writeFile(t, servePath, serve+"\n// saved\n")
	_, err = mi.IncrementalReindexRepo("repo", []string{servePath})
	require.NoError(t, err)
	verify("after a save", 0)

	writeFile(t, servePath, strings.Replace(serve, "func Serve", "// Serve answers.\n//\n// It logs, too.\nfunc Serve", 1))
	require.NoError(t, mi.GetIndexer("repo").IndexFile(servePath))
	verify("after a save of one file that moves the lines", 3)

	// A branch switch changes several files at once.
	writeFile(t, webPath, webFile+"\nfunc NotFound() error { return nil }\n")
	writeFile(t, servePath, serve)
	_, err = mi.IncrementalReindexRepo("repo", []string{webPath, servePath})
	require.NoError(t, err)
	verify("after a switch", 0)
}

func TestGoOrdinaryTestSuffixPackage(t *testing.T) {
	target := &graph.Node{Kind: graph.KindFunction, FilePath: "p/lib.go", Meta: map[string]any{graph.MetaGoPackage: "lib_test"}}
	pending := &graph.Edge{FilePath: "main.go", To: "unresolved::extern::p::F"}
	require.False(t, otherGoForm(pending, target))
	target.FilePath = "p/lib_test.go"
	require.True(t, otherGoForm(pending, target))
}

// TestGoExternalTestPackageCallsStayInOwnPackage pins #2928:
// a Go folder can hold both package p and its external test package p_test.
// Calls in p never bind to functions of p_test, and calls in p_test never bind
// to functions of p, on fresh index, after saves, and after restart/upgrade.
// A call to a function that exists once in its own package is confirmed
// (ast_resolved) even when the other package declares the same name.
func TestGoExternalTestPackageCallsStayInOwnPackage(t *testing.T) {
	const (
		goMod = "module example.com/pkgsep\n\ngo 1.22\n"
		aTest = `package p

func helper() {}

func onlyInP() {}

func OnlyInPExported() {}

func SharedExported() {}

func TestInternal() {
	helper()
	onlyInPTest()
	OnlyInPTestExported()
}
`
		a2Test = `package p

func TestInternalCrossFile() {
	helper()
	onlyInPTest()
}
`
		bExtTest = `package p_test

func helper() {}

func onlyInPTest() {}

func OnlyInPTestExported() {}

func SharedExported() {}
`
		cExtTest = `package p_test

import "example.com/pkgsep"

type runner struct{}

func TestC() {
	helper()
	onlyInP()
	OnlyInPExported()
	SharedExported()
	pkgsep.OnlyInPExported()
	pkgsep.SharedExported()
}

func (r *runner) Run() {
	helper()
}
`
		dDotExtTest = `package p_test

import . "example.com/pkgsep"

func TestDotImport() {
	OnlyInPExported()
}
`
	)

	root := t.TempDir()
	aPath := filepath.Join(root, "a_test.go")
	a2Path := filepath.Join(root, "a2_test.go")
	bPath := filepath.Join(root, "b_ext_test.go")
	cPath := filepath.Join(root, "c_ext_test.go")
	dPath := filepath.Join(root, "d_dot_ext_test.go")
	writeFile(t, filepath.Join(root, "go.mod"), goMod)
	writeFile(t, aPath, aTest)
	writeFile(t, a2Path, a2Test)
	writeFile(t, bPath, bExtTest)
	writeFile(t, cPath, cExtTest)
	writeFile(t, dPath, dDotExtTest)

	entry := config.RepoEntry{Name: "repo", Path: root}
	cm := newTestConfigManager(t)
	cm.Global().ReplaceRepos([]config.RepoEntry{entry})
	store, err := store_sqlite.Open(filepath.Join(t.TempDir(), "store.sqlite"))
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, store.Close()) })

	mi := NewMultiIndexer(graph.Store(store), newTestRegistry(), search.NewNull(), cm, zap.NewNop())
	t.Cleanup(func() { require.NoError(t, mi.Close(context.Background())) })
	_, err = mi.IndexAll()
	require.NoError(t, err)

	callAt := func(caller string, line int) *graph.Edge {
		t.Helper()
		for _, e := range store.GetOutEdges(caller) {
			if e.Kind == graph.EdgeCalls && e.Line == line {
				return e
			}
		}
		t.Fatalf("missing call edge from %s at line %d", caller, line)
		return nil
	}

	verify := func(t *testing.T, phase string) {
		t.Helper()

		// c_ext_test.go::TestC (package p_test)
		eHelper := callAt("repo/c_ext_test.go::TestC", 8)
		require.Equal(t, "repo/b_ext_test.go::helper", eHelper.To, "%s: TestC helper()", phase)
		require.Equal(t, graph.OriginASTResolved, eHelper.Origin, "%s: TestC helper() must be ast_resolved", phase)

		eOnlyInP := callAt("repo/c_ext_test.go::TestC", 9)
		require.True(t, graph.IsUnresolvedTarget(eOnlyInP.To), "%s: p_test must not bind onlyInP() to p (got %s)", phase, eOnlyInP.To)

		eOnlyInPExp := callAt("repo/c_ext_test.go::TestC", 10)
		if !graph.IsUnresolvedTarget(eOnlyInPExp.To) {
			var cMeta, tMeta map[string]any
			if cn := store.GetNode("repo/c_ext_test.go::TestC"); cn != nil {
				cMeta = cn.Meta
			}
			if tn := store.GetNode(eOnlyInPExp.To); tn != nil {
				tMeta = tn.Meta
			}
			t.Fatalf("%s: bare OnlyInPExported() in p_test must not bind to p (got %s origin=%q meta=%v callerMeta=%v targetMeta=%v)",
				phase, eOnlyInPExp.To, eOnlyInPExp.Origin, eOnlyInPExp.Meta, cMeta, tMeta)
		}

		eShared := callAt("repo/c_ext_test.go::TestC", 11)
		require.Equal(t, "repo/b_ext_test.go::SharedExported", eShared.To, "%s: bare SharedExported() in p_test", phase)
		require.Equal(t, graph.OriginASTResolved, eShared.Origin, "%s: bare SharedExported() in p_test must be ast_resolved", phase)

		eQualOnly := callAt("repo/c_ext_test.go::TestC", 12)
		require.Equal(t, "repo/a_test.go::OnlyInPExported", eQualOnly.To, "%s: qualified pkgsep.OnlyInPExported()", phase)

		eQualShared := callAt("repo/c_ext_test.go::TestC", 13)
		require.Equal(t, "repo/a_test.go::SharedExported", eQualShared.To, "%s: qualified pkgsep.SharedExported() must bind to package p, not p_test", phase)

		// Method in c_ext_test.go calling package-local helper() (uses KindFile go_package)
		eMethodHelper := callAt("repo/c_ext_test.go::runner.Run", 17)
		require.Equal(t, "repo/b_ext_test.go::helper", eMethodHelper.To, "%s: runner.Run helper()", phase)
		require.Equal(t, graph.OriginASTResolved, eMethodHelper.Origin, "%s: runner.Run helper() must be ast_resolved", phase)

		// a_test.go::TestInternal (package p)
		eIntHelper := callAt("repo/a_test.go::TestInternal", 12)
		require.Equal(t, "repo/a_test.go::helper", eIntHelper.To, "%s: TestInternal helper()", phase)
		require.Equal(t, graph.OriginASTResolved, eIntHelper.Origin, "%s: TestInternal helper() must be ast_resolved", phase)

		eOnlyInPTest := callAt("repo/a_test.go::TestInternal", 13)
		require.True(t, graph.IsUnresolvedTarget(eOnlyInPTest.To), "%s: package p must not bind onlyInPTest() to p_test (got %s)", phase, eOnlyInPTest.To)

		eOnlyInPTestExp := callAt("repo/a_test.go::TestInternal", 14)
		require.True(t, graph.IsUnresolvedTarget(eOnlyInPTestExp.To), "%s: package p must not bind OnlyInPTestExported() to p_test (got %s)", phase, eOnlyInPTestExp.To)

		// a2_test.go::TestInternalCrossFile (package p calling helper() in a_test.go, not b_ext_test.go)
		eCrossPHelper := callAt("repo/a2_test.go::TestInternalCrossFile", 4)
		require.Equal(t, "repo/a_test.go::helper", eCrossPHelper.To, "%s: TestInternalCrossFile helper()", phase)
		require.Equal(t, graph.OriginASTResolved, eCrossPHelper.Origin, "%s: TestInternalCrossFile helper() must be ast_resolved", phase)

		eCrossPOnlyTest := callAt("repo/a2_test.go::TestInternalCrossFile", 5)
		require.True(t, graph.IsUnresolvedTarget(eCrossPOnlyTest.To), "%s: package p cross-file must not bind onlyInPTest() to p_test (got %s)", phase, eCrossPOnlyTest.To)

		// d_dot_ext_test.go::TestDotImport (package p_test with dot import of p)
		eDot := callAt("repo/d_dot_ext_test.go::TestDotImport", 6)
		require.Equal(t, "repo/a_test.go::OnlyInPExported", eDot.To, "%s: dot-imported OnlyInPExported()", phase)
	}

	verify(t, "fresh index")

	// Save c_ext_test.go
	writeFile(t, cPath, cExtTest+"\n// saved\n")
	_, err = mi.IncrementalReindexRepo("repo", []string{cPath})
	require.NoError(t, err)
	verify(t, "after save c_ext_test.go")

	// Save a_test.go
	writeFile(t, aPath, aTest+"\n// saved\n")
	_, err = mi.IncrementalReindexRepo("repo", []string{aPath})
	require.NoError(t, err)
	verify(t, "after save a_test.go")

	// Save b_ext_test.go
	writeFile(t, bPath, bExtTest+"\n// saved\n")
	_, err = mi.IncrementalReindexRepo("repo", []string{bPath})
	require.NoError(t, err)
	verify(t, "after save b_ext_test.go")

	// Restart reconcile (clean)
	prior := mi.GetIndexer("repo").FileMtimes()
	restarted := NewMultiIndexer(graph.Store(store), newTestRegistry(), search.NewNull(), cm, zap.NewNop())
	t.Cleanup(func() { require.NoError(t, restarted.Close(context.Background())) })
	_, err = restarted.ReconcileRepoCtx(t.Context(), entry, prior)
	require.NoError(t, err)
	verify(t, "after restart")

	// Simulated upgrade from pre-go_package extractor version (go=17)
	state, found, err := store.GetRepoIndexState("repo")
	require.NoError(t, err)
	require.True(t, found)
	older := extractorVersionsSnapshot()
	older["go"] = 17
	encoded, err := json.Marshal(older)
	require.NoError(t, err)
	state.ExtractorVersions = string(encoded)
	require.NoError(t, store.SetRepoIndexState(state))

	upgraded := NewMultiIndexer(graph.Store(store), newTestRegistry(), search.NewNull(), cm, zap.NewNop())
	t.Cleanup(func() { require.NoError(t, upgraded.Close(context.Background())) })
	_, err = upgraded.ReconcileRepoCtx(t.Context(), entry, restarted.GetIndexer("repo").FileMtimes())
	require.NoError(t, err)
	verify(t, "after upgrade from go=17")
}

// TestPlatformVersionGuessDoesNotReplaceGoTypesInWorktree pins the #2928
// platform-version regression: when a folder has one implementation per
// platform and go-types resolved the call in the main checkout, a linked
// worktree commit layer that re-derives the caller before go-types runs must
// not let its unstamped guess replace the go-types binding from below.
func TestPlatformVersionGuessDoesNotReplaceGoTypesInWorktree(t *testing.T) {
	builderIsolateGit(t)
	t.Setenv("GORTEX_ENRICH_MIN_NODES", "1")
	t.Setenv("GORTEX_SHADOW_MAX_FILES", "0")

	repo := builderTempDir(t, "platform-versions")
	builderGit(t, repo, "init", "--initial-branch=main")
	tree := map[string]string{
		"go.mod":          "module example.com/platver\n\ngo 1.22\n",
		"plat_darwin.go":  "//go:build darwin\n\npackage platver\n\nfunc platformPick() int { return 1 }\n",
		"plat_linux.go":   "//go:build linux\n\npackage platver\n\nfunc platformPick() int { return 2 }\n",
		"plat_windows.go": "//go:build windows\n\npackage platver\n\nfunc platformPick() int { return 3 }\n",
		"helper.go":       "package platver\n\nfunc helper() int { return 10 }\n",
		"caller.go":       "package platver\n\nfunc Use() int {\n\treturn platformPick() + helper()\n}\n",
	}
	builderWriteTree(t, repo, tree)
	builderGit(t, repo, "add", "-A")
	builderGit(t, repo, "commit", "-m", "base")
	baseTree := builderGit(t, repo, "rev-parse", "HEAD^{tree}")

	store := builderOpenStore(t, "platform-versions")
	manager := goTypesManager(t)
	builderIndexSemantic(manager)(t, store, repo)

	wantTarget := builderRepoPrefix + "/plat_" + runtime.GOOS + ".go::platformPick"
	wrongGuess := builderRepoPrefix + "/plat_aaa_plan9.go::platformPick"
	use := builderRepoPrefix + "/caller.go::Use"

	baseTargets := builderCallTargets(store, use)
	require.Equal(t, graph.OriginLSPResolved, baseTargets[wantTarget],
		"base index must have go-types binding to %s (got %v)", wantTarget, baseTargets)

	// Add an alphabetically-earlier platform file (so AST fallback picks it on
	// every OS) and edit helper.go so caller.go is re-derived in the commit
	// layer while no semantic provider runs on the worktree layer yet.
	tree["plat_aaa_plan9.go"] = "//go:build plan9\n\npackage platver\n\nfunc platformPick() int { return 0 }\n"
	tree["helper.go"] = "package platver\n\nfunc helper() int64 { return 10 }\n"
	builderWriteTree(t, repo, tree)
	builderGit(t, repo, "add", "-A")
	builderGit(t, repo, "commit", "-m", "add plan9 platform file and change helper")
	targetTree := builderGit(t, repo, "rev-parse", "HEAD^{tree}")

	b := builderNewBuilder(store)
	// Deliberately leave b.Semantic nil to model the worktree before go-types runs.
	id, report, err := b.BuildCommitLayer(context.Background(), CommitLayerRequest{
		Identity: GenerationIdentity{
			OwnerKind: "dedicated_graph", GraphID: "graph-platver",
			LayerID: "platver-layer", CheckoutID: "platver-checkout",
		},
		Base: store, RepoDir: repo, RootPath: repo,
		BaseTreeOID: baseTree, TargetTreeOID: targetTree,
		RepoPrefix: builderRepoPrefix, WorkspaceID: builderRepoPrefix, ProjectID: builderRepoPrefix,
	})
	require.NoError(t, err)
	require.Contains(t, report.ClosureDependentPaths, "caller.go",
		"caller.go must be re-derived for this fixture to exercise semanticCarryOver")

	composed := builderComposed(t, store, id)
	got := builderCallTargets(composed, use)
	require.Equal(t, graph.OriginLSPResolved, got[wantTarget],
		"worktree layer dropped go-types binding to %s (got %v)", wantTarget, got)
	require.NotContains(t, got, wrongGuess,
		"worktree layer must not let unstamped platform guess replace/linger beside go-types binding (got %v)", got)
}
