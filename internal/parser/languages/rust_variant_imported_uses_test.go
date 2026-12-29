package languages

import (
	"fmt"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/zzet/gortex/internal/graph"
)

func TestRustImportedVariantUsesEmitBareAndQualifiedForms(t *testing.T) {
	result, err := NewRustExtractor().Extract("src/lib.rs", []byte(`pub enum Failure { TooOld { required: &'static str }, Sold(u8), Gone }
use Failure::{Sold, Gone};
use Failure::*;
fn bare_tuple() { let _ = Sold(1); }
fn bare_glob_struct() { let _ = TooOld { required: "x" }; }
fn bare_unit_value() -> Failure { Gone }
fn bare_unit_pattern(x: Failure) -> u8 { match x { Gone => 1, Sold(_) => 2, _ => 0 } }
fn qualified_tuple() { let _ = Failure::Sold(1); }
fn qualified_unit() { let _ = Failure::Gone; }
fn no_import() { let _ = Other(1); }
fn shadowed(Sold: u8) { let _ = Sold; let _ = TooOld { required: "y" }; }
`))
	require.NoError(t, err)
	refs := map[string][]string{}
	for _, edge := range result.Edges {
		if edge.Kind == graph.EdgeReferences && strings.Contains(edge.To, "rust_variant::") {
			// A spelled import and its expanded path identify the same
			// variant. Keep the count so duplicate candidates still fail.
			target := edge.To
			if strings.HasPrefix(edge.From, "src/lib.rs::bare_") {
				target = strings.Replace(target, "rust_variant::self::Failure::", "rust_variant::", 1)
			}
			refs[edge.From] = append(refs[edge.From], target)
		}
	}
	require.ElementsMatch(t, []string{"unresolved::rust_variant::Sold"}, refs["src/lib.rs::bare_tuple"])
	require.ElementsMatch(t, []string{
		"unresolved::rust_variant::TooOld",
		"unresolved::rust_variant::TooOld.required",
	}, refs["src/lib.rs::bare_glob_struct"])
	require.ElementsMatch(t, []string{"unresolved::rust_variant::Gone"}, refs["src/lib.rs::bare_unit_value"])
	require.ElementsMatch(t, []string{
		"unresolved::rust_variant::Gone",
		"unresolved::rust_variant::Sold",
	}, refs["src/lib.rs::bare_unit_pattern"])
	require.Equal(t, []string{"unresolved::rust_variant::self::Failure::Sold"}, refs["src/lib.rs::qualified_tuple"])
	require.Equal(t, []string{"unresolved::rust_variant::self::Failure::Gone"}, refs["src/lib.rs::qualified_unit"])
	// The glob in this file makes any capitalised bare name a lead; the
	// resolver drops the leads no glob source can prove.
	require.ElementsMatch(t, []string{"unresolved::rust_variant::Other"}, refs["src/lib.rs::no_import"])
	// The parameter shadows Sold only; the glob struct variant in the
	// same body is still a lead.
	require.ElementsMatch(t, []string{
		"unresolved::rust_variant::TooOld",
		"unresolved::rust_variant::TooOld.required",
	}, refs["src/lib.rs::shadowed"])
}

// Two distinct enums with the same variant name on one line are two
// sites: neither dedup nor suppression may collapse them by leaf.
func TestRustImportedVariantUsesSameLineTwoEnums(t *testing.T) {
	result, err := NewRustExtractor().Extract("src/lib.rs", []byte(`pub enum Alpha { Open(u8), Shut }
pub enum Beta { Open(u8), Shut }
fn both() { let _ = Alpha::Open(1); let _ = Beta::Open(2); let _ = Alpha::Shut; }`))
	require.NoError(t, err)
	var refs []string
	for _, edge := range result.Edges {
		if edge.Kind == graph.EdgeReferences && edge.From == "src/lib.rs::both" && strings.Contains(edge.To, "rust_variant::") {
			refs = append(refs, edge.To)
		}
	}
	require.ElementsMatch(t, []string{
		"unresolved::rust_variant::Alpha::Open",
		"unresolved::rust_variant::Beta::Open",
		"unresolved::rust_variant::Alpha::Shut",
	}, refs)
}

func TestRustImportedVariantUsesInMacroPatterns(t *testing.T) {
	result, err := NewRustExtractor().Extract("src/lib.rs", []byte(`pub enum Failure { TooOld { required: &'static str }, Sold(u8), Gone }
use Failure::*;
fn check(x: Failure) {
    let _ = matches!(x, TooOld { required: _ });
    assert_eq!(x, Gone);
    assert_ne!(x, Sold(1));
}
`))
	require.NoError(t, err)
	var refs []string
	for _, edge := range result.Edges {
		if edge.Kind == graph.EdgeReferences && edge.From == "src/lib.rs::check" && strings.Contains(edge.To, "rust_variant::") {
			refs = append(refs, edge.To)
		}
	}
	require.ElementsMatch(t, []string{
		"unresolved::rust_variant::TooOld",
		"unresolved::rust_variant::TooOld.required",
		"unresolved::rust_variant::Gone",
		"unresolved::rust_variant::Sold",
	}, refs)
}

func BenchmarkRustImportedVariantUsesInLargeTestModule(b *testing.B) {
	var module strings.Builder
	module.WriteString("enum Payload { Present { a: u8, b: u8, c: u8 }, Sold(u8), Gone }\nmod tests { use super::Payload::*;\n")
	for i := range 1000 {
		fmt.Fprintf(&module, "#[test] fn check_%d() { let _ = Payload::Present { a: 1, b: 2, c: 3 }; let _ = Sold(1); let _ = Gone; }\n", i)
	}
	module.WriteString("}\n")
	src := []byte(module.String())
	extractor := NewRustExtractor()
	b.ReportAllocs()
	b.ResetTimer()
	for range b.N {
		_, err := extractor.Extract("src/lib.rs", src)
		if err != nil {
			b.Fatal(err)
		}
	}
}
