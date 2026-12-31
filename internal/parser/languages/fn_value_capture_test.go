package languages

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/zzet/gortex/internal/parser"
)

// TestFnValueCallbackCapture is part of the C3 named set: a function passed by
// bare name as a value (a call argument, an assignment RHS) is captured as a
// callback candidate, while the same function when actually called is not — so
// the resolver gate can later bind only the genuine function-as-value uses.
func TestFnValueCallbackCapture(t *testing.T) {
	src := []byte("package p\n\n" +
		"func handler() {}\n" +
		"func other() {}\n" +
		"func helper() {}\n\n" +
		"func setup() {\n" +
		"\tregister(handler)\n" +
		"\tcb := other\n" +
		"\t_ = cb\n" +
		"\thelper()\n" +
		"}\n")
	res, err := NewGoExtractor().Extract("s.go", src)
	assert.NoError(t, err)

	candidates := map[string]bool{}
	for _, e := range res.Edges {
		if e.Meta == nil {
			continue
		}
		if v, _ := e.Meta["via"].(string); v != "callback_candidate" {
			continue
		}
		if name, _ := e.Meta["fn_value_name"].(string); name != "" {
			candidates[name] = true
			assert.Equal(t, "s.go::setup", e.From, "candidate must be attributed to the enclosing function")
		}
	}
	assert.True(t, candidates["handler"], "handler passed as a call arg should be a callback candidate")
	assert.True(t, candidates["other"], "other assigned to a variable should be a callback candidate")
	assert.False(t, candidates["helper"], "helper() is called, not passed as a value — not a candidate")
}

// A name that stands for something else where it is used is no use of the function
// of that name.
func TestFnValueCaptureLeavesOutOtherMeanings(t *testing.T) {
	lines := func(t *testing.T, extractor parser.Extractor, path, src, name string) (lines []int) {
		res, err := extractor.Extract(path, []byte(src))
		require.NoError(t, err)
		for _, e := range res.Edges {
			if e.Meta["via"] == "callback_candidate" && e.Meta["fn_value_name"] == name {
				lines = append(lines, e.Line)
			}
		}
		return lines
	}
	const group = "class Group:\n    def cb(self): pass\n    def cb(self, f): pass\n\n" // lines 1 to 4
	for _, tc := range []struct {
		name, src string
		want      []int
	}{
		{"parameter", "def use(cb: 'T', other=1):\n    x = cb.a\n    y = cb.b\n", nil},
		{"parameter with a default", "def use(cb=None, *args):\n    run(cb)\n", nil},
		{"the default itself", "def cb(): pass\ndef use(cb=cb):\n    run(cb)\n", []int{6}},
		{"parameter of the function around", "def use(cb):\n    def inner():\n        run(cb)\n    run(inner)\n", nil},
		{"parameter of a lambda", "def cb(): pass\ndef use():\n    run(lambda cb: cb.a)\n    run(cb)\n", []int{8}},
		{"variable", "def use():\n    cb = make()\n    run(cb)\n", nil},
		{"variable of another function", "def cb(): pass\ndef other():\n    cb = make()\n\ndef use():\n    run(cb)\n", []int{10}},
		{"loop variable of a comprehension", "def cb(): pass\ndef use():\n    run([cb.a for cb in all], cb)\n", []int{7}},
		{"keyword", "def use(x):\n    run(cb=x)\n", nil},
		{"import", "from other import cb\ndef use():\n    run(cb)\n", nil},
		// The same scope has a function of the name: where it does isn't followed.
		{"function that a branch defines over a parameter", "def use(cb):\n    if not cb:\n        def cb(): pass\n    run(cb)\n", []int{6, 8}},
		{"function over a variable", "def use():\n    cb = None\n    def cb(): pass\n    run(cb)\n", []int{6, 8}},
		{"decorated again", "def cb(): pass\ncb = wrap(cb)\ndef use():\n    run(cb)\n", []int{8}},
		{"member", "def use(cb, x):\n    run(x.cb)\n", []int{6}},
		{"member of a class", "def use():\n    run(Group.cb)\n", []int{6}},
		{"member of the class above", "class Sub(Group):\n    def use(self):\n        run(super().cb)\n", []int{7}},
		{"member at the end of a chain", "class Context:\n    def use(self):\n        run(self.parent.cb)\n", nil},
		{"member of what a call returns", "def use(x):\n    run(x.context().cb)\n", nil},
		{"member read further", "def use(x):\n    ctx = x.context()\n    run(ctx.cb.name)\n    ctx.cb.invoke(ctx)\n", nil},
	} {
		t.Run("python "+tc.name, func(t *testing.T) {
			assert.Equal(t, tc.want, lines(t, NewPythonExtractor(), "a.py", group+tc.src, "cb"))
		})
	}

	const cast = "namespace detail {\ntemplate <typename T> T cast(int x) { return x; }\n}\n" // lines 1 to 3
	for _, tc := range []struct {
		name, src string
		want      []int
	}{
		{"scope of others", "int use() { return std::chrono::cast<int>(1); }\n", nil},
		{"address in a scope of others", "void use() { run(&std::cast); }\n", nil},
		{"scope of others, opened here", "namespace std { template <> struct hash<A> {}; }\nvoid use() { run(std::cast<int>); }\n", nil},
		{"namespace after a macro", "BEGIN\nnamespace inner {\nvoid use() { run(inner::cast<int>); }\n}\nEND\n", []int{6}},
		{"scope of nobody", "void use() { run(other::cast<int>); }\n", nil},
		{"front of the global scope", "void use() { run(::std::cast<int>); }\n", nil},
		{"own namespace", "void use() { run(detail::cast<int>); }\n", []int{4}},
		{"another name of it", "namespace d = detail;\nvoid use() { run(d::cast<int>); }\n", []int{5}},
		{"class declared elsewhere, with its members here", "int T::go() { return 1; }\nint T::cast() { return 1; }\nvoid use() { run(T::cast<int>); }\n", []int{6}},
		{"no scope", "using namespace detail;\nvoid use() { run(cast<int>); }\n", []int{5}},
	} {
		t.Run("c++ "+tc.name, func(t *testing.T) {
			assert.Equal(t, tc.want, lines(t, NewCppExtractor(), "a.cpp", cast+tc.src, "cast"))
		})
	}
}
