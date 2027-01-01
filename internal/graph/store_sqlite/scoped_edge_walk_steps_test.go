package store_sqlite

import (
	"context"
	"fmt"
	"path/filepath"
	"sync/atomic"
	"testing"
	"unsafe"

	"modernc.org/libc"
	sqlite3 "modernc.org/sqlite/lib"

	"github.com/zzet/gortex/internal/graph"
)

// vmStepTotal sums SQLITE_STMTSTATUS_VM_STEP over every statement a traced
// connection finishes.
var vmStepTotal atomic.Int64

// vmStepTrace is an sqlite3_trace_v2 callback. SQLITE_TRACE_PROFILE fires
// once per statement run, when it finishes or is reset, with the statement
// as its third argument.
var vmStepTrace = func(tls *libc.TLS, mask uint32, _, stmt, _ uintptr) int32 {
	if mask == sqlite3.SQLITE_TRACE_PROFILE {
		vmStepTotal.Add(int64(sqlite3.Xsqlite3_stmt_status(tls, stmt, sqlite3.SQLITE_STMTSTATUS_VM_STEP, 1)))
	}
	return 0
}

// traceReaderVMSteps narrows the store's reader pool to one connection and
// traces it. The returned function reports the VM steps since its last call.
// Tests that use it must not run in parallel with each other.
func traceReaderVMSteps(t *testing.T, s *Store) func() int64 {
	t.Helper()
	s.stopCheckpointLoop()
	s.stopMaintenanceLane()
	s.db.SetMaxOpenConns(1)
	s.db.SetMaxIdleConns(1)
	setTrace := func(mask uint32, fn uintptr) {
		conn, err := s.db.Conn(context.Background())
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = conn.Close() }()
		if err := conn.Raw(func(dc any) error {
			if g, ok := dc.(*gatedConn); ok {
				dc = g.inner
			}
			db, tls, ok := driverConnHandles(dc)
			if !ok {
				return fmt.Errorf("no sqlite handle on %T", dc)
			}
			if rc := sqlite3.Xsqlite3_trace_v2(tls, db, mask, fn, 0); rc != sqlite3.SQLITE_OK {
				return fmt.Errorf("trace_v2 rc=%d", rc)
			}
			return nil
		}); err != nil {
			t.Fatal(err)
		}
	}
	setTrace(sqlite3.SQLITE_TRACE_PROFILE, *(*uintptr)(unsafe.Pointer(&struct {
		f func(*libc.TLS, uint32, uintptr, uintptr, uintptr) int32
	}{vmStepTrace})))
	t.Cleanup(func() { setTrace(0, 0) })
	vmStepTotal.Store(0)
	return func() int64 { return vmStepTotal.Swap(0) }
}

// A repository walk of one kind reads that kind's edges in its own generation
// and nothing else: neither the first page nor the whole walk gets dearer
// because the store holds other kinds, or other generations of the same kind.
func TestScopedEdgeRepositoryWalkReadsOnlyItsKindAndGeneration(t *testing.T) {
	const own = 3 * scopedProjectionPage
	nodes := []*graph.Node{
		{ID: "a", Name: "a", Kind: graph.KindFunction, FilePath: "pkg/a.go", Language: "go", RepoPrefix: "repo"},
		{ID: "b", Name: "b", Kind: graph.KindFunction, FilePath: "pkg/b.go", Language: "go", RepoPrefix: "repo"},
	}
	add := func(t *testing.T, s *Store, kind graph.EdgeKind, n, line int) {
		t.Helper()
		edges := make([]*graph.Edge, 0, n)
		for i := range n {
			from, to := nodes[i%2], nodes[(i+1)%2]
			edges = append(edges, &graph.Edge{From: from.ID, To: to.ID, Kind: kind, FilePath: from.FilePath, Line: line + i})
		}
		if err := s.AddBatchChecked(nodes, edges); err != nil {
			t.Fatal(err)
		}
	}
	walk := func(t *testing.T, noise func(s *Store)) (first, whole int64) {
		t.Helper()
		s, err := Open(filepath.Join(t.TempDir(), "walk.sqlite"))
		if err != nil {
			t.Fatalf("open store: %v", err)
		}
		t.Cleanup(func() { _ = s.Close() })
		add(t, s, graph.EdgeCalls, own/2, 0)
		if noise != nil {
			noise(s)
		}
		add(t, s, graph.EdgeCalls, own/2, own/2)
		if _, err := s.writerDB.Exec(`ANALYZE`); err != nil {
			t.Fatalf("analyze: %v", err)
		}

		steps := traceReaderVMSteps(t, s)
		for range s.EdgesInScopeSeq([]string{"repo"}, nil, graph.EdgeCalls) {
			break
		}
		first = steps()
		next := 0
		for row := range s.EdgesInScopeSeq([]string{"repo"}, nil, graph.EdgeCalls) {
			if row.Edge.Line != next {
				t.Fatalf("line %d where %d belongs: the walk is not in id order", row.Edge.Line, next)
			}
			next++
		}
		if next != own {
			t.Fatalf("walk returned %d edges, want %d", next, own)
		}
		return first, steps()
	}
	first, whole := walk(t, nil)
	if first > whole/2 {
		t.Errorf("the first row cost %d of the whole walk's %d VM steps", first, whole)
	}
	for name, noise := range map[string]func(s *Store){
		"other_kind":       func(s *Store) { add(t, s, graph.EdgeReads, 20000, 0) },
		"other_generation": func(s *Store) { add(t, s.AtGeneration(1), graph.EdgeCalls, 20000, 0) },
	} {
		t.Run(name, func(t *testing.T) {
			noisyFirst, noisyWhole := walk(t, noise)
			t.Logf("first row %d VM steps (alone %d), whole walk %d (alone %d)", noisyFirst, first, noisyWhole, whole)
			if noisyFirst > first+first/10 || noisyWhole > whole+whole/10 {
				t.Errorf("unrelated edges raised the walk from %d/%d to %d/%d VM steps", first, whole, noisyFirst, noisyWhole)
			}
		})
	}
}
