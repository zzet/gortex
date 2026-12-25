//go:build !gortex_mcp_sharded || gortex_mcp_shard1

package mcp

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"sort"
	"strings"
	"sync"
	"testing"
	"time"

	mcplib "github.com/mark3labs/mcp-go/mcp"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap"

	"github.com/zzet/gortex/internal/config"
	"github.com/zzet/gortex/internal/graph"
	"github.com/zzet/gortex/internal/indexer"
	"github.com/zzet/gortex/internal/query"
	"github.com/zzet/gortex/internal/search"
)

func setupCppRenameServer(t *testing.T, files map[string]string) (*Server, string) {
	t.Helper()
	dir := t.TempDir()
	for name, src := range files {
		require.NoError(t, os.WriteFile(filepath.Join(dir, name), []byte(src), 0o644))
	}
	g := graph.New()
	idx := indexer.New(g, testRegistry(), config.Default().Index, zap.NewNop())
	_, err := idx.Index(dir)
	require.NoError(t, err)
	idx.ResolveAll()
	srv := NewServer(query.NewEngine(g), g, idx, nil, zap.NewNop(), nil)
	srv.RunAnalysis()
	return srv, dir
}

func cppFamilyFiles() map[string]string {
	derivedH := func(name string) string {
		return "#pragma once\n#include \"Base.h\"\nclass " + name + " : public Base {\npublic:\n    void Tick(float Dt) override;\n};\n"
	}
	derivedCpp := func(name string) string {
		return "#include \"" + name + ".h\"\nvoid " + name + "::Tick(float Dt)\n{\n    Base::Tick(Dt);\n}\n"
	}
	return map[string]string{
		"Base.h":     "#pragma once\nclass Base {\npublic:\n    virtual ~Base() = default;\n    virtual void Tick(float Dt);\n};\n",
		"Base.cpp":   "#include \"Base.h\"\nvoid Base::Tick(float Dt)\n{\n}\n",
		"DPlain.h":   derivedH("DPlain"),
		"DPlain.cpp": derivedCpp("DPlain"),
		"DOther.h":   derivedH("DOther"),
		"DOther.cpp": derivedCpp("DOther"),
		"Driver.cpp": "#include \"Base.h\"\nvoid Drive(Base& B)\n{\n    B.Tick(0.5f);\n}\n",
	}
}

// cppRenameFiles reads every fixture file back from disk.
func cppRenameFiles(t *testing.T, dir string, files map[string]string) map[string]string {
	t.Helper()
	out := make(map[string]string, len(files))
	for name := range files {
		b, err := os.ReadFile(filepath.Join(dir, name))
		require.NoError(t, err)
		out[name] = string(b)
	}
	return out
}

func renameEditSites(t *testing.T, resp map[string]any) []string {
	t.Helper()
	raw, ok := resp["edits"].([]any)
	require.True(t, ok, "edits: %v", resp["edits"])
	var sites []string
	for _, e := range raw {
		m := e.(map[string]any)
		sites = append(sites, fmt.Sprintf("%s:%v", m["file"], m["line"]))
	}
	sort.Strings(sites)
	return sites
}

// An out-of-line C++ method has its declaration in the class body, which is
// not a graph node. Renaming the definition alone produced
// "out-of-line definition does not match any declaration".
func TestRenameSymbol_CppOutOfLineMethodRenamesDeclaration(t *testing.T) {
	files := map[string]string{
		"Hero.h":   "#pragma once\nclass Hero {\npublic:\n    // GetHealth( is mentioned in a comment too.\n    int GetHealth() const;\n    int Twice() const { return GetHealth() * 2; }\n};\n",
		"Hero.cpp": "#include \"Hero.h\"\nint Hero::GetHealth() const\n{\n    return 1;\n}\n",
		"User.cpp": "#include \"Hero.h\"\nint Read(Hero& H)\n{\n    return H.GetHealth();\n}\n",
	}
	srv, dir := setupCppRenameServer(t, files)

	res := callToolByName(t, srv, context.Background(), "rename_symbol", map[string]any{
		"id": "Hero.cpp::Hero.GetHealth", "new_name": "GetHitPoints", "dry_run": true,
	})
	resp := decodeRenameResp(t, res)
	assert.Equal(t, "would_apply", resp["status"])
	// Hero.h:6 is the inline caller, a usage rather than a second declaration.
	assert.Equal(t, []string{"Hero.cpp:2", "Hero.h:5", "Hero.h:6", "User.cpp:4"}, renameEditSites(t, resp))

	res = callToolByName(t, srv, context.Background(), "rename_symbol", map[string]any{
		"id": "Hero.cpp::Hero.GetHealth", "new_name": "GetHitPoints",
	})
	resp = decodeRenameResp(t, res)
	assert.Equal(t, "applied", resp["status"])
	got := cppRenameFiles(t, dir, files)
	assert.Contains(t, got["Hero.h"], "    int GetHitPoints() const;\n")
	assert.Contains(t, got["Hero.h"], "// GetHealth( is mentioned", "a comment is not the declaration")
	assert.Contains(t, got["Hero.h"], "{ return GetHitPoints() * 2; }")
	assert.Contains(t, got["Hero.cpp"], "int Hero::GetHitPoints() const\n")
	assert.Contains(t, got["User.cpp"], "return H.GetHitPoints();")
}

// addCppOverrideFamilyEdges adds what the clangd pass contributes to
// cppFamilyFiles: the overrides edges, the resolved virtual call in Drive,
// and the dispatch callers clangd 23 reports for an override (every caller
// of Base::Tick, here the qualified Base::Tick(Dt) in DOther's body).
func addCppOverrideFamilyEdges(srv *Server) {
	for _, d := range []string{"DPlain", "DOther"} {
		srv.graph.AddEdge(&graph.Edge{From: d + ".cpp::" + d + ".Tick", To: "Base.cpp::Base.Tick",
			Kind: graph.EdgeOverrides, FilePath: d + ".cpp", Line: 2, Origin: graph.OriginLSPDispatch})
	}
	srv.graph.AddEdge(&graph.Edge{From: "Driver.cpp::Drive", To: "Base.cpp::Base.Tick",
		Kind: graph.EdgeCalls, FilePath: "Driver.cpp", Line: 4, Origin: graph.OriginLSPResolved})
	srv.graph.AddEdge(&graph.Edge{From: "DOther.cpp::DOther.Tick", To: "DPlain.cpp::DPlain.Tick",
		Kind: graph.EdgeCalls, FilePath: "DOther.cpp", Line: 4, Origin: graph.OriginLSPResolved})
}

// Renaming one override alone leaves an `override` that overrides nothing,
// and the sibling definitions the old rename touched (through the dispatch
// call edges) were renamed without their declarations. The whole family is
// renamed together: every definition, declaration and call.
func TestRenameSymbol_CppOverrideFamilyRenamedTogether(t *testing.T) {
	files := cppFamilyFiles()
	srv, dir := setupCppRenameServer(t, files)
	addCppOverrideFamilyEdges(srv)

	res := callToolByName(t, srv, context.Background(), "rename_symbol", map[string]any{
		"id": "DPlain.cpp::DPlain.Tick", "new_name": "Step", "dry_run": true,
	})
	resp := decodeRenameResp(t, res)
	assert.Equal(t, []string{
		"Base.cpp:2", "Base.h:5",
		"DOther.cpp:2", "DOther.cpp:4", "DOther.h:5",
		"DPlain.cpp:2", "DPlain.cpp:4", "DPlain.h:5",
		"Driver.cpp:4",
	}, renameEditSites(t, resp))

	// The base method gives the same plan.
	res = callToolByName(t, srv, context.Background(), "rename_symbol", map[string]any{
		"id": "Base.cpp::Base.Tick", "new_name": "Step",
	})
	resp = decodeRenameResp(t, res)
	assert.Equal(t, "applied", resp["status"])
	for name, src := range cppRenameFiles(t, dir, files) {
		assert.NotContains(t, src, "Tick", "%s still names Tick:\n%s", name, src)
	}
	got := cppRenameFiles(t, dir, files)
	assert.Contains(t, got["Base.h"], "    virtual void Step(float Dt);\n")
	assert.Contains(t, got["DOther.h"], "    void Step(float Dt) override;\n")
	assert.Contains(t, got["DOther.cpp"], "    Base::Step(Dt);\n")
}

func TestRenameSymbol_CppRefusesIncompleteRename(t *testing.T) {
	cases := []struct {
		name   string
		files  map[string]string
		edges  bool
		target string
		reason string
	}{
		{
			name:   "override whose base method is not in the graph",
			files:  cppFamilyFiles(),
			target: "DPlain.cpp::DPlain.Tick",
			reason: "declared override",
		},
		{
			name:   "virtual method of a class with subclasses but no override edges",
			files:  cppFamilyFiles(),
			target: "Base.cpp::Base.Tick",
			reason: "is virtual",
		},
		{
			// clang-format wraps a long parameter list, which puts
			// `override` on a later line than the name.
			name: "wrapped override whose base method is not in the graph",
			files: map[string]string{
				"Hero.h":   "#pragma once\n#include \"GameFramework/Pawn.h\"\nclass AHero : public APawn {\npublic:\n    void SetupPlayerInputComponent(\n        class UInputComponent* PlayerInputComponent) override;\n};\n",
				"Hero.cpp": "#include \"Hero.h\"\nvoid AHero::SetupPlayerInputComponent(class UInputComponent* PlayerInputComponent)\n{\n}\n",
			},
			target: "Hero.cpp::AHero.SetupPlayerInputComponent",
			reason: "declared override",
		},
		{
			name: "virtual on the line before the name, class with subclasses",
			files: func() map[string]string {
				f := cppFamilyFiles()
				f["Base.h"] = "#pragma once\nclass Base {\npublic:\n    virtual ~Base() = default;\n    virtual\n    void Tick(float Dt);\n};\n"
				return f
			}(),
			target: "Base.cpp::Base.Tick",
			reason: "is virtual",
		},
		{
			name: "overloaded declaration",
			files: map[string]string{
				"Hero.h":   "#pragma once\nclass Hero {\npublic:\n    void Set(int V);\n    void Set(float V);\n};\n",
				"Hero.cpp": "#include \"Hero.h\"\nvoid Hero::Set(int V) {}\nvoid Hero::Set(float V) {}\n",
			},
			target: "Hero.cpp::Hero.Set",
			reason: "overloaded",
		},
		{
			// DOther's header is not indexed (outside the repository, or a
			// class head the extractor misses), so DOther's declaration
			// cannot be found.
			name: "family member whose class is not in the graph",
			files: func() map[string]string {
				f := cppFamilyFiles()
				delete(f, "DOther.h")
				return f
			}(),
			edges:  true,
			target: "DPlain.cpp::DPlain.Tick",
			reason: "cannot find class DOther",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			srv, dir := setupCppRenameServer(t, tc.files)
			if tc.edges {
				addCppOverrideFamilyEdges(srv)
			}
			for _, dryRun := range []bool{true, false} {
				res := callToolByName(t, srv, context.Background(), "rename_symbol", map[string]any{
					"id": tc.target, "new_name": "Renamed", "dry_run": dryRun,
				})
				require.True(t, res.IsError, "dry_run=%v: a partial rename was offered: %v", dryRun, res.Content)
				assert.Contains(t, res.Content[0].(mcplib.TextContent).Text, tc.reason)
			}
			assert.Equal(t, tc.files, cppRenameFiles(t, dir, tc.files), "a refused rename writes nothing")
		})
	}
}

// The declaration text runs from the end of the previous member to the `;` or
// `{` that ends this one, outside parentheses and without comments.
func TestCppClassBodyDeclarationsReadsWholeDeclaration(t *testing.T) {
	src := []string{
		"class A : public B {",
		"public:",
		"    void Other(); // virtual Tick( in a comment",
		"    UFUNCTION()",
		"    virtual",
		"    void Tick(",
		"        std::vector<int> V = {}) override;",
		"    void Done() final;",
		"};",
	}
	got := cppClassBodyDeclarations(src, 1, len(src), "Tick")
	require.Len(t, got, 1)
	assert.Equal(t, 6, got[0].line)
	assert.True(t, got[0].virtual())
	assert.True(t, got[0].overrides(), "suffix %q", got[0].suffix)
	assert.NotContains(t, got[0].prefix, "Other", "the previous member is not part of the declaration")
	assert.NotContains(t, got[0].suffix, "Done", "the next member is not part of the declaration")

	got = cppClassBodyDeclarations(src, 1, len(src), "Other")
	require.Len(t, got, 1)
	assert.False(t, got[0].virtual(), "a comment after the declaration does not make it virtual")
}

// hidingFiles is a non-virtual Base::Reset hidden by Derived::Reset, which
// calls it qualified.
func hidingFiles() map[string]string {
	return map[string]string{
		"Base.h":      "#pragma once\nclass Base {\npublic:\n    void Reset();\n};\n",
		"Base.cpp":    "#include \"Base.h\"\nvoid Base::Reset()\n{\n}\n",
		"Derived.h":   "#pragma once\n#include \"Base.h\"\nclass Derived : public Base {\npublic:\n    void Reset();\n};\n",
		"Derived.cpp": "#include \"Derived.h\"\nvoid Derived::Reset()\n{\n    Base::Reset();\n}\n",
		"User.cpp":    "#include \"Derived.h\"\nvoid Use(Base& B)\n{\n    B.Reset();\n}\n",
	}
}

// The type-hierarchy fallback and the generic override inference link a
// method to a same-named base method without checking virtual. Following such
// an edge renamed the hidden Base::Reset and every caller of it.
func TestRenameSymbol_CppRefusesHidingMethodLinkedAsOverride(t *testing.T) {
	files := hidingFiles()
	srv, dir := setupCppRenameServer(t, files)
	srv.graph.AddEdge(&graph.Edge{From: "Derived.cpp::Derived.Reset", To: "Base.cpp::Base.Reset",
		Kind: graph.EdgeOverrides, FilePath: "Derived.cpp", Line: 2, Origin: graph.OriginASTInferred})
	require.Len(t, srv.engine.FindOverridden("Derived.cpp::Derived.Reset"), 1)

	for _, target := range []string{"Derived.cpp::Derived.Reset", "Base.cpp::Base.Reset"} {
		for _, dryRun := range []bool{true, false} {
			res := callToolByName(t, srv, context.Background(), "rename_symbol", map[string]any{
				"id": target, "new_name": "Clear", "dry_run": dryRun,
			})
			require.True(t, res.IsError, "%s dry_run=%v: %v", target, dryRun, res.Content)
			assert.Contains(t, res.Content[0].(mcplib.TextContent).Text, "only hides Base.cpp::Base.Reset")
		}
	}
	assert.Equal(t, files, cppRenameFiles(t, dir, files), "a refused rename writes nothing")

}

// C++ makes an override virtual even without the keyword, so an edge to a
// method that says nothing but overrides a virtual one is still followed.
func TestRenameSymbol_CppOverrideWithoutKeywordsJoinsFamily(t *testing.T) {
	files := map[string]string{
		"Base.h":   "#pragma once\nclass Base {\npublic:\n    virtual void Tick(float Dt);\n};\n",
		"Base.cpp": "#include \"Base.h\"\nvoid Base::Tick(float Dt)\n{\n}\n",
		"Mid.h":    "#pragma once\n#include \"Base.h\"\nclass Mid : public Base {\npublic:\n    void Tick(float Dt);\n};\n",
		"Mid.cpp":  "#include \"Mid.h\"\nvoid Mid::Tick(float Dt)\n{\n}\n",
		"Leaf.h":   "#pragma once\n#include \"Mid.h\"\nclass Leaf : public Mid {\npublic:\n    void Tick(float Dt);\n};\n",
		"Leaf.cpp": "#include \"Leaf.h\"\nvoid Leaf::Tick(float Dt)\n{\n}\n",
	}
	srv, _ := setupCppRenameServer(t, files)
	srv.graph.AddEdge(&graph.Edge{From: "Mid.cpp::Mid.Tick", To: "Base.cpp::Base.Tick",
		Kind: graph.EdgeOverrides, FilePath: "Mid.cpp", Line: 2, Origin: graph.OriginASTInferred})
	srv.graph.AddEdge(&graph.Edge{From: "Leaf.cpp::Leaf.Tick", To: "Mid.cpp::Mid.Tick",
		Kind: graph.EdgeOverrides, FilePath: "Leaf.cpp", Line: 2, Origin: graph.OriginASTInferred})

	res := callToolByName(t, srv, context.Background(), "rename_symbol", map[string]any{
		"id": "Leaf.cpp::Leaf.Tick", "new_name": "Step", "dry_run": true,
	})
	require.False(t, res.IsError, "%v", res.Content)
	assert.Equal(t, []string{"Base.cpp:2", "Base.h:4", "Leaf.cpp:2", "Leaf.h:5", "Mid.cpp:2", "Mid.h:5"},
		renameEditSites(t, decodeRenameResp(t, res)))
}

// A forward declaration in another header is a second type node named Hero,
// and the method's reference edge can point at it (which one it points at
// follows the file names, hence both orders). It has no body, so it is not
// taken for the class that declares the method.
func TestRenameSymbol_CppIgnoresForwardDeclaredClass(t *testing.T) {
	for _, fwd := range []string{"Fwd.h", "User.h"} {
		t.Run(fwd, func(t *testing.T) {
			files := map[string]string{
				"Hero.h":   "#pragma once\nclass Hero {\npublic:\n    int GetHealth() const;\n};\n",
				"Hero.cpp": "#include \"Hero.h\"\nint Hero::GetHealth() const\n{\n    return 1;\n}\n",
				fwd:        "#pragma once\nclass Hero;\nclass User {\npublic:\n    Hero* H;\n};\n",
			}
			srv, dir := setupCppRenameServer(t, files)
			require.Len(t, srv.engine.FindSymbols("Hero", graph.KindType), 2, "the forward declaration is a type node too")

			res := callToolByName(t, srv, context.Background(), "rename_symbol", map[string]any{
				"id": "Hero.cpp::Hero.GetHealth", "new_name": "GetHitPoints",
			})
			require.False(t, res.IsError, "%v", res.Content)
			assert.Equal(t, []string{"Hero.cpp:2", "Hero.h:4"}, renameEditSites(t, decodeRenameResp(t, res)))
			got := cppRenameFiles(t, dir, files)
			assert.Contains(t, got["Hero.h"], "    int GetHitPoints() const;\n")
			assert.Equal(t, files[fwd], got[fwd])
		})
	}
}

// A site in a file whose relations are pending is only ever a provisional,
// unwritten edit. For a declaration or a family member that leaves code that
// does not compile, so the rename is refused instead.
func TestRenameSymbol_CppRefusesPendingDeclarationFile(t *testing.T) {
	files := map[string]string{
		"Hero.h":   "#pragma once\nclass Hero {\npublic:\n    int GetHealth() const;\n};\n",
		"Hero.cpp": "#include \"Hero.h\"\nint Hero::GetHealth() const\n{\n    return 1;\n}\n",
	}
	srv, dir := setupCppRenameServer(t, files)
	pendingFreshnessReceipt(srv, "pending-header", "", filepath.Join(dir, "Hero.h"), 1)
	for _, dryRun := range []bool{true, false} {
		res := callToolByName(t, srv, context.Background(), "rename_symbol", map[string]any{
			"id": "Hero.cpp::Hero.GetHealth", "new_name": "GetHitPoints", "dry_run": dryRun,
		})
		require.True(t, res.IsError, "dry_run=%v: %v", dryRun, res.Content)
		assert.Contains(t, res.Content[0].(mcplib.TextContent).Text, "Hero.h:4 (declaration) is in a file whose relations are still pending")
	}
	assert.Equal(t, files, cppRenameFiles(t, dir, files), "a refused rename writes nothing")
}

// An export macro in the class head (class MYGAME_API DApi : public Base) is
// the common Unreal shape; its declaration is found and renamed like any other.
func TestRenameSymbol_CppExportMacroClassInFamily(t *testing.T) {
	files := cppFamilyFiles()
	files["DApi.h"] = "#pragma once\n#include \"Base.h\"\nclass MYGAME_API DApi : public Base {\npublic:\n    void Tick(float Dt) override;\n};\n"
	files["DApi.cpp"] = "#include \"DApi.h\"\nvoid DApi::Tick(float Dt)\n{\n}\n"
	srv, _ := setupCppRenameServer(t, files)
	addCppOverrideFamilyEdges(srv)
	srv.graph.AddEdge(&graph.Edge{From: "DApi.cpp::DApi.Tick", To: "Base.cpp::Base.Tick",
		Kind: graph.EdgeOverrides, FilePath: "DApi.cpp", Line: 2, Origin: graph.OriginLSPDispatch})

	res := callToolByName(t, srv, context.Background(), "rename_symbol", map[string]any{
		"id": "DApi.cpp::DApi.Tick", "new_name": "Step", "dry_run": true,
	})
	require.False(t, res.IsError, "%v", res.Content)
	sites := renameEditSites(t, decodeRenameResp(t, res))
	assert.Subset(t, sites, []string{"Base.h:5", "DApi.cpp:2", "DApi.h:5", "DOther.h:5", "DPlain.h:5"})
}

func TestRenameSymbol_CppRefusesWhileTheBaseMethodIsParkedForRebind(t *testing.T) {
	for _, tc := range []struct {
		name           string
		parksOverrides bool
	}{
		{"override edges dropped", false},
		{"override edges parked", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			files := cppFamilyFiles()
			srv, dir := setupCppRenameServer(t, files)
			addCppOverrideFamilyEdges(srv)
			var parked []graph.EdgeReindex
			for _, e := range append([]*graph.Edge(nil), srv.graph.GetInEdges("Base.cpp::Base.Tick")...) {
				switch {
				case e.Kind == graph.EdgeOverrides && !tc.parksOverrides:
					srv.graph.RemoveEdge(e.From, e.To, e.Kind)
				case e.Kind == graph.EdgeOverrides || e.Kind == graph.EdgeCalls:
					oldTo := e.To
					srv.graph.RemoveEdge(e.From, graph.UnresolvedMarker+"*.Tick", e.Kind)
					graph.StashRestubProvenance(e)
					e.To = graph.UnresolvedMarker + "*.Tick"
					parked = append(parked, graph.EdgeReindex{Edge: e, OldTo: oldTo})
				}
			}
			srv.graph.ReindexEdges(parked)
			require.NotEmpty(t, srv.parkedReferences([]*graph.Node{srv.graph.GetNode("Base.cpp::Base.Tick")}))

			for _, id := range []string{"Base.cpp::Base.Tick", "DPlain.cpp::DPlain.Tick", "DOther.cpp::DOther.Tick"} {
				res := callToolByName(t, srv, context.Background(), "rename_symbol", map[string]any{"id": id, "new_name": "Step"})
				require.True(t, res.IsError, id)
				text, ok := singleTextContent(res)
				require.True(t, ok, id)
				assert.Contains(t, text, `"error_code":"file_view_pending"`, id)
				assert.Contains(t, text, `"reason":"references_pending_rebind"`, id)
			}
			assert.Equal(t, files, cppRenameFiles(t, dir, files))
		})
	}
}

type batchReadCounter struct {
	graph.Store
	reads int
}

func (c *batchReadCounter) GetInEdgesByNodeIDs(ids []string) map[string][]*graph.Edge {
	c.reads++
	return c.Store.GetInEdgesByNodeIDs(ids)
}

func TestParkedReferencesReadsTheSharedPlaceholdersOnce(t *testing.T) {
	srv, _ := setupCppRenameServer(t, cppFamilyFiles())
	methods := srv.cppMethodsNamed(context.Background(), "Tick")
	require.Greater(t, len(methods), 2)
	last := methods[len(methods)-1]
	placeholder := graph.UnresolvedMarker + "*.Tick"
	caller := &graph.Edge{From: "Base.cpp::Caller", To: last.ID, Kind: graph.EdgeCalls, FilePath: "Base.cpp", Line: 1}
	graph.StashRestubProvenance(caller)
	caller.To = placeholder
	srv.graph.AddEdge(caller)

	counter := &batchReadCounter{Store: srv.graph}
	parked := indexer.PersistedParkedReferencesOf(counter, methods, func(string) string { return "" })
	assert.Equal(t, 1, counter.reads)
	require.Len(t, parked, 1)
	assert.Equal(t, "Base.cpp::Caller", parked[0].FromID)

	srv.graph, srv.indexer, counter.reads = counter, nil, 0
	assert.Len(t, srv.parkedReferences(methods), 1)
	assert.Equal(t, 1, counter.reads)
}

func TestRenameSymbol_CppReindexDuringPlanningIsRetriable(t *testing.T) {
	files := cppFamilyFiles()
	dir := t.TempDir()
	for name, src := range files {
		writeGapFile(t, filepath.Join(dir, name), src)
	}
	g := graph.New()
	idx := indexer.New(g, testRegistry(), config.Default().Index, zap.NewNop())
	_, err := idx.Index(dir)
	require.NoError(t, err)
	idx.ResolveAll()
	srv := NewServer(query.NewEngine(g), g, idx, nil, zap.NewNop(), nil)
	addCppOverrideFamilyEdges(srv)

	release := make(chan struct{})
	entered := make(chan struct{})
	var enteredOnce, saveOnce sync.Once
	t.Cleanup(indexer.SetStructuralReplaceHookForTest(func(writer string, paths []string) {
		if (writer == "indexFile" || writer == "structuralBatch") && slices.ContainsFunc(paths, func(p string) bool { return strings.HasSuffix(p, "Base.cpp") }) {
			enteredOnce.Do(func() { close(entered) })
			<-release
		}
	}))
	t.Cleanup(func() { releaseOnce(release) })
	done := make(chan error, 1)
	srv.engine = query.NewEngine(edgeReadSpy{Store: g, beforeOut: func(id string) {
		if id != "DPlain.cpp::DPlain.Tick" {
			return
		}
		saveOnce.Do(func() {
			base := filepath.Join(dir, "Base.cpp")
			writeGapFile(t, base, files["Base.cpp"]+"\nvoid Extra()\n{\n}\n")
			go func() { done <- idx.IndexFile(base) }()
			awaitGap(t, entered, "the re-index of Base.cpp")
		})
	}})

	res := callToolByName(t, srv, context.Background(), "rename_symbol", map[string]any{"id": "DPlain.cpp::DPlain.Tick", "new_name": "Step"})
	text, ok := singleTextContent(res)
	require.True(t, ok)
	assert.Contains(t, text, `"reason":"reindex_in_flight"`)
	releaseOnce(release)
	select {
	case err := <-done:
		require.NoError(t, err)
	case <-time.After(reindexGapBound):
		t.Fatal("the re-index did not finish")
	}
}

func TestRenameSymbol_CppOverrideReboundDuringPlanningWritesNothing(t *testing.T) {
	files := cppFamilyFiles()
	srv, dir := setupCppRenameServer(t, files)
	addCppOverrideFamilyEdges(srv)
	base, other := "Base.cpp::Base.Tick", "DOther.cpp::DOther.Tick"
	var edge *graph.Edge
	for _, e := range srv.graph.GetInEdges(base) {
		if e.Kind == graph.EdgeOverrides && e.From == other {
			edge = e
		}
	}
	require.NotNil(t, edge)
	placeholder := graph.UnresolvedMarker + "*.Tick"
	srv.graph.RemoveEdge(other, placeholder, graph.EdgeOverrides)
	graph.StashRestubProvenance(edge)
	edge.To = placeholder
	srv.graph.ReindexEdges([]graph.EdgeReindex{{Edge: edge, OldTo: base}})
	require.NotEmpty(t, srv.parkedReferences([]*graph.Node{srv.graph.GetNode(base)}))

	var once sync.Once
	srv.engine = query.NewEngine(edgeReadSpy{Store: srv.graph, afterIn: func(id string) {
		if id == base {
			once.Do(func() {
				edge.To = base
				srv.graph.ReindexEdges([]graph.EdgeReindex{{Edge: edge, OldTo: placeholder}})
			})
		}
	}})
	res := callToolByName(t, srv, context.Background(), "rename_symbol", map[string]any{"id": "DPlain.cpp::DPlain.Tick", "new_name": "Step"})
	text, ok := singleTextContent(res)
	require.True(t, ok)
	assert.Contains(t, text, `"reason":"references_pending_rebind"`)
	assert.Equal(t, files, cppRenameFiles(t, dir, files))
}

func TestRenameSymbol_CppDryRunRefusalAtStartupCarriesTheNote(t *testing.T) {
	root := filepath.Join(t.TempDir(), "repo-a")
	require.NoError(t, os.MkdirAll(root, 0o755))
	for name, src := range cppFamilyFiles() {
		writeGapFile(t, filepath.Join(root, name), src)
	}
	cfgPath := filepath.Join(t.TempDir(), "config.yaml")
	gc := &config.GlobalConfig{Repos: []config.RepoEntry{{Path: root, Name: "repo-a"}}}
	gc.SetConfigPath(cfgPath)
	require.NoError(t, gc.Save())
	cm, err := config.NewConfigManager(cfgPath)
	require.NoError(t, err)
	g := graph.New()
	mi := indexer.NewMultiIndexer(g, testRegistry(), search.NewNull(), cm, zap.NewNop())
	srv := NewServer(query.NewEngine(g), g, nil, nil, zap.NewNop(), nil, MultiRepoOptions{MultiIndexer: mi, ConfigManager: cm})
	mi.BeginParallelBatch()
	_, err = mi.TrackRepoCtx(t.Context(), cm.Global().ReposSnapshot()[0])
	require.NoError(t, err)
	require.True(t, mi.StartupLinksPending())

	res := callToolByName(t, srv, context.Background(), "rename_symbol", map[string]any{"id": "repo-a/DPlain.cpp::DPlain.Tick", "new_name": "Step", "dry_run": true})
	text, ok := singleTextContent(res)
	require.True(t, ok)
	assert.Contains(t, text, "rename refused")
	assert.Contains(t, text, "not final")
}
