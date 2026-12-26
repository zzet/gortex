package languages

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// change.verify reads rust_trait_has_default to tell a required trait
// method (every implementor must provide it) from a default-provided one
// (implementors inherit the body). Both emissions of a trait method —
// signature-only and with a body — must stamp the flag.
func TestRsExtractor_TraitMethodDefaultStamp(t *testing.T) {
	src := []byte(`pub trait Store {
    fn get(&self, id: u64) -> String;
    fn label(&self) -> String { String::new() }
}
`)
	e := NewRustExtractor()
	result, err := e.Extract("store.rs", src)
	require.NoError(t, err)
	if result.Tree != nil {
		defer result.Tree.Close()
	}

	required := nodeByID(result.Nodes, "store.rs::Store.get")
	require.NotNil(t, required, "signature method node")
	assert.Equal(t, false, required.Meta["rust_trait_has_default"])

	def := nodeByID(result.Nodes, "store.rs::Store.label")
	require.NotNil(t, def, "default method node")
	assert.Equal(t, true, def.Meta["rust_trait_has_default"])
}
