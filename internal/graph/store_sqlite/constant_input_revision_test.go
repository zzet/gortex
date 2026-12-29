package store_sqlite

import (
	"github.com/stretchr/testify/require"
	"github.com/zzet/gortex/internal/graph"
	"testing"
)

func TestConstantInputRevisionCommittedChangesAndNoops(t *testing.T) {
	s := openPayloadStore(t)
	counter := s.constantInputCounter(0)
	row := graph.ConstantValueRow{NodeID: "constant", FilePath: "file.go", Value: "one"}
	require.NoError(t, s.BulkSetConstantValues("repo", []graph.ConstantValueRow{row}))
	require.Equal(t, uint64(1), counter.Load())
	require.NoError(t, s.BulkSetConstantValues("repo", []graph.ConstantValueRow{row}))
	require.Equal(t, uint64(1), counter.Load())
	require.NoError(t, s.ReplaceConstantValues("repo", []graph.ConstantValueRow{row}))
	require.Equal(t, uint64(1), counter.Load())
	require.NoError(t, s.DeleteConstantValuesByFiles("repo", []string{"absent.go"}))
	require.Equal(t, uint64(1), counter.Load())
	changed := row
	changed.Value = "two"
	require.NoError(t, s.BulkSetConstantValues("repo", []graph.ConstantValueRow{changed}))
	require.Equal(t, uint64(2), counter.Load())
	require.Error(t, s.ReplaceConstantValues("repo", []graph.ConstantValueRow{row, row}))
	require.Equal(t, uint64(2), counter.Load(), "rolled back delete/insert cannot move clock")
	actual, err := s.ConstantValuesByNodeIDs([]string{row.NodeID})
	require.NoError(t, err)
	require.Equal(t, "two", actual[row.NodeID])
	require.NoError(t, s.ReplaceConstantValues("repo", []graph.ConstantValueRow{row}))
	require.Equal(t, uint64(3), counter.Load())
	require.NoError(t, s.DeleteConstantValuesByFiles("repo", []string{row.FilePath}))
	require.Equal(t, uint64(4), counter.Load())
	require.NoError(t, s.ReplaceConstantValues("repo", nil))
	require.Equal(t, uint64(4), counter.Load())
	require.NoError(t, s.BulkSetConstantValues("repo", nil))
	require.NoError(t, s.DeleteConstantValuesByFiles("repo", nil))
	require.Equal(t, uint64(4), counter.Load())
}

func TestReplaceConstantValuesByFiles(t *testing.T) {
	s := openPayloadStore(t)
	counter := s.constantInputCounter(0)
	read := func() map[string]string {
		t.Helper()
		values, err := s.ConstantValuesByNodeIDs([]string{"a::X", "a::Y", "b::X"})
		require.NoError(t, err)
		return values
	}
	require.NoError(t, s.BulkSetConstantValues("repo", []graph.ConstantValueRow{
		{NodeID: "a::X", FilePath: "a.go", Value: "1"},
		{NodeID: "a::Y", FilePath: "a.go", Value: "2"},
		{NodeID: "b::X", FilePath: "b.go", Value: "3"},
	}))
	require.NoError(t, s.ReplaceConstantValuesByFiles("repo", []string{"a.go"},
		[]graph.ConstantValueRow{{NodeID: "a::Y", FilePath: "a.go", Value: "4"}}))
	require.Equal(t, map[string]string{"a::Y": "4", "b::X": "3"}, read())
	require.Equal(t, uint64(2), counter.Load())

	// The insert fails after the delete: both are undone.
	_, err := s.writerDB.Exec(`CREATE TRIGGER refuse_constant BEFORE INSERT ON constant_values
		WHEN NEW.value = 'refused' BEGIN SELECT RAISE(ABORT, 'refused'); END`)
	require.NoError(t, err)
	require.Error(t, s.ReplaceConstantValuesByFiles("repo", []string{"a.go"},
		[]graph.ConstantValueRow{{NodeID: "a::X", FilePath: "a.go", Value: "refused"}}))
	require.Equal(t, map[string]string{"a::Y": "4", "b::X": "3"}, read())
	require.Equal(t, uint64(2), counter.Load())

	require.NoError(t, s.ReplaceConstantValuesByFiles("repo", []string{"a.go"}, nil))
	require.Equal(t, map[string]string{"b::X": "3"}, read())
	require.Equal(t, uint64(3), counter.Load())
	require.NoError(t, s.ReplaceConstantValuesByFiles("repo", []string{"a.go"}, nil))
	require.Equal(t, uint64(3), counter.Load(), "nothing to clear is not a change")
}
