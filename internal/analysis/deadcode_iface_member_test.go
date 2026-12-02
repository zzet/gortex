package analysis

import (
	"testing"

	"github.com/stretchr/testify/require"
	"github.com/zzet/gortex/internal/graph"
)

// plainReader hides every optional capability of the graph, so FindDeadCode
// takes its fallback path (AllNodes plus an in-edge map) instead of the
// indexed candidate sources.
type plainReader struct{ graph.Reader }

// deadCodeBothPaths runs FindDeadCode through the indexed candidate source
// and through the fallback path, and returns the dead IDs of each.
func deadCodeBothPaths(t *testing.T, g *graph.Graph) map[string]map[string]bool {
	t.Helper()
	out := map[string]map[string]bool{}
	for name, reader := range map[string]graph.Reader{"indexed": g, "fallback": plainReader{g}} {
		dead := map[string]bool{}
		for _, d := range FindDeadCode(reader, nil, nil) {
			dead[d.ID] = true
		}
		out[name] = dead
	}
	return out
}

// TestFindDeadCode_InterfaceMemberIsNeverDead pins how the report treats a
// declared interface member: a method signature with no body, stamped
// "iface_member" and "bodyless" by the extractor (C#, and TypeScript
// interface methods).
//
// Such a node is a contract, not code. Nothing can call a body that is not
// there; whether the member is "used" is a question about the interface. It
// has no usage edge of its own when every call goes to an implementation, so
// without an explicit rule it is reported as dead the moment the name-based
// "exported" shortcut does not happen to cover it.
//
// The names here start with an underscore on purpose. For a language outside
// keywordVisibilityLangs the report treats every other name as exported and
// skips it, which would hide the behaviour under test.
func TestFindDeadCode_InterfaceMemberIsNeverDead(t *testing.T) {
	const file = "devices.ts"
	g := graph.New()
	g.AddNode(&graph.Node{ID: file, Kind: graph.KindFile, FilePath: file, Language: "typescript"})
	method := deadCodeMethodAdder(g, file, "typescript")

	// interface _Device { _flush(): void }
	g.AddNode(&graph.Node{
		ID: file + "::_Device", Kind: graph.KindInterface, Name: "_Device",
		FilePath: file, Language: "typescript", StartLine: 1, EndLine: 3,
		Meta: map[string]any{"methods": []string{"_flush"}},
	})
	ifaceMember := method("_Device", "_flush", map[string]any{"iface_member": true, "bodyless": true})

	// class _DeviceA implements _Device { _flush() {} _orphan() {} }
	g.AddNode(&graph.Node{
		ID: file + "::_DeviceA", Kind: graph.KindType, Name: "_DeviceA",
		FilePath: file, Language: "typescript", StartLine: 5, EndLine: 9,
	})
	g.AddEdge(&graph.Edge{From: file + "::_DeviceA", To: file + "::_Device", Kind: graph.EdgeImplements, FilePath: file, Line: 5})
	implementation := method("_DeviceA", "_flush", nil)
	g.AddEdge(&graph.Edge{From: implementation, To: ifaceMember, Kind: graph.EdgeOverrides, FilePath: file, Line: 6})
	orphan := method("_DeviceA", "_orphan", nil)

	for path, dead := range deadCodeBothPaths(t, g) {
		require.True(t, dead[orphan], "%s: control: an uncalled method that satisfies no contract is dead", path)
		require.False(t, dead[implementation], "%s: a method required by an implemented interface is alive", path)
		require.False(t, dead[ifaceMember], "%s: a declared interface member has no body to be dead", path)
		require.False(t, dead[file+"::_Device"], "%s: an implemented interface is alive", path)
	}
}

// TestFindDeadCode_UnusedInterfaceIsDeadDespiteItsMembers: an interface's own
// body-less members are part of it, not uses of it. An interface nothing
// implements or names is dead even though its declared methods hang off it;
// counting their member_of edges as usage hid every such interface once the
// extractor gave its members nodes.
func TestFindDeadCode_UnusedInterfaceIsDeadDespiteItsMembers(t *testing.T) {
	const file = "unused.ts"
	g := graph.New()
	g.AddNode(&graph.Node{ID: file, Kind: graph.KindFile, FilePath: file, Language: "typescript"})
	method := deadCodeMethodAdder(g, file, "typescript")

	// interface _Unused { _stop(): void }
	iface := file + "::_Unused"
	g.AddNode(&graph.Node{
		ID: iface, Kind: graph.KindInterface, Name: "_Unused",
		FilePath: file, Language: "typescript", StartLine: 1, EndLine: 3,
		Meta: map[string]any{"methods": []string{"_stop"}},
	})
	member := method("_Unused", "_stop", map[string]any{"iface_member": true, "bodyless": true})

	for path, dead := range deadCodeBothPaths(t, g) {
		require.True(t, dead[iface], "%s: an interface nothing implements or names is dead", path)
		require.False(t, dead[member], "%s: its declared member is reported through the interface, not on its own", path)
	}
}

// TestFindDeadCode_InterfaceMemberWithABodyIsCode: C# 8 lets an interface
// member carry a body (a default implementation). That is executable code; an
// uncalled one is dead like any other method, even though it is an interface
// member. Only the body-less declaration is exempt.
func TestFindDeadCode_InterfaceMemberWithABodyIsCode(t *testing.T) {
	const file = "IDevice.cs"
	g := graph.New()
	g.AddNode(&graph.Node{ID: file, Kind: graph.KindFile, FilePath: file, Language: "csharp"})
	method := deadCodeMethodAdder(g, file, "csharp")

	// interface IDevice { void Stop(); private void _Unused() {} }
	g.AddNode(&graph.Node{
		ID: file + "::IDevice", Kind: graph.KindInterface, Name: "IDevice",
		FilePath: file, Language: "csharp", StartLine: 1, EndLine: 4,
		Meta: map[string]any{"methods": []string{"Stop", "_Unused"}, "visibility": "internal"},
	})
	declared := method("IDevice", "Stop", map[string]any{"iface_member": true, "bodyless": true, "visibility": "private"})
	bodied := method("IDevice", "_Unused", map[string]any{"iface_member": true, "visibility": "private"})

	for path, dead := range deadCodeBothPaths(t, g) {
		require.True(t, dead[bodied], "%s: an uncalled interface member with a body is dead code", path)
		require.False(t, dead[declared], "%s: the body-less declaration is not", path)
	}
}

// deadCodeMethodAdder returns a helper that adds a method node owned by
// owner, with its member_of edge.
func deadCodeMethodAdder(g *graph.Graph, file, language string) func(owner, name string, meta map[string]any) string {
	return func(owner, name string, meta map[string]any) string {
		id := file + "::" + owner + "." + name
		if meta == nil {
			meta = map[string]any{}
		}
		meta["receiver"] = owner
		g.AddNode(&graph.Node{
			ID: id, Kind: graph.KindMethod, Name: name,
			FilePath: file, Language: language, StartLine: 1, EndLine: 1, Meta: meta,
		})
		g.AddEdge(&graph.Edge{From: id, To: file + "::" + owner, Kind: graph.EdgeMemberOf, FilePath: file, Line: 1})
		return id
	}
}
