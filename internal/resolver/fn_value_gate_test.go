package resolver

import (
	"slices"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/zzet/gortex/internal/graph"
)

// fnValueCandidateEdge mirrors what the per-language capture emits: a
// placeholder reference into the fn-value namespace, carrying the captured name
// in Meta for the gate to bind.
func fnValueCandidateEdge(from, name, file string, line int) *graph.Edge {
	return &graph.Edge{
		From:     from,
		To:       fnValueUnresolvedPrefix + name,
		Kind:     graph.EdgeReferences,
		FilePath: file,
		Line:     line,
		Origin:   graph.OriginSpeculative,
		Meta: map[string]any{
			"via":           fnValueCandidateVia,
			"fn_value_name": name,
		},
	}
}

const fnValueUnresolvedPrefix = "unresolved::fnvalue::"

func boundCallbackEdge(g graph.Store, from, to string) *graph.Edge {
	for _, e := range g.GetOutEdges(from) {
		if e.To != to || e.Meta == nil {
			continue
		}
		if v, _ := e.Meta["via"].(string); v == fnValueRegistrationVia {
			return e
		}
	}
	return nil
}

// TestCallbackGateRejectsUnboundIdentifiers is the A3 named test: the gate binds
// a captured value-position identifier that names a same-file function and
// drops one that resolves to nothing, and the bound edge rides a filterable
// provenance tier rather than a flat heuristic flag.
func TestCallbackGateRejectsUnboundIdentifiers(t *testing.T) {
	g := graph.New()
	// A real same-file function the registration can bind to.
	g.AddNode(&graph.Node{
		ID: "router.go::handler", Kind: graph.KindFunction, Name: "handler",
		FilePath: "router.go", StartLine: 10, Language: "go",
	})
	g.AddNode(&graph.Node{
		ID: "router.go::register", Kind: graph.KindFunction, Name: "register",
		FilePath: "router.go", StartLine: 3, Language: "go",
	})
	// One bindable candidate (handler exists) and one unbound (ghost is a
	// local / undefined name — never a function node in this file).
	g.AddEdge(fnValueCandidateEdge("router.go::register", "handler", "router.go", 4))
	g.AddEdge(fnValueCandidateEdge("router.go::register", "ghost", "router.go", 5))
	// A builtin-shaped candidate must also be skipped before any lookup.
	g.AddEdge(fnValueCandidateEdge("router.go::register", "nil", "router.go", 6))

	landed := ResolveFnValueCallbacks(g)
	assert.Equal(t, 1, landed, "only the bound candidate should land")

	bound := boundCallbackEdge(g, "router.go::register", "router.go::handler")
	require.NotNil(t, bound, "the bound handler should produce a callback-registration edge")
	assert.Equal(t, graph.EdgeReferences, bound.Kind)
	assert.Equal(t, graph.OriginASTInferred, bound.Origin, "callback edge must ride a filterable tier")
	assert.Equal(t, SynthFnValueCallback, bound.Meta[MetaSynthesizedBy])
	assert.Equal(t, "handler", bound.Meta["fn_value_name"])

	// The unbound and builtin candidates must not have produced any real edge.
	for _, e := range g.GetOutEdges("router.go::register") {
		if e.Meta == nil {
			continue
		}
		if v, _ := e.Meta["via"].(string); v == fnValueRegistrationVia {
			assert.Equal(t, "router.go::handler", e.To, "no registration edge should bind ghost/nil")
		}
	}
}

// TestCallbackGateIdempotent confirms a second pass lands nothing new — the
// synthesizer is a safe full-recompute.
func TestCallbackGateIdempotent(t *testing.T) {
	g := graph.New()
	g.AddNode(&graph.Node{
		ID: "h.go::onClick", Kind: graph.KindFunction, Name: "onClick",
		FilePath: "h.go", StartLine: 8, Language: "go",
	})
	g.AddEdge(fnValueCandidateEdge("h.go::wire", "onClick", "h.go", 2))

	first := ResolveFnValueCallbacks(g)
	second := ResolveFnValueCallbacks(g)
	assert.Equal(t, 1, first)
	assert.Equal(t, 1, second, "the bound edge re-derives identically; AddEdge dedupes")
}

// ungatedFnValueCandidateEdge is a qualified-path candidate the gate may resolve
// cross-module.
func ungatedFnValueCandidateEdge(from, name, file string, line int) *graph.Edge {
	e := fnValueCandidateEdge(from, name, file, line)
	e.Meta["fn_value_ungated"] = true
	return e
}

// TestCallbackGateSameFileTier pins the high-confidence tier for a same-file
// binding.
func TestCallbackGateSameFileTier(t *testing.T) {
	g := graph.New()
	g.AddNode(&graph.Node{ID: "a.go::handler", Kind: graph.KindFunction, Name: "handler", FilePath: "a.go", Language: "go"})
	g.AddNode(&graph.Node{ID: "a.go::register", Kind: graph.KindFunction, Name: "register", FilePath: "a.go", Language: "go"})
	g.AddEdge(fnValueCandidateEdge("a.go::register", "handler", "a.go", 4))

	assert.Equal(t, 1, ResolveFnValueCallbacks(g))
	e := boundCallbackEdge(g, "a.go::register", "a.go::handler")
	require.NotNil(t, e)
	assert.Equal(t, 0.6, e.Confidence, "same-file binding rides the high-confidence tier")
}

// TestCallbackGateBareGoNameBindsOnlyAFunction pins that a value captured as a
// bare Go name skips the methods of that name, whichever comes first.
func TestCallbackGateBareGoNameBindsOnlyAFunction(t *testing.T) {
	bare := func(name string, line int) *graph.Edge {
		e := fnValueCandidateEdge("a.go::register", name, "a.go", line)
		e.Meta["fn_ref_form"] = "bare"
		return e
	}
	g := graph.New()
	g.AddNode(&graph.Node{ID: "a.go::T.handler", Kind: graph.KindMethod, Name: "handler", FilePath: "a.go", StartLine: 1, Language: "go"})
	g.AddNode(&graph.Node{ID: "a.go::handler", Kind: graph.KindFunction, Name: "handler", FilePath: "a.go", StartLine: 2, Language: "go"})
	g.AddNode(&graph.Node{ID: "a.go::T.root", Kind: graph.KindMethod, Name: "root", FilePath: "a.go", StartLine: 3, Language: "go"})
	g.AddNode(&graph.Node{ID: "a.go::register", Kind: graph.KindFunction, Name: "register", FilePath: "a.go", StartLine: 4, Language: "go"})
	g.AddEdge(bare("handler", 5))
	g.AddEdge(bare("root", 6))

	assert.Equal(t, 1, ResolveFnValueCallbacks(g))
	require.NotNil(t, boundCallbackEdge(g, "a.go::register", "a.go::handler"))
	assert.Nil(t, boundCallbackEdge(g, "a.go::register", "a.go::T.handler"))
	assert.Nil(t, boundCallbackEdge(g, "a.go::register", "a.go::T.root"))
}

// TestCallbackGateCrossModuleUngated pins that a qualified-path (ungated)
// candidate binds to a uniquely-named function cross-module at a lower tier.
func TestCallbackGateCrossModuleUngated(t *testing.T) {
	g := graph.New()
	g.AddNode(&graph.Node{ID: "lib.rs::process", Kind: graph.KindFunction, Name: "process", FilePath: "lib.rs", Language: "rust"})
	g.AddNode(&graph.Node{ID: "main.rs::run", Kind: graph.KindFunction, Name: "run", FilePath: "main.rs", Language: "rust"})
	g.AddEdge(ungatedFnValueCandidateEdge("main.rs::run", "process", "main.rs", 3))

	assert.Equal(t, 1, ResolveFnValueCallbacks(g))
	e := boundCallbackEdge(g, "main.rs::run", "lib.rs::process")
	require.NotNil(t, e, "cross-module ungated candidate binds")
	assert.Equal(t, 0.45, e.Confidence, "cross-module binding rides the lower tier")
}

func TestCallbackGateRustNameDoesNotHideForeignCallback(t *testing.T) {
	g := graph.New()
	const caller = "web/main.js::run"
	const local = "web/task.js::process"
	const foreign = "core/src/lib.rs::process"
	g.AddNode(&graph.Node{ID: caller, Kind: graph.KindFunction, FilePath: "web/main.js", Name: "run", Language: "javascript"})
	g.AddNode(&graph.Node{ID: local, Kind: graph.KindFunction, FilePath: "web/task.js", Name: "process", Language: "javascript"})
	g.AddNode(&graph.Node{ID: foreign, Kind: graph.KindFunction, FilePath: "core/src/lib.rs", Name: "process", Language: "rust"})
	g.AddEdge(ungatedFnValueCandidateEdge(caller, "process", "web/main.js", 2))
	ResolveFnValueCallbacks(g)
	require.NotNil(t, boundCallbackEdge(g, caller, local))
	require.Nil(t, boundCallbackEdge(g, caller, foreign))
}

func TestCallbackGateRustCrateBoundary(t *testing.T) {
	const caller = "repo/app/src/run.rs"
	const id = caller + "::run"
	for _, tc := range []struct{ file, lang string }{
		{"other/app/src/lib.rs", "rust"},
		{"repo/other/src/lib.rs", "rust"},
		{"repo/app/src/bin/admin.rs", "rust"},
		{"repo/app/src/util.go", "go"},
		{"other/tests/scenario.rs", "rust"},
	} {
		t.Run(tc.file, func(t *testing.T) {
			g := graph.New()
			g.AddNode(&graph.Node{ID: id, Kind: graph.KindFunction, FilePath: caller, Name: "run", Language: "rust"})
			g.AddNode(&graph.Node{ID: tc.file + "::process", Kind: graph.KindFunction, FilePath: tc.file, Name: "process", Language: tc.lang})
			g.AddEdge(ungatedFnValueCandidateEdge(id, "process", caller, 2))
			require.Zero(t, ResolveFnValueCallbacks(g), "the only name match is outside the crate")

			const local = "repo/app/src/lib.rs"
			g.AddNode(&graph.Node{ID: local + "::process", Kind: graph.KindFunction, FilePath: local, Name: "process", Language: "rust"})
			ResolveFnValueCallbacks(g)
			require.NotNil(t, boundCallbackEdge(g, id, local+"::process"), "an unrelated name must not hide a local callback")
		})
	}
}

// TestCallbackGateGoValueStaysInReachablePackages pins that a Go selector binds
// only to a declaration of the file's own package or of one the file imports,
// and that another repository doesn't change what is unique.
func TestCallbackGateGoValueStaysInReachablePackages(t *testing.T) {
	for _, tc := range []struct {
		name            string
		target          string
		imports, second bool
		want            bool
	}{
		{name: "not imported", target: "r/shapes/shape.go"},
		{name: "imported", target: "r/shapes/shape.go", imports: true, want: true},
		{name: "own package", target: "r/report/other.go", want: true},
		{name: "imported, other repository has the name", target: "r/shapes/shape.go", imports: true, second: true, want: true},
		{name: "another repository, not imported", target: "s/shapes/shape.go"},
		{name: "another repository, imported", target: "s/shapes/shape.go", imports: true, want: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			g := graph.New()
			prefix := tc.target[:1]
			g.AddNode(&graph.Node{ID: "r/report/report.go", Kind: graph.KindFile, FilePath: "r/report/report.go", RepoPrefix: "r", Language: "go"})
			g.AddNode(&graph.Node{ID: "r/report/report.go::title", Kind: graph.KindFunction, Name: "title", FilePath: "r/report/report.go", RepoPrefix: "r", Language: "go"})
			g.AddNode(&graph.Node{ID: tc.target + "::Shape.Caption", Kind: graph.KindMethod, Name: "Caption", FilePath: tc.target, RepoPrefix: prefix, Language: "go"})
			if tc.second {
				g.AddNode(&graph.Node{ID: "s/x.go::X.Caption", Kind: graph.KindMethod, Name: "Caption", FilePath: "s/x.go", RepoPrefix: "s", Language: "go"})
			}
			if tc.imports {
				g.AddEdge(&graph.Edge{From: "r/report/report.go", To: prefix + "/shapes/doc.go", Kind: graph.EdgeImports, FilePath: "r/report/report.go", Line: 3})
			}
			g.AddEdge(ungatedFnValueCandidateEdge("r/report/report.go::title", "Caption", "r/report/report.go", 5))
			ResolveFnValueCallbacks(g)
			assert.Equal(t, tc.want, boundCallbackEdge(g, "r/report/report.go::title", tc.target+"::Shape.Caption") != nil)
		})
	}
}

// TestCallbackGateGoValueFromExternalPackage pins that a function of the
// standard library or of a dependency, which has no file, binds as a value in a
// file that imports its package, and only there.
func TestCallbackGateGoValueFromExternalPackage(t *testing.T) {
	const file = "r/report/report.go"
	for _, tc := range []struct {
		name, target, imports string
		want                  bool
	}{
		{name: "standard library", target: "r::stdlib::time::Now", imports: "external::time", want: true},
		{name: "standard library, not imported", target: "r::stdlib::time::Now", imports: "external::os"},
		{name: "standard library of another repository", target: "s::stdlib::time::Now", imports: "external::time"},
		{name: "dependency", target: "dep::github.com/o/dep/sub::Now", imports: "dep::github.com/o/dep", want: true},
		{name: "dependency, not imported", target: "dep::github.com/o/dep/sub::Now", imports: "dep::github.com/o/de"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			g := graph.New()
			prefix, _, _ := strings.Cut(tc.target, "::")
			if prefix == "dep" {
				prefix = ""
			}
			g.AddNode(&graph.Node{ID: file, Kind: graph.KindFile, FilePath: file, RepoPrefix: "r", Language: "go"})
			g.AddNode(&graph.Node{ID: file + "::title", Kind: graph.KindFunction, Name: "title", FilePath: file, RepoPrefix: "r", Language: "go"})
			g.AddNode(&graph.Node{ID: tc.target, Kind: graph.KindFunction, Name: "Now", RepoPrefix: prefix})
			g.AddEdge(&graph.Edge{From: file, To: tc.imports, Kind: graph.EdgeImports, FilePath: file, Line: 3})
			g.AddEdge(ungatedFnValueCandidateEdge(file+"::title", "Now", file, 5))
			ResolveFnValueCallbacks(g)
			assert.Equal(t, tc.want, boundCallbackEdge(g, file+"::title", tc.target) != nil)
		})
	}
}

// TestCallbackGateCrossModuleAmbiguousDropped pins that an ungated candidate
// matching more than one function anywhere is refused.
func TestCallbackGateCrossModuleAmbiguousDropped(t *testing.T) {
	g := graph.New()
	g.AddNode(&graph.Node{ID: "a.rs::process", Kind: graph.KindFunction, Name: "process", FilePath: "a.rs", Language: "rust"})
	g.AddNode(&graph.Node{ID: "b.rs::process", Kind: graph.KindFunction, Name: "process", FilePath: "b.rs", Language: "rust"})
	g.AddNode(&graph.Node{ID: "main.rs::run", Kind: graph.KindFunction, Name: "run", FilePath: "main.rs", Language: "rust"})
	g.AddEdge(ungatedFnValueCandidateEdge("main.rs::run", "process", "main.rs", 3))

	assert.Equal(t, 0, ResolveFnValueCallbacks(g), "ambiguous cross-module candidate dropped")
}

// TestCallbackGateNonUngatedStaysSameFile pins that a non-ungated candidate is
// never resolved cross-module even when a unique match exists elsewhere.
func TestCallbackGateNonUngatedStaysSameFile(t *testing.T) {
	g := graph.New()
	g.AddNode(&graph.Node{ID: "lib.go::process", Kind: graph.KindFunction, Name: "process", FilePath: "lib.go", Language: "go"})
	g.AddNode(&graph.Node{ID: "main.go::run", Kind: graph.KindFunction, Name: "run", FilePath: "main.go", Language: "go"})
	g.AddEdge(fnValueCandidateEdge("main.go::run", "process", "main.go", 3)) // not ungated

	assert.Equal(t, 0, ResolveFnValueCallbacks(g), "non-ungated candidate never binds cross-module")
}

func specialFnValueEdge(from, name, file string, line int, recvHint string) *graph.Edge {
	e := fnValueCandidateEdge(from, name, file, line)
	e.Meta["fn_ref_form"] = "special"
	if recvHint != "" {
		e.Meta["fn_ref_recv_hint"] = recvHint
	}
	return e
}

// TestCallbackGateSpecialSelfMember pins that a `this.m` reference binds to the
// enclosing type's method, never a coincidentally-named top-level function.
func TestCallbackGateSpecialSelfMember(t *testing.T) {
	g := graph.New()
	g.AddNode(&graph.Node{ID: "c.ts::C.handle", Kind: graph.KindMethod, Name: "handle", FilePath: "c.ts", Meta: map[string]any{"receiver": "C"}})
	g.AddNode(&graph.Node{ID: "c.ts::C.wire", Kind: graph.KindMethod, Name: "wire", FilePath: "c.ts", Meta: map[string]any{"receiver": "C"}})
	g.AddNode(&graph.Node{ID: "other.ts::handle", Kind: graph.KindFunction, Name: "handle", FilePath: "other.ts"})
	g.AddEdge(specialFnValueEdge("c.ts::C.wire", "handle", "c.ts", 5, "<self>"))

	ResolveFnValueCallbacks(g)
	bound := boundCallbackEdge(g, "c.ts::C.wire", "c.ts::C.handle")
	require.NotNil(t, bound, "this.handle binds to the enclosing class's handle")
	assert.Equal(t, "special", bound.Meta["fn_ref_form"])
	assert.Equal(t, graph.OriginASTResolved, bound.Origin)
	assert.Nil(t, boundCallbackEdge(g, "c.ts::C.wire", "other.ts::handle"), "must not bind the top-level handle")
}

// TestCallbackGateSpecialTypeQualified pins that `Foo::bar` binds to type Foo's
// bar method, not a same-named free function.
func TestCallbackGateSpecialTypeQualified(t *testing.T) {
	g := graph.New()
	g.AddNode(&graph.Node{ID: "f.java::Foo.bar", Kind: graph.KindMethod, Name: "bar", FilePath: "f.java", Meta: map[string]any{"receiver": "Foo"}})
	g.AddNode(&graph.Node{ID: "g.java::bar", Kind: graph.KindFunction, Name: "bar", FilePath: "g.java"})
	g.AddNode(&graph.Node{ID: "m.java::M.run", Kind: graph.KindMethod, Name: "run", FilePath: "m.java", Meta: map[string]any{"receiver": "M"}})
	e := specialFnValueEdge("m.java::M.run", "bar", "m.java", 3, "Foo")
	e.Meta["fn_value_ungated"] = true
	g.AddEdge(e)

	ResolveFnValueCallbacks(g)
	bound := boundCallbackEdge(g, "m.java::M.run", "f.java::Foo.bar")
	require.NotNil(t, bound, "Foo::bar binds to Foo's bar method")
	assert.Equal(t, graph.OriginASTResolved, bound.Origin)
	assert.Equal(t, "special", bound.Meta["fn_ref_form"])
	assert.Nil(t, boundCallbackEdge(g, "m.java::M.run", "g.java::bar"), "must not bind the free function")
}

// TestCallbackGateSkipGateUnique pins a curated-HOF string callable binding to
// the sole repo-wide function of that name at the gate-skip tier.
func TestCallbackGateSkipGateUnique(t *testing.T) {
	g := graph.New()
	g.AddNode(&graph.Node{ID: "lib.php::helper", Kind: graph.KindFunction, Name: "helper", FilePath: "lib.php"})
	g.AddNode(&graph.Node{ID: "main.php::run", Kind: graph.KindFunction, Name: "run", FilePath: "main.php"})
	e := fnValueCandidateEdge("main.php::run", "helper", "main.php", 3)
	e.Meta["skip_gate"] = true
	e.Meta["fn_ref_form"] = "php_string_callable"
	g.AddEdge(e)

	ResolveFnValueCallbacks(g)
	bound := boundCallbackEdge(g, "main.php::run", "lib.php::helper")
	require.NotNil(t, bound, "unique string callable binds cross-file")
	assert.Equal(t, 0.5, bound.Confidence)
	assert.Equal(t, "php_string_callable", bound.Meta["fn_ref_form"])
}

// TestCallbackGateSkipGateAmbiguousDropped pins that a string callable whose
// name has two definitions is dropped.
func TestCallbackGateSkipGateAmbiguousDropped(t *testing.T) {
	g := graph.New()
	g.AddNode(&graph.Node{ID: "a.php::helper", Kind: graph.KindFunction, Name: "helper", FilePath: "a.php"})
	g.AddNode(&graph.Node{ID: "b.php::helper", Kind: graph.KindFunction, Name: "helper", FilePath: "b.php"})
	g.AddNode(&graph.Node{ID: "main.php::run", Kind: graph.KindFunction, Name: "run", FilePath: "main.php"})
	e := fnValueCandidateEdge("main.php::run", "helper", "main.php", 3)
	e.Meta["skip_gate"] = true
	g.AddEdge(e)

	assert.Equal(t, 0, ResolveFnValueCallbacks(g), "ambiguous string callable dropped")
}

// TestCallbackGateSkipGateStaticString pins that a `'Foo::bar'` string callable
// binds to Foo's bar method, not a same-named free function.
func TestCallbackGateSkipGateStaticString(t *testing.T) {
	g := graph.New()
	g.AddNode(&graph.Node{ID: "f.php::Foo.bar", Kind: graph.KindMethod, Name: "bar", FilePath: "f.php", Meta: map[string]any{"receiver": "Foo"}})
	g.AddNode(&graph.Node{ID: "g.php::bar", Kind: graph.KindFunction, Name: "bar", FilePath: "g.php"})
	g.AddNode(&graph.Node{ID: "main.php::run", Kind: graph.KindFunction, Name: "run", FilePath: "main.php"})
	e := fnValueCandidateEdge("main.php::run", "bar", "main.php", 3)
	e.Meta["skip_gate"] = true
	e.Meta["fn_ref_recv_hint"] = "Foo"
	g.AddEdge(e)

	ResolveFnValueCallbacks(g)
	require.NotNil(t, boundCallbackEdge(g, "main.php::run", "f.php::Foo.bar"), "Foo::bar binds to Foo.bar")
	assert.Nil(t, boundCallbackEdge(g, "main.php::run", "g.php::bar"), "must not bind the free function")
}

func TestResolveMemberByType(t *testing.T) {
	g := graph.New()
	g.AddNode(&graph.Node{ID: "a::Foo.m", Kind: graph.KindMethod, Name: "m", Meta: map[string]any{"receiver": "Foo"}})
	g.AddNode(&graph.Node{ID: "a::Bar.m", Kind: graph.KindMethod, Name: "m", Meta: map[string]any{"receiver": "Bar"}})
	assert.Equal(t, "a::Foo.m", resolveMemberByTypeMemo(g, "Foo", "m", nil))
	assert.Equal(t, "a::Bar.m", resolveMemberByTypeMemo(g, "Bar", "m", nil))
	assert.Equal(t, "", resolveMemberByTypeMemo(g, "Baz", "m", nil), "unknown type does not bind")
}

func TestCallbackGateKeepsCompilerReference(t *testing.T) {
	for name, store := range map[string]graph.Store{
		"memory": graph.New(),
		"sqlite": openFnValueProjectionSQLite(t, "compiler"),
	} {
		t.Run(name, func(t *testing.T) {
			const file = "config.go"
			const from, to = "config.go::register", "config.go::handler"
			confirmed := &graph.Edge{
				From: from, To: to, Kind: graph.EdgeReferences, FilePath: file, Line: 7,
				Origin: graph.OriginLSPResolved, Confidence: 1,
				Meta: map[string]any{"semantic_source": "go-types"},
			}
			// Same endpoints, but only the second site is a name-only match.
			read := &graph.Edge{
				From: from, To: to, Kind: graph.EdgeReferences, FilePath: file, Line: 8,
				Origin: graph.OriginTextMatched, Meta: map[string]any{"ref_context": "value"},
			}
			store.AddBatch([]*graph.Node{
				{ID: from, Name: "register", Kind: graph.KindFunction, FilePath: file},
				{ID: to, Name: "handler", Kind: graph.KindFunction, FilePath: file},
			}, []*graph.Edge{
				confirmed, fnValueCandidateEdge(from, "handler", file, 7),
				read, fnValueCandidateEdge(from, "handler", file, 8),
			})
			ResolveFnValueCallbacks(store)
			in := store.GetInEdges(to)
			require.Len(t, in, 2)
			byLine := map[int]*graph.Edge{in[0].Line: in[0], in[1].Line: in[1]}
			require.NotNil(t, byLine[7])
			require.Equal(t, graph.OriginLSPResolved, byLine[7].Origin)
			require.Equal(t, 1.0, byLine[7].Confidence)
			require.Equal(t, "go-types", byLine[7].Meta["semantic_source"])
			require.NotNil(t, byLine[8])
			require.True(t, isFnValueRegistration(byLine[8]))
			require.Equal(t, "value", byLine[8].Meta["ref_context"])
		})
	}
}

// outRowReadCounter counts the reads of one node's outgoing rows.
type outRowReadCounter struct {
	graph.Store
	id    string
	reads int
}

func (s *outRowReadCounter) GetOutEdgesByNodeIDs(ids []string) map[string][]*graph.Edge {
	if slices.Contains(ids, s.id) {
		s.reads++
	}
	return s.Store.GetOutEdgesByNodeIDs(ids)
}

// TestFnValueSaveReadsImportsOnce pins that the per-save pass takes a file's
// imports from the rows it has read for the candidates, whether it republishes
// a candidate or resolves it.
func TestFnValueSaveReadsImportsOnce(t *testing.T) {
	const file = "r/report/report.go"
	g := graph.New()
	nodes := []*graph.Node{
		{ID: file, Kind: graph.KindFile, FilePath: file, RepoPrefix: "r", Language: "go"},
		{ID: file + "::title", Kind: graph.KindFunction, Name: "title", FilePath: file, RepoPrefix: "r", Language: "go"},
	}
	g.AddBatch(nodes, nil)
	g.AddNode(&graph.Node{ID: "r/shapes/shape.go::Shape.Caption", Kind: graph.KindMethod, Name: "Caption", FilePath: "r/shapes/shape.go", RepoPrefix: "r", Language: "go"})
	g.AddEdge(&graph.Edge{From: file, To: "r/shapes/shape.go", Kind: graph.EdgeImports, FilePath: file, Line: 3})
	g.AddEdge(ungatedFnValueCandidateEdge(file+"::title", "Caption", file, 5))
	ResolveFnValueCallbacks(g)
	prior := NewFnValuePrior()
	prior.AddFile(file, nodes, g.GetOutEdgesByNodeIDs([]string{file, file + "::title"}))

	for name, p := range map[string]*FnValuePrior{"republished": prior, "resolved": nil} {
		t.Run(name, func(t *testing.T) {
			store := &outRowReadCounter{Store: g, id: file}
			require.Equal(t, 1, ResolveFnValueCallbacksForFiles(store, []string{file}, p))
			assert.Equal(t, 1, store.reads)
		})
	}
}

// An unexported declaration in another Go package is neither a target nor a
// competing definition for a method in the caller's own package.
func TestCallbackGateGoUnexportedNamesStayInPackage(t *testing.T) {
	const file = "r/shop/shop.go"
	const from = file + "::show"
	for _, tc := range []struct {
		name, other, imported string
		local                 bool
	}{
		{"label", "r/store/store.go", "r/store/store.go", false},
		{"étiquette", "s/store/store.go", "s/store/store.go", false},
		{"_label", "", "external::time", false},
		{"label", "r/store/store.go", "r/store/store.go", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			g := graph.New()
			other := tc.other + "::Box." + tc.name
			if tc.other == "" {
				other = "r::stdlib::time::" + tc.name
			}
			local := "r/shop/item.go::Item." + tc.name
			g.AddNode(&graph.Node{ID: other, Name: tc.name, Kind: graph.KindMethod, Language: "go", FilePath: tc.other})
			if tc.local {
				g.AddNode(&graph.Node{ID: local, Name: tc.name, Kind: graph.KindMethod, Language: "go", FilePath: "r/shop/item.go"})
			}
			g.AddEdge(&graph.Edge{From: file, To: tc.imported, Kind: graph.EdgeImports, FilePath: file, Line: 3})
			g.AddEdge(ungatedFnValueCandidateEdge(from, tc.name, file, 7))
			ResolveFnValueCallbacks(g)
			assert.Nil(t, boundCallbackEdge(g, from, other))
			assert.Equal(t, tc.local, boundCallbackEdge(g, from, local) != nil)
		})
	}
}

// A compiler-bound candidate is no longer a placeholder, including on paths
// which read all outgoing references instead of FnValuePlaceholderEdges.
func TestCallbackGateGoFieldAlreadyResolved(t *testing.T) {
	const file = "r/shop/shop.go"
	const from, fn = file + "::show", file + "::label"
	for name, g := range map[string]graph.Store{"memory": graph.New(), "sqlite": openFnValueProjectionSQLite(t, "field")} {
		t.Run(name, func(t *testing.T) {
			field := fnValueCandidateEdge(from, "label", file, 7)
			field.To, field.Origin, field.Confidence = file+"::Item.label", graph.OriginLSPResolved, 1
			field.Meta["semantic_source"] = "go-types"
			g.AddBatch([]*graph.Node{
				{ID: from, Name: "show", Kind: graph.KindFunction, FilePath: file, RepoPrefix: "r"},
				{ID: fn, Name: "label", Kind: graph.KindFunction, FilePath: file, RepoPrefix: "r"},
				{ID: field.To, Name: "label", Kind: graph.KindField, FilePath: file, RepoPrefix: "r"},
			}, []*graph.Edge{field})
			assert.Zero(t, ResolveFnValueCallbacksScoped(g, map[string]bool{"r": true}))
			assert.Zero(t, ResolveFnValueCallbacksForFiles(g, []string{file}, nil))
			assert.Zero(t, ResolveFnValuesAgain(g, map[string]map[string]struct{}{from: {"label": {}}}))
			assert.Empty(t, g.GetInEdges(fn))
		})
	}
}

// An external Go test imports the package next to it. Sharing a directory
// still does not give it access to private methods.
func TestCallbackGateGoPrivateMethodNextToExternalTest(t *testing.T) {
	const file = "r/p/export_test.go"
	const target = "r/p/p.go::Box.label"
	for _, pkg := range []string{"p", "p_test"} {
		t.Run(pkg, func(t *testing.T) {
			g := graph.New()
			g.AddNode(&graph.Node{ID: file, Name: "export_test.go", Kind: graph.KindFile, FilePath: file, Meta: map[string]any{graph.MetaGoPackage: pkg}})
			g.AddNode(&graph.Node{ID: target, Name: "label", Kind: graph.KindMethod, FilePath: "r/p/p.go", Meta: map[string]any{graph.MetaGoPackage: "p"}})
			g.AddEdge(&graph.Edge{From: file, To: "r/p/p.go", Kind: graph.EdgeImports, FilePath: file, Line: 3})
			g.AddEdge(ungatedFnValueCandidateEdge(file+"::show", "label", file, 7))
			ResolveFnValueCallbacks(g)
			assert.Equal(t, pkg == "p", boundCallbackEdge(g, file+"::show", target) != nil)
		})
	}
}

// A checkout indexed before the visibility check may still have a private
// registration. A save must not republish it from the prior.
func TestCallbackGateGoPrivateImportPrior(t *testing.T) {
	const file, dep = "r/p/p.go", "r/q/q.go"
	const from, target = file + "::use", dep + "::Box.label"
	g := graph.New()
	caller := &graph.Node{ID: from, Name: "use", Kind: graph.KindFunction, FilePath: file}
	g.AddNode(caller)
	g.AddNode(&graph.Node{ID: file, Name: "p.go", Kind: graph.KindFile, FilePath: file})
	g.AddNode(&graph.Node{ID: target, Name: "label", Kind: graph.KindMethod, FilePath: dep})
	g.AddEdge(&graph.Edge{From: file, To: dep, Kind: graph.EdgeImports, FilePath: file, Line: 3})
	g.AddEdge(ungatedFnValueCandidateEdge(from, "label", file, 7))
	rows := g.GetOutEdgesByNodeIDs([]string{file, from})
	rows[from] = append(rows[from], &graph.Edge{
		From: from, To: target, Kind: graph.EdgeReferences, FilePath: file, Line: 7,
		Meta: map[string]any{"via": "callback_registration", "fn_value_name": "label"},
	})
	prior := NewFnValuePrior()
	prior.AddFile(file, []*graph.Node{caller}, rows)
	require.Zero(t, ResolveFnValueCallbacksForFiles(g, []string{file}, prior))
	require.Empty(t, g.GetInEdges(target))
}
