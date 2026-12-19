//go:build !gortex_indexer_sharded || gortex_indexer_shard2

package indexer

import (
	"errors"
	"testing"

	"github.com/stretchr/testify/require"
	"github.com/zzet/gortex/internal/graph"
	"github.com/zzet/gortex/internal/graph/store_sqlite"
	"github.com/zzet/gortex/internal/parser"
)

type recoveryConstantFailureStore struct {
	*store_sqlite.Store
	failure error
}

func (s *recoveryConstantFailureStore) BulkSetConstantValues(string, []graph.ConstantValueRow) error {
	return s.failure
}

type recoveryMetadataFailureStore struct {
	*store_sqlite.Store
	failure    error
	panicValue any
	calls      int
}

func (s *recoveryMetadataFailureStore) SetFileMetas(repo string, rows []graph.FileMetaRow) error {
	s.calls++
	if s.panicValue != nil {
		panic(s.panicValue)
	}
	if s.failure != nil {
		return s.failure
	}
	return s.Store.SetFileMetas(repo, rows)
}

func TestFirstIndexRecoveryInputsBeforeAcknowledgement(t *testing.T) {
	s, _ := newFirstIndexStore(t)
	idx := newFirstIndexBulkIndexer(t, s, "repo")
	sidecars := newParseSidecarBatch(idx)
	batch := newParseGraphBatchWithLimits(s, parseGraphBatchLimits{files: 1, nodes: 100, edges: 100, bytes: 1 << 20})
	batch.beforeAcknowledge = sidecars.flushChecked
	result := &parser.ExtractionResult{
		Nodes:       []*graph.Node{{ID: "repo/a.go::Name", Name: "Name", Kind: graph.KindConstant, FilePath: "repo/a.go", RepoPrefix: "repo", Language: "go"}},
		ConstValues: []parser.ConstValue{{NodeID: "a.go::Name", FilePath: "a.go", Value: "queue"}},
	}
	sidecars.add("a.go", []byte("package app\nconst Name = \"queue\"\n"), result)
	acknowledged := false
	require.True(t, batch.add(result.Nodes, nil, func() {
		rows, err := s.FileMetasByPaths("repo", []string{"repo/a.go"})
		require.NoError(t, err)
		require.NotEmpty(t, rows["repo/a.go"].ContentHash)
		require.Equal(t, 1, rows["repo/a.go"].NodeCount)
		constants, err := s.ReadConstantValueProjectionContext(t.Context(), []string{"repo/a.go::Name"}, nil)
		require.NoError(t, err)
		require.Equal(t, "queue", constants.Rows["repo/a.go::Name"].Value)
		acknowledged = true
	}))
	require.True(t, acknowledged)
}

func TestFirstIndexRecoveryInputsFailureDoesNotAcknowledgeOrRetry(t *testing.T) {
	s, _ := newFirstIndexStore(t)
	failure := errors.New("metadata disk failure")
	wrapped := &recoveryMetadataFailureStore{Store: s, failure: failure}
	idx := newFirstIndexBulkIndexer(t, wrapped, "repo")
	sidecars := newParseSidecarBatch(idx)
	batch := newParseGraphBatchWithLimits(wrapped, parseGraphBatchLimits{files: 1, nodes: 100, edges: 100, bytes: 1 << 20})
	batch.beforeAcknowledge = sidecars.flushChecked
	result := &parser.ExtractionResult{Nodes: []*graph.Node{{ID: "repo/a.py", Name: "a.py", Kind: graph.KindFile, FilePath: "repo/a.py", RepoPrefix: "repo"}}}
	sidecars.add("a.py", []byte("pass\n"), result)
	acknowledged := false
	require.Panics(t, func() { batch.add(result.Nodes, nil, func() { acknowledged = true }) })
	require.False(t, acknowledged)
	require.ErrorIs(t, sidecars.flushChecked(), failure)
	require.Panics(t, batch.flush)
	require.Equal(t, 1, wrapped.calls, "failed durable input must not be silently retried")
	require.Empty(t, s.LoadFileMtimes("repo"))
}

func TestFirstIndexRecoveryInputsPanicPoisonsSiblingBatch(t *testing.T) {
	s, _ := newFirstIndexStore(t)
	wrapped := &recoveryMetadataFailureStore{Store: s, panicValue: "unexpected sidecar panic"}
	idx := newFirstIndexBulkIndexer(t, wrapped, "repo")
	sidecars := newParseSidecarBatch(idx)
	result := &parser.ExtractionResult{Nodes: []*graph.Node{{ID: "repo/a.py", Name: "a.py", Kind: graph.KindFile, FilePath: "repo/a.py", RepoPrefix: "repo"}}}
	sidecars.add("a.py", []byte("pass\n"), result)
	for range 2 {
		batch := newParseGraphBatchWithLimits(wrapped, parseGraphBatchLimits{files: 1, nodes: 100, edges: 100, bytes: 1 << 20})
		batch.beforeAcknowledge = sidecars.flushChecked
		acknowledged := false
		require.PanicsWithValue(t, wrapped.panicValue, func() { batch.add(result.Nodes, nil, func() { acknowledged = true }) })
		require.False(t, acknowledged)
	}
	require.Equal(t, 1, wrapped.calls)
}

func TestFirstIndexRecoveryInputsReplaceEmptyConstants(t *testing.T) {
	s, _ := newFirstIndexStore(t)
	require.NoError(t, s.BulkSetConstantValues("repo", []graph.ConstantValueRow{{NodeID: "repo/a.go::Name", FilePath: "repo/a.go", Value: "old"}}))
	idx := newFirstIndexBulkIndexer(t, s, "repo")
	sidecars := newParseSidecarBatch(idx)
	sidecars.add("a.go", []byte("package app\n"), &parser.ExtractionResult{})
	require.NoError(t, sidecars.flushChecked())
	rows, err := s.ReadConstantValueProjectionContext(t.Context(), []string{"repo/a.go::Name"}, nil)
	require.NoError(t, err)
	require.Empty(t, rows.Rows)
}

// The pre-A1 writer could have acknowledged the mtime before this window.
// A metadata row is therefore not a historical constant-completeness receipt.
func TestFirstIndexRecoveryInputsMetadataAloneDoesNotCertifyConstants(t *testing.T) {
	s, _ := newFirstIndexStore(t)
	failure := errors.New("constants write failed")
	wrapped := &recoveryConstantFailureStore{Store: s, failure: failure}
	idx := newFirstIndexBulkIndexer(t, wrapped, "repo")
	sidecars := newParseSidecarBatch(idx)
	result := &parser.ExtractionResult{ConstValues: []parser.ConstValue{{NodeID: "a.go::Queue", FilePath: "a.go", Value: "queue"}}}
	sidecars.add("a.go", []byte("package app\nconst Queue = \"queue\"\n"), result)
	require.ErrorIs(t, sidecars.flushChecked(), failure)
	metadata, err := s.FileMetasByPaths("repo", []string{"repo/a.go"})
	require.NoError(t, err)
	require.NotEmpty(t, metadata["repo/a.go"].ContentHash)
	constants, err := s.ReadConstantValueProjectionContext(t.Context(), []string{"repo/a.go::Queue"}, nil)
	require.NoError(t, err)
	require.Empty(t, constants.Rows, "valid metadata can coexist with missing constant inputs")
}

func TestFirstIndexRecoveryInputsFlushesUnacceptedReceiptTail(t *testing.T) {
	s, _ := newFirstIndexStore(t)
	backend, err := newPrimaryContractCoreStorageBackend(t.Context(), s, "repo")
	require.NoError(t, err)
	require.NoError(t, backend.beginFullCoreNamespace(t.Context()))
	change := contractCoreInputChange{FilePath: "repo/a.go", SourceFingerprint: "source", Current: &contractBoundaryReceipt{Version: contractBoundaryReceiptVersion, FilePath: "repo/a.go", Source: "source", Policy: "policy"}}
	require.NoError(t, backend.BeginBoundaryMutation(t.Context(), []contractCoreInputChange{change}))
	_, found, err := s.ContractBoundaryReceiptContext(t.Context(), "repo", "", change.FilePath)
	require.NoError(t, err)
	require.False(t, found, "under-threshold tail is initially only buffered")
	require.NoError(t, backend.flushProgressInputs(t.Context()))
	row, found, err := s.ContractBoundaryReceiptContext(t.Context(), "repo", "", change.FilePath)
	require.NoError(t, err)
	require.True(t, found)
	require.False(t, row.Accepted, "durability is not source acceptance")
	state, found, err := s.ContractInputStateContext(t.Context(), "repo", "")
	require.NoError(t, err)
	require.True(t, found)
	require.False(t, state.Accepted, "progress must leave the namespace pending")
}
