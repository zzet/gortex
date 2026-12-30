package analysis

import (
	"fmt"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/zzet/gortex/internal/graph"
	"github.com/zzet/gortex/internal/parser/languages"
	"github.com/zzet/gortex/internal/query"
	"github.com/zzet/gortex/internal/resolver"
	"pgregory.net/rapid"
)

// Feature: gortex-enhancements, Property 1: Contract violation detection completeness

// --- Generators ---

// genParamType generates a random Go parameter type.
func genParamType() *rapid.Generator[string] {
	return rapid.SampledFrom([]string{
		"string", "int", "bool", "float64", "error",
		"context.Context", "[]byte", "map[string]any",
		"*http.Request", "io.Reader",
	})
}

// genSignature builds a "func(...) ..." string from a list of param types.
func buildSignature(params []string) string {
	if len(params) == 0 {
		return "func()"
	}
	named := make([]string, len(params))
	for i, p := range params {
		named[i] = fmt.Sprintf("p%d %s", i, p)
	}
	return fmt.Sprintf("func(%s)", strings.Join(named, ", "))
}

// callerGraphResult holds a generated graph with known callers for a target function.
type callerGraphResult struct {
	Graph     *graph.Graph
	Engine    *query.Engine
	TargetID  string
	OldSig    string
	OldParams []string
	CallerIDs []string
}

// genCallerGraph generates a graph with a target function and N callers.
func genCallerGraph() *rapid.Generator[callerGraphResult] {
	return rapid.Custom(func(t *rapid.T) callerGraphResult {
		g := graph.New()

		// Generate 1-5 old params for the target function
		numOldParams := rapid.IntRange(1, 5).Draw(t, "numOldParams")
		oldParams := make([]string, numOldParams)
		for i := range numOldParams {
			oldParams[i] = genParamType().Draw(t, fmt.Sprintf("oldParam%d", i))
		}
		oldSig := buildSignature(oldParams)

		targetID := "pkg/target.go::TargetFunc"
		g.AddNode(&graph.Node{
			ID:        targetID,
			Kind:      graph.KindFunction,
			Name:      "TargetFunc",
			FilePath:  "pkg/target.go",
			StartLine: 10,
			EndLine:   30,
			Language:  "go",
			Meta:      map[string]any{"signature": oldSig},
		})

		// Generate 1-8 callers
		numCallers := rapid.IntRange(1, 8).Draw(t, "numCallers")
		callerIDs := make([]string, numCallers)
		for i := range numCallers {
			callerID := fmt.Sprintf("pkg/caller%d.go::Caller%d", i, i)
			callerIDs[i] = callerID
			g.AddNode(&graph.Node{
				ID:        callerID,
				Kind:      graph.KindFunction,
				Name:      fmt.Sprintf("Caller%d", i),
				FilePath:  fmt.Sprintf("pkg/caller%d.go", i),
				StartLine: 1,
				EndLine:   20,
				Language:  "go",
			})
			g.AddEdge(&graph.Edge{
				From: callerID,
				To:   targetID,
				Kind: graph.EdgeCalls,
			})
		}

		engine := query.NewEngine(g)
		return callerGraphResult{
			Graph:     g,
			Engine:    engine,
			TargetID:  targetID,
			OldSig:    oldSig,
			OldParams: oldParams,
			CallerIDs: callerIDs,
		}
	})
}

// interfaceGraphResult holds a generated graph with interface implementations.
type interfaceGraphResult struct {
	Graph         *graph.Graph
	Engine        *query.Engine
	MethodID      string
	InterfaceID   string
	ParentTypeID  string
	OldSig        string
	OldParams     []string
	ImplTypeIDs   []string
	ImplMethodIDs []string
}

// genInterfaceGraph generates a graph with an interface, a type implementing it,
// and additional implementor types whose methods should be flagged on signature change.
func genInterfaceGraph() *rapid.Generator[interfaceGraphResult] {
	return rapid.Custom(func(t *rapid.T) interfaceGraphResult {
		g := graph.New()

		// Generate 1-4 old params
		numOldParams := rapid.IntRange(1, 4).Draw(t, "numOldParams")
		oldParams := make([]string, numOldParams)
		for i := range numOldParams {
			oldParams[i] = genParamType().Draw(t, fmt.Sprintf("oldParam%d", i))
		}
		oldSig := buildSignature(oldParams)

		// Interface
		interfaceID := "pkg/iface.go::MyInterface"
		g.AddNode(&graph.Node{
			ID:       interfaceID,
			Kind:     graph.KindInterface,
			Name:     "MyInterface",
			FilePath: "pkg/iface.go",
			Language: "go",
		})

		// Primary type that implements the interface
		parentTypeID := "pkg/impl.go::MyType"
		g.AddNode(&graph.Node{
			ID:       parentTypeID,
			Kind:     graph.KindType,
			Name:     "MyType",
			FilePath: "pkg/impl.go",
			Language: "go",
		})
		g.AddEdge(&graph.Edge{
			From: parentTypeID,
			To:   interfaceID,
			Kind: graph.EdgeImplements,
		})

		// Method on the primary type (this is the one being changed)
		methodID := "pkg/impl.go::MyType.DoWork"
		g.AddNode(&graph.Node{
			ID:        methodID,
			Kind:      graph.KindMethod,
			Name:      "DoWork",
			FilePath:  "pkg/impl.go",
			StartLine: 10,
			EndLine:   20,
			Language:  "go",
			Meta:      map[string]any{"signature": oldSig},
		})
		g.AddEdge(&graph.Edge{
			From: methodID,
			To:   parentTypeID,
			Kind: graph.EdgeMemberOf,
		})

		// Generate 1-5 additional implementor types
		numImpls := rapid.IntRange(1, 5).Draw(t, "numImpls")
		implTypeIDs := make([]string, numImpls)
		implMethodIDs := make([]string, numImpls)
		for i := range numImpls {
			implTypeID := fmt.Sprintf("pkg/impl%d.go::ImplType%d", i, i)
			implTypeIDs[i] = implTypeID
			g.AddNode(&graph.Node{
				ID:       implTypeID,
				Kind:     graph.KindType,
				Name:     fmt.Sprintf("ImplType%d", i),
				FilePath: fmt.Sprintf("pkg/impl%d.go", i),
				Language: "go",
			})
			g.AddEdge(&graph.Edge{
				From: implTypeID,
				To:   interfaceID,
				Kind: graph.EdgeImplements,
			})

			// Method on this implementor with the OLD signature
			implMethodID := fmt.Sprintf("pkg/impl%d.go::ImplType%d.DoWork", i, i)
			implMethodIDs[i] = implMethodID
			implSig := fmt.Sprintf("func (t *ImplType%d) DoWork%s", i, strings.TrimPrefix(oldSig, "func"))
			g.AddNode(&graph.Node{
				ID:        implMethodID,
				Kind:      graph.KindMethod,
				Name:      "DoWork",
				FilePath:  fmt.Sprintf("pkg/impl%d.go", i),
				StartLine: 5,
				EndLine:   15,
				Language:  "go",
				Meta:      map[string]any{"signature": implSig},
			})
			g.AddEdge(&graph.Edge{
				From: implMethodID,
				To:   implTypeID,
				Kind: graph.EdgeMemberOf,
			})
		}

		engine := query.NewEngine(g)
		return interfaceGraphResult{
			Graph:         g,
			Engine:        engine,
			MethodID:      methodID,
			InterfaceID:   interfaceID,
			ParentTypeID:  parentTypeID,
			OldSig:        oldSig,
			OldParams:     oldParams,
			ImplTypeIDs:   implTypeIDs,
			ImplMethodIDs: implMethodIDs,
		}
	})
}

// --- Property Tests ---

// TestPropertyContractViolation_CallerParamCountChange verifies that when the
// parameter count changes, every caller is reported as a violation.
func TestPropertyContractViolation_CallerParamCountChange(t *testing.T) {
	rapid.Check(t, func(rt *rapid.T) {
		cg := genCallerGraph().Draw(rt, "callerGraph")

		// Generate a new signature with a DIFFERENT param count
		newParamCount := rapid.IntRange(0, 6).Draw(rt, "newParamCount")
		// Ensure it's different from old count
		for newParamCount == len(cg.OldParams) {
			newParamCount = rapid.IntRange(0, 6).Draw(rt, "newParamCountRetry")
		}
		newParams := make([]string, newParamCount)
		for i := range newParamCount {
			newParams[i] = genParamType().Draw(rt, fmt.Sprintf("newParam%d", i))
		}
		newSig := buildSignature(newParams)

		changes := []SignatureChange{{
			SymbolID:     cg.TargetID,
			NewSignature: newSig,
		}}

		result := VerifyChanges(cg.Graph, cg.Engine, changes)

		// Every caller should be reported as a violation
		violatedCallerIDs := make(map[string]bool)
		for _, v := range result.Violations {
			violatedCallerIDs[v.SymbolID] = true
		}

		for _, callerID := range cg.CallerIDs {
			if !violatedCallerIDs[callerID] {
				rt.Errorf("caller %s was not reported as a violation when param count changed from %d to %d",
					callerID, len(cg.OldParams), newParamCount)
			}
		}

		// Should not be clean
		if result.Clean {
			rt.Errorf("result should not be clean when param count changed")
		}

		// CheckedCallers should match actual caller count
		if result.CheckedCallers != len(cg.CallerIDs) {
			rt.Errorf("CheckedCallers = %d, want %d", result.CheckedCallers, len(cg.CallerIDs))
		}
	})
}

// TestPropertyContractViolation_CallerTypeChange verifies that when a parameter
// type changes (but count stays the same), every caller is reported as a violation.
func TestPropertyContractViolation_CallerTypeChange(t *testing.T) {
	rapid.Check(t, func(rt *rapid.T) {
		cg := genCallerGraph().Draw(rt, "callerGraph")

		// Build new params with same count but at least one different type
		newParams := make([]string, len(cg.OldParams))
		copy(newParams, cg.OldParams)

		// Pick a random index to change
		changeIdx := rapid.IntRange(0, len(cg.OldParams)-1).Draw(rt, "changeIdx")
		newType := genParamType().Draw(rt, "newType")
		// Ensure it's actually different
		for newType == cg.OldParams[changeIdx] {
			newType = genParamType().Draw(rt, "newTypeRetry")
		}
		newParams[changeIdx] = newType
		newSig := buildSignature(newParams)

		changes := []SignatureChange{{
			SymbolID:     cg.TargetID,
			NewSignature: newSig,
		}}

		result := VerifyChanges(cg.Graph, cg.Engine, changes)

		// Every caller should be reported as a violation
		violatedCallerIDs := make(map[string]bool)
		for _, v := range result.Violations {
			violatedCallerIDs[v.SymbolID] = true
		}

		for _, callerID := range cg.CallerIDs {
			if !violatedCallerIDs[callerID] {
				rt.Errorf("caller %s was not reported as a violation when param type changed at index %d",
					callerID, changeIdx)
			}
		}

		if result.Clean {
			rt.Errorf("result should not be clean when param type changed")
		}
	})
}

// TestPropertyContractViolation_NoChange verifies that when the signature
// doesn't change, Clean is true and CheckedCallers matches actual count.
func TestPropertyContractViolation_NoChange(t *testing.T) {
	rapid.Check(t, func(rt *rapid.T) {
		cg := genCallerGraph().Draw(rt, "callerGraph")

		// Use the same signature — no change
		changes := []SignatureChange{{
			SymbolID:     cg.TargetID,
			NewSignature: cg.OldSig,
		}}

		result := VerifyChanges(cg.Graph, cg.Engine, changes)

		if !result.Clean {
			rt.Errorf("result should be clean when signature is unchanged, got %d violations", len(result.Violations))
			for _, v := range result.Violations {
				rt.Logf("  violation: %s %s: %s", v.SymbolID, v.Kind, v.Description)
			}
		}

		if result.CheckedCallers != len(cg.CallerIDs) {
			rt.Errorf("CheckedCallers = %d, want %d", result.CheckedCallers, len(cg.CallerIDs))
		}
	})
}

// TestPropertyContractViolation_InterfaceParamCountChange verifies that when
// a method's param count changes, all other implementors are flagged.
func TestPropertyContractViolation_InterfaceParamCountChange(t *testing.T) {
	rapid.Check(t, func(rt *rapid.T) {
		ig := genInterfaceGraph().Draw(rt, "interfaceGraph")

		// Generate a new signature with a DIFFERENT param count
		newParamCount := rapid.IntRange(0, 5).Draw(rt, "newParamCount")
		for newParamCount == len(ig.OldParams) {
			newParamCount = rapid.IntRange(0, 5).Draw(rt, "newParamCountRetry")
		}
		newParams := make([]string, newParamCount)
		for i := range newParamCount {
			newParams[i] = genParamType().Draw(rt, fmt.Sprintf("newParam%d", i))
		}
		newSig := buildSignature(newParams)

		changes := []SignatureChange{{
			SymbolID:     ig.MethodID,
			NewSignature: newSig,
		}}

		result := VerifyChanges(ig.Graph, ig.Engine, changes)

		// Every implementor's method should be reported as an interface_violation
		violatedMethodIDs := make(map[string]bool)
		for _, v := range result.Violations {
			if v.Kind == "interface_violation" {
				violatedMethodIDs[v.SymbolID] = true
			}
		}

		for _, implMethodID := range ig.ImplMethodIDs {
			if !violatedMethodIDs[implMethodID] {
				rt.Errorf("implementor method %s was not reported as interface_violation when param count changed from %d to %d",
					implMethodID, len(ig.OldParams), newParamCount)
			}
		}

		// CheckedImpls should match the number of other implementors
		if result.CheckedImpls != len(ig.ImplTypeIDs) {
			rt.Errorf("CheckedImpls = %d, want %d", result.CheckedImpls, len(ig.ImplTypeIDs))
		}

		if result.Clean {
			rt.Errorf("result should not be clean when interface method param count changed")
		}
	})
}

// TestPropertyContractViolation_InterfaceNoChange verifies that when a method's
// signature doesn't change, no interface violations are reported and CheckedImpls
// matches the actual implementor count.
func TestPropertyContractViolation_InterfaceNoChange(t *testing.T) {
	rapid.Check(t, func(rt *rapid.T) {
		ig := genInterfaceGraph().Draw(rt, "interfaceGraph")

		// Use the same signature — no change
		changes := []SignatureChange{{
			SymbolID:     ig.MethodID,
			NewSignature: ig.OldSig,
		}}

		result := VerifyChanges(ig.Graph, ig.Engine, changes)

		// No interface violations should be reported
		for _, v := range result.Violations {
			if v.Kind == "interface_violation" {
				rt.Errorf("unexpected interface_violation for %s when signature unchanged: %s",
					v.SymbolID, v.Description)
			}
		}

		if result.CheckedImpls != len(ig.ImplTypeIDs) {
			rt.Errorf("CheckedImpls = %d, want %d", result.CheckedImpls, len(ig.ImplTypeIDs))
		}

		if !result.Clean {
			rt.Errorf("result should be clean when signature is unchanged, got %d violations", len(result.Violations))
		}
	})
}

func TestVerifyChanges_GoMethod(t *testing.T) {
	const (
		id       = "graph.go::Graph.Select"
		direct   = "plan.go::Planner.Plan"
		indirect = "run.go::RunSelect"
		current  = "func (g Graph) Select(root string, changes []Change) ([]string, error)"
		legacy   = "func ((g Graph)) Select(root string, changes []Change) ([]string, error)"
	)
	indexed, err := languages.NewGoExtractor().Extract("graph.go", []byte("package plan\n"+current+" { return nil, nil }"))
	require.NoError(t, err)
	g := graph.New()
	for _, n := range indexed.Nodes {
		g.AddNode(n)
	}
	method := g.GetNode(id)
	require.NotNil(t, method)
	require.Equal(t, current, method.Meta["signature"])
	g.AddNode(&graph.Node{ID: direct, Kind: graph.KindMethod, Name: "Plan", Language: "go"})
	g.AddNode(&graph.Node{ID: indirect, Kind: graph.KindFunction, Name: "RunSelect", Language: "go"})
	g.AddEdge(&graph.Edge{From: direct, To: id, Kind: graph.EdgeCalls, Meta: map[string]any{graph.MetaReturnUsage: graph.ReturnUsageAssigned}})
	g.AddEdge(&graph.Edge{From: indirect, To: direct, Kind: graph.EdgeCalls})
	engine := query.NewEngine(g)
	verify := func(t *testing.T, proposal string) *VerifyResult {
		t.Helper()
		r := VerifyChanges(g, engine, []SignatureChange{{SymbolID: id, NewSignature: proposal}})
		require.Empty(t, r.Errors)
		require.Equal(t, 1, r.CheckedCallers)
		for _, v := range r.Violations {
			require.Equal(t, direct, v.SymbolID)
		}
		return r
	}

	for _, stored := range []string{current, legacy} {
		t.Run(stored, func(t *testing.T) {
			method.Meta["signature"] = stored
			r := verify(t, "func (g Graph) Select(root string, changes []Change) (map[string][]string, error)")
			require.Empty(t, r.Violations)
			require.Len(t, r.ReturnUsage, 1)
			require.Equal(t, 1, r.ReturnUsage[0].Counts[graph.ReturnUsageAssigned])

			r = verify(t, "func (g Graph) Select(root string, changes []Patch) ([]string, error)")
			require.Len(t, r.Violations, 1)
			require.Equal(t, "caller_mismatch", r.Violations[0].Kind)
			require.Contains(t, r.Violations[0].Description, "parameter 2 type changed from []Change to []Patch")

			r = verify(t, "func(root string) ([]string, error)")
			require.Len(t, r.Violations, 2)
			require.Contains(t, r.Violations[0].Description, "parameter count changed from 2 to 1")
			require.Equal(t, "removed_param", r.Violations[1].Kind)
			require.Contains(t, r.Violations[1].Description, "parameter 2 ([]Change) removed")
		})
	}
}

func TestVerifyChanges_GoReceiver(t *testing.T) {
	for _, tc := range []struct {
		name, indexed, proposal, change string
	}{
		{"value to pointer", "func (s Server) M(x int)", "func (s *Server) M(x int)", "value to pointer"},
		{"legacy generic pointer", "func ((s *(Server[K, V]))) M(int)", "func (v (Server[A, B])) M(x int)", "pointer to value"},
		{"unnamed parenthesized", "func ((Server[T])) M(int)", "func ((*Server[T])) M(int)", "value to pointer"},
		{"renamed receiver", "func (s (*Server)) M(int)", "func ((other *Server)) M(int)", ""},
		{"different base", "func (s Server) M(int)", "func (s *Other) M(int)", ""},
		{"omitted in proposal", "func (s *Server) M(int)", "func(int)", ""},
		{"omitted in index", "M(int)", "func (s *Server) M(int)", ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			const id = "server.go::Server.M"
			g := graph.New()
			g.AddNode(&graph.Node{
				ID: id, Name: "M", Kind: graph.KindMethod, Language: "go", FilePath: "server.go", StartLine: 10,
				Meta: map[string]any{"signature": tc.indexed},
			})
			for _, caller := range []string{"first", "second"} {
				g.AddNode(&graph.Node{ID: caller, Kind: graph.KindFunction})
				g.AddEdge(&graph.Edge{From: caller, To: id, Kind: graph.EdgeCalls})
			}
			r := VerifyChanges(g, query.NewEngine(g), []SignatureChange{{SymbolID: id, NewSignature: tc.proposal}})
			require.Empty(t, r.Errors)
			require.Equal(t, 2, r.CheckedCallers)
			if tc.change == "" {
				require.True(t, r.Clean, "%+v", r.Violations)
				return
			}
			require.False(t, r.Clean)
			require.Len(t, r.Violations, 1)
			v := r.Violations[0]
			require.Equal(t, "receiver_change", v.Kind)
			require.Equal(t, id, v.SymbolID)
			require.Equal(t, "server.go", v.FilePath)
			require.Equal(t, 10, v.Line)
			require.Contains(t, v.Description, tc.change)
		})
	}
}

func TestVerifyChanges_GoParameterLists(t *testing.T) {
	for _, tc := range []struct {
		kind                              graph.NodeKind
		name, indexed, proposal, mismatch string
	}{
		{
			graph.KindMethod, "pointer receiver and grouped names",
			"func ((p *Planner)) documentationInputs(root, file string, check func(Change, error) bool) []string",
			"func (p *Planner) documentationInputs(root string, path string, check func(Change,error) bool) map[string][]string",
			"",
		},
		{
			graph.KindMethod, "nested type change with legacy proposal",
			"func (p *Planner) documentationInputs(root, file string, check func(Change, error) bool) []string",
			"func ((p *Planner)) documentationInputs(root, file string, check func(Patch, error) bool) []string",
			"parameter 3 type changed from func(Change, error) bool to func(Patch, error) bool",
		},
		{
			graph.KindMethod, "parenthesized generic receiver and unnamed arguments",
			"func (b *(Box[K, V])) Put(K, Pair[K, V]) error",
			"func(key K, pair Pair[K,V]) error",
			"",
		},
		{
			graph.KindMethod, "unnamed parenthesized receiver",
			"func ((Graph)) Select() error",
			"func (Graph) Select(string) error",
			"parameter count changed from 0 to 1",
		},
		{
			graph.KindFunction, "function returning a function",
			"func Filter(int, string) func(string) bool",
			"func(int, []byte) func(string) bool",
			"parameter 2 type changed from string to []byte",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			g := graph.New()
			g.AddNode(&graph.Node{ID: "target", Kind: tc.kind, Language: "go", Meta: map[string]any{"signature": tc.indexed}})
			g.AddNode(&graph.Node{ID: "caller", Kind: graph.KindFunction})
			g.AddEdge(&graph.Edge{From: "caller", To: "target", Kind: graph.EdgeCalls})
			r := VerifyChanges(g, query.NewEngine(g), []SignatureChange{{SymbolID: "target", NewSignature: tc.proposal}})
			require.Empty(t, r.Errors)
			require.Equal(t, 1, r.CheckedCallers)
			if tc.mismatch == "" {
				require.Empty(t, r.Violations)
			} else {
				require.Len(t, r.Violations, 1)
				require.Contains(t, r.Violations[0].Description, tc.mismatch)
			}
		})
	}
}

// The indexed declaration is Nushell 35d699790; the proposal is the exact
// change.verify input. Supply the two known call edges, not a resolver mock.
func TestVerifyChanges_RustUniq(t *testing.T) {
	const dir = "nushell/crates/nu-command/src/filters/"
	const file = dir + "uniq.rs"
	const id = file + "::uniq"
	const original = `pub fn uniq(
    engine_state: &EngineState,
    stack: &mut Stack,
    call: &Call,
    input: Vec<Value>,
    item_mapper: Box<dyn Fn(ItemMapperState) -> Result<ValueCounter, ShellError>>,
    metadata: Option<PipelineMetadata>,
) -> Result<PipelineData, ShellError> {}`
	const proposal = "pub(super) fn uniq(engine_state: &EngineState, stack: &mut Stack, call: &Call, input: PipelineData, columns: Vec<PathMember>) -> Result<PipelineData, ShellError>"
	indexed, err := languages.NewRustExtractor().Extract(file, []byte(original))
	require.NoError(t, err)
	g := graph.New()
	for _, n := range indexed.Nodes {
		g.AddNode(n)
	}
	callers := []string{file + "::Uniq.run", dir + "uniq_by.rs::UniqBy.run"}
	for _, caller := range callers {
		g.AddNode(&graph.Node{ID: caller, Name: "run", Kind: graph.KindMethod, Language: "rust"})
		g.AddEdge(&graph.Edge{From: caller, To: id, Kind: graph.EdgeCalls})
	}
	r := VerifyChanges(g, query.NewEngine(g), []SignatureChange{{SymbolID: id, NewSignature: proposal}})
	require.Empty(t, r.Errors)
	require.False(t, r.Clean)
	require.Equal(t, 2, r.CheckedCallers)
	var flagged []string
	for _, v := range r.Violations {
		require.Equal(t, "caller_mismatch", v.Kind)
		require.Equal(t, "parameter count changed from 6 to 5 in "+id, v.Description)
		flagged = append(flagged, v.SymbolID)
	}
	require.ElementsMatch(t, callers, flagged)
}

// Use extracted metadata on the stored side, including the signature echo
// that pr_review_context verifies without a user-supplied proposal.
func TestVerifyChanges_RustIndexedSignatureComments(t *testing.T) {
	const source = `fn f<T: // generic bound
    Clone>(a: u8, // first argument
    b: (T, [u8; r#"//  /*literal*/"#.len()])) -> Result< // return type
    T, ()> where T: Send // where bound
    + Sync { todo!() }`
	g, id := indexedRustCallee(t, source, "f")
	stored := g.GetNode(id).Meta["signature"].(string)
	require.Contains(t, stored, "T: Send + Sync")
	engine := query.NewEngine(g)
	for _, sig := range []string{stored, source} {
		r := VerifyChanges(g, engine, []SignatureChange{{SymbolID: id, NewSignature: sig}})
		require.Empty(t, r.Errors)
		require.True(t, r.Clean, "%+v", r.Violations)
		require.Equal(t, 1, r.CheckedCallers)
	}
	r := VerifyChanges(g, engine, []SignatureChange{{SymbolID: id, NewSignature: "fn f(a: u8)"}})
	require.Len(t, r.Violations, 1)
	require.Contains(t, r.Violations[0].Description, "parameter count changed from 2 to 1")
}

func indexedRustCallee(t *testing.T, src, name string) (*graph.Graph, string) {
	t.Helper()
	const file = "lib.rs"
	extracted, err := languages.NewRustExtractor().Extract(file, []byte(src))
	require.NoError(t, err)
	g := graph.New()
	g.AddBatch(extracted.Nodes, extracted.Edges)
	id := file + "::" + name
	require.NotNil(t, g.GetNode(id))
	g.AddNode(&graph.Node{ID: "caller", Kind: graph.KindFunction})
	g.AddEdge(&graph.Edge{From: "caller", To: id, Kind: graph.EdgeCalls})
	return g, id
}

func TestVerifyChanges_RustMultilineMacroType(t *testing.T) {
	for _, arg := range []string{"b", `"b"`} {
		t.Run(arg, func(t *testing.T) {
			sig := "fn f(x: m!(a,\n    " + arg + "))"
			g, id := indexedRustCallee(t, sig+" {}", "f")
			r := VerifyChanges(g, query.NewEngine(g), []SignatureChange{{SymbolID: id, NewSignature: sig}})
			require.Empty(t, r.Errors)
			require.Equal(t, 1, r.CheckedCallers)
			require.True(t, r.Clean, "%+v", r.Violations)
		})
	}
}

func TestVerifyChanges_RustForeignVariadic(t *testing.T) {
	const foreign = `extern "C" { fn log(fmt: *const u8, ...); fn all(...); }`
	for _, tc := range []struct{ name, callee, proposal, mismatch string }{
		{"unchanged", "log", `extern "C" fn log(fmt: *const u8, ...)`, ""},
		{"zero fixed arguments", "all", `extern "C" fn all(...)`, ""},
		{"ellipsis removed", "log", "fn log(fmt: *const u8)", "parameter count changed from at least 1 to 1"},
		{"fixed prefix added", "log", "fn log(level: i32, fmt: *const u8, ...)", "parameter count changed from at least 1 to at least 2"},
		{"fixed type changed", "log", "fn log(fmt: *mut u8, ...)", "parameter 1 type changed from *const u8 to *mut u8"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			g, id := indexedRustCallee(t, foreign, tc.callee)
			r := VerifyChanges(g, query.NewEngine(g), []SignatureChange{{SymbolID: id, NewSignature: tc.proposal}})
			require.Empty(t, r.Errors)
			require.Equal(t, 1, r.CheckedCallers)
			require.Equal(t, tc.mismatch == "", r.Clean)
			if tc.mismatch != "" {
				require.Len(t, r.Violations, 1)
				require.Equal(t, "caller_mismatch", r.Violations[0].Kind)
				require.Contains(t, r.Violations[0].Description, tc.mismatch)
			}
		})
	}
}

func TestVerifyChanges_RustTraitIdentity(t *testing.T) {
	const source = `struct RouteQualification;
struct ApprovalRule;
struct Group;
impl RouteQualification { fn calculate(&self, x: u8) {} }
impl ApprovalRule { fn calculate(&self, x: u8, y: u8) {} }
impl Group { fn calculate(&self) {} }
trait Compute { fn calculate(&self, x: u8); }
struct First;
struct Second;
impl Compute for First { fn calculate(&self, x: u8) {} }
impl Compute for Second { fn calculate(&self, x: u8) {} }`
	g, id := indexedRustCallee(t, source, "RouteQualification.calculate")
	resolver.ResolveRustScopeCalls(g)
	// Simulate structural inference: neither a shared type-level link nor
	// a name-based override proves that an inherent method belongs to Compute.
	const declaration = "lib.rs::Compute.calculate"
	for _, owner := range []string{"RouteQualification", "ApprovalRule", "Group"} {
		typ := "lib.rs::" + owner
		g.AddEdge(&graph.Edge{From: typ, To: "lib.rs::Compute", Kind: graph.EdgeImplements})
		g.AddEdge(&graph.Edge{From: typ + ".calculate", To: declaration, Kind: graph.EdgeOverrides, Origin: graph.OriginASTInferred})
	}
	verify := func(target string) *VerifyResult {
		return VerifyChanges(g, query.NewEngine(g), []SignatureChange{{
			SymbolID: target, NewSignature: "fn calculate(&self, a: u8, b: u8, c: u8, d: u8, e: u8, f: u8)",
		}})
	}
	r := verify(id)
	require.Empty(t, r.Errors)
	require.Zero(t, r.CheckedImpls)
	require.Len(t, r.Violations, 1)
	require.Equal(t, "caller_mismatch", r.Violations[0].Kind)
	require.Equal(t, "caller", r.Violations[0].SymbolID)

	const first, second = "lib.rs::First.calculate", "lib.rs::Second.calculate"
	for target, want := range map[string][]string{declaration: {first, second}, first: {declaration, second}} {
		r := verify(target)
		require.Empty(t, r.Errors)
		var flagged []string
		var methods int
		for _, v := range r.Violations {
			require.Equal(t, "interface_violation", v.Kind)
			if v.SymbolID == declaration {
				require.Contains(t, v.Description, "requires 1 params but proposed implementation "+first+" has 6")
			} else {
				methods++
				require.Contains(t, v.Description, "has 1 params but interface method now requires 6")
			}
			flagged = append(flagged, v.SymbolID)
		}
		require.ElementsMatch(t, want, flagged)
		require.Equal(t, methods, r.CheckedImpls)
	}
}

func rustTraitGraph(t *testing.T, files map[string]string) *graph.Graph {
	t.Helper()
	g := graph.New()
	for file, source := range files {
		extracted, err := languages.NewRustExtractor().Extract(file, []byte(source))
		require.NoError(t, err)
		g.AddBatch(extracted.Nodes, extracted.Edges)
	}
	resolver.ResolveRustScopeCalls(g)
	return g
}

func TestVerifyChanges_RustTraitImportEvidence(t *testing.T) {
	for _, tc := range []struct {
		name, traitUse, implUse, traitType, implType string
		match                                        bool
	}{
		{"glob", "use crate::model::*;", "use crate::model::CaseRef;", "CaseRef", "CaseRef", true},
		{"comment", "use crate::model::{/* user */ CaseRef};", "use crate::model::CaseRef;", "CaseRef", "CaseRef", true},
		{"inline module", "", "use crate::model::CaseRef;", "CaseRef", "CaseRef", true},
		{"partial generic", "use a::Error;", "use a::Error; use model::CaseRef;", "Result<CaseRef, Error>", "Result<CaseRef,Error>", true},
		{"relative generic", "use a::Error;", "use b::Error; use model::CaseRef;", "Result<CaseRef, Error>", "Result<CaseRef,Error>", true},
		{"parent module", "use crate::model::CaseRef;", "use super::model::CaseRef;", "CaseRef", "CaseRef", true},
		{"re-export", "use crate::model::CaseRef;", "use crate::prelude::CaseRef;", "CaseRef", "CaseRef", true},
		{"mixed roots", "use ::policy::CaseRef;", "use crate::prelude::CaseRef;", "CaseRef", "CaseRef", true},
		{"absolute conflict", "use ::a::CaseRef;", "use ::b::CaseRef;", "CaseRef", "CaseRef", false},
		{"borrowed alias", "use ::a::Files as View;", "", "&'_ View", "&::a::Files", true},
		{"borrowed conflict", "use ::a::Files;", "use ::b::Files;", "&'_ Files", "&Files", false},
		{"nested absolute conflict", "use a::CaseRef; use ::a::Error;", "use b::CaseRef; use ::b::Error;", "Result<CaseRef, Error>", "Result<CaseRef,Error>", false},
		{"absolute alias", "use ::policy::CaseRef as Case;", "", "Case", "::policy::CaseRef", true},
		{"self", "use self::types::Id;", "", "Id", "self::types::Id", false},
		{"super", "use super::Id;", "", "Id", "super::Id", false},
		{"crate", "use crate::Id;", "", "Id", "crate::Id", false},
		{"local module", "use types::Id;", "", "Id", "types::Id", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			signature := "fn handle(&self, c: " + tc.traitType + ")"
			trait := tc.traitUse + " trait Handler { " + signature + "; }"
			if tc.name == "inline module" {
				trait = "mod inner { use crate::model::CaseRef; " + trait + " }"
			}
			g := rustTraitGraph(t, map[string]string{
				"traits.rs": trait,
				"impls.rs":  tc.implUse + " struct X; impl Handler for X { fn handle(&self, c: " + tc.implType + ") {} }",
			})
			decl := g.GetNode("traits.rs::Handler.handle")
			impl := g.GetNode("impls.rs::X.handle")
			require.NotNil(t, decl)
			require.NotNil(t, impl)
			require.Equal(t, tc.match, SameParameters(g, decl, impl))
			require.Equal(t, tc.match, SameParameters(g, impl, decl))
			r := VerifyChanges(g, query.NewEngine(g), []SignatureChange{{SymbolID: decl.ID, NewSignature: signature + " -> bool"}})
			require.Empty(t, r.Errors)
			require.Equal(t, 1, r.CheckedImpls)
			require.Equal(t, tc.match, r.Clean, "%+v", r.Violations)
			if !tc.match {
				require.Len(t, r.Violations, 1)
				require.Equal(t, impl.ID, r.Violations[0].SymbolID)
			}
		})
	}
}

func TestVerifyChanges_RustUnresolvedOverride(t *testing.T) {
	const handler = "trait Handler { fn handle(&self); }"
	g := rustTraitGraph(t, map[string]string{
		"one.rs": handler, "two.rs": handler,
		"impls.rs": "struct X; impl Handler for X { fn handle(&self) {} }",
	})
	const id = "impls.rs::X.handle"
	r := VerifyChanges(g, query.NewEngine(g), []SignatureChange{{SymbolID: id, NewSignature: "fn handle(&self, n: u8)"}})
	require.False(t, r.Clean)
	require.Zero(t, r.CheckedImpls)
	require.Empty(t, r.Violations)
	require.Len(t, r.Errors, 1)
	require.Contains(t, r.Errors[0], id)
	require.Contains(t, r.Errors[0], "unresolved Rust trait override Handler.handle")
}

func TestVerifyChanges_RustFallbackOverride(t *testing.T) {
	const handler = "trait Handler { fn handle(&self); }"
	g := rustTraitGraph(t, map[string]string{
		"one.rs": handler, "two.rs": handler,
		"impls.rs": "struct X; impl Handler for X { fn handle(&self) {} }",
	})
	const id = "impls.rs::X.handle"
	for _, e := range g.GetOutEdges(id) {
		if e.Kind != graph.EdgeOverrides {
			continue
		}
		old := e.To
		e.To = "one.rs::Handler.handle"
		e.Origin = graph.OriginASTInferred
		e.Meta = map[string]any{"rust_override_fallback": old}
		g.ReindexEdges([]graph.EdgeReindex{{Edge: e, OldTo: old}})
	}
	r := VerifyChanges(g, query.NewEngine(g), []SignatureChange{{SymbolID: id, NewSignature: "fn handle(&self, n: u8)"}})
	require.False(t, r.Clean)
	require.Zero(t, r.CheckedImpls)
	require.Empty(t, r.Violations)
	require.Len(t, r.Errors, 1)
	require.Contains(t, r.Errors[0], id)
	require.Contains(t, r.Errors[0], "unresolved Rust trait override Handler.handle")
}

func TestVerifyChanges_RustInherentAndTraitSameOwner(t *testing.T) {
	g := rustTraitGraph(t, map[string]string{"lib.rs": `trait Handler { fn handle(&self, n: u8); }
struct X;
impl X { fn handle(&self) {} }
impl Handler for X { fn handle(&self, n: u8) {} }`})
	verify := func(id, proposal string) *VerifyResult {
		return VerifyChanges(g, query.NewEngine(g), []SignatureChange{{SymbolID: "lib.rs::" + id, NewSignature: proposal}})
	}
	r := verify("X.handle", "fn handle(&self, x: bool)")
	require.Empty(t, r.Violations, "the unrelated trait must not create a conflict")
	require.Zero(t, r.CheckedImpls)
	for _, proposal := range []string{"fn handle(&self)", "fn handle(&self, n: u16)"} {
		r = verify("X.handle_L4", proposal)
		require.Empty(t, r.Errors)
		require.Zero(t, r.CheckedImpls, "the declaration is not another implementor")
		require.Len(t, r.Violations, 1)
		require.Equal(t, "lib.rs::Handler.handle", r.Violations[0].SymbolID)
	}
	r = verify("Handler.handle", "fn handle(&self)")
	require.Equal(t, 1, r.CheckedImpls)
	require.Len(t, r.Violations, 1)
	require.Equal(t, "lib.rs::X.handle_L4", r.Violations[0].SymbolID)
}

func TestVerifyChanges_RustSpecializedTraitParameter(t *testing.T) {
	g := rustTraitGraph(t, map[string]string{"lib.rs": `trait Handler<T> { fn handle(&self, n: T); }
type Byte = u8;
struct X;
impl Handler<u8> for X { fn handle(&self, n: u8) {} }`})
	r := VerifyChanges(g, query.NewEngine(g), []SignatureChange{{SymbolID: "lib.rs::X.handle", NewSignature: "fn handle(&self, n: Byte)"}})
	require.True(t, r.Clean, "an unsubstituted T is not proof of a type mismatch: %+v", r)
}

type rustImportReads struct {
	graph.Reader
	edges, nodes int
}

func (r *rustImportReads) GetOutEdges(id string) []*graph.Edge {
	if id == "impls.rs" {
		r.edges++
	}
	return r.Reader.GetOutEdges(id)
}

func (r *rustImportReads) GetFileNodes(file string) []*graph.Node {
	if file == "impls.rs" {
		r.nodes++
	}
	return r.Reader.GetFileNodes(file)
}

func TestVerifyChanges_RustImportReadsPerFile(t *testing.T) {
	g := rustTraitGraph(t, map[string]string{
		"traits.rs": "trait Handler { fn handle(&self, c: CaseRef); }",
		"impls.rs": `use crate::model::CaseRef;
struct X;
struct Y;
impl Handler for X { fn handle(&self, c: CaseRef) {} }
impl Handler for Y { fn handle(&self, c: CaseRef) {} }`,
	})
	reads := &rustImportReads{Reader: g}
	r := VerifyChanges(reads, query.NewEngine(g), []SignatureChange{{SymbolID: "traits.rs::Handler.handle", NewSignature: "fn handle(&self, c: CaseRef)"}})
	require.True(t, r.Clean, "%+v", r)
	require.Equal(t, 2, r.CheckedImpls)
	require.Equal(t, 1, reads.edges)
	require.Equal(t, 1, reads.nodes)
}

func TestVerifyChanges_RustBorrowLifetimes(t *testing.T) {
	for _, tc := range []struct {
		name, stored, proposed string
		mismatch               string
	}{
		{"explicit", "fn f(x: &Files)", "fn f<'a>(x: &'a Files)", ""},
		{"elided", "fn f<'a>(x: &'a Files)", "fn f(x: &Files)", ""},
		{"placeholder", "fn f(x: &mut Files)", "fn f(x: &'_ mut Files)", ""},
		{"nested import", "fn f(x: Option<&mut Files>)", "fn f<'a>(x: Option<&'a /*borrow*/ mut model::Files>)", ""},
		{"renamed shared", "fn f<'a>(x: &'a Files, y: View<'a, u8>)", "fn f<'b>(x: &'b Files, y: View<'b, u8>)", ""},
		{"trait object bound", "fn f<'a>(x: Box<dyn Read + 'a>)", "fn f<'b>(x: Box<dyn Read + 'b>)", ""},
		{"impl trait bound", "fn f<'a>(x: &'a Files, y: impl Read + Send + 'a)", "fn f<'b>(x: &'b Files, y: impl Read + Send + 'b)", ""},
		{"associated type bound", "fn f<'a>(x: impl Iterator<Item: 'a>)", "fn f<'b>(x: impl Iterator<Item: 'b>)", ""},
		{"static object bound", "fn f<'a>(x: Box<dyn Read + 'a>)", "fn f(x: Box<dyn Read + 'static>)", "parameter 1 type changed"},
		{"static", "fn f(x: &Files)", "fn f(x: &'static Files)", "parameter 1 type changed from &Files to &'static Files"},
		{"mutable", "fn f(x: &Files)", "fn f<'a>(x: &'a mut Files)", "parameter 1 type changed from &Files to &'a mut Files"},
		{"type argument", "fn f(x: &Vec<u8>)", "fn f<'a>(x: &'a Vec<u16>)", "parameter 1 type changed"},
		{"import shadowed", "fn f(x: &Files)", "fn f<'a, Files>(x: &'a Files)", "parameter 1 type changed"},
		{"later mismatch", "fn f(x: &Files, y: &u8)", "fn f<'a>(x: &'a Files, y: &'a u16)", "parameter 2 type changed from &u8 to &'a u16"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			g, id := indexedRustCallee(t, "use model::Files;\n"+tc.stored+" {}", "f")
			r := VerifyChanges(g, query.NewEngine(g), []SignatureChange{{SymbolID: id, NewSignature: tc.proposed}})
			require.Equal(t, 1, r.CheckedCallers)
			require.Empty(t, r.Errors)
			if tc.mismatch == "" {
				require.True(t, r.Clean, "%+v", r.Violations)
				require.Equal(t, SignatureParameters, CompareSignature(g, g.GetNode(id), tc.proposed))
				return
			}
			require.Len(t, r.Violations, 1)
			require.Equal(t, "caller_mismatch", r.Violations[0].Kind)
			require.Contains(t, r.Violations[0].Description, tc.mismatch)
		})
	}
}

func TestVerifyChanges_RustBorrowConstraints(t *testing.T) {
	for _, tc := range []struct{ name, stored, proposed string }{
		{"shared", "fn f(x: &Files, y: &Files)", "fn f<'a>(x: &'a Files, y: &'a Files)"},
		{"object bound shifted", "fn f<'a, 'b>(x: &'a Files, y: &'b Files, z: Box<dyn Read + 'a>)", "fn f<'a, 'b>(x: &'a Files, y: &'b Files, z: Box<dyn Read + 'b>)"},
		{"receiver bound", "fn f<'a>(&'a self, x: impl Read + 'a)", "fn f<'a, 'b>(&'a self, x: impl Read + 'b)"},
		{"higher ranked bound", "fn f<'a>(x: &'a Files, y: impl for<'b> Fn(&'b Files, Box<dyn Read + 'b>))", "fn f<'a>(x: &'a Files, y: impl for<'b> Fn(&'b Files, Box<dyn Read + 'a>))"},
		{"receiver", "fn f(&self, x: &Files)", "fn f<'a>(&'a self, x: &'a Files)"},
		{"where bound", "fn f<T>(x: &T)", "fn f<'a, T>(x: &'a T) where T: 'a"},
		{"shifted", "fn f<'a>(x: &'a Files, y: &Files, z: &'a Files)", "fn f<'a>(x: &Files, y: &'a Files, z: &'a Files)"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			g, id := indexedRustCallee(t, "struct Index; impl Index { "+tc.stored+" {} }", "Index.f")
			g.AddNode(&graph.Node{ID: "second", Kind: graph.KindFunction})
			g.AddEdge(&graph.Edge{From: "second", To: id, Kind: graph.EdgeCalls})
			r := VerifyChanges(g, query.NewEngine(g), []SignatureChange{{SymbolID: id, NewSignature: tc.proposed}})
			require.Equal(t, 2, r.CheckedCallers)
			require.False(t, r.Clean)
			require.Empty(t, r.Violations)
			require.Len(t, r.Errors, 1)
			require.Contains(t, r.Errors[0], "lifetime constraints")
		})
	}
}

func TestVerifyChanges_RustImportedParameter(t *testing.T) {
	const source = `struct BookLimit;
impl BookLimit { pub fn qualifications(&self, case: aitash_policy::CaseRef) {} }`
	const proposal = "pub fn qualifications(&self, case: CaseRef)"
	for _, tc := range []struct {
		name, imports string
		match         bool
	}{
		{"matching import", "use aitash_policy::CaseRef;", true},
		{"different crate", "use other::CaseRef;", false},
		{"missing import", "", false},
		{"not in scope", "mod inner { use aitash_policy::CaseRef; }", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			g, id := indexedRustCallee(t, tc.imports+"\n"+source, "BookLimit.qualifications")
			for _, caller := range []string{"second", "third"} {
				g.AddNode(&graph.Node{ID: caller, Kind: graph.KindFunction})
				g.AddEdge(&graph.Edge{From: caller, To: id, Kind: graph.EdgeCalls})
			}
			r := VerifyChanges(g, query.NewEngine(g), []SignatureChange{{SymbolID: id, NewSignature: proposal}})
			require.Empty(t, r.Errors)
			require.Equal(t, 3, r.CheckedCallers)
			require.Equal(t, tc.match, r.Clean, "%+v", r.Violations)
			if tc.match {
				require.Equal(t, SignatureParameters, CompareSignature(g, g.GetNode(id), proposal))
				return
			}
			require.Equal(t, SignatureDifferent, CompareSignature(g, g.GetNode(id), proposal))
			require.Len(t, r.Violations, 3)
			for _, v := range r.Violations {
				require.Equal(t, "caller_mismatch", v.Kind)
				require.Contains(t, v.Description, "parameter 1 type changed from aitash_policy::CaseRef to CaseRef")
			}
		})
	}
}

func TestVerifyChanges_RustMethod(t *testing.T) {
	const method = "lib.rs::A.run"
	const impl = "lib.rs::B.run"
	const stored = "fn run(&self, _: usize, (x, y): (T, U), f: Box<dyn Fn(T) -> Result<V, E>>)"
	const proposed = "pub(super) fn run(self: &Self, _: usize, (x, y): (T,U), mut f: Box<dyn Fn(T)->Result<V, /* error */ E>>)"
	for _, tc := range []struct {
		name, old, new, other string
		unknown               string
	}{
		{"patterns", stored, proposed, stored, ""},
		{"zero", "fn run()", "pub(crate) fn run()", "fn run()", ""},
		{"missing metadata", "", "fn run()", stored, method + ": indexed"},
		{"truncated proposal", stored, "pub(super) fn run(&self, x: Result<T,", "fn run()", method + ": proposed"},
		{"unparseable implementor", stored, proposed, "fn run(", impl + ": implementor"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			g := siblingMethodGraph("rust", method, tc.old, impl, tc.other)
			g.AddNode(&graph.Node{ID: "Trait.run", Kind: graph.KindMethod, Name: "run", Language: "rust", Meta: map[string]any{"trait_decl": "true"}})
			for _, id := range []string{method, impl} {
				g.AddEdge(&graph.Edge{From: id, To: "Trait.run", Kind: graph.EdgeOverrides, Meta: map[string]any{"rust_resolution": "trait_override"}})
			}

			r := VerifyChanges(g, query.NewEngine(g), []SignatureChange{{SymbolID: method, NewSignature: tc.new}})
			require.Empty(t, r.Violations)
			require.Equal(t, 1, r.CheckedCallers)
			require.Len(t, r.ReturnUsage, 1)
			require.Equal(t, 1, r.ReturnUsage[0].Counts[graph.ReturnUsageReturned])
			if tc.unknown == "" {
				require.True(t, r.Clean)
				require.Empty(t, r.Errors)
				require.Equal(t, 1, r.CheckedImpls)
			} else {
				require.False(t, r.Clean)
				require.Len(t, r.Errors, 1)
				require.Contains(t, r.Errors[0], tc.unknown)
				require.Contains(t, r.Errors[0], "arity unknown")
			}
		})
	}
}

// siblingMethodGraph has two implementors of Trait and one caller of method.
// An empty signature is left out of the node's metadata.
func siblingMethodGraph(language, method, methodSig, impl, implSig string) *graph.Graph {
	g := graph.New()
	for _, id := range []string{"A", "B"} {
		g.AddNode(&graph.Node{ID: id, Name: id, Kind: graph.KindType})
	}
	g.AddNode(&graph.Node{ID: "Trait", Kind: graph.KindInterface})
	g.AddNode(&graph.Node{ID: "caller", Kind: graph.KindFunction})
	for _, m := range []struct{ id, sig, owner string }{{method, methodSig, "A"}, {impl, implSig, "B"}} {
		n := &graph.Node{ID: m.id, Name: "run", Kind: graph.KindMethod, Language: language}
		if m.sig != "" {
			n.Meta = map[string]any{"signature": m.sig}
		}
		g.AddNode(n)
		g.AddEdge(&graph.Edge{From: m.id, To: m.owner, Kind: graph.EdgeMemberOf})
		g.AddEdge(&graph.Edge{From: m.owner, To: "Trait", Kind: graph.EdgeImplements})
	}
	g.AddEdge(&graph.Edge{From: "caller", To: method, Kind: graph.EdgeCalls, Meta: map[string]any{graph.MetaReturnUsage: graph.ReturnUsageReturned}})
	return g
}

func TestVerifyChanges_MissingSignature(t *testing.T) {
	const method, impl = "a::A.run", "b::B.run"
	const none, one = "run()", "run(int)"
	for _, tc := range []struct {
		name, indexed, proposed, implementor string
		unknown                              []string
	}{
		{"indexed, proposal with a parameter", "", one, one, []string{method + ": indexed"}},
		{"indexed, proposal without parameters", "", none, none, []string{method + ": indexed"}},
		{"implementor, proposal with a parameter", one, one, "", []string{impl + ": implementor"}},
		{"implementor, proposal without parameters", none, none, "", []string{impl + ": implementor"}},
		{"proposal, indexed with a parameter", one, "", one, []string{method + ": proposed"}},
		{"blank proposal, indexed without parameters", none, " \n", none, []string{method + ": proposed"}},
		{"indexed and proposal", "", "", none, []string{method + ": indexed", method + ": proposed"}},
	} {
		for _, language := range []string{"go", "java", ""} {
			t.Run(tc.name+"/"+language, func(t *testing.T) {
				g := siblingMethodGraph(language, method, tc.indexed, impl, tc.implementor)
				// A second shared interface must not repeat the report.
				g.AddNode(&graph.Node{ID: "Other", Kind: graph.KindInterface})
				g.AddEdge(&graph.Edge{From: "A", To: "Other", Kind: graph.EdgeImplements})
				g.AddEdge(&graph.Edge{From: "B", To: "Other", Kind: graph.EdgeImplements})

				r := VerifyChanges(g, query.NewEngine(g), []SignatureChange{{SymbolID: method, NewSignature: tc.proposed}})
				require.Empty(t, r.Violations)
				require.False(t, r.Clean)
				require.Len(t, r.Errors, len(tc.unknown), "%v", r.Errors)
				for i, want := range tc.unknown {
					require.Equal(t, want+" signature arity unknown", r.Errors[i])
				}
				require.Equal(t, 1, r.CheckedCallers)
				require.Len(t, r.ReturnUsage, 1)
			})
		}
	}
}

// A signature that is present and lists no parameters is known.
func TestVerifyChanges_NoParameters(t *testing.T) {
	const method, impl = "a::A.run", "b::B.run"
	for _, tc := range []struct{ language, none, one string }{
		{"go", "func (a A) run()", "func (a A) run(n int)"},
		{"go", "func()", "func(int)"},
		{"", "func()", "func(int)"},
		{"java", "void run()", "void run(int n)"},
		{"typescript", "run()", "run(n)"},
		{"python", "def run()", "def run(n)"},
		{"ruby", "def run", "def run(n)"},
	} {
		t.Run(tc.language+"/"+tc.none, func(t *testing.T) {
			g := siblingMethodGraph(tc.language, method, tc.none, impl, tc.none)
			r := VerifyChanges(g, query.NewEngine(g), []SignatureChange{{SymbolID: method, NewSignature: tc.none}})
			require.True(t, r.Clean, "%+v", r)

			r = VerifyChanges(g, query.NewEngine(g), []SignatureChange{{SymbolID: method, NewSignature: tc.one}})
			require.Empty(t, r.Errors)
			require.Len(t, r.Violations, 2)
			require.Contains(t, r.Violations[0].Description, "parameter count changed from 0 to 1")
			require.Equal(t, "interface_violation", r.Violations[1].Kind)
		})
	}
}

// A mixed batch distinguishes individual members from complete Rust type
// proposals and keeps checking the supported function changes.
func TestVerifyChanges_UnsupportedSymbols(t *testing.T) {
	const caseField, bookField, fn = "lib.rs::Case.commercial_revision", "lib.rs::Origin.Book.revision", "lib.rs::load"
	g, _ := indexedRustCallee(t, `struct Case { commercial_revision: i64 }
enum Origin { Book { revision: Revision }, Stored(u8) }
fn load(a: u8) {}`, "load")
	g.AddNode(&graph.Node{ID: "A.java::A.size", Kind: graph.KindField, Name: "size", Language: "java", Meta: map[string]any{"signature": "int size"}})
	for _, id := range []string{caseField, "A.java::A.size"} {
		g.AddEdge(&graph.Edge{From: "caller", To: id, Kind: graph.EdgeReferences})
	}

	r := VerifyChanges(g, query.NewEngine(g), []SignatureChange{
		{SymbolID: caseField, NewSignature: "commercial_revision: Revision"},
		{SymbolID: bookField, NewSignature: "revision: i64"},
		{SymbolID: "A.java::A.size", NewSignature: "long size"},
		{SymbolID: "lib.rs::Case", NewSignature: "struct Case { commercial_revision: Revision }"},
		{SymbolID: fn, NewSignature: "fn load(a: u8, b: u8)"},
	})
	require.Len(t, r.Errors, 4)
	for i, id := range []string{caseField, bookField} {
		require.Contains(t, r.Errors[i], id)
		require.Contains(t, r.Errors[i], "owning struct or enum")
		require.Contains(t, r.Errors[i], "relations.references")
	}
	require.Contains(t, r.Errors[2], "A.java::A.size: signature verification does not support field symbols")
	require.Contains(t, r.Errors[3], "lib.rs::Case field commercial_revision type needs review")
	require.False(t, r.Clean)
	require.Equal(t, 1, r.CheckedCallers, "only the function's caller is checked")
	require.Len(t, r.Violations, 1)
	require.Contains(t, r.Violations[0].Description, "parameter count changed from 1 to 2")
}

// --- Unit Test for missing symbol ID ---

func TestVerifyChanges_MissingSymbolContinues(t *testing.T) {
	g := graph.New()

	// Add a real function with a caller
	g.AddNode(&graph.Node{
		ID:        "pkg/real.go::RealFunc",
		Kind:      graph.KindFunction,
		Name:      "RealFunc",
		FilePath:  "pkg/real.go",
		StartLine: 1,
		EndLine:   10,
		Language:  "go",
		Meta:      map[string]any{"signature": "func(x int)"},
	})
	g.AddNode(&graph.Node{
		ID:        "pkg/caller.go::Caller",
		Kind:      graph.KindFunction,
		Name:      "Caller",
		FilePath:  "pkg/caller.go",
		StartLine: 1,
		EndLine:   10,
		Language:  "go",
	})
	g.AddEdge(&graph.Edge{
		From: "pkg/caller.go::Caller",
		To:   "pkg/real.go::RealFunc",
		Kind: graph.EdgeCalls,
	})

	engine := query.NewEngine(g)

	changes := []SignatureChange{
		{SymbolID: "nonexistent::Missing", NewSignature: "func(x int)"},
		{SymbolID: "pkg/real.go::RealFunc", NewSignature: "func(x int, y string)"},
	}

	result := VerifyChanges(g, engine, changes)

	// Should have an error for the missing symbol
	assert.Len(t, result.Errors, 1)
	assert.Contains(t, result.Errors[0], "nonexistent::Missing")

	// Should still detect violations for the real function
	assert.NotEmpty(t, result.Violations)
	assert.False(t, result.Clean)
	assert.Equal(t, 1, result.CheckedCallers)
}
