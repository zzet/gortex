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
		{"EdgesByKindKindFirst", func(h *Store, each func(string)) { edges(h.EdgesByKindKindFirst(graph.EdgeCalls), each) }},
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

// No reader names a missing index: with edges_by_kind or edges_by_generation
// dropped before the call, or dropped between two pages (as a cold bulk window
// does), every reader returns the same rows and none panics.
func TestEdgeKindReadersSurviveAMissingIndex(t *testing.T) {
	s := edgeKindPagesFixture(t)
	restore := map[string]string{
		edgesByKindIndexName:       `CREATE INDEX IF NOT EXISTS edges_by_kind ON edges(kind)`,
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
						named := 0
						if when == "before_the_call" {
							drop(t, index)
							// A probed-missing index is never named, not even
							// in a statement that then fails and is re-read.
							readStatementObserver = func(q string) {
								if strings.Contains(q, "INDEXED BY "+index) {
									named++
								}
							}
							t.Cleanup(func() { readStatementObserver = nil })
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
						readStatementObserver = nil
						require.Equal(t, edgeKindPagesWant(h), got)
						require.Zero(t, named, "a statement named the missing index %s", index)
					})
				}
			}
		}
	}
}

// AllEdgesLight cannot be stopped between pages, so the drop happens in the
// page scan itself: a page that finds its index gone is read again unhinted.
func TestEdgeKindPageRereadsUnhintedWhenItsIndexIsGone(t *testing.T) {
	s := edgeKindPagesFixture(t)
	for _, h := range []*Store{s, s.AtGeneration(edgeKindPagesDerived)} {
		pages, ok := h.newEdgeKindPages(false)
		require.True(t, ok)
		require.NotEmpty(t, pages.hint)
		_, err := s.writerDB.Exec(`DROP INDEX ` + pages.hint)
		require.NoError(t, err)
		var got []string
		_, read, err := pages.page(graph.EdgeCalls, edgeColsLight, 0, func(row *analysisEdgePageScanner) error {
			e, err := h.scanEdgeLight(row)
			if e != nil {
				got = append(got, e.From)
			}
			return err
		})
		require.NoError(t, err)
		require.Equal(t, 3, read)
		require.Empty(t, pages.hint, "the rest of the call reads unhinted")
		require.Equal(t, edgeKindPagesWant(h)[:3], got)
		_, err = s.writerDB.Exec(`CREATE INDEX IF NOT EXISTS edges_by_kind ON edges(kind)`)
		require.NoError(t, err)
		_, err = s.writerDB.Exec(edgesByGenerationIndexDDL)
		require.NoError(t, err)
	}
}

// edges_by_kind_generation dropped under a reader that has its presence
// cached (dropped before the call without the cache cleared, or between two
// pages): the page that finds it gone forgets it and is read through the
// plan the call has without it, with the same rows.
func TestEdgeKindReadersFallBackWhenTheKindGenerationIndexIsGone(t *testing.T) {
	s := edgeKindPagesFixture(t)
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
				if when == "between_pages" && (!h.analysisPaged || reader.name == "EdgesLightSeq") {
					continue
				}
				t.Run(fmt.Sprintf("%s/%s/gen%d/%s", when, mode, h.viewGen, reader.name), func(t *testing.T) {
					_, err := s.writerDB.Exec(edgesByKindGenerationIndexDDL)
					require.NoError(t, err)
					require.True(t, s.kindGenerationIndexPresent())
					drop := func() {
						_, err := s.writerDB.Exec(`DROP INDEX ` + edgesByKindGenerationIndexName)
						require.NoError(t, err)
					}
					if when == "before_the_call" {
						drop()
					}
					var got []string
					require.NotPanics(t, func() {
						reader.read(h, func(from string) {
							if when == "between_pages" && len(got) == 0 && reader.name != "AllEdgesLight" {
								drop()
							}
							got = append(got, from)
						})
					})
					require.Equal(t, edgeKindPagesWant(h), got)
					if (when == "before_the_call" && !(h.analysisPaged && reader.name == "EdgesLightSeq")) || (when == "between_pages" && reader.name != "AllEdgesLight") {
						require.Equal(t, lazyIndexUnknown, s.kindGenerationIndex.Load(), "the reader did not forget the dropped index")
					}
					s.forgetKindGenerationIndex()
				})
			}
		}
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
// state, reads the kind through edges_by_kind on the base generation and the
// generation's own rows through edges_by_generation on a derived generation
// (EdgesByKindKindFirst and the census read kind first there too), in id
// order without a sort. Once edges_by_kind_generation exists every reader on
// every generation seeks (kind, view_gen) through it instead. With the index
// gone the read falls back to the planner and still never sorts or scans the
// table.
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
	for _, kindGeneration := range []bool{false, true} {
		if kindGeneration {
			_, err := s.writerDB.Exec(edgesByKindGenerationIndexDDL)
			require.NoError(t, err)
		}
		for _, state := range keyListStatsStates(func(t *testing.T, s *Store) {
			_, err := s.writerDB.Exec("ANALYZE")
			require.NoError(t, err)
		}) {
			t.Run(fmt.Sprintf("kind_generation_index=%v/%s", kindGeneration, state.name), func(t *testing.T) {
				state.apply(t, s)
				for _, h := range []*Store{s.BindAnalysisPages().(*Store), s.AtGeneration(edgeKindPagesDerived).BindAnalysisPages().(*Store)} {
					for _, reader := range edgeKindReaders() {
						if reader.name == "EdgesLightSeq" {
							// BindAnalysisPages routes EdgesLightSeq through edgesLightSeqPages
							// (covered by analysis_projection_pages_test.go).
							continue
						}
						want := "USING INDEX edges_by_kind (kind=? AND rowid>? AND rowid<?)"
						switch {
						case kindGeneration:
							want = "USING INDEX edges_by_kind_generation (kind=? AND view_gen=? AND rowid>? AND rowid<?)"
						case h.viewGen != baseViewGeneration && reader.name != "EdgesByKindKindFirst" && reader.name != "FrameworkCensusEdgesSeq":
							want = "USING INDEX edges_by_generation (view_gen=? AND id>? AND id<?)"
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
	}
	_, err := s.writerDB.Exec(`DROP INDEX ` + edgesByKindGenerationIndexName)
	require.NoError(t, err)
	s.forgetKindGenerationIndex()
	for _, c := range []struct {
		index, want     string
		generationFirst bool
	}{
		{edgesByKindIndexName, "USING INTEGER PRIMARY KEY (rowid>? AND rowid<?)", false},
		{edgesByGenerationIndexName, "", true},
	} {
		_, err = s.writerDB.Exec(`DROP INDEX ` + c.index)
		require.NoError(t, err)
		recycleStatsReadPool(s.db, s.writerDB)
		plan := planOfUnbound(t, s, edgeKindPageSQL(edgeColsLight, "", c.generationFirst))
		require.Contains(t, plan, c.want, "without %s: %s", c.index, plan)
		require.NotContains(t, plan, "SCAN edges", "without %s: %s", c.index, plan)
		_, err = s.writerDB.Exec(map[string]string{
			edgesByKindIndexName:       `CREATE INDEX IF NOT EXISTS edges_by_kind ON edges(kind)`,
			edgesByGenerationIndexName: edgesByGenerationIndexDDL,
		}[c.index])
		require.NoError(t, err)
	}
}
