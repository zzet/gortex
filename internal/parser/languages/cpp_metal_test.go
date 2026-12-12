package languages

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/zzet/gortex/internal/graph"
	"github.com/zzet/gortex/internal/parser"
)

// metalShaderSrc is Metal Shading Language, a C++14 dialect: entry points
// carry [[...]] attributes or the kernel / vertex / fragment qualifiers, and
// parameters carry address-space qualifiers and [[...]] binding attributes.
const metalShaderSrc = `#include <metal_stdlib>
using namespace metal;

struct VertexOut {
    float4 position [[position]];
    float4 color;
};

[[ stitchable ]] half4 gortexMetalIndexProbe(float2 position, half4 color) {
    return color;
}

[[kernel]] void addArrays(device const float* inA [[buffer(0)]],
                          device const float* inB [[buffer(1)]],
                          device float* result [[buffer(2)]],
                          uint index [[thread_position_in_grid]]) {
    result[index] = inA[index] + inB[index];
}

kernel void scaleArray(device float* data [[buffer(0)]],
                       uint index [[thread_position_in_grid]]) {
    data[index] = data[index] * 2.0;
}

vertex VertexOut vertexMain(uint vertexID [[vertex_id]],
                            constant float4* positions [[buffer(0)]]) {
    VertexOut out;
    out.position = positions[vertexID];
    return out;
}

fragment float4 fragmentMain(VertexOut in [[stage_in]]) {
    return in.color;
}
`

func TestCppExtractor_MetalShaders(t *testing.T) {
	reg := parser.NewRegistry()
	RegisterAll(reg)

	const path = "Shaders/IndexProbe.metal"
	lang, ok := reg.DetectLanguage(path)
	require.True(t, ok, ".metal must map to an extractor")
	require.Equal(t, "cpp", lang)

	extractor, ok := reg.GetByLanguage(lang)
	require.True(t, ok)
	result, err := extractor.Extract(path, []byte(metalShaderSrc))
	require.NoError(t, err)

	files := nodesOfKind(result.Nodes, graph.KindFile)
	require.Len(t, files, 1)
	assert.Equal(t, path, files[0].ID)

	types := nodesOfKind(result.Nodes, graph.KindType)
	assert.Equal(t, []string{"VertexOut"}, nodeNames(types))

	funcs := nodesOfKind(result.Nodes, graph.KindFunction)
	assert.ElementsMatch(t,
		[]string{"gortexMetalIndexProbe", "addArrays", "scaleArray", "vertexMain", "fragmentMain"},
		nodeNames(funcs))
	for _, fn := range funcs {
		assert.Equal(t, path+"::"+fn.Name, fn.ID)
		assert.Equal(t, "cpp", fn.Language)
	}
}
