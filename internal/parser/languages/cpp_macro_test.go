package languages

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/zzet/gortex/internal/graph"
)

// A qualified call hidden in a C++ macro body — `ns::f()` — is recovered
// by sub-parsing the replacement list and taking the rightmost segment of
// the qualified_identifier. The regex scan would have captured `ns`, not
// the actual callee `f`.
func TestCppExtractor_MacroQualifiedCall(t *testing.T) {
	src := []byte(`#define NS_CALL() ns::f()
#define DEEP_CALL() a::b::deep()
`)
	result, err := NewCppExtractor().Extract("m.cpp", src)
	require.NoError(t, err)

	assert.Contains(t, macroCallTargets(result, "m.cpp::NS_CALL"),
		"unresolved::f")
	assert.Contains(t, macroCallTargets(result, "m.cpp::DEEP_CALL"),
		"unresolved::deep")
}

// A C++ member call in a macro body is recovered just like in C.
func TestCppExtractor_MacroMemberCall(t *testing.T) {
	src := []byte("#define INVOKE(o) (o)->execute()\n")
	result, err := NewCppExtractor().Extract("m.cpp", src)
	require.NoError(t, err)
	assert.Contains(t, macroCallTargets(result, "m.cpp::INVOKE"),
		"unresolved::execute")
}

// A plain C++ macro call must still be recovered (no regression), and a
// macro node is still emitted for it.
func TestCppExtractor_MacroPlainCallRegression(t *testing.T) {
	src := []byte("#define TRACE(x) log_event(x)\n")
	result, err := NewCppExtractor().Extract("m.cpp", src)
	require.NoError(t, err)

	macros := nodesOfKind(result.Nodes, graph.KindMacro)
	var found bool
	for _, m := range macros {
		if m.Name == "TRACE" {
			found = true
		}
	}
	require.True(t, found, "the macro node is emitted")
	assert.Contains(t, macroCallTargets(result, "m.cpp::TRACE"),
		"unresolved::log_event")
}

func TestCppExtractor_ExportMacroClassNames(t *testing.T) {
	src := []byte(`class MYGAME_API First : public Base {
public:
    int one() { return 1; }
};

class MYGAME_API Second final : public Base {
public:
    int two() { return 2; }
};
struct OTHER_API Third {
    int value;
};
class NORMAL_API final { public: int n; };
class NORMAL_API make_normal();
class NORMAL_API value{1};
class NORMAL_API empty_value{};
`)
	result, err := NewCppExtractor().Extract("exported.hpp", src)
	require.NoError(t, err)

	types := map[string]*graph.Node{}
	for _, n := range nodesOfKind(result.Nodes, graph.KindType) {
		types[n.Name] = n
	}
	assert.NotContains(t, types, "MYGAME_API")
	assert.NotContains(t, types, "OTHER_API")
	assert.NotContains(t, types, "value")
	assert.NotContains(t, types, "empty_value")
	assert.Contains(t, types, "NORMAL_API")
	for name, span := range map[string][2]int{"First": {1, 4}, "Second": {6, 9}, "Third": {10, 12}} {
		require.Contains(t, types, name)
		assert.Equal(t, "exported.hpp::"+name, types[name].ID)
		assert.Equal(t, span[0], types[name].StartLine)
		assert.Equal(t, span[1], types[name].EndLine)
	}
	assert.Equal(t, "Base", types["First"].Meta["scope_parent"])
	assert.Equal(t, "Base", types["Second"].Meta["scope_parent"])

	members := map[string]string{}
	for _, edge := range edgesOfKind(result.Edges, graph.EdgeMemberOf) {
		members[edge.From] = edge.To
	}
	assert.Equal(t, "exported.hpp::First", members["exported.hpp::First.one"])
	assert.Equal(t, "exported.hpp::Second", members["exported.hpp::Second.two"])
}

func TestCppExtractor_ElaboratedTypeVariables(t *testing.T) {
	for _, tc := range []struct {
		name, source, variable string
	}{
		{"type alias macro", `struct Implementation { int n; };
#define VERSION_API Implementation
struct VERSION_API client{};
`, "client"},
		{"undefined export macro", `#define PLUGIN_API
class PLUGIN_API Exported {};
#undef PLUGIN_API
struct PLUGIN_API { int n; };
struct PLUGIN_API instance{};
`, "instance"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			result, err := NewCppExtractor().Extract("types.cpp", []byte(tc.source))
			require.NoError(t, err)
			for _, n := range nodesOfKind(result.Nodes, graph.KindType) {
				assert.NotEqual(t, tc.variable, n.Name)
			}
		})
	}
}
