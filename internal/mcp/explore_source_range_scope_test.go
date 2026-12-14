package mcp

import (
	"context"
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"
	"go.uber.org/zap"

	"github.com/zzet/gortex/internal/config"
	"github.com/zzet/gortex/internal/graph"
	"github.com/zzet/gortex/internal/indexer"
	"github.com/zzet/gortex/internal/parser"
	"github.com/zzet/gortex/internal/parser/languages"
	"github.com/zzet/gortex/internal/query"
	"github.com/zzet/gortex/internal/search/rerank"
)

func TestExploreSourceRangeScopedGraphPathAliases(t *testing.T) {
	const (
		rawPath      = "monolog/src/Monolog/Handler/FingersCrossedHandler.php"
		resolvedPath = "monolog-1800/monolog/src/Monolog/Handler/FingersCrossedHandler.php"
		scopedPath   = "monolog-1800/src/Monolog/Handler/FingersCrossedHandler.php"
	)
	scope := query.QueryOptions{RepoAllow: map[string]bool{"monolog-1800": true}}
	got := exploreSourceRangeScopedGraphPathAliases(rawPath, resolvedPath, "monolog-1800", scope)
	require.NotEmpty(t, got)
	require.Equal(t, resolvedPath, got[0], "a resolved exact path must remain authoritative")
	require.Contains(t, got, scopedPath)
	require.LessOrEqual(t, len(got), exploreSourceRangeMaxAliases)

	resolvedIndex := &fileSymbolIndex{}
	scopedIndex := &fileSymbolIndex{}
	require.Same(t, resolvedIndex, exploreSourceRangeIndex(map[string]*fileSymbolIndex{
		resolvedPath: resolvedIndex,
		scopedPath:   scopedIndex,
	}, got), "a synthesized scoped path must not displace an indexed resolved path")

	got = exploreSourceRangeScopedGraphPathAliases(
		"spdlog/include/spdlog/details/os-inl.h",
		"",
		"",
		query.QueryOptions{RepoAllow: map[string]bool{"spdlog-3488": true}},
	)
	require.NotEmpty(t, got)
	require.Equal(t, "spdlog-3488/include/spdlog/details/os-inl.h", got[0])

	require.Nil(t, exploreSourceRangeScopedGraphPathAliases(
		rawPath,
		"",
		"",
		query.QueryOptions{RepoAllow: map[string]bool{
			"monolog-1800": true,
			"monolog-1900": true,
		}},
	))
	require.Nil(t, exploreSourceRangeScopedGraphPathAliases(
		"other/src/x.go", "other-1900/src/x.go", "other-1900", scope,
	), "a path resolved to a foreign repo must not suffix-fallback into the allowed repo")
	unknownAliases := exploreSourceRangeScopedGraphPathAliases("other/src/x.go", "", "", scope)
	require.Equal(t, []string{"monolog-1800/other/src/x.go"}, unknownAliases)
	require.Nil(t, exploreSourceRangeIndex(map[string]*fileSymbolIndex{
		"monolog-1800/src/x.go": {},
	}, unknownAliases), "an unrecognized label must not be shortened into the allowed repo")
	unknownResolved := exploreSourceRangeScopedGraphPathAliases(
		"other/src/x.go", "monolog-1800/other/src/x.go", "monolog-1800", scope,
	)
	require.Equal(t, []string{"monolog-1800/other/src/x.go"}, unknownResolved)
	require.Nil(t, exploreSourceRangeIndex(map[string]*fileSymbolIndex{
		"monolog-1800/src/x.go": {},
	}, unknownResolved), "a resolved unknown label must retain only its exact spelling")

	for _, unsafe := range []string{`C:\other\src\x.go`, `\\server\share\x.go`, "../src/x.go", "other/../src/x.go", "monolog/../src/x.go"} {
		require.Nil(t, exploreSourceRangeScopedGraphPathAliases(unsafe, "", "", scope), unsafe)
	}
	for _, traversal := range []string{"other/../src/x.go", "monolog/../src/x.go"} {
		require.Nil(t, exploreSourceRangeScopedGraphPathAliases(
			traversal, "monolog-1800/src/x.go", "monolog-1800", scope,
		), traversal)
	}
	require.Equal(t, []string{"monolog-1800/src/x.go"}, exploreSourceRangeScopedGraphPathAliases(
		`C:\other\src\x.go`, "monolog-1800/src/x.go", "monolog-1800", scope,
	), "an absolute citation may retain only its resolved exact spelling")
}

func TestPromoteExploreSourceRangeCandidatesUsesSingleScopedRepoPrefix(t *testing.T) {
	const file = "monolog-1800/src/Monolog/Handler/FingersCrossedHandler.php"
	owner := &graph.Node{
		ID:         file + "::FingersCrossedHandler",
		Name:       "FingersCrossedHandler",
		QualName:   "Monolog.Handler.FingersCrossedHandler",
		Kind:       graph.KindType,
		FilePath:   file,
		RepoPrefix: "monolog-1800",
		StartLine:  1,
		EndLine:    240,
	}
	flush := &graph.Node{
		ID:         file + "::FingersCrossedHandler.flushBuffer",
		Name:       "flushBuffer",
		QualName:   "FingersCrossedHandler.flushBuffer",
		Kind:       graph.KindMethod,
		FilePath:   file,
		RepoPrefix: "monolog-1800",
		StartLine:  180,
		EndLine:    195,
	}
	g := graph.New()
	g.AddBatch([]*graph.Node{owner, flush}, nil)
	// The request engine can be bound to a different reader than Server.graph.
	// Source-range recovery must follow the same reader as the ranked request.
	s := &Server{graph: graph.New(), engine: query.NewEngine(g)}
	reader := s.engineFor(context.Background()).Reader()
	ordinary := []*rerank.Candidate{{Node: &graph.Node{
		ID:   "monolog-1800/src/Utils.php::pcreLastErrorMessage",
		Name: "pcreLastErrorMessage", Kind: graph.KindMethod,
		FilePath: "monolog-1800/src/Utils.php", RepoPrefix: "monolog-1800",
	}}}
	scope := query.QueryOptions{RepoAllow: map[string]bool{"monolog-1800": true}}

	got := s.promoteExploreSourceRangeCandidates(
		context.Background(),
		"Investigate monolog/src/Monolog/Handler/FingersCrossedHandler.php Lines 185–187.",
		ordinary,
		reader,
		scope,
	)
	require.Len(t, got, 2)
	require.Equal(t, flush.ID, got[0].Node.ID)
	require.Equal(t, float64(1), got[0].Signals[exploreSourceRangeSignal])
	require.Same(t, ordinary[0], got[1])

	ambiguous := s.promoteExploreSourceRangeCandidates(
		context.Background(),
		"Investigate monolog/src/Monolog/Handler/FingersCrossedHandler.php Lines 185–187.",
		ordinary,
		reader,
		query.QueryOptions{RepoAllow: map[string]bool{
			"monolog-1800": true,
			"monolog-1900": true,
		}},
	)
	require.Len(t, ambiguous, 1)
	require.Same(t, ordinary[0], ambiguous[0])

	outOfScope := s.promoteExploreSourceRangeCandidates(
		context.Background(),
		"Investigate monolog/src/Monolog/Handler/FingersCrossedHandler.php Lines 185–187.",
		ordinary,
		reader,
		query.QueryOptions{RepoAllow: map[string]bool{"monolog-1900": true}},
	)
	require.Len(t, outOfScope, 1)
	require.Same(t, ordinary[0], outOfScope[0])

	canceledCtx, cancel := context.WithCancel(context.Background())
	cancel()
	canceled := s.promoteExploreSourceRangeCandidates(
		canceledCtx,
		"Investigate monolog/src/Monolog/Handler/FingersCrossedHandler.php Lines 185–187.",
		ordinary,
		reader,
		scope,
	)
	require.Len(t, canceled, 1)
	require.Same(t, ordinary[0], canceled[0])

	noReader := s.promoteExploreSourceRangeCandidates(
		context.Background(),
		"Investigate monolog/src/Monolog/Handler/FingersCrossedHandler.php Lines 185–187.",
		ordinary,
		nil,
		scope,
	)
	require.Len(t, noReader, 1)
	require.Same(t, ordinary[0], noReader[0])
}

func TestPromoteExploreSourceRangeCandidatesPromotesProseDirectorySourceFiles(t *testing.T) {
	const (
		vueFile  = "frontend/app/pages/account/payment/index.vue"
		utilFile = "frontend/src/util.rs"
		testOnly = "frontend/src/helper.rs"
		mwFile   = "frontend/app/middleware/auth.ts"
		bigVars  = "frontend/app/middleware/vars.ts"
	)
	sfcOwner := &graph.Node{
		ID: vueFile + "::index", Name: "index", Kind: graph.KindType,
		FilePath: vueFile, RepoPrefix: "frontend", StartLine: 1, EndLine: 140,
	}
	toHelper := &graph.Node{
		ID: vueFile + "::to", Name: "to", Kind: graph.KindFunction,
		FilePath: vueFile, RepoPrefix: "frontend", StartLine: 10, EndLine: 35,
	}
	toEdit := &graph.Node{
		ID: vueFile + "::toEdit", Name: "toEdit", Kind: graph.KindFunction,
		FilePath: vueFile, RepoPrefix: "frontend", StartLine: 40, EndLine: 55,
	}
	formatPayment := &graph.Node{
		ID: vueFile + "::formatPayment", Name: "formatPayment", Kind: graph.KindFunction,
		FilePath: vueFile, RepoPrefix: "frontend", StartLine: 60, EndLine: 72,
	}
	accountStoreVar := &graph.Node{
		ID: vueFile + "::accountStore", Name: "accountStore", Kind: graph.KindVariable,
		FilePath: vueFile, RepoPrefix: "frontend", StartLine: 93, EndLine: 93,
	}
	utilProd := &graph.Node{
		ID: utilFile + "::replace_all", Name: "replace_all", Kind: graph.KindFunction,
		FilePath: utilFile, RepoPrefix: "frontend", StartLine: 10, EndLine: 30,
	}
	utilWarmTest := &graph.Node{
		ID: utilFile + "::test_replace", Name: "test_replace", Kind: graph.KindFunction,
		FilePath: utilFile, RepoPrefix: "frontend", StartLine: 35, EndLine: 50,
		Meta: map[string]any{"is_test": true},
	}
	onlyInlineTest := &graph.Node{
		ID: testOnly + "::test_only", Name: "test_only", Kind: graph.KindFunction,
		FilePath: testOnly, RepoPrefix: "frontend", StartLine: 5, EndLine: 20,
		Meta: map[string]any{"is_test": true},
	}
	mwFileNode := &graph.Node{ID: mwFile, Name: mwFile, Kind: graph.KindFile, FilePath: mwFile, RepoPrefix: "frontend", StartLine: 1, EndLine: 12}
	mwConst := &graph.Node{
		ID: mwFile + "::authMiddleware", Name: "authMiddleware", Kind: graph.KindVariable,
		FilePath: mwFile, RepoPrefix: "frontend", StartLine: 3, EndLine: 12,
	}
	bigFileNode := &graph.Node{ID: bigVars, Name: bigVars, Kind: graph.KindFile, FilePath: bigVars, RepoPrefix: "frontend", StartLine: 1, EndLine: 20}
	varA := &graph.Node{ID: bigVars + "::varA", Name: "varA", Kind: graph.KindVariable, FilePath: bigVars, RepoPrefix: "frontend", StartLine: 2, EndLine: 8}
	varB := &graph.Node{ID: bigVars + "::varB", Name: "varB", Kind: graph.KindVariable, FilePath: bigVars, RepoPrefix: "frontend", StartLine: 10, EndLine: 18}
	other := &rerank.Candidate{Node: &graph.Node{
		ID: "frontend/app/other.ts::unrelated", Name: "unrelated", Kind: graph.KindFunction,
		FilePath: "frontend/app/other.ts", RepoPrefix: "frontend", StartLine: 1, EndLine: 10,
	}}

	g := graph.New()
	g.AddBatch([]*graph.Node{
		sfcOwner, toHelper, toEdit, formatPayment, accountStoreVar, utilProd, utilWarmTest, onlyInlineTest,
		mwFileNode, mwConst, bigFileNode, varA, varB, other.Node,
	}, nil)

	// Attach a standalone prefixed indexer so unscoped requests (empty RepoAllow)
	// also resolve unambiguously via resolveExploreSourceLiteralRepoPrefix.
	root := t.TempDir()
	require.NoError(t, os.MkdirAll(filepath.Join(root, "app"), 0o755))
	reg := parser.NewRegistry()
	reg.Register(languages.NewTypeScriptExtractor())
	idx := indexer.New(g, reg, config.IndexConfig{Workers: 1}, zap.NewNop())
	idx.SetRepoPrefix("frontend")
	_, err := idx.IndexCtx(context.Background(), root)
	require.NoError(t, err)
	s := &Server{graph: g, engine: query.NewEngine(g), indexer: idx}

	// Cold SFC owner beats warm ranked inner helpers, and carries cited-file
	// signals without exploreSourceRangeSignal.
	ordinaryWithHelpers := []*rerank.Candidate{{Node: formatPayment, Score: 1.5}, {Node: toEdit, Score: 1.1}, other}
	got := s.promoteExploreSourceRangeCandidates(
		context.Background(),
		"Investigate payment display bug in app/pages/account/payment/index.vue",
		ordinaryWithHelpers, g, query.QueryOptions{},
	)
	require.Equal(t, sfcOwner.ID, got[0].Node.ID)
	require.Equal(t, float64(1), got[0].Signals[exploreSyntacticAnchorSignal])
	require.Equal(t, float64(1), got[0].Signals[exploreConceptComplementSignal])
	require.Equal(t, float64(1), got[0].Signals[exploreCitedFileSignal])
	require.Zero(t, got[0].Signals[exploreSourceRangeSignal])

	// Explicitly named inner callable (bare name or index.vue::toEdit) beats SFC owner,
	// without prefix-matching sibling "to" or suffix-matching "other_index.vue::toEdit".
	for _, task := range []string{
		"Investigate toEdit in app/pages/account/payment/index.vue",
		"Investigate app/pages/account/payment/index.vue and index.vue::toEdit",
	} {
		named := s.promoteExploreSourceRangeCandidates(context.Background(), task, []*rerank.Candidate{other}, g, query.QueryOptions{})
		require.Equal(t, toEdit.ID, named[0].Node.ID, task)
	}
	require.False(t, exploreTaskHasBasenameSymbolAnchor("index.vue::toEdit", "index.vue", "to"))
	require.False(t, exploreTaskHasBasenameSymbolAnchor("other_index.vue::toEdit", "index.vue", "toEdit"))
	require.False(t, exploreTaskHasBasenameSymbolAnchor("index.vue::toEdit", "index.vue", ""))

	// A dotted call receiver (accountStore.fetchPaymentList()) must not promote
	// a 1-line local KindVariable ahead of the enclosing SFC component root,
	// whereas a standalone variable mention still selects it.
	receiverGot := s.promoteExploreSourceRangeCandidates(
		context.Background(),
		"In app/pages/account/payment/index.vue, accountStore.fetchPaymentList() loses SSR context",
		[]*rerank.Candidate{{Node: accountStoreVar, Score: 2.0}, other}, g, query.QueryOptions{},
	)
	require.Equal(t, sfcOwner.ID, receiverGot[0].Node.ID)
	standaloneVarGot := s.promoteExploreSourceRangeCandidates(
		context.Background(),
		"In app/pages/account/payment/index.vue, inspect accountStore initialization",
		[]*rerank.Candidate{{Node: accountStoreVar, Score: 2.0}, other}, g, query.QueryOptions{},
	)
	require.Equal(t, accountStoreVar.ID, standaloneVarGot[0].Node.ID)

	// Warm and cold inline Rust #[test] functions inside production files stay excluded when !intent.test.
	gotUtil := s.promoteExploreSourceRangeCandidates(
		context.Background(), "Check replacement logic in src/util.rs",
		[]*rerank.Candidate{{Node: utilWarmTest, Score: 2.0}, other}, g, query.QueryOptions{},
	)
	require.Equal(t, utilProd.ID, gotUtil[0].Node.ID)
	gotTestOnly := s.promoteExploreSourceRangeCandidates(
		context.Background(), "Check helper logic in src/helper.rs",
		[]*rerank.Candidate{{Node: onlyInlineTest, Score: 2.0}, other}, g, query.QueryOptions{},
	)
	require.Len(t, gotTestOnly, 2)
	require.Equal(t, onlyInlineTest.ID, gotTestOnly[0].Node.ID, "no promotion should occur when file has only unrequested inline tests")
	require.Zero(t, gotTestOnly[0].Signals[exploreCitedFileSignal])

	// Cold KindVariable-only .ts module resolves under shared budget, and rejects truncated pages.
	gotMW := s.promoteExploreSourceRangeCandidates(
		context.Background(), "Inspect route guard in app/middleware/auth.ts",
		[]*rerank.Candidate{other}, g, query.QueryOptions{},
	)
	require.Equal(t, mwConst.ID, gotMW[0].Node.ID)
	tightCtx := context.WithValue(context.Background(), localizationFileRequestBudgetContextKey{}, &localizationFileRequestBudget{remaining: 2})
	truncated := s.promoteExploreSourceRangeCandidates(
		tightCtx, "Inspect variables in app/middleware/vars.ts",
		[]*rerank.Candidate{other}, g, query.QueryOptions{},
	)
	require.Len(t, truncated, 1, "truncated KindVariable page must be rejected")

	// URLs and fenced code-block paths are ignored; exact file:line citations win priority under exploreSourceRangeMaxAnchors.
	ignored := s.promoteExploreSourceRangeCandidates(
		context.Background(),
		"See https://example.com/app/pages/account/payment/index.vue and:\n```\napp/pages/account/payment/index.vue\n```\n",
		[]*rerank.Candidate{other}, g, query.QueryOptions{},
	)
	require.Len(t, ignored, 1)

	capped := s.promoteExploreSourceRangeCandidates(
		context.Background(),
		"app/pages/account/payment/index.vue:42 app/pages/account/payment/index.vue:62 src/util.rs:15 app/middleware/auth.ts app/middleware/vars.ts",
		[]*rerank.Candidate{other}, g, query.QueryOptions{},
	)
	require.Equal(t, toEdit.ID, capped[0].Node.ID)
	require.Equal(t, float64(1), capped[0].Signals[exploreSourceRangeSignal])
	require.Equal(t, formatPayment.ID, capped[1].Node.ID)
	require.Equal(t, utilProd.ID, capped[2].Node.ID)
	require.Equal(t, mwConst.ID, capped[3].Node.ID)
	require.Equal(t, float64(1), capped[3].Signals[exploreCitedFileSignal])
	require.Equal(t, other.Node.ID, capped[4].Node.ID)

	// Negative multi-repo ambiguity & bare-graph non-shortening isolation.
	multiG := graph.New()
	repoA := &graph.Node{ID: "repo-a/src/index.ts::boot", Name: "boot", Kind: graph.KindFunction, FilePath: "repo-a/src/index.ts", RepoPrefix: "repo-a", StartLine: 1, EndLine: 10}
	repoB := &graph.Node{ID: "repo-b/src/index.ts::boot", Name: "boot", Kind: graph.KindFunction, FilePath: "repo-b/src/index.ts", RepoPrefix: "repo-b", StartLine: 1, EndLine: 10}
	bareRoot := &graph.Node{ID: "index.ts::rootBoot", Name: "rootBoot", Kind: graph.KindFunction, FilePath: "index.ts", StartLine: 1, EndLine: 10}
	multiG.AddBatch([]*graph.Node{repoA, repoB, bareRoot}, nil)
	multiSrv := &Server{graph: multiG, engine: query.NewEngine(multiG)}

	ambiguousScope := query.QueryOptions{RepoAllow: map[string]bool{"repo-a": true, "repo-b": true}}
	ambiguousGot := multiSrv.promoteExploreSourceRangeCandidates(
		context.Background(), "Inspect src/index.ts startup", []*rerank.Candidate{{Node: repoA}}, multiG, ambiguousScope,
	)
	require.Len(t, ambiguousGot, 1)
	require.Zero(t, ambiguousGot[0].Signals[exploreCitedFileSignal])
	onlyOneRepoTargets := []exploreTarget{{node: repoA, source: "export function boot() {}"}}
	require.False(t, exploreAnswerReady("src/index.ts", onlyOneRepoTargets))
	require.Empty(t, exploreLocalizationExplicitTarget("Inspect src/index.ts startup", onlyOneRepoTargets))

	bareGot := multiSrv.promoteExploreSourceRangeCandidates(
		context.Background(), "Inspect src/index.ts startup", []*rerank.Candidate{{Node: other.Node}}, multiG, query.QueryOptions{},
	)
	require.Len(t, bareGot, 1)
	require.Equal(t, other.Node.ID, bareGot[0].Node.ID, "missing src/index.ts must not suffix-fallback to root index.ts")
}
