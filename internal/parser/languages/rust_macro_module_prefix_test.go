package languages

import (
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/zzet/gortex/internal/graph"
)

// The tokens before a macro-spliced `mod` decide its file location and
// visibility: comments are not part of the item, #[cfg] leaves the default
// module file in place, and only #[path = ...] moves it — stacked or not.
func TestRustMacroModulePrefixes(t *testing.T) {
	result, err := NewRustExtractor().Extract("src/lib.rs", []byte(`macro_rules! feature { ($($item:item)*) => { $($item)* } }
feature! {
    // a note above task
    mod task;
    #[cfg(feature = "x")]
    mod cfgmod;
    #[path = "elsewhere.rs"]
    mod moved;
    #[cfg(feature = "x")]
    #[path = r#"other dir/elsewhere2.rs"#]
    pub mod moved2;
    #[path = "one.rs"] #[path = "two.rs"] mod ambiguous;
    #[allow(dead_code)]
    /* block note */
    pub(crate) mod inner;
    pub mod plain;
    mod after;
    mod r#type;
}
cfg_if! { if #[cfg(test)] { #[path = "common/mod.rs"] mod common; } }
`))
	require.NoError(t, err)
	byName := map[string]*graph.Node{}
	for _, n := range result.Nodes {
		if n.Kind == graph.KindPackage {
			byName[n.Name] = n
		}
	}
	atDefault := func(name string) *graph.Node {
		n, ok := byName[name]
		require.True(t, ok, "module %s spliced by the macro exists", name)
		require.Equal(t, true, n.Meta["declaration_only"], name)
		require.Equal(t, true, n.Meta["rust_default_module_file"], "%s sits at the default module file", name)
		return n
	}
	require.Equal(t, VisibilityPrivate, atDefault("task").Meta["visibility"], "a comment before mod does not skip the module")
	atDefault("cfgmod")
	require.Equal(t, VisibilityInternal, atDefault("inner").Meta["visibility"])
	require.Equal(t, VisibilityPublic, atDefault("plain").Meta["visibility"])
	atDefault("after")
	atDefault("type")
	require.Equal(t, "common/mod.rs", byName["common"].Meta["rust_module_path"])

	moved, ok := byName["moved"]
	require.True(t, ok, "path-attributed module exists")
	require.Equal(t, true, moved.Meta["declaration_only"])
	require.NotEqual(t, true, moved.Meta["rust_default_module_file"], "#[path] moves the module file")

	moved2, ok := byName["moved2"]
	require.True(t, ok, "stacked-attribute module exists")
	require.Equal(t, "elsewhere.rs", moved.Meta["rust_module_path"])
	require.Equal(t, "other dir/elsewhere2.rs", moved2.Meta["rust_module_path"])
	require.Equal(t, true, byName["ambiguous"].Meta["rust_mount_blocked"])
	require.Equal(t, VisibilityPublic, moved2.Meta["visibility"])
	require.Equal(t, true, moved2.Meta["declaration_only"])
	require.NotEqual(t, true, moved2.Meta["rust_default_module_file"], "a stacked #[path] moves the module file")
}
