package scip

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap"

	"github.com/zzet/gortex/internal/graph"
)

// TestEnrichFromIndexDoesNotStandATypeInForItsMember pins what the import does
// with a member the graph has no node for.
//
// The index describes an interface method, `Device#stop().`, declared on a line
// inside the interface. An extractor that emits no node for interface members
// leaves the interface as the smallest node containing that line. Taking that
// node for the method makes the interface answer for its member: a class method
// that implements the interface method is recorded as implementing the
// interface, and a call to the member as a reference to the type. Falling back
// to the first node with the member's name is no better, because that is another
// class's method.
//
// A symbol's last descriptor says what it is: "#" a type, "/" a namespace,
// anything else a member. A member is mapped only to a member node.
func TestEnrichFromIndexDoesNotStandATypeInForItsMember(t *testing.T) {
	p := NewProvider("scip-typescript", nil, []string{"typescript"}, 120, zap.NewNop())

	const (
		iface       = "devices.ts::Device"
		classA      = "devices.ts::DeviceA"
		classAStop  = "devices.ts::DeviceA.stop"
		classB      = "devices.ts::DeviceB"
		classBStop  = "devices.ts::DeviceB.stop"
		managerRun  = "manager.ts::Manager.run"
		ifaceSym    = "scip-typescript npm . . `devices.ts`/Device#"
		ifaceStop   = "scip-typescript npm . . `devices.ts`/Device#stop()."
		classASym   = "scip-typescript npm . . `devices.ts`/DeviceA#"
		classAStopS = "scip-typescript npm . . `devices.ts`/DeviceA#stop()."
		classBSym   = "scip-typescript npm . . `devices.ts`/DeviceB#"
		classBStopS = "scip-typescript npm . . `devices.ts`/DeviceB#stop()."
		runSym      = "scip-typescript npm . . `manager.ts`/Manager#run()."
	)

	g := graph.New()
	g.AddBatch([]*graph.Node{
		// The interface has no node for its stop() member.
		{ID: iface, Kind: graph.KindInterface, Name: "Device", FilePath: "devices.ts", StartLine: 1, EndLine: 3, Language: "typescript"},
		{ID: classA, Kind: graph.KindType, Name: "DeviceA", FilePath: "devices.ts", StartLine: 5, EndLine: 7, Language: "typescript"},
		{ID: classAStop, Kind: graph.KindMethod, Name: "stop", FilePath: "devices.ts", StartLine: 6, EndLine: 6, Language: "typescript"},
		{ID: classB, Kind: graph.KindType, Name: "DeviceB", FilePath: "devices.ts", StartLine: 9, EndLine: 11, Language: "typescript"},
		{ID: classBStop, Kind: graph.KindMethod, Name: "stop", FilePath: "devices.ts", StartLine: 10, EndLine: 10, Language: "typescript"},
		{ID: managerRun, Kind: graph.KindMethod, Name: "run", FilePath: "manager.ts", StartLine: 1, EndLine: 5, Language: "typescript"},
	}, nil)

	implements := func(symbol string) []SCIPRelationship {
		return []SCIPRelationship{{Symbol: symbol, IsImplementation: true}}
	}
	index := &SCIPIndex{Documents: []SCIPDocument{
		{
			RelativePath: "devices.ts",
			Occurrences: []SCIPOccurrence{
				{Range: []int32{0, 17, 0, 23}, Symbol: ifaceSym, SymbolRoles: 1},
				{Range: []int32{1, 2, 1, 6}, Symbol: ifaceStop, SymbolRoles: 1},
				{Range: []int32{4, 13, 4, 20}, Symbol: classASym, SymbolRoles: 1},
				{Range: []int32{5, 2, 5, 6}, Symbol: classAStopS, SymbolRoles: 1},
				{Range: []int32{8, 13, 8, 20}, Symbol: classBSym, SymbolRoles: 1},
				{Range: []int32{9, 2, 9, 6}, Symbol: classBStopS, SymbolRoles: 1},
			},
			Symbols: []SCIPSymbolInfo{
				{Symbol: classASym, Relationships: implements(ifaceSym)},
				{Symbol: classAStopS, Relationships: implements(ifaceStop)},
				{Symbol: classBSym, Relationships: implements(ifaceSym)},
				{Symbol: classBStopS, Relationships: implements(ifaceStop)},
			},
		},
		{
			RelativePath: "manager.ts",
			Occurrences: []SCIPOccurrence{
				{Range: []int32{0, 2, 0, 5}, Symbol: runSym, SymbolRoles: 1},
				{Range: []int32{2, 11, 2, 15}, Symbol: ifaceStop}, // device.stop()
			},
		},
	}}

	p.enrichFromIndexScoped(g, index, "", "/tmp/repo")

	var implementers []string
	for _, e := range g.GetInEdges(iface) {
		if e.Kind == graph.EdgeImplements {
			implementers = append(implementers, e.From)
		}
	}
	assert.ElementsMatch(t, []string{classA, classB}, implementers,
		"only the classes implement the interface; their methods implement its member, which has no node")

	for _, e := range g.GetOutEdges(managerRun) {
		require.NotEqual(t, iface, e.To, "a call to the member is not a reference to the interface")
		require.NotEqual(t, classAStop, e.To, "the member is not the first same-named method in the file")
		require.NotEqual(t, classBStop, e.To)
	}
}

// TestEnrichFromIndexDoesNotStandTheOnlyImplementationInForAMember: with a
// single implementing class in the file, the implementing method is the only
// node of that name, so a name lookup would accept it. The member's line says
// it is inside the interface, which has no node for it; it must stay
// unmapped, or calls through the interface become compiler-resolved calls to
// the one implementation and its implements edge points at itself.
func TestEnrichFromIndexDoesNotStandTheOnlyImplementationInForAMember(t *testing.T) {
	p := NewProvider("scip-typescript", nil, []string{"typescript"}, 120, zap.NewNop())

	const (
		iface       = "devices.ts::Device"
		classA      = "devices.ts::DeviceA"
		classAStop  = "devices.ts::DeviceA.stop"
		managerRun  = "manager.ts::Manager.run"
		ifaceSym    = "scip-typescript npm . . `devices.ts`/Device#"
		ifaceStop   = "scip-typescript npm . . `devices.ts`/Device#stop()."
		classASym   = "scip-typescript npm . . `devices.ts`/DeviceA#"
		classAStopS = "scip-typescript npm . . `devices.ts`/DeviceA#stop()."
		runSym      = "scip-typescript npm . . `manager.ts`/Manager#run()."
	)
	g := graph.New()
	g.AddBatch([]*graph.Node{
		{ID: iface, Kind: graph.KindInterface, Name: "Device", FilePath: "devices.ts", StartLine: 1, EndLine: 3, Language: "typescript"},
		{ID: classA, Kind: graph.KindType, Name: "DeviceA", FilePath: "devices.ts", StartLine: 5, EndLine: 7, Language: "typescript"},
		{ID: classAStop, Kind: graph.KindMethod, Name: "stop", FilePath: "devices.ts", StartLine: 6, EndLine: 6, Language: "typescript"},
		{ID: managerRun, Kind: graph.KindMethod, Name: "run", FilePath: "manager.ts", StartLine: 1, EndLine: 5, Language: "typescript"},
	}, nil)
	index := &SCIPIndex{Documents: []SCIPDocument{
		{
			RelativePath: "devices.ts",
			Occurrences: []SCIPOccurrence{
				{Range: []int32{0, 17, 0, 23}, Symbol: ifaceSym, SymbolRoles: 1},
				{Range: []int32{1, 2, 1, 6}, Symbol: ifaceStop, SymbolRoles: 1},
				{Range: []int32{4, 13, 4, 20}, Symbol: classASym, SymbolRoles: 1},
				{Range: []int32{5, 2, 5, 6}, Symbol: classAStopS, SymbolRoles: 1},
			},
			Symbols: []SCIPSymbolInfo{
				{Symbol: classASym, Relationships: []SCIPRelationship{{Symbol: ifaceSym, IsImplementation: true}}},
				{Symbol: classAStopS, Relationships: []SCIPRelationship{{Symbol: ifaceStop, IsImplementation: true}}},
			},
		},
		{
			RelativePath: "manager.ts",
			Occurrences: []SCIPOccurrence{
				{Range: []int32{0, 2, 0, 5}, Symbol: runSym, SymbolRoles: 1},
				{Range: []int32{2, 11, 2, 15}, Symbol: ifaceStop}, // device.stop()
			},
		},
	}}

	p.enrichFromIndexScoped(g, index, "", "/tmp/repo")

	for _, e := range g.GetOutEdges(managerRun) {
		require.NotEqual(t, classAStop, e.To, "a call through the interface became a call to its only implementation")
	}
	for _, e := range g.GetOutEdges(classAStop) {
		require.NotEqual(t, classAStop, e.To, "the implementation was recorded as implementing itself")
	}
}
