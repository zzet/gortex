package store_sqlite

import (
	"context"
	"database/sql"
	"fmt"
	"strings"
	"testing"

	"github.com/zzet/gortex/internal/graph"
)

// writeFileHistoryFixture writes one file's edges into several generations
// (a file with a long history, as on the live store) plus other files.
func writeFileHistoryFixture(t *testing.T, s *Store) []int64 {
	t.Helper()
	generations := []int64{0, 3, 4, 5, 6}
	for _, generation := range generations {
		var edges []*graph.Edge
		for f := 0; f < 40; f++ {
			file := fmt.Sprintf("repo/pkg/f%02d.go", f)
			for e := 0; e < 8; e++ {
				edges = append(edges, &graph.Edge{
					From: fmt.Sprintf("%s::S%d", file, e%3), To: fmt.Sprintf("repo/pkg/f%02d.go::T%d", (f+1)%40, e),
					Kind: []graph.EdgeKind{graph.EdgeCalls, graph.EdgeReferences}[e%2], FilePath: file, Line: e + 1 + int(generation),
				})
			}
		}
		if err := s.AtGeneration(generation).AddBatchChecked(nil, edges); err != nil {
			t.Fatalf("write generation %d: %v", generation, err)
		}
	}
	return generations
}

// TestFileGenerationReadPlansLockedAcrossStatisticsRegimes pins both by-file
// reads to one (view_gen, file_key) seek, never a generation scan, with the
// statistics a fresh store opens with, the live store's rows and a fresh
// ANALYZE.
func TestFileGenerationReadPlansLockedAcrossStatisticsRegimes(t *testing.T) {
	s, _ := openTempStore(t)
	writeFileHistoryFixture(t, s)
	assertLocked := func(t *testing.T, ctx context.Context, conn *sql.Conn) {
		t.Helper()
		for _, generation := range []int64{0, 4} {
			for name, prefix := range map[string]string{"endpoints": edgeEndpointsRecordedAtPrefix, "recorded": recordedEdgesAtPrefix} {
				q := prefix + inPlaceholders(2) + recordedAtSuffix
				plan := strings.Join(explainOnConn(t, ctx, conn, q, "repo/pkg/f01.go", "repo/pkg/f02.go", generation), "\n")
				if !strings.Contains(plan, "INDEX "+edgesByFileIndexName+" (view_gen=? AND file_key=?)") {
					t.Errorf("%s generation %d: not a (file, generation) seek:\n%s", name, generation, plan)
				}
				for _, bad := range []string{"SCAN edges", "edges_by_generation", "edges_by_to"} {
					if strings.Contains(plan, bad) {
						t.Errorf("%s generation %d: plan uses %q:\n%s", name, generation, bad, plan)
					}
				}
			}
		}
	}
	t.Run("no_stats", func(t *testing.T) {
		withReceiverPlanLockWriter(t, s, func(ctx context.Context, conn *sql.Conn) { assertLocked(t, ctx, conn) })
	})
	t.Run("live_store_rows", func(t *testing.T) {
		withReceiverPlanLockWriter(t, s, func(ctx context.Context, conn *sql.Conn) {
			if _, err := conn.ExecContext(ctx, `ANALYZE`); err != nil {
				t.Fatalf("create sqlite_stat1: %v", err)
			}
			if _, err := conn.ExecContext(ctx, `DELETE FROM sqlite_stat1`); err != nil {
				t.Fatalf("clear stat rows: %v", err)
			}
			for _, row := range receiverMutationCallStatRows {
				if _, err := conn.ExecContext(ctx, `INSERT INTO sqlite_stat1(tbl, idx, stat) VALUES (?, ?, ?)`, row[0], row[1], row[2]); err != nil {
					t.Fatalf("insert stat row %v: %v", row, err)
				}
			}
			if _, err := conn.ExecContext(ctx, `ANALYZE sqlite_schema`); err != nil {
				t.Fatalf("reload statistics: %v", err)
			}
			assertLocked(t, ctx, conn)
		})
	})
	t.Run("refreshed", func(t *testing.T) {
		withReceiverPlanLockWriter(t, s, func(ctx context.Context, conn *sql.Conn) {
			if _, err := conn.ExecContext(ctx, `DELETE FROM sqlite_stat1`); err != nil {
				t.Fatalf("clear stat rows: %v", err)
			}
			if _, err := conn.ExecContext(ctx, `ANALYZE`); err != nil {
				t.Fatalf("refresh statistics: %v", err)
			}
			assertLocked(t, ctx, conn)
		})
	})
}
