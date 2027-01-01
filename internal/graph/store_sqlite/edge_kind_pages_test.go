package store_sqlite

import (
	"fmt"
	"iter"
	"slices"
	"strings"
	"sync"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/zzet/gortex/internal/graph"
)

const edgeKindPagesDerived = 7

// edgeKindPagesFixture writes 20 calls edges (with metadata the census reads)
// and 5 references edges into the base generation, and 4 calls edges into a
// derived generation, then pages by 3 rows.
func edgeKindPagesFixture(t *testing.T) *Store {
	t.Helper()
	s := openEdgeScanStore(t)
	var base []*graph.Edge
	for i := range 20 {
		base = append(base, &graph.Edge{From: fmt.Sprintf("repo/a.go::f%02d", i), To: fmt.Sprintf("repo/b.go::g%02d", i),
			Kind: graph.EdgeCalls, FilePath: "repo/a.go", Line: i + 1, Meta: map[string]any{"via": fmt.Sprintf("v%d", i)}})
	}
	for i := range 5 {
		base = append(base, &graph.Edge{From: fmt.Sprintf("repo/a.go::f%02d", i), To: "repo/c.go::T",
			Kind: graph.EdgeReferences, FilePath: "repo/a.go", Line: 100 + i})
	}
	require.NoError(t, s.AddBatchChecked(nil, base))
	var derived []*graph.Edge
	for i := range 4 {
		derived = append(derived, &graph.Edge{From: fmt.Sprintf("wt/a.go::d%d", i), To: "wt/b.go::e",
			Kind: graph.EdgeCalls, FilePath: "wt/a.go", Line: i + 1})
	}
	require.NoError(t, s.AtGeneration(edgeKindPagesDerived).AddBatchChecked(nil, derived))
	previous := analysisProjectionPageSize
	analysisProjectionPageSize = 3
	t.Cleanup(func() { analysisProjectionPageSize = previous })
	return s
}

type edgeKindReader struct {
	name string
	read func(h *Store, each func(from string)) // each runs inside the reader's yield
}

func edgeKindReaders() []edgeKindReader {
	edges := func(seq iter.Seq[*graph.Edge], each func(string)) {
		for e := range seq {
			each(e.From)
		}
	}
	return []edgeKindReader{
		{"EdgesByKind", func(h *Store, each func(string)) { edges(h.EdgesByKind(graph.EdgeCalls), each) }},
		{"EdgesLightSeq", func(h *Store, each func(string)) { edges(h.EdgesLightSeq(graph.EdgeCalls), each) }},
		{"AllEdgesLight", func(h *Store, each func(string)) {
			for _, e := range h.AllEdgesLight(graph.EdgeCalls) {
				each(e.From)
			}
		}},
		{"FrameworkCensusEdgesSeq", func(h *Store, each func(string)) {
			for e := range h.FrameworkCensusEdgesSeq(graph.EdgeCalls) {
				each(e.From)
			}
		}},
	}
}

func edgeKindPagesWant(h *Store) []string {
	var want []string
	if h.viewGen == edgeKindPagesDerived {
		for i := range 4 {
			want = append(want, fmt.Sprintf("wt/a.go::d%d", i))
		}
		return want
	}
	for i := range 20 {
		want = append(want, fmt.Sprintf("repo/a.go::f%02d", i))
	}
	return want
}

// Every analysis-paged reader closes its page's cursor before yielding, reads
// every row of the kind and nothing of another kind or generation.
func TestEdgeKindReadersReleaseReadConnectionBeforeYield(t *testing.T) {
	s := edgeKindPagesFixture(t)
	for _, h := range []*Store{s.BindAnalysisPages().(*Store), s.AtGeneration(edgeKindPagesDerived).BindAnalysisPages().(*Store)} {
		for _, reader := range edgeKindReaders() {
			t.Run(fmt.Sprintf("gen%d/%s", h.viewGen, reader.name), func(t *testing.T) {
				var got []string
				reader.read(h, func(from string) {
					if reader.name != "AllEdgesLight" {
						require.Equal(t, 0, s.db.Stats().InUse, "a read connection is held while yielding")
					}
					got = append(got, from)
				})
				require.Equal(t, edgeKindPagesWant(h), got, "rows in id order")
			})
		}
	}
}

// Default (non-BindAnalysisPages) readers keep single-statement snapshot
// semantics: deleting and re-inserting an unread edge during iteration does
// not drop it from the caller's view.
func TestDefaultEdgeKindReadersKeepSingleSnapshot(t *testing.T) {
	for _, reader := range edgeKindReaders() {
		if reader.name != "EdgesLightSeq" && reader.name != "FrameworkCensusEdgesSeq" {
			continue
		}
		t.Run(reader.name, func(t *testing.T) {
			s := edgeKindPagesFixture(t)
			var got []string
			reader.read(s, func(from string) {
				if len(got) == 0 {
					var wg sync.WaitGroup
					wg.Add(1)
					go func() {
						defer wg.Done()
						// Rewrite a later edge (f19) while the default cursor is open.
						for _, edge := range s.GetOutEdges("repo/a.go::f19") {
							if edge.Kind == graph.EdgeCalls {
								s.RemoveEdge(edge.From, edge.To, edge.Kind)
								s.AddEdge(edge)
							}
						}
					}()
					wg.Wait()
				}
				got = append(got, from)
			})
			require.Equal(t, edgeKindPagesWant(s), got, "default reader lost a row rewritten mid-scan")
		})
	}
}

// With edges_by_kind or edges_by_generation dropped before the call, or between
// two pages (as a cold bulk window does), every reader returns the same rows and
// none panics.
func TestEdgeKindReadersSurviveAMissingIndex(t *testing.T) {
	s := edgeKindPagesFixture(t)
	restore := map[string]string{
		edgesByKindIndexName:       `CREATE INDEX IF NOT EXISTS edges_by_kind ON edges(view_gen, kind)`,
		edgesByGenerationIndexName: edgesByGenerationIndexDDL,
	}
	drop := func(t *testing.T, name string) {
		t.Helper()
		_, err := s.writerDB.Exec(`DROP INDEX IF EXISTS ` + name)
		require.NoError(t, err)
	}
	for _, index := range []string{edgesByKindIndexName, edgesByGenerationIndexName} {
		for _, when := range []string{"before_the_call", "between_pages"} {
			for _, h := range []*Store{
				s, s.AtGeneration(edgeKindPagesDerived),
				s.BindAnalysisPages().(*Store), s.AtGeneration(edgeKindPagesDerived).BindAnalysisPages().(*Store),
			} {
				for _, reader := range edgeKindReaders() {
					mode := "default"
					if h.analysisPaged {
						mode = "paged"
					}
					if when == "between_pages" && !h.analysisPaged {
						continue
					}
					t.Run(fmt.Sprintf("%s/%s/%s/gen%d/%s", index, when, mode, h.viewGen, reader.name), func(t *testing.T) {
						t.Cleanup(func() {
							_, err := s.writerDB.Exec(restore[index])
							require.NoError(t, err)
						})
						if when == "before_the_call" {
							drop(t, index)
						}
						var got []string
						require.NotPanics(t, func() {
							reader.read(h, func(from string) {
								if when == "between_pages" && len(got) == 0 && reader.name != "AllEdgesLight" {
									drop(t, index)
								}
								got = append(got, from)
							})
						})
						require.Equal(t, edgeKindPagesWant(h), got)
					})
				}
			}
		}
	}
}

// AllEdgesLight cannot be stopped between pages, so the drop happens in the
// page scan itself: a page that finds its index gone is read again without it.
func TestEdgeKindPageRereadsWhenItsIndexIsGone(t *testing.T) {
	s := edgeKindPagesFixture(t)
	for _, h := range []*Store{s, s.AtGeneration(edgeKindPagesDerived)} {
		pages, ok := h.newEdgeKindPages()
		require.True(t, ok)
		_, err := s.writerDB.Exec(`DROP INDEX ` + edgesByKindIndexName)
		require.NoError(t, err)
		var got []string
		_, read, err := pages.page(graph.EdgeCalls, edgeColsLight, 0, func(read *edgeReader, row *analysisEdgePageScanner) error {
			e, err := read.scanLight(row)
			if e != nil {
				got = append(got, e.From)
			}
			return err
		})
		require.NoError(t, err)
		require.Equal(t, 3, read)
		require.Equal(t, edgeKindPagesWant(h)[:3], got)
		_, err = s.writerDB.Exec(`CREATE INDEX IF NOT EXISTS edges_by_kind ON edges(view_gen, kind)`)
		require.NoError(t, err)
	}
}

// An edge rewritten by delete and insert after it was yielded comes back with
// a larger id; on a BindAnalysisPages handle the call's high-water mark keeps
// it from being yielded twice.
func TestEdgeKindReadersYieldARewrittenEdgeOnce(t *testing.T) {
	for _, reader := range edgeKindReaders() {
		if reader.name == "AllEdgesLight" {
			continue // returns a slice; nothing runs between its pages
		}
		t.Run(reader.name, func(t *testing.T) {
			s := edgeKindPagesFixture(t)
			paged := s.BindAnalysisPages().(*Store)
			var got []string
			reader.read(paged, func(from string) {
				if len(got) == 0 {
					var wg sync.WaitGroup
					wg.Add(1)
					go func() { // a concurrent writer re-indexing the file
						defer wg.Done()
						e := s.GetOutEdges(from)
						for _, edge := range e {
							if edge.Kind == graph.EdgeCalls {
								s.RemoveEdge(edge.From, edge.To, edge.Kind)
								s.AddEdge(edge)
							}
						}
					}()
					wg.Wait()
				}
				got = append(got, from)
			})
			require.Equal(t, edgeKindPagesWant(s), got)
		})
	}
}

// Plan lock: every statement each reader issues, planned under each statistics
// state, seeks its generation and kind in edges_by_kind, in id order without a
// sort. With the index gone the read never scans the table.
func TestEdgeKindReaderPlansLocked(t *testing.T) {
	s := edgeKindPagesFixture(t)
	_, _, _ = keyListGraph(t, s, 200)
	statements := func(h *Store, reader edgeKindReader) []string {
		var mu sync.Mutex
		var qs []string
		readStatementObserver = func(q string) {
			if strings.Contains(q, " kind = ? AND id > ?") {
				mu.Lock()
				qs = append(qs, q)
				mu.Unlock()
			}
		}
		defer func() { readStatementObserver = nil }()
		reader.read(h, func(string) {})
		return slices.Compact(qs)
	}
	const want = "USING INDEX edges_by_kind (view_gen=? AND kind=? AND rowid>? AND rowid<?)"
	for _, state := range keyListStatsStates(func(t *testing.T, s *Store) {
		_, err := s.writerDB.Exec("ANALYZE")
		require.NoError(t, err)
	}) {
		t.Run(state.name, func(t *testing.T) {
			state.apply(t, s)
			for _, h := range []*Store{s.BindAnalysisPages().(*Store), s.AtGeneration(edgeKindPagesDerived).BindAnalysisPages().(*Store)} {
				for _, reader := range edgeKindReaders() {
					if reader.name == "EdgesLightSeq" {
						// BindAnalysisPages routes EdgesLightSeq through edgesLightSeqPages
						// (covered by analysis_projection_pages_test.go).
						continue
					}
					used := statements(h, reader)
					require.NotEmpty(t, used, "%s gen%d issued no page statement", reader.name, h.viewGen)
					for _, q := range used {
						plan := planOfUnbound(t, s, q)
						require.Contains(t, plan, want, "%s gen%d: %s", reader.name, h.viewGen, plan)
						require.NotContains(t, plan, "TEMP B-TREE", "%s gen%d: %s", reader.name, h.viewGen, plan)
					}
				}
			}
		})
	}
	_, err := s.writerDB.Exec(`DROP INDEX ` + edgesByKindIndexName)
	require.NoError(t, err)
	recycleStatsReadPool(s.db, s.writerDB)
	plan := planOfUnbound(t, s, edgeIndexHint.ReplaceAllString(edgeKindPageSQL(edgeColsLight), ""))
	require.NotContains(t, plan, "SCAN edges", "without %s: %s", edgesByKindIndexName, plan)
}
