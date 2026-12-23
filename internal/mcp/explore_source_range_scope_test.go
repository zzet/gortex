//go:build !gortex_mcp_sharded || gortex_mcp_shard1

package mcp

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
	"go.uber.org/zap"

	"github.com/zzet/gortex/internal/config"
	"github.com/zzet/gortex/internal/graph"
	"github.com/zzet/gortex/internal/graphview"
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

type citedFileTestFixture struct {
	srv                                    *Server
	graph                                  *graph.Graph
	sfcOwner, toHelper, toEdit             *graph.Node
	formatPayment, accountStoreVar         *graph.Node
	utilProd, utilWarmTest, onlyInlineTest *graph.Node
	mwConst, varA, varB                    *graph.Node
	legacyClient, billingExport            *graph.Node
	headerProd, headerTest                 *graph.Node
	other                                  *rerank.Candidate
}

func newCitedFileTestFixture(t *testing.T) citedFileTestFixture {
	t.Helper()
	const (
		vueFile      = "frontend/app/pages/account/payment/index.vue"
		utilFile     = "frontend/src/util.rs"
		testOnly     = "frontend/src/helper.rs"
		mwFile       = "frontend/app/middleware/auth.ts"
		bigVars      = "frontend/app/middleware/vars.ts"
		legacyFile   = "frontend/src/legacy/http_client.ts"
		billingFile  = "frontend/src/legacy/billing_export.ts"
		headerFile   = "frontend/pkg/header.go"
		headerTestFl = "frontend/pkg/header_test.go"
	)
	f := citedFileTestFixture{
		sfcOwner: &graph.Node{
			ID: vueFile + "::index", Name: "index", Kind: graph.KindType,
			FilePath: vueFile, RepoPrefix: "frontend", StartLine: 1, EndLine: 140,
		},
		toHelper: &graph.Node{
			ID: vueFile + "::to", Name: "to", Kind: graph.KindFunction,
			FilePath: vueFile, RepoPrefix: "frontend", StartLine: 10, EndLine: 35,
		},
		toEdit: &graph.Node{
			ID: vueFile + "::toEdit", Name: "toEdit", Kind: graph.KindFunction,
			FilePath: vueFile, RepoPrefix: "frontend", StartLine: 40, EndLine: 55,
		},
		formatPayment: &graph.Node{
			ID: vueFile + "::formatPayment", Name: "formatPayment", Kind: graph.KindFunction,
			FilePath: vueFile, RepoPrefix: "frontend", StartLine: 60, EndLine: 72,
		},
		accountStoreVar: &graph.Node{
			ID: vueFile + "::accountStore", Name: "accountStore", Kind: graph.KindVariable,
			FilePath: vueFile, RepoPrefix: "frontend", StartLine: 93, EndLine: 93,
		},
		utilProd: &graph.Node{
			ID: utilFile + "::replace_all", Name: "replace_all", Kind: graph.KindFunction,
			FilePath: utilFile, RepoPrefix: "frontend", StartLine: 10, EndLine: 30,
		},
		utilWarmTest: &graph.Node{
			ID: utilFile + "::test_replace", Name: "test_replace", Kind: graph.KindFunction,
			FilePath: utilFile, RepoPrefix: "frontend", StartLine: 35, EndLine: 50,
			Meta: map[string]any{"is_test": true},
		},
		onlyInlineTest: &graph.Node{
			ID: testOnly + "::test_only", Name: "test_only", Kind: graph.KindFunction,
			FilePath: testOnly, RepoPrefix: "frontend", StartLine: 5, EndLine: 20,
			Meta: map[string]any{"is_test": true},
		},
		mwConst: &graph.Node{
			ID: mwFile + "::authMiddleware", Name: "authMiddleware", Kind: graph.KindVariable,
			FilePath: mwFile, RepoPrefix: "frontend", StartLine: 3, EndLine: 12,
		},
		varA: &graph.Node{ID: bigVars + "::varA", Name: "varA", Kind: graph.KindVariable, FilePath: bigVars, RepoPrefix: "frontend", StartLine: 2, EndLine: 8},
		varB: &graph.Node{ID: bigVars + "::varB", Name: "varB", Kind: graph.KindVariable, FilePath: bigVars, RepoPrefix: "frontend", StartLine: 10, EndLine: 18},
		legacyClient: &graph.Node{
			ID: legacyFile + "::sendHTTPRequest", Name: "sendHTTPRequest", Kind: graph.KindFunction,
			FilePath: legacyFile, RepoPrefix: "frontend", StartLine: 1, EndLine: 25,
		},
		billingExport: &graph.Node{
			ID: billingFile + "::exportInvoice", Name: "exportInvoice", Kind: graph.KindFunction,
			FilePath: billingFile, RepoPrefix: "frontend", StartLine: 1, EndLine: 25,
		},
		headerProd: &graph.Node{
			ID: headerFile + "::ParseHeader", Name: "ParseHeader", Kind: graph.KindFunction,
			FilePath: headerFile, RepoPrefix: "frontend", StartLine: 1, EndLine: 30,
		},
		headerTest: &graph.Node{
			ID: headerTestFl + "::TestParseHeader", Name: "TestParseHeader", Kind: graph.KindFunction,
			FilePath: headerTestFl, RepoPrefix: "frontend", StartLine: 1, EndLine: 20,
			Meta: map[string]any{"is_test": true},
		},
		other: &rerank.Candidate{Node: &graph.Node{
			ID: "frontend/app/other.ts::unrelated", Name: "unrelated", Kind: graph.KindFunction,
			FilePath: "frontend/app/other.ts", RepoPrefix: "frontend", StartLine: 1, EndLine: 10,
		}},
	}
	mwFileNode := &graph.Node{ID: mwFile, Name: mwFile, Kind: graph.KindFile, FilePath: mwFile, RepoPrefix: "frontend", StartLine: 1, EndLine: 12}
	bigFileNode := &graph.Node{ID: bigVars, Name: bigVars, Kind: graph.KindFile, FilePath: bigVars, RepoPrefix: "frontend", StartLine: 1, EndLine: 20}

	g := graph.New()
	g.AddBatch([]*graph.Node{
		f.sfcOwner, f.toHelper, f.toEdit, f.formatPayment, f.accountStoreVar,
		f.utilProd, f.utilWarmTest, f.onlyInlineTest, mwFileNode, f.mwConst,
		bigFileNode, f.varA, f.varB, f.legacyClient, f.billingExport,
		f.headerProd, f.headerTest, f.other.Node,
	}, nil)

	root := t.TempDir()
	require.NoError(t, os.MkdirAll(filepath.Join(root, "app"), 0o755))
	reg := parser.NewRegistry()
	reg.Register(languages.NewTypeScriptExtractor())
	idx := indexer.New(g, reg, config.IndexConfig{Workers: 1}, zap.NewNop())
	idx.SetRepoPrefix("frontend")
	_, err := idx.IndexCtx(context.Background(), root)
	require.NoError(t, err)

	f.graph = g
	f.srv = &Server{graph: g, engine: query.NewEngine(g), indexer: idx}
	return f
}

func TestPromoteExploreCitedFileSelectsSFCOwnerAndExplicitMembers(t *testing.T) {
	f := newCitedFileTestFixture(t)

	// Cold SFC owner beats warm ranked inner helpers and carries cited-file
	// signals without exploreSourceRangeSignal.
	ordinaryWithHelpers := []*rerank.Candidate{{Node: f.formatPayment, Score: 1.5}, {Node: f.toEdit, Score: 1.1}, f.other}
	got := f.srv.promoteExploreSourceRangeCandidates(
		context.Background(),
		"Investigate payment display bug in app/pages/account/payment/index.vue",
		ordinaryWithHelpers, f.graph, query.QueryOptions{},
	)
	require.Equal(t, f.sfcOwner.ID, got[0].Node.ID)
	require.Equal(t, float64(1), got[0].Signals[exploreSyntacticAnchorSignal])
	require.Equal(t, float64(1), got[0].Signals[exploreConceptComplementSignal])
	require.Equal(t, float64(1), got[0].Signals[exploreCitedFileSignal])
	require.Zero(t, got[0].Signals[exploreSourceRangeSignal])

	// Explicitly named inner callable (bare name, basename::sym, or path::sym)
	// beats SFC owner without prefix-matching sibling "to" or "other_index.vue::toEdit".
	cases := []struct {
		name string
		task string
		want string
	}{
		{name: "bare_member", task: "Investigate toEdit in app/pages/account/payment/index.vue", want: f.toEdit.ID},
		{name: "basename_qualified", task: "Investigate app/pages/account/payment/index.vue and index.vue::toEdit", want: f.toEdit.ID},
		{name: "path_qualified", task: "Investigate app/pages/account/payment/index.vue::toEdit failure", want: f.toEdit.ID},
		{name: "lowercase_receiver_call", task: "In app/pages/account/payment/index.vue, form.toEdit() fails validation", want: f.toEdit.ID},
		{name: "different_basename_ignored", task: "Investigate payment bug in app/pages/account/payment/index.vue (compare other_index.vue::toEdit)", want: f.sfcOwner.ID},
		{name: "dotted_receiver_keeps_sfc_owner", task: "In app/pages/account/payment/index.vue, accountStore.fetchPaymentList() loses SSR context", want: f.sfcOwner.ID},
		{name: "call_arg_after_cited_file", task: "In app/pages/account/payment/index.vue, useLazyAsyncData('fetch-payments') loses Nuxt SSR context across await activateFromQuery()", want: f.sfcOwner.ID},
		{name: "minimal_file_and_call_arg", task: "app/pages/account/payment/index.vue useLazyAsyncData('fetch-payments')", want: f.sfcOwner.ID},
		{name: "call_arg_before_cited_file", task: "useLazyAsyncData('fetch-payments') loses Nuxt SSR context in app/pages/account/payment/index.vue", want: f.sfcOwner.ID},
		{name: "standalone_var_selected", task: "In app/pages/account/payment/index.vue, inspect accountStore initialization", want: f.accountStoreVar.ID},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			ord := []*rerank.Candidate{{Node: f.accountStoreVar, Score: 2.0}, f.other}
			promoted := f.srv.promoteExploreSourceRangeCandidates(context.Background(), tc.task, ord, f.graph, query.QueryOptions{})
			require.Equal(t, tc.want, promoted[0].Node.ID)
		})
	}
}

func TestPromoteExploreCitedFileHonorsInlineTestsAndBudgetCap(t *testing.T) {
	f := newCitedFileTestFixture(t)

	// Warm and cold inline Rust #[test] functions inside production files stay excluded when !intent.test.
	gotUtil := f.srv.promoteExploreSourceRangeCandidates(
		context.Background(), "Check replacement logic in src/util.rs",
		[]*rerank.Candidate{{Node: f.utilWarmTest, Score: 2.0}, f.other}, f.graph, query.QueryOptions{},
	)
	require.Equal(t, f.utilProd.ID, gotUtil[0].Node.ID)

	gotTestOnly := f.srv.promoteExploreSourceRangeCandidates(
		context.Background(), "Check helper logic in src/helper.rs",
		[]*rerank.Candidate{{Node: f.onlyInlineTest, Score: 2.0}, f.other}, f.graph, query.QueryOptions{},
	)
	require.Len(t, gotTestOnly, 2)
	require.Equal(t, f.onlyInlineTest.ID, gotTestOnly[0].Node.ID, "no promotion should occur when file has only unrequested inline tests")
	require.Zero(t, gotTestOnly[0].Signals[exploreCitedFileSignal])

	// Cold KindVariable-only .ts module resolves under shared budget, and rejects truncated pages.
	gotMW := f.srv.promoteExploreSourceRangeCandidates(
		context.Background(), "Inspect route guard in app/middleware/auth.ts",
		[]*rerank.Candidate{f.other}, f.graph, query.QueryOptions{},
	)
	require.Equal(t, f.mwConst.ID, gotMW[0].Node.ID)

	tightCtx := context.WithValue(context.Background(), localizationFileRequestBudgetContextKey{}, &localizationFileRequestBudget{remaining: 2})
	truncated := f.srv.promoteExploreSourceRangeCandidates(
		tightCtx, "Inspect variables in app/middleware/vars.ts",
		[]*rerank.Candidate{f.other}, f.graph, query.QueryOptions{},
	)
	require.Len(t, truncated, 1, "truncated KindVariable page must be rejected")

	// Four oversized cited files cannot exhaust the shared request-wide 4,096-row budget.
	for fileIdx := 0; fileIdx < 4; fileIdx++ {
		fp := fmt.Sprintf("frontend/app/big/file%d.ts", fileIdx)
		nodes := make([]*graph.Node, 0, exploreCitedFileNodeLimit+40)
		for symIdx := 0; symIdx < exploreCitedFileNodeLimit+40; symIdx++ {
			nodes = append(nodes, &graph.Node{
				ID: fmt.Sprintf("%s::fn%d", fp, symIdx), Name: fmt.Sprintf("fn%d", symIdx),
				Kind: graph.KindFunction, FilePath: fp, RepoPrefix: "frontend", StartLine: symIdx + 1, EndLine: symIdx + 2,
			})
		}
		f.graph.AddBatch(nodes, nil)
	}
	sharedBudget := &localizationFileRequestBudget{remaining: localizationFileRequestLimit}
	budgetCtx := context.WithValue(context.Background(), localizationFileRequestBudgetContextKey{}, sharedBudget)
	_ = f.srv.promoteExploreSourceRangeCandidates(
		budgetCtx,
		"Compare app/big/file0.ts, app/big/file1.ts, app/big/file2.ts, and app/big/file3.ts",
		[]*rerank.Candidate{f.other}, f.graph, query.QueryOptions{},
	)
	require.GreaterOrEqual(t, sharedBudget.remaining, localizationFileRequestLimit-exploreCitedFileLaneBudget,
		"cited-file lookups must reserve a bounded slice and preserve request budget for downstream lanes")
}

func TestPromoteExploreCitedFileIgnoresIncidentalAndReproducerMentions(t *testing.T) {
	f := newCitedFileTestFixture(t)

	negatives := []struct {
		name     string
		task     string
		ordinary []*rerank.Candidate
		wantHead string
	}{
		{
			name:     "passing_ported_from",
			task:     "Fix retry backoff timeout in scheduler; we ported this from src/legacy/http_client.ts",
			ordinary: []*rerank.Candidate{f.other},
			wantHead: f.other.Node.ID,
		},
		{
			name:     "passing_copied_from",
			task:     "Fix HTTP timeout handling; we copied the retry logic from `src/legacy/http_client.ts`",
			ordinary: []*rerank.Candidate{f.other},
			wantHead: f.other.Node.ID,
		},
		{
			name:     "passing_unlike_contrast",
			task:     "Fix HTTP client timeout; unlike src/legacy/http_client.ts, keep retries bounded",
			ordinary: []*rerank.Candidate{f.other},
			wantHead: f.other.Node.ID,
		},
		{
			name:     "reproducer_in_test_file",
			task:     "Fix header parsing crash; the reproducer is TestParseHeader in pkg/header_test.go",
			ordinary: []*rerank.Candidate{{Node: f.headerProd, Score: 1.5}},
			wantHead: f.headerProd.ID,
		},
		{
			name:     "test_path_not_head_promoted_over_prod",
			task:     "Fix header parsing crash when TestParseHeader in pkg/header_test.go runs",
			ordinary: []*rerank.Candidate{{Node: f.headerProd, Score: 1.5}},
			wantHead: f.headerProd.ID,
		},
		{
			name:     "off_topic_incidental_note",
			task:     "Fix retry backoff timeout in scheduler (note: src/legacy/billing_export.ts uses old formatting)",
			ordinary: []*rerank.Candidate{f.other},
			wantHead: f.other.Node.ID,
		},
		{
			name:     "passing_took_from_semicolon",
			task:     "Fix HTTP client retry timeout in scheduler; we took this from src/legacy/http_client.ts",
			ordinary: []*rerank.Candidate{f.other},
			wantHead: f.other.Node.ID,
		},
		{
			name:     "passing_took_from_parens",
			task:     "Fix HTTP client retry timeout in scheduler (we took this from src/legacy/http_client.ts)",
			ordinary: []*rerank.Candidate{f.other},
			wantHead: f.other.Node.ID,
		},
		{
			name:     "passing_took_from_comma",
			task:     "Fix HTTP client retry timeout in scheduler, we took this from src/legacy/http_client.ts",
			ordinary: []*rerank.Candidate{f.other},
			wantHead: f.other.Node.ID,
		},
		{
			name:     "passing_took_from_inline",
			task:     "The HTTP request helper we took from src/legacy/http_client.ts is fine.",
			ordinary: []*rerank.Candidate{f.other},
			wantHead: f.other.Node.ID,
		},
		{
			name:     "non_phrase_path_cap_semicolon",
			task:     "Fix HTTP client retry timeout in scheduler; background reference is src/legacy/http_client.ts",
			ordinary: []*rerank.Candidate{f.other},
			wantHead: f.other.Node.ID,
		},
		{
			name:     "non_phrase_path_cap_parens",
			task:     "Fix HTTP client retry timeout in scheduler (background reference: src/legacy/http_client.ts)",
			ordinary: []*rerank.Candidate{f.other},
			wantHead: f.other.Node.ID,
		},
		{
			name:     "non_selected_symbols_do_not_satisfy_relevance",
			task:     "Fix scheduler retry timeout; background reference is src/legacy/billing_export.ts",
			ordinary: []*rerank.Candidate{f.other},
			wantHead: f.other.Node.ID,
		},
		{
			name:     "url_and_fenced_block_ignored",
			task:     "See https://example.com/app/pages/account/payment/index.vue and:\n```\napp/pages/account/payment/index.vue\n```\n",
			ordinary: []*rerank.Candidate{f.other},
			wantHead: f.other.Node.ID,
		},
	}
	// Populate non-selected symbols inside src/legacy/billing_export.ts whose names
	// match task terms ("retry" + "timeout"), while exportInvoice (lines 1-25) stays
	// the selected span owner, proving non-selected file symbols cannot pass relevance.
	extraBilling := make([]*graph.Node, 0, 100)
	extraBilling = append(extraBilling,
		&graph.Node{
			ID: "frontend/src/legacy/billing_export.ts::handleTimeout", Name: "handleTimeout",
			Kind: graph.KindFunction, FilePath: "frontend/src/legacy/billing_export.ts", RepoPrefix: "frontend", StartLine: 40, EndLine: 44,
		},
		&graph.Node{
			ID: "frontend/src/legacy/billing_export.ts::retryBackoff", Name: "retryBackoff",
			Kind: graph.KindFunction, FilePath: "frontend/src/legacy/billing_export.ts", RepoPrefix: "frontend", StartLine: 46, EndLine: 50,
		},
	)
	for i := 0; i < 98; i++ {
		extraBilling = append(extraBilling, &graph.Node{
			ID: fmt.Sprintf("frontend/src/legacy/billing_export.ts::helper%d", i), Name: fmt.Sprintf("helper%d", i),
			Kind: graph.KindFunction, FilePath: "frontend/src/legacy/billing_export.ts", RepoPrefix: "frontend", StartLine: 52 + i*2, EndLine: 53 + i*2,
		})
	}
	f.graph.AddBatch(extraBilling, nil)

	for _, tc := range negatives {
		t.Run(tc.name, func(t *testing.T) {
			got := f.srv.promoteExploreSourceRangeCandidates(context.Background(), tc.task, tc.ordinary, f.graph, query.QueryOptions{})
			require.Equal(t, tc.wantHead, got[0].Node.ID)
			require.Zero(t, got[0].Signals[exploreCitedFileSignal])
			reserved, _ := reserveExploreConceptImplementation(tc.task, rerank.QueryClassConcept, got, 1)
			require.Equal(t, tc.wantHead, reserved[0].Node.ID, "max_symbols=1 must not retain an unpromoted passing mention")
		})
	}

	// Exact file:line citations retain priority under exploreSourceRangeMaxAnchors.
	scoped := query.QueryOptions{RepoAllow: map[string]bool{"frontend": true}}
	capped := f.srv.promoteExploreSourceRangeCandidates(
		context.Background(),
		"app/pages/account/payment/index.vue:42 app/pages/account/payment/index.vue:62 src/util.rs:15 app/middleware/auth.ts app/middleware/vars.ts",
		[]*rerank.Candidate{f.other}, f.graph, scoped,
	)
	require.Equal(t, f.toEdit.ID, capped[0].Node.ID)
	require.Equal(t, float64(1), capped[0].Signals[exploreSourceRangeSignal])
	require.Equal(t, f.formatPayment.ID, capped[1].Node.ID)
	require.Equal(t, f.utilProd.ID, capped[2].Node.ID)
	require.Equal(t, f.mwConst.ID, capped[3].Node.ID)
	require.Equal(t, float64(1), capped[3].Signals[exploreCitedFileSignal])
	require.Equal(t, f.other.Node.ID, capped[4].Node.ID)
}

func TestPromoteExploreCitedFileMultiRepoIsolation(t *testing.T) {
	multiG := graph.New()
	repoA := &graph.Node{ID: "repo-a/src/payments.ts::capture", Name: "capture", Kind: graph.KindFunction, FilePath: "repo-a/src/payments.ts", RepoPrefix: "repo-a", StartLine: 1, EndLine: 10}
	repoB := &graph.Node{ID: "repo-b/src/payments.ts::capture", Name: "capture", Kind: graph.KindFunction, FilePath: "repo-b/src/payments.ts", RepoPrefix: "repo-b", StartLine: 1, EndLine: 10}
	bareRoot := &graph.Node{ID: "index.ts::rootBoot", Name: "rootBoot", Kind: graph.KindFunction, FilePath: "index.ts", StartLine: 1, EndLine: 10}
	unrelated := &graph.Node{ID: "repo-a/src/other.ts::unrelated", Name: "unrelated", Kind: graph.KindFunction, FilePath: "repo-a/src/other.ts", RepoPrefix: "repo-a", StartLine: 1, EndLine: 10}
	multiG.AddBatch([]*graph.Node{repoA, repoB, bareRoot, unrelated}, nil)
	multiSrv := &Server{graph: multiG, engine: query.NewEngine(multiG)}

	// Unscoped multi-repo path and path::symbol must never strip repo prefixes or collide across repos.
	ambiguousScope := query.QueryOptions{RepoAllow: map[string]bool{"repo-a": true, "repo-b": true}}
	for _, task := range []string{"Inspect src/payments.ts", "Trace failure in src/payments.ts::capture"} {
		got := multiSrv.promoteExploreSourceRangeCandidates(
			context.Background(), task, []*rerank.Candidate{{Node: repoA}, {Node: repoB}}, multiG, ambiguousScope,
		)
		require.Len(t, got, 2, task)
		require.Zero(t, got[0].Signals[exploreCitedFileSignal], task)
		require.False(t, exploreLocalizationExplicitAnchor(task, repoA), task)
		require.False(t, exploreLocalizationExplicitAnchor(task, repoB), task)
		require.False(t, exploreQueryHasPathSymbolAnchor(task, repoA, false), task)
		require.False(t, exploreQueryHasPathSymbolAnchor(task, repoB, false), task)
	}
	onlyOneRepoTargets := []exploreTarget{{node: repoA, source: "export function capture() {}"}}
	require.False(t, exploreAnswerReady("src/payments.ts", onlyOneRepoTargets))
	require.Empty(t, exploreLocalizationExplicitTarget("Inspect src/payments.ts startup", onlyOneRepoTargets))

	// A routed worktree view pins its repository unambiguously in a multi-repo
	// workspace unless scope.RepoAllow explicitly excludes that repository.
	routedCtx := withRequestView(context.Background(), &requestView{
		viewRoot:     t.TempDir(),
		materialized: &graphview.RepoView{ID: graphview.RepoViewID{RepoPrefix: "repo-a"}},
	})
	routedGot := multiSrv.promoteExploreSourceRangeCandidates(
		routedCtx, "Inspect payment capture in src/payments.ts",
		[]*rerank.Candidate{{Node: unrelated}}, multiG, ambiguousScope,
	)
	require.Equal(t, repoA.ID, routedGot[0].Node.ID)
	require.Equal(t, float64(1), routedGot[0].Signals[exploreCitedFileSignal])

	disjointScope := query.QueryOptions{RepoAllow: map[string]bool{"repo-b": true}}
	disjointGot := multiSrv.promoteExploreSourceRangeCandidates(
		routedCtx, "Inspect payment capture in src/payments.ts",
		[]*rerank.Candidate{{Node: unrelated}}, multiG, disjointScope,
	)
	require.Equal(t, repoB.ID, disjointGot[0].Node.ID)

	// Missing src/index.ts in a bare graph must not suffix-fallback to root index.ts.
	bareGot := multiSrv.promoteExploreSourceRangeCandidates(
		context.Background(), "Inspect src/index.ts startup", []*rerank.Candidate{{Node: unrelated}}, multiG, query.QueryOptions{},
	)
	require.Len(t, bareGot, 1)
	require.Equal(t, unrelated.ID, bareGot[0].Node.ID)
}

func TestStripExplorePathLineSuffixLinearAndBrackets(t *testing.T) {
	cases := []struct {
		in   string
		want string
	}{
		{in: "`src/payments.ts`:42.", want: "src/payments.ts"},
		{in: "[src/payments.ts]:42", want: "src/payments.ts"},
		{in: "[app/pages/[id]/index.vue:106-120]", want: "app/pages/[id]/index.vue"},
		{in: "[[...slug]].vue:12", want: "[[...slug]].vue"},
		{in: "app/pages/account/payment/index.vue::toEdit", want: "app/pages/account/payment/index.vue"},
		{in: strings.Repeat("[", 5000) + "src/a.ts" + strings.Repeat("]", 5000), want: "src/a.ts"},
	}
	for _, tc := range cases {
		require.Equal(t, tc.want, stripExplorePathLineSuffix(tc.in))
	}
}
