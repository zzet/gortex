package languages

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/zzet/gortex/internal/graph"
)

func TestTOMLExtractor_Tables(t *testing.T) {
	src := []byte(`[package]
name = "my-app"
version = "0.1.0"

[dependencies]
serde = "1.0"
`)
	e := NewTOMLExtractor()
	result, err := e.Extract("Cargo.toml", src)
	require.NoError(t, err)

	types := nodesOfKind(result.Nodes, graph.KindType)
	assert.GreaterOrEqual(t, len(types), 2, "should extract [package] and [dependencies]")
}

func TestTOMLExtractor_KeyValuePairs(t *testing.T) {
	src := []byte(`name = "my-app"
version = "1.0"
`)
	e := NewTOMLExtractor()
	result, err := e.Extract("config.toml", src)
	require.NoError(t, err)

	vars := nodesOfKind(result.Nodes, graph.KindVariable)
	assert.GreaterOrEqual(t, len(vars), 2, "should extract name and version")
}

func TestTOMLExtractor_FileNode(t *testing.T) {
	src := []byte(`key = "value"
`)
	e := NewTOMLExtractor()
	result, err := e.Extract("test.toml", src)
	require.NoError(t, err)

	files := nodesOfKind(result.Nodes, graph.KindFile)
	assert.Equal(t, 1, len(files))
	assert.Equal(t, "test.toml", files[0].Name)
}

func TestTOMLExtractor_CargoExampleTargets(t *testing.T) {
	src := []byte("[package]\nname = \"app\"\nautoexamples = false\n\n[[example]]\nname = \"tour\"\n\n[[example]]\nname = \"demo\"\npath = \"tools/demo.rs\"\n")
	result, err := NewTOMLExtractor().Extract("crates/app/Cargo.toml", src)
	require.NoError(t, err)

	_, stamped := result.Nodes[0].Meta["cargo_example_paths"]
	require.False(t, stamped, "example evidence belongs on the [package] node, the node its readers consult")

	var pkg *graph.Node
	for _, n := range result.Nodes {
		if n.Name == "[package]" {
			pkg = n
		}
	}
	require.NotNil(t, pkg)
	auto, _ := pkg.Meta["cargo_autoexamples"].(bool)
	require.False(t, auto)
	require.Equal(t, []string{"examples/tour.rs", "examples/tour/main.rs", "tools/demo.rs"},
		pkg.Meta["cargo_example_paths"])
}

func TestTOMLExtractor_CargoLibraryName(t *testing.T) {
	for _, tc := range []struct{ file, src, want string }{
		{"Cargo.toml", "[package]\nname = \"some-app\"\n", "some_app"},
		{"crates/app/Cargo.toml", "[package]\nname = \"some-app\"\n[lib]\nname = \"other_name\"\n", "other_name"},
		{"settings.toml", "[package]\nname = \"some-app\"\n", ""},
	} {
		result, err := NewTOMLExtractor().Extract(tc.file, []byte(tc.src))
		require.NoError(t, err)
		name, _ := result.Nodes[0].Meta["cargo_library_name"].(string)
		require.Equal(t, tc.want, name)
	}
}
