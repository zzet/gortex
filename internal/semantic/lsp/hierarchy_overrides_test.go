package lsp

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/zzet/gortex/internal/graph"
	"github.com/zzet/gortex/internal/graph/store_sqlite"
)

const cppOverrideRepo = "repo"

type cppOverrideFixture struct {
	root         string
	nodes        []*graph.Node
	typesByURI   map[string]TypeHierarchyItem
	baseType     TypeHierarchyItem
	derivedTypes []TypeHierarchyItem
	baseMethod   Location
	baseMethodID string
	childIDs     []string
	returned     []Location
	wantEdges    []string
}

func (f *cppOverrideFixture) addClass(t *testing.T, name, parent, definition string) TypeHierarchyItem {
	t.Helper()
	header := name + ".h"
	file := scopedPath(cppOverrideRepo, header)
	meta := map[string]any{"type_flavor": "class"}
	line := 1
	if parent != "" {
		meta["scope_parent"] = parent
		definition = fmt.Sprintf("#include %q\n%s", parent+".h", definition)
		line = 2
	}
	require.NoError(t, os.WriteFile(filepath.Join(f.root, header), []byte(definition), 0o644))
	f.nodes = append(f.nodes, &graph.Node{
		ID: file + "::" + name, RepoPrefix: cppOverrideRepo, Kind: graph.KindType, Name: name,
		FilePath: file, StartLine: line, EndLine: line, Language: "cpp", Meta: meta,
	})
	selection := Range{
		Start: Position{Line: line - 1, Character: len("class ")},
		End:   Position{Line: line - 1, Character: len("class " + name)},
	}
	item := TypeHierarchyItem{
		Name: name, Kind: 5, URI: pathToURI(filepath.Join(f.root, header)),
		Range: selection, SelectionRange: selection, Data: json.RawMessage(fmt.Sprintf("%q", name)),
	}
	f.typesByURI[item.URI] = item
	return item
}

func (f *cppOverrideFixture) addMethod(owner, namespace, parameter string, line int) (*graph.Node, Location) {
	rel := owner + ".cpp"
	file := scopedPath(cppOverrideRepo, rel)
	id := file + "::" + owner + ".Tick"
	if line > 2 {
		id += fmt.Sprintf("_L%d", line)
	}
	meta := map[string]any{
		"receiver": owner, "scope_class": owner, "return_type": "void",
		"cpp_sig": "1", "cpp_param_types": parameter, "cpp_req_params": 1,
	}
	if namespace != "" {
		meta["scope_ns"] = namespace
	}
	node := &graph.Node{
		ID: id, RepoPrefix: cppOverrideRepo, Kind: graph.KindMethod, Name: "Tick",
		FilePath: file, StartLine: line, EndLine: line, Language: "cpp", Meta: meta,
	}
	f.nodes = append(f.nodes, node)
	column := len("void " + owner + "::")
	if namespace != "" {
		column += len(namespace + "::")
	}
	return node, Location{URI: pathToURI(filepath.Join(f.root, rel)), Range: Range{
		Start: Position{Line: line - 1, Character: column},
		End:   Position{Line: line - 1, Character: column + len("Tick")},
	}}
}

func newCppOverrideFixture(t *testing.T) *cppOverrideFixture {
	t.Helper()
	f := &cppOverrideFixture{root: t.TempDir(), typesByURI: make(map[string]TypeHierarchyItem)}
	require.NoError(t, os.WriteFile(filepath.Join(f.root, "compile_flags.txt"), []byte("-std=c++17\n"), 0o644))
	f.baseType = f.addClass(t, "Base", "", "class Base { public: virtual void Tick(float dt); };\n")
	require.NoError(t, os.WriteFile(filepath.Join(f.root, "Base.cpp"), []byte("#include \"Base.h\"\nvoid Base::Tick(float dt) {}\n"), 0o644))
	base, site := f.addMethod("Base", "", "float", 2)
	f.baseMethod, f.baseMethodID = site, base.ID

	// These nodes mirror the extractor's split declarations and definitions.
	// In particular, the translation units have methods without member_of edges.
	for i := 1; i <= 10; i++ {
		name := fmt.Sprintf("Derived%d", i)
		header := fmt.Sprintf("class %s : public Base { public: void Tick(float dt) override; };\n", name)
		source := fmt.Sprintf("#include %q\nvoid %s::Tick(float dt) { Base::Tick(dt); }\n", name+".h", name)
		if i == 1 {
			header = "class Derived1 : public Base { public: void Tick(float dt) override; void Tick(int dt); };\n"
			source += "void Derived1::Tick(int dt) {}\n"
			f.addMethod(name, "", "int", 3)
		}
		f.derivedTypes = append(f.derivedTypes, f.addClass(t, name, "Base", header))
		require.NoError(t, os.WriteFile(filepath.Join(f.root, name+".cpp"), []byte(source), 0o644))
		child, definition := f.addMethod(name, "", "float", 2)
		f.returned = append(f.returned, definition)
		f.childIDs = append(f.childIDs, child.ID)
		f.wantEdges = append(f.wantEdges, child.ID+" -> "+base.ID)
	}

	unrelated := "namespace Other { class Unrelated { public: void Tick(float dt); }; }\nvoid Other::Unrelated::Tick(float dt) {}\n"
	require.NoError(t, os.WriteFile(filepath.Join(f.root, "Unrelated.cpp"), []byte(unrelated), 0o644))
	_, decoy := f.addMethod("Unrelated", "Other", "float", 2)
	foreign := decoy
	foreignPath := filepath.Join(t.TempDir(), "Unrelated.cpp")
	require.NoError(t, os.WriteFile(foreignPath, []byte(unrelated), 0o644))
	foreign.URI = pathToURI(foreignPath)
	// This declaration has no graph node. The same file's method is on
	// the next line, so a nearest-callable lookup would pick the decoy.
	declaration := strings.Index(unrelated, "Tick")
	decoy.Range = Range{Start: Position{Character: declaration}, End: Position{Character: declaration + len("Tick")}}
	f.returned = append(f.returned, f.returned[0], foreign, decoy)
	return f
}

func (f *cppOverrideFixture) server(t *testing.T, calls *atomic.Int64, unrelatedTypes bool) *fakeLSPServer {
	t.Helper()
	server := newFakeLSPServer()
	server.handle("textDocument/prepareTypeHierarchy", func(raw json.RawMessage) (any, *jsonRPCError) {
		var params TypeHierarchyPrepareParams
		if !assert.NoError(t, json.Unmarshal(raw, &params)) {
			return nil, nil
		}
		item, ok := f.typesByURI[params.TextDocument.URI]
		if !ok {
			return nil, nil
		}
		return []TypeHierarchyItem{item}, nil
	})
	server.handle("typeHierarchy/supertypes", func(raw json.RawMessage) (any, *jsonRPCError) {
		var params TypeHierarchySupertypesParams
		if !assert.NoError(t, json.Unmarshal(raw, &params)) || unrelatedTypes || params.Item.Name == f.baseType.Name ||
			string(params.Item.Data) != fmt.Sprintf("%q", params.Item.Name) {
			return nil, nil
		}
		return []TypeHierarchyItem{f.baseType}, nil
	})
	server.handle("typeHierarchy/subtypes", func(raw json.RawMessage) (any, *jsonRPCError) {
		var params TypeHierarchySubtypesParams
		if !assert.NoError(t, json.Unmarshal(raw, &params)) || unrelatedTypes || params.Item.Name != f.baseType.Name ||
			string(params.Item.Data) != string(f.baseType.Data) {
			return nil, nil
		}
		return f.derivedTypes, nil
	})
	server.handle("textDocument/hover", func(json.RawMessage) (any, *jsonRPCError) { return nil, nil })
	server.handle("textDocument/implementation", func(raw json.RawMessage) (any, *jsonRPCError) {
		calls.Add(1)
		var params ImplementationParams
		if !assert.NoError(t, json.Unmarshal(raw, &params)) ||
			!assert.Equal(t, f.baseMethod.URI, params.TextDocument.URI) ||
			!assert.Equal(t, f.baseMethod.Range.Start, params.Position) {
			return nil, nil
		}
		return f.returned, nil
	})
	return server
}

func TestLSP_Provider_StoresCompilerConfirmedCppOverrides(t *testing.T) {
	for _, tc := range []struct {
		name, sweep, language         string
		clangd, hierarchy, cap, heavy bool
		unrelatedTypes, wantOverrides bool
	}{
		{name: "default demand", clangd: true, hierarchy: true, cap: true, heavy: true, wantOverrides: true},
		{name: "different provider", hierarchy: true, cap: true, heavy: true},
		{name: "non C++ language", language: "objcpp", clangd: true, hierarchy: true, cap: true, heavy: true},
		{name: "implementation unavailable", clangd: true, hierarchy: true, heavy: true},
		{name: "hierarchy unavailable", clangd: true, cap: true, heavy: true},
		{name: "no compiler confirmed hierarchy", unrelatedTypes: true, clangd: true, hierarchy: true, cap: true, heavy: true},
		{name: "no heavy requests", clangd: true, hierarchy: true, cap: true},
		{name: "sweep off", sweep: "off", clangd: true, hierarchy: true, cap: true, heavy: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv(SweepEnv, tc.sweep)
			f := newCppOverrideFixture(t)
			store, err := store_sqlite.Open(filepath.Join(t.TempDir(), "overrides.sqlite"))
			require.NoError(t, err)
			defer store.Close()
			language := "cpp"
			if tc.language != "" {
				language = tc.language
				for _, node := range f.nodes {
					node.Language = language
				}
			}
			store.AddBatch(f.nodes, nil)

			var calls atomic.Int64
			p, cleanup := providerWithFakeServer(t, f.server(t, &calls, tc.unrelatedTypes), []string{language})
			defer cleanup()
			if tc.clangd {
				p.command, p.spec = "clangd", SpecByName("clangd")
			}
			p.caps.CallHierarchyProvider = nil
			if !tc.hierarchy {
				p.caps.TypeHierarchyProvider = nil
			}
			if tc.cap {
				p.caps.ImplementationProvider = true
			}
			p.noHeavyRequests = !tc.heavy

			ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
			defer cancel()
			result, err := p.EnrichRepoContext(ctx, store, cppOverrideRepo, f.root, nil)
			require.NoError(t, err)
			require.False(t, result.Partial)

			switch {
			case !tc.hierarchy || tc.unrelatedTypes || tc.sweep == "off":
				assert.Empty(t, storedHierarchyEndpoints(store, graph.EdgeExtends))
			case tc.heavy:
				assert.Len(t, storedHierarchyEndpoints(store, graph.EdgeExtends), 10, "type hierarchy must work before exercising method overrides")
			}
			all := storedHierarchyEndpoints(store, graph.EdgeOverrides)
			if !tc.wantOverrides {
				assert.Zero(t, calls.Load(), "this mode must not add method implementation requests")
				assert.Empty(t, all)
				return
			}
			assert.EqualValues(t, 1, calls.Load(), "one request for the verified base method, regardless of the number of derived methods")
			assert.ElementsMatch(t, f.wantEdges, all)
			assertCppOverrideAdjacency(t, store, f)
		})
	}
}

func storedHierarchyEndpoints(store graph.Store, kind graph.EdgeKind) []string {
	var pairs []string
	for edge := range store.EdgesByKind(kind) {
		pairs = append(pairs, edge.From+" -> "+edge.To)
	}
	return pairs
}

func assertCppOverrideAdjacency(t *testing.T, store graph.Store, f *cppOverrideFixture) {
	t.Helper()
	var children []string
	for _, edge := range store.GetInEdges(f.baseMethodID) {
		if edge.Kind != graph.EdgeOverrides {
			continue
		}
		children = append(children, edge.From+" -> "+edge.To)
		assert.Equal(t, graph.OriginLSPDispatch, edge.Origin)
		assert.Equal(t, "lsp-clangd", edge.Meta["semantic_source"])
	}
	assert.ElementsMatch(t, f.wantEdges, children, "incoming rows on the base")
	for i, childID := range f.childIDs {
		var parents []string
		for _, edge := range store.GetOutEdges(childID) {
			if edge.Kind == graph.EdgeOverrides {
				parents = append(parents, edge.From+" -> "+edge.To)
			}
		}
		assert.Equal(t, []string{f.wantEdges[i]}, parents, "outgoing rows on %s", childID)
	}
}
