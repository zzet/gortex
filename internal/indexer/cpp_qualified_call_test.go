//go:build !gortex_indexer_sharded || gortex_indexer_shard2

package indexer

import (
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap"

	"github.com/zzet/gortex/internal/config"
	"github.com/zzet/gortex/internal/graph"
	"github.com/zzet/gortex/internal/parser"
	"github.com/zzet/gortex/internal/parser/languages"
)

const (
	cppWidthClass = `class WidthFormatter {
 public:
  int format(int width) { return width; }
  int begin() { return 0; }
};
`
	cppWidgetHeader  = "class Widget {\n public:\n  static int create() { return 1; }\n};\n"
	cppFactoryHeader = "class Factory {\n public:\n  static int create() { return 2; }\n};\n"
)

// cppEarlyClosed returns a header with a function count in fmt::ns, which the
// syntax tree puts in fmt.
func cppEarlyClosed(ns string) string {
	return "namespace fmt {\nnamespace " + ns + " {\nint first() {\n#ifdef SMALL\n  }\n#else\n  return 1; }\n#endif\nint count(int) { return 1; }\n}\n}\n"
}

func TestCppQualifiedCallEndsInWhatStandsInFront(t *testing.T) {
	const nothing = "nothing"
	for _, tc := range []struct {
		name  string
		files map[string]string // run in main.cc makes one call
		want  string
		open  bool
	}{
		{
			name: "namespace",
			files: map[string]string{
				"format.h":      "namespace fmt {\ninline int format(const char* text) { return text != nullptr; }\n}\n",
				"test/width.cc": cppWidthClass,
				"test/main.cc":  "#include \"../format.h\"\n\nint run() { return fmt::format(\"{}\"); }\n",
			},
			want: "format.h::format",
		},
		{
			name: "namespace outside the project",
			files: map[string]string{
				"test/width.cc": cppWidthClass,
				"test/main.cc":  "#include <iterator>\n\nint run(int (&numbers)[3]) { return *std::begin(numbers); }\n",
			},
			want: nothing,
		},
		{
			name: "nested namespace",
			files: map[string]string{
				"a.h":     "namespace a {\nint c() { return 0; }\nnamespace b {\nint c() { return 1; }\n}\n}\n",
				"main.cc": "#include \"a.h\"\n\nint run() { return a::b::c(); }\n",
			},
			want: "a.h::c_L4",
		},
		{
			name: "from inside the outer namespace",
			files: map[string]string{
				"a.h":     "namespace b {\nint c() { return 0; }\n}\nnamespace a::b {\nint c() { return 1; }\n}\n",
				"main.cc": "#include \"a.h\"\n\nnamespace a {\nint run() { return b::c(); }\n}\n",
			},
			want: "a.h::c_L5",
		},
		{
			name: "global namespace",
			files: map[string]string{
				"a.h":     "namespace b {\nint c() { return 0; }\n}\nnamespace a::b {\nint c() { return 1; }\n}\n",
				"main.cc": "#include \"a.h\"\n\nnamespace a {\nint run() { return ::b::c(); }\n}\n",
			},
			want: "a.h::c",
		},
		{
			name: "namespace opened by using",
			files: map[string]string{
				"a.h":     "namespace x::b {\nint c() { return 0; }\n}\nnamespace a::b {\nint c() { return 1; }\n}\n",
				"main.cc": "#include \"a.h\"\n\nusing namespace a;\nint run() { return b::c(); }\n",
			},
			want: "a.h::c_L5",
		},
		{
			name: "namespace opened by using in another function",
			files: map[string]string{
				"a.h":     "namespace a::b {\nint c() { return 1; }\n}\n",
				"main.cc": "#include \"a.h\"\n\nvoid other() { using namespace a; }\nint run() { return b::c(); }\n",
			},
			want: "a.h::c",
			open: true,
		},
		{
			name: "inline namespace",
			files: map[string]string{
				"format.h":   "namespace fmt {\ninline namespace v11 {\nint format(int) { return 1; }\n}\n}\n",
				"detail.h":   "namespace fmt::detail {\nint format(int) { return 2; }\n}\n",
				"main.cc":    "#include \"detail.h\"\n#include \"format.h\"\n\nint run() { return fmt::format(1); }\n",
				"formats.cc": cppWidthClass,
			},
			want: "format.h::format",
		},
		{
			name: "namespace opened by a macro",
			files: map[string]string{
				"format.h": "#define FMT_BEGIN_NAMESPACE namespace fmt {\n#define FMT_END_NAMESPACE }\nFMT_BEGIN_NAMESPACE\nint format(const char* text) { return text != nullptr; }\nFMT_END_NAMESPACE\n",
				"width.cc": cppWidthClass,
				"main.cc":  "#include \"format.h\"\n\nint run() { return fmt::format(\"{}\"); }\n",
			},
			want: "format.h::format",
			open: true,
		},
		{
			name: "namespace opened by a macro, from another folder",
			files: map[string]string{
				"include/fmt/format.h": "#define FMT_BEGIN_NAMESPACE namespace fmt {\n#define FMT_END_NAMESPACE }\nFMT_BEGIN_NAMESPACE\nint format(const char* text) { return text != nullptr; }\nFMT_END_NAMESPACE\n",
				"test/other.cc":        "int format(double) { return 0; }\n",
				"test/main.cc":         "#include <fmt/format.h>\n\nint run() { return fmt::format(\"{}\"); }\n",
			},
			want: "include/fmt/format.h::format",
		},
		{
			name: "namespace opened by a macro, in a source file in another folder",
			files: map[string]string{
				"include/fmt/os.h": "#define FMT_BEGIN_NAMESPACE namespace fmt {\n#define FMT_END_NAMESPACE }\nFMT_BEGIN_NAMESPACE\nint pagesize();\nFMT_END_NAMESPACE\n",
				"src/os.cc":        "#include \"../include/fmt/os.h\"\nFMT_BEGIN_NAMESPACE\nint pagesize() { return 4096; }\nFMT_END_NAMESPACE\n",
				"test/main.cc":     "#include \"../include/fmt/os.h\"\n\nint run() { return fmt::pagesize(); }\n",
			},
			want: "src/os.cc::pagesize",
		},
		{
			name: "function in an unrelated folder",
			files: map[string]string{
				"text/split.h": "#pragma once\nint split(const char* text) { return text != nullptr; }\n",
				"app/main.cc":  "#include <boost/algorithm/string.hpp>\n\nint run() { return boost::split(\"a b\"); }\n",
			},
			want: nothing,
		},
		{
			name: "constructor defined outside its class",
			files: map[string]string{
				"pipe.h":  "#pragma once\nnamespace fmt {\nclass pipe {\npublic:\n  pipe();\n};\n}\n",
				"pipe.cc": "#include \"pipe.h\"\nnamespace fmt {\npipe::pipe() {}\n}\n",
				"main.cc": "#include \"pipe.h\"\n\nvoid run() { auto p = fmt::pipe(); }\n",
			},
			want: "pipe.cc::pipe",
		},
		{
			name: "std is not a macro's namespace",
			files: map[string]string{
				"math.h":  "#pragma once\ntemplate <typename T>\nT max(T a, T b) { return a < b ? b : a; }\n",
				"main.cc": "#include \"math.h\"\n\nint run() { return std::max(1, 2); }\n",
			},
			want: nothing,
		},
		{
			name: "namespace alias",
			files: map[string]string{
				"files.h": "namespace app::files {\nint size() { return 1; }\n}\n",
				"array.h": cppArrayHeader,
				"main.cc": "#include \"files.h\"\n\nnamespace fs = app::files;\nint run() { return fs::size(); }\n",
			},
			want: "files.h::size",
		},
		{
			name: "alias of a namespace outside the project",
			files: map[string]string{
				"array.h": cppArrayHeader,
				"main.cc": "#include <filesystem>\n\nnamespace fs = std::filesystem;\nint run() { return fs::size(\"a\"); }\n",
			},
			want: nothing,
		},
		{
			name: "alias that starts at the global namespace",
			files: map[string]string{
				"size.h":  "#pragma once\nint size(const char* path) { return path != nullptr; }\n",
				"main.cc": "#include <filesystem>\n#include \"size.h\"\n\nnamespace fs = ::std::filesystem;\nint run() { return fs::size(\"a\"); }\n",
			},
			want: nothing,
		},
		{
			name: "alias in another function",
			files: map[string]string{
				"factory.h": cppFactoryHeader, "widget.h": cppWidgetHeader,
				"main.cc": "#include \"factory.h\"\n#include \"widget.h\"\n\nvoid other() { using Factory = Widget; }\nint run() { return Factory::create(); }\n",
			},
			want: "factory.h::Factory.create",
		},
		{
			name: "alias in the class of a method defined outside",
			files: map[string]string{
				"factory.h": cppFactoryHeader, "widget.h": cppWidgetHeader,
				"main.cc": "#include \"widget.h\"\n\nclass Panel {\n  using Base = Widget;\n  int run();\n};\nint Panel::run() { return Base::create(); }\n",
			},
			want: "widget.h::Widget.create",
		},
		{
			name: "template parameter",
			files: map[string]string{
				"factory.h": cppFactoryHeader,
				"main.cc":   "#include \"factory.h\"\n\nint create() { return 0; }\ntemplate <typename T>\nint run() { return T::create(); }\n",
			},
			want: nothing,
		},
		{
			name: "decltype",
			files: map[string]string{
				"main.cc": "int create() { return 0; }\ntemplate <typename T>\nint run(T value) { return decltype(value)::create(); }\n",
			},
			want: nothing,
		},
		{
			name: "class",
			files: map[string]string{
				"factory.h": cppFactoryHeader, "widget.h": cppWidgetHeader,
				"main.cc": "#include \"widget.h\"\n\nint run() { return Widget::create(); }\n",
			},
			want: "widget.h::Widget.create",
		},
		{
			name: "class in a namespace",
			files: map[string]string{
				"factory.h": cppFactoryHeader, "widget.h": "namespace ui {\n" + cppWidgetHeader + "}\n",
				"main.cc": "#include \"widget.h\"\n\nint run() { return ui::Widget::create(); }\n",
			},
			want: "widget.h::Widget.create",
		},
		{
			name: "global class",
			files: map[string]string{
				"widget.h": cppWidgetHeader + "namespace ui {\n" + cppWidgetHeader + "}\n",
				"main.cc":  "#include \"widget.h\"\n\nnamespace ui {\nint run() { return ::Widget::create(); }\n}\n",
			},
			want: "widget.h::Widget.create",
		},
		{
			name: "nested class",
			files: map[string]string{
				"factory.h": cppFactoryHeader,
				"outer.h":   "class Outer {\n public:\n  class Inner {\n   public:\n    static int create() { return 1; }\n  };\n};\n",
				"main.cc":   "#include \"outer.h\"\n\nint run() { return Outer::Inner::create(); }\n",
			},
			want: "outer.h::Inner.create",
		},
		{
			name: "class template",
			files: map[string]string{
				"factory.h": cppFactoryHeader, "widget.h": "template <typename T>\n" + cppWidgetHeader,
				"main.cc": "#include \"widget.h\"\n\nint run() { return Widget<int>::create(); }\n",
			},
			want: "widget.h::Widget.create",
		},
		{
			name: "derived class",
			files: map[string]string{
				"factory.h": cppFactoryHeader, "widget.h": cppWidgetHeader,
				"button.h": "#include \"widget.h\"\n\nclass Button : public Widget {\n public:\n  int depth;\n};\n",
				"main.cc":  "#include \"button.h\"\n\nint run() { return Button::create(); }\n",
			},
			want: "widget.h::Widget.create",
		},
		{
			name: "class alias",
			files: map[string]string{
				"factory.h": cppFactoryHeader, "widget.h": cppWidgetHeader,
				"main.cc": "#include \"widget.h\"\n\nint run() {\n  using Base = Widget;\n  return Base::create();\n}\nint other() {\n  using Base = Factory;\n  return 0;\n}\n",
			},
			want: "widget.h::Widget.create",
		},
		{
			name: "typedef",
			files: map[string]string{
				"factory.h": cppFactoryHeader, "widget.h": "template <typename T>\n" + cppWidgetHeader,
				"main.cc": "#include \"widget.h\"\n\ntypedef Widget<int> IntWidget;\nint run() { return IntWidget::create(); }\n",
			},
			want: "widget.h::Widget.create",
		},
		{
			name: "alias in an unnamed namespace",
			files: map[string]string{
				"factory.h": cppFactoryHeader, "widget.h": cppWidgetHeader,
				"main.cc": "#include \"widget.h\"\n\nnamespace {\nusing Base = Widget;\n}\nint run() { return Base::create(); }\n",
			},
			want: "widget.h::Widget.create",
		},
		{
			name: "alias in an inline namespace",
			files: map[string]string{
				"factory.h": cppFactoryHeader, "widget.h": cppWidgetHeader,
				"main.cc": "#include \"widget.h\"\n\ninline namespace v1 {\nusing Base = Widget;\n}\nint run() { return Base::create(); }\n",
			},
			want: "widget.h::Widget.create",
		},
		{
			name: "alias in an earlier block of the namespace",
			files: map[string]string{
				"factory.h": cppFactoryHeader, "widget.h": cppWidgetHeader,
				"main.cc": "#include \"widget.h\"\n\nnamespace ui {\nnamespace {\nusing Base = Widget;\n}\n}\nnamespace ui::detail {\nint run() { return Base::create(); }\n}\n",
			},
			want: "widget.h::Widget.create",
		},
		{
			name: "alias in a later block of the namespace",
			files: map[string]string{
				"factory.h": cppFactoryHeader, "widget.h": cppWidgetHeader,
				"main.cc": "#include \"widget.h\"\n\nnamespace ui {\nint run() { return Base::create(); }\n}\nnamespace ui {\nusing Base = Widget;\n}\n",
			},
			want: nothing,
		},
		{
			name: "alias in another namespace",
			files: map[string]string{
				"factory.h": cppFactoryHeader, "widget.h": cppWidgetHeader,
				"main.cc": "#include \"widget.h\"\n\nnamespace ui {\nusing Base = Widget;\n}\nnamespace app {\nint run() { return Base::create(); }\n}\n",
			},
			want: nothing,
		},
		{
			name: "alias of the inner namespace before that of the outer one",
			files: map[string]string{
				"factory.h": cppFactoryHeader, "widget.h": cppWidgetHeader,
				"main.cc": "#include \"factory.h\"\n#include \"widget.h\"\n\nnamespace ui::detail {\nusing Base = Widget;\n}\nnamespace ui {\nusing Base = Factory;\n}\nnamespace ui::detail {\nint run() { return Base::create(); }\n}\n",
			},
			want: "widget.h::Widget.create",
		},
		{
			name: "class further in than an alias",
			files: map[string]string{
				"factory.h": cppFactoryHeader,
				"main.cc":   "#include \"factory.h\"\n\nusing Widget = Factory;\nnamespace ui {\n" + cppWidgetHeader + "int run() { return Widget::create(); }\n}\n",
			},
			want: "main.cc::Widget.create",
		},
		{
			name: "alias further in than a class",
			files: map[string]string{
				"factory.h": cppFactoryHeader, "widget.h": cppWidgetHeader,
				"main.cc": "#include \"widget.h\"\n\nclass Base {};\nvoid other() {}\nnamespace {\nnamespace ui {\nusing Base = Widget;\nint run() { return Base::create(); }\n}\n}\n",
			},
			want: "widget.h::Widget.create",
		},
		{
			name: "using namespace in an earlier block",
			files: map[string]string{
				"ui.h":    "namespace ui::detail {\nint size() { return 1; }\n}\n",
				"other.h": "namespace other::detail {\nint size() { return 2; }\n}\n",
				"main.cc": "#include \"ui.h\"\n\nnamespace app {\nusing namespace ui;\n}\nnamespace app {\nint run() { return detail::size(); }\n}\n",
			},
			want: "ui.h::size",
		},
		{
			name: "class without such a method",
			files: map[string]string{
				"factory.h": cppFactoryHeader,
				"main.cc":   "class Widget : public Base {\n  int depth;\n};\nint create() { return 0; }\nint run() { return Widget::create(); }\n",
			},
			want: nothing,
		},
		{
			name: "constructor",
			files: map[string]string{
				"buffer.h": "namespace fmt {\nclass Buffer {\n public:\n  Buffer(int size) {}\n};\n}\n",
				"main.cc":  "#include \"buffer.h\"\n\nvoid use(fmt::Buffer);\nint run() { use(fmt::Buffer(1)); return 0; }\n",
			},
			want: "buffer.h::Buffer.Buffer",
		},
		{
			name: "after a class the parser reads too far",
			files: map[string]string{
				"digits.h": "namespace fmt::detail {\nstruct padding {\n  int size;\n  int fill(int width) {\n#ifdef SMALL\n    if (width > size) {\n#else\n    if (width >= size) {\n#endif\n      size = width;\n    }\n    return size;\n  }\n};\nint count(int) { return 1; }\n}\n",
				"main.cc":  "#include \"digits.h\"\n\nnamespace fmt {\nint run() { return detail::count(1); }\n}\n",
			},
			want: "digits.h::count",
		},
		{
			name: "after a namespace the parser closes too early",
			files: map[string]string{
				"digits.h": cppEarlyClosed("detail"),
				"main.cc":  "#include \"digits.h\"\n\nnamespace fmt {\nint run() { return detail::count(1); }\n}\n",
			},
			want: "digits.h::count",
		},
		{
			name: "defined behind an export macro",
			files: map[string]string{
				"os.h":    "namespace os {\nEXPORT std::string to_text(int name) { return {}; }\n}\n",
				"main.cc": "#include \"os.h\"\n\nvoid run() { os::to_text(1); }\n",
			},
			want: "os.h::to_text",
		},
		{
			name: "specialization of a class template",
			files: map[string]string{
				"format.h": "template <typename T> struct formatter;\nint do_format(int);\n",
				"time.h":   "template <typename T> struct formatter<tm, T> {\n  template <typename C> int do_format(C) { return 1; }\n};\n",
				"main.cc":  "#include \"format.h\"\n#include \"time.h\"\n\nint run() { return formatter<tm, char>::do_format(1); }\n",
			},
			want: "time.h::do_format",
			open: true,
		},
		{
			name: "method of a class with a lower-case name",
			files: map[string]string{
				"registry.h":  "BEGIN_NAMESPACE\nnamespace details {\nclass registry {\n public:\n  static int instance();\n};\n}\nEND_NAMESPACE\n",
				"registry.cc": "#include \"registry.h\"\n\nint registry::instance() { return 1; }\n",
				"main.cc":     "#include \"registry.h\"\n\nint run() { return details::registry::instance(); }\n",
			},
			want: "registry.cc::instance",
			open: true,
		},
		{
			name: "header that an included one includes",
			files: map[string]string{
				"lib/mock/all.h":      "#include \"mock/matchers.h\"\n",
				"lib/mock/matchers.h": "BEGIN_TESTING\nint Contains(int value) { return value; }\nEND_TESTING\n",
				"test/main.cc":        "#include \"mock/all.h\"\n\nint run() { return testing::Contains(1); }\n",
			},
			want: "lib/mock/matchers.h::Contains",
			open: true,
		},
		{
			name: "member of a specialization in the file of the call",
			files: map[string]string{
				"scan.h":  "namespace fmt {\ntemplate <typename T> struct scanner;\ntemplate <typename T> int scan(const char* input, const char* format) { return 1; }\n}\n",
				"main.cc": "#include \"scan.h\"\n\nnamespace fmt {\ntemplate <> struct scanner<num> {\n  template <typename C> int scan(num& n, C& context) const { return 2; }\n};\n}\n\nint run() { return fmt::scan<num>(\"1\", \"{}\"); }\n",
			},
			want: "scan.h::scan",
		},
		{
			name: "overload with a default argument in its declaration",
			files: map[string]string{
				"base.h":  "namespace detail {\nvoid write_to(buffer& out, int value, locale where = {});\n}\n",
				"wide.h":  "namespace detail {\ntemplate <typename C> void write_to(wide<C>& out, int value, locale where = {}) {}\n}\n",
				"main.cc": "#include \"base.h\"\n#include \"wide.h\"\n\nvoid run(buffer& out) { detail::write_to(out, 1); }\n\nnamespace detail {\nvoid write_to(buffer& out, int value, locale where) {}\n}\n",
			},
			want: "main.cc::write_to",
			open: true,
		},
		{
			name: "wrapper with the name of the function it calls",
			files: map[string]string{
				"include/fmt/core.h": "BEGIN_NAMESPACE\nnamespace detail {\nint run(int value) { return value; }\n}\nEND_NAMESPACE\n",
				"test/main.cc":       "#include \"fmt/core.h\"\n\nint run(int value) { return fmt::detail::run(value); }\n",
			},
			want: "include/fmt/core.h::run",
		},
		{
			name: "wrapper of a function outside the project",
			files: map[string]string{
				"main.cc": "#include \"fmt/core.h\"\n\nint print(int value) { return fmt::print(value); }\nint run() { return fmt::print(1); }\n",
			},
			want: "main.cc::print",
			open: true,
		},
		{
			name: "specialization in the file of the call and one defined outside its class",
			files: map[string]string{
				"time.h":  "template <typename T> struct formatter<tm, T> {\n  template <typename C> int format(C) { return 1; }\n  template <typename C> int run(C) { return formatter<tm, T>::format(1); }\n};\n",
				"test.cc": "#include \"time.h\"\n\ntemplate <> int fmt::formatter<point>::format(int) { return 2; }\n",
			},
			want: "time.h::format",
			open: true,
		},
		{
			name: "function in another namespace read off the braces",
			files: map[string]string{
				"digits.h": "namespace detail {\nint first() {\n#ifdef SMALL\n  }\n#else\n  return 1; }\n#endif\nint count(int) { return 1; }\n}\n",
				"main.cc":  "#include \"digits.h\"\n\nint run() { return boost::count(1); }\n",
			},
			want: nothing,
		},
		{
			name: "leading :: in code the parser misreads",
			files: map[string]string{
				"digits.h": "namespace a {\nint count(int) { return 1; }\n}\nnamespace b::a {\nint count(int) { return 2; }\n}\n",
				"main.cc":  "#include \"digits.h\"\n\nnamespace b {\nint run() { CHECK(throw ::a::count(1), int); return 0; }\n}\n",
			},
			want: "digits.h::count",
		},
		{
			name: "own header with the name of another one",
			files: map[string]string{
				"lib/mock/util.h": "BEGIN_TESTING\nint Contains(int value) { return value; }\nEND_TESTING\n",
				"own/util.h":      "int other();\n",
				"test/main.cc":    "#include \"util.h\"\n\nint run() { return testing::Contains(1); }\n",
			},
			want: nothing,
		},
		{
			name: "header that nothing includes",
			files: map[string]string{
				"lib/mock/all.h":      "#include <vector>\n",
				"lib/mock/matchers.h": "BEGIN_TESTING\nint Contains(int value) { return value; }\nEND_TESTING\n",
				"test/main.cc":        "#include \"mock/all.h\"\n\nint run() { return testing::Contains(1); }\n",
			},
			want: nothing,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			g, _, _ := indexCppFiles(t, tc.files)
			found := nothing
			for _, n := range g.AllNodes() {
				if n.Name != "run" {
					continue
				}
				for _, call := range cppCallsFrom(g, n.ID) {
					if graph.IsUnresolvedTarget(call.To) || g.GetNode(call.To) == nil {
						continue
					}
					found = call.To
					assert.Equal(t, tc.open, call.Origin == "")
				}
			}
			assert.Equal(t, tc.want, found)
		})
	}
}

func TestCppQualifiedCallAfterSavesMatchesAFreshIndex(t *testing.T) {
	source := func(call string) string {
		return "#include \"a.h\"\n#include \"b.h\"\n\nint run() { return " + call + "; }\n"
	}
	header := func(ns string) string { return "namespace " + ns + " {\nint size() { return 1; }\n}\n" }
	files := map[string]string{"a.h": header("a"), "b.h": header("b"), "main.cc": source("a::size()")}
	g, idx, dir := indexCppFiles(t, files)
	require.Equal(t, "a.h::size", cppCallsFrom(g, "main.cc::run")[4].To)

	for _, save := range []struct{ file, body, want string }{
		{"main.cc", source("b::size()"), "b.h::size"},
		{"b.h", "// Sizes.\n" + header("b"), "b.h::size"},
		{"b.h", header("c"), "unresolved::size"},
		{"b.h", header("b"), "b.h::size"},
	} {
		files[save.file] = save.body
		writeCppFiles(t, dir, map[string]string{save.file: save.body})
		require.NoError(t, idx.IndexFile(filepath.Join(dir, save.file)))
		fresh, _, _ := indexCppFiles(t, files)
		assert.Equal(t, save.want, cppCallsFrom(fresh, "main.cc::run")[4].To, "fresh index")
		assert.Equal(t, save.want, cppCallsFrom(g, "main.cc::run")[4].To, "after the save")
	}
}

func TestCppQualifiedCallFollowsUsingNamespaceAfterASave(t *testing.T) {
	source := func(using string) string {
		return "#include \"sizes.h\"\n\n" + using + "\nint run() { return detail::size(); }\n"
	}
	files := map[string]string{
		"sizes.h": "namespace a::detail {\nint size() { return 1; }\n}\nnamespace b::detail {\nint size() { return 2; }\n}\n",
		"main.cc": source("using namespace a;"),
	}
	g, idx, dir := indexCppFiles(t, files)
	require.Equal(t, "sizes.h::size", cppCallsFrom(g, "main.cc::run")[4].To)

	for _, save := range []struct {
		using, want string
		open        bool
	}{
		{"using namespace b;", "sizes.h::size_L5", false},
		{"using namespace a;", "sizes.h::size", false},
		{"", "sizes.h::size", true},
	} {
		files["main.cc"] = source(save.using)
		writeCppFiles(t, dir, map[string]string{"main.cc": files["main.cc"]})
		require.NoError(t, idx.IndexFile(filepath.Join(dir, "main.cc")))
		fresh, _, _ := indexCppFiles(t, files)
		for when, store := range map[string]*graph.Graph{"fresh index": fresh, "after the save": g} {
			call := cppCallsFrom(store, "main.cc::run")[4]
			assert.Equal(t, save.want, call.To, when)
			assert.Equal(t, save.open, call.Origin == "", when)
		}
	}
}

func TestCppQualifiedCallFollowsANamespaceReadOffTheBraces(t *testing.T) {
	files := map[string]string{
		"digits.h": cppEarlyClosed("detail"),
		"main.cc":  "#include \"digits.h\"\n\nint run() { return fmt::detail::count(1); }\n",
	}
	g, idx, dir := indexCppFiles(t, files)
	target := func(g *graph.Graph) string {
		calls := cppCallsFrom(g, "main.cc::run")
		require.Len(t, calls, 1)
		return calls[3].To
	}
	require.Equal(t, "digits.h::count", target(g))

	for _, save := range []struct{ ns, want string }{
		{"other", "unresolved::count"},
		{"detail", "digits.h::count"},
	} {
		files["digits.h"] = cppEarlyClosed(save.ns)
		writeCppFiles(t, dir, map[string]string{"digits.h": files["digits.h"]})
		require.NoError(t, idx.IndexFile(filepath.Join(dir, "digits.h")))
		fresh, _, _ := indexCppFiles(t, files)
		assert.Equal(t, save.want, target(fresh), "fresh index")
		assert.Equal(t, save.want, target(g), "after the save")
	}
}

func TestCppQualifiedCallInARepositoryNamedLikeTheNamespace(t *testing.T) {
	dir := t.TempDir()
	writeCppFiles(t, dir, map[string]string{
		"include/fmt/core.h": "BEGIN_NAMESPACE\nint count(int value) { return value; }\nEND_NAMESPACE\n",
		"test/main.cc":       "#include \"fmt/core.h\"\n\nint count(int value) { return 0; }\nint run() { return fmt::count(1); }\nint page() { return fmt::pagesize(); }\n",
		"src/os.cc":          "#include \"fmt/core.h\"\nBEGIN_NAMESPACE\nint pagesize() { return 4096; }\nEND_NAMESPACE\n",
	})
	reg := parser.NewRegistry()
	languages.RegisterAll(reg)
	g := graph.New()
	idx := New(g, reg, config.Default().Index, zap.NewNop())
	idx.SetRepoPrefix("fmt")
	_, err := idx.Index(dir)
	require.NoError(t, err)
	assert.Equal(t, "fmt/include/fmt/core.h::count", cppCallsFrom(g, "fmt/test/main.cc::run")[4].To)
	page := cppCallsFrom(g, "fmt/test/main.cc::page")[5]
	assert.Equal(t, "fmt/src/os.cc::pagesize", page.To)
	assert.Equal(t, graph.OriginASTResolved, page.Origin)
}
