package serverstack

import (
	"path/filepath"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/zzet/gortex/internal/graph"
	"github.com/zzet/gortex/internal/graph/store_sqlite"
)

// A shutdown joins the work that still writes before it closes the store, and
// only the close ends an index build of the store early. A rebind that waits for
// such a build must therefore give up once the shutdown has begun.
func TestShutdownDoesNotSitOutAnIndexBuild(t *testing.T) {
	const window = 40 * time.Millisecond
	store, err := store_sqlite.Open(filepath.Join(t.TempDir(), "store.sqlite"))
	require.NoError(t, err)
	defer func() { require.NoError(t, store.Close()) }()
	defer store.SetBusyRetryTimeoutForTest(window)()

	const from, unresolved, target = "repo/a.go::Caller", "unresolved::Target", "repo/a.go::Target"
	edge := graph.Edge{From: from, To: unresolved, Kind: graph.EdgeCalls, FilePath: "repo/a.go", Line: 3}
	bound := edge
	bound.To = target
	store.BeginBulkLoad()
	store.AddBatch([]*graph.Node{
		{ID: from, Kind: graph.KindFunction, Name: "Caller", FilePath: "repo/a.go", RepoPrefix: "repo"},
		{ID: target, Kind: graph.KindFunction, Name: "Target", FilePath: "repo/a.go", RepoPrefix: "repo"},
	}, []*graph.Edge{&edge})

	building, goOn, built := make(chan struct{}), make(chan struct{}), make(chan error, 1)
	first := sync.OnceFunc(func() { close(building) })
	defer store.SetBulkSealHookForTest(func(string) error {
		first()
		<-goOn
		return nil
	})()
	go func() { built <- store.FlushBulk() }()
	defer func() {
		close(goOn)
		require.NoError(t, <-built)
	}()
	select {
	case <-building:
	case <-time.After(10 * time.Second):
		t.Fatal("the store never built its indexes")
	}

	applied := make(chan bool, 1)
	go func() { applied <- store.ReindexEdgesApplied([]graph.EdgeReindex{{Edge: &bound, OldTo: unresolved}}) }()
	select {
	case <-applied:
		t.Fatal("the rebind did not wait for the index build")
	case <-time.After(5 * window):
	}
	(&SharedServer{Graph: store}).BeginBackgroundClose()
	select {
	case got := <-applied:
		require.False(t, got)
	case <-time.After(10 * time.Second):
		t.Fatal("the rebind still waits for the index build after the shutdown began")
	}
}
