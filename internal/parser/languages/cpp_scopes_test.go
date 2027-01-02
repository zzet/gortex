package languages

import (
	"math/rand/v2"
	"sort"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/zzet/gortex/internal/graph"
)

// cppPadding is a struct that the parser closes too late: it reads MACRO as the
// type of a field, and then loses braces of the constructor's body.
const cppPadding = `struct Padding {
  unsigned size;
  int own() { return 1; }
  MACRO Padding(int digits, unsigned prefix, const Specs& specs)
      : size((prefix >> 24) + cast(digits)), rest(0) {
    if (specs.align() == align::numeric) {
      auto width = cast(specs.width);
      if (width > size) {
        size = width;
      }
    }
  }
};
`

// cppOwners extracts src and lists its functions and methods as
// "<kind> <name after the file>", and its member_of edges with those to the
// type Later. Only a method's bare call may look in the caller's type first.
func cppOwners(t *testing.T, src string) (funcs, links []string) {
	t.Helper()
	res, err := NewCppExtractor().Extract("p.h", []byte(src))
	require.NoError(t, err)
	nodes := cppNodeByID(res)
	for _, n := range res.Nodes {
		if n.Kind == graph.KindFunction || n.Kind == graph.KindMethod {
			owner, _ := n.Meta["receiver"].(string)
			assert.Equal(t, n.Kind == graph.KindMethod, owner != "", n.ID)
			funcs = append(funcs, string(n.Kind)+" "+strings.TrimPrefix(n.ID, "p.h::"))
		}
	}
	for _, e := range res.Edges {
		switch e.Kind {
		case graph.EdgeMemberOf:
			require.NotNil(t, nodes[e.To], "%s belongs to a type without a node", e.From)
			links = append(links, strings.ReplaceAll(e.From+" in "+e.To, "p.h::", ""))
		case graph.EdgeTypedAs:
			if e.To == "unresolved::Later" {
				links = append(links, strings.TrimPrefix(e.From, "p.h::")+" uses Later")
			}
		case graph.EdgeCalls:
			if e.To == "unresolved::scale" {
				bare := e.Meta["scope_kind"] == "unqualified"
				assert.Equal(t, nodes[e.From].Kind == graph.KindMethod, bare, "call in %s", e.From)
			}
		}
	}
	sort.Strings(funcs)
	sort.Strings(links)
	return funcs, links
}

// The braces in the text decide which type a function belongs to when the
// parser closed a type too late.
func TestCppExtractor_FunctionAfterTypeThatParserLeavesOpen(t *testing.T) {
	const after = `Later variable;
int digits(int n) { return scale(n); }
template <typename Out>
MACRO INLINE auto write(Out out, const Specs& specs) -> Out {
  switch (specs.type()) {
  default: break;
  }
  return pad(out, specs, [=](It<Out> it) {
    return copy(it);
  });
}
template <typename Out>
MACRO INLINE auto write_two(Out out, const Specs& specs) -> Out {
  return write(out, specs);
}
}
`
	free := []string{"function digits", "function write", "function write_two", "method Padding.own"}
	own := []string{"Padding.own in Padding"}
	for _, tc := range []struct {
		name, src    string
		funcs, links []string
	}{
		{"free functions after a struct", "namespace ns {\n" + cppPadding + after, free, own},
		{"free functions after a class", "namespace ns {\n" + strings.Replace(cppPadding, "struct", "class", 1) + after, free, own},
		{
			"branches that open the same brace",
			"namespace ns {\n" + strings.Replace(cppPadding, "      if (width > size) {\n",
				"#if A\n      if (width > size) {\n#else\n      if (width) {\n#endif\n", 1) + after,
			free, own,
		},
		{
			"member of a type after it",
			"namespace ns {\n" + cppPadding + "class Point { int x; };\ntemplate <typename T> int Point::norm(T n) { return n; }\n" + after,
			[]string{"function digits", "function write", "function write_two", "method Padding.own", "method Point.norm"},
			[]string{"Padding.own in Padding", "Point.norm in Point"},
		},
		{
			"braces in literals and comments",
			"namespace ns {\n" + strings.Replace(cppPadding, "return 1;",
				"/* { */ return f('{', L'{', \"{\", R\"x({ )\" {)x\", 1'000); // {\n", 1) + after,
			free, own,
		},
		{
			"quotes and comment openers in comments and preprocessor lines",
			"namespace ns {\n" + strings.Replace(cppPadding, "  int own()",
				"  // it's a \" and a {\n#if OLD\n#error \"don't use {\n#endif\n#define GLOB \"src/*.h\" // or lib/*.h\n  int own()", 1) + after,
			free, own,
		},
		{
			"in extern C, which opens and closes within an #ifdef",
			"#ifdef __cplusplus\nextern \"C\" {\n#endif\nnamespace ns {\n" + cppPadding + after + "#ifdef __cplusplus\n}\n#endif\n",
			free, own,
		},
		{
			"line continued with CRLF after an open quote",
			strings.ReplaceAll("namespace ns {\n"+strings.Replace(cppPadding, "  int own()", "#define LIMIT 1'000 \\\n  + f(x) }\n  int own()", 1)+after, "\n", "\r\n"),
			free, own,
		},
		{
			"head of the type in both branches",
			"namespace ns {\n" + strings.Replace(cppPadding, "struct Padding {\n", "#if A\nstruct Padding : Base {\n#else\nstruct Padding {\n#endif\n", 1) + after,
			free, own,
		},
		{
			"member of the type around it", `namespace ns {
class Outer {
  template <typename T> struct Padding : Node<> {
    T value;
    template <typename Arg>
    MACRO Padding(const Arg& arg) : value(arg) {}
    template <typename Char>
    MACRO Padding(const View<Char>& arg)
        : value(arg.data(), arg.size()) {}
  };
  Node<> head;

 public:
  template <typename T, typename Arg> auto push(const Arg& arg) -> const T& {
    return scale(arg);
  }
};
}
`,
			[]string{"method Outer.push", "method Padding.value"},
			[]string{"Outer.push in Outer", "Padding.value in Padding"},
		},
		{
			// The parser loses the head of Outer, so there is no node to belong to.
			"member of a type without a node", `class Outer {
struct Padding {
  int own() { return 1; }
  MACRO_DEFAULTED(Padding)
};
  Q_IMPLICIT Outer(int n) : Base(n) {}
  int size() { return scale(3); }
};
int after() { return 1; }
`,
			[]string{"function after", "method Outer.Outer", "method Outer.size", "method Padding.own"},
			[]string{"Padding.own in Padding"},
		},
		{
			// The two branches open a different number of braces.
			"no clear end", "namespace ns {\n" + strings.Replace(cppPadding, "      if (width > size) {\n",
				"#if A\n      if (width > size) {\n#else\n      if (width) { if (size) {\n#endif\n", 1) + after,
			[]string{"method Padding.digits", "method Padding.own", "method Padding.write", "method Padding.write_two"},
			[]string{"Padding uses Later", "Padding.digits in Padding", "Padding.own in Padding", "Padding.write in Padding", "Padding.write_two in Padding"},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			funcs, links := cppOwners(t, tc.src)
			assert.Equal(t, tc.funcs, funcs)
			assert.Equal(t, tc.links, links)
		})
	}
}

// Every #if keeps a copy of the open scopes, so nesting has a limit.
func TestReadCppScopesGivesUpOnEndlessNesting(t *testing.T) {
	assert.Len(t, readCppScopes([]byte(strings.Repeat("{\n#if A\n", 500))), 500)
	assert.Nil(t, readCppScopes([]byte(strings.Repeat("{\n#if A\n", 5000))))
	assert.Nil(t, readCppScopes([]byte(strings.Repeat("{\n", 900)+strings.Repeat("#if A\n", 5000))))
}

// Branches that close a brace and open another must not make two scopes refer
// to each other, or looking up where a scope ends never comes back.
func TestCppScopesReferOnlyBackwards(t *testing.T) {
	body := strings.TrimSuffix(strings.TrimPrefix(cppPadding, "struct Padding {\n"), "};\n")
	src := "namespace n {\nstruct Padding {\n" + body + "#if X\n#else\n#if B\n}; struct C {\n#else\n#endif\n#endif\n" +
		body + "};\nint later() { return 2; }\n}\n"
	done := make(chan error, 1)
	go func() {
		_, err := NewCppExtractor().Extract("p.h", []byte(src))
		done <- err
	}()
	select {
	case err := <-done:
		require.NoError(t, err)
	case <-time.After(20 * time.Second):
		t.Fatal("the extractor does not come back")
	}

	parts := []string{"#if A\n", "#if A\n", "#elif B\n", "#else\n", "#endif\n", "#endif\n", "struct S {\n", "{\n", "}\n", "}; struct C {\n", "int f();\n"}
	random := rand.New(rand.NewPCG(1, 2))
	for range 5000 {
		var text strings.Builder
		for range 5 + random.IntN(60) {
			text.WriteString(parts[random.IntN(len(parts))])
		}
		src := []byte(text.String())
		scopes := cppScopes{src: src, scopes: readCppScopes(src)}
		for i, scope := range scopes.scopes {
			require.LessOrEqual(t, scope.same, i, "scope %d of\n%s", i, src)
		}
		for at := 0; at < len(src); at += 7 {
			scopes.typeAround(at)
		}
	}
}

func TestCppTypeOfHead(t *testing.T) {
	for head, want := range map[string]string{
		"struct Point ": "Point",
		"template <typename T, bool B = (1 > 0)>\nclass MYLIB_EXPORT List final : public Base<T> ": "List",
		"template <class T> struct Flags<T, sizeof(int)> : Storage<T> ":                            "Flags",
		"Q_OBJECT\npublic:\n  struct alignas(8) [[nodiscard]] Point // class Other\n":              "Point",
		"\n#define DECLARE class Other\nunion Value ":                                              "Value",
		"\n#define DECLARE class Other\nnamespace ns ":                                             "",
		"typedef struct ":                     "",
		"enum class Color : int ":             "",
		"struct Point origin(int x) const ":   "",
		"struct Point *origin() ":             "",
		"struct Point points[] = ":            "",
		"void move(struct Point p) ":          "",
		"template <class T> void f(T value) ": "",
		`extern "C" `:                         "",
	} {
		assert.Equal(t, want, cppTypeOfHead([]byte(head)), head)
	}
}

func TestCppScopesNamespaceAt(t *testing.T) {
	for _, tc := range []struct{ name, src, full, visible string }{
		{"nested", "namespace a { namespace b { X } }", "a::b", "a::b"},
		{"after a nested one", "namespace a { namespace b {} X }", "a", "a"},
		{"inline", "namespace a::b { inline namespace v1 { X } }", "a::b::v1", "a::b"},
		{"anonymous", "namespace a { namespace { X } }", "a", "a"},
		{"attribute and macro", "namespace [[deprecated]] a ABI_TAG { X }", "a", "a"},
		{"alias and using", "namespace a { namespace c = b; using namespace d; { X } }", "a", "a"},
		{"literals", "namespace a { char c = '}', d = L'}'; int i = 1'000; auto s = \"}\", r = R\"(})\"; /* } */ X }", "a", "a"},
		{"branches", "namespace a {\n#if A\nvoid f() {\n#elif B\nvoid g() {\n#if C\n#endif\n#else\nvoid h() {\n#endif\n}\nX }", "a", "a"},
		{"function closed in both branches", "namespace a { namespace b {\nvoid f() {\n#if A\n}\n#else\n}\n#endif\nX } }", "a::b", "a::b"},
		{"namespace closed in one branch", "namespace a { namespace b {\n#if A\n}\n#endif\nX }", "", ""},
		{"brace too many", "namespace a { BEGIN } X }", "", ""},
		{"brace missing", "namespace a { namespace b { X }", "", ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			full, visible := (&cppScopes{src: []byte(tc.src)}).namespaceAt(strings.Index(tc.src, "X"))
			assert.Equal(t, tc.full, full)
			assert.Equal(t, tc.visible, visible)
		})
	}
}

func TestCppScopesBefore(t *testing.T) {
	for _, tc := range []struct {
		src    string
		want   []string
		global bool
	}{
		{"CHECK(throw fmt::name", []string{"fmt"}, false},
		{"API std::string name", nil, false},
		{"return a::Holder<b::c<int>>\n    ::name", []string{"a", "Holder"}, false},
		{"x = ::a::name", []string{"a"}, true},
		{"CHECK(throw ::fmt::name", []string{"fmt"}, true},
		{"::a::name", []string{"a"}, true},
	} {
		scopes, global := cppScopesBefore([]byte(tc.src), strings.Index(tc.src, "name"))
		assert.Equal(t, tc.want, scopes, tc.src)
		assert.Equal(t, tc.global, global, tc.src)
	}
}
