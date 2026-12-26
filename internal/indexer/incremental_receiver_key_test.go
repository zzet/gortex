//go:build !gortex_indexer_sharded || gortex_indexer_shard2

package indexer

import (
	"context"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"
	"go.uber.org/zap"

	"github.com/zzet/gortex/internal/config"
	"github.com/zzet/gortex/internal/graph"
	"github.com/zzet/gortex/internal/graph/store_sqlite"
	"github.com/zzet/gortex/internal/search"
)

// TestEdgeReceiverTypeReadsBuiltinStamp: the incremental reuse key must
// see builtin-receiver evidence — a key blind to it re-pins a stale
// typed bind after the local's type changes, while fresh resolution
// would refuse or rebind.
func TestEdgeReceiverTypeReadsBuiltinStamp(t *testing.T) {
	builtin := &graph.Edge{Meta: map[string]any{"receiver_builtin": "int"}}
	if got := edgeReceiverType(builtin); got != "int" {
		t.Fatalf("receiver_builtin ignored by the reuse key, got %q", got)
	}
	both := &graph.Edge{Meta: map[string]any{"receiver_type": "Widget", "receiver_builtin": "int"}}
	if got := edgeReceiverType(both); got != "Widget" {
		t.Fatalf("receiver_type must keep precedence, got %q", got)
	}
}

// TestGoAssertedTypeChangeReresolvesReusedCall pins #3206: a save that
// changes only the type asserted in a method call's receiver, so
// w.(*file).Close() becomes w.(*late).Close(), must link the call the way a
// fresh index does. The reuse key must not carry the old link over.
func TestGoAssertedTypeChangeReresolvesReusedCall(t *testing.T) {
	const (
		goMod   = "module example.com/asserted\n\ngo 1.22\n"
		fileGo  = "package p\n\ntype file struct{}\n\nfunc (f *file) Close() error { return nil }\n"
		lateGo  = "package p\n\ntype late struct{}\n\nfunc (l *late) Close() error { return nil }\n"
		useFile = "package p\n\nfunc use(w any) error {\n\treturn w.(*file).Close()\n}\n"
		useLate = "package p\n\nfunc use(w any) error {\n\treturn w.(*late).Close()\n}\n"
	)
	openRepo := func(t *testing.T, root string) (*MultiIndexer, *store_sqlite.Store) {
		t.Helper()
		cm := newTestConfigManager(t)
		cm.Global().ReplaceRepos([]config.RepoEntry{{Name: "repo", Path: root}})
		store, err := store_sqlite.Open(filepath.Join(t.TempDir(), "store.sqlite"))
		require.NoError(t, err)
		t.Cleanup(func() { require.NoError(t, store.Close()) })
		mi := NewMultiIndexer(store, newTestRegistry(), search.NewNull(), cm, zap.NewNop())
		t.Cleanup(func() { require.NoError(t, mi.Close(context.Background())) })
		return mi, store
	}
	writeTree := func(t *testing.T, root, body string) {
		t.Helper()
		writeFile(t, filepath.Join(root, "go.mod"), goMod)
		writeFile(t, filepath.Join(root, "file.go"), fileGo)
		writeFile(t, filepath.Join(root, "late.go"), lateGo)
		writeFile(t, filepath.Join(root, "use.go"), body)
	}
	callTargets := func(t *testing.T, store *store_sqlite.Store) map[int]string {
		t.Helper()
		targets := map[int]string{}
		for _, e := range store.GetOutEdges("repo/use.go::use") {
			if e.Kind == graph.EdgeCalls {
				targets[e.Line] = e.To
			}
		}
		require.NotEmpty(t, targets, "use() must keep its call edge")
		return targets
	}

	saved := t.TempDir()
	writeTree(t, saved, useFile)
	mi, store := openRepo(t, saved)
	_, err := mi.IndexAll()
	require.NoError(t, err)

	// Save only the asserted type. The stored link of w.(*file).Close() must
	// not be reused for w.(*late).Close(), since that call now binds elsewhere.
	useGo := filepath.Join(saved, "use.go")
	writeFile(t, useGo, useLate)
	_, err = mi.IncrementalReindexRepo("repo", []string{useGo})
	require.NoError(t, err)
	savedTargets := callTargets(t, store)

	fresh := t.TempDir()
	writeTree(t, fresh, useLate)
	freshMI, freshStore := openRepo(t, fresh)
	_, err = freshMI.IndexAll()
	require.NoError(t, err)
	require.Equal(t, callTargets(t, freshStore), savedTargets, "saved call edges must match a fresh index")
	require.NotEqual(t, "repo/file.go::file.Close", savedTargets[4], "the old assertion's link must not survive the save")
}
