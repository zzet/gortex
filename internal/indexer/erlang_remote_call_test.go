package indexer

import (
	"os"
	"path/filepath"
	"strconv"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/zzet/gortex/internal/graph"
)

// A call with a module in front goes to the function of that module, in a fresh
// index and after the file of the module was deleted and restored.
func TestErlangRemoteCallKeepsItsModule(t *testing.T) {
	const server = "-module(server).\n-export([is_running/0, subscribe/1]).\nis_running() -> true.\nsubscribe(X) -> X.\n"
	dir := t.TempDir()
	serverPath := filepath.Join(dir, "server.erl")
	writeFile(t, serverPath, server)
	writeFile(t, filepath.Join(dir, "listeners.erl"), "-module(listeners).\n-export([is_running/0]).\nis_running() -> false.\n")
	writeFile(t, filepath.Join(dir, "broker.erl"), `-module(broker).
f(M) ->
    server:is_running(),
    listeners:is_running(),
    mnesia:subscribe(x),
    M:is_running(),
    ?MODULE:g().
g() -> ok.
`)

	idx, _ := newSQLiteIndexer(t)
	idx.SetRootPath(dir)
	_, err := idx.Index(dir)
	require.NoError(t, err)

	check := func(when string, want map[string]string) {
		t.Helper()
		got := map[string]string{}
		for _, e := range idx.Graph().AllEdges() {
			if e.Kind == graph.EdgeCalls && e.From == "broker.erl::f" {
				to := e.To
				if graph.IsUnresolvedTarget(to) {
					to = "open"
				}
				got["L"+strconv.Itoa(e.Line)] = to
			}
		}
		require.Equal(t, want, got, when)
	}
	fresh := map[string]string{
		"L3": "server.erl::is_running",
		"L4": "listeners.erl::is_running",
		"L5": "open", // a library, though server.erl has a subscribe
		"L6": "open", // the module is a variable
		"L7": "broker.erl::g",
	}
	check("fresh index", fresh)

	require.NoError(t, os.Remove(serverPath))
	_, err = idx.IncrementalReindexPaths(dir, []string{serverPath})
	require.NoError(t, err)
	without := map[string]string{"L3": "open", "L4": fresh["L4"], "L5": "open", "L6": "open", "L7": fresh["L7"]}
	check("server.erl deleted", without)

	writeFile(t, serverPath, server)
	_, err = idx.IncrementalReindexPaths(dir, []string{serverPath})
	require.NoError(t, err)
	check("server.erl restored", fresh)
}
