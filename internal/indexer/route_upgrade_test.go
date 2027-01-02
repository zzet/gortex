package indexer

import (
	"maps"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
	"go.uber.org/zap"

	"github.com/zzet/gortex/internal/config"
	"github.com/zzet/gortex/internal/contracts"
	"github.com/zzet/gortex/internal/graph"
	"github.com/zzet/gortex/internal/graph/store_sqlite"
	"github.com/zzet/gortex/internal/parser"
	"github.com/zzet/gortex/internal/parser/languages"
)

// A store written by Go extractor 26 and Python extractor 20 holds routes for a
// sync.Map.Delete call and a logging emit call. The files have not changed. The
// first pass after the upgrade removes those routes and keeps the real ones.
func TestFalseRoutesLeaveAnExistingStoreOnUpgrade(t *testing.T) {
	dir := t.TempDir()
	for name, content := range map[string]string{
		"web/routes.go": "package web\n\nimport \"net/http\"\n\nfunc respond(w http.ResponseWriter, _ *http.Request) {}\n\n" +
			"func Router() {\n\tmux := http.NewServeMux()\n\tmux.HandleFunc(\"DELETE /controls/purge\", respond)\n}\n",
		"data/delete.go": "package data\n\nimport \"sync\"\n\nfunc Remove() {\n\trecords := &sync.Map{}\n\trecords.Delete(\"/records/only-a-key\")\n}\n",
		"sockets.py":     "from socketio import Server\n\nserver = Server()\n\ndef announce():\n    server.emit(\"socket_ready\", {})\n",
		"runlog.py":      "class RunLog:\n    def emit(self, event, **payload):\n        print(event, payload)\n\n    def start(self):\n        self.emit(\"TRACE_STARTED\")\n",
	} {
		writeFileMk(t, filepath.Join(dir, name), content)
	}
	dbPath := filepath.Join(t.TempDir(), "g.sqlite")
	open := func() (*Indexer, *store_sqlite.Store) {
		store, err := store_sqlite.Open(dbPath)
		require.NoError(t, err)
		reg := parser.NewRegistry()
		languages.RegisterAll(reg)
		idx := New(store, reg, config.Default().Index, zap.NewNop())
		idx.SetRootPath(dir)
		return idx, store
	}
	contractIDs := func(store *store_sqlite.Store) []string {
		var ids []string
		for _, n := range store.AllNodes() {
			if n.Kind == graph.KindContract {
				ids = append(ids, n.ID)
			}
		}
		slices.Sort(ids)
		return ids
	}

	// Build the store as those extractors did: their versions are part of the
	// file hashes, the per-file contract inputs and the repository state.
	current := maps.Clone(extractorVersions)
	t.Cleanup(func() { extractorVersions = current })
	extractorVersions = maps.Clone(current)
	extractorVersions["go"], extractorVersions["python"] = 26, 20

	idx, store := open()
	_, err := idx.Index(dir)
	require.NoError(t, err)
	genuine := contractIDs(store)
	require.Contains(t, genuine, "http::DELETE::/controls/purge")
	require.Contains(t, genuine, "ws::socket_ready")

	// Add the rows the older extractors stored.
	stored := func(id, file, symbol string, line int) contracts.Contract {
		likeID := "ws::socket_ready"
		if strings.HasPrefix(id, "http::") {
			likeID = "http::DELETE::/controls/purge"
		}
		found := idx.ContractRegistry().ByID(likeID)
		require.NotEmpty(t, found)
		record := found[0]
		record.ID, record.FilePath, record.SymbolID, record.Line = id, file, file+"::"+symbol, line
		require.NotNil(t, store.GetNode(record.SymbolID))
		return record
	}
	nodes, edges, missing := contractGraphRows(store, []contracts.Contract{
		stored("http::DELETE::/records/only-a-key", "data/delete.go", "Remove", 7),
		stored("ws::TRACE_STARTED", "runlog.py", "RunLog.start", 6),
	}, true)
	require.Empty(t, missing)
	store.AddBatch(nodes, edges)
	require.Len(t, contractIDs(store), len(genuine)+2)
	mtimes := store.LoadFileMtimes("")
	idx.Close()
	require.NoError(t, store.Close())

	extractorVersions = current
	idx, store = open()
	t.Cleanup(func() { require.NoError(t, store.Close()) })
	t.Cleanup(idx.Close)
	idx.SetFileMtimes(mtimes)
	_, err = idx.IncrementalReindexPaths(dir, nil)
	require.NoError(t, err)
	require.Equal(t, genuine, contractIDs(store))

	res, err := idx.IncrementalReindexPaths(dir, nil)
	require.NoError(t, err)
	require.Zero(t, res.StaleFileCount, "the files are read again once")
}
