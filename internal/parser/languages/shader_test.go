package languages

import (
	"fmt"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/zzet/gortex/internal/graph"
)

func TestShaderExtractor_GLSL(t *testing.T) {
	src := []byte(`#version 450
#include "common.glsl"

layout(location = 0) in vec3 aPosition;
uniform mat4 uModel;

struct Light {
    vec3 position;
    vec3 color;
};

vec3 lighting(Light l, vec3 n) {
    return l.color * max(dot(n, l.position), 0.0);
}

void main() {
    gl_Position = uModel * vec4(aPosition, 1.0);
}
`)
	e := NewShaderExtractor()
	require.Equal(t, "shader", e.Language())

	res, err := e.Extract("pass.vert", src)
	require.NoError(t, err)

	var gotStruct, gotLighting, gotMain, gotUniform, gotInclude bool
	for _, n := range res.Nodes {
		switch n.Name {
		case "Light":
			gotStruct = true
		case "lighting":
			gotLighting = true
		case "main":
			gotMain = true
		case "uModel":
			gotUniform = true
		}
	}
	for _, ed := range res.Edges {
		if ed.Kind == graph.EdgeImports && ed.To == "unresolved::import::common.glsl" {
			gotInclude = true
		}
	}
	assert.True(t, gotStruct)
	assert.True(t, gotLighting)
	assert.True(t, gotMain)
	assert.True(t, gotUniform)
	assert.True(t, gotInclude)
}

func TestShaderExtractor_HLSL(t *testing.T) {
	src := []byte(`cbuffer PerFrame {
    float4x4 view;
};

float4 PSMain(float2 uv : TEXCOORD0) : SV_Target {
    return float4(uv, 0.0, 1.0);
}
`)
	res, err := NewShaderExtractor().Extract("pixel.hlsl", src)
	require.NoError(t, err)

	var gotCB, gotPS bool
	for _, n := range res.Nodes {
		if n.Name == "PerFrame" {
			gotCB = true
		}
		if n.Name == "PSMain" {
			gotPS = true
		}
	}
	assert.True(t, gotCB, "cbuffer PerFrame as type")
	assert.True(t, gotPS, "PSMain as function")
}

func TestShaderExtractor_EmptyInput(t *testing.T) {
	res, err := NewShaderExtractor().Extract("e.glsl", []byte(""))
	require.NoError(t, err)
	require.Len(t, res.Nodes, 1)
	assert.Equal(t, graph.KindFile, res.Nodes[0].Kind)
}

// shaderOutline lists the symbols as "kind name start-end" and the calls as "caller>callee:line".
func shaderOutline(t *testing.T, name, src string) (symbols, calls []string) {
	t.Helper()
	res, err := NewShaderExtractor().Extract(name, []byte(src))
	require.NoError(t, err)
	for _, n := range res.Nodes[1:] {
		symbols = append(symbols, fmt.Sprintf("%s %s %d-%d", n.Kind, n.Name, n.StartLine, n.EndLine))
	}
	for _, e := range res.Edges {
		if e.Kind == graph.EdgeCalls {
			calls = append(calls, fmt.Sprintf("%s>%s:%d", strings.TrimPrefix(e.From, name+"::"), strings.TrimPrefix(e.To, "unresolved::"), e.Line))
		}
	}
	return symbols, calls
}

func TestShaderExtractor_Calls(t *testing.T) {
	symbols, calls := shaderOutline(t, "a.frag", `#version 450
#define SQUARE(x) ((x) * (x))
struct Ray { vec3 origin; };

float noise(vec2 p) {
    return fract(sin(dot(p, vec2(12.9, 78.2))) * 43758.5);
}

vec3 shade(Ray ray,
           vec2 uv)
{
    // } noise(uv) in a comment
    Ray next = Ray(ray.origin);
    if (uv.x > SQUARE(0.5)) { return vec3(fbm(uv)); }
    return mix(vec3(0.0), vec3(noise(uv)), smoothstep(0.0, 1.0, uv.y));
}

void main() { color = vec4(shade(Ray(vec3(0)), uv), 1.0) * texture(tex, uv); }
`)
	assert.ElementsMatch(t, []string{
		"type Ray 3-3", "function noise 5-7", "function shade 9-16", "function main 18-18",
	}, symbols)
	assert.Equal(t, []string{"shade>fbm:14", "shade>noise:15", "main>shade:18"}, calls)
}

func TestShaderExtractor_OwnFunctionNamedLikeABuiltin(t *testing.T) {
	_, calls := shaderOutline(t, "a.glsl", `float noise(vec3 p) { return p.x; }
vec4 textureNoTile(vec2 p) { return vec4(noise(p.xyx)); }
vec4 f(vec2 p) { return textureNoTile(p) + textureLod(s, p, 0.0) + texture2D(s, p); }
`)
	assert.Equal(t, []string{"textureNoTile>noise:2", "f>textureNoTile:3"}, calls)
}

func TestShaderExtractor_HLSLResourcesAndAttributes(t *testing.T) {
	symbols, calls := shaderOutline(t, "a.hlsl", `Texture2D<float4> Albedo : register(t0);
SamplerState Linear : register(s0);
cbuffer Frame : register(b0)
{
    float4x4 View;
};

[RootSignature(MainRS)]
float4 PSMain(
    in float2 uv : TEXCOORD0,
    in float4 pos : SV_Position) : SV_Target0
{
    return Tint(Albedo.Sample(Linear, uv)) * saturate(uv.x);
}

[numthreads(8, 8, 1)] void CSMain(uint3 id : SV_DispatchThreadID) { Blur(id.xy); }
`)
	assert.ElementsMatch(t, []string{
		"variable Albedo 1-1", "variable Linear 2-2", "type Frame 3-6",
		"function PSMain 8-14", "function CSMain 16-16",
	}, symbols)
	assert.Equal(t, []string{"PSMain>Tint:13", "CSMain>Blur:16"}, calls)
}

func TestShaderExtractor_InterfaceBlocksAndQualifiers(t *testing.T) {
	symbols, _ := shaderOutline(t, "a.vert", `
layout(std140, binding = 0) uniform Camera {
    mat4 view;
} camera;

layout(std430) readonly buffer Lights { vec4 lights[]; };

layout(location = 1) flat out highp vec3 vNormal;
uniform float exposure = 1.0;
`)
	assert.ElementsMatch(t, []string{
		"type Camera 2-4", "type Lights 6-6", "variable vNormal 8-8", "variable exposure 9-9",
	}, symbols)
}

func TestShaderExtractor_IgnoresComments(t *testing.T) {
	res, err := NewShaderExtractor().Extract("a.glsl", []byte(`/*
#include "old.glsl"
float gone(float x) { return x; }
uniform float unused;
*/
// #include "older.glsl"
  # include <lib/common.glsl> // shared
#include "new.glsl"
`))
	require.NoError(t, err)
	require.Len(t, res.Nodes, 1)
	var imports []string
	for _, e := range res.Edges {
		imports = append(imports, fmt.Sprintf("%s:%d", e.To, e.Line))
	}
	assert.Equal(t, []string{"unresolved::import::lib/common.glsl:7", "unresolved::import::new.glsl:8"}, imports)
}

func TestShaderExtractor_HeaderInEachPreprocessorBranch(t *testing.T) {
	symbols, calls := shaderOutline(t, "a.glsl", `#ifdef FAST
float blur(vec2 p) {
#else
float blurSlow(vec2 p) {
#endif
    return tap(p);
}
void main() { x = blur(uv); }
`)
	assert.Contains(t, symbols, "function blur 2-3")
	assert.Contains(t, symbols, "function main 8-8")
	assert.Equal(t, []string{"blurSlow>tap:6", "main>blur:8"}, calls)
}

func TestShaderExtractor_AttributesInABodyAreNoCalls(t *testing.T) {
	_, calls := shaderOutline(t, "a.hlsl", `float4 Blur(float2 uv) {
    float4 c = 0;
    [unroll(4)] for (int i = 0; i < 4; i++) c += Tap(uv, i);
    [loop][unroll( 8 )]
    for (int j = 0; j < 8; j++) c += weights[Slot(j)] * grid[0][Row(j)][Col(j)];
    if (uv.x > 0) [call_attr(1)] { c += table[Pick(1)]; }
    return c;
}
`)
	assert.Equal(t, []string{"Blur>Tap:3", "Blur>Slot:5", "Blur>Row:5", "Blur>Col:5", "Blur>Pick:6"}, calls)
}

func TestShaderExtractor_MoreConstructors(t *testing.T) {
	_, calls := shaderOutline(t, "a.frag", `vec4 f(vec2 p) {
    fixed4 a = fixed4(1, 0, 0, fixed(1));
    return texture(sampler2DShadow(t, s), p) + texture(sampler3D(t, s), p) + texture(isampler2D(t, s), p) +
        texture(sampler2DArray(t, s), p) + samplerFor(p);
}
`)
	assert.Equal(t, []string{"f>samplerFor:4"}, calls)
}

func TestShaderExtractor_HeaderStart(t *testing.T) {
	symbols, _ := shaderOutline(t, "a.hlsl", `CBUFFER_START(UnityPerMaterial)
    float4 _Color;
CBUFFER_END

float4 frag(v2f i) : SV_Target { return _Color; }
ENDHLSL_BLOCK
float4 next(v2f i) { return _Color; }

static
float4
split(v2f i) { return _Color; }
[numthreads(8, 8, 1)]
void CSMain() { }
`)
	assert.ElementsMatch(t, []string{
		"function frag 5-5", "function next 7-7", "function split 9-11", "function CSMain 12-13",
	}, symbols)
}
