package languages

import (
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
)

func TestScanCppBlocks(t *testing.T) {
	for _, tc := range []struct{ name, src, full, visible string }{
		{"nested", "namespace a { namespace b { X } }", "a::b", "a::b"},
		{"after a nested one", "namespace a { namespace b {} X }", "a", "a"},
		{"inline", "namespace a::b { inline namespace v1 { X } }", "a::b::v1", "a::b"},
		{"anonymous", "namespace a { namespace { X } }", "a", "a"},
		{"attribute and macro", "namespace [[deprecated]] a ABI_TAG { X }", "a", "a"},
		{"alias and using", "namespace a { namespace c = b; using namespace d; { X } }", "a", "a"},
		{"literals", "namespace a { char c = '}', d = L'}'; int i = 1'000; auto s = \"}\", r = R\"(})\"; /* } */ X }", "a", "a"},
		{"branches", "namespace a {\n#if A\nvoid f() {\n#elif B\nvoid g() {\n#if C\n#endif\n#else\nvoid h() {\n#endif\n}\nX }", "a", "a"},
		{"unpaired braces", "namespace a { BEGIN } X }", "", ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			full, visible := scanCppBlocks([]byte(tc.src)).namespaceAt(uint32(strings.Index(tc.src, "X")))
			assert.Equal(t, tc.full, full)
			assert.Equal(t, tc.visible, visible)
		})
	}
}

func TestCppScopesBefore(t *testing.T) {
	for src, want := range map[string][]string{
		"CHECK(throw fmt::name":                   {"fmt"},
		"API std::string name":                    nil,
		"return a::Holder<b::c<int>>\n    ::name": {"a", "Holder"},
		"x = ::a::name":                           {"a"},
	} {
		assert.Equal(t, want, cppScopesBefore([]byte(src), strings.Index(src, "name")), src)
	}
}
