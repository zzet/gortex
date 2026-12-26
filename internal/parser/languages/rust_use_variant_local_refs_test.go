package languages

import (
	"strings"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/zzet/gortex/internal/graph"
)

func TestRustMacroDeclaredModuleEmitsModuleNode(t *testing.T) {
	result, err := NewRustExtractor().Extract("src/lib.rs", []byte(`macro_rules! feature { ($($item:item)*) => { $($item)* } }
feature! { mod task; pub mod extra; stringify!(mod nested;); }
stringify!(mod quoted;);
quote!(mod q;);
fn uses_macro() { let _ = stringify!(mod hidden;); }
`))
	require.NoError(t, err)
	byName := map[string]*graph.Node{}
	for _, n := range result.Nodes {
		byName[n.Name] = n
	}
	task, ok := byName["task"]
	require.True(t, ok, "a mod spliced by a macro is still a module declaration")
	require.Equal(t, graph.KindPackage, task.Kind)
	require.Equal(t, true, task.Meta["declaration_only"])
	require.Equal(t, true, task.Meta["rust_default_module_file"])
	require.Equal(t, VisibilityPublic, byName["extra"].Meta["visibility"])
	_, hidden := byName["hidden"]
	require.False(t, hidden, "a macro in expression position declares no module")
	for _, data := range []string{"nested", "quoted", "q"} {
		_, found := byName[data]
		require.Falsef(t, found, "a data macro's tokens declare no module (%s)", data)
	}
}

func TestRustVariantEnumParentEdgesForAllForms(t *testing.T) {
	result, err := NewRustExtractor().Extract("src/lib.rs", []byte(`pub mod kinds {
    pub enum Kind { Alpha, Beta { size: u32 }, Gamma(u32) }
}
use kinds::{Kind, Kind::Beta as ImportedBeta};
fn named() { let _ = Kind::Beta { size: 1 }; }
fn unit() { let _ = Kind::Alpha; }
fn tuple() { let _ = Kind::Gamma(1); }
fn pattern(k: Kind) -> u32 { match k { Kind::Beta { size } => size, Kind::Alpha => 0, Kind::Gamma(v) => v } }
fn bare() { let _ = ImportedBeta { size: 2 }; }
fn qualified() { let _ = crate::kinds::Kind::Alpha; }
`))
	require.NoError(t, err)
	has := func(from, to string) bool {
		for _, e := range result.Edges {
			if e.From == from && e.To == to {
				return true
			}
		}
		return false
	}
	enumEdge := "unresolved::rust_variant_enum::Kind"
	for fn, variant := range map[string]string{
		"src/lib.rs::named":   "unresolved::rust_variant::Kind::Beta",
		"src/lib.rs::unit":    "unresolved::rust_variant::Kind::Alpha",
		"src/lib.rs::tuple":   "unresolved::rust_variant::Kind::Gamma",
		"src/lib.rs::pattern": "unresolved::rust_variant::Kind::Beta",
	} {
		require.True(t, has(fn, variant), "%s variant edge", fn)
		require.True(t, has(fn, enumEdge), "%s retains its parent enum edge", fn)
	}
	require.True(t, has("src/lib.rs::pattern", "unresolved::rust_variant::Kind::Alpha"), "unit pattern variant")
	require.True(t, has("src/lib.rs::pattern", "unresolved::rust_variant::Kind::Gamma"), "tuple pattern variant")
	require.True(t, has("src/lib.rs::bare", "unresolved::rust_variant::kinds::Kind::Beta"), "directly imported variant")
	require.True(t, has("src/lib.rs::bare", "unresolved::rust_variant_enum::kinds::Kind"), "directly imported variant keeps its enum")
	require.True(t, has("src/lib.rs::qualified", "unresolved::rust_variant_enum::crate::kinds::Kind"), "qualified unit form keeps its enum")
}

func TestRustUseTreeLeavesReferenceImportedTypes(t *testing.T) {
	result, err := NewRustExtractor().Extract("src/lib.rs", []byte(`use crate::kinds::{Kind, Other as Renamed, MAX};
use crate::kinds::*;
use std::collections::HashMap;
fn f() { use crate::kinds::Kind as LocalKind; let _ = LocalKind; }
`))
	require.NoError(t, err)
	var fileRefs []string
	fnUse := false
	for _, e := range result.Edges {
		if e.Kind != graph.EdgeReferences || e.Meta["ref_context"] != "use" {
			continue
		}
		if e.From == "src/lib.rs" {
			fileRefs = append(fileRefs, e.To)
		}
		if e.From == "src/lib.rs::f" && e.To == "unresolved::crate::kinds::Kind" {
			fnUse = true
		}
	}
	require.ElementsMatch(t, []string{
		"unresolved::crate::kinds::Kind",
		"unresolved::crate::kinds::Other",
		"unresolved::crate::kinds::MAX",
		"unresolved::std::collections::HashMap",
	}, fileRefs, "grouped and aliased leaves reference their source types; the glob binds nothing specific")
	require.True(t, fnUse, "a function-local use references its type from the function")
}

func TestRustFunctionLocalConstIsReadInsideItsFunction(t *testing.T) {
	result, err := NewRustExtractor().Extract("src/lib.rs", []byte(`pub const STEP: u32 = 100;
pub fn count() -> u32 { const STEP: u32 = 3; STEP + 1 }
pub fn sibling() -> u32 { STEP + 1 }
`))
	require.NoError(t, err)
	var crateStep, localStep string
	for _, n := range result.Nodes {
		if n.Name != "STEP" || n.Kind != graph.KindConstant {
			continue
		}
		if n.Meta["rust_block_local"] == true {
			localStep = n.ID
		} else {
			crateStep = n.ID
		}
	}
	require.NotEmpty(t, crateStep)
	require.NotEmpty(t, localStep)
	require.NotEqual(t, crateStep, localStep)
	reads := func(from string) []string {
		var out []string
		for _, e := range result.Edges {
			if e.From == from && e.Kind == graph.EdgeReads {
				out = append(out, e.To)
			}
		}
		return out
	}
	require.Contains(t, reads("src/lib.rs::count"), localStep, "the local const owns the read inside its function")
	require.NotContains(t, reads("src/lib.rs::count"), crateStep, "the crate const with the same name must not steal the local read")
	require.NotContains(t, reads("src/lib.rs::count"), "unresolved::valueref::STEP", "no file-scope candidate is generated for a shadowed read")
	// The sibling read stays a value-ref candidate at extraction time; the
	// resolver binds it to the crate const (covered in the resolver tests).
	require.Contains(t, reads("src/lib.rs::sibling"), "unresolved::valueref::STEP")
	require.NotContains(t, reads("src/lib.rs::sibling"), localStep)
	require.False(t, strings.Contains(localStep, "unresolved"))
}
