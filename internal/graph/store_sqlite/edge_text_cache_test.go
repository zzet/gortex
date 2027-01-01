package store_sqlite

import (
	"bytes"
	"context"
	"fmt"
	"log"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/zzet/gortex/internal/graph"
)

func openEdgeTextStore(tb testing.TB) *Store {
	tb.Helper()
	s, err := Open(filepath.Join(tb.TempDir(), "texts.sqlite"))
	require.NoError(tb, err)
	tb.Cleanup(func() { require.NoError(tb, s.Close()) })
	return s
}

// edgeTextEdges covers the texts a chunk packs differently: with and without a
// recording file in front, one that is only a path, unresolved, external, and
// one that is not UTF-8.
func edgeTextEdges(name string, count int) []*graph.Edge {
	var edges []*graph.Edge
	for i := range count {
		file := fmt.Sprintf("repo/%s/file%d.go", name, i/7)
		from := fmt.Sprintf("%s::Func%d", file, i)
		targets := []string{
			fmt.Sprintf("%s::Func%d", file, i+1), "unresolved::" + name, "stdlib::fmt::Println", "repo::unresolved::Name",
			file, "other/远.go::Target#param:x", "::", "a::b", "bad\xff::Name",
		}
		edges = append(edges, &graph.Edge{From: from, To: targets[i%len(targets)], Kind: graph.EdgeCalls, FilePath: file, Line: i % 5,
			Confidence: 0.5, ConfidenceLabel: "INFERRED", Origin: "lsp", Tier: "t", CrossRepo: i%2 == 0, Meta: map[string]any{"n": int64(i), "semantic_source": "s"}})
		if i%4 == 0 {
			edges = append(edges, &graph.Edge{From: from, To: "stdlib::fmt::Println", Kind: graph.EdgeReferences, Line: i})
		}
	}
	return edges
}

type edgeTextRead struct {
	name  string
	edges []*graph.Edge
}

// edgeTextReads runs one reader of each kind of statement: prepared, chunked,
// paged, light, qualified, and in a transaction.
func edgeTextReads(tb testing.TB, s *Store, ids []string) []edgeTextRead {
	tb.Helper()
	grouped := func(edges map[string][]*graph.Edge, err error) []*graph.Edge {
		require.NoError(tb, err)
		var out []*graph.Edge
		for _, id := range ids {
			out = append(out, edges[id]...)
		}
		return out
	}
	var out, in []*graph.Edge
	for _, id := range ids {
		out, in = append(out, s.GetOutEdges(id)...), append(in, s.GetInEdges(id)...)
	}
	var endpoints []graph.EdgeEndpoint
	for _, edge := range out {
		endpoints = append(endpoints, graph.EdgeEndpoint{From: edge.From, To: edge.To})
	}
	candidates, err := s.queryEdgeCandidatesSQL(edgeCandidatesEndpointQuery(1), endpoints[0].From, endpoints[0].To, s.viewGen)
	require.NoError(tb, err)
	calls, err := s.GetCallReferenceOutEdgesContext(tb.Context(), ids)
	bounded := func(read func(context.Context, []string, int) (map[string][]*graph.Edge, bool, error)) []*graph.Edge {
		edges, more, err := read(tb.Context(), ids, 100_000)
		require.False(tb, more)
		return grouped(edges, err)
	}
	impact, impactErr := s.ReadImpactEdges(tb.Context(), ids, graph.ImpactEdgeQuery{Limit: 100_000, ScanLimit: 200_000, WithMeta: true})
	require.NoError(tb, impactErr)
	paged := *s
	paged.analysisPaged = true
	scan, scanErr := s.BeginUnresolvedEdgeScan(tb.Context())
	require.NoError(tb, scanErr)
	page, pageErr := s.ReadUnresolvedEdgePage(tb.Context(), scan, 0, 1000, 1<<20)
	require.NoError(tb, pageErr)
	return []edgeTextRead{
		{"out", out}, {"in", in},
		{"small out", grouped(s.GetOutEdgesByNodeIDs(ids[:2]), nil)},
		{"small in", grouped(s.GetInEdgesByNodeIDs(ids[:2]), nil)},
		{"many out", grouped(s.GetOutEdgesByNodeIDs(ids), nil)},
		{"many in", grouped(s.GetInEdgesByNodeIDs(ids), nil)},
		{"kinds", grouped(s.GetInEdgesByNodeIDsKinds(ids, []graph.EdgeKind{graph.EdgeCalls}), nil)},
		{"kinds out", grouped(s.GetOutEdgesByNodeIDsKinds(ids, []graph.EdgeKind{graph.EdgeCalls, graph.EdgeReferences}), nil)},
		{"bounded out", bounded(s.GetOutEdgesByNodeIDsContext)},
		{"bounded in", bounded(s.GetInEdgesByNodeIDsContext)},
		{"bounded in with metadata", bounded(s.GetInEdgesByNodeIDsWithMetaContext)},
		{"one kind out", grouped(s.GetDataflowCallEdgesByCallerIDs(ids), nil)},
		{"with metadata", bounded(s.GetOutEdgesByNodeIDsWithMetadataContext)},
		{"extraction", bounded(s.ContractExtractionEdgesContext)},
		{"lsp in", s.LSPInEdgesByNodeIDsAndKinds(ids, []graph.EdgeKind{graph.EdgeCalls})},
		{"impact", grouped(impact.Rows, nil)},
		{"transaction", grouped(calls, err)},
		{"candidates", candidates},
		{"all", s.AllEdges()},
		{"light", s.AllEdgesLight()},
		{"paged light", paged.AllEdgesLight(graph.EdgeCalls)},
		{"paged", slices.Collect(paged.EdgesByKind(graph.EdgeCalls))},
		{"unresolved", slices.Collect(s.EdgesWithUnresolvedTarget())},
		{"unresolved page", page.Edges},
		{"external", slices.Collect(s.ExternalCallCandidateEdgesSeq())},
	}
}

// Every read returns the same edges whichever texts are in memory, for keys
// written before and after the load, and after rows were removed.
func TestEdgeTextCacheAnswersMatch(t *testing.T) {
	s := openEdgeTextStore(t)
	require.NoError(t, s.AddBatchChecked(nil, edgeTextEdges("first", 1500)))
	ids := []string{"stdlib::fmt::Println", "repo/first/file0.go::Func0", "bad\xff::Name"}
	for i := 1; i < 40; i++ {
		ids = append(ids, fmt.Sprintf("repo/first/file%d.go::Func%d", i*37/7, i*37), fmt.Sprintf("repo/second/file%d.go::Func%d", i*3/7, i*3))
	}
	loader := &s.edgeTextLoader
	var all int64
	check := func(stage string) {
		t.Helper()
		loader.loaded.Store(nil)
		want := edgeTextReads(t, s, ids)
		for _, limit := range []int64{0, 1, 9_000, 25_000, defaultEdgeTextBytes} {
			loader.loaded.Store(nil)
			require.NoError(t, s.loadEdgeTexts(t.Context(), limit))
			texts := loader.loaded.Load()
			require.Equal(t, limit < defaultEdgeTextBytes, texts.full, "limit %d", limit)
			all = texts.symbols.last
			for i, got := range edgeTextReads(t, s, ids) {
				require.NotEmpty(t, want[i].edges, got.name)
				require.Equal(t, want[i].edges, got.edges, "%s: %s with limit %d", stage, got.name, limit)
			}
		}
	}
	check("loaded")
	before := loader.loaded.Load()

	require.NoError(t, s.AddBatchChecked(nil, edgeTextEdges("second", 300)))
	loader.loaded.Store(nil)
	want := edgeTextReads(t, s, ids)
	loader.loaded.Store(before)
	require.Equal(t, want, edgeTextReads(t, s, ids), "keys after the last one in memory")

	require.NoError(t, s.loadEdgeTexts(t.Context(), defaultEdgeTextBytes))
	extended := loader.loaded.Load()
	require.Greater(t, extended.symbols.last, before.symbols.last)
	require.Same(t, before.symbols.chunks[0], extended.symbols.chunks[0], "a full chunk is not read again")
	require.Equal(t, want, edgeTextReads(t, s, ids), "extended")

	s.EvictFile("repo/first/file0.go")
	_, err := s.writerDB.Exec(`DELETE FROM edges WHERE file_key IN (SELECT key FROM edge_paths WHERE text LIKE 'repo/first/%');
DELETE FROM symbol_ids WHERE key <> 0 AND key NOT IN (SELECT from_key FROM edges UNION ALL SELECT to_key FROM edges);
DELETE FROM edge_paths WHERE key <> 0 AND key NOT IN (SELECT file_key FROM edges)`)
	require.NoError(t, err)
	loader.loaded.Store(nil)
	want = edgeTextReads(t, s, ids[1:])
	loader.loaded.Store(extended)
	require.Equal(t, want, edgeTextReads(t, s, ids[1:]), "after rows were removed")
	// A text that comes back has a new key.
	require.NoError(t, s.AddBatchChecked(nil, edgeTextEdges("first", 200)))
	require.Equal(t, edgeTextEdges("first", 200)[1].To, s.GetOutEdges("repo/first/file0.go::Func0")[0].To)
	loader.removed.Store(true)
	require.NoError(t, s.loadEdgeTexts(t.Context(), defaultEdgeTextBytes))
	require.Less(t, live(loader.loaded.Load()), live(extended), "removed texts leave memory")
	require.GreaterOrEqual(t, loader.loaded.Load().symbols.last, all)
	check("removed")
}

// Inside a cold bulk window the indexes of edges_by_to and edges_by_from are gone.
func TestEdgesOfIDsWithoutTheirIndex(t *testing.T) {
	s := openEdgeTextStore(t)
	require.NoError(t, s.AddBatchChecked(nil, edgeTextEdges("first", 300)))
	ids := []string{"stdlib::fmt::Println", "unresolved::first"}
	for i := range 40 {
		ids = append(ids, fmt.Sprintf("repo/first/file%d.go::Func%d", i, i*7))
	}
	kinds := []graph.EdgeKind{graph.EdgeCalls}
	read := func() []map[string][]*graph.Edge {
		in, more, err := s.GetInEdgesByNodeIDsContext(t.Context(), ids, 1000)
		require.NoError(t, err)
		require.False(t, more)
		return []map[string][]*graph.Edge{s.GetOutEdgesByNodeIDs(ids), s.GetInEdgesByNodeIDs(ids), s.GetOutEdgesByNodeIDsKinds(ids, kinds), s.GetInEdgesByNodeIDsKinds(ids, kinds), in}
	}
	want := read()
	_, err := s.writerDB.Exec(`DROP INDEX edges_by_to; DROP INDEX edges_by_from`)
	require.NoError(t, err)
	for i, got := range read() {
		require.NotEmpty(t, want[i])
		require.Len(t, got, len(want[i]))
		for id, edges := range got {
			require.ElementsMatch(t, want[i][id], edges, "read %d of %s", i, id)
		}
	}
}

func live(texts *edgeTextCache) (count int) {
	for key := range texts.symbols.last + 1 {
		if _, _, ok := texts.symbols.raw(key); ok {
			count++
		}
	}
	return count
}

// Queries load the texts once they have looked up enough of them, and again
// after enough lookups of later keys, but not when the limit keeps them out.
func TestEdgeTextCacheLoadsOnUse(t *testing.T) {
	s := openEdgeTextStore(t)
	loader := &s.edgeTextLoader
	require.NoError(t, s.AddBatchChecked(nil, edgeTextEdges("first", 3000)))
	s.GetOutEdges("repo/first/file0.go::Func0")
	require.Nil(t, loader.loaded.Load(), "a few reads load nothing")
	loaded := func(last int64) func() bool {
		return func() bool {
			s.AllEdges()
			texts := loader.loaded.Load()
			return texts != nil && texts.symbols.last > last
		}
	}
	require.Eventually(t, loaded(0), 10*time.Second, time.Millisecond)
	first := loader.loaded.Load()
	// The read that asked for this load can ask for another one before it ends,
	// and the end of a load sets lookups back to 0.
	require.Eventually(t, func() bool {
		lookups := loader.lookups.Load()
		s.AllEdges()
		return loader.lookups.Load() == lookups
	}, 10*time.Second, time.Millisecond, "every text is in memory")

	require.NoError(t, s.AddBatchChecked(nil, edgeTextEdges("second", 3000)))
	require.Eventually(t, loaded(first.symbols.last), 10*time.Second, time.Millisecond)

	// Without the worker no load that is still running replaces full. A read that
	// wants one leaves a request in wake.
	s.stopEdgeTextWorker()
	for len(loader.wake) > 0 {
		<-loader.wake
	}
	loader.lookups.Store(0)
	full := *loader.loaded.Load()
	full.full = true
	loader.loaded.Store(&full)
	require.NoError(t, s.AddBatchChecked(nil, edgeTextEdges("third", 3000)))
	for range 5 {
		s.AllEdges()
	}
	require.Greater(t, loader.lookups.Load(), int64(edgeTextLoadAfter))
	require.Empty(t, loader.wake, "no load for texts over the limit")
}

func TestEdgeTextCacheSetting(t *testing.T) {
	for value, want := range map[string]int64{"": defaultEdgeTextBytes, "x": defaultEdgeTextBytes, "-1": defaultEdgeTextBytes, "0": 0, " 128 ": 128 << 20} {
		t.Setenv("GORTEX_SQLITE_EDGE_TEXTS_MB", value)
		require.Equal(t, want, edgeTextBytes(), value)
	}
	t.Setenv("GORTEX_SQLITE_EDGE_TEXTS_MB", "0")
	s := openEdgeTextStore(t)
	require.NoError(t, s.AddBatchChecked(nil, edgeTextEdges("first", 3000)))
	require.NotEmpty(t, s.AllEdges())
	require.NotEmpty(t, s.AllEdges())
	require.Zero(t, s.edgeTextLoader.lookups.Load())
	require.Nil(t, s.edgeTextLoader.loaded.Load())
}

// A store that lost a text still answers: reads skip the edges that name it, and
// say so once.
func TestEdgesWithALostTextAreSkipped(t *testing.T) {
	var output bytes.Buffer
	prior := log.Writer()
	log.SetOutput(&output)
	t.Cleanup(func() { log.SetOutput(prior) })

	s := openEdgeTextStore(t)
	edges := edgeTextEdges("first", 60)
	require.NoError(t, s.AddBatchChecked(nil, edges))
	ids := []string{edges[0].From, "repo::unresolved::Name", "unresolved::first"}
	for _, edge := range edges {
		if !slices.Contains(ids, edge.From) {
			ids = append(ids, edge.From)
		}
	}
	const target, file = "repo::unresolved::Name", "repo/first/file4.go"
	want := edgeTextReads(t, s, ids)
	for i := range want {
		all := len(want[i].edges)
		want[i].edges = slices.DeleteFunc(want[i].edges, func(e *graph.Edge) bool { return e.To == target || e.FilePath == file })
		require.True(t, len(want[i].edges) < all || slices.Contains([]string{"small out", "candidates", "external"}, want[i].name), want[i].name)
	}
	requireRest := func() {
		t.Helper()
		for i, got := range edgeTextReads(t, s, ids) {
			require.ElementsMatch(t, want[i].edges, got.edges, got.name)
		}
	}
	_, err := s.writerDB.Exec(`DELETE FROM symbol_ids WHERE text = '` + target + `'; DELETE FROM edge_paths WHERE text = '` + file + `'`)
	require.NoError(t, err)

	requireRest()
	require.NoError(t, s.loadEdgeTexts(t.Context(), defaultEdgeTextBytes))
	requireRest()
	require.Equal(t, 1, strings.Count(output.String(), "damaged edges are skipped"))
}

// Queries that look the texts up themselves read a lost one as empty.
func TestQueriesReadALostTextAsEmpty(t *testing.T) {
	s := openEdgeTextStore(t)
	node := func(id string, kind graph.NodeKind, repo string) *graph.Node {
		return &graph.Node{ID: id, Kind: kind, Name: id, FilePath: repo + "/a.java", RepoPrefix: repo, Language: "java"}
	}
	const from, to, file = "repo/a.java::from", "repo/a.java::to", "repo/a.java"
	nodes := []*graph.Node{node(from, graph.KindMethod, "repo"), node(to, graph.KindMethod, "repo"), node("other/a.java::x", graph.KindMethod, "other")}
	kinds := []graph.EdgeKind{graph.EdgeCalls, graph.EdgeWrites, graph.EdgeImports, graph.EdgeImplements, graph.EdgeMemberOf, graph.EdgeTests, graph.EdgeAccessesField}
	nodes = append(nodes, node("repo/a.java::I", graph.KindInterface, "repo"))
	nodes[3].Meta = map[string]any{"methods": []string{"call"}}
	edges := []*graph.Edge{{From: "lost::a", To: nodes[3].ID, Kind: graph.EdgeImplements, FilePath: file, Line: 1000}}
	for i, kind := range kinds {
		for j, e := range []graph.Edge{
			{From: "lost::a", To: to, FilePath: file},
			{From: from, To: "lost::b", FilePath: file},
			{From: from, To: to, FilePath: "lost.java"},
			{From: from, To: "other/a.java::x", FilePath: "lost.java"},
			{From: from, To: "unresolved::*.call", FilePath: "lost.java"},
			{From: "lost::a", To: "unresolved::*.call", FilePath: file},
		} {
			e.Kind, e.Line = kind, i*10+j
			if kind == graph.EdgeCalls {
				e.Meta = map[string]any{"recv_field": "f", "recv_self": true}
			}
			edges = append(edges, &e)
		}
	}
	require.NoError(t, s.AddBatchChecked(nodes, edges))
	_, err := s.writerDB.Exec(`DELETE FROM symbol_ids WHERE text LIKE 'lost::%'; DELETE FROM edge_paths WHERE text = 'lost.java'`)
	require.NoError(t, err)

	ctx, ids := t.Context(), []string{from, to}
	for name, read := range map[string]func() (int, error){
		"ancestors": func() (int, error) { rows, err := s.CallAncestorsContext(ctx, ids); return len(rows), err },
		"crossings": func() (int, error) {
			return len(s.CommunityCrossingsByKind(kinds, map[string]string{from: "1", to: "2"})), nil
		},
		"endpoints from": func() (int, error) { return len(s.EdgeEndpointsFrom(ids, nil)), nil },
		"endpoints at":   func() (int, error) { return len(s.EdgeEndpointsRecordedAt([]string{file})), nil },
		"paths":          func() (int, error) { return len(s.OutEdgePathsFrom(ids)[from]), nil },
		"bounded sources": func() (int, error) {
			p, err := s.FindIncomingSourcesBounded(ctx, ids, graph.EdgeCalls, 10)
			return len(p.Sources), err
		},
		"source candidates": func() (int, error) {
			rows, err := s.ReadIncomingSourceCandidates(ctx, ids, graph.EdgeCalls)
			return len(rows), err
		},
		"incoming":           func() (int, error) { return len(s.GetInEdgeIdentitiesByNodeIDs(ids)), nil },
		"incoming by kind":   func() (int, error) { return len(s.InEdgeCountsByKind(kinds)), nil },
		"implements":         func() (int, error) { return len(s.IfaceImplementsRows()), nil },
		"implements in repo": func() (int, error) { return len(s.IfaceImplementsRowsInRepos(nil)), nil },
		"members":            func() (int, error) { return len(s.MemberMethodsByType()), nil },
		"cross repo":         func() (int, error) { return len(s.CrossRepoCandidates(kinds)), nil },
		"import adjacency": func() (int, error) {
			rows, err := s.db.Query(importAdjacencyProjectionSQL, `["`+file+`"]`, graph.EdgeImports, 0, graph.EdgeImports, 0, graph.EdgeImports, 0)
			if err != nil {
				return 0, err
			}
			defer rows.Close()
			read := 0
			for ; rows.Next(); read++ {
				var path, target string
				var malformed bool
				if err := rows.Scan(&path, &target, &malformed); err != nil {
					return 0, err
				}
			}
			return read, rows.Err()
		},
		"census": func() (read int, _ error) {
			for range s.FrameworkCensusEdgesSeq(kinds...) {
				read++
			}
			return read, nil
		},
		"export": func() (read int, _ error) {
			err := s.ReadScopedGraphExport(ctx, []string{"repo"}, func(*graph.Node) bool { return true }, func(*graph.Edge) bool { read++; return true })
			return read, err
		},
		"preview": func() (read int, _ error) {
			err := s.ReadGraphPreviewTop(ctx, graph.PreviewScope{}, true, 10, 0, func(int, int) {}, func(graph.Node, int) { read++ }, func(string, string, int) {})
			return read, err
		},
		"batches": func() (read int, _ error) {
			s.ScanEdgesByKindsBatched(kinds, 10, func(page []*graph.Edge) bool { read += len(page); return true })
			return read, nil
		},
		"mutation calls": func() (read int, _ error) {
			s.ScanReceiverMutationCalls(10, func(page []graph.ReceiverMutationCall) bool { read += len(page); return true })
			return read, nil
		},
		"mutation writes": func() (read int, _ error) {
			s.ScanReceiverMutationWrites(10, func(page []graph.ReceiverMutationWrite) bool { read += len(page); return true })
			return read, nil
		},
		"capabilities": func() (read int, _ error) {
			s.ScanRepoCapabilityEdges(nil, 10, func(page []graph.RepoCapabilityEdge) bool { read += len(page); return true })
			return read, nil
		},
		"test calls": func() (read int, _ error) {
			s.ScanTestCallProjections(ids, 10, 10, func(page []graph.TestEdgeProjection) bool { read += len(page); return true })
			return read, nil
		},
		"test edges": func() (read int, _ error) {
			s.ScanTestEdgeProjections(kinds, 10, func(page []graph.TestEdgeProjection) bool { read += len(page); return true })
			return read, nil
		},
		"unresolved": func() (read int, _ error) {
			s.ScanUnresolvedEdgeIdentitiesBatched(kinds, 10, func(page []graph.EdgeIdentity) bool { read += len(page); return true })
			return read, nil
		},
		"override dispatch": func() (read int, _ error) {
			s.ScanOverrideDispatchCalls(nil, 10, func(page []graph.OverrideDispatchCall) bool { read += len(page); return true })
			return read, nil
		},
	} {
		t.Run(name, func(t *testing.T) {
			read, err := read()
			require.NoError(t, err)
			require.Positive(t, read)
		})
	}

	// Indexing the file and the repository again removes the damaged rows whose
	// source is known. The others stay as long as their generation.
	_, err = s.ReplaceFiles(FileReplacement{Paths: []string{file, "lost.java"}, Nodes: nodes[:2], Edges: []*graph.Edge{{From: from, To: to, Kind: graph.EdgeCalls, FilePath: file, Line: 1}}})
	require.NoError(t, err)
	_, _, err = s.EvictRepoForShadowReplacement(ctx, "repo", nil)
	require.NoError(t, err)
	var left, lostSource int
	require.NoError(t, s.db.QueryRow(`SELECT COUNT(*), COUNT(*) FILTER (WHERE `+edgeFromText+` = '') FROM edges`).Scan(&left, &lostSource))
	require.Equal(t, lostSource, left)
}

// A text the writer did not collect must not become the empty one.
func TestEdgeKeysNeedEveryText(t *testing.T) {
	collected := &graph.Edge{From: "a", To: "b", FilePath: "a.go"}
	keys := testEdgeKeys([]*graph.Edge{collected, {}})
	got, err := keys.of(collected)
	require.NoError(t, err)
	require.Equal(t, edgeIdentityKeys{from: 1, to: 2, file: 1}, got)
	empty, err := keys.of(&graph.Edge{})
	require.NoError(t, err)
	require.Zero(t, empty)

	var buffers jsonbIngestBuffers
	for _, edge := range []*graph.Edge{{From: "x", To: "b", FilePath: "a.go"}, {From: "a", To: "x", FilePath: "a.go"}, {From: "a", To: "b", FilePath: "x.go"}} {
		_, err := appendEdgeInsertArgs(nil, 0, edge, keys)
		require.ErrorContains(t, err, "has no key")
		_, _, _, _, err = nextJSONBEdgePayloadContext(t.Context(), &buffers, 0, []*graph.Edge{edge}, keys, 0)
		require.ErrorContains(t, err, "has no key")
	}

	texts := newEdgeTexts()
	texts.add("a", "b", "a.go") // and not read from the store
	_, err = edgeKeys{symbols: texts.symbols.keys, paths: texts.paths.keys}.of(collected)
	require.ErrorContains(t, err, "has no key")
}

// The rewritten column lists keep the shape the reader scans.
func TestEdgeTextCacheColumns(t *testing.T) {
	for _, cols := range []string{lookupEdgeCols, lookupQualifiedEdgeCols} {
		require.Equal(t, 3, strings.Count(lookUpLaterKeys(cols, "5", "7"), "CASE WHEN"))
		require.Equal(t, 1, strings.Count(lookUpLaterKeys(cols, "5", "7"), "file_key > 7 "))
	}
	require.Equal(t, 4, strings.Count(boundEdgeSQL(baseAllEdgesSQL), "?1")+strings.Count(boundEdgeSQL(baseAllEdgesSQL), "?2")+1)
}

// requireLoadedTexts compares every edge read with the loaded texts with the same
// edge read from the store.
func requireLoadedTexts(t *testing.T, s *Store, msgAndArgs ...any) {
	t.Helper()
	loader := &s.edgeTextLoader
	texts := loader.loaded.Load()
	got := s.AllEdges()
	loader.loaded.Store(nil)
	want := s.AllEdges()
	loader.loaded.Store(texts)
	require.Equal(t, want, got, msgAndArgs...)
}

// Texts that grow past the limit leave memory whole: a node id never outlives the
// path it starts with, and what stays keeps to the limit.
func TestEdgeTextCacheGrowsToItsLimit(t *testing.T) {
	t.Setenv("GORTEX_SQLITE_EDGE_TEXTS_MB", "0") // only this test loads
	s := openEdgeTextStore(t)
	loader := &s.edgeTextLoader
	var limits []int64
	for limit := int64(16 << 10); limit <= 1<<20; limit = limit * 5 / 4 {
		limits = append(limits, limit)
	}
	loaded := make([]*edgeTextCache, len(limits))
	for step := range 12 {
		var edges []*graph.Edge
		for i := range 70 {
			file := fmt.Sprintf("repo/%s/step%d/file%d.go", strings.Repeat("d", 200), step, i)
			for symbol := range 3 {
				edges = append(edges, &graph.Edge{From: fmt.Sprintf("%s::F%d", file, symbol), To: file + "::F0", Kind: graph.EdgeCalls, FilePath: file, Line: symbol})
			}
		}
		require.NoError(t, s.AddBatchChecked(nil, edges))
		for i, limit := range limits {
			if loaded[i] == nil {
				loaded[i] = noEdgeTextCache
			}
			texts, err := loaded[i].load(t.Context(), s.backgroundDB, limit, false)
			require.NoError(t, err)
			var used int64
			for _, chunk := range append(texts.paths.chunks[:len(texts.paths.chunks):len(texts.paths.chunks)], texts.symbols.chunks...) {
				used += chunk.bytes()
			}
			require.LessOrEqual(t, used, limit, "step %d", step)
			loaded[i] = texts
			loader.loaded.Store(texts)
			requireLoadedTexts(t, s, "step %d, limit %d", step, limit)
		}
	}
	require.True(t, loaded[0].full)
	require.False(t, loaded[len(loaded)-1].full)
}
