package main

import (
	"context"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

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
		call(method, probePrefix+"/m.go", 6, graph.OriginASTResolved),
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
		{Symbol: fn, Path: filepath.Join(f.primaryRoot, "a.go"), Lines: []int{7}},
		{Symbol: fn, Path: filepath.Join(f.primaryRoot, "b.go"), Lines: []int{4, 9}},
		{Symbol: run, Path: filepath.Join(f.primaryRoot, "m.go"), Lines: []int{6}},
	}, got.Files)

	// The worktree has no view of its own yet. The primary's callers describe
	// another working copy, so nothing is claimed.
	assert.Equal(t, daemon.SymbolCallersResult{}, ask(filepath.Join(f.worktreeRoot, probeFile)))
	assert.Equal(t, daemon.SymbolCallersResult{}, ask(filepath.Join(t.TempDir(), "elsewhere.go")))
}
