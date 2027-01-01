package languages

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/zzet/gortex/internal/graph"
	"github.com/zzet/gortex/internal/parser"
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

func TestTOMLExtractor_CargoLock(t *testing.T) {
	src := []byte(`version = 4

[[package]]
name = "app"
version = "0.1.0"
dependencies = [
 "serde 1.0.219 (registry+https://github.com/rust-lang/crates.io-index)",
 "itoa",
]

[[package]]
name = "serde"
version = "1.0.219"
source = "registry+https://github.com/rust-lang/crates.io-index"
dependencies = [
 "serde_core",
]

[[package]]
name = "serde_core"
version = "1.0.219"
source = "registry+https://github.com/rust-lang/crates.io-index"

[[package]]
name = "itoa"
version = "1.0.15"
source = "registry+https://github.com/rust-lang/crates.io-index"
`)
	result, err := NewTOMLExtractor().Extract("app/Cargo.lock", src)
	require.NoError(t, err)

	entries := nodesOfKind(result.Nodes, graph.KindModule)
	require.Len(t, entries, 4, "one file-owned entry node per resolved package, no table/key collapsing")
	byID := make(map[string]*graph.Node, len(entries))
	for _, n := range entries {
		byID[n.ID] = n
	}
	serde, ok := byID["app/Cargo.lock::package:serde@1.0.219"]
	require.True(t, ok, "%v", byID)
	assert.Equal(t, "app/Cargo.lock", serde.FilePath)
	assert.Equal(t, "1.0.219", serde.Meta["version"])
	assert.NotContains(t, serde.Meta["source_fingerprint"], "github", "no raw source URL in entry meta")
	// The span covers the whole stanza: editing only the version
	// line must still land on this entry for change detection.
	assert.Less(t, serde.StartLine, serde.EndLine)
	assert.GreaterOrEqual(t, serde.EndLine, serde.StartLine+3)

	var refEdges []string
	for _, e := range result.Edges {
		if e.Kind == graph.EdgeReferences {
			refEdges = append(refEdges, e.From+" -> "+e.To)
			assert.Equal(t, 1.0, e.Confidence, "proven lock references carry verified confidence so transitive impact survives depth filtering")
			assert.Equal(t, "EXTRACTED", e.ConfidenceLabel)
		}
	}
	assert.Contains(t, refEdges, "app/Cargo.lock::package:app@0.1.0 -> app/Cargo.lock::package:serde@1.0.219")
	assert.Contains(t, refEdges, "app/Cargo.lock::package:app@0.1.0 -> app/Cargo.lock::package:itoa@1.0.15")
	assert.Contains(t, refEdges, "app/Cargo.lock::package:serde@1.0.219 -> app/Cargo.lock::package:serde_core@1.0.219")
}

func TestTOMLExtractor_CargoLockSourceCollision(t *testing.T) {
	src := []byte(`version = 4

[[package]]
name = "serde"
version = "1.0.219"
source = "registry+https://github.com/rust-lang/crates.io-index"

[[package]]
name = "serde"
version = "1.0.219"
source = "git+https://github.com/example/serde@1.0.219#abc"
`)
	result, err := NewTOMLExtractor().Extract("app/Cargo.lock", src)
	require.NoError(t, err)
	entries := nodesOfKind(result.Nodes, graph.KindModule)
	require.Len(t, entries, 2)
	assert.NotEqual(t, entries[0].ID, entries[1].ID, "same name+version from two sources needs two entries")
	for _, n := range entries {
		assert.NotContains(t, n.ID, "github")
	}
}

func TestRegistry_CargoLockByBasenameOnly(t *testing.T) {
	reg := parser.NewRegistry()
	reg.Register(NewTOMLExtractor())
	lang, ok := reg.DetectLanguage("crates/app/Cargo.lock")
	require.True(t, ok)
	assert.Equal(t, "toml", lang)
	_, ok = reg.DetectLanguage("crates/app/yarn.lock")
	assert.False(t, ok, ".lock is not claimed by extension")
	_, ok = reg.DetectLanguage("crates/app/Cargo.lock.bak")
	assert.False(t, ok)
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
