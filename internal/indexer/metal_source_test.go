//go:build !gortex_indexer_sharded || gortex_indexer_shard2

package indexer

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/zzet/gortex/internal/config"
	"github.com/zzet/gortex/internal/graph"
	"github.com/zzet/gortex/internal/parser"
	"github.com/zzet/gortex/internal/parser/languages"
)

// TestIndex_MetalShaderFileAndEntryPoints indexes a SwiftUI-style project
// holding a Metal Shading Language file through the full registry and checks
// that the shader file and its entry points reach the graph and the symbol
// search next to the Swift sources.
func TestIndex_MetalShaderFileAndEntryPoints(t *testing.T) {
	dir := t.TempDir()
	writeFile(t, filepath.Join(dir, "ShaderView.swift"), `func applyIndexProbe() {}
`)
	require.NoError(t, os.MkdirAll(filepath.Join(dir, "Shaders"), 0o755))
	writeFile(t, filepath.Join(dir, "Shaders", "IndexProbe.metal"), `#include <metal_stdlib>
using namespace metal;

[[ stitchable ]] half4 gortexMetalIndexProbe(float2 position, half4 color) {
    return color;
}

[[kernel]] void gortexMetalKernelProbe(device float* out [[buffer(0)]],
                                       uint id [[thread_position_in_grid]]) {
    out[id] = 0.0;
}
`)

	reg := parser.NewRegistry()
	languages.RegisterAll(reg)
	cfg := config.Default().Index
	cfg.Workers = 1
	idx, store := newFTSIndexer(t, dir, reg, cfg)

	const file = "Shaders/IndexProbe.metal"
	fileNode := store.GetNode(file)
	require.NotNil(t, fileNode, "the .metal file must be indexed")
	assert.Equal(t, graph.KindFile, fileNode.Kind)

	for _, name := range []string{"gortexMetalIndexProbe", "gortexMetalKernelProbe"} {
		nodes := store.FindNodesByName(name)
		require.Len(t, nodes, 1, "%s must be indexed", name)
		assert.Equal(t, file+"::"+name, nodes[0].ID)
		assert.Equal(t, graph.KindFunction, nodes[0].Kind)
		assert.Contains(t, searchIDs(idx, name, 10), nodes[0].ID, "%s must be searchable", name)
	}
}
