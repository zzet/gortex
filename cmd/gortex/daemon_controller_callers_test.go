package main

import (
	"context"
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/zzet/gortex/internal/config"
	"github.com/zzet/gortex/internal/daemon"
	"github.com/zzet/gortex/internal/graph"
)

func TestSymbolCallers(t *testing.T) {
	f := newProbeFixture(t)
	target := probeFileKey + "::BaseOnly"
	method := probeFileKey + "::T.Run"
	call := func(to, file string, line int, origin string) *graph.Edge {
		return &graph.Edge{From: file + "::caller", To: to, Kind: graph.EdgeCalls, FilePath: file, Line: line, Origin: origin}
	}
	typed := func(e *graph.Edge, receiver string) *graph.Edge {
		e.Meta = map[string]any{"receiver_type": receiver}
		return e
	}
	f.store.AddBatch([]*graph.Node{{
		ID: method, Kind: graph.KindMethod, Name: "Run", FilePath: probeFileKey, RepoPrefix: probePrefix,
		Language: "go", StartLine: 11, EndLine: 12, Meta: map[string]any{"receiver": "T"},
	}}, []*graph.Edge{
		call(target, probePrefix+"/b.go", 9, graph.OriginASTResolved),
		call(target, probePrefix+"/b.go", 4, graph.OriginLSPResolved),
		call(target, probePrefix+"/a.go", 7, graph.OriginASTInferred),
		// None of these is a direct, resolved call from this repository.
		call(target, probePrefix+"/c.go", 1, graph.OriginTextMatched),
		call(target, probePrefix+"/c.go", 2, graph.OriginLSPDispatch),
		call(target, "other/d.go", 3, graph.OriginASTResolved),
		{From: probePrefix + "/e.go::x", To: target, Kind: graph.EdgeReferences,
			FilePath: probePrefix + "/e.go", Line: 5, Origin: graph.OriginASTResolved},
		typed(call(method, probePrefix+"/m.go", 6, graph.OriginASTResolved), "T"),
		call(method, probePrefix+"/n.go", 8, graph.OriginLSPResolved),
		// Bound by the method's name alone, whatever the receiver is.
		call(method, probePrefix+"/o.go", 1, graph.OriginASTInferred),
		typed(call(method, probePrefix+"/o.go", 2, graph.OriginASTInferred), "File"),
		call(method, probePrefix+"/o.go", 3, graph.OriginASTResolved),
	})

	fn := daemon.CalledSymbol{Name: "BaseOnly"}
	run := daemon.CalledSymbol{Receiver: "T", Name: "Run"}
	ask := func(path string) daemon.SymbolCallersResult {
		t.Helper()
		out, err := f.controller.SymbolCallers(context.Background(), daemon.SymbolCallersParams{
			Path:    path,
			Symbols: []daemon.CalledSymbol{fn, run, {Name: "Run"}, {Receiver: "Other", Name: "Run"}},
		})
		require.NoError(t, err)
		return out
	}

	got := ask(filepath.Join(f.primaryRoot, probeFile))
	assert.True(t, got.Answered)
	assert.Equal(t, []daemon.CallingFile{
		{Symbol: fn, Path: filepath.Join(f.primaryRoot, "a.go")},
		{Symbol: fn, Path: filepath.Join(f.primaryRoot, "b.go"), Verified: []int{4}},
		{Symbol: run, Path: filepath.Join(f.primaryRoot, "m.go")},
		{Symbol: run, Path: filepath.Join(f.primaryRoot, "n.go"), Verified: []int{8}},
	}, got.Files)

	// The worktree has no view of its own yet. The primary's callers describe
	// another working copy, so nothing is claimed.
	assert.Equal(t, daemon.SymbolCallersResult{}, ask(filepath.Join(f.worktreeRoot, probeFile)))
	assert.Equal(t, daemon.SymbolCallersResult{}, ask(filepath.Join(t.TempDir(), "elsewhere.go")))
}

// TestSymbolCallersOfIndexedSource asks about a repository's only Close
// method, which the resolver binds unrelated calls to by name.
func TestSymbolCallersOfIndexedSource(t *testing.T) {
	c, mi, _, dir := buildCatalogController(t)
	root := filepath.Join(dir, "demo")
	web := func(body string) string {
		return "package web\n\nimport (\n\t\"io\"\n\t\"net/http\"\n\t\"os\"\n\n\t\"example.com/demo/store\"\n)\n\n" + body + "\n"
	}
	for name, body := range map[string]string{
		"go.mod": "module example.com/demo\n\ngo 1.21\n",
		"store/store.go": "package store\n\ntype Store struct{}\n\nfunc New() *Store { return &Store{} }\n\nfunc NewStore() *Store { return New() }\n\n" +
			"func (s *Store) Close() error { return nil }\n",
		"store/fetch.go": "package store\n\nimport \"net/http\"\n\n" +
			"func (s *Store) Fetch() {\n\tresp, _ := http.Get(\"x\")\n\tresp.Body.Close()\n}\n",
		"web/param.go": web("func param(s *store.Store) { s.Close() }"),
		"web/local.go": web("func local() { s := store.NewStore(); s.Close() }"),
		// The resolver does not type this one, so it is missed, not guessed.
		"web/untyped.go":  web("func untyped() { s := store.New(); s.Close() }"),
		"web/body.go":     web("func body() { resp, _ := http.Get(\"x\"); resp.Body.Close() }"),
		"web/file.go":     web("func file(f *os.File) { f.Close() }"),
		"web/iface.go":    web("func iface(c io.Closer) { c.Close() }"),
		"web/embedded.go": web("type conn struct{ io.Closer }\n\nfunc (c *conn) stop() { c.Close() }"),
	} {
		full := filepath.Join(root, filepath.FromSlash(name))
		require.NoError(t, os.MkdirAll(filepath.Dir(full), 0o755))
		require.NoError(t, os.WriteFile(full, []byte(body), 0o644))
	}
	wtGit(t, root, "init", "-q", "-b", "main")
	_, err := mi.TrackRepoCtx(context.Background(), config.RepoEntry{Path: root})
	require.NoError(t, err)

	closer := daemon.CalledSymbol{Receiver: "Store", Name: "Close"}
	got, err := c.SymbolCallers(context.Background(), daemon.SymbolCallersParams{
		Path: filepath.Join(root, "store", "store.go"), Symbols: []daemon.CalledSymbol{closer},
	})
	require.NoError(t, err)
	require.True(t, got.Answered)
	var files []string
	for _, f := range got.Files {
		files = append(files, filepath.Base(f.Path))
		assert.Empty(t, f.Verified, "no language server ran")
	}
	assert.Equal(t, []string{"local.go", "param.go"}, files)
}
