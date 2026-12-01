package analysis

import (
	"testing"

	"github.com/stretchr/testify/require"
	"github.com/zzet/gortex/internal/graph"
)

// TestFindDeadCode_InterfaceMemberIsNeverDead pins how the report treats a
// declared interface member — a method signature with no body, stamped
// "iface_member" by the extractor (C#, and TypeScript interface methods).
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

	method := func(owner, name string, meta map[string]any) string {
		id := file + "::" + owner + "." + name
		if meta == nil {
			meta = map[string]any{}
		}
		meta["receiver"] = owner
		g.AddNode(&graph.Node{
			ID: id, Kind: graph.KindMethod, Name: name,
			FilePath: file, Language: "typescript", StartLine: 1, EndLine: 1, Meta: meta,
		})
		g.AddEdge(&graph.Edge{From: id, To: file + "::" + owner, Kind: graph.EdgeMemberOf, FilePath: file, Line: 1})
		return id
	}

	// interface _Device { _flush(): void }
	g.AddNode(&graph.Node{
		ID: file + "::_Device", Kind: graph.KindInterface, Name: "_Device",
		FilePath: file, Language: "typescript", StartLine: 1, EndLine: 3,
		Meta: map[string]any{"methods": []string{"_flush"}},
	})
	ifaceMember := method("_Device", "_flush", map[string]any{"iface_member": true})

	// class _DeviceA implements _Device { _flush() {} _orphan() {} }
	g.AddNode(&graph.Node{
		ID: file + "::_DeviceA", Kind: graph.KindType, Name: "_DeviceA",
		FilePath: file, Language: "typescript", StartLine: 5, EndLine: 9,
	})
	g.AddEdge(&graph.Edge{From: file + "::_DeviceA", To: file + "::_Device", Kind: graph.EdgeImplements, FilePath: file, Line: 5})
	implementation := method("_DeviceA", "_flush", nil)
	g.AddEdge(&graph.Edge{From: implementation, To: ifaceMember, Kind: graph.EdgeOverrides, FilePath: file, Line: 6})
	orphan := method("_DeviceA", "_orphan", nil)

	dead := map[string]bool{}
	for _, d := range FindDeadCode(g, nil, nil) {
		dead[d.ID] = true
	}

	require.True(t, dead[orphan], "control: an uncalled method that satisfies no contract is dead")
	require.False(t, dead[implementation], "a method required by an implemented interface is alive")
	require.False(t, dead[ifaceMember], "a declared interface member has no body to be dead")
}
