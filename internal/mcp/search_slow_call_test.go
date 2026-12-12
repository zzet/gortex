package mcp

import (
	"context"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"go.uber.org/zap"
	"go.uber.org/zap/zaptest/observer"

	"github.com/zzet/gortex/internal/graph"
	"github.com/zzet/gortex/internal/query"
	"github.com/zzet/gortex/internal/search"
)

const slowSearchCallMessage = "search_symbols slow call"

// Every phase the slow-call line names, and nothing else: the line is a
// fixed field set so a log reader can sum the phases of any call.
var slowSearchCallFields = []string{
	"total_ms",
	"dispatch_wait_ms",
	"dispatch_to_tool_ms",
	"pre_handler_ms",
	"overlay_freshness_wait_ms",
	"handler_ms",
	"begin_call_ms",
	"resolve_scope_ms",
	"bind_pending_search_ms",
	"bind_refresh_ms",
	"bind_rebind_ms",
	"projected_read_budget_ms",
	"prepare_reader_ms",
	"symbol_page_identity_ms",
	"search_ms",
	"bm25_primary_ms",
	"bm25_expansion_ms",
	"text_backend_ms",
	"get_nodes_ms",
	"find_name_ms",
	"fallback_ms",
	"embed_ms",
	"vector_search_ms",
	"bundle_ms",
	"engine_rerank_ms",
	"rerank_prepare_ms",
	"rerank_signals_ms",
	"diversify_ms",
}

func requireSlowSearchCallFields(t *testing.T, fields map[string]any) {
	t.Helper()
	for _, name := range slowSearchCallFields {
		require.Contains(t, fields, name)
	}
	require.Len(t, fields, len(slowSearchCallFields), "the slow-call line carries exactly the named phases")
}

func TestSearchSymbolsSlowCallLineThreshold(t *testing.T) {
	core, logs := observer.New(zap.InfoLevel)
	srv := &Server{logger: zap.New(core)}
	start := time.Now()
	spans := searchCallSpans{
		start:              start,
		resolveScope:       2 * time.Millisecond,
		bindPendingSearch:  20 * time.Millisecond,
		bindRefresh:        5 * time.Millisecond,
		symbolPageIdentity: time.Millisecond,
		searchStart:        start.Add(30 * time.Millisecond),
		timings:            &query.SearchTimings{BM25PrimaryMS: 7, BundleMS: 4},
		diversifyMS:        1,
	}

	srv.reportSearchCall(context.Background(), &spans, start.Add(slowSearchCallThreshold-time.Microsecond))
	require.Zero(t, logs.FilterMessage(slowSearchCallMessage).Len(), "a call under the threshold logs nothing")

	srv.reportSearchCall(context.Background(), &spans, start.Add(slowSearchCallThreshold))
	entries := logs.FilterMessage(slowSearchCallMessage).All()
	require.Len(t, entries, 1, "a call at the threshold logs one line")
	require.Equal(t, zap.InfoLevel, entries[0].Level)
	fields := entries[0].ContextMap()
	requireSlowSearchCallFields(t, fields)
	require.Equal(t, 50.0, fields["total_ms"])
	require.Equal(t, 50.0, fields["handler_ms"])
	require.Equal(t, 20.0, fields["search_ms"])
	require.Equal(t, 20.0, fields["bind_pending_search_ms"])
	require.Equal(t, 5.0, fields["bind_refresh_ms"])
	require.Equal(t, int64(7), fields["bm25_primary_ms"])
	require.Equal(t, int64(4), fields["bundle_ms"])
	require.Equal(t, 0.0, fields["dispatch_wait_ms"], "no dispatch lease outside the daemon")

	// The threshold is end to end: middleware time before the handler and
	// the freshness wait it carried count toward it.
	view := &requestView{freshness: &requestFreshnessOutcome{fresh: true, waited: 30 * time.Millisecond}}
	ctx := withRequestView(withToolReceivedAt(context.Background(), start.Add(-40*time.Millisecond)), view)
	early := searchCallSpans{start: start}
	srv.reportSearchCall(ctx, &early, start.Add(9*time.Millisecond))
	require.Equal(t, 1, logs.FilterMessage(slowSearchCallMessage).Len(), "49 ms end to end stays quiet")
	srv.reportSearchCall(ctx, &early, start.Add(10*time.Millisecond))
	entries = logs.FilterMessage(slowSearchCallMessage).All()
	require.Len(t, entries, 2)
	fields = entries[1].ContextMap()
	requireSlowSearchCallFields(t, fields)
	require.Equal(t, 50.0, fields["total_ms"])
	require.Equal(t, 40.0, fields["pre_handler_ms"])
	require.Equal(t, 30.0, fields["overlay_freshness_wait_ms"])
	require.Equal(t, 10.0, fields["handler_ms"])
	require.Equal(t, 0.0, fields["search_ms"], "a call that never reached retrieval reports no search time")
}

func TestSearchSymbolsSlowCallFastPathAllocatesNothing(t *testing.T) {
	core, logs := observer.New(zap.InfoLevel)
	srv := &Server{logger: zap.New(core)}
	start := time.Now()
	spans := searchCallSpans{start: start, timings: &query.SearchTimings{}}
	view := &requestView{freshness: &requestFreshnessOutcome{fresh: true}}
	ctx := withRequestView(withToolReceivedAt(context.Background(), start), view)
	allocations := testing.AllocsPerRun(100, func() {
		srv.reportSearchCall(ctx, &spans, start.Add(slowSearchCallThreshold-time.Millisecond))
	})
	require.Zero(t, allocations)
	require.Zero(t, logs.Len())
}

func TestSearchSymbolsSlowCallLineFromHandler(t *testing.T) {
	g := graph.New()
	a := &graph.Node{ID: "r/a.go::Alpha", Name: "Alpha", Kind: graph.KindFunction, FilePath: "r/a.go", RepoPrefix: "r"}
	b := &graph.Node{ID: "r/b.go::AlphaHelper", Name: "AlphaHelper", Kind: graph.KindFunction, FilePath: "r/b.go", RepoPrefix: "r"}
	g.AddNode(a)
	g.AddNode(b)
	eng := query.NewEngine(g)
	eng.SetSearch(&searchSymbolsContextBackend{bundles: []search.SymbolBundle{{Node: a}, {Node: b}}})
	core, logs := observer.New(zap.InfoLevel)
	srv := NewServer(eng, g, nil, nil, zap.New(core), nil)

	// The call entered the middleware well before the handler ran, so it is
	// slow end to end however quickly the search itself returns.
	ctx := withToolReceivedAt(context.Background(), time.Now().Add(-200*time.Millisecond))
	res, err := srv.handleSearchSymbols(ctx, makeReq("search_symbols", map[string]any{"query": "Alpha", "limit": 5, "expand": "none", "assist": "never"}))
	require.NoError(t, err)
	require.False(t, res.IsError)

	entries := logs.FilterMessage(slowSearchCallMessage).All()
	require.Len(t, entries, 1, "one slow call logs exactly one line")
	fields := entries[0].ContextMap()
	requireSlowSearchCallFields(t, fields)
	require.GreaterOrEqual(t, fields["total_ms"].(float64), 200.0)
	require.GreaterOrEqual(t, fields["pre_handler_ms"].(float64), 200.0)
	require.Greater(t, fields["handler_ms"].(float64), 0.0)
	require.Greater(t, fields["search_ms"].(float64), 0.0, "the search phases ran and were timed")
	require.LessOrEqual(t, fields["search_ms"].(float64), fields["handler_ms"].(float64))
	require.Empty(t, logs.FilterMessage("search_symbols phases").All(), "the debug phases line stays debug-only")
}
