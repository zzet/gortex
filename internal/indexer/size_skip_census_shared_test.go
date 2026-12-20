package indexer

import (
	"bytes"
	"context"
	"encoding/json"
	"image"
	"image/color"
	"image/gif"
	"os"
	"path/filepath"
	"sort"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"github.com/zzet/gortex/internal/config"
	"github.com/zzet/gortex/internal/graph"
	"github.com/zzet/gortex/internal/graph/store_sqlite"
	"github.com/zzet/gortex/internal/parser/languages"
	"go.uber.org/zap"
)

type sizeCensusFixture struct {
	t            *testing.T
	root, dbPath string
	store        *store_sqlite.Store
	idx          *Indexer
	mtime        time.Time
}

func newSizeCensusFixture(t *testing.T, limit int64) *sizeCensusFixture {
	t.Helper()
	f := &sizeCensusFixture{t: t, root: t.TempDir(), dbPath: filepath.Join(t.TempDir(), "graph.sqlite")}
	t.Cleanup(f.close)
	require.NoError(t, os.WriteFile(filepath.Join(f.root, "main.go"), []byte("package fixture\nfunc Main() {}\n"), 0600))
	writeSizeCensusGIF(t, filepath.Join(f.root, "demo.gif"), 512)
	info, err := os.Stat(filepath.Join(f.root, "demo.gif"))
	require.NoError(t, err)
	f.mtime = info.ModTime()
	f.open(limit)
	_, err = f.idx.IndexCtx(context.Background(), f.root)
	require.NoError(t, err)
	f.idx.RunDeferredPasses(context.Background())
	return f
}

func writeSizeCensusGIF(t *testing.T, path string, size int) {
	t.Helper()
	var body bytes.Buffer
	im := image.NewPaletted(image.Rect(0, 0, 2, 2), color.Palette{color.Black, color.White})
	im.SetColorIndex(1, 1, 1)
	require.NoError(t, gif.Encode(&body, im, nil))
	require.LessOrEqual(t, body.Len(), size)
	data := append(body.Bytes(), make([]byte, size-body.Len())...)
	// A real GIF, with permitted trailing padding; eligible re-indexes exercise
	// the actual ImageAssetExtractor, not only a synthetic skip marker.
	_, err := gif.Decode(bytes.NewReader(data))
	require.NoError(t, err)
	require.NoError(t, os.WriteFile(path, data, 0600))
}

func (f *sizeCensusFixture) open(limit int64) {
	f.t.Helper()
	var err error
	f.store, err = store_sqlite.Open(f.dbPath)
	require.NoError(f.t, err)
	registry := newTestRegistry()
	registry.Register(languages.NewImageAssetExtractor())
	f.idx = New(f.store, registry, config.IndexConfig{MaxFileSize: limit}, zap.NewNop())
	f.idx.SetRepoPrefix("repo")
	f.idx.SetDeferResolve(true)
	f.idx.SetDeferGlobalPasses(true)
	f.idx.storeRootPath(f.root)
	f.idx.SetFileMtimes(f.store.LoadFileMtimes("repo"))
}

func (f *sizeCensusFixture) close() {
	if f.idx != nil {
		f.idx.Close()
		f.idx = nil
	}
	if f.store != nil {
		require.NoError(f.t, f.store.Close())
		f.store = nil
	}
}

func (f *sizeCensusFixture) reopen(limit int64) { f.close(); f.open(limit) }

func (f *sizeCensusFixture) fileNode() *graph.Node {
	f.t.Helper()
	node := f.store.GetNodesByIDs([]string{"repo/demo.gif"})["repo/demo.gif"]
	require.NotNil(f.t, node)
	return node
}

// Equal-mtime cases deliberately establish a known receipt after actual cold
// indexing, so the older missing-cold-receipt bug cannot mask policy staleness.
func (f *sizeCensusFixture) establishKnownReceipt() {
	f.t.Helper()
	require.NoError(f.t, f.store.BulkSetFileMtimes("repo", map[string]int64{"demo.gif": f.mtime.UnixNano()}))
	f.idx.SetFileMtimes(f.store.LoadFileMtimes("repo"))
}

func (f *sizeCensusFixture) census(wantChanged, wantDeleted []string, detected int) []string {
	f.t.Helper()
	changed, deleted, gotDetected, err := f.idx.changedSinceMtimesCensus(f.root)
	require.NoError(f.t, err)
	sort.Strings(changed)
	sort.Strings(deleted)
	require.ElementsMatch(f.t, wantChanged, changed)
	require.ElementsMatch(f.t, wantDeleted, deleted)
	require.Equal(f.t, detected, gotDetected)
	return changed
}

func (f *sizeCensusFixture) applyCensus(changed []string) {
	f.t.Helper()
	// This is the existing receipt-aware incremental API used by Reconcile's
	// explicit census frontier; policy changes may have an unchanged mtime.
	_, _, _, err := f.idx.incrementalReindexPathsWithReceiptMode(f.root, changed,
		incrementalPathMode{forceExplicitFiles: true, detectDeletions: true})
	require.NoError(f.t, err)
}

func sizeCensusGraphRows(t *testing.T, store graph.Store) map[string]string {
	t.Helper()
	rows := make(map[string]string)
	var ids []string
	for _, node := range store.AllNodes() {
		body, err := json.Marshal(node)
		require.NoError(t, err)
		rows["node:"+node.ID] = string(body)
		ids = append(ids, node.ID)
	}
	for _, edges := range store.GetOutEdgesByNodeIDs(ids) {
		for _, edge := range edges {
			body, err := json.Marshal(edge)
			require.NoError(t, err)
			rows["edge:"+string(body)] = string(body)
		}
	}
	return rows
}

func sizeFailureBoundaryWriteGIF(t *testing.T, path string, size int) {
	t.Helper()
	var encoded bytes.Buffer
	picture := image.NewPaletted(image.Rect(0, 0, 2, 2), color.Palette{color.Black, color.White})
	picture.SetColorIndex(1, 1, 1)
	require.NoError(t, gif.Encode(&encoded, picture, nil))
	require.Less(t, encoded.Len(), size)
	content := append(encoded.Bytes(), make([]byte, size-encoded.Len())...)
	_, err := gif.Decode(bytes.NewReader(content))
	require.NoError(t, err)
	require.NoError(t, os.WriteFile(path, content, 0600))
}
