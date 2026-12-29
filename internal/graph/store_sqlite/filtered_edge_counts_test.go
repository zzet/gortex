package store_sqlite

import (
	"context"
	"errors"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/zzet/gortex/internal/graph"
)

// An older index can hold structural edges into a parameter or a local. Writes
// refuse them today and reads drop them, so the counts leave them out as well.
func TestFilteredEdgeCountsApplyTheStructuralReadFilter(t *testing.T) {
	s, _ := openTempStore(t)
	const from, param, local = "x.go::main", "x.go::main#param:p", "x.go::main#local:x"
	s.AddBatch([]*graph.Node{
		{ID: from, Kind: graph.KindFunction}, {ID: param, Kind: graph.KindParam}, {ID: local, Kind: graph.KindLocal},
	}, []*graph.Edge{{From: from, To: local, Kind: graph.EdgeCalls}})
	writeTextEdges(t, s.writerDB)
	for line, kind := range []graph.EdgeKind{graph.EdgeImplements, graph.EdgeExtends, graph.EdgeOverrides, graph.EdgeInstantiates, graph.EdgeMemberOf} {
		for _, to := range []string{param, local} {
			_, err := s.writerDB.Exec(`INSERT INTO edges_text(view_gen, from_id, to_id, kind, file_path, line) VALUES (0, ?, ?, ?, 'x.go', ?)`, from, to, string(kind), line)
			require.NoError(t, err)
		}
	}
	require.Len(t, s.GetOutEdges(from), 1, "a read drops the structural rows")

	among, err := s.CountEdgesAmong([]string{from, param, local}, graph.OutlineEdgeFilter{})
	require.NoError(t, err)
	require.Equal(t, 1, among)
	fanOuts, err := s.EntryPointFanOuts([]string{from}, graph.OutlineEdgeFilter{})
	require.NoError(t, err)
	require.Equal(t, map[string]int{from: 1}, fanOuts)
}

// However the driver words an interrupt, the error of a count whose call ended
// has the reason, so its caller doesn't read the edges instead.
func TestFilteredEdgeCountsReportAnEndedCall(t *testing.T) {
	s, _ := openTempStore(t)
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	bound := s.BindReadContext(ctx).(*Store)
	require.ErrorIs(t, bound.endedRead(errors.New("interrupted (9)")), context.Canceled)
	require.NoError(t, bound.endedRead(nil))
	_, err := bound.CountEdgesAmong([]string{"a"}, graph.OutlineEdgeFilter{})
	require.ErrorIs(t, err, context.Canceled)
	_, err = bound.EntryPointFanOuts([]string{"a"}, graph.OutlineEdgeFilter{})
	require.ErrorIs(t, err, context.Canceled)
}
