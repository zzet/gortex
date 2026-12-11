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

func TestTOMLExtractor_CargoDefaultLibraryRoot(t *testing.T) {
	const pkg = "[package]\nname = 'demo-fx'\n"
	for _, tc := range []struct {
		name, manifest string
		want           bool
	}{
		{"implicit library", pkg, true},
		{"implicit path", pkg + "[lib]\nname = 'demo'\n", true},
		{"explicit default path", pkg + "[lib]\npath = 'src/lib.rs'\n", true},
		{"custom path", pkg + "[lib]\npath = 'lib.rs'\n", false},
		{"autolib off", pkg + "autolib = false\n", false},
		{"workspace only", "[workspace]\n", false},
		{"invalid manifest", pkg + "[lib]\npath = 42\n", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			result, err := NewTOMLExtractor().Extract("Cargo.toml", []byte(tc.manifest))
			require.NoError(t, err)
			require.Equal(t, tc.want, result.Nodes[0].Meta["cargo_default_library_root"] == true)
		})
	}
}
