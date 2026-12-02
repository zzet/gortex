package languages

import (
	"testing"

	"github.com/stretchr/testify/require"
	"github.com/zzet/gortex/internal/graph"
)

// TestTypeScriptExtractor_InterfaceMethodMembers pins the node an interface's
// method signature gets.
//
// A call through an interface-typed value — `device.stop()` where `device` is a
// `Device` — is a call to `Device.stop`. Without a node for that member there
// is nothing for an implementation's overrides link to point at, and a
// compiler-made index that names the member has nothing to attach its
// references to, so "who calls Device.stop" cannot be asked at all. The C# and Rust extractors
// already emit the declared member (iface_member / trait_decl); this is the
// TypeScript counterpart.
//
// Only method signatures of an interface declaration get a node. Property
// signatures stay names in the interface's "methods" list, as before.
func TestTypeScriptExtractor_InterfaceMethodMembers(t *testing.T) {
	const src = `export interface Device {
  /** Stops the device. */
  stop(): void;
  start(rate: number): Promise<void>;
  readonly name: string;
  onEvent: (e: Event) => void;
}
class DeviceA implements Device {
  stop(): void {}
  start(rate: number): Promise<void> { return Promise.resolve() }
  name = "a";
  onEvent = (e: Event) => {};
}
`
	for _, file := range []string{"devices.ts", "devices.tsx"} {
		t.Run(file, func(t *testing.T) {
			result, err := NewTypeScriptExtractor().Extract(file, []byte(src))
			require.NoError(t, err)

			byID := map[string]*graph.Node{}
			for _, n := range result.Nodes {
				require.Nil(t, byID[n.ID], "duplicate node %s", n.ID)
				byID[n.ID] = n
			}

			stop := byID[file+"::Device.stop"]
			require.NotNil(t, stop, "the interface's stop() needs a node")
			require.Equal(t, graph.KindMethod, stop.Kind)
			require.Equal(t, "stop", stop.Name)
			require.Equal(t, 3, stop.StartLine)
			require.Equal(t, 3, stop.EndLine)
			require.Equal(t, "Device", stop.Meta["receiver"])
			require.Equal(t, true, stop.Meta["iface_member"])
			require.Equal(t, true, stop.Meta["bodyless"], "a signature has no body")
			require.Equal(t, VisibilityPublic, stop.Meta["visibility"])
			require.Contains(t, stop.Meta["doc"], "Stops the device")

			start := byID[file+"::Device.start"]
			require.NotNil(t, start)
			classStart := byID[file+"::DeviceA.start"]
			require.NotNil(t, classStart)
			require.Equal(t, classStart.Meta["return_type"], start.Meta["return_type"],
				"a signature's return type is recorded the way a method's is")

			require.Nil(t, byID[file+"::Device.name"], "a property signature is not a method")
			require.Nil(t, byID[file+"::Device.onEvent"], "a function-typed property is still a property")

			iface := byID[file+"::Device"]
			require.NotNil(t, iface)
			require.Equal(t, []string{"stop", "start", "name", "onEvent"}, iface.Meta["methods"],
				"the interface's member-name list is unchanged")

			for _, member := range []string{"Device.stop", "Device.start"} {
				count := 0
				for _, e := range result.Edges {
					if e.Kind == graph.EdgeMemberOf && e.From == file+"::"+member && e.To == file+"::Device" {
						count++
					}
				}
				require.Equal(t, 1, count, "member_of %s -> Device", member)
			}

			// The class's own methods are untouched.
			require.NotNil(t, byID[file+"::DeviceA.stop"])
			require.Nil(t, byID[file+"::DeviceA.stop"].Meta["iface_member"])
		})
	}
}

// TestTypeScriptExtractor_InterfaceMethodOverloads: each overload signature is
// its own declaration and keeps its own node.
func TestTypeScriptExtractor_InterfaceMethodOverloads(t *testing.T) {
	const src = `interface Emitter {
  on(event: "open"): void;
  on(event: "close"): void;
}
`
	result, err := NewTypeScriptExtractor().Extract("emitter.ts", []byte(src))
	require.NoError(t, err)

	var lines []int
	ids := map[string]bool{}
	for _, n := range nodesOfKind(result.Nodes, graph.KindMethod) {
		require.Equal(t, "on", n.Name)
		require.Equal(t, "Emitter", n.Meta["receiver"])
		require.False(t, ids[n.ID], "duplicate node %s", n.ID)
		ids[n.ID] = true
		lines = append(lines, n.StartLine)
	}
	require.ElementsMatch(t, []int{2, 3}, lines)
}

// TestTypeScriptExtractor_InterfaceMethodOverloadsOnOneLine: overloads written
// on one line are still separate declarations. Identifying a declaration by
// its line alone took the second for the first seen twice and dropped it.
func TestTypeScriptExtractor_InterfaceMethodOverloadsOnOneLine(t *testing.T) {
	const src = `interface Emitter { on(event: "open"): void; on(event: "close"): void; on(event: "error"): void }
`
	result, err := NewTypeScriptExtractor().Extract("emitter.ts", []byte(src))
	require.NoError(t, err)

	ids := map[string]bool{}
	for _, n := range nodesOfKind(result.Nodes, graph.KindMethod) {
		require.Equal(t, "on", n.Name)
		require.False(t, ids[n.ID], "duplicate node %s", n.ID)
		ids[n.ID] = true
	}
	require.Len(t, ids, 3, "each overload on the line keeps its own node")
	require.True(t, ids["emitter.ts::Emitter.on"], "the first keeps the plain ID")
}

// TestTypeScriptExtractor_InterfaceMethodLiteralNames: a member name may be a
// string or number literal. `"stop"(): void` declares the member that
// `device.stop()` calls, so it gets the node `Device.stop`. A computed name
// has no static spelling and gets none.
func TestTypeScriptExtractor_InterfaceMethodLiteralNames(t *testing.T) {
	const src = `interface Device {
  "stop"(): void;
  'reset'(hard: boolean): void;
  0(): void;
  [Symbol.iterator](): Iterator<number>;
}
`
	result, err := NewTypeScriptExtractor().Extract("device.ts", []byte(src))
	require.NoError(t, err)

	names := map[string]string{}
	for _, n := range nodesOfKind(result.Nodes, graph.KindMethod) {
		names[n.Name] = n.ID
	}
	require.Equal(t, map[string]string{
		"stop":  "device.ts::Device.stop",
		"reset": "device.ts::Device.reset",
		"0":     "device.ts::Device.0",
	}, names)
}

// TestTypeScriptExtractor_DeclarationFilesGetNoInterfaceMethodNodes pins the
// one place an interface's method signatures still get no node.
//
// A declaration file (`.d.ts`, `.d.mts`, `.d.cts` — the suffix the compiler
// itself reserves for files that hold declarations and no code) describes an
// API that is implemented somewhere else, usually outside the repository. It
// is nothing but signatures: the DOM library's declaration file alone has
// about 1,500 interfaces and 3,600 method signatures. A node for each would
// swamp the graph with members that have no body here, no implementation here,
// and almost never a caller here. The interface node and its "methods" list
// are still emitted, exactly as before.
func TestTypeScriptExtractor_DeclarationFilesGetNoInterfaceMethodNodes(t *testing.T) {
	const src = `export interface Device {
  stop(): void;
  start(rate: number): Promise<void>;
}
`
	for _, file := range []string{"types/device.d.ts", "types/device.d.mts", "types/device.d.cts"} {
		t.Run(file, func(t *testing.T) {
			result, err := NewTypeScriptExtractor().Extract(file, []byte(src))
			require.NoError(t, err)
			require.Empty(t, nodesOfKind(result.Nodes, graph.KindMethod))

			var iface *graph.Node
			for _, n := range result.Nodes {
				if n.ID == file+"::Device" {
					iface = n
				}
			}
			require.NotNil(t, iface, "the interface itself is still extracted")
			require.Equal(t, []string{"stop", "start"}, iface.Meta["methods"])
		})
	}

	// A source file whose name merely contains ".d." is not a declaration file.
	result, err := NewTypeScriptExtractor().Extract("src/device.d.model.ts", []byte(src))
	require.NoError(t, err)
	require.Len(t, nodesOfKind(result.Nodes, graph.KindMethod), 2)
}

// TestTypeScriptExtractor_ObjectTypeMethodsStayUnextracted: a method signature
// in an object type that is not an interface declaration — a type alias, an
// inline parameter type — names no declared member and gets no node.
func TestTypeScriptExtractor_ObjectTypeMethodsStayUnextracted(t *testing.T) {
	const src = `type Api = { ping(): void };
function use(target: { go(): void }): void { target.go() }
`
	result, err := NewTypeScriptExtractor().Extract("api.ts", []byte(src))
	require.NoError(t, err)
	require.Empty(t, nodesOfKind(result.Nodes, graph.KindMethod))
}
