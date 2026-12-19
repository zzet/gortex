//go:build !gortex_mcp_sharded || gortex_mcp_shard2

package mcp

import (
	"context"
	"encoding/json"
	"fmt"
	"math/bits"
	"path/filepath"
	"strings"
	"testing"

	mcpgo "github.com/mark3labs/mcp-go/mcp"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap"

	"github.com/zzet/gortex/internal/graph"
	"github.com/zzet/gortex/internal/graph/store_sqlite"
	"github.com/zzet/gortex/internal/query"
	"github.com/zzet/gortex/internal/search/rerank"
)

func TestExploreQuotedRecallTermsPreservesShortSignalAndDropsPatterns(t *testing.T) {
	task := "unsupported culture \"ku\" while locale \"日本\" is active; regex \"e.x|ex\" fails; inspect `tenant-code` initialization"
	got := exploreQuotedRecallTerms(task)
	want := []string{"ku", "日本", "tenant-code"}
	if len(got) != len(want) {
		t.Fatalf("quoted recall terms = %q, want %q", got, want)
	}
	for i := range want {
		if got[i] != want[i] {
			t.Fatalf("quoted recall term %d = %q, want %q", i, got[i], want[i])
		}
	}
}

func TestExploreQuotedRecallTermsGatesTwoLetterAnchorsByIntent(t *testing.T) {
	require.Equal(t, []string{"ku"}, exploreQuotedRecallTerms(`find where culture "ku" is registered`))
	require.Equal(t, []string{"go"}, exploreQuotedRecallTerms(`find the language code "go" fallback`))
	require.Empty(t, exploreQuotedRecallTerms(`fix wording around "ku" in this comment`))
	require.Empty(t, exploreQuotedRecallTerms(`find a mention of "it"`))
	require.Equal(t, []string{"tenant-code"}, exploreQuotedRecallTerms(`find "tenant-code"`),
		"longer explicit literals must remain independent of the short-anchor gate")
}

func TestRerankExploreConceptCoveragePromotesConjunctiveImplementation(t *testing.T) {
	generic := &rerank.Candidate{
		Node:     &graph.Node{ID: "generic", Name: "validate", Kind: graph.KindVariable, FilePath: "config.go"},
		TextRank: 0, VectorRank: -1, Score: 4,
	}
	implementation := &rerank.Candidate{
		Node: &graph.Node{
			ID: "implementation", Name: "dispatchRequest", QualName: "Parser.dispatchRequest",
			Kind: graph.KindMethod, FilePath: "parser/dispatch.go",
			Meta: map[string]any{"doc": "Parse and route each request through the configured dispatch pipeline."},
		},
		TextRank: 9, VectorRank: -1, Score: 2,
	}
	got := rerankExploreConceptCoverage("validate request parsing and routing in the dispatch pipeline", []*rerank.Candidate{generic, implementation})
	if got[0] != implementation {
		t.Fatalf("multi-term implementation must outrank one rare identifier: got %s", got[0].Node.ID)
	}
}

func TestRerankExploreConceptCoverageCrossesGenericVectorPathCollision(t *testing.T) {
	pathSetter := &rerank.Candidate{
		Node: &graph.Node{
			ID: "builder-path", Name: "path", QualName: "StandardBuilder.path",
			Kind: graph.KindMethod, FilePath: "src/builder.rs",
			Meta: map[string]any{"signature": "fn path(&mut self, path: &Path)"},
		},
		TextRank: 0, VectorRank: 0, Score: 9,
	}
	matchedIgnore := &rerank.Candidate{
		Node: &graph.Node{
			ID: "matched-ignore", Name: "matched_ignore", QualName: "Ignore.matched_ignore",
			Kind: graph.KindMethod, FilePath: "src/dir.rs",
			Meta: map[string]any{"signature": "fn matched_ignore(&self, path: &Path)"},
		},
		TextRank: 9, VectorRank: 7, Score: 1,
	}
	got := rerankExploreConceptCoverage(shapeExploreQuery(exploreLongIgnoreTask), []*rerank.Candidate{pathSetter, matchedIgnore})
	require.Same(t, matchedIgnore, got[0], "two-concept callable must cross a generic one-token vector collision")
}

func TestExploreConceptTermPresentUsesBoundedInflections(t *testing.T) {
	require.True(t, exploreConceptTermPresent("ignore.matched_ignore", "matching"),
		"query prose and declaration tense should align")
	require.True(t, exploreConceptTermPresent("matcher matching rules", "matched"),
		"the inverse tense should align as well")
	require.False(t, exploreConceptTermPresent("tree.Builder", "building"),
		"a raw grammatical stem must not match a longer unrelated identifier")
}

func TestDiversifyRepeatedExploreNamesPreservesLegitimateShortCallables(t *testing.T) {
	readA := &rerank.Candidate{Node: &graph.Node{ID: "reader-a", Name: "read", Kind: graph.KindMethod}}
	readB := &rerank.Candidate{Node: &graph.Node{ID: "reader-b", Name: "read", Kind: graph.KindMethod}}
	emitA := &rerank.Candidate{Node: &graph.Node{ID: "emitter-a", Name: "emit", Kind: graph.KindMethod}}
	emitB := &rerank.Candidate{Node: &graph.Node{ID: "emitter-b", Name: "emit", Kind: graph.KindMethod}}
	other := &rerank.Candidate{Node: &graph.Node{ID: "other", Name: "dispatch", Kind: graph.KindMethod}}
	input := []*rerank.Candidate{readA, readB, emitA, emitB, other}

	got := diversifyRepeatedExploreNames(append([]*rerank.Candidate(nil), input...), rerank.QueryClassConcept)
	require.Equal(t, input, got, "identifier length alone must not demote valid overload or receiver families")
}

func TestStrongSourceLiteralPromotionPreservesDivergentDefaultProof(t *testing.T) {
	owner := exploreTarget{
		node:                  &graph.Node{ID: "child.cs::.ctor", Name: ".ctor", Kind: graph.KindMethod, FilePath: "child.cs"},
		source:                "Child() { mode = Disabled; }",
		divergentDefaultOwner: true,
	}
	typeEvidence := exploreTarget{
		node:                 &graph.Node{ID: "child.cs::Child", Name: "Child", Kind: graph.KindType, FilePath: "child.cs"},
		divergentDefaultType: true,
	}
	literal := exploreTarget{
		node:                &graph.Node{ID: "registry.cs::Register", Name: "Register", Kind: graph.KindMethod, FilePath: "registry.cs"},
		source:              "void Register() { Add(\"value\"); }",
		exactContent:        true,
		sourceLiteral:       true,
		sourceLiteralCallee: true,
	}
	input := []exploreTarget{owner, typeEvidence, literal}

	got := promoteExploreStrongSourceLiteralTarget(input)
	require.Equal(t, input, got, "a literal consumer must not displace a proven divergent-default cause")
}

func TestRerankExploreConceptCoverageDropsTermsPresentInMoreThanOneThird(t *testing.T) {
	decoy := &rerank.Candidate{
		Node: &graph.Node{
			ID: "path-dispatch", Name: "path_dispatch", Kind: graph.KindMethod,
			Meta: map[string]any{"doc": "Dispatch ownership for a path."},
		},
		TextRank: 0, VectorRank: 0, Score: 9,
	}
	implementation := &rerank.Candidate{
		Node: &graph.Node{
			ID: "matched-rule", Name: "matched_rule", Kind: graph.KindMethod,
			Meta: map[string]any{
				"signature": "fn matched_rule(path: &Path)",
				"doc":       "Match ancestor ownership rules.",
			},
		},
		TextRank: 7, VectorRank: 7, Score: 1,
	}
	fillerA := &rerank.Candidate{Node: &graph.Node{ID: "cache", Name: "cache", Kind: graph.KindType}, TextRank: 8, VectorRank: 8}
	fillerB := &rerank.Candidate{Node: &graph.Node{ID: "clock", Name: "clock", Kind: graph.KindType}, TextRank: 9, VectorRank: 9}

	got := rerankExploreConceptCoverage(
		"where does the path matching ancestor rule ownership behavior live",
		[]*rerank.Candidate{decoy, implementation, fillerA, fillerB},
	)
	require.Same(t, implementation, got[0], "a term present in two of four candidates must not manufacture a second decoy concept")
}

func TestRerankExploreConceptCoverageRespectsSemanticBarriers(t *testing.T) {
	weak := &rerank.Candidate{
		Node:     &graph.Node{ID: "weak", Name: "request", Kind: graph.KindVariable},
		TextRank: 0, VectorRank: 0,
	}
	medium := &rerank.Candidate{
		Node:     &graph.Node{ID: "medium", Name: "DispatchRouting", Kind: graph.KindType},
		TextRank: 1, VectorRank: 1,
	}
	strong := &rerank.Candidate{
		Node: &graph.Node{
			ID: "strong", Name: "routeRequest", Kind: graph.KindMethod,
			Meta: map[string]any{"doc": "Dispatch and route each request."},
		},
		TextRank: 2, VectorRank: 2,
	}
	fillerA := &rerank.Candidate{Node: &graph.Node{ID: "clock", Name: "clock", Kind: graph.KindType}, TextRank: 3, VectorRank: 3}
	fillerB := &rerank.Candidate{Node: &graph.Node{ID: "cache", Name: "cache", Kind: graph.KindType}, TextRank: 4, VectorRank: 4}
	fillerC := &rerank.Candidate{Node: &graph.Node{ID: "queue", Name: "queue", Kind: graph.KindType}, TextRank: 5, VectorRank: 5}
	query := "where does the request dispatch routing behavior happen in code"

	barrier := rerankExploreConceptCoverage(query, []*rerank.Candidate{weak, medium, strong, fillerA, fillerB, fillerC})
	require.Equal(t, []*rerank.Candidate{weak, medium, strong}, barrier[:3],
		"a conjunctive callable must not cross a multi-concept semantic peer")

	adjacent := rerankExploreConceptCoverage(query, []*rerank.Candidate{medium, weak, strong, fillerA, fillerB, fillerC})
	require.Equal(t, []*rerank.Candidate{medium, strong, weak}, adjacent[:3],
		"a conjunctive callable may cross an adjacent one-concept collision")
}

func TestRerankExploreConceptCoveragePromotesBoundedBodyLiteral(t *testing.T) {
	metadataHit := &rerank.Candidate{
		Node:     &graph.Node{ID: "api", Name: "convert", Kind: graph.KindMethod, FilePath: "api.go"},
		TextRank: 0, VectorRank: -1, Score: 4,
	}
	initializer := &rerank.Candidate{
		Node:     &graph.Node{ID: "initializer", Name: "registerFormats", Kind: graph.KindFunction, FilePath: "registry.go"},
		TextRank: 7, VectorRank: -1, Score: 1,
		Signals: map[string]float64{
			exploreContentRecallRankSignal: 1,
			exploreContentRecallTermSignal: 1,
		},
	}
	got := rerankExploreConceptCoverage("Why does conversion fail for an unsupported quoted locale during static registration?", []*rerank.Candidate{metadataHit, initializer})
	if got[0] != initializer {
		t.Fatalf("exact body-literal evidence must beat nearby API metadata: got %s", got[0].Node.ID)
	}
}

func TestExploreConceptDoesNotInferExactReadFromOverlap(t *testing.T) {
	api := &graph.Node{ID: "api", Name: "Convert", QualName: "Formatter.Convert", Kind: graph.KindMethod, FilePath: "formatter.go"}
	registry := &graph.Node{ID: "registry", Name: "registerLocale", Kind: graph.KindFunction, FilePath: "registry.go"}
	targets := []exploreTarget{{node: api}, {node: registry}}

	concept := "Failure while calling Convert with a specific locale; find the static locale registration"
	if got := exploreLocalizationExplicitTarget(concept, targets); got != "" {
		t.Fatalf("concept-only overlap prescribed exact read %q", got)
	}
	anchored := "Formatter.Convert() fails for a specific locale"
	if got := exploreLocalizationExplicitTarget(anchored, targets); got != api.ID {
		t.Fatalf("explicit call anchor exact target = %q, want %q", got, api.ID)
	}
}

func TestMergeExploreCandidatesRetainsContentEvidence(t *testing.T) {
	node := &graph.Node{ID: "same", Name: "register", Kind: graph.KindFunction, FilePath: "registry.go"}
	primary := &rerank.Candidate{Node: node, TextRank: 2, VectorRank: -1}
	content := &rerank.Candidate{
		Node: node, TextRank: 0, VectorRank: -1,
		Signals: map[string]float64{exploreContentRecallRankSignal: 1, exploreContentRecallTermSignal: 2},
	}
	merged := mergeExploreCandidates([]*rerank.Candidate{primary}, []*rerank.Candidate{content}, 0)
	if len(merged) != 1 || merged[0].Signals[exploreContentRecallRankSignal] != 1 || merged[0].Signals[exploreContentRecallTermSignal] != 2 {
		t.Fatalf("content annotations lost during dedup: %+v", merged)
	}
}

func TestExploreTextHasExactLiteralUsesUnicodeBoundaries(t *testing.T) {
	tests := []struct {
		name    string
		text    string
		literal string
		want    bool
	}{
		{name: "short exact", text: `case "ku": register()`, literal: "ku", want: true},
		{name: "prefix is not exact", text: `enable kubernetes registration`, literal: "ku", want: false},
		{name: "unicode exact", text: `supported["日本"] = formatter`, literal: "日本", want: true},
		{name: "unicode prefix is not exact", text: `supported["日本語"] = formatter`, literal: "日本", want: false},
		{name: "punctuated identifier", text: `tenant-code initialization`, literal: "tenant-code", want: true},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			require.Equal(t, test.want, exploreTextHasExactLiteral(test.text, test.literal))
		})
	}
}

func TestRerankExploreConceptCoveragePreservesVectorForPrefixOnlyContentHit(t *testing.T) {
	semantic := &rerank.Candidate{
		Node:     &graph.Node{ID: "semantic", Name: "localePipeline", Kind: graph.KindFunction, FilePath: "pipeline.go"},
		TextRank: 8, VectorRank: 0, Score: 5,
	}
	prefixOnly := &rerank.Candidate{
		Node:     &graph.Node{ID: "prefix", Name: "registerFormats", Kind: graph.KindFunction, FilePath: "registry.go"},
		TextRank: 0, VectorRank: -1, Score: 1,
		Signals: map[string]float64{
			exploreContentRecallRankSignal: 1,
			exploreContentRecallTermSignal: 1,
		},
	}
	got := rerankExploreConceptCoverage("find locale registration pipeline", []*rerank.Candidate{semantic, prefixOnly})
	require.Same(t, semantic, got[0])
}

func TestRerankExploreConceptCoveragePromotesVerifiedLiteralAcrossVector(t *testing.T) {
	semantic := &rerank.Candidate{
		Node:     &graph.Node{ID: "semantic", Name: "localePipeline", Kind: graph.KindFunction, FilePath: "pipeline.go"},
		TextRank: 0, VectorRank: 0, Score: 5,
	}
	exact := &rerank.Candidate{
		Node:     &graph.Node{ID: "exact", Name: "registerFormats", Kind: graph.KindFunction, FilePath: "registry.go"},
		TextRank: 7, VectorRank: -1, Score: 1,
		Signals: map[string]float64{
			exploreContentRecallRankSignal:  1,
			exploreContentRecallTermSignal:  1,
			exploreContentRecallExactSignal: 1,
		},
	}
	got := rerankExploreConceptCoverage("find locale registration pipeline", []*rerank.Candidate{semantic, exact})
	require.Same(t, exact, got[0])
}

func newExploreQualityServer(t *testing.T) *Server {
	t.Helper()
	store, err := store_sqlite.Open(filepath.Join(t.TempDir(), "graph.sqlite"))
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, store.Close()) })

	store.AddBatch([]*graph.Node{
		{
			ID: "demo/api.go::Formatter.Convert", Name: "Convert", QualName: "Formatter.Convert",
			Kind: graph.KindMethod, FilePath: "demo/api.go", RepoPrefix: "demo", Language: "go",
			Meta: map[string]any{"doc": "Convert values through the locale pipeline."},
		},
		{
			ID: "demo/registry.go::registerFormats", Name: "registerFormats", QualName: "registry.registerFormats",
			Kind: graph.KindFunction, FilePath: "demo/registry.go", RepoPrefix: "demo", Language: "go",
			Meta: map[string]any{"doc": "Install supported formats during static registration."},
		},
		{
			ID: "demo/validate.go::validateRequest", Name: "validateRequest", QualName: "request.validateRequest",
			Kind: graph.KindFunction, FilePath: "demo/validate.go", RepoPrefix: "demo", Language: "go",
		},
		{
			ID: "demo/route.go::routeMessage", Name: "routeMessage", QualName: "message.routeMessage",
			Kind: graph.KindFunction, FilePath: "demo/route.go", RepoPrefix: "demo", Language: "go",
		},
	}, nil)
	require.NoError(t, store.AppendContent("demo", []graph.ContentFTSItem{{
		NodeID: "demo/registry.go::registerFormats", FilePath: "demo/registry.go", Ordinal: 0,
		Body: `func registerFormats() { supported["ku"] = formatter }`,
	}}))
	require.NoError(t, store.BuildContentIndex())
	return NewServer(query.NewEngine(store), store, nil, nil, zap.NewNop(), nil)
}

func callExploreQuality(t *testing.T, server *Server, task string, localize bool) (*mcpgo.CallToolResult, string) {
	t.Helper()
	req := mcpgo.CallToolRequest{}
	req.Params.Arguments = map[string]any{
		"task": task, "localize": localize, "max_symbols": 5, "repo": "demo",
	}
	result, err := server.handleExplore(context.Background(), req)
	require.NoError(t, err)
	require.NotNil(t, result)
	text := ""
	if len(result.Content) > 0 {
		if content, ok := result.Content[0].(mcpgo.TextContent); ok {
			text = content.Text
		}
	}
	return result, text
}

func TestHandleExploreRecallsExactQuotedLiteralFromSQLiteContentFTS(t *testing.T) {
	server := newExploreQualityServer(t)
	result, text := callExploreQuality(t, server, `why does conversion fail for unsupported locale "ku" during static registration`, false)
	require.False(t, result.IsError, text)
	require.Contains(t, text, "demo/registry.go::registerFormats")
	registry := strings.Index(text, "demo/registry.go::registerFormats")
	api := strings.Index(text, "demo/api.go::Formatter.Convert")
	require.True(t, api < 0 || registry < api, "exact body-literal candidate must lead ordinary metadata: %s", text)
}

func TestHandleExploreLocalizeTerminatesEmptyResultAdvisory(t *testing.T) {
	server := newExploreQualityServer(t)
	result, text := callExploreQuality(t, server, "find request validation and message routing behavior", true)
	require.False(t, result.IsError, text)
	require.Contains(t, text, `"state":"answer_ready"`)
	require.Contains(t, text, `"required_action":"respond"`)
	require.Contains(t, text, `"terminal":true`)
	require.Contains(t, text, `"evidence":[]`)
	require.NotNil(t, server.localization.block("search", "symbols", map[string]any{"query": "better anchor"}))
}

func TestHandleExploreLocalizeReturnsBoundedEvidenceWhenConfidenceIsLow(t *testing.T) {
	server := newExploreQualityServer(t)
	store, ok := server.graph.(*store_sqlite.Store)
	require.True(t, ok)
	require.NoError(t, store.AppendContent("demo", []graph.ContentFTSItem{{
		NodeID: "demo/route.go::routeMessage", FilePath: "demo/route.go", Ordinal: 0,
		Body: `func routeMessage() { supported["ku"] = route }`,
	}}))
	require.NoError(t, store.BuildContentIndex())

	result, text := callExploreQuality(t, server, `find culture "ku" behavior`, true)

	require.False(t, result.IsError, text)
	var envelope localizationExploreEnvelope
	require.NoError(t, json.Unmarshal([]byte(text), &envelope))
	require.Equal(t, localizationStateNeedsRecovery, envelope.Completion.State)
	require.Empty(t, envelope.Completion.ExactSymbol)
	require.Equal(t, "recover_once", envelope.Completion.RequiredAction)
	require.Equal(t, 1, envelope.Completion.AllowedToolCalls)
	require.Equal(t, localizationRecoveryOperations, envelope.Completion.AllowedOperations)
	require.Empty(t, envelope.Completion.AllowedSymbols)
	require.False(t, envelope.Terminal)
	require.NotEmpty(t, envelope.Evidence)
	require.NotEmpty(t, envelope.Symbols)

	terminal := server.localizationFor(context.Background())
	terminal.mu.Lock()
	state := terminal.state
	preferred := terminal.refinementSymbol
	authorized := append([]string(nil), terminal.refinementSymbols...)
	terminal.mu.Unlock()
	require.Equal(t, localizationStateNeedsRecovery, state)
	require.Empty(t, preferred)
	require.Empty(t, authorized)
	blocked, reserved := terminal.authorize("search", "symbols", map[string]any{"query": "culture route"})
	require.Nil(t, blocked)
	require.True(t, reserved)
	require.Equal(t, localizationStateAnswerReady, terminal.finishReservedRead(true).State)
	candidateRead := map[string]any{"target": map[string]any{"symbol": envelope.Symbols[0]}}
	blocked, reserved = terminal.authorize("read", "source", candidateRead)
	require.NotNil(t, blocked)
	require.False(t, reserved)
}

func TestHandleExploreLocalizeAcceptsVerifiedLiteralAndExplicitSymbol(t *testing.T) {
	t.Run("verified literal", func(t *testing.T) {
		server := newExploreQualityServer(t)
		result, text := callExploreQuality(t, server, `unsupported locale "ku" during static registration`, true)
		require.False(t, result.IsError, text)
		require.Contains(t, text, "demo/registry.go::registerFormats")
	})
	t.Run("explicit symbol", func(t *testing.T) {
		server := newExploreQualityServer(t)
		result, text := callExploreQuality(t, server, "demo/api.go::Formatter.Convert", true)
		require.False(t, result.IsError, text)
		require.Contains(t, text, "demo/api.go::Formatter.Convert")
	})
}

func TestExploreDraftIsTestNodeClassifiesFixturesAndPreservesFixturesPackage(t *testing.T) {
	fixtureNodes := []*graph.Node{
		{ID: "phoenix::delete", Name: "delete", Kind: graph.KindFunction, FilePath: "bench/fixtures/di/phoenix/lib/my_app_web/controllers/user_controller.ex"},
		{ID: "testdata::sample", Name: "sample", Kind: graph.KindFunction, FilePath: "pkg/testdata/sample.go"},
		{ID: "jsfix::user", Name: "buildUser", Kind: graph.KindFunction, FilePath: "web/__fixtures__/user.ts"},
		{ID: "benchfix::a", Name: "helper", Kind: graph.KindFunction, FilePath: "benchmarks/fixtures/a.go"},
		{ID: "tfix1::a", Name: "helper", Kind: graph.KindFunction, FilePath: "pkg/test_fixtures/a.go"},
		{ID: "tfix2::a", Name: "helper", Kind: graph.KindFunction, FilePath: "pkg/test-fixtures/a.go"},
	}
	for _, n := range fixtureNodes {
		require.True(t, exploreIsFixtureNode(n), "expected fixture: %s", n.FilePath)
		require.True(t, exploreDraftIsTestNode(n), "expected test lane node: %s", n.FilePath)
		require.True(t, exploreLocalizationTestLaneNode("atomic file graph replacement in sqlite", n))
	}
	require.False(t, exploreLocalizationTestLaneNode("update the phoenix fixture controller", fixtureNodes[0]))
	require.False(t, exploreLocalizationTestLaneNode("inspect testdata sample helper", fixtureNodes[1]))

	e2eNode := &graph.Node{ID: "e2e/harness.go::runLogin", Name: "runLogin", Kind: graph.KindFunction, FilePath: "e2e/harness.go"}
	require.False(t, exploreIsFixtureNode(e2eNode))
	require.True(t, exploreDraftIsTestNode(e2eNode))
	require.True(t, exploreLocalizationTestLaneNode("login timeout after refresh", e2eNode))
	require.False(t, exploreLocalizationTestLaneNode("fix e2e login harness", e2eNode))

	prodFixturesPkg := &graph.Node{ID: "internal/fixtures/scanner.go::TestContractSource", Name: "TestContractSource", Kind: graph.KindFunction, FilePath: "internal/fixtures/scanner.go"}
	require.False(t, exploreIsFixtureNode(prodFixturesPkg))
	require.False(t, exploreDraftIsTestNode(prodFixturesPkg))
	require.False(t, exploreLocalizationTestLaneNode("classify contract sources", prodFixturesPkg))
}

func TestRerankExploreConceptCoverageAndReservationUnifiedMatching(t *testing.T) {
	t.Run("sqlite compound matching and search_qual_name isolation", func(t *testing.T) {
		evictFiles := &rerank.Candidate{
			Node: &graph.Node{
				ID: "internal/graph/store_sqlite/evict.go::Store.EvictFiles", Name: "EvictFiles",
				QualName: "Store.EvictFiles", Kind: graph.KindMethod, FilePath: "internal/graph/store_sqlite/evict.go",
			},
			TextRank: 0, VectorRank: -1, Score: 5.0,
		}
		recordEvicted := &rerank.Candidate{
			Node: &graph.Node{
				ID: "internal/graph/store_sqlite/file_batch_evict.go::recordSQLiteEvictedNode", Name: "recordSQLiteEvictedNode",
				Kind: graph.KindFunction, FilePath: "internal/graph/store_sqlite/file_batch_evict.go",
			},
			TextRank: 4, VectorRank: -1, Score: 4.5,
		}
		got := rerankExploreConceptCoverageWithContext("sqlite evict node", "sqlite evict node", []*rerank.Candidate{evictFiles, recordEvicted}, nil, exploreQueryIntent{})
		require.Same(t, recordEvicted, got[0])
		reserved, protectedID := reserveExploreConceptImplementation("sqlite evict node", rerank.QueryClassConcept, []*rerank.Candidate{evictFiles, recordEvicted}, 2)
		require.Equal(t, recordEvicted.Node.ID, protectedID)
		require.Same(t, recordEvicted, reserved[1])

		// Path-synthesized search_qual_name must not boost a 1-concept stamp hook over real callables.
		query := "Atomic file-graph replacement in SQLite on structural point reindex, preserving incoming restubs, receipt admission and rollback"
		writeAt := &rerank.Candidate{
			Node: &graph.Node{
				ID: "internal/graph/store_sqlite/contract_receipt_stamps.go::contractReceiptWriteAt", Name: "contractReceiptWriteAt",
				Kind: graph.KindFunction, FilePath: "internal/graph/store_sqlite/contract_receipt_stamps.go",
				Meta: map[string]any{"search_qual_name": "internal.graph.store_sqlite.contractReceiptWriteAt"},
			},
			TextRank: 0, VectorRank: -1, Score: 6.0,
		}
		commitBatch := &rerank.Candidate{
			Node: &graph.Node{
				ID: "internal/indexer/incremental_batch.go::commitStructuralIncrementalBatch", Name: "commitStructuralIncrementalBatch",
				Kind: graph.KindFunction, FilePath: "internal/indexer/incremental_batch.go",
				Meta: map[string]any{"doc": "Commit atomic file-graph replacement on structural reindex."},
			},
			TextRank: 1, VectorRank: -1, Score: 5.8,
		}
		prepareReceipt := &rerank.Candidate{
			Node: &graph.Node{
				ID: "internal/graph/store_sqlite/reindex_receipt.go::Store.prepareSQLiteReindexReceiptTx", Name: "prepareSQLiteReindexReceiptTx",
				QualName: "Store.prepareSQLiteReindexReceiptTx", Kind: graph.KindMethod, FilePath: "internal/graph/store_sqlite/reindex_receipt.go",
			},
			TextRank: 2, VectorRank: -1, Score: 5.5,
		}
		rctx := &rerank.Context{}
		rctx.SeedEdgeCaches(nil, map[string][]*graph.Edge{
			writeAt.Node.ID:     {{From: writeAt.Node.ID, To: prepareReceipt.Node.ID, Kind: graph.EdgeCalls}},
			commitBatch.Node.ID: {{From: commitBatch.Node.ID, To: prepareReceipt.Node.ID, Kind: graph.EdgeCalls}},
		}, true)
		ranked := rerankExploreConceptCoverageWithContext(query, query, []*rerank.Candidate{writeAt, commitBatch, prepareReceipt}, rctx, exploreQueryIntent{})
		require.NotSame(t, writeAt, ranked[0], "1-concept path-only stamp helper must stay below tier-2 implementations")
		require.NotSame(t, writeAt, ranked[1], "commitStructuralIncrementalBatch and prepareSQLiteReindexReceiptTx must both lead contractReceiptWriteAt")

		_, resID := reserveExploreConceptImplementation(query, rerank.QueryClassConcept, []*rerank.Candidate{writeAt, prepareReceipt}, 2)
		require.Equal(t, prepareReceipt.Node.ID, resID)
		conj := reserveExploreComponentConjunction(query, rerank.QueryClassConcept, []*rerank.Candidate{prepareReceipt, writeAt}, 2)
		require.Zero(t, conj[1].Signals[exploreConceptComplementSignal])
	})

	t.Run("noise suppression beyond N/3, draft demotion, and standalone Count", func(t *testing.T) {
		query := "Atomic file-graph replacement in SQLite on structural point reindex, preserving incoming restubs, receipt admission and rollback"
		writeStage := &rerank.Candidate{
			Node: &graph.Node{
				ID: "internal/graph/store_sqlite/contract_receipt_stamps.go::contractReceiptWriteStage", Name: "contractReceiptWriteStage",
				Kind: graph.KindVariable, FilePath: "internal/graph/store_sqlite/contract_receipt_stamps.go",
				Meta: map[string]any{"signature": "var contractReceiptWriteStage atomic.Pointer[func()]"},
			},
			TextRank: 0, VectorRank: -1, Score: 8.0,
		}
		testHook := &rerank.Candidate{
			Node: &graph.Node{
				ID: "internal/graph/store_sqlite/reindex_set.go::applySQLiteReindexSetForTest", Name: "applySQLiteReindexSetForTest",
				Kind: graph.KindFunction, FilePath: "internal/graph/store_sqlite/reindex_set.go",
			},
			TextRank: 1, VectorRank: -1, Score: 8.5,
		}
		actorPrimary := &rerank.Candidate{
			Node: &graph.Node{
				ID: "internal/mcp/contract.go::contractActor.primary", Name: "primary",
				QualName: "contractActor.primary", Kind: graph.KindField, FilePath: "internal/mcp/contract.go",
			},
			TextRank: 2, VectorRank: -1, Score: 7.5,
		}
		uiPoint := &rerank.Candidate{
			Node: &graph.Node{
				ID: "internal/server/constellation.go::point", Name: "point",
				Kind: graph.KindType, FilePath: "internal/server/constellation.go",
			},
			TextRank: 3, VectorRank: -1, Score: 7.2,
		}
		moveReindex := &rerank.Candidate{
			Node: &graph.Node{
				ID: "internal/mcp/move_file_observation.go::moveObservation.reindex", Name: "reindex",
				QualName: "moveObservation.reindex", Kind: graph.KindMethod, FilePath: "internal/mcp/move_file_observation.go",
			},
			TextRank: 4, VectorRank: -1, Score: 7.0,
		}
		prepareReceipt := &rerank.Candidate{
			Node: &graph.Node{
				ID: "internal/graph/store_sqlite/reindex_receipt.go::Store.prepareSQLiteReindexReceiptTx", Name: "prepareSQLiteReindexReceiptTx",
				QualName: "Store.prepareSQLiteReindexReceiptTx", Kind: graph.KindMethod, FilePath: "internal/graph/store_sqlite/reindex_receipt.go",
			},
			TextRank: 5, VectorRank: -1, Score: 5.0,
		}
		applySet := &rerank.Candidate{
			Node: &graph.Node{
				ID: "internal/graph/store_sqlite/reindex_set.go::Store.applySQLiteReindexSetTx", Name: "applySQLiteReindexSetTx",
				QualName: "Store.applySQLiteReindexSetTx", Kind: graph.KindMethod, FilePath: "internal/graph/store_sqlite/reindex_set.go",
			},
			TextRank: 6, VectorRank: -1, Score: 4.9,
		}
		rctx := &rerank.Context{}
		rctx.SeedEdgeCaches(nil, map[string][]*graph.Edge{
			prepareReceipt.Node.ID: {{From: prepareReceipt.Node.ID, To: applySet.Node.ID, Kind: graph.EdgeCalls}},
		}, true)
		ranked := rerankExploreConceptCoverageWithContext(query, query, []*rerank.Candidate{
			writeStage, testHook, actorPrimary, uiPoint, moveReindex, prepareReceipt, applySet,
		}, rctx, exploreQueryIntent{})
		require.Equal(t, prepareReceipt.Node.ID, ranked[0].Node.ID)
		require.Equal(t, applySet.Node.ID, ranked[1].Node.ID)
		require.Equal(t, testHook.Node.ID, ranked[len(ranked)-1].Node.ID)

		// "point" must not substring-match "atomic.Pointer".
		pointGroups := exploreConceptQueryGroups("point")
		require.Zero(t, exploreConceptGroupsMask("var contractReceiptWriteStage atomic.Pointer[func()]", pointGroups))

		// Reservation must not resurrect *ForTest or generic-only homonyms.
		res, protID := reserveExploreConceptImplementation(query, rerank.QueryClassConcept, []*rerank.Candidate{testHook, actorPrimary, moveReindex, prepareReceipt}, 3)
		require.Equal(t, prepareReceipt.Node.ID, protID)
		require.NotEqual(t, testHook.Node.ID, res[1].Node.ID)

		// Draft and full-body priority must not be hijacked by primary/point/reindex homonyms.
		targets := []exploreTarget{
			{node: prepareReceipt.Node, source: "func (s *Store) prepareSQLiteReindexReceiptTx() {}"},
			{node: applySet.Node, source: "func (s *Store) applySQLiteReindexSetTx() {}"},
			{node: actorPrimary.Node, source: "primary bool"},
			{node: uiPoint.Node, source: "type point struct { x, y float64 }"},
			{node: moveReindex.Node, source: "func (m *moveObservation) reindex() {}"},
		}
		draft := exploreAnswerDraft(query, targets)
		require.Equal(t, prepareReceipt.Node.ID, draft[0].node.ID)
		for _, entry := range draft {
			if entry.node.ID == actorPrimary.Node.ID || entry.node.ID == uiPoint.Node.ID || entry.node.ID == moveReindex.Node.ID {
				require.False(t, entry.exact, "homonym %s must not claim draft exactness", entry.node.ID)
			}
		}
		preferred := explorePreferredFullBodyIDs(query, targets, draft, 2)
		require.Equal(t, prepareReceipt.Node.ID, preferred[0])

		// Standalone symbol lookup preserves exactness for generic-named symbols like "Count".
		countNode := &graph.Node{ID: "pkg/duration_histogram.go::DurationHistogram.Count", Name: "Count", QualName: "DurationHistogram.Count", Kind: graph.KindMethod, FilePath: "pkg/duration_histogram.go"}
		require.True(t, exploreDraftExactAnchor("Count", countNode))
	})

	t.Run("canonical equivalence and compound consumption", func(t *testing.T) {
		require.Len(t, exploreConceptQueryGroups("install installing installed installs"), 1)
		cacheGroups := exploreConceptQueryGroups("Why is cached repository selection stale after cache invalidation?")
		require.Equal(t, 2, bits.OnesCount64(exploreConceptGroupsMask("cachedRepositoryField", cacheGroups)))
		poolGroups := exploreConceptQueryGroups("DBPool connection pool leak")
		require.Equal(t, 1, bits.OnesCount64(exploreConceptGroupsMask("DBPool", poolGroups)))
		require.Equal(t, 1, bits.OnesCount64(exploreConceptGroupsMask("WorkerPool", poolGroups)))
		idSetGroups := exploreConceptQueryGroups("IDSet membership set mismatch")
		require.Equal(t, 1, bits.OnesCount64(exploreConceptGroupsMask("sameIDSet", idSetGroups)))
	})

	t.Run("explicit-file and verified-literal head protection across coverage and 1-slot reservation", func(t *testing.T) {
		installOther := &rerank.Candidate{
			Node:     &graph.Node{ID: "cmd/other.go::runInstallAll", Name: "runInstallAll", Kind: graph.KindFunction, FilePath: "cmd/other.go"},
			TextRank: 0, VectorRank: -1, Score: 8,
		}
		installFile := &rerank.Candidate{
			Node:     &graph.Node{ID: "cmd/gortex/install.go::runInstall", Name: "runInstall", Kind: graph.KindFunction, FilePath: "cmd/gortex/install.go"},
			TextRank: 5, VectorRank: -1, Score: 2,
		}
		got := rerankExploreConceptCoverage("What is installed by install.go?", []*rerank.Candidate{installOther, installFile})
		require.Same(t, installFile, got[0], "canonical collapse to <2 groups must not bypass explicit-file priority")

		reindexEdges := &rerank.Candidate{
			Node:     &graph.Node{ID: "internal/graph/store_sqlite/store.go::Store.ReindexEdges", Name: "ReindexEdges", QualName: "Store.ReindexEdges", Kind: graph.KindMethod, FilePath: "internal/graph/store_sqlite/store.go"},
			TextRank: 1, VectorRank: -1, Score: 4,
		}
		applySet := &rerank.Candidate{
			Node:     &graph.Node{ID: "internal/graph/store_sqlite/reindex_set.go::Store.applySQLiteReindexSetTx", Name: "applySQLiteReindexSetTx", QualName: "Store.applySQLiteReindexSetTx", Kind: graph.KindMethod, FilePath: "internal/graph/store_sqlite/reindex_set.go"},
			TextRank: 0, VectorRank: -1, Score: 7,
		}
		storeQuery := "Why is reindexing failing in store.go?"
		gotStore := rerankExploreConceptCoverage(storeQuery, []*rerank.Candidate{applySet, reindexEdges})
		require.Same(t, reindexEdges, gotStore[0])
		oneSlot, protID := reserveExploreConceptImplementation(storeQuery, rerank.QueryClassConcept, gotStore, 1)
		require.Same(t, reindexEdges, oneSlot[0])
		require.Empty(t, protID)

		literalHead := &rerank.Candidate{
			Node:     &graph.Node{ID: "pkg/reg.go::register", Name: "register", Kind: graph.KindFunction, FilePath: "pkg/reg.go"},
			TextRank: 4, VectorRank: -1, Score: 1,
			Signals: map[string]float64{exploreContentRecallExactSignal: 1},
		}
		litGot := rerankExploreConceptCoverage(`where is "ku" installed when installing`, []*rerank.Candidate{installOther, literalHead})
		require.Same(t, literalHead, litGot[0])
		litSlot, litProt := reserveExploreConceptImplementation(`where is "ku" installed when installing`, rerank.QueryClassConcept, litGot, 1)
		require.Same(t, literalHead, litSlot[0])
		require.Empty(t, litProt)
	})
}

func TestRerankExploreConceptCoveragePrefersConnectedClusterOverIsolatedSingleton(t *testing.T) {
	query := "sqlite reindex receipt rollback transaction"
	singleton := &rerank.Candidate{
		Node: &graph.Node{
			ID: "pkg/misc.go::inspectSQLiteReindexReceipt", Name: "inspectSQLiteReindexReceipt", Kind: graph.KindFunction, FilePath: "pkg/misc.go",
			Meta: map[string]any{"doc": "Inspect sqlite reindex receipt rollback transaction diagnostics."},
		},
		TextRank: 0, VectorRank: -1, Score: 5.1,
	}
	c1 := &rerank.Candidate{
		Node: &graph.Node{
			ID: "internal/graph/store_sqlite/reindex_receipt.go::Store.prepareSQLiteReindexReceiptTx", Name: "prepareSQLiteReindexReceiptTx",
			QualName: "Store.prepareSQLiteReindexReceiptTx", Kind: graph.KindMethod, FilePath: "internal/graph/store_sqlite/reindex_receipt.go",
			Meta: map[string]any{"doc": "Prepare sqlite reindex receipt rollback transaction."},
		},
		TextRank: 1, VectorRank: -1, Score: 5.0,
	}
	c2 := &rerank.Candidate{
		Node: &graph.Node{
			ID: "internal/graph/store_sqlite/reindex_set.go::Store.applySQLiteReindexReceiptTx", Name: "applySQLiteReindexReceiptTx",
			QualName: "Store.applySQLiteReindexReceiptTx", Kind: graph.KindMethod, FilePath: "internal/graph/store_sqlite/reindex_set.go",
			Meta: map[string]any{"doc": "Apply sqlite reindex receipt rollback transaction."},
		},
		TextRank: 2, VectorRank: -1, Score: 5.0,
	}
	c3 := &rerank.Candidate{
		Node: &graph.Node{
			ID: "internal/graph/store_sqlite/reindex_receipt.go::Store.publishSQLiteReindexReceiptLocked", Name: "publishSQLiteReindexReceiptLocked",
			QualName: "Store.publishSQLiteReindexReceiptLocked", Kind: graph.KindMethod, FilePath: "internal/graph/store_sqlite/reindex_receipt.go",
			Meta: map[string]any{"doc": "Publish sqlite reindex receipt rollback transaction."},
		},
		TextRank: 3, VectorRank: -1, Score: 5.0,
	}
	rctx := &rerank.Context{}
	rctx.SeedEdgeCaches(nil, map[string][]*graph.Edge{
		c1.Node.ID: {
			{From: c1.Node.ID, To: c2.Node.ID, Kind: graph.EdgeCalls},
			{From: c1.Node.ID, To: c3.Node.ID, Kind: graph.EdgeCalls},
		},
		c2.Node.ID: {{From: c2.Node.ID, To: c3.Node.ID, Kind: graph.EdgeCalls}},
	}, true)
	got := rerankExploreConceptCoverageWithContext(query, query, []*rerank.Candidate{singleton, c1, c2, c3}, rctx, exploreQueryIntent{})
	require.Equal(t, []string{c1.Node.ID, c2.Node.ID, c3.Node.ID}, []string{got[0].Node.ID, got[1].Node.ID, got[2].Node.ID})
	require.Same(t, singleton, got[3])
}

func TestRerankExploreConceptCoveragePreservesGenericVectorBarrierAndAllGenericFallback(t *testing.T) {
	t.Run("protected generic vector barrier", func(t *testing.T) {
		preLex := &rerank.Candidate{
			Node:     &graph.Node{ID: "pre", Name: "DeleteScopeMetadata", Kind: graph.KindFunction, FilePath: "pkg/meta.go"},
			TextRank: 0, VectorRank: -1, Score: 3,
		}
		barrier := &rerank.Candidate{
			Node:     &graph.Node{ID: "barrier", Name: "DeleteScope", QualName: "SidecarStore.DeleteScope", Kind: graph.KindMethod, FilePath: "pkg/sidecar.go"},
			TextRank: 1, VectorRank: 0, Score: 5,
		}
		postLex := &rerank.Candidate{
			Node:     &graph.Node{ID: "post", Name: "handleUntrackRepository", Kind: graph.KindFunction, FilePath: "pkg/untrack.go"},
			TextRank: 2, VectorRank: -1, Score: 8,
		}
		fillerA := &rerank.Candidate{Node: &graph.Node{ID: "f1", Name: "clock", Kind: graph.KindType}, TextRank: 3, VectorRank: 3}
		fillerB := &rerank.Candidate{Node: &graph.Node{ID: "f2", Name: "cache", Kind: graph.KindType}, TextRank: 4, VectorRank: 4}
		fillerC := &rerank.Candidate{Node: &graph.Node{ID: "f3", Name: "queue", Kind: graph.KindType}, TextRank: 5, VectorRank: 5}

		got := rerankExploreConceptCoverage(
			"delete scope on repository untrack",
			[]*rerank.Candidate{preLex, barrier, postLex, fillerA, fillerB, fillerC},
		)
		require.Equal(t, []string{preLex.Node.ID, barrier.Node.ID, postLex.Node.ID}, []string{got[0].Node.ID, got[1].Node.ID, got[2].Node.ID})
	})

	t.Run("all-ubiquitous lexical fallback", func(t *testing.T) {
		zeroCallable := &rerank.Candidate{
			Node:     &graph.Node{ID: "zero", Name: "runWorker", Kind: graph.KindFunction, FilePath: "pkg/worker.go"},
			TextRank: 0, VectorRank: -1, Score: 4.0,
		}
		oneData := &rerank.Candidate{
			Node:     &graph.Node{ID: "data", Name: "primarySlot", Kind: graph.KindField, FilePath: "pkg/actor.go"},
			TextRank: 1, VectorRank: -1, Score: 4.0,
		}
		cands := []*rerank.Candidate{zeroCallable, oneData}
		for i := 0; i < 4; i++ {
			cands = append(cands, &rerank.Candidate{
				Node: &graph.Node{
					ID: fmt.Sprintf("u-%d", i), Name: fmt.Sprintf("item%d", i),
					Kind: graph.KindField, FilePath: fmt.Sprintf("pkg/item%d.go", i),
					Meta: map[string]any{"doc": "tracks primary state"},
				},
				TextRank: i + 2, VectorRank: -1, Score: 2.0,
			})
		}
		got := rerankExploreConceptCoverage("update primary scope relation", cands)
		require.Same(t, oneData, got[0], "0-overlap callable must not outrank 1-term multi-segment data declaration when all matched terms are ubiquitous")
	})
}

func TestExploreQueryIntentCodeSpansLateReportShellCommandsAndFixtureSeparation(t *testing.T) {
	stampedTest := &graph.Node{
		ID:       "pkg/store_reindex_test.go::TestReindexReceipt",
		Name:     "TestReindexReceipt",
		Kind:     graph.KindFunction,
		FilePath: "pkg/store_reindex_test.go",
		Meta:     map[string]any{"is_test": true, "signature": "func TestReindexReceipt(t *testing.T)"},
	}
	pathTest := &graph.Node{
		ID:       "pkg/foo_test.go::TestFoo",
		Name:     "TestFoo",
		Kind:     graph.KindFunction,
		FilePath: "pkg/foo_test.go",
	}
	fixtureCtrl := &graph.Node{
		ID:       "bench/fixtures/di/phoenix/lib/my_app_web/controllers/user_controller.ex::MyAppWeb.UserController.update",
		Name:     "update",
		QualName: "MyAppWeb.UserController.update",
		Kind:     graph.KindFunction,
		FilePath: "bench/fixtures/di/phoenix/lib/my_app_web/controllers/user_controller.ex",
	}

	t.Run("inline code span and late report test mention keep stamped tests eligible without unlocking fixtures", func(t *testing.T) {
		codeSpanTask := "regression in `pkg/foo_test.go`"
		lateReport := "Atomic SQLite reindex drops incoming references during concurrent file replacement.\n\n" +
			strings.Repeat("The reindex pipeline coordinates batch replacement across storage handles while keeping readers isolated from partial writes. ", 9) +
			"\n\nAfter bisecting the regression, the failing tests are in store_reindex_test.go."
		require.Greater(t, len(lateReport), 1000)

		for _, task := range []string{codeSpanTask, lateReport} {
			intent := classifyExploreQueryIntent(task)
			require.Equal(t, exploreQueryIntent{test: true, fixture: false}, intent, "task=%q", task)
			require.True(t, exploreQueryHasTestIntent(task))
			require.False(t, exploreLocalizationTestLaneNode(task, stampedTest))
			require.True(t, exploreSyntacticAnchorEligibleNodeWithIntent(task, intent, stampedTest))
			require.True(t, exploreQuotedRecallHasExactSourceCandidate(task, []string{"TestReindexReceipt"}, []*rerank.Candidate{{Node: stampedTest}}, query.QueryOptions{}))
			require.True(t, exploreLocalizationTestLaneNode(task, fixtureCtrl), "test intent alone must keep fixtures demoted")
			require.False(t, exploreSyntacticAnchorEligibleNodeWithIntent(task, intent, fixtureCtrl))
		}
	})

	t.Run("prose unit tests keep tests eligible while demoting benchmark fixtures", func(t *testing.T) {
		task := "unit tests fail when update() runs"
		intent := classifyExploreQueryIntent(task)
		require.Equal(t, exploreQueryIntent{test: true, fixture: false}, intent)
		require.False(t, exploreLocalizationTestLaneNode(task, stampedTest))
		require.False(t, exploreLocalizationTestLaneNode(task, pathTest))
		require.True(t, exploreLocalizationTestLaneNode(task, fixtureCtrl))
		require.False(t, exploreLocalizationExplicitAnchor(task, fixtureCtrl))
	})

	t.Run("shell test-runner commands stay neutral while explicit test paths trigger test intent", func(t *testing.T) {
		for _, task := range []string{
			"Why does update() fail when running `go test ./...`?",
			"Why does update() fail when running `$ go test ./...`?",
			`Why does update() fail when running "go test ./..."?`,
			"Update stalls under load.\n$ go test -race ./...\nReproduces consistently.",
		} {
			require.Equal(t, exploreQueryIntent{test: false, fixture: false}, classifyExploreQueryIntent(task), "task=%q", task)
			require.True(t, exploreLocalizationTestLaneNode(task, stampedTest))
			require.True(t, exploreLocalizationTestLaneNode(task, fixtureCtrl))
		}
		pathCmd := "Run `go test ./pkg/foo_test.go` to reproduce the assertion failure"
		require.Equal(t, exploreQueryIntent{test: true, fixture: false}, classifyExploreQueryIntent(pathCmd))
		require.False(t, exploreLocalizationTestLaneNode(pathCmd, stampedTest))
		require.True(t, exploreLocalizationTestLaneNode(pathCmd, fixtureCtrl))
	})

	t.Run("English test queries, inline TestFoo, and Markdown headings/blockquotes keep test intent", func(t *testing.T) {
		for _, task := range []string{
			"Go test failure in `TestFoo`",
			"Go tests fail when reindexing receipts",
			"Swift tests fail on DirectoryConfiguration",
			"Python tests fail on auth",
			"Make unit tests pass for SQLite rollback",
			"Just check why the unit tests fail",
			"# Go tests fail after reindex",
			"> Make sure unit tests cover rollback",
			`Error: "make sure unit tests pass"`,
		} {
			require.Equal(t, exploreQueryIntent{test: true, fixture: false}, classifyExploreQueryIntent(task), "task=%q", task)
			require.False(t, exploreLocalizationTestLaneNode(task, stampedTest), "task=%q", task)
			require.True(t, exploreLocalizationTestLaneNode(task, fixtureCtrl), "task=%q", task)
		}
	})
}

func TestExploreNamedTestHookExemptsOnlyMentionedHook(t *testing.T) {
	namedHook := &rerank.Candidate{
		Node: &graph.Node{
			ID: "internal/cache/reset.go::Cache.resetForTest", Name: "resetForTest",
			QualName: "Cache.resetForTest", Kind: graph.KindMethod, FilePath: "internal/cache/reset.go",
		},
		TextRank: 2, VectorRank: -1, Score: 4.5,
	}
	unmentionedHook := &rerank.Candidate{
		Node: &graph.Node{
			ID: "internal/cache/other.go::Cache.resetCacheForTest", Name: "resetCacheForTest",
			QualName: "Cache.resetCacheForTest", Kind: graph.KindMethod, FilePath: "internal/cache/other.go",
		},
		TextRank: 0, VectorRank: -1, Score: 9.0,
	}
	unrelatedHelper := &rerank.Candidate{
		Node: &graph.Node{
			ID: "internal/cache/state.go::Cache.inspectState", Name: "inspectState",
			QualName: "Cache.inspectState", Kind: graph.KindMethod, FilePath: "internal/cache/state.go",
		},
		TextRank: 1, VectorRank: -1, Score: 5.0,
	}
	seedNode := &rerank.Candidate{
		Node: &graph.Node{
			ID: "internal/cache/leak.go::Cache.detectLeakState", Name: "detectLeakState",
			QualName: "Cache.detectLeakState", Kind: graph.KindMethod, FilePath: "internal/cache/leak.go",
		},
		TextRank: 0, VectorRank: -1, Score: 6.0,
	}

	for _, tc := range []struct {
		name         string
		query        string
		wantExplicit bool
	}{
		{name: "backticked hook", query: "why does `resetForTest` leak state", wantExplicit: true},
		{name: "bare hook", query: "why does resetForTest leak state", wantExplicit: false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			require.Equal(t, exploreQueryIntent{test: false, fixture: false}, classifyExploreQueryIntent(tc.query))
			require.Equal(t, tc.wantExplicit, exploreLocalizationExplicitAnchor(tc.query, namedHook.Node))
			require.False(t, exploreLocalizationExplicitAnchor(tc.query, unmentionedHook.Node))

			ranked := rerankExploreConceptCoverage(tc.query, []*rerank.Candidate{unmentionedHook, unrelatedHelper, namedHook})
			require.Same(t, namedHook, ranked[0], "explicitly mentioned hook must rank ahead of unrelated helpers")
			require.Same(t, unmentionedHook, ranked[len(ranked)-1], "unmentioned *ForTest hook must remain demoted at kindRank=-1")

			res, protID := reserveExploreConceptImplementation(tc.query, rerank.QueryClassConcept, []*rerank.Candidate{unmentionedHook, unrelatedHelper, namedHook}, 2)
			require.Equal(t, namedHook.Node.ID, protID)
			require.NotEqual(t, unmentionedHook.Node.ID, res[1].Node.ID)

			conj := reserveExploreComponentConjunction(tc.query, rerank.QueryClassConcept, []*rerank.Candidate{seedNode, unmentionedHook, namedHook}, 2)
			require.Equal(t, namedHook.Node.ID, conj[1].Node.ID, "mentioned hook must stay eligible for component conjunction")
			require.Equal(t, float64(1), conj[1].Signals[exploreConceptComplementSignal])
			conjSkip := reserveExploreComponentConjunction(tc.query, rerank.QueryClassConcept, []*rerank.Candidate{seedNode, unrelatedHelper, unmentionedHook}, 2)
			require.Zero(t, conjSkip[1].Signals[exploreConceptComplementSignal], "unmentioned hook must be skipped by component conjunction")
		})
	}
}

func TestExploreProseCRUDDeleteAndWindowFrequencyStoreFilter(t *testing.T) {
	t.Run("prose CRUD Delete keeps whole-leaf non-generic rank and draft exactness under ubiquitous docs", func(t *testing.T) {
		query := "why does Delete leave orphaned edges"
		storeDelete := &rerank.Candidate{
			Node: &graph.Node{
				ID: "internal/graph/store.go::Store.Delete", Name: "Delete", QualName: "Store.Delete",
				Kind: graph.KindMethod, FilePath: "internal/graph/store.go",
			},
			TextRank: 5, VectorRank: -1, Score: 4.5,
		}
		cands := make([]*rerank.Candidate, 0, 7)
		for i := 0; i < 4; i++ {
			cands = append(cands, &rerank.Candidate{
				Node: &graph.Node{
					ID: fmt.Sprintf("pkg/doc%d.go::helper%d", i, i), Name: fmt.Sprintf("helper%d", i),
					Kind: graph.KindFunction, FilePath: fmt.Sprintf("pkg/doc%d.go", i),
					Meta: map[string]any{"doc": "Helper called before delete cleanup."},
				},
				TextRank: i, VectorRank: -1, Score: 5.0,
			})
		}
		orphanHelper := &rerank.Candidate{
			Node: &graph.Node{
				ID: "pkg/edges.go::pruneOrphanedEdges", Name: "pruneOrphanedEdges",
				Kind: graph.KindFunction, FilePath: "pkg/edges.go",
			},
			TextRank: 4, VectorRank: -1, Score: 4.8,
		}
		cands = append(cands, orphanHelper, storeDelete)

		ranked := rerankExploreConceptCoverage(query, cands)
		require.Equal(t, orphanHelper.Node.ID, ranked[0].Node.ID)
		require.Equal(t, storeDelete.Node.ID, ranked[1].Node.ID, "whole-leaf Store.Delete must stay non-generic even when >50% of candidates mention delete")

		draft := exploreAnswerDraft(query, []exploreTarget{
			{node: storeDelete.Node, source: "func (s *Store) Delete(id string) error { return nil }"},
			{node: orphanHelper.Node, source: "func pruneOrphanedEdges() {}"},
		})
		var deleteExact bool
		for _, entry := range draft {
			if entry.node.ID == storeDelete.Node.ID {
				deleteExact = entry.exact
			}
		}
		require.True(t, deleteExact, "prose CRUD Store.Delete must retain draft exactness")
	})

	t.Run("window frequency suppresses ubiquitous Store receiver across coverage and primary/complement reservations", func(t *testing.T) {
		query := "Store evict stale receipt"
		unrelatedStore := &rerank.Candidate{
			Node: &graph.Node{
				ID: "internal/store/misc.go::Store.unrelatedHelper", Name: "unrelatedHelper",
				QualName: "Store.unrelatedHelper", Kind: graph.KindMethod, FilePath: "internal/store/misc.go",
			},
			TextRank: 0, VectorRank: -1, Score: 6.0,
		}
		evictStale := &rerank.Candidate{
			Node: &graph.Node{
				ID: "internal/evict/evict.go::evict.evictStale", Name: "evictStale",
				QualName: "evict.evictStale", Kind: graph.KindMethod, FilePath: "internal/evict/evict.go",
			},
			TextRank: 5, VectorRank: -1, Score: 4.0,
		}
		writeReceipt := &rerank.Candidate{
			Node: &graph.Node{
				ID: "internal/receipt/receipt.go::receipt.writeReceipt", Name: "writeReceipt",
				QualName: "receipt.writeReceipt", Kind: graph.KindMethod, FilePath: "internal/receipt/receipt.go",
			},
			TextRank: 6, VectorRank: -1, Score: 5.5,
		}
		bareEvict := &rerank.Candidate{
			Node: &graph.Node{
				ID: "internal/evict/bare.go::evict.evict", Name: "evict",
				QualName: "evict.evict", Kind: graph.KindMethod, FilePath: "internal/evict/bare.go",
			},
			TextRank: 6, VectorRank: -1, Score: 3.0,
		}
		head := &rerank.Candidate{
			Node: &graph.Node{
				ID: "internal/store/head.go::runLoop", Name: "runLoop",
				Kind: graph.KindFunction, FilePath: "internal/store/head.go",
			},
			TextRank: 0, VectorRank: 0, Score: 8.0,
		}
		noops := []*rerank.Candidate{
			{Node: &graph.Node{ID: "internal/store/a.go::Store.noopOne", Name: "noopOne", QualName: "Store.noopOne", Kind: graph.KindMethod, FilePath: "internal/store/a.go"}, TextRank: 1, VectorRank: -1, Score: 5.4},
			{Node: &graph.Node{ID: "internal/store/b.go::Store.noopTwo", Name: "noopTwo", QualName: "Store.noopTwo", Kind: graph.KindMethod, FilePath: "internal/store/b.go"}, TextRank: 2, VectorRank: -1, Score: 5.3},
			{Node: &graph.Node{ID: "internal/store/c.go::Store.noopThree", Name: "noopThree", QualName: "Store.noopThree", Kind: graph.KindMethod, FilePath: "internal/store/c.go"}, TextRank: 3, VectorRank: -1, Score: 5.2},
			{Node: &graph.Node{ID: "internal/store/d.go::Store.noopFour", Name: "noopFour", QualName: "Store.noopFour", Kind: graph.KindMethod, FilePath: "internal/store/d.go"}, TextRank: 4, VectorRank: -1, Score: 5.1},
		}

		// Coverage: 5/7 Store.* (>50%) must not let higher-scored Store.unrelatedHelper (6.0) outrank receipt.writeReceipt (5.5).
		covInput := []*rerank.Candidate{unrelatedStore, noops[0], noops[1], noops[2], noops[3], evictStale, writeReceipt}
		ranked := rerankExploreConceptCoverage(query, covInput)
		require.Equal(t, evictStale.Node.ID, ranked[0].Node.ID)
		require.Equal(t, writeReceipt.Node.ID, ranked[1].Node.ID, "ubiquitous Store.* receiver must not outrank genuine receipt match")

		// Primary reservation: 5/7 Store.* (>50%) + 1-segment bareEvict (discriminating, fails singleton guard) must not reserve Store.unrelatedHelper.
		primaryInput := []*rerank.Candidate{head, unrelatedStore, noops[0], noops[1], noops[2], noops[3], bareEvict}
		_, primaryProtID := reserveExploreConceptImplementation(query, rerank.QueryClassConcept, primaryInput, 4)
		require.Empty(t, primaryProtID, "ubiquitous Store.* receiver must not authorize primary reservation")

		// Complement reservation: evict.evictStale covers only {evict, stale} (not Store), yet ubiquitous Store.* must not authorize a complement.
		compInput := []*rerank.Candidate{head, evictStale, noops[0], noops[1], noops[2], noops[3], unrelatedStore}
		compReserved, compProtID := reserveExploreConceptImplementation(query, rerank.QueryClassConcept, compInput, 4)
		require.Equal(t, evictStale.Node.ID, compProtID)
		for _, cand := range compReserved {
			require.Zero(t, cand.Signals[exploreConceptComplementSignal], "ubiquitous Store.* receiver must not authorize complement reservation on %s", cand.Node.ID)
		}
	})
}

func TestRerankExploreConceptCoveragePreservesTypedAnchorField(t *testing.T) {
	task := "--multiline with --replace causes duplicate output when a match spans multiple lines and printer prints the same match multiple times"
	strongCallable := &rerank.Candidate{
		Node: &graph.Node{
			ID: "src/repeated_match.rs::avoid_printing_same_match_multiple_times", Name: "avoid_printing_same_match_multiple_times",
			Kind: graph.KindFunction, FilePath: "src/repeated_match.rs",
		},
		TextRank: 0, VectorRank: -1, Score: 2.2,
	}
	typedAnchorField := &rerank.Candidate{
		Node: &graph.Node{
			ID: "src/standard.rs::StandardSink.replacer", Name: "replacer", QualName: "StandardSink.replacer",
			Kind: graph.KindField, FilePath: "src/standard.rs",
			Meta: map[string]any{
				"field_type": "Replacer<DefaultMatcher>",
				"doc":        "Applies one replacement to a multiline match without duplicate output.",
			},
		},
		TextRank: 5, VectorRank: -1, Score: 1.6,
	}
	bareField := &rerank.Candidate{
		Node: &graph.Node{
			ID: "src/standard.rs::StandardSink.replacement", Name: "replacement", QualName: "StandardSink.replacement",
			Kind: graph.KindField, FilePath: "src/standard.rs",
			Meta: map[string]any{"field_type": "Vec<u8>"},
		},
		TextRank: 6, VectorRank: -1, Score: 1.9,
	}
	nonAnchorField := &rerank.Candidate{
		Node: &graph.Node{
			ID: "src/standard.rs::StandardSink.primary", Name: "primary", QualName: "StandardSink.primary",
			Kind: graph.KindField, FilePath: "src/standard.rs",
			Meta: map[string]any{"field_type": "bool", "doc": "Tracks duplicate multiline output match."},
		},
		TextRank: 7, VectorRank: -1, Score: 1.9,
	}
	// Four helpers share ubiquitous "match" (>50% of the window) plus only one
	// discriminating concept each.
	helpers := []*rerank.Candidate{
		{Node: &graph.Node{ID: "src/line_buffer.rs::match_across_lines", Name: "match_across_lines", Kind: graph.KindFunction, FilePath: "src/line_buffer.rs"}, TextRank: 1, VectorRank: -1, Score: 2.0},
		{Node: &graph.Node{ID: "src/line_buffer.rs::duplicate_match", Name: "duplicate_match", Kind: graph.KindFunction, FilePath: "src/line_buffer.rs"}, TextRank: 2, VectorRank: -1, Score: 1.9},
		{Node: &graph.Node{ID: "src/line_buffer.rs::multiline_match", Name: "multiline_match", Kind: graph.KindFunction, FilePath: "src/line_buffer.rs"}, TextRank: 3, VectorRank: -1, Score: 1.85},
		{Node: &graph.Node{ID: "src/standard.rs::StandardSink.print_match", Name: "print_match", QualName: "StandardSink.print_match", Kind: graph.KindMethod, FilePath: "src/standard.rs"}, TextRank: 4, VectorRank: -1, Score: 1.8},
	}

	// Four extra single-concept callables bring N=12 (maxFrequency=4) so the
	// doc concepts (multiline, duplicate, output) stay discriminating (<=N/3)
	// while "match" remains ubiquitous (>50%), mirroring the Rust e2e window.
	fillers := []*rerank.Candidate{
		{Node: &graph.Node{ID: "src/a.rs::match_one", Name: "match_one", Kind: graph.KindFunction, FilePath: "src/a.rs"}, TextRank: 8, VectorRank: -1, Score: 1.5},
		{Node: &graph.Node{ID: "src/b.rs::match_two", Name: "match_two", Kind: graph.KindFunction, FilePath: "src/b.rs"}, TextRank: 9, VectorRank: -1, Score: 1.4},
		{Node: &graph.Node{ID: "src/c.rs::match_three", Name: "match_three", Kind: graph.KindFunction, FilePath: "src/c.rs"}, TextRank: 10, VectorRank: -1, Score: 1.3},
		{Node: &graph.Node{ID: "src/d.rs::replace_bytes", Name: "replace_bytes", Kind: graph.KindFunction, FilePath: "src/d.rs"}, TextRank: 11, VectorRank: -1, Score: 1.2},
	}

	input := []*rerank.Candidate{
		strongCallable, helpers[0], helpers[1], helpers[2], helpers[3],
		typedAnchorField, bareField, nonAnchorField,
		fillers[0], fillers[1], fillers[2], fillers[3],
	}
	ranked := rerankExploreConceptCoverageWithContext(task, shapeExploreQuery(task), input, nil, classifyExploreQueryIntent(task))

	rankOf := func(id string) int {
		for i, c := range ranked {
			if c.Node.ID == id {
				return i
			}
		}
		return -1
	}
	require.Equal(t, strongCallable.Node.ID, ranked[0].Node.ID, "multi-discriminating callable must still lead")
	require.Equal(t, typedAnchorField.Node.ID, ranked[1].Node.ID, "typed-anchor field with multi-concept discriminating doc must outrank 1-discriminating-concept helpers")
	for _, helper := range helpers {
		require.Less(t, rankOf(helper.Node.ID), rankOf(nonAnchorField.Node.ID), "non-anchor field must stay demoted below callables (%s)", helper.Node.ID)
		require.Less(t, rankOf(helper.Node.ID), rankOf(bareField.Node.ID), "undocumented typed-anchor field must stay demoted below callables (%s)", helper.Node.ID)
	}
}

func BenchmarkRerankExploreConceptCoverage80(b *testing.B) {
	candidates := make([]*rerank.Candidate, 80)
	for i := range candidates {
		candidates[i] = &rerank.Candidate{
			Node: &graph.Node{
				ID: fmt.Sprintf("node-%d", i), Name: fmt.Sprintf("candidate%d", i),
				QualName: fmt.Sprintf("pipeline.candidate%d", i), Kind: graph.KindFunction,
				FilePath: fmt.Sprintf("internal/pipeline/file%d.go", i%8),
				Meta:     map[string]any{"doc": "Parse requests and dispatch matching candidates through the pipeline."},
			},
			TextRank: i, VectorRank: -1, Score: float64(80 - i),
		}
	}
	query := "find request parsing and candidate dispatch in the matching pipeline"
	b.ReportAllocs()
	b.ResetTimer()
	for b.Loop() {
		work := append([]*rerank.Candidate(nil), candidates...)
		rerankExploreConceptCoverage(query, work)
	}
}

func BenchmarkExploreComplexRerankAndReserve80(b *testing.B) {
	candidates := make([]*rerank.Candidate, 80)
	outEdges := make(map[string][]*graph.Edge, 24)
	for i := range candidates {
		id := fmt.Sprintf("internal/graph/store_sqlite/file%d.go::Store.applySQLiteReindexReceipt%d", i%8, i)
		candidates[i] = &rerank.Candidate{
			Node: &graph.Node{
				ID: id, Name: fmt.Sprintf("applySQLiteReindexReceipt%d", i),
				QualName: fmt.Sprintf("Store.applySQLiteReindexReceipt%d", i), Kind: graph.KindMethod,
				FilePath: fmt.Sprintf("internal/graph/store_sqlite/file%d.go", i%8),
				Meta:     map[string]any{"doc": "Atomic file-graph replacement in SQLite on structural reindex receipt admission and rollback."},
			},
			TextRank: i, VectorRank: -1, Score: float64(80-i) * 0.1,
		}
	}
	for i := 0; i < 12; i++ {
		outEdges[candidates[i].Node.ID] = []*graph.Edge{
			{From: candidates[i].Node.ID, To: candidates[i+1].Node.ID, Kind: graph.EdgeCalls},
		}
	}
	rctx := &rerank.Context{}
	rctx.SeedEdgeCaches(nil, outEdges, true)
	query := "Atomic file-graph replacement in SQLite on structural point reindex, preserving incoming restubs, receipt admission and rollback"
	b.ReportAllocs()
	b.ResetTimer()
	for b.Loop() {
		work := append([]*rerank.Candidate(nil), candidates...)
		work = rerankExploreConceptCoverageWithContext(query, query, work, rctx, exploreQueryIntent{})
		work, _ = reserveExploreConceptImplementation(query, rerank.QueryClassConcept, work, exploreDefaultMaxSymbols)
		_ = reserveExploreComponentConjunction(query, rerank.QueryClassConcept, work, exploreDefaultMaxSymbols)
	}
}

func BenchmarkExploreTaskAnchorsLongReport80(b *testing.B) {
	g := graph.New()
	ordinary := make([]*rerank.Candidate, 0, 80)
	for i := 0; i < 80; i++ {
		var node *graph.Node
		switch {
		case i%10 == 0:
			node = &graph.Node{
				ID: fmt.Sprintf("bench/fixtures/di/phoenix/file%d.ex::update", i), Name: "update",
				QualName: "UserController.update", Kind: graph.KindFunction,
				FilePath: fmt.Sprintf("bench/fixtures/di/phoenix/file%d.ex", i),
			}
		case i%5 == 0:
			node = &graph.Node{
				ID: fmt.Sprintf("internal/graph/store_sqlite/reindex_%d_test.go::TestReindex%d", i, i), Name: fmt.Sprintf("TestReindex%d", i),
				Kind: graph.KindFunction, FilePath: fmt.Sprintf("internal/graph/store_sqlite/reindex_%d_test.go", i),
				Meta: map[string]any{"is_test": true},
			}
		default:
			node = &graph.Node{
				ID: fmt.Sprintf("internal/graph/store_sqlite/reindex_%d.go::Store.applyReindexBatch%d", i, i), Name: fmt.Sprintf("applyReindexBatch%d", i),
				QualName: fmt.Sprintf("Store.applyReindexBatch%d", i), Kind: graph.KindMethod,
				FilePath: fmt.Sprintf("internal/graph/store_sqlite/reindex_%d.go", i),
			}
		}
		g.AddNode(node)
		ordinary = append(ordinary, &rerank.Candidate{Node: node, TextRank: i, VectorRank: -1, Score: float64(80 - i)})
	}
	walUpdate := &graph.Node{
		ID: "internal/graph/store_sqlite/wal_reclaim.go::walReclaimState.update", Name: "update",
		QualName: "walReclaimState.update", Kind: graph.KindMethod,
		FilePath: "internal/graph/store_sqlite/wal_reclaim.go",
	}
	g.AddNode(walUpdate)
	eng := query.NewEngine(g)
	srv := NewServer(eng, g, nil, nil, zap.NewNop(), nil)
	task := "WAL checkpoint contention causes update() to stall during structural point reindex under concurrent write load.\n\n" +
		strings.Repeat("The SQLite batch reindex path coordinates receipt admission, incoming restub preservation, and rollback while checkpoint reclamation competes for write locks across active reader sessions.\n", 7) +
		"\nSteps to reproduce:\n```sh\ngo test -race ./...\n```\n" +
		"Indented repro:\n    go test -count=1 ./internal/graph/store_sqlite/...\n\n" +
		"Observed behavior: walReclaimState.update blocks after repeated checkpoint cycles while applyReindexBatch1 holds the transaction.\n"
	ctx := context.Background()
	scope := query.QueryOptions{}
	b.ReportAllocs()
	b.ResetTimer()
	for b.Loop() {
		_, _ = srv.gatherExploreSyntacticAnchorCandidatesCollecting(ctx, task, ordinary, eng, scope, nil, nil)
	}
}

func BenchmarkExploreCitedPathAndQuotes80(b *testing.B) {
	const (
		vueFile   = "frontend/app/pages/account/payment/index.vue"
		storeFile = "frontend/app/stores/account.ts"
	)
	store, err := store_sqlite.Open(filepath.Join(b.TempDir(), "cited-bench.sqlite"))
	require.NoError(b, err)
	b.Cleanup(func() { _ = store.Close() })

	ordinary := make([]*rerank.Candidate, 0, 80)
	nodes := make([]*graph.Node, 0, 201)
	for i := 0; i < 80; i++ {
		node := &graph.Node{
			ID: fmt.Sprintf("frontend/app/pages/account/section%d/index.vue::helper%d", i%10, i), Name: fmt.Sprintf("helper%d", i),
			Kind: graph.KindFunction, FilePath: fmt.Sprintf("frontend/app/pages/account/section%d/index.vue", i%10),
			RepoPrefix: "frontend", StartLine: i + 1, EndLine: i + 10,
		}
		nodes = append(nodes, node)
		ordinary = append(ordinary, &rerank.Candidate{Node: node, TextRank: i, VectorRank: -1, Score: float64(80 - i)})
	}
	nodes = append(nodes, &graph.Node{
		ID: vueFile + "::index", Name: "index", Kind: graph.KindType,
		FilePath: vueFile, RepoPrefix: "frontend", StartLine: 1, EndLine: 140,
	})
	for i := 0; i < 24; i++ {
		nodes = append(nodes, &graph.Node{
			ID: fmt.Sprintf("%s::paymentHelper%d", vueFile, i), Name: fmt.Sprintf("paymentHelper%d", i),
			Kind: graph.KindFunction, FilePath: vueFile, RepoPrefix: "frontend", StartLine: 10 + i*4, EndLine: 13 + i*4,
		})
	}
	for i := 0; i < 96; i++ {
		nodes = append(nodes, &graph.Node{
			ID: fmt.Sprintf("%s::accountAction%d", storeFile, i), Name: fmt.Sprintf("accountAction%d", i),
			Kind: graph.KindFunction, FilePath: storeFile, RepoPrefix: "frontend", StartLine: 1 + i*3, EndLine: 3 + i*3,
		})
	}
	store.AddBatch(nodes, nil)

	eng := query.NewEngine(store)
	srv := NewServer(eng, store, nil, nil, zap.NewNop(), nil)
	task := "In app/pages/account/payment/index.vue, `useLazyAsyncData('fetch-payments')` loses Nuxt SSR context before `accountStore.fetchPaymentList()` in app/stores/account.ts; we took this from src/legacy/http_client.ts.\n\n" +
		strings.Repeat("Users navigating between account tabs observe stale 'read-only' state while reloading saved payment methods across SSR hydration boundaries.\n", 4)
	ctx := context.Background()
	scope := query.QueryOptions{RepoAllow: map[string]bool{"frontend": true}}
	b.ReportAllocs()
	b.ResetTimer()
	for b.Loop() {
		_ = exploreSyntacticAnchors(task)
		_ = exploreQuotedRecallTerms(task)
		_ = srv.promoteExploreSourceRangeCandidates(ctx, task, ordinary, store, scope)
	}
}
