package languages

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestRsExtractor_WrittenConstAndStaticReceiver(t *testing.T) {
	src := []byte(`struct Rect { width: u16 }
impl Rect { fn right(&self) -> u16 { self.width } }
const RECT: Rect = Rect { width: 10 };
static STATIC_RECT: Rect = Rect { width: 20 };
fn by_const() -> u16 { RECT.right() }
fn by_static() -> u16 { STATIC_RECT.right() }
`)
	result, err := NewRustExtractor().Extract("main.rs", src)
	require.NoError(t, err)
	for _, caller := range []string{"by_const", "by_static"} {
		got, found := recvTypeForMethod(result.Edges, "main.rs::"+caller, "right")
		require.True(t, found, caller)
		assert.Equal(t, "Rect", got, caller)
	}
}

func TestRsExtractor_ModuleConstReceiverScopes(t *testing.T) {
	src := []byte(`
struct Rect {}
struct Other {}
impl Rect { fn root(&self) {} fn hidden(&self) {} }
impl Other { fn child(&self) {} fn hidden(&self) {} }
const OBJ: Rect = Rect {};
fn top() { OBJ.root(); }
mod nested {
    use super::Other;
    const OBJ: Other = Other {};
    fn inner() { OBJ.child(); }
}
mod unrelated {
    fn no_binding() { OBJ.hidden(); }
}
fn local_const() {
    const OBJ: Other = Other {};
    OBJ.hidden();
}
#[cfg(feature = "a")]
const CONDITIONAL: Rect = Rect {};
#[cfg(not(feature = "a"))]
const CONDITIONAL: Other = Other {};
fn conditional() { CONDITIONAL.hidden(); }
`)
	result, err := NewRustExtractor().Extract("main.rs", src)
	require.NoError(t, err)
	for _, tc := range []struct {
		method string
		want   string
	}{{"root", "Rect"}, {"child", "Other"}, {"hidden", ""}} {
		found := 0
		for _, edge := range result.Edges {
			if edge.To != "unresolved::*."+tc.method {
				continue
			}
			found++
			got, _ := edge.Meta["receiver_type"].(string)
			assert.Equal(t, tc.want, got, edge.From)
		}
		assert.Positive(t, found, tc.method)
	}
}

func TestRsExtractor_ModuleConstReceiverBlockImports(t *testing.T) {
	src := []byte(`
struct Original;
struct Imported;
impl Original { fn right(&self) {} }
impl Imported { fn right(&self) {} }
const RECT: Original = Original;
mod other {
    pub const DIFFERENT: super::Imported = super::Imported;
    pub const RECT: super::Imported = super::Imported;
}
fn alias() { use self::other::DIFFERENT as RECT; RECT.right(); }
fn later() { RECT.right(); use self::other::DIFFERENT as RECT; }
fn grouped() { use self::other::{DIFFERENT as RECT}; RECT.right(); }
fn direct() { use self::other::RECT; RECT.right(); }
fn glob() { use self::other::*; RECT.right(); }
fn unrelated() { use self::other::DIFFERENT; RECT.right(); }
fn normal() { RECT.right(); }
fn nested_scope() {
    { use self::other::RECT; RECT.right(); }
    RECT.right();
}
fn inactive() {
    #[cfg(any())]
    use self::other::RECT;
    RECT.right();
}
`)
	result, err := NewRustExtractor().Extract("main.rs", src)
	require.NoError(t, err)
	for _, tc := range []struct {
		caller string
		want   string
	}{{"alias", ""}, {"later", ""}, {"grouped", ""}, {"direct", ""}, {"glob", ""},
		{"unrelated", "Original"}, {"normal", "Original"}, {"inactive", "Original"}} {
		got, found := recvTypeForMethod(result.Edges, "main.rs::"+tc.caller, "right")
		require.True(t, found, tc.caller)
		assert.Equal(t, tc.want, got, tc.caller)
	}
	var nested []string
	for _, edge := range result.Edges {
		if edge.From == "main.rs::nested_scope" && edge.To == "unresolved::*.right" {
			typ, _ := edge.Meta["receiver_type"].(string)
			nested = append(nested, typ)
		}
	}
	assert.Equal(t, []string{"", "Original"}, nested)
}
