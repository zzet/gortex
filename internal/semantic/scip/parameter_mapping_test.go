package scip

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"go.uber.org/zap"

	"github.com/zzet/gortex/internal/graph"
)

func TestScipParameterSymbol(t *testing.T) {
	tests := []struct {
		symbol string
		kind   graph.NodeKind
		name   string
		ok     bool
	}{
		{"scip-dotnet nuget . . Runner#Run().(timeout)", graph.KindParam, "timeout", true},
		{"scip-dotnet nuget . . Runner#Run(+1).(timeout)", graph.KindParam, "timeout", true},
		{"scip-dotnet nuget . . Runner#Run().(`@class`)", graph.KindParam, "@class", true},
		{"scip-dotnet nuget . . Box#[T]", graph.KindGenericParam, "T", true},
		{"scip-dotnet nuget . . Box#Map().[TResult]", graph.KindGenericParam, "TResult", true},
		{"scip-dotnet nuget . . Runner#Run().", "", "", false},
		{"scip-dotnet nuget . . Runner#Run(+1).", "", "", false},
		{"scip-dotnet nuget . . Runner#", "", "", false},
		{"scip-dotnet nuget . . Runner#field.", "", "", false},
		{"scip-dotnet nuget . . Acme/", "", "", false},
	}
	for _, tt := range tests {
		kind, name, ok := scipParameterSymbol(tt.symbol)
		assert.Equal(t, tt.ok, ok, tt.symbol)
		assert.Equal(t, tt.kind, kind, tt.symbol)
		assert.Equal(t, tt.name, name, tt.symbol)
	}
}

// TestEnrichFromIndexDoesNotStandAParameterInForItsMethod pins which node a
// definition is mapped to when a declaration and its parameters share a line.
//
// The graph has a node for a method and one for each of its parameters. A
// parameter node spans the one line it is written on; the method spans its
// body. An index names both on that line: `Runner#Run().` and
// `Runner#Run().(command)`. Taking the smallest node on the line for every
// definition hands the method's symbol to a parameter, and everything the index
// records for the method follows it there: a call becomes a reference to the
// parameter, and "implements" starts from the parameter. The same happens to a
// generic type, whose type parameter sits on the type's own line.
//
// A symbol's last descriptor says what it is: "(name)" a parameter, "[name]" a
// type parameter. Each is mapped only to its own node, by name, and nothing
// else is mapped to a parameter node.
func TestEnrichFromIndexDoesNotStandAParameterInForItsMethod(t *testing.T) {
	p := NewProvider("scip-dotnet", nil, []string{"csharp"}, 120, zap.NewNop())

	const (
		runner        = "runner.cs::Runner"
		runnerRun     = "runner.cs::Runner.Run"
		runnerCommand = "runner.cs::Runner.Run#param:command@0"
		runnerTimeout = "runner.cs::Runner.Run#param:timeout@1"
		box           = "runner.cs::Box"
		boxT          = "runner.cs::Box#tparam:T"
		iRunner       = "runner.cs::IRunner"
		iRunnerRun    = "runner.cs::IRunner.Run"
		iRunnerCmd    = "runner.cs::IRunner.Run#param:command@0"
		iRunnerTime   = "runner.cs::IRunner.Run#param:timeout@1"
		iBox          = "runner.cs::IBox"
		callerGo      = "caller.cs::Caller.Go"

		pkg            = "scip-dotnet nuget . . "
		runnerSym      = pkg + "Runner#"
		runnerRunSym   = pkg + "Runner#Run()."
		runnerCmdSym   = pkg + "Runner#Run().(command)"
		runnerTimeSym  = pkg + "Runner#Run().(timeout)"
		boxSym         = pkg + "Box#"
		boxTSym        = pkg + "Box#[T]"
		iRunnerSym     = pkg + "IRunner#"
		iRunnerRunSym  = pkg + "IRunner#Run()."
		iRunnerCmdSym  = pkg + "IRunner#Run().(command)"
		iRunnerTimeSym = pkg + "IRunner#Run().(timeout)"
		iBoxSym        = pkg + "IBox#"
		callerGoSym    = pkg + "Caller#Go()."
	)

	g := graph.New()
	g.AddBatch([]*graph.Node{
		// class Runner : IRunner {
		//     public int Run(string command, int timeout)        // line 3
		//     { return timeout; }                                // lines 4-6
		{ID: runnerCommand, Kind: graph.KindParam, Name: "command", FilePath: "runner.cs", StartLine: 3, EndLine: 3, Language: "csharp"},
		{ID: runnerTimeout, Kind: graph.KindParam, Name: "timeout", FilePath: "runner.cs", StartLine: 3, EndLine: 3, Language: "csharp"},
		{ID: runnerRun, Kind: graph.KindMethod, Name: "Run", FilePath: "runner.cs", StartLine: 3, EndLine: 6, Language: "csharp"},
		{ID: runner, Kind: graph.KindType, Name: "Runner", FilePath: "runner.cs", StartLine: 1, EndLine: 7, Language: "csharp"},
		// class Box<T> : IBox { }                                // line 9
		{ID: boxT, Kind: graph.KindGenericParam, Name: "T", FilePath: "runner.cs", StartLine: 9, EndLine: 9, Language: "csharp"},
		{ID: box, Kind: graph.KindType, Name: "Box", FilePath: "runner.cs", StartLine: 9, EndLine: 9, Language: "csharp"},
		// interface IRunner { int Run(string command, int timeout); }   // lines 11-13, member on 12
		{ID: iRunnerCmd, Kind: graph.KindParam, Name: "command", FilePath: "runner.cs", StartLine: 12, EndLine: 12, Language: "csharp"},
		{ID: iRunnerTime, Kind: graph.KindParam, Name: "timeout", FilePath: "runner.cs", StartLine: 12, EndLine: 12, Language: "csharp"},
		{ID: iRunnerRun, Kind: graph.KindMethod, Name: "Run", FilePath: "runner.cs", StartLine: 12, EndLine: 12, Language: "csharp"},
		{ID: iRunner, Kind: graph.KindInterface, Name: "IRunner", FilePath: "runner.cs", StartLine: 11, EndLine: 13, Language: "csharp"},
		// interface IBox { }                                     // line 15
		{ID: iBox, Kind: graph.KindInterface, Name: "IBox", FilePath: "runner.cs", StartLine: 15, EndLine: 15, Language: "csharp"},
		{ID: callerGo, Kind: graph.KindMethod, Name: "Go", FilePath: "caller.cs", StartLine: 1, EndLine: 5, Language: "csharp"},
	}, nil)

	implements := func(symbol string) []SCIPRelationship {
		return []SCIPRelationship{{Symbol: symbol, IsImplementation: true}}
	}
	definition := func(line int32, symbol string) SCIPOccurrence {
		return SCIPOccurrence{Range: []int32{line - 1, 4, line - 1, 8}, Symbol: symbol, SymbolRoles: 1}
	}
	reference := func(line int32, symbol string) SCIPOccurrence {
		return SCIPOccurrence{Range: []int32{line - 1, 4, line - 1, 8}, Symbol: symbol}
	}
	index := &SCIPIndex{Documents: []SCIPDocument{
		{
			RelativePath: "runner.cs",
			Occurrences: []SCIPOccurrence{
				definition(1, runnerSym),
				definition(3, runnerRunSym),
				definition(3, runnerCmdSym),
				definition(3, runnerTimeSym),
				reference(5, runnerTimeSym), // return timeout;
				definition(9, boxSym),
				definition(9, boxTSym),
				definition(11, iRunnerSym),
				definition(12, iRunnerRunSym),
				definition(12, iRunnerCmdSym),
				definition(12, iRunnerTimeSym),
				definition(15, iBoxSym),
			},
			Symbols: []SCIPSymbolInfo{
				{Symbol: runnerSym, Relationships: implements(iRunnerSym)},
				{Symbol: runnerRunSym, Relationships: implements(iRunnerRunSym)},
				{Symbol: boxSym, Relationships: implements(iBoxSym)},
			},
		},
		{
			RelativePath: "caller.cs",
			Occurrences: []SCIPOccurrence{
				definition(1, callerGoSym),
				reference(3, runnerRunSym),  // runner.Run("x", 1)
				reference(4, iRunnerRunSym), // iface.Run("x", 1)
			},
		},
	}}

	p.enrichFromIndexScoped(g, index, "", "/tmp/repo")

	implementers := func(target string) []string {
		var from []string
		for _, e := range g.GetInEdges(target) {
			if e.Kind == graph.EdgeImplements {
				from = append(from, e.From)
			}
		}
		return from
	}
	assert.Equal(t, []string{runnerRun}, implementers(iRunnerRun),
		"the method implements the interface method; its parameters implement nothing")
	assert.Equal(t, []string{runner}, implementers(iRunner))
	assert.Equal(t, []string{box}, implementers(iBox),
		"the generic type implements the interface; its type parameter does not")

	called := map[string]graph.EdgeKind{}
	for _, e := range g.GetOutEdges(callerGo) {
		called[e.To] = e.Kind
	}
	assert.Equal(t, map[string]graph.EdgeKind{
		runnerRun:  graph.EdgeCalls,
		iRunnerRun: graph.EdgeCalls,
	}, called, "a call is a call to the method, never a reference to one of its parameters")

	var readInBody []string
	for _, e := range g.GetOutEdges(runnerRun) {
		if e.Kind == graph.EdgeReferences {
			readInBody = append(readInBody, e.To)
		}
	}
	assert.Equal(t, []string{runnerTimeout}, readInBody,
		"a parameter's symbol is mapped to that parameter, not to whichever parameter shares its line")
}
