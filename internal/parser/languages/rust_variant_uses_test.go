package languages

import (
	"fmt"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/zzet/gortex/internal/graph"
)

func TestRustVariantUsesSkipUnsupportedHeads(t *testing.T) {
	result, err := NewRustExtractor().Extract("src/inner.rs", []byte(`enum Payload { Present { x: u8 } }
impl Payload {
    fn value() -> Self { Self::Present { x: 1 } }
}
fn sibling() { let _ = super::Payload::Present { x: 1 }; }
fn exact() { let _ = self::Payload::Present { x: 1 }; }`))
	require.NoError(t, err)
	var refs []string
	for _, edge := range result.Edges {
		if edge.Kind == graph.EdgeReferences && strings.Contains(edge.To, "rust_variant::") {
			require.Equal(t, "src/inner.rs::exact", edge.From)
			refs = append(refs, edge.To)
		}
	}
	require.ElementsMatch(t, []string{"unresolved::rust_variant::self::Payload::Present", "unresolved::rust_variant::self::Payload::Present.x"}, refs)
}

func TestRustVariantUsesSkipPreludeAndStandardPaths(t *testing.T) {
	result, err := NewRustExtractor().Extract("src/lib.rs", []byte(`fn read(value: Option<Result<Item, u8>>) {
    if let Some(Ok(Item(x))) = value { let _ = Some(x); }
    match value { Some(Err(e)) => Err(e), _ => Ok(0) };
    let _ = Unbound(1);
    let Unbound(_) = value;
}
fn orders() -> Ordering {
    let _ = Atomic::Relaxed;
    take(core::cmp::Ordering::Equal);
    let _ = Holder { order: Ordering::Less };
    match Ordering::Greater {
        Ordering::Less => Ordering::Greater,
        _ => return Ordering::Equal,
    }
}
fn sibling() { use crate::other::Some; }
use std::{cmp::Ordering, sync::atomic::Ordering as Atomic};
struct Item(u8);
struct Holder { order: Ordering }`))
	require.NoError(t, err)
	var refs, calls []string
	for _, edge := range result.Edges {
		switch edge.Kind {
		case graph.EdgeReferences:
			if strings.HasPrefix(edge.To, "unresolved::rust_struct::") || strings.HasPrefix(edge.To, "unresolved::rust_variant::") {
				refs = append(refs, edge.To)
			}
		case graph.EdgeInstantiates:
			calls = append(calls, edge.To)
			if edge.To == "unresolved::Holder" {
				require.Equal(t, "construction", edge.Meta["rust_site"])
				continue
			}
			require.NotContains(t, edge.Meta, "rust_site")
			require.NotContains(t, edge.Meta, "rust_fields")
			require.NotContains(t, edge.Meta, "rust_rest")
		}
	}
	require.Equal(t, []string{"unresolved::rust_struct::Item"}, refs)
	require.ElementsMatch(t, []string{"unresolved::Some", "unresolved::Ok", "unresolved::Err", "unresolved::Unbound", "unresolved::Holder"}, calls)
}

func TestRustVariantUsesGlobKeepsPreludeFiltered(t *testing.T) {
	result, err := NewRustExtractor().Extract("src/lib.rs", []byte(`use crate::shapes::*;
fn read(value: Option<Result<Point, u8>>) -> Option<u8> {
    match value {
        Some(Ok(Point { x })) => Some(x),
        Some(Err(_)) => Option::None,
        None => None,
    }
}
fn local() { use crate::other::Wrapper as Some; let _ = Some(1); }
mod standard {
    use std::cmp::*;
    fn compare() -> Ordering { Ordering::Less }
}
mod competing {
    use crate::left::*;
    use crate::right::*;
    fn make() -> Point { Point { x: 1 } }
}`))
	require.NoError(t, err)
	var sites []string
	for _, edge := range result.Edges {
		if role, ok := edge.Meta["rust_site"].(string); ok {
			sites = append(sites, role+" "+edge.To)
		}
	}
	require.ElementsMatch(t, []string{
		"pattern unresolved::rust_struct::crate::shapes::Point",
		"construction unresolved::rust_struct::crate::other::Wrapper",
	}, sites)
}

func TestRustVariantUsesMixedGlobBindings(t *testing.T) {
	result, err := NewRustExtractor().Extract("src/lib.rs", []byte(`mod tests {
    use proptest::prelude::*;
    use rstest::*;
    use super::*;
    fn read(value: Option<Result<Point, u8>>) -> Option<u8> {
        match value {
            Some(Ok(Point { x })) => Some(x),
            Some(Err(_)) => Option::None,
            None => None,
        }
    }
}
mod local {
    use model::*;
    use rstest::*;
    fn make() -> Point { Point { x: 1 } }
    mod model { pub struct Point { pub x: u8 } }
}
mod competing {
    use rstest::*;
    use super::*;
    use self::other::*;
    mod other { pub struct Point { pub x: u8 } }
    fn make() { let Point { x } = Point { x: 1 }; }
}
struct Point { x: u8 }`))
	require.NoError(t, err)
	if result.Tree != nil {
		defer result.Tree.Close()
	}
	var sites []string
	for _, edge := range result.Edges {
		if role, ok := edge.Meta["rust_site"].(string); ok {
			sites = append(sites, role+" "+edge.To)
		}
	}
	require.ElementsMatch(t, []string{
		"pattern unresolved::rust_struct::super::Point",
		"construction unresolved::rust_struct::model::Point",
	}, sites)
}

func TestRustVariantUsesKeepShadowingBindings(t *testing.T) {
	result, err := NewRustExtractor().Extract("src/lib.rs", []byte(`fn run(Some(x): Some, Ok(y): Ok) {
    let _ = Some(x);
    let _ = Ok(y);
    let _ = Result::Err(y);
    let _ = Ordering::Less;
    let _ = crate::other::Ordering::Less;
}
struct Some(u8);
enum Ordering { Less }
use crate::other::{Wrapper as Ok, Outcome as Result};`))
	require.NoError(t, err)
	var sites []string
	for _, edge := range result.Edges {
		if role, ok := edge.Meta["rust_site"].(string); ok {
			sites = append(sites, role+" "+edge.To)
		}
	}
	require.ElementsMatch(t, []string{
		"pattern unresolved::rust_struct::Some", "pattern unresolved::rust_struct::Ok",
		"construction unresolved::Some", "construction unresolved::Ok",
		"construction unresolved::rust_variant::Result::Err",
		"construction unresolved::rust_variant::Ordering::Less",
		"construction unresolved::rust_variant::crate::other::Ordering::Less",
	}, sites)
}

func BenchmarkRustVariantUsesInLargeTestModule(b *testing.B) {
	for _, size := range []int{1000, 4000} {
		b.Run(fmt.Sprint(size), func(b *testing.B) {
			var module strings.Builder
			module.WriteString("enum Payload { Present { a: u8, b: u8, c: u8 } }\nmod tests { use super::Payload;\n")
			for i := range size {
				fmt.Fprintf(&module, "#[test] fn check_%d() { let _ = Payload::Present { a: 1, b: 2, c: 3 }; }\n", i)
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
		})
	}
}
