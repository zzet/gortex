package indexer

import (
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
	"go.uber.org/zap"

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

// erlangCalls lists the targets of the calls of caller as "line target", with
// "open module.name" for a call that is not linked.
func erlangCalls(g graph.Store, caller string) []string {
	var got []string
	for _, e := range g.AllEdges() {
		if e.Kind != graph.EdgeCalls || e.From != caller {
			continue
		}
		to := e.To
		if graph.IsUnresolvedTarget(to) {
			module, _ := e.Meta["erlang_module"].(string)
			name := graph.UnresolvedName(to)
			to = "open " + module + ":" + name[strings.LastIndexAny(name, ":.")+1:]
		}
		got = append(got, strconv.Itoa(e.Line)+" "+to)
	}
	sort.Strings(got)
	return got
}

// erlangStates checks the calls of caller in a fresh index, after the caller is
// saved, and after an upgrade reads the unchanged files again.
func erlangStates(t *testing.T, files map[string]string, caller string, want []string) (string, *Indexer) {
	t.Helper()
	dir := t.TempDir()
	for name, src := range files {
		require.NoError(t, os.MkdirAll(filepath.Dir(filepath.Join(dir, name)), 0o755))
		writeFile(t, filepath.Join(dir, name), src)
	}
	idx, store := newSQLiteIndexer(t)
	idx.SetRootPath(dir)
	_, err := idx.Index(dir)
	require.NoError(t, err)
	from := "caller.erl::f"
	require.Equal(t, want, erlangCalls(store, from), "fresh index")

	path := filepath.Join(dir, caller)
	writeFile(t, path, files[caller]+"%% saved\n")
	_, err = idx.IncrementalReindexPaths(dir, []string{path})
	require.NoError(t, err)
	require.Equal(t, want, erlangCalls(store, from), "caller saved")

	state, found, err := store.GetRepoIndexState("")
	require.NoError(t, err)
	require.True(t, found)
	state.ExtractorVersions = snapshotJSON(t, nil, "erlang")
	require.NoError(t, store.SetRepoIndexState(state))
	res, err := idx.IncrementalReindexPaths(dir, nil)
	require.NoError(t, err)
	require.NotZero(t, res.StaleFileCount)
	require.Equal(t, want, erlangCalls(store, from), "upgraded index")
	return dir, idx
}

// erlangDeleteRestore deletes name and restores it, and checks the calls in
// both states.
func erlangDeleteRestore(t *testing.T, idx *Indexer, dir, name, src string, without, with []string) {
	t.Helper()
	path := filepath.Join(dir, name)
	require.NoError(t, os.Remove(path))
	_, err := idx.IncrementalReindexPaths(dir, []string{path})
	require.NoError(t, err)
	require.Equal(t, without, erlangCalls(idx.Graph(), "caller.erl::f"), name+" deleted")
	writeFile(t, path, src)
	_, err = idx.IncrementalReindexPaths(dir, []string{path})
	require.NoError(t, err)
	require.Equal(t, with, erlangCalls(idx.Graph(), "caller.erl::f"), name+" restored")
}

// Calls of one name in two modules on one line are two calls.
func TestErlangRemoteCallsOnOneLineStayApart(t *testing.T) {
	files := map[string]string{
		"beam_a.erl": "-module(beam_a).\n-export([same/0, 'a.b'/0]).\nsame() -> a.\n'a.b'() -> a.\n",
		"beam_b.erl": "-module(beam_b).\n-export([same/0]).\nsame() -> b.\n",
		"caller.erl": "-module(caller).\nf(M) ->\n    {beam_a:same(), beam_b:same(), lists:same(), maps:same(), M:same(), beam_a:'a.b'()}.\n",
	}
	want := []string{"3 beam_a.erl::'a.b'", "3 beam_a.erl::same", "3 beam_b.erl::same", "3 open M:same", "3 open lists:same", "3 open maps:same"}
	dir, idx := erlangStates(t, files, "caller.erl", want)

	without := []string{"3 beam_b.erl::same", "3 open M:same", "3 open beam_a:b'", "3 open beam_a:same", "3 open lists:same", "3 open maps:same"}
	erlangDeleteRestore(t, idx, dir, "beam_a.erl", files["beam_a.erl"], without, want)
}

// A module with two files cannot be selected, whichever of them has the
// function.
func TestErlangRemoteCallOfADuplicateModuleStaysOpen(t *testing.T) {
	const second = "-module(beam_duplicate).\n-export([other/0]).\nother() -> b.\n"
	files := map[string]string{
		"app1/src/beam_duplicate.erl": "-module(beam_duplicate).\n-export([only_first/0]).\nonly_first() -> a.\n",
		"app2/src/beam_duplicate.erl": second,
		"caller.erl":                  "-module(caller).\nf() ->\n    beam_duplicate:only_first().\n",
	}
	open := []string{"3 open beam_duplicate:only_first"}
	dir, idx := erlangStates(t, files, "caller.erl", open)

	// With the second file gone one module is left.
	linked := []string{"3 app1/src/beam_duplicate.erl::only_first"}
	erlangDeleteRestore(t, idx, dir, "app2/src/beam_duplicate.erl", second, linked, open)
}

// A file that calls its own module means itself, whatever other file has the
// name.
func TestErlangRemoteCallToItsOwnDuplicateModule(t *testing.T) {
	files := map[string]string{
		"app1/caller.erl": "-module(caller).\nf() ->\n    {caller:g(), ?MODULE:g()}.\ng() -> a.\n",
		"app2/caller.erl": "-module(caller).\ng() -> b.\n",
	}
	dir := t.TempDir()
	for name, src := range files {
		require.NoError(t, os.MkdirAll(filepath.Dir(filepath.Join(dir, name)), 0o755))
		writeFile(t, filepath.Join(dir, name), src)
	}
	idx, store := newSQLiteIndexer(t)
	idx.SetRootPath(dir)
	_, err := idx.Index(dir)
	require.NoError(t, err)
	require.Equal(t, []string{"3 app1/caller.erl::g"}, erlangCalls(store, "app1/caller.erl::f"))
}

// A call of a module outside the repository stays open when another call of the
// same name in the function is linked.
func TestErlangExternalCallStaysOpenBesideALinkedOne(t *testing.T) {
	const server = "-module(server).\n-export([is_running/0]).\nis_running() -> true.\n"
	files := map[string]string{
		"server.erl": server,
		"config.erl": "-module(config).\n-export([get/1]).\nget(X) -> X.\n",
		"caller.erl": "-module(caller).\nf(K) ->\n    server:is_running(),\n    config:get(K),\n    maps:get(K, #{}).\n",
	}
	without := []string{"3 open server:is_running", "4 config.erl::get", "5 open maps:get"}
	want := []string{"3 server.erl::is_running", "4 config.erl::get", "5 open maps:get"}
	dir, idx := erlangStates(t, files, "caller.erl", want)
	erlangDeleteRestore(t, idx, dir, "server.erl", server, without, want)

	restarted := New(idx.Graph(), idx.registry, idx.config, zap.NewNop())
	restarted.SetRootPath(dir)
	_, err := restarted.IncrementalReindexPaths(dir, nil)
	require.NoError(t, err)
	require.Equal(t, want, erlangCalls(restarted.Graph(), "caller.erl::f"), "restarted")
}
