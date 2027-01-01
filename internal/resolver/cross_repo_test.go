package resolver

import (
	"fmt"
	"iter"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/zzet/gortex/internal/graph"
	"pgregory.net/rapid"
)

// --- Unit tests for CrossRepoResolver (Task 7.1) ---

// wireImport adds a resolved EdgeImports edge from callerFile into a
// file node in targetRepo, plus the target file node itself. This is
// the import-reachability *evidence* CrossRepoResolver now requires
// before it will resolve a name-only call across a repo boundary —
// without it, a bare name like `Helper` could land on any repo that
// happens to define a `Helper`, which is the exact name-collision
// false-positive class this guards against.
func wireImport(g graph.Store, callerFile, targetRepo, targetFile string) {
	g.AddNode(&graph.Node{
		ID: targetFile, Kind: graph.KindFile, Name: targetFile,
		FilePath: targetFile, Language: "go", RepoPrefix: targetRepo,
	})
	g.AddEdge(&graph.Edge{
		From: callerFile, To: targetFile,
		Kind: graph.EdgeImports, FilePath: callerFile, Line: 1,
	})
}

// The main resolver owns every match inside a repository. A call it left
// unresolved although its own repository has the name stays unresolved: the
// first same-named candidate is a guess, in the own repository and in another.
func TestCrossRepoResolveAll_SameRepoNameStaysUnresolved(t *testing.T) {
	g := graph.New()

	// Repo A: caller and a target function.
	g.AddNode(&graph.Node{ID: "repoA/pkg/a.go::Caller", Kind: graph.KindFunction, Name: "Caller", FilePath: "repoA/pkg/a.go", Language: "go", RepoPrefix: "repoA"})
	g.AddNode(&graph.Node{ID: "repoA/pkg/b.go::Helper", Kind: graph.KindFunction, Name: "Helper", FilePath: "repoA/pkg/b.go", Language: "go", RepoPrefix: "repoA"})

	// Repo B: same-named function.
	g.AddNode(&graph.Node{ID: "repoB/lib/c.go::Helper", Kind: graph.KindFunction, Name: "Helper", FilePath: "repoB/lib/c.go", Language: "go", RepoPrefix: "repoB"})
	wireImport(g, "repoA/pkg/a.go", "repoB", "repoB/lib/c.go")

	edge := &graph.Edge{From: "repoA/pkg/a.go::Caller", To: "unresolved::Helper", Kind: graph.EdgeCalls, FilePath: "repoA/pkg/a.go", Line: 5}
	g.AddEdge(edge)

	cr := NewCrossRepo(g)
	stats := cr.ResolveAll()

	assert.Equal(t, 0, stats.Resolved)
	assert.Equal(t, 0, stats.CrossRepoEdges)
	assert.Equal(t, "unresolved::Helper", edge.To)
	assert.False(t, edge.CrossRepo)
}

// With an import edge proving repoA reaches repoB, the cross-repo
// fallback resolves — this is the legitimate cross-repo call case.
func TestCrossRepoResolveAll_CrossRepoFallback(t *testing.T) {
	g := graph.New()

	// Repo A: caller, no matching function.
	g.AddNode(&graph.Node{ID: "repoA/pkg/a.go::Caller", Kind: graph.KindFunction, Name: "Caller", FilePath: "repoA/pkg/a.go", Language: "go", RepoPrefix: "repoA"})

	// Repo B: target function.
	g.AddNode(&graph.Node{ID: "repoB/lib/c.go::Helper", Kind: graph.KindFunction, Name: "Helper", FilePath: "repoB/lib/c.go", Language: "go", RepoPrefix: "repoB"})

	// Evidence: repoA's caller file imports repoB.
	wireImport(g, "repoA/pkg/a.go", "repoB", "repoB/lib/c.go")

	edge := &graph.Edge{From: "repoA/pkg/a.go::Caller", To: "unresolved::Helper", Kind: graph.EdgeCalls, FilePath: "repoA/pkg/a.go", Line: 5}
	g.AddEdge(edge)

	cr := NewCrossRepo(g)
	stats := cr.ResolveAll()

	assert.Equal(t, 1, stats.Resolved)
	assert.Equal(t, 1, stats.CrossRepoEdges)
	assert.Equal(t, "repoB/lib/c.go::Helper", edge.To)
	assert.True(t, edge.CrossRepo)
	assert.Equal(t, 1, stats.ByRepo["repoB"])
}

// Without an import edge, the SAME graph must NOT resolve the call
// across the repo boundary — it stays unresolved. This is the
// regression guard for the M3 false-positive class: a name-only match
// in a repo the caller never imports is never selected.
func TestCrossRepoResolveAll_RefusesUnreachableCrossRepo(t *testing.T) {
	g := graph.New()

	g.AddNode(&graph.Node{ID: "repoA/pkg/a.go::Caller", Kind: graph.KindFunction, Name: "Caller", FilePath: "repoA/pkg/a.go", Language: "go", RepoPrefix: "repoA"})
	g.AddNode(&graph.Node{ID: "repoB/lib/c.go::Helper", Kind: graph.KindFunction, Name: "Helper", FilePath: "repoB/lib/c.go", Language: "go", RepoPrefix: "repoB"})

	edge := &graph.Edge{From: "repoA/pkg/a.go::Caller", To: "unresolved::Helper", Kind: graph.EdgeCalls, FilePath: "repoA/pkg/a.go", Line: 5}
	g.AddEdge(edge)

	cr := NewCrossRepo(g)
	stats := cr.ResolveAll()

	assert.Equal(t, 0, stats.Resolved)
	assert.Equal(t, 0, stats.CrossRepoEdges)
	assert.Equal(t, "unresolved::Helper", edge.To, "no import edge → must stay unresolved")
	assert.False(t, edge.CrossRepo)
}

func TestCrossRepoResolveAll_Unresolvable(t *testing.T) {
	g := graph.New()
	g.AddNode(&graph.Node{ID: "repoA/a.go::Foo", Kind: graph.KindFunction, Name: "Foo", FilePath: "repoA/a.go", Language: "go", RepoPrefix: "repoA"})

	edge := &graph.Edge{From: "repoA/a.go::Foo", To: "unresolved::NonExistent", Kind: graph.EdgeCalls, FilePath: "repoA/a.go", Line: 5}
	g.AddEdge(edge)

	cr := NewCrossRepo(g)
	stats := cr.ResolveAll()

	assert.Equal(t, 0, stats.Resolved)
	assert.Equal(t, 1, stats.Unresolved)
}

func TestCrossRepoResolveAll_ImportCrossRepo(t *testing.T) {
	g := graph.New()

	g.AddNode(&graph.Node{ID: "repoA/main.go", Kind: graph.KindFile, Name: "main.go", FilePath: "repoA/main.go", Language: "go", RepoPrefix: "repoA"})
	g.AddNode(&graph.Node{ID: "repoB/utils/utils.go", Kind: graph.KindPackage, Name: "utils", QualName: "utils", FilePath: "repoB/utils/utils.go", Language: "go", RepoPrefix: "repoB"})

	edge := &graph.Edge{From: "repoA/main.go", To: "unresolved::import::utils", Kind: graph.EdgeImports, FilePath: "repoA/main.go", Line: 3}
	g.AddEdge(edge)

	cr := NewCrossRepo(g)
	stats := cr.ResolveAll()

	assert.Equal(t, 1, stats.Resolved)
	assert.Equal(t, 1, stats.CrossRepoEdges)
	assert.Equal(t, "repoB/utils/utils.go", edge.To)
	assert.True(t, edge.CrossRepo)
}

func TestCrossRepoResolveAll_ImportQualNamePrefersSameWorkspaceOverEligibleForeign(t *testing.T) {
	for _, tc := range []struct {
		name    string
		reverse bool
	}{
		{name: "forward_insert"},
		{name: "reverse_insert", reverse: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			g := graph.New()
			const qualName = "github.com/acme/shared"

			caller := &graph.Node{ID: "consumer/main.go", Kind: graph.KindFile, Name: "main.go", FilePath: "consumer/main.go", Language: "go", RepoPrefix: "consumer", WorkspaceID: "consumer-ws"}
			sameWorkspace := &graph.Node{ID: "z-local/shared.go::shared", Kind: graph.KindPackage, Name: "shared", QualName: qualName, FilePath: "z-local/shared.go", Language: "go", RepoPrefix: "z-local", WorkspaceID: "consumer-ws"}
			eligibleForeign := &graph.Node{ID: "a-foreign/shared.go::shared", Kind: graph.KindPackage, Name: "shared", QualName: qualName, FilePath: "a-foreign/shared.go", Language: "go", RepoPrefix: "a-foreign", WorkspaceID: "foreign-ws"}

			g.AddNode(caller)
			candidates := []*graph.Node{eligibleForeign, sameWorkspace}
			if tc.reverse {
				candidates[0], candidates[1] = candidates[1], candidates[0]
			}
			for _, candidate := range candidates {
				g.AddNode(candidate)
			}

			edge := &graph.Edge{From: caller.ID, To: "unresolved::import::" + qualName, Kind: graph.EdgeImports, FilePath: caller.FilePath, Line: 3}
			g.AddEdge(edge)

			cr := NewCrossRepo(g)
			cr.SetCrossWorkspaceDepLookup(func(sourceWorkspaceID string) []CrossWorkspaceDepRule {
				if sourceWorkspaceID != "consumer-ws" {
					return nil
				}
				return []CrossWorkspaceDepRule{{Workspace: "foreign-ws", Modules: []string{qualName}}}
			})
			stats := cr.ResolveAll()

			require.Equal(t, 1, stats.Resolved)
			assert.Equal(t, sameWorkspace.ID, edge.To)
			assert.True(t, edge.CrossRepo)
			assert.Equal(t, 1, stats.CrossRepoEdges)
		})
	}
}

func TestCrossRepoResolveAll_ImportQualNameLeavesEquivalentForeignCandidatesUnresolved(t *testing.T) {
	for _, tc := range []struct {
		name    string
		reverse bool
	}{
		{name: "forward_insert"},
		{name: "reverse_insert", reverse: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			g := graph.New()
			const qualName = "github.com/acme/shared"

			caller := &graph.Node{ID: "consumer/main.go", Kind: graph.KindFile, Name: "main.go", FilePath: "consumer/main.go", Language: "go", RepoPrefix: "consumer", WorkspaceID: "consumer-ws"}
			candidateA := &graph.Node{ID: "a-foreign/shared.go::shared", Kind: graph.KindPackage, Name: "shared", QualName: qualName, FilePath: "a-foreign/shared.go", Language: "go", RepoPrefix: "a-foreign", WorkspaceID: "foreign-ws"}
			candidateZ := &graph.Node{ID: "z-foreign/shared.go::shared", Kind: graph.KindPackage, Name: "shared", QualName: qualName, FilePath: "z-foreign/shared.go", Language: "go", RepoPrefix: "z-foreign", WorkspaceID: "foreign-ws"}

			g.AddNode(caller)
			candidates := []*graph.Node{candidateA, candidateZ}
			if tc.reverse {
				candidates[0], candidates[1] = candidates[1], candidates[0]
			}
			for _, candidate := range candidates {
				g.AddNode(candidate)
			}

			unresolvedID := "unresolved::import::" + qualName
			edge := &graph.Edge{From: caller.ID, To: unresolvedID, Kind: graph.EdgeImports, FilePath: caller.FilePath, Line: 3}
			g.AddEdge(edge)

			cr := NewCrossRepo(g)
			cr.SetCrossWorkspaceDepLookup(func(sourceWorkspaceID string) []CrossWorkspaceDepRule {
				if sourceWorkspaceID != "consumer-ws" {
					return nil
				}
				return []CrossWorkspaceDepRule{{Workspace: "foreign-ws", Modules: []string{qualName}}}
			})
			stats := cr.ResolveAll()

			require.Equal(t, 0, stats.Resolved)
			assert.Equal(t, unresolvedID, edge.To)
			assert.False(t, edge.CrossRepo)
			assert.Equal(t, 0, stats.CrossRepoEdges)
		})
	}
}

// The method form: one same-named method in the caller's repository is as much
// a verdict of the main resolver as several, and so is a same-named function.
func TestCrossRepoResolveAll_SameRepoMethodNameStaysUnresolved(t *testing.T) {
	for name, own := range map[string][]*graph.Node{
		"one method": {
			{ID: "repoA/x/x.go::X.Start", Kind: graph.KindMethod, Name: "Start", FilePath: "repoA/x/x.go", Language: "go", RepoPrefix: "repoA"},
		},
		"several methods": {
			{ID: "repoA/x/x.go::X.Start", Kind: graph.KindMethod, Name: "Start", FilePath: "repoA/x/x.go", Language: "go", RepoPrefix: "repoA"},
			{ID: "repoA/pkg/y.go::Y.Start", Kind: graph.KindMethod, Name: "Start", FilePath: "repoA/pkg/y.go", Language: "go", RepoPrefix: "repoA"},
		},
		"function": {
			{ID: "repoA/x/x.go::Start", Kind: graph.KindFunction, Name: "Start", FilePath: "repoA/x/x.go", Language: "go", RepoPrefix: "repoA"},
		},
	} {
		t.Run(name, func(t *testing.T) {
			g := graph.New()
			g.AddNode(&graph.Node{ID: "repoA/pkg/a.go::Caller", Kind: graph.KindFunction, Name: "Caller", FilePath: "repoA/pkg/a.go", Language: "go", RepoPrefix: "repoA"})
			for _, n := range own {
				g.AddNode(n)
			}
			g.AddNode(&graph.Node{ID: "repoB/lib/b.go::Start", Kind: graph.KindFunction, Name: "Start", FilePath: "repoB/lib/b.go", Language: "go", RepoPrefix: "repoB"})
			wireImport(g, "repoA/pkg/a.go", "repoB", "repoB/lib/b.go")
			edge := &graph.Edge{From: "repoA/pkg/a.go::Caller", To: "unresolved::*.Start", Kind: graph.EdgeCalls, FilePath: "repoA/pkg/a.go", Line: 10}
			g.AddEdge(edge)

			stats := NewCrossRepo(g).ResolveAll()
			assert.Equal(t, 0, stats.Resolved)
			assert.Equal(t, "unresolved::*.Start", edge.To)
			assert.Empty(t, edge.Origin)
		})
	}
}

// A Python call that was linked to the method of a class that is away does not go to the only other
// method of the name. It follows its class into another file, and a call that remembers nothing has
// only the name.
func TestCrossRepoResolveAll_PythonCallKeepsItsClass(t *testing.T) {
	for name, tc := range map[string]struct {
		former string
		linked bool
	}{
		"another class":          {"repo/log/log.py::Logger.info", false},
		"a class that has moved": {"repo/log/log.py::Response.info", true},
		"nothing remembered":     {"", true},
	} {
		t.Run(name, func(t *testing.T) {
			g := graph.New()
			for _, n := range []*graph.Node{
				{ID: "repo/ui/ui.py", Kind: graph.KindFile}, {ID: "repo/ui/ui.py::use", Kind: graph.KindFunction, Name: "use"},
				{ID: "repo/web/web.py", Kind: graph.KindFile}, {ID: "repo/web/web.py::Response.info", Kind: graph.KindMethod, Name: "info", Meta: map[string]any{"receiver": "Response"}},
			} {
				n.FilePath, _, _ = strings.Cut(n.ID, "::")
				n.Language, n.RepoPrefix = "python", "repo"
				g.AddNode(n)
			}
			meta := map[string]any{"py_object_receiver": true}
			if tc.former != "" {
				meta[graph.FormerTargetMeta] = map[string]any{"to": tc.former, "mark": "x"}
			}
			g.AddEdge(&graph.Edge{From: "repo/ui/ui.py::use", To: "unresolved::*.info", Kind: graph.EdgeCalls, FilePath: "repo/ui/ui.py", Line: 3, Meta: meta})
			NewCrossRepo(g).ResolveAll()
			require.Equal(t, tc.linked, !graph.IsUnresolvedTarget(g.GetOutEdges("repo/ui/ui.py::use")[0].To))
		})
	}
}

// A call by name into a folder the caller's file imports nothing from. Which
// pass links it, if the name is declared once and if it is declared with
// overloads? Two types with a method of that name, or two files, are several
// declarations: then the call stays open.
func TestCrossRepoResolveAll_OnlyDeclarationGetsItsLink(t *testing.T) {
	const (
		open   = "stays open"
		main   = "linked by the main resolver"
		second = "linked by the cross-repository pass"
	)
	for _, tc := range []struct {
		name, lang, ext, call string
		kind                  graph.NodeKind
		receiver              string
		once, overloads       string
	}{
		{"razor member call", "razor", ".razor", "*.Refresh", graph.KindMethod, "", second, second},
		{"razor inherited method", "razor", ".razor", "Refresh", graph.KindMethod, "", second, second},
		{"swift member call", "swift", ".swift", "*.Refresh", graph.KindMethod, "", second, second},
		{"c function", "c", ".c", "Refresh", graph.KindFunction, "", second, second},
		{"python member call", "python", ".py", "*.Refresh", graph.KindMethod, "", second, second},
		// Kotlin and PHP write a call without a receiver like a member call.
		{"kotlin function", "kotlin", ".kt", "*.Refresh", graph.KindFunction, "", second, second},
		{"php function", "php", ".php", "*.Refresh", graph.KindFunction, "", second, second},
		{"kotlin member call", "kotlin", ".kt", "*.Refresh", graph.KindMethod, "", main, second},
		{"kotlin member call on an own type", "kotlin", ".kt", "*.Refresh", graph.KindMethod, "Page", main, second},
		{"kotlin member call on an outside type", "kotlin", ".kt", "*.Refresh", graph.KindMethod, "Logger", open, open},
		{"scala member call", "scala", ".scala", "*.Refresh", graph.KindMethod, "", main, second},
		{"csharp member call", "csharp", ".cs", "*.Refresh", graph.KindMethod, "", main, open},
		{"java call", "java", ".java", "*.Refresh", graph.KindMethod, "", main, second},
		{"java call on an own type", "java", ".java", "*.Refresh", graph.KindMethod, "Page", main, second},
		{"java call on an outside type", "java", ".java", "*.Refresh", graph.KindMethod, "Logger", open, open},
		{"python function", "python", ".py", "Refresh", graph.KindFunction, "", open, open},
		{"python function of a module", "python", ".py", "*.Refresh", graph.KindFunction, "", second, second},
		{"python function named like a method", "python", ".py", "Refresh", graph.KindMethod, "", open, open},
		{"typescript member call", "typescript", ".ts", "*.Refresh", graph.KindMethod, "", open, open},
		{"go function", "go", ".go", "Refresh", graph.KindFunction, "", open, open},
	} {
		for _, declared := range []struct {
			name, linked string
			places       []string       // folder and type
			beside       graph.NodeKind // what else has the name
		}{
			{"once", tc.once, []string{"store.Item"}, ""},
			{"overloads", tc.overloads, []string{"store.Item", "store.Item"}, ""},
			{"overloads and a function", open, []string{"store.Item", "store.Item"}, graph.KindFunction},
			{"overloads and a type", open, []string{"store.Item", "store.Item"}, graph.KindType},
			{"two types", open, []string{"store.Item", "store.Order"}, ""},
			{"two files", open, []string{"store.Item", "more.Item"}, ""},
		} {
			if tc.kind == graph.KindFunction && declared.name == "two types" ||
				declared.beside != "" && (declared.beside == tc.kind || !strings.HasPrefix(tc.call, "*.")) {
				continue
			}
			t.Run(tc.name+"/"+declared.name, func(t *testing.T) {
				g := graph.New()
				add := func(folder, id, name string, kind graph.NodeKind, line int, meta map[string]any) string {
					file := "repo/" + folder + "/" + folder + tc.ext
					g.AddNode(&graph.Node{ID: file, Kind: graph.KindFile, Name: folder + tc.ext, FilePath: file, Language: tc.lang, RepoPrefix: "repo"})
					id = file + "::" + id
					g.AddNode(&graph.Node{ID: id, Kind: kind, Name: name, FilePath: file, StartLine: line, Language: tc.lang, RepoPrefix: "repo", Meta: meta})
					return id
				}
				caller := add("ui", "Use", "Use", graph.KindFunction, 1, nil)
				add("ui", "Page", "Page", graph.KindType, 9, nil)
				if tc.lang == "c" {
					// Another name for the definition, not a second one.
					add("include", "Refresh", "Refresh", tc.kind, 1, map[string]any{"prototype": true})
				}
				if declared.beside != "" {
					add("more", "Refresh", "Refresh", declared.beside, 1, nil)
				}
				// The last one is the first in its file, but not by its ID.
				var want string
				for i, place := range declared.places {
					folder, owner, _ := strings.Cut(place, ".")
					meta := map[string]any{"receiver": owner}
					if tc.kind == graph.KindFunction {
						meta = nil
					}
					want = add(folder, fmt.Sprintf("%s.Refresh_%d", owner, i), "Refresh", tc.kind, 30-10*i, meta)
				}
				unlinked := "unresolved::" + tc.call
				call := &graph.Edge{From: caller, To: unlinked, Kind: graph.EdgeCalls, FilePath: "repo/ui/ui" + tc.ext, Line: 3}
				if tc.receiver != "" {
					call.Meta = map[string]any{"receiver_type": tc.receiver}
				}
				g.AddEdge(call)
				target := func() string {
					var targets []string
					for _, e := range g.GetOutEdges(caller) {
						if e.Kind == graph.EdgeCalls {
							targets = append(targets, e.To)
						}
					}
					require.Len(t, targets, 1)
					return targets[0]
				}

				New(g).ResolveAll()
				if declared.linked == main {
					require.Equal(t, want, target())
				} else {
					require.Equal(t, unlinked, target(), "the main resolver leaves the call open")
				}
				NewCrossRepo(g).ResolveAll()
				if declared.linked == open {
					want = unlinked
				}
				assert.Equal(t, want, target())
			})
		}
	}
}

func TestCrossRepoResolveAll_MethodCrossRepo(t *testing.T) {
	g := graph.New()

	g.AddNode(&graph.Node{ID: "repoA/pkg/a.go::Caller", Kind: graph.KindFunction, Name: "Caller", FilePath: "repoA/pkg/a.go", Language: "go", RepoPrefix: "repoA"})
	g.AddNode(&graph.Node{ID: "repoB/lib/b.go::Server.Start", Kind: graph.KindMethod, Name: "Start", FilePath: "repoB/lib/b.go", Language: "go", RepoPrefix: "repoB"})

	// Evidence: repoA's caller file imports repoB.
	wireImport(g, "repoA/pkg/a.go", "repoB", "repoB/lib/b.go")

	edge := &graph.Edge{From: "repoA/pkg/a.go::Caller", To: "unresolved::*.Start", Kind: graph.EdgeCalls, FilePath: "repoA/pkg/a.go", Line: 10}
	g.AddEdge(edge)

	cr := NewCrossRepo(g)
	stats := cr.ResolveAll()

	assert.Equal(t, 1, stats.Resolved)
	assert.Equal(t, 1, stats.CrossRepoEdges)
	assert.Equal(t, "repoB/lib/b.go::Server.Start", edge.To)
	assert.True(t, edge.CrossRepo)
}

// A name that another repository declares several times does not tell which of the
// declarations a call means, so the call stays open. One declaration gets the call,
// also if it has overloads, and so does the only one of several methods in a folder
// that the caller's file imports from.
func TestCrossRepoResolveAll_NameDeclaredSeveralTimesElsewhere(t *testing.T) {
	type decl struct {
		file, id, receiver string
		kind               graph.NodeKind
	}
	method := func(file, id, receiver string) decl { return decl{file, id, receiver, graph.KindMethod} }
	function := func(file, id string) decl { return decl{file, id, "", graph.KindFunction} }
	const file, other, outside = "repoB/lib/b.go", "repoB/lib/c.go", "repoB/more/d.go"
	for _, tc := range []struct {
		name  string
		decls []decl
		want  string
	}{
		{"one method in a folder without an import", []decl{method(outside, "Server.Start", "Server")}, "repoB/more/d.go::Server.Start"},
		{"one of several methods in the imported folder", []decl{method(outside, "Client.Start", "Client"), method(file, "Server.Start", "Server")}, "repoB/lib/b.go::Server.Start"},
		{"two of three methods in the imported folder", []decl{method(outside, "Client.Start", "Client"), method(file, "Server.Start", "Server"), method(other, "Client.Start", "Client")}, ""},
		{"no method in the imported folder", []decl{method(outside, "Client.Start", "Client"), method(outside, "Server.Start", "Server")}, ""},
		{"one method", []decl{method(file, "Server.Start", "Server")}, "repoB/lib/b.go::Server.Start"},
		{"overloads of one method", []decl{method(file, "Server.Start", "Server"), method(file, "Server.Start_L9", "Server")}, "repoB/lib/b.go::Server.Start"},
		{"methods of two types", []decl{method(file, "Server.Start", "Server"), method(file, "Client.Start", "Client")}, ""},
		{"methods of two files", []decl{method(file, "Server.Start", "Server"), method(other, "Client.Start", "Client")}, ""},
		{"methods of two types and a function", []decl{method(file, "Server.Start", "Server"), method(file, "Client.Start", "Client"), function(file, "Start")}, ""},
		{"one function", []decl{function(file, "Start")}, "repoB/lib/b.go::Start"},
		{"functions of two files", []decl{function(file, "Start"), function(other, "Start")}, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			g := graph.New()
			g.AddNode(&graph.Node{ID: "repoA/pkg/a.go::Caller", Kind: graph.KindFunction, Name: "Caller", FilePath: "repoA/pkg/a.go", Language: "go", RepoPrefix: "repoA"})
			for i, d := range tc.decls {
				n := &graph.Node{ID: d.file + "::" + d.id, Kind: d.kind, Name: "Start", FilePath: d.file, StartLine: 5 + 4*i, Language: "go", RepoPrefix: "repoB"}
				if d.receiver != "" {
					n.Meta = map[string]any{"receiver": d.receiver}
				}
				g.AddNode(n)
			}
			wireImport(g, "repoA/pkg/a.go", "repoB", file)
			call := &graph.Edge{From: "repoA/pkg/a.go::Caller", To: "unresolved::*.Start", Kind: graph.EdgeCalls, FilePath: "repoA/pkg/a.go", Line: 10}
			field := &graph.Edge{From: call.From, To: call.To, Kind: graph.EdgeReads, FilePath: call.FilePath, Line: 11}
			g.AddEdge(call)
			g.AddEdge(field)

			NewCrossRepo(g).ResolveAll()
			want := tc.want
			if want == "" {
				want = "unresolved::*.Start"
			}
			assert.Equal(t, want, call.To)
			assert.Equal(t, tc.want != "", call.CrossRepo)
			if strings.HasPrefix(tc.name, "one of several") {
				assert.Equal(t, "unresolved::*.Start", field.To, "a field is not one of the methods")
			}
		})
	}
}

// A method call into a repo the caller never imports must stay
// unresolved — the receiver-type name alone is not evidence the call
// crosses to that particular repo.
func TestCrossRepoResolveAll_RefusesUnreachableMethodCall(t *testing.T) {
	g := graph.New()

	g.AddNode(&graph.Node{ID: "repoA/pkg/a.go::Caller", Kind: graph.KindFunction, Name: "Caller", FilePath: "repoA/pkg/a.go", Language: "go", RepoPrefix: "repoA"})
	g.AddNode(&graph.Node{ID: "repoB/lib/b.go::Server.Start", Kind: graph.KindMethod, Name: "Start", FilePath: "repoB/lib/b.go", Language: "go", RepoPrefix: "repoB"})

	edge := &graph.Edge{From: "repoA/pkg/a.go::Caller", To: "unresolved::*.Start", Kind: graph.EdgeCalls, FilePath: "repoA/pkg/a.go", Line: 10}
	g.AddEdge(edge)

	cr := NewCrossRepo(g)
	stats := cr.ResolveAll()

	assert.Equal(t, 0, stats.Resolved)
	assert.Equal(t, "unresolved::*.Start", edge.To)
	assert.False(t, edge.CrossRepo)
}

func TestCrossRepoResolveForRepo(t *testing.T) {
	g := graph.New()

	// Repo A: caller with unresolved edge.
	g.AddNode(&graph.Node{ID: "repoA/a.go::Foo", Kind: graph.KindFunction, Name: "Foo", FilePath: "repoA/a.go", Language: "go", RepoPrefix: "repoA"})
	// Repo B: caller with unresolved edge + target.
	g.AddNode(&graph.Node{ID: "repoB/b.go::Bar", Kind: graph.KindFunction, Name: "Bar", FilePath: "repoB/b.go", Language: "go", RepoPrefix: "repoB"})
	g.AddNode(&graph.Node{ID: "repoB/b.go::Baz", Kind: graph.KindFunction, Name: "Baz", FilePath: "repoB/b.go", Language: "go", RepoPrefix: "repoB"})

	// Evidence: repoA's file imports repoB.
	wireImport(g, "repoA/a.go", "repoB", "repoB/b.go")

	edgeA := &graph.Edge{From: "repoA/a.go::Foo", To: "unresolved::Baz", Kind: graph.EdgeCalls, FilePath: "repoA/a.go", Line: 5}
	edgeB := &graph.Edge{From: "repoB/b.go::Bar", To: "unresolved::Foo", Kind: graph.EdgeCalls, FilePath: "repoB/b.go", Line: 5}
	g.AddEdge(edgeA)
	g.AddEdge(edgeB)

	cr := NewCrossRepo(g)

	// Resolve only repoA edges.
	stats := cr.ResolveForRepo("repoA")

	assert.Equal(t, 1, stats.Resolved)
	assert.Equal(t, 1, stats.CrossRepoEdges)
	assert.Equal(t, "repoB/b.go::Baz", edgeA.To)
	assert.True(t, edgeA.CrossRepo)

	// edgeB should still be unresolved.
	assert.Equal(t, "unresolved::Foo", edgeB.To)
}

// --- Property test for Task 7.2 ---

// Feature: multi-repo-support, Property 10: Cross-repo resolution never overrides a same-repo name
func TestPropertyCrossRepoResolutionSameRepoVerdict(t *testing.T) {
	rapid.Check(t, func(rt *rapid.T) {
		g := graph.New()

		// Generate a function name.
		funcName := "Func" + rapid.StringMatching(`[A-Z][a-z]{2,8}`).Draw(rt, "funcName")

		// Generate two repo prefixes.
		repoA := "repo-" + rapid.StringMatching(`[a-z]{3,6}`).Draw(rt, "repoA")
		repoB := "repo-" + rapid.StringMatching(`[a-z]{3,6}`).Draw(rt, "repoB")
		// Ensure distinct repos.
		if repoA == repoB {
			repoB = repoB + "x"
		}

		// Decide whether the caller's repo has a same-repo match.
		hasSameRepoMatch := rapid.Bool().Draw(rt, "hasSameRepoMatch")

		// Always add the caller in repoA.
		callerFile := repoA + "/src/caller.go"
		callerID := callerFile + "::" + "Caller"
		g.AddNode(&graph.Node{
			ID: callerID, Kind: graph.KindFunction, Name: "Caller",
			FilePath: callerFile, Language: "go", RepoPrefix: repoA,
		})

		// Always add the target in repoB (cross-repo candidate).
		crossRepoTargetID := repoB + "/lib/target.go::" + funcName
		g.AddNode(&graph.Node{
			ID: crossRepoTargetID, Kind: graph.KindFunction, Name: funcName,
			FilePath: repoB + "/lib/target.go", Language: "go", RepoPrefix: repoB,
		})

		// Evidence: the caller's file imports repoB — without this the
		// cross-repo fallback is (correctly) refused.
		wireImport(g, callerFile, repoB, repoB+"/lib/target.go")

		// Optionally add a same-repo target in repoA.
		sameRepoTargetID := repoA + "/src/target.go::" + funcName
		if hasSameRepoMatch {
			g.AddNode(&graph.Node{
				ID: sameRepoTargetID, Kind: graph.KindFunction, Name: funcName,
				FilePath: repoA + "/src/target.go", Language: "go", RepoPrefix: repoA,
			})
		}

		// Add unresolved edge from caller.
		edge := &graph.Edge{
			From: callerID, To: "unresolved::" + funcName,
			Kind: graph.EdgeCalls, FilePath: callerFile, Line: 10,
		}
		g.AddEdge(edge)

		cr := NewCrossRepo(g)
		stats := cr.ResolveAll()

		if hasSameRepoMatch {
			// The main resolver left the call unresolved although it saw the
			// same-repo match.
			require.Equal(rt, "unresolved::"+funcName, edge.To,
				"a call with a same-repo match is not bound by name")
			require.False(rt, edge.CrossRepo,
				"same-repo edge should not be marked cross-repo")
			require.Equal(rt, 0, stats.CrossRepoEdges,
				"no cross-repo edges when same-repo match exists")
		} else {
			// Cross-repo fallback — eligible because the caller imports repoB.
			require.Equal(rt, 1, stats.Resolved, "edge should be resolved")
			require.Equal(rt, 0, stats.Unresolved, "no edges should remain unresolved")
			require.Equal(rt, crossRepoTargetID, edge.To,
				"cross-repo target should be used when no same-repo match")
			require.True(rt, edge.CrossRepo,
				"cross-repo edge must have CrossRepo == true")
			require.Equal(rt, 1, stats.CrossRepoEdges,
				"one cross-repo edge expected")
			// Target ID should be a Qualified_Node_ID containing the target's RepoPrefix.
			require.Contains(rt, edge.To, repoB+"/",
				"cross-repo target should use Qualified_Node_ID with target RepoPrefix")
		}
	})
}

// TestCrossRepoResolveAll_RefusesCrossWorkspaceNameCollision is the
// end-to-end regression guard for the M3 false-positive report: a
// caller in one workspace must never resolve a bare-name call to a
// same-named symbol in an unrelated workspace it does not import.
func TestCrossRepoResolveAll_RefusesCrossWorkspaceNameCollision(t *testing.T) {
	g := graph.New()

	// Workspace "gortex": a type method named `string`.
	g.AddNode(&graph.Node{ID: "gortex/edge.go::EdgeKind", Kind: graph.KindType, Name: "EdgeKind", FilePath: "gortex/edge.go", Language: "go", RepoPrefix: "gortex", WorkspaceID: "gortex"})
	g.AddNode(&graph.Node{ID: "gortex/edge.go::caller", Kind: graph.KindFunction, Name: "caller", FilePath: "gortex/edge.go", Language: "go", RepoPrefix: "gortex", WorkspaceID: "gortex"})

	// Unrelated workspace "rcd": a method literally named `string`.
	g.AddNode(&graph.Node{ID: "rcd/models/bot.go::BotClass.string", Kind: graph.KindMethod, Name: "string", FilePath: "rcd/models/bot.go", Language: "go", RepoPrefix: "rcd", WorkspaceID: "rcd"})

	// gortex calls something named `string` — no import into rcd.
	edge := &graph.Edge{From: "gortex/edge.go::caller", To: "unresolved::string", Kind: graph.EdgeCalls, FilePath: "gortex/edge.go", Line: 3}
	g.AddEdge(edge)

	cr := NewCrossRepo(g)
	stats := cr.ResolveAll()

	assert.Equal(t, 0, stats.CrossRepoEdges, "must not cross into an unimported, unrelated workspace")
	assert.Equal(t, "unresolved::string", edge.To)
	assert.False(t, edge.CrossRepo)
}

// TestCrossRepoResolveAll_BindsInboundEdgeIntoChangedRepo locks the warm-restart
// completeness guarantee: when an unchanged consumer repo already holds a bare
// unresolved reference and a provider repo later adds the matching definition,
// the whole-graph cross-repo resolve must bind that inbound reference. A pass
// scoped to only the changed provider's OWN out-edges would never see the
// consumer-owned edge, which is why the pre-enrich cross-repo resolve stays
// whole-graph.
func TestCrossRepoResolveAll_BindsInboundEdgeIntoChangedRepo(t *testing.T) {
	g := graph.New()

	// Unchanged consumer repoA: a call with no local definition — bare unresolved.
	g.AddNode(&graph.Node{ID: "repoA/a.go::Caller", Kind: graph.KindFunction, Name: "Caller", FilePath: "repoA/a.go", Language: "go", RepoPrefix: "repoA"})
	// Changed provider repoB: just added Foo.
	g.AddNode(&graph.Node{ID: "repoB/b.go::Foo", Kind: graph.KindFunction, Name: "Foo", FilePath: "repoB/b.go", Language: "go", RepoPrefix: "repoB"})
	wireImport(g, "repoA/a.go", "repoB", "repoB/b.go")

	inbound := &graph.Edge{From: "repoA/a.go::Caller", To: "unresolved::Foo", Kind: graph.EdgeCalls, FilePath: "repoA/a.go", Line: 5}
	g.AddEdge(inbound)

	// The edge is owned by the unchanged consumer, so it is absent from the
	// changed provider's own out-edge set (graph.GetRepoEdges("repoB")).
	require.Empty(t, g.GetRepoEdges("repoB"),
		"the inbound edge must not appear in the changed provider's own out-edges")

	NewCrossRepo(g).ResolveAll()

	assert.Equal(t, "repoB/b.go::Foo", inbound.To,
		"the whole-graph cross-repo resolve must bind the unchanged consumer's inbound reference into the changed provider")
	assert.True(t, inbound.CrossRepo)
}

type crossRepoPassCountingStore struct {
	graph.Store
	directoryIndexBuilds    int
	dependencyIndexBuilds   int
	reachabilityIndexBuilds int
}

func (s *crossRepoPassCountingStore) FileNodeIdentitiesSeq(repoPrefixes []string) iter.Seq[graph.FileNodeIdentity] {
	s.directoryIndexBuilds++
	return graph.FileNodeIdentitiesSeq(s.Store, repoPrefixes)
}

func (s *crossRepoPassCountingStore) RepoNodeIdentitiesSeq(
	repoPrefixes []string,
	kinds ...graph.NodeKind,
) iter.Seq[graph.RepoNodeIdentity] {
	s.dependencyIndexBuilds++
	return graph.RepoNodeIdentitiesSeq(s.Store, repoPrefixes, kinds...)
}

func (s *crossRepoPassCountingStore) EdgesLightSeq(kinds ...graph.EdgeKind) iter.Seq[*graph.Edge] {
	if len(kinds) == 1 && kinds[0] == graph.EdgeImports {
		s.reachabilityIndexBuilds++
	}
	return graph.EdgesLightSeq(s.Store, kinds...)
}

func TestCrossRepoResolveFilesAndIncoming_BatchesBothDirectionsWithOneIndexBuild(t *testing.T) {
	g := &crossRepoPassCountingStore{Store: graph.New()}
	const (
		changedCallerFile   = "repoA/pkg/caller.go"
		outgoingTargetFile  = "repoB/lib/helper.go"
		incomingCallerFile  = "repoC/pkg/caller.go"
		changedProviderFile = "repoD/lib/added.go"
	)

	g.AddNode(&graph.Node{
		ID: "repoA/pkg/caller.go::Caller", Kind: graph.KindFunction, Name: "Caller",
		FilePath: changedCallerFile, Language: "go", RepoPrefix: "repoA",
	})
	g.AddNode(&graph.Node{
		ID: "repoB/lib/helper.go::Helper", Kind: graph.KindFunction, Name: "Helper",
		FilePath: outgoingTargetFile, Language: "go", RepoPrefix: "repoB",
	})
	wireImport(g, changedCallerFile, "repoB", outgoingTargetFile)
	outgoing := &graph.Edge{
		From: "repoA/pkg/caller.go::Caller", To: "unresolved::Helper",
		Kind: graph.EdgeCalls, FilePath: changedCallerFile, Line: 7,
	}
	g.AddEdge(outgoing)

	g.AddNode(&graph.Node{
		ID: "repoC/pkg/caller.go::Caller", Kind: graph.KindFunction, Name: "Caller",
		FilePath: incomingCallerFile, Language: "go", RepoPrefix: "repoC",
	})
	g.AddNode(&graph.Node{
		ID: "repoD/lib/added.go::Added", Kind: graph.KindFunction, Name: "Added",
		FilePath: changedProviderFile, Language: "go", RepoPrefix: "repoD",
	})
	wireImport(g, incomingCallerFile, "repoD", changedProviderFile)
	incoming := &graph.Edge{
		From: "repoC/pkg/caller.go::Caller", To: "repoD::unresolved::Added",
		Kind: graph.EdgeCalls, FilePath: incomingCallerFile, Line: 11,
	}
	g.AddEdge(incoming)

	cr := NewCrossRepo(g)
	emptyStats := cr.ResolveFilesAndIncoming([]string{"missing.go"})
	require.Zero(t, emptyStats.Resolved)
	require.Zero(t, g.directoryIndexBuilds)
	require.Zero(t, g.dependencyIndexBuilds)
	require.Zero(t, g.reachabilityIndexBuilds)

	stats := cr.ResolveFilesAndIncoming([]string{
		changedProviderFile,
		changedCallerFile,
		changedCallerFile,
	})

	require.Equal(t, 2, stats.Resolved)
	require.Equal(t, 2, stats.CrossRepoEdges)
	assert.Equal(t, "repoB/lib/helper.go::Helper", outgoing.To)
	assert.True(t, outgoing.CrossRepo)
	assert.Equal(t, "repoD/lib/added.go::Added", incoming.To)
	assert.True(t, incoming.CrossRepo)
	require.Zero(t, g.directoryIndexBuilds, "name-only calls do not need directory candidates")
	require.Equal(t, 1, g.dependencyIndexBuilds)
	require.Equal(t, 1, g.reachabilityIndexBuilds)
}

func TestCrossRepoResolveFilesAndIncoming_BuildsDirectoryIndexForImportFallback(t *testing.T) {
	g := &crossRepoPassCountingStore{Store: graph.New()}
	const caller = "repoA/app/main.go"
	const target = "repoB/lib/utils/utils.go"
	const dependency = "dep::example.org/vendor"
	g.AddBatch([]*graph.Node{
		{ID: caller, Kind: graph.KindFile, FilePath: caller, Language: "go", RepoPrefix: "repoA"},
		{ID: target, Kind: graph.KindFile, FilePath: target, Language: "go", RepoPrefix: "repoB"},
		{ID: dependency, Kind: graph.KindContract, RepoPrefix: "repoA"},
	}, nil)
	edges := []*graph.Edge{
		{From: caller, To: "unresolved::import::repoB/lib/utils", Kind: graph.EdgeImports, FilePath: caller, Line: 2},
		{From: caller, To: "unresolved::import::example.com/repoB/lib/utils", Kind: graph.EdgeImports, FilePath: caller, Line: 3},
		{From: caller, To: "unresolved::import::example.org/vendor/sub", Kind: graph.EdgeImports, FilePath: caller, Line: 4},
	}
	g.AddBatch(nil, edges)
	stats := NewCrossRepo(g).ResolveFilesAndIncoming([]string{caller})

	require.Equal(t, 3, stats.Resolved)
	require.Equal(t, 2, stats.CrossRepoEdges)
	for _, edge := range edges[:2] {
		require.Equal(t, target, edge.To)
		require.True(t, edge.CrossRepo)
	}
	require.Equal(t, dependency, edges[2].To)
	require.False(t, edges[2].CrossRepo)
	require.Equal(t, 1, g.directoryIndexBuilds, "imports share the directory fallback")
}

// The cross-repo name-only fallback never lands a Python attribute call on an
// object (`d.get()`, marked py_object_receiver by the extractor) on a free
// function; unmarked calls — a module-qualified Python call, Go's
// `pkg.Func()` — keep binding as before.
func TestCrossRepoResolveAll_PythonObjectMethodCallSkipsFunctions(t *testing.T) {
	cases := []struct {
		name, ext, lang string
		meta            map[string]any
		bind            bool
	}{
		{"python object receiver", ".py", "python", map[string]any{"py_object_receiver": true}, false},
		{"python module receiver", ".py", "python", nil, true},
		{"go package call", ".go", "go", nil, true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			g := graph.New()
			caller, targetFile := "repoA/pkg/b"+tc.ext, "repoB/pkg/a"+tc.ext
			target := targetFile + "::get"
			g.AddNode(&graph.Node{ID: caller + "::use", Kind: graph.KindFunction, Name: "use", FilePath: caller, Language: tc.lang, RepoPrefix: "repoA"})
			g.AddNode(&graph.Node{ID: target, Kind: graph.KindFunction, Name: "get", FilePath: targetFile, Language: tc.lang, RepoPrefix: "repoB"})
			wireImport(g, caller, "repoB", targetFile)
			edge := &graph.Edge{From: caller + "::use", To: "unresolved::*.get", Kind: graph.EdgeCalls, FilePath: caller, Line: 2, Meta: tc.meta}
			g.AddEdge(edge)

			NewCrossRepo(g).ResolveAll()
			want := "unresolved::*.get"
			if tc.bind {
				want = target
			}
			assert.Equal(t, want, edge.To)
		})
	}
}

// A call whose receiver type has the name of several types goes to the method of the
// one that the caller's file declares, or that is in a folder which the file is in or
// imports from. If that doesn't leave exactly one, the call stays open.
func TestCrossRepoResolveAll_MethodOfVisibleType(t *testing.T) {
	const caller = "repo/ui/use"
	for _, tc := range []struct {
		name, lang, ext string
		types           []string // files that declare the type Server with the method Halt
		imports         []string
		want            string
	}{
		{"one type", "go", ".go", []string{"repo/a/a"}, nil, "repo/a/a"},
		{"no import of either", "go", ".go", []string{"repo/a/a", "repo/b/b"}, nil, ""},
		{"import of another folder", "go", ".go", []string{"repo/a/a", "repo/b/b"}, []string{"repo/c/c"}, ""},
		{"import of one", "go", ".go", []string{"repo/a/a", "repo/b/b"}, []string{"repo/b/b"}, "repo/b/b"},
		{"import of both", "go", ".go", []string{"repo/a/a", "repo/b/b"}, []string{"repo/a/a", "repo/b/b"}, ""},
		{"own folder", "go", ".go", []string{"repo/a/a", "repo/ui/ui"}, nil, "repo/ui/ui"},
		{"own folder for each platform", "go", ".go", []string{"repo/a/a", "repo/ui/ui_linux", "repo/ui/ui_windows"}, nil, "repo/ui/ui_linux"},
		{"python import of one", "python", ".py", []string{"repo/a/a", "repo/b/b"}, []string{"repo/b/b"}, "repo/b/b"},
		{"python own file", "python", ".py", []string{"repo/ui/other", "repo/ui/use"}, nil, "repo/ui/use"},
		{"python two files of a folder", "python", ".py", []string{"repo/b/b", "repo/b/c"}, []string{"repo/b/b"}, ""},
		{"java import of the type", "java", ".java", []string{"repo/b/Server", "repo/b/Token", "repo/ui/Token"}, []string{"external::b/Server"}, "repo/b/Server"},
		{"java import of a nested type", "java", ".java", []string{"repo/b/Server", "repo/b/Token"}, []string{"external::b/Token/Server"}, "repo/b/Token"},
		{"java import of another member", "java", ".java", []string{"repo/b/Server", "repo/b/Token"}, []string{"external::b/Token/other"}, ""},
		{"two types of another repository", "go", ".go", []string{"lib/a/a", "lib/b/b"}, []string{"lib/c/c"}, ""},
		{"import of one from another repository", "go", ".go", []string{"lib/a/a", "lib/b/b"}, []string{"lib/b/b"}, "lib/b/b"},
		{"own types come first", "go", ".go", []string{"repo/a/a", "repo/b/b", "lib/b/b"}, []string{"lib/b/b"}, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			g := graph.New()
			add := func(file, name string, kind graph.NodeKind, line int, meta map[string]any) string {
				repo, _, _ := strings.Cut(file, "/")
				path := file + tc.ext
				g.AddNode(&graph.Node{ID: path, Kind: graph.KindFile, Name: path, FilePath: path, Language: tc.lang, RepoPrefix: repo})
				id := path + "::" + name
				g.AddNode(&graph.Node{ID: id, Kind: kind, Name: name[strings.Index(name, ".")+1:], FilePath: path, StartLine: line, Language: tc.lang, RepoPrefix: repo, Meta: meta})
				return id
			}
			use := add(caller, "Use", graph.KindFunction, 1, nil)
			for _, file := range tc.types {
				add(file, "Server.Halt", graph.KindMethod, 5, map[string]any{"receiver": "Server"})
				overload := add(file, "Server.Halt_L9", graph.KindMethod, 9, map[string]any{"receiver": "Server"})
				g.GetNode(overload).Name = "Halt"
			}
			for i, file := range tc.imports {
				if strings.HasPrefix(file, "external::") {
					g.AddEdge(&graph.Edge{From: caller + tc.ext, To: file, Kind: graph.EdgeImports, FilePath: caller + tc.ext, Line: i + 1})
					continue
				}
				add(file, "Other", graph.KindFunction, 1, nil)
				repo, _, _ := strings.Cut(file, "/")
				g.AddEdge(&graph.Edge{From: caller + tc.ext, To: file + tc.ext, Kind: graph.EdgeImports, FilePath: caller + tc.ext, Line: i + 1, CrossRepo: repo != "repo"})
			}
			g.AddEdge(&graph.Edge{From: use, To: "unresolved::*.Halt", Kind: graph.EdgeCalls, FilePath: caller + tc.ext, Line: 20, Meta: map[string]any{"receiver_type": "Server"}})

			NewCrossRepo(g).ResolveAll()
			want := "unresolved::*.Halt"
			if tc.want != "" {
				want = tc.want + tc.ext + "::Server.Halt"
			}
			var got []string
			for _, e := range g.GetOutEdges(use) {
				if e.Kind == graph.EdgeCalls {
					got = append(got, e.To)
				}
			}
			assert.Equal(t, []string{want}, got)
		})
	}
}
