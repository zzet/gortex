//go:build !gortex_indexer_sharded || gortex_indexer_shard2

package indexer

import (
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/zzet/gortex/internal/graph"
)

// A call on a receiver whose type is written down reaches the method of that type,
// also if the type declares the method more than once. A class next to the caller
// that has a method of the same name does not take the call.
func TestCallReachesOverloadedMethodOfReceiverType(t *testing.T) {
	for _, tc := range []struct {
		name  string
		files map[string]string
		want  map[string]string // caller to target
	}{
		{"java", map[string]string{
			"lib/CharRange.java": "package org.acme;\n\npublic class CharRange {\n    public boolean contains(char c) { return true; }\n    public boolean contains(CharRange r) { return true; }\n}\n",
			"app/Utils.java":     "package org.acme;\n\npublic class Utils {\n    public static boolean contains(int[] a) { return false; }\n}\n",
			"app/Use.java":       "package org.acme;\n\npublic class Use {\n    boolean typed() {\n        CharRange r = new CharRange();\n        return r.contains('x');\n    }\n}\n",
		}, map[string]string{"app/Use.java::Use.typed": "lib/CharRange.java::CharRange.contains"}},
		{"java, two types of the name", map[string]string{
			"org/one/Range.java": "package org.one;\n\npublic class Range {\n    public boolean contains(char c) { return true; }\n    public boolean contains(int c) { return true; }\n}\n",
			"org/two/Range.java": "package org.two;\n\npublic class Range {\n    public boolean contains(char c) { return true; }\n    public boolean contains(int c) { return true; }\n}\n",
			"app/Utils.java":     "package app;\n\npublic class Utils {\n    public static boolean contains(int[] a) { return false; }\n}\n",
			"app/Use.java":       "package app;\n\nimport org.two.Range;\n\npublic class Use {\n    boolean typed() {\n        Range r = new Range();\n        return r.contains('x');\n    }\n}\n",
		}, map[string]string{"app/Use.java::Use.typed": "org/two/Range.java::Range.contains"}},
		{"csharp", map[string]string{
			"lib/CharRange.cs": "namespace Lib;\n\npublic class CharRange {\n    public bool Contains(char c) { return true; }\n    public bool Contains(CharRange r) { return true; }\n    public bool Contains(char a, char b) { return true; }\n}\n",
			"app/Utils.cs":     "namespace App;\n\npublic class Utils {\n    public bool Contains(char c) { return false; }\n    public bool Contains(char a, char b) { return false; }\n}\n",
			"app/Use.cs":       "using Lib;\n\nnamespace App;\n\npublic class Use {\n    bool One() { CharRange r = new CharRange(); return r.Contains('x'); }\n    bool Two() { CharRange r = new CharRange(); return r.Contains('x', 'y'); }\n}\n",
		}, map[string]string{"app/Use.cs::Use.One": "lib/CharRange.cs::CharRange.Contains", "app/Use.cs::Use.Two": "lib/CharRange.cs::CharRange.Contains_L6"}},
		{"kotlin", map[string]string{
			"lib/CharRange.kt": "package lib\n\nclass CharSpan {\n    fun has(c: Char): Boolean = true\n    fun has(r: CharSpan): Boolean = true\n}\n",
			"app/Utils.kt":     "package app\n\nclass Utils {\n    fun has(a: Int): Boolean = false\n}\n",
			"app/Use.kt":       "package app\n\nimport lib.CharSpan\n\nclass Use {\n    fun typed(r: CharSpan): Boolean { return r.has('x') }\n}\n",
		}, map[string]string{"app/Use.kt::Use.typed": "lib/CharRange.kt::CharSpan.has"}},
		{"python", map[string]string{
			"lib/__init__.py": "", "app/__init__.py": "",
			"lib/session.py": "from typing import overload\n\n\nclass Session:\n    @overload\n    def query(self, a: int) -> int: ...\n\n    @overload\n    def query(self, a: str) -> str: ...\n\n    def query(self, a):\n        return a\n",
			"app/scoped.py":  "class ScopedSession:\n    def query(self, a):\n        return a\n",
			"app/use.py":     "from lib.session import Session\n\n\ndef typed(s: Session):\n    return s.query(1)\n",
		}, map[string]string{"app/use.py::typed": "lib/session.py::Session.query"}},
		{"go", map[string]string{
			"go.mod":             "module example.org/m\n\ngo 1.22\n",
			"lib/lib.go":         "package lib\n\ntype Span struct{}\n",
			"lib/has_linux.go":   "package lib\n\nfunc (s *Span) Has(c int) bool { return true }\n",
			"lib/has_windows.go": "package lib\n\nfunc (s *Span) Has(c int) bool { return true }\n",
			"app/utils.go":       "package app\n\ntype Utils struct{}\n\nfunc (u *Utils) Has(c int) bool { return false }\n",
			"app/use.go":         "package app\n\nimport \"example.org/m/lib\"\n\nfunc Typed(s *lib.Span) bool { return s.Has(1) }\n",
		}, map[string]string{"app/use.go::Typed": "lib/has_linux.go::Span.Has"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			for name, body := range tc.files {
				writeFileMk(t, filepath.Join(dir, name), body)
			}
			idx, _ := newSQLiteIndexer(t)
			_, err := idx.Index(dir)
			require.NoError(t, err)
			for from, want := range tc.want {
				var got []string
				for _, e := range idx.Graph().GetOutEdges(from) {
					if e.Kind == graph.EdgeCalls && !strings.HasSuffix(e.To, ".<init>") {
						got = append(got, e.To)
						if !strings.Contains(want, "_L") { // the number of arguments has not decided
							assert.Equal(t, graph.ResolutionFirstOverload, e.Meta["resolution"], from)
						}
					}
				}
				assert.Equal(t, []string{want}, got, from)
			}
		})
	}
}
