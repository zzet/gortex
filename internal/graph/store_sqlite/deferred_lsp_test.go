package store_sqlite

import (
	"context"
	"database/sql"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"
	"github.com/zzet/gortex/internal/graph"
)

func requireDeferredLSP(t *testing.T, s *Store, want [][]byte) {
	t.Helper()
	found, err := s.HasDeferredLSP(t.Context())
	require.NoError(t, err)
	require.Equal(t, len(want) > 0, found)
	got, err := s.LoadDeferredLSP(t.Context())
	require.NoError(t, err)
	require.Equal(t, want, got)
}

func TestDeferredLSPUpgradePreservesGraphAndAnalysis(t *testing.T) {
	path := filepath.Join(t.TempDir(), "graph.sqlite")
	s, err := Open(path)
	require.NoError(t, err)
	require.NoError(t, s.AddBatchChecked([]*graph.Node{{ID: "kept-node", Name: "kept", Kind: graph.KindFunction}}, nil))
	analysis := buildMinimalAnalysisGeneration(t, s, "kept", 1, true)
	require.NoError(t, s.Close())
	withRawDB(t, path, func(db *sql.DB) {
		execDDL(t, db, `DROP TABLE deferred_lsp_pages`)
		require.NoError(t, setUserVersion(db, deferredLSPSchemaVersion-1))
	})

	s, err = Open(path)
	require.NoError(t, err)
	defer s.Close()
	require.False(t, s.NeedsRebuild())
	version, err := readUserVersion(s.db)
	require.NoError(t, err)
	require.Equal(t, currentSchemaVersion, version)
	requireDeferredLSP(t, s, nil)
	before := s.PayloadInputRevision()
	pages := [][]byte{{0}, {1, 2}}
	require.NoError(t, s.SaveDeferredLSP(t.Context(), pages))
	requireDeferredLSP(t, s, pages)
	require.Equal(t, before, s.PayloadInputRevision())
	node := s.GetNode("kept-node")
	require.NotNil(t, node)
	require.Equal(t, "kept", node.Name)
	header, found, err := s.LoadActiveAnalysisHeader(77)
	require.NoError(t, err)
	require.True(t, found)
	require.Equal(t, analysis, header.GenerationID)
}

func TestDeferredLSPReopenShortenAndDrain(t *testing.T) {
	ctx := t.Context()
	path := filepath.Join(t.TempDir(), "graph.sqlite")
	s, err := Open(path)
	require.NoError(t, err)
	pages := [][]byte{{0, 0xff}, {1, 0, 2}, {3, 4}, {5}}
	require.NoError(t, s.SaveDeferredLSP(ctx, pages))
	require.NoError(t, s.Close())
	s, err = Open(path)
	require.NoError(t, err)
	defer s.Close()
	requireDeferredLSP(t, s, pages)

	// The unchanged tail must survive both an UPSERT and a replacement
	// without a physical UPDATE or a fresh INSERT (including REPLACE).
	execDDL(t, s.writerDB, `CREATE TRIGGER reject_tail_update BEFORE UPDATE ON deferred_lsp_pages
WHEN OLD.page_no = 1 BEGIN SELECT RAISE(ABORT, 'tail updated'); END`)
	execDDL(t, s.writerDB, `CREATE TRIGGER reject_tail_insert AFTER INSERT ON deferred_lsp_pages
WHEN NEW.page_no = 1 BEGIN SELECT RAISE(ABORT, 'tail reinserted'); END`)
	require.NoError(t, s.SaveDeferredLSP(ctx, pages))
	shorter := [][]byte{{9}, pages[1], {6}}
	require.NoError(t, s.SaveDeferredLSP(ctx, shorter))
	requireDeferredLSP(t, s, shorter)
	require.NoError(t, s.SaveDeferredLSP(ctx, nil))
	requireDeferredLSP(t, s, nil)
}

func TestDeferredLSPRollback(t *testing.T) {
	s := openPayloadStore(t)
	pages := [][]byte{{0}, {1}, {2}}
	require.NoError(t, s.SaveDeferredLSP(t.Context(), pages))
	// Fail after trimming and advancing the cursor. Neither change may stick.
	execDDL(t, s.writerDB, `CREATE TRIGGER abort_page BEFORE UPDATE ON deferred_lsp_pages
WHEN NEW.page_no = 1 BEGIN SELECT RAISE(ABORT, 'page failure'); END`)
	err := s.SaveDeferredLSP(t.Context(), [][]byte{{3}, {4}})
	require.ErrorContains(t, err, "page failure")
	requireDeferredLSP(t, s, pages)
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	require.ErrorIs(t, s.SaveDeferredLSP(ctx, nil), context.Canceled)
	requireDeferredLSP(t, s, pages)
}

func TestDeferredLSPGenerationIsolationAndRetirement(t *testing.T) {
	ctx := t.Context()
	s := openPayloadStore(t)
	seedPayloadBase(t, s)
	base := [][]byte{{1}, {2}}
	require.NoError(t, s.SaveDeferredLSP(ctx, base))
	id := reservedGeneration(t, s, "derived")
	_, err := s.CopyPayloadGeneration(ctx, baseViewGeneration, id, payloadRepo)
	require.NoError(t, err)
	view, err := s.AtManagedGeneration(id)
	require.NoError(t, err)
	requireDeferredLSP(t, view, nil)
	derived := [][]byte{{3}}
	require.NoError(t, view.SaveDeferredLSP(ctx, derived))
	requireDeferredLSP(t, view, derived)
	require.NoError(t, s.PublishPayloadGeneration(ctx, id, 100))
	require.ErrorIs(t, s.AtGeneration(id).SaveDeferredLSP(ctx, nil), ErrPayloadGenerationSealed)
	requireDeferredLSP(t, view, derived)
	other := reservedGeneration(t, s, "whole-copy")
	_, err = s.CopyGenerationPayloadWhole(ctx, id, other)
	require.NoError(t, err)
	requireDeferredLSP(t, s.AtGeneration(other), nil)
	require.NoError(t, s.RetirePayloadGeneration(ctx, id, nil))
	requireDeferredLSP(t, view, nil)
	requireDeferredLSP(t, s, base)
}

func TestDeferredLSPRejectsMissingPage(t *testing.T) {
	s := openPayloadStore(t)
	require.NoError(t, s.SaveDeferredLSP(t.Context(), [][]byte{{0}, {1}, {2}}))
	execDDL(t, s.writerDB, `DELETE FROM deferred_lsp_pages WHERE page_no = 1`)
	pages, err := s.LoadDeferredLSP(t.Context())
	require.ErrorContains(t, err, "missing page 1")
	require.Nil(t, pages)
}
