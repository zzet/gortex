package entrypoints

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// The harness attribute list lives in graph.RustHarnessKind; the
// entry-point pass delegates to it, so every Cargo-discovered test or
// benchmark attribute — not just the handful once spelled out here —
// stamps the same entry-point kind the test-coverage consumers read.
func TestDetectRust_DelegatesHarnessAttributes(t *testing.T) {
	byID := detectRustFor(t, "src/lib.rs", `
#[sqlx::test(migrations = "./schema")]
async fn round_trip() {}

#[wasm_bindgen_test]
fn browser_works() {}

#[divan::bench(args = [1, 2])]
fn measure(n: u32) -> u32 { n + 1 }

#[quickcheck]
fn prop_quick(n: u32) -> bool { true }

#[proptest]
fn prop_gen(n: u32) -> bool { true }

fn helper() {}
`)
	for id, kind := range map[string]string{
		"src/lib.rs::round_trip":    "rust:test",
		"src/lib.rs::browser_works": "rust:test",
		"src/lib.rs::measure":       "rust:bench",
		"src/lib.rs::prop_quick":    "rust:test",
		"src/lib.rs::prop_gen":      "rust:test",
	} {
		n := byID[id]
		require.NotNil(t, n, id)
		assert.Equal(t, true, n.Meta[MetaEntryPoint], id)
		assert.Equal(t, kind, n.Meta[MetaEntryKind], id)
	}
	assert.NotEqual(t, true, byID["src/lib.rs::helper"].Meta[MetaEntryPoint],
		"a plain helper is not a harness root")
}
