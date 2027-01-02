//go:build !gortex_indexer_sharded || gortex_indexer_shard2

package indexer

import (
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/zzet/gortex/internal/graph"
)

const (
	cppReaderHeader = "class Reader {\n public:\n  explicit Reader(int from);\n  int size() { return 1; }\n};\n"
	cppWriterHeader = "class Writer {\n public:\n  explicit Writer(int to);\n  int size() { return 2; }\n};\n"
)

func TestCppCallOnATemporaryEndsInItsClass(t *testing.T) {
	const reader, writer, open = "reader.h::Reader.size", "writer.h::Writer.size", "unresolved::*.size"
	for _, tc := range []struct {
		name  string
		files map[string]string // added to reader.h and writer.h
		code  string            // of main.cc, where run makes the call
		want  string
	}{
		{name: "parentheses", code: "int run() { return Reader(1).size(); }\n", want: reader},
		{name: "braces", code: "int run() { return Writer{1}.size(); }\n", want: writer},
		{name: "in parentheses", code: "int run() { return (Writer(1)).size(); }\n", want: writer},
		{name: "alias", code: "using Input = Reader;\nint run() { return Input(1).size(); }\n", want: reader},
		{
			name:  "derived class",
			files: map[string]string{"file.h": "#include \"reader.h\"\n\nclass File : public Reader {\n public:\n  File();\n};\n"},
			code:  "#include \"file.h\"\nint run() { return File().size(); }\n",
			want:  reader,
		},
		{
			name:  "class template",
			files: map[string]string{"list.h": "template <typename T>\nclass List {\n public:\n  List(T first);\n  int size() { return 3; }\n};\n"},
			code:  "#include \"list.h\"\nint run() { return List<int>(1).size(); }\n",
			want:  "list.h::List.size",
		},
		{
			name:  "class in a namespace",
			files: map[string]string{"io.h": "namespace io {\nclass Buffer {\n public:\n  int size() { return 3; }\n};\n}\n"},
			code:  "#include \"io.h\"\nint run() { return io::Buffer().size(); }\n",
			want:  "io.h::Buffer.size",
		},
		{
			name:  "class in a namespace that a macro opens",
			files: map[string]string{"io/buffer.h": "BEGIN_IO\nint version();\n\nclass Buffer {\n public:\n  int size() { return 3; }\n};\nEND_IO\n"},
			code:  "#include \"io/buffer.h\"\nint run() { return io::Buffer().size(); }\n",
			want:  "io/buffer.h::Buffer.size",
		},
		{name: "class of a library with the same name", code: "int run() { return std::Reader(1).size(); }\n", want: open},
		{
			name:  "class of a library with the name of one that isn't included",
			files: map[string]string{"reader.h": "", "writer.h": "", "lib/reader.h": cppReaderHeader, "other/size.cc": "int size() { return 3; }\n"},
			code:  "int run() { return std::Reader(1).size(); }\n",
			want:  open,
		},
		{name: "macro", code: "#define MAKE(from) Reader(from)\nint run() { return MAKE(1).size(); }\n", want: open},
		{name: "operator->", code: "int run() { return Reader(1)->size(); }\n", want: open},
		{name: "function", code: "Writer open(int to) { return Writer(to); }\nint run() { return open(1).size(); }\n", want: writer},
		{name: "function with the name of a class", code: "Writer Reader(int to) { return Writer(to); }\nint run() { return Reader(1).size(); }\n", want: writer},
		{name: "template parameter", code: "template <typename Reader>\nint run() { return Reader(1).size(); }\n", want: open},
		{name: "variable", code: "int run(Reader& other) { return other.size(); }\n", want: reader},
	} {
		t.Run(tc.name, func(t *testing.T) {
			files := map[string]string{
				"reader.h": cppReaderHeader, "writer.h": cppWriterHeader,
				"main.cc": "#include \"reader.h\"\n#include \"writer.h\"\n" + tc.code,
			}
			for name, body := range tc.files {
				files[name] = body
			}
			g, _, _ := indexCppFiles(t, files)
			var found []string
			for _, e := range g.GetOutEdges("main.cc::run") {
				if e.Kind == graph.EdgeCalls && graph.UnresolvedName(e.To) == "*.size" {
					found = append(found, e.To)
				} else if n := g.GetNode(e.To); e.Kind == graph.EdgeCalls && n != nil && n.Name == "size" {
					found = append(found, e.To)
					assert.Equal(t, graph.OriginASTResolved, e.Origin)
				}
			}
			assert.Equal(t, []string{tc.want}, found)
		})
	}
}

func TestCppCallOnATemporaryAfterSavesMatchesAFreshIndex(t *testing.T) {
	source := func(made string) string {
		return "#include \"reader.h\"\n#include \"writer.h\"\n\nint run() { return " + made + "{}.size(); }\n"
	}
	files := map[string]string{"reader.h": cppReaderHeader, "writer.h": cppWriterHeader, "main.cc": source("Reader")}
	g, idx, dir := indexCppFiles(t, files)
	require.Equal(t, "reader.h::Reader.size", cppCallsFrom(g, "main.cc::run")[4].To)

	for _, save := range []struct{ file, body, want string }{
		{"main.cc", source("Writer"), "writer.h::Writer.size"},
		{"writer.h", "// Writes.\n" + cppWriterHeader, "writer.h::Writer.size"},
		{"main.cc", source("Reader"), "reader.h::Reader.size"},
	} {
		files[save.file] = save.body
		writeCppFiles(t, dir, map[string]string{save.file: save.body})
		require.NoError(t, idx.IndexFile(filepath.Join(dir, save.file)))
		fresh, _, _ := indexCppFiles(t, files)
		assert.Equal(t, save.want, cppCallsFrom(fresh, "main.cc::run")[4].To, "fresh index")
		assert.Equal(t, save.want, cppCallsFrom(g, "main.cc::run")[4].To, "after the save")
	}
}

// Two calls of one name on a line are the same link until they are resolved. A file that a later
// index reads anew is stored before that, as all are after an upgrade (#3640).
func TestCppCallsOfOneNameOnALineAfterALaterIndexMatchAFreshIndex(t *testing.T) {
	const reader, writer = "reader.h::Reader.size", "writer.h::Writer.size"
	for _, tc := range []struct {
		code string
		want []string // of the calls that are resolved
	}{
		{"int run(std::string s, Reader& r) { return s.size() == r.size(); }\n", []string{reader}},
		{"int run(std::string s, Reader& r) { return r.size() == s.size(); }\n", []string{reader}},
		{"int run(Reader& r, Writer* w) { return r.size() == w->size(); }\n", []string{reader, writer}},
		{"int run(Writer* w) { return Reader(1).size() == w->size() + w->size(); }\n", []string{reader, writer}},
		{"int run(Writer* w) { return w->size() + w->size() == Reader(1).size(); }\n", []string{reader, writer}},
		{"int run(Reader& r, Writer& w) { return r.size() + w.size() + r.size() + w.size(); }\n", []string{reader, writer}},
		{"int run(Reader& r, Writer& w) { return open().size() + r.size() + w.size(); }\n", []string{reader, writer}},
		{"int run(Reader& r, Writer& w) { return r.size() + w.size() + open().size(); }\n", []string{reader, writer}},
		{"int size() { return 3; }\nint run(Reader& r) { return size() == r.size(); }\n", []string{"main.cc::size", reader}},
	} {
		t.Run(tc.code, func(t *testing.T) {
			files := map[string]string{"reader.h": cppReaderHeader, "writer.h": cppWriterHeader}
			g, idx, dir := indexCppFiles(t, files)
			files["main.cc"] = "#include \"reader.h\"\n#include \"writer.h\"\n" + tc.code
			writeCppFiles(t, dir, files)
			_, err := idx.IncrementalReindexPaths(dir, []string{"main.cc"})
			require.NoError(t, err)
			fresh, _, _ := indexCppFiles(t, files)
			for name, g := range map[string]*graph.Graph{"fresh index": fresh, "later index": g} {
				var found []string
				for _, e := range g.GetOutEdges("main.cc::run") {
					if e.Kind == graph.EdgeCalls && !graph.IsUnresolvedTarget(e.To) {
						found = append(found, e.To)
					}
				}
				assert.ElementsMatch(t, tc.want, found, name)
			}
		})
	}
}

func TestCppCallOnATemporaryFollowsAnOverrideInAnotherFile(t *testing.T) {
	header := func(members string) string {
		return "#include \"reader.h\"\n\nclass File : public Reader {\n public:\n  File();\n" + members + "};\n"
	}
	files := map[string]string{
		"reader.h": cppReaderHeader, "writer.h": cppWriterHeader, "file.h": header(""),
		"main.cc": "#include \"file.h\"\n#include \"writer.h\"\n\nint run() { return File().size(); }\n",
	}
	g, idx, dir := indexCppFiles(t, files)
	require.Equal(t, "reader.h::Reader.size", cppCallsFrom(g, "main.cc::run")[4].To)

	for _, save := range []struct{ members, want string }{
		{"  int size() { return 3; }\n", "file.h::File.size"},
		{"", "reader.h::Reader.size"},
	} {
		files["file.h"] = header(save.members)
		writeCppFiles(t, dir, map[string]string{"file.h": files["file.h"]})
		require.NoError(t, idx.IndexFile(filepath.Join(dir, "file.h")))
		fresh, _, _ := indexCppFiles(t, files)
		assert.Equal(t, save.want, cppCallsFrom(fresh, "main.cc::run")[4].To, "fresh index")
		assert.Equal(t, save.want, cppCallsFrom(g, "main.cc::run")[4].To, "after the save")
	}
}
