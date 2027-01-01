//go:build !gortex_indexer_sharded || gortex_indexer_shard2

package indexer

import (
	"os"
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

const cppArrayHeader = `class Array {
 public:
  int size() const { return 0; }
};
`

func writeCppFiles(t *testing.T, dir string, files map[string]string) {
	t.Helper()
	for name, body := range files {
		path := filepath.Join(dir, name)
		require.NoError(t, os.MkdirAll(filepath.Dir(path), 0o755))
		require.NoError(t, os.WriteFile(path, []byte(body), 0o644))
	}
}

func indexCppFiles(t *testing.T, files map[string]string) (*graph.Graph, *Indexer, string) {
	t.Helper()
	dir := t.TempDir()
	writeCppFiles(t, dir, files)
	reg := parser.NewRegistry()
	languages.RegisterAll(reg)
	g := graph.New()
	idx := New(g, reg, config.Default().Index, zap.NewNop())
	_, err := idx.Index(dir)
	require.NoError(t, err)
	return g, idx, dir
}

// cppCallsFrom lists the targets of the calls in caller, by line.
func cppCallsFrom(g *graph.Graph, caller string) map[int]*graph.Edge {
	calls := map[int]*graph.Edge{}
	for _, e := range g.GetOutEdges(caller) {
		if e.Kind == graph.EdgeCalls {
			calls[e.Line] = e
		}
	}
	return calls
}

func TestCppBareCallEndsInTheCallersClass(t *testing.T) {
	const key = `class Key {
 public:
  int size() const { return 32; }
  int sign() const;
};
`
	const sign = `#include "key.h"

int Key::sign() const { return size(); }
`
	for _, tc := range []struct {
		name  string
		files map[string]string
		want  string
	}{
		{
			name:  "own class in a header",
			files: map[string]string{"array.h": cppArrayHeader, "key.h": key, "key.cc": sign},
			want:  "key.h::Key.size",
		},
		{
			name: "own class in a namespace",
			files: map[string]string{
				"array.h": "namespace crypto {\n" + cppArrayHeader + "}\n",
				"key.h":   "namespace crypto {\n" + key + "}\n",
				"key.cc":  "#include \"key.h\"\n\nint crypto::Key::sign() const { return size(); }\n",
			},
			want: "key.h::Key.size",
		},
		{
			name: "own class in a namespace the file uses",
			files: map[string]string{
				"array.h": cppArrayHeader,
				"key.h":   "namespace crypto {\n" + key + "}\n",
				"key.cc":  "#include \"key.h\"\n\nusing namespace crypto;\nint Key::sign() const { return size(); }\n",
			},
			want: "key.h::Key.size",
		},
		{
			name: "own class in another folder",
			files: map[string]string{
				"src/array.h":   cppArrayHeader,
				"include/key.h": key,
				"src/key.cc":    "#include \"../include/key.h\"\n\nint Key::sign() const { return size(); }\n",
			},
			want: "include/key.h::Key.size",
		},
		{
			name: "free function of the same name",
			files: map[string]string{
				"key.h":  key,
				"key.cc": "#include \"key.h\"\n\nint size() { return 1; }\n\nint Key::sign() const { return size(); }\n",
			},
			want: "key.h::Key.size",
		},
		{
			name: "free function, the class has no such method",
			files: map[string]string{
				"key.h":  "class Key {\n public:\n  int sign() const;\n};\n",
				"key.cc": "#include \"key.h\"\n\nint size() { return 1; }\n\nint Key::sign() const { return size(); }\n",
			},
			want: "key.cc::size",
		},
		{
			name: "base class",
			files: map[string]string{
				"array.h": cppArrayHeader,
				"base.h":  "class Base {\n public:\n  int size() const { return 32; }\n};\n",
				"key.h":   "#include \"base.h\"\n\nclass Key : public Base {\n public:\n  int sign() const;\n};\n",
				"key.cc":  sign,
			},
			want: "base.h::Base.size",
		},
		{
			name: "second base class, through a struct and a template",
			files: map[string]string{
				"array.h": cppArrayHeader,
				"base.h":  "template <typename T>\nclass Base {\n public:\n  int size() const { return 32; }\n};\nstruct Middle : Base<int> {\n  int depth;\n};\nclass Other {\n  int depth;\n};\n",
				"key.h":   "#include \"base.h\"\n\nclass Key : public Other, private Middle {\n public:\n  int sign() const;\n};\n",
				"key.cc":  sign,
			},
			want: "base.h::Base.size",
		},
		{
			name: "class of the same name in another source file",
			files: map[string]string{
				"key.h":       key,
				"key.cc":      sign,
				"key_test.cc": "class Key { public: int size() const { return 1; } };\n",
			},
			want: "key.h::Key.size",
		},
		{
			name: "class of the same name in an unrelated folder",
			files: map[string]string{
				"a/base.h":  "class Base {\n public:\n  int size() const { return 32; }\n};\n",
				"a/key.h":   "#include \"base.h\"\n\nclass Key : public Base {\n public:\n  int sign() const;\n};\n",
				"a/key.cc":  sign,
				"b/key.h":   "class Key {\n public:\n  int size() const { return 1; }\n};\n",
				"b/other.h": "class Key;\n",
			},
			want: "a/base.h::Base.size",
		},
		{
			name: "default argument in the declaration",
			files: map[string]string{
				"include/array.h": cppArrayHeader,
				"include/key.h":   "class Key {\n public:\n  int size(int unit = 8) const;\n  int sign() const { return size(); }\n};\n",
				"src/key.cc":      "#include \"../include/key.h\"\n\nint Key::size(int unit) const { return 256 / unit; }\n",
			},
			want: "src/key.cc::Key.size",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			g, _, _ := indexCppFiles(t, tc.files)
			for _, n := range g.AllNodes() {
				if n.Name != "sign" {
					continue
				}
				for _, call := range cppCallsFrom(g, n.ID) {
					assert.Equal(t, tc.want, call.To)
					assert.Equal(t, graph.OriginASTResolved, call.Origin)
				}
				return
			}
			t.Fatal("Key::sign is not indexed")
		})
	}
}

// Two overloads of the caller's class, and nothing tells which one is meant: the
// link stays in the class, and open.
func TestCppBareCallToAnOpenOverloadStaysInTheCallersClass(t *testing.T) {
	g, _, _ := indexCppFiles(t, map[string]string{
		"array.h": "class Array {\n public:\n  int size(int unit) const { return unit; }\n};\n",
		"key.h": `class Key {
 public:
  int size(int unit) const { return 256 / unit; }
  int size(char unit) const { return unit; }
  int sign(int unit) const { return size(unit); }
};
`,
	})
	call := cppCallsFrom(g, "key.h::Key.sign")[5]
	require.NotNil(t, call)
	assert.Contains(t, []string{"key.h::Key.size", "key.h::Key.size_L4"}, call.To)
	assert.Empty(t, call.Origin)
}

// A call with something in front does not look in the caller's class, not even
// after a save that puts it next to a bare call of the same name.
func TestCppBareCallAfterSavesMatchesAFreshIndex(t *testing.T) {
	const key = "class Key {\n public:\n  int size() const { return 32; }\n  int sign(const Key& other) const;\n};\n"
	source := func(body string) string {
		return "#include \"key.h\"\n\nint size() { return 1; }\n\nint Key::sign(const Key& other) const {\n" + body + "}\n"
	}
	files := map[string]string{"array.h": cppArrayHeader, "key.h": key, "key.cc": source("  return size();\n")}
	g, idx, dir := indexCppFiles(t, files)
	require.Equal(t, "key.h::Key.size", cppCallsFrom(g, "key.cc::Key.sign")[6].To)

	for _, save := range []struct {
		name, file, body string
		want             map[int]string
	}{
		{
			"a qualified call joins", "key.cc", source("  int all = size();\n  return all + ::size();\n"),
			map[int]string{6: "key.h::Key.size", 7: "key.cc::size"},
		},
		{
			"the bare call becomes qualified", "key.cc", source("  int all = ::size();\n  return all;\n"),
			map[int]string{6: "key.cc::size"},
		},
		{
			"the qualified call becomes bare", "key.cc", source("  int all = size();\n  return all;\n"),
			map[int]string{6: "key.h::Key.size"},
		},
		{
			"the header moves the method", "key.h", "// A key.\n" + key,
			map[int]string{6: "key.h::Key.size"},
		},
		{
			"the class loses the method", "key.h", "class Key {\n public:\n  int sign(const Key& other) const;\n};\n",
			map[int]string{6: "key.cc::size"},
		},
	} {
		files[save.file] = save.body
		writeCppFiles(t, dir, map[string]string{save.file: save.body})
		require.NoError(t, idx.IndexFile(filepath.Join(dir, save.file)))
		fresh, _, _ := indexCppFiles(t, files)
		saved, whole := cppCallsFrom(g, "key.cc::Key.sign"), cppCallsFrom(fresh, "key.cc::Key.sign")
		require.Len(t, whole, len(save.want), save.name)
		require.Len(t, saved, len(save.want), save.name)
		for line, want := range save.want {
			assert.Equal(t, want, whole[line].To, "%s: line %d of a fresh index", save.name, line)
			assert.Equal(t, want, saved[line].To, "%s: line %d after the save", save.name, line)
			assert.Equal(t, whole[line].Origin, saved[line].Origin, "%s: line %d", save.name, line)
		}
	}
}
