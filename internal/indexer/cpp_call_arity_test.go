//go:build !gortex_indexer_sharded || gortex_indexer_shard2

package indexer

import (
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/zzet/gortex/internal/graph"
)

func TestCppCallEndsInAFunctionThatTakesItsArguments(t *testing.T) {
	const (
		fmtOS = "FMT_BEGIN_NAMESPACE\nclass buffered_file {\n public:\n  buffered_file() {}\n  explicit buffered_file(FILE* f) : file_(f) {}\n" +
			"  buffered_file(cstring_view filename, cstring_view mode);\n\n private:\n  FILE* file_;\n};\nFMT_END_NAMESPACE\n"
		fmtColor = "#include \"format.h\"\nFMT_BEGIN_NAMESPACE\nenum class emphasis { bold };\nclass text_style {\n public:\n  text_style(emphasis em = emphasis()) {}\n};\n" +
			"template <typename... T>\nstd::string format(const text_style& ts, format_string<T...> fmt, T&&... args) {\n  return {};\n}\nFMT_END_NAMESPACE\n"
		fmtFormat = "FMT_BEGIN_NAMESPACE\nint width();\n" +
			"template <typename... T>\nstd::string format(const std::locale& loc, format_string<T...> fmt, T&&... args) {\n  return {};\n}\n" +
			"template <typename... T>\nstd::string format(format_string<T...> fmt, T&&... args) {\n  return {};\n}\nFMT_END_NAMESPACE\n"
	)
	const nothing = "nothing"
	for _, tc := range []struct {
		name  string
		files map[string]string // run in main.cc makes one call
		want  string
	}{
		{
			name: "constructor in a source file",
			files: map[string]string{
				"include/fmt/os.h": fmtOS,
				"src/os.cc":        "#include \"fmt/os.h\"\n\nFMT_BEGIN_NAMESPACE\nbuffered_file::buffered_file(cstring_view filename, cstring_view mode) {}\nFMT_END_NAMESPACE\n",
				"test/main.cc":     "#include \"fmt/os.h\"\n\nvoid run() { fmt::buffered_file(\"/dev/null\", \"w\"); }\n",
			},
			want: "src/os.cc::buffered_file",
		},
		{
			name: "constructor that isn't in the project",
			files: map[string]string{
				"include/fmt/os.h": fmtOS,
				"test/main.cc":     "#include \"fmt/os.h\"\n\nvoid run() { fmt::buffered_file(\"/dev/null\", \"w\"); }\n",
			},
			want: nothing,
		},
		{
			name: "function of a library, and one outside the namespace",
			files: map[string]string{
				"include/net/socket.h": "namespace net {\ninline void send(int fd) {}\n}\n",
				"tools/compat.h":       "inline void send(int fd, const char* buf) {}\n",
				"src/app.cc":           "#include \"../include/net/socket.h\"\n#include \"../tools/compat.h\"\n\nvoid run(int fd, const char* buf) { net::send(fd, buf); }\n",
			},
			want: nothing,
		},
		{
			name: "literal for a class made from const char*",
			files: map[string]string{
				"main.cc": "namespace io {\nclass Path {\n public:\n  Path(const char* p) {}\n};\nvoid open(std::FILE* f) {}\nvoid open(Path p) {}\n}\nvoid run() { io::open(\"a.txt\"); }\n",
			},
			want: "main.cc::open_L7",
		},
		{
			name: "annotated parameters",
			files: map[string]string{
				"main.cc": "void copy(_In_reads_(n) const int* src, size_t n, int* dst) {}\nvoid run(int* from, int* to) { copy(from, 2, to); }\n",
			},
			want: "main.cc::copy",
		},
		{
			name: "class hidden by a macro",
			files: map[string]string{
				"gtest.h": "namespace testing {\nclass GTEST_API_ RE {\n public:\n  RE(const ::std::string& regex) { Init(regex.c_str()); }\n  RE(const char* regex) { Init(regex); }\n" +
					"  static bool FullMatch(const ::std::string& str, const RE& re) {\n    return true;\n  }\n};\n" +
					"class Matcher {\n public:\n  bool run(const std::string& s) const { return RE::FullMatch(s, *regex_); }\n};\n}\n",
				"gtest.cc": "#include \"gtest.h\"\n\nnamespace testing {\nbool RE::FullMatch(const char* str, const RE& re) { return true; }\n}\n",
			},
			want: "gtest.h::FullMatch",
		},
		{
			name: "literal that isn't a style",
			files: map[string]string{
				"fmt/color.h":  fmtColor,
				"fmt/format.h": fmtFormat,
				"main.cc":      "#include \"fmt/color.h\"\n#include \"fmt/format.h\"\n\nauto run(int n) { return fmt::format(\"{} of {}\", n, n); }\n",
			},
			want: "fmt/format.h::format_L7",
		},
		{
			name: "header that isn't included",
			files: map[string]string{
				"fmt/color.h":  fmtColor,
				"fmt/format.h": fmtFormat,
				"main.cc":      "#include \"fmt/format.h\"\n\nauto run(const char* text, int n) { return fmt::format(text, n, n); }\n",
			},
			want: "fmt/format.h::format_L7",
		},
		{
			name: "bare call",
			files: map[string]string{
				"main.cc": "int dup2(int fd) { return fd; }\nint run(int a, int b) { return dup2(a, b); }\n",
			},
			want: nothing,
		},
		{
			name: "method of the caller's class",
			files: map[string]string{
				"main.cc": "class Client {\n public:\n  void close() {}\n  void run(int fd) { close(fd); }\n};\n",
			},
			want: nothing,
		},
		{
			name: "method of another class",
			files: map[string]string{
				"main.cc": "class Stats {\n public:\n  void Add(int n) {}\n};\nclass Table {\n public:\n  void Add(int seq, int type, int key) {}\n};\nvoid run(Table* table) { table->Add(1, 2, 3); }\n",
			},
			want: "main.cc::Table.Add",
		},
		{
			name: "too few arguments, as a definition doesn't repeat the default ones",
			files: map[string]string{
				"log.h":   "namespace log {\nvoid write(const char* text, int level = 0);\n}\n",
				"log.cc":  "#include \"log.h\"\n\nnamespace log {\nvoid write(const char* text, int level) {}\n}\n",
				"main.cc": "#include \"log.h\"\n\nvoid run() { log::write(\"hello\"); }\n",
			},
			want: "log.cc::write",
		},
		{
			name: "constructors that need more arguments",
			files: map[string]string{
				"main.cc": "class Slice {\n public:\n  Slice(const char* d, size_t n) {}\n  Slice(const std::string& s) {}\n};\nvoid run(const std::string& text) { Slice(text); }\n",
			},
			want: "main.cc::Slice.Slice_L4",
		},
		{
			name: "comments and commas inside an argument",
			files: map[string]string{
				"main.cc": "void add(std::pair<int, int> item) {}\nvoid run() { add(/* first */\n    std::pair<int, int>(1, 2) /* last */); }\n",
			},
			want: "main.cc::add",
		},
		{
			name: "pack that may be empty",
			files: map[string]string{
				"main.cc": "void add(int n) {}\ntemplate <typename... T>\nvoid run(int n, T... rest) { add(n, rest...); }\n",
			},
			want: "main.cc::add",
		},
		{
			name: "any number of arguments",
			files: map[string]string{
				"main.cc": "void print(const char* format, ...) {}\nvoid run() { print(\"%d %d\", 1, 2); }\n",
			},
			want: "main.cc::print",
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
					if to := g.GetNode(call.To); to != nil && (to.Kind == graph.KindFunction || to.Kind == graph.KindMethod) {
						found = call.To
					}
				}
			}
			assert.Equal(t, tc.want, found)
		})
	}
}

func TestCppCallFollowsParametersAfterASave(t *testing.T) {
	header := func(params string) string { return "namespace a {\nint size(" + params + ") { return 1; }\n}\n" }
	files := map[string]string{"a.h": header("int n, int m"), "main.cc": "#include \"a.h\"\n\nint run() { return a::size(1, 2); }\n"}
	g, idx, dir := indexCppFiles(t, files)
	require.Equal(t, "a.h::size", cppCallsFrom(g, "main.cc::run")[3].To)

	for _, save := range []struct{ params, want string }{
		{"int n", "unresolved::size"},
		{"int n, int m", "a.h::size"},
		{"", "unresolved::size"},
		{"int n, ...", "a.h::size"},
	} {
		files["a.h"] = header(save.params)
		writeCppFiles(t, dir, map[string]string{"a.h": files["a.h"]})
		require.NoError(t, idx.IndexFile(filepath.Join(dir, "a.h")))
		fresh, _, _ := indexCppFiles(t, files)
		assert.Equal(t, save.want, cppCallsFrom(fresh, "main.cc::run")[3].To, "fresh index with size(%s)", save.params)
		assert.Equal(t, save.want, cppCallsFrom(g, "main.cc::run")[3].To, "after a save with size(%s)", save.params)
	}
}
