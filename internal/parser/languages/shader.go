package languages

import (
	"bytes"
	"regexp"
	"sort"
	"strings"

	"github.com/zzet/gortex/internal/graph"
	"github.com/zzet/gortex/internal/parser"
)

// Shader covers GLSL and HLSL under one extractor — the syntaxes are
// close enough (C-like with `struct`, function signatures, `#include`)
// that splitting them buys nothing. Storage qualifiers for uniforms
// and attributes are surfaced as variable definitions so editors can
// jump to them.
var (
	shaderFuncRe   = regexp.MustCompile(`(?m)^[ \t]*(?:\[[^\]\n]*\]\s*)*(?:[A-Za-z_]\w*(?:<[^>\n]*>|\[\w*\])?\s+)+(\w+)\s*\(`)
	shaderBodyRe   = regexp.MustCompile(`^\s*(?::\s*\w+\s*)?\{`)
	shaderStructRe = regexp.MustCompile(`(?m)^[ \t]*(?:cbuffer|tbuffer|struct)\s+(\w+)`)
	// An interface block, such as `layout(std140) uniform Camera {`.
	shaderBlockRe = regexp.MustCompile(`(?m)^[ \t]*(?:layout\s*\([^)]*\)\s*)?(?:(?:` + shaderQualifiers + `)\s+)*(?:uniform|buffer|in|out)\s+(\w+)\s*\{`)
	// A global such as `layout(location = 0) flat in vec3 normal;`.
	shaderUniformRe = regexp.MustCompile(`(?m)^[ \t]*(?:layout\s*\([^)]*\)\s*)?(?:(?:` + shaderQualifiers + `)\s+)*(?:uniform|in|out|attribute|varying)\s+(?:\w+\s+)+(\w+)\s*[;\[=:]`)
	// An HLSL resource such as `Texture2D<float4> albedo : register(t0);`.
	shaderResourceRe = regexp.MustCompile(`(?m)^[ \t]*[A-Za-z_]\w*(?:\s*<[^>\n]*>)?\s+(\w+)\s*(?:\[\w*\]\s*)?:\s*register\s*\(`)
	shaderIncludeRe  = regexp.MustCompile(`(?m)^[ \t]*#[ \t]*include\s+(?:"([^"\n]+)"|<([^>\n]+)>)`)
	shaderMacroRe    = regexp.MustCompile(`(?m)^[ \t]*#[ \t]*define\s+(\w+)\(`)
	// A line with nothing but a macro, such as CBUFFER_END.
	shaderMacroLineRe = regexp.MustCompile(`^[A-Z][A-Z0-9_]*$`)
	shaderCallRe      = regexp.MustCompile(`\b([A-Za-z_]\w*)\s*\(`)
)

const shaderQualifiers = `flat|smooth|noperspective|centroid|sample|patch|invariant|precise|coherent|volatile|restrict|readonly|writeonly|highp|mediump|lowp|const|static|extern|shared`

// ShaderExtractor extracts GLSL / HLSL source using regex.
type ShaderExtractor struct{}

func NewShaderExtractor() *ShaderExtractor { return &ShaderExtractor{} }

func (e *ShaderExtractor) Language() string { return "shader" }
func (e *ShaderExtractor) Extensions() []string {
	return []string{
		".glsl", ".vert", ".frag", ".geom", ".comp", ".tesc", ".tese",
		".hlsl", ".fx", ".fxh", ".hlsli", ".psh",
	}
}

func (e *ShaderExtractor) Extract(filePath string, src []byte) (*parser.ExtractionResult, error) {
	lines := strings.Split(string(src), "\n")
	result := &parser.ExtractionResult{}

	fileNode := &graph.Node{
		ID: filePath, Kind: graph.KindFile, Name: filePath,
		FilePath: filePath, StartLine: 1, EndLine: len(lines),
		Language: "shader",
	}
	result.Nodes = append(result.Nodes, fileNode)

	seen := make(map[string]bool)
	add := func(name string, kind graph.NodeKind, start, end int) {
		if name == "" || isShaderKeyword(name) {
			return
		}
		id := filePath + "::" + name
		if seen[id] {
			return
		}
		seen[id] = true
		result.Nodes = append(result.Nodes, &graph.Node{
			ID: id, Kind: kind, Name: name,
			FilePath: filePath, StartLine: start, EndLine: end,
			Language: "shader",
		})
		result.Edges = append(result.Edges, &graph.Edge{
			From: fileNode.ID, To: id, Kind: graph.EdgeDefines,
			FilePath: filePath, Line: start,
		})
	}

	raw := src
	src = ceeSafeMaskTrivia(src)
	starts := lineStartOffsets(src)
	lineOf := func(off int) int { return lineForOffset(starts, off) }

	defined := make(map[string]bool)
	var funcs []shaderFunc
	for _, m := range shaderFuncRe.FindAllSubmatchIndex(src, -1) {
		name := string(src[m[2]:m[3]])
		if isShaderKeyword(name) {
			continue
		}
		params := ahkClose(src, m[1]-1)
		body := shaderBodyRe.FindIndex(src[params:])
		if body == nil {
			continue
		}
		defined[name] = true
		funcs = append(funcs, shaderFunc{name: name, start: shaderHeaderStart(src, m[0], m[2]), at: m[2], end: ahkClose(src, params+body[1]-1)})
	}
	for i := range funcs {
		f := &funcs[i]
		// With a brace in each branch of an #if, the function doesn't close.
		if i+1 < len(funcs) && f.end > funcs[i+1].start {
			f.end = funcs[i+1].start
		}
		add(f.name, graph.KindFunction, lineOf(f.start), lineOf(max(f.end-1, f.start)))
	}

	types := make(map[string]bool)
	for _, re := range []*regexp.Regexp{shaderStructRe, shaderBlockRe} {
		for _, m := range re.FindAllSubmatchIndex(src, -1) {
			name := string(src[m[2]:m[3]])
			types[name] = true
			line := lineOf(m[0])
			end := line
			if open := bytes.IndexAny(src[m[3]:], "{;"); open >= 0 && src[m[3]+open] == '{' {
				end = lineOf(ahkClose(src, m[3]+open) - 1)
			}
			add(name, graph.KindType, line, end)
		}
	}
	for _, re := range []*regexp.Regexp{shaderUniformRe, shaderResourceRe} {
		for _, m := range re.FindAllSubmatchIndex(src, -1) {
			// A parameter such as `in float2 uv : TEXCOORD0` may have a line of its own.
			if i := sort.Search(len(funcs), func(i int) bool { return funcs[i].end > m[0] }); i < len(funcs) && funcs[i].start <= m[0] {
				continue
			}
			line := lineOf(m[0])
			add(string(src[m[2]:m[3]]), graph.KindVariable, line, line)
		}
	}

	for _, m := range shaderIncludeRe.FindAllSubmatchIndex(raw, -1) {
		// The path is a string, so it is blank in src. The # is not, unless
		// the line is a comment.
		if src[bytes.IndexByte(raw[m[0]:], '#')+m[0]] != '#' {
			continue
		}
		target := ""
		if m[2] >= 0 {
			target = string(raw[m[2]:m[3]])
		} else {
			target = string(raw[m[4]:m[5]])
		}
		result.Edges = append(result.Edges, &graph.Edge{
			From: fileNode.ID, To: "unresolved::import::" + target,
			Kind: graph.EdgeImports, FilePath: filePath, Line: lineOf(m[0]),
		})
	}

	macros := make(map[string]bool)
	for _, m := range shaderMacroRe.FindAllSubmatchIndex(src, -1) {
		macros[string(src[m[2]:m[3]])] = true
	}
	next := 0
	for _, m := range shaderCallRe.FindAllSubmatchIndex(src, -1) {
		for next < len(funcs) && funcs[next].end <= m[2] {
			next++
		}
		if next == len(funcs) {
			break
		}
		name := string(src[m[2]:m[3]])
		caller := funcs[next]
		if m[2] <= caller.at || name == caller.name || types[name] || macros[name] ||
			isShaderKeyword(name) || !defined[name] && isShaderBuiltin(name) {
			continue
		}
		// `texture.Sample(…)` calls a method of a built-in type.
		before := bytes.TrimRight(src[:m[2]], " \t")
		if bytes.HasSuffix(before, []byte(".")) || shaderAttribute(src, len(before)-1, m[1]-1) {
			continue
		}
		result.Edges = append(result.Edges, &graph.Edge{
			From: filePath + "::" + caller.name, To: "unresolved::" + name,
			Kind: graph.EdgeCalls, FilePath: filePath, Line: lineOf(m[2]),
		})
	}

	return result, nil
}

// shaderFunc is a function definition with its byte range and the offset of its name.
type shaderFunc struct {
	name           string
	start, at, end int
}

// shaderHeaderStart returns where the header of a function starts, given its
// match from start to the name. A macro line above it, such as CBUFFER_END,
// matches like a return type but is no part of the header.
func shaderHeaderStart(src []byte, start, name int) int {
	for {
		nl := bytes.IndexByte(src[start:name], '\n')
		if nl < 0 {
			return start
		}
		line := bytes.TrimSpace(src[start : start+nl])
		rest := src[start+nl+1 : name]
		blank := len(bytes.TrimSpace(rest[:max(bytes.IndexByte(rest, '\n'), 0)])) == 0 && bytes.IndexByte(rest, '\n') >= 0
		if len(line) > 0 && !blank && !shaderMacroLineRe.Match(line) || len(bytes.TrimSpace(rest)) == 0 {
			return start
		}
		start += nl + 1
	}
}

// shaderAttribute reports whether the name with its parenthesis at open is an
// attribute, as in `[unroll(4)] for (…)`, given the offset before the name. An
// index such as `weights[slot(i)]` is none.
func shaderAttribute(src []byte, before, open int) bool {
	if before < 0 || src[before] != '[' {
		return false
	}
	after := bytes.TrimLeft(src[ahkClose(src, open):], " \t\r\n")
	if len(after) == 0 || after[0] != ']' {
		return false
	}
	after = bytes.TrimLeft(after[1:], " \t\r\n")
	if len(after) == 0 || !isShaderWord(after[0]) && after[0] != '[' && after[0] != '{' {
		return false
	}
	// `a[f(i)][j]` is followed by a bracket too, but has a value in front.
	prev := bytes.TrimRight(src[:before], " \t\r\n")
	return after[0] != '[' || len(prev) == 0 || !isShaderWord(prev[len(prev)-1]) && prev[len(prev)-1] != ']'
}

func isShaderWord(c byte) bool {
	return c == '_' || c >= '0' && c <= '9' || c >= 'A' && c <= 'Z' || c >= 'a' && c <= 'z'
}

// shaderBuiltinTypeRe matches the constructors of the built-in types.
var shaderBuiltinTypeRe = regexp.MustCompile(`^(?:[biud]?vec[234]|d?mat[234](?:x[234])?|(?:float|half|fixed|double|int|uint|bool|min16float|min16u?int|min10float|min12int|u?int16_t|u?int64_t|float16_t)(?:[1-4](?:x[1-4])?)?|[iu]?sampler(?:1D|2D|3D|Cube|2DRect|2DMS|Buffer)(?:Array)?(?:Shadow)?)$`)

// shaderBuiltinFuncRe matches the families of built-in functions with many variants.
var shaderBuiltinFuncRe = regexp.MustCompile(`^(?:(?:texture|shadow)(?:1D|2D|3D|Cube|2DRect)?(?:Array|Proj|Lod|Grad|Bias|Fetch|Offsets?|Size|Samples|Gather|QueryLod|QueryLevels|EXT|ARB)*|texelFetch(?:Offset)?|image(?:Load|Store|Size|Samples|Atomic\w+)|atomic(?:Counter\w*|Add|Min|Max|And|Or|Xor|Exchange|CompSwap)|subgroup[A-Z]\w*|Interlocked[A-Z]\w*|Wave(?:Is|Get|Active|All|Read|Prefix|Multi)\w*)$`)

// isShaderBuiltin reports whether name is a function of GLSL or HLSL itself.
func isShaderBuiltin(name string) bool {
	return shaderBuiltins[name] || shaderBuiltinTypeRe.MatchString(name) || shaderBuiltinFuncRe.MatchString(name)
}

var shaderBuiltins = func() map[string]bool {
	set := make(map[string]bool)
	for _, name := range strings.Fields(`
		abs acos acosh all any asin asinh atan atan2 atanh ceil clamp cos cosh cross degrees determinant distance dot
		exp exp2 faceforward floor fma fract frac fwidth inversesqrt rsqrt isinf isnan isfinite ldexp frexp length lerp
		log log10 log2 max min mix mod modf fmod normalize outerProduct pow radians reflect refract round roundEven rcp
		saturate sign sin sincos sinh smoothstep sqrt step tan tanh transpose inverse trunc mul mad lit dst noise
		dFdx dFdy dFdxFine dFdyFine dFdxCoarse dFdyCoarse fwidthFine fwidthCoarse ddx ddy ddx_fine ddy_fine ddx_coarse ddy_coarse
		equal notEqual lessThan lessThanEqual greaterThan greaterThanEqual not matrixCompMult
		floatBitsToInt floatBitsToUint intBitsToFloat uintBitsToFloat asfloat asint asuint asdouble f16tof32 f32tof16
		packHalf2x16 unpackHalf2x16 packUnorm2x16 unpackUnorm2x16 packSnorm2x16 unpackSnorm2x16 packUnorm4x8 unpackUnorm4x8
		packSnorm4x8 unpackSnorm4x8 packDouble2x32 unpackDouble2x32
		bitCount bitfieldExtract bitfieldInsert bitfieldReverse findLSB findMSB countbits reversebits firstbithigh firstbitlow
		uaddCarry usubBorrow umulExtended imulExtended
		barrier memoryBarrier memoryBarrierBuffer memoryBarrierShared memoryBarrierImage groupMemoryBarrier
		GroupMemoryBarrier GroupMemoryBarrierWithGroupSync DeviceMemoryBarrier DeviceMemoryBarrierWithGroupSync
		AllMemoryBarrier AllMemoryBarrierWithGroupSync
		EmitVertex EndPrimitive EmitStreamVertex EndStreamPrimitive ftransform
		interpolateAtCentroid interpolateAtSample interpolateAtOffset
		EvaluateAttributeAtCentroid EvaluateAttributeAtSample EvaluateAttributeSnapped
		clip abort errorf printf NonUniformResourceIndex nonuniformEXT D3DCOLORtoUBYTE4 msad4
		tex1D tex1Dlod tex2D tex2Dlod tex2Dgrad tex2Dbias tex2Dproj tex2Dfetch tex2Dsize tex2Doffset tex2Dlodoffset
		tex2Dgather tex2DgatherR tex2DgatherG tex2DgatherB tex2DgatherA tex2Dstore
		tex3D tex3Dlod tex3Dfetch tex3Dstore texCUBE texCUBElod texCUBEbias
		TraceRay traceRayEXT ReportHit CallShader IgnoreHit AcceptHitAndEndSearch DispatchRaysIndex
		register packoffset numthreads defined
	`) {
		set[name] = true
	}
	return set
}()

func isShaderKeyword(s string) bool {
	switch s {
	case "if", "else", "for", "while", "do", "switch", "case", "default",
		"break", "continue", "return", "discard", "void", "bool", "int",
		"uint", "float", "double", "vec2", "vec3", "vec4", "mat2", "mat3",
		"mat4", "sampler2D", "samplerCube", "struct", "uniform", "in", "out",
		"inout", "attribute", "varying", "const", "layout", "buffer":
		return true
	}
	return false
}

var _ parser.Extractor = (*ShaderExtractor)(nil)
