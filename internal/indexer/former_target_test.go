//go:build !gortex_indexer_sharded || gortex_indexer_shard1

package indexer

import (
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/zzet/gortex/internal/graph"
	"github.com/zzet/gortex/internal/parser"
	"github.com/zzet/gortex/internal/parser/languages"
	"github.com/zzet/gortex/internal/resolver"
)

// What a save takes out of a file and a later one puts back has its references from
// the files that nobody saved again, and each as it was: a name that is taken back, a
// file saved half finished, a file that was gone.
func TestReferencesGoBackToTheirTarget(t *testing.T) {
	type files = map[string]string
	const (
		rust = "pub struct Rect { w: u16 }\nimpl Rect {\n    pub fn new(w: u16) -> Self {\n        Rect { w }\n    }\n" +
			"    pub fn width(&self) -> u16 {\n        self.w\n    }\n    pub fn grow(self) -> Self {\n        self\n    }\n}\n" +
			"pub fn helper() -> u16 {\n    1\n}\n"
		python = "class Rect:\n    def width(self):\n        return 1\n\n\ndef helper():\n    return 1\n"
		ruby   = "class Rect\n  def source_range\n    1\n  end\nend\n"
		java   = "package shop;\n\npublic class Rect {\n    public int width(int a) { return a; }\n    public int width(String a) { return 1; }\n" +
			"    public static Rect of(int a) { return new Rect(); }\n}\n"
	)
	for _, tc := range []struct {
		name, area, calls, other string // three files; nobody saves the second one
		with                     files
		away                     map[string]string // the first one while something is missing
		language                 parser.Extractor
	}{
		{"rust", "app/src/area.rs", "app/src/calls.rs", "app/src/other.rs", files{
			"app/src/lib.rs": "pub mod area;\npub mod calls;\npub mod other;\n", "app/src/area.rs": rust, "app/src/other.rs": "// nothing yet\n",
			"app/src/calls.rs": "use crate::area::Rect;\npub fn typed(r: Rect) { r.width(); }\npub fn chained() { Rect::new(1).grow().width(); }\n" +
				"pub fn path() { crate::area::helper(); }\npub fn guessed() { build(|r| r.grow()); }\n" +
				"#[cfg(test)]\nmod tests {\n    use super::*;\n    #[test]\n    fn inline() { Rect::new(2).grow(); }\n}\n",
		}, files{
			"a function": strings.ReplaceAll(rust, "helper", "helped"), "a method": strings.ReplaceAll(rust, "fn grow", "fn grown"), "a file": "",
			"a type": strings.ReplaceAll(rust, "Rect", "Area"), "a bracket": strings.Replace(rust, "        Rect { w }\n    }\n", "        Rect { w }\n", 1),
		}, languages.NewRustExtractor()},
		{"python", "app/pkg/area.py", "app/pkg/calls.py", "app/pkg/other.py", files{
			"app/pkg/__init__.py": "", "app/pkg/area.py": python, "app/pkg/other.py": "# nothing yet\n",
			"app/pkg/calls.py": "from pkg.area import Rect, helper\n\n\ndef typed(r: Rect):\n    return r.width()\n\n\ndef plain():\n    return helper()\n\n\ndef made():\n    return Rect().width()\n",
		}, files{
			"a function": strings.ReplaceAll(python, "helper", "helped"), "a method": strings.ReplaceAll(python, "width", "wide"),
			"a type": strings.ReplaceAll(python, "Rect", "Area"), "a file": "",
		}, languages.NewPythonExtractor()},
		{"ruby", "app/lib/node/area.rb", "app/lib/node/calls.rb", "app/lib/node/other.rb", files{
			"app/lib/node/area.rb": ruby, "app/lib/node/other.rb": "# nothing yet\n",
			"app/lib/else/one.rb": strings.ReplaceAll(ruby, "Rect", "One"), "app/lib/else/two.rb": strings.ReplaceAll(ruby, "Rect", "Two"),
			"app/lib/node/calls.rb": "class Calls\n  def run(node)\n    node.source_range\n  end\n\n  def made\n    Rect.new.source_range\n  end\nend\n",
		}, files{
			"a method": strings.ReplaceAll(ruby, "source_range", "range"), "a type": strings.ReplaceAll(ruby, "Rect", "Area"), "a file": "",
		}, languages.NewRubyExtractor()},
		{"java", "app/src/shop/Rect.java", "app/src/shop/Calls.java", "app/src/shop/Other.java", files{
			"app/src/shop/Rect.java": java, "app/src/shop/Other.java": "package shop;\n\npublic class Other {}\n",
			"app/src/shop/Calls.java": "package shop;\n\npublic class Calls {\n    Rect made() { return Rect.of(1); }\n    int typed(Rect r) { return r.width(1) + r.width(\"a\"); }\n}\n",
		}, files{
			"a method": strings.ReplaceAll(java, "of(int", "off(int"), "a type": strings.ReplaceAll(java, "Rect", "Area"), "a file": "",
		}, languages.NewJavaExtractor()},
	} {
		for name, away := range tc.away {
			for _, between := range []string{"nothing", "another file", "a start"} {
				t.Run(tc.name+"/"+name+"/"+between, func(t *testing.T) {
					w := newStartWorkspace(t, tc.with, tc.language)
					save := func(name, body string) {
						path := filepath.Join(w.repos[0].Path, strings.TrimPrefix(name, "app/"))
						bumpMtime(t, path, body)
						_, err := w.mi.IncrementalReindexRepo("app", []string{path})
						require.NoError(t, err)
					}
					links := func() []string {
						var out []string
						for _, e := range w.store.AllEdges() {
							if e.FilePath != tc.calls || !graph.IsResolvableRefEdge(e.Kind) {
								continue
							}
							keys := slices.Sorted(maps.Keys(e.Meta))
							if away == "" {
								// A file that imports the missing one is read again when that is back. Its open
								// calls have the note of a full pass again after the next one, as after any save.
								keys = slices.DeleteFunc(keys, func(key string) bool {
									return key == graph.EdgeMetaResolveTerminal || key == graph.EdgeMetaResolveTerminalReason
								})
							}
							out = append(out, fmt.Sprintf("%d %s %s -> %s %s %s", e.Line, e.Kind, e.From, e.To, e.Origin, keys))
						}
						slices.Sort(out)
						return out
					}
					before := links()
					if away == "" {
						rel := strings.TrimPrefix(tc.area, "app/")
						require.NoError(t, os.Remove(filepath.Join(w.repos[0].Path, rel)))
						_, _, err := w.mi.incrementalEvictRepoRaw("app", rel)
						require.NoError(t, err)
					} else {
						save(tc.area, away)
					}
					require.NotEqual(t, before, links())
					switch between {
					case "another file":
						save(tc.other, tc.with[tc.other]+"\n")
					case "a start":
						w.startAgain(func() {}, nil)
					}
					save(tc.area, tc.with[tc.area])
					require.Equal(t, before, links())
				})
			}
		}
	}
}

// A method and a field of one name share their ID, and the graph has the method. While that
// is half written or has another name, the ID stands for the field. The calls from another
// crate go back to the method, also if the file is saved more than once on the way.
func TestCallsGoBackToAMethodWithTheNameOfAField(t *testing.T) {
	const area = "pub struct Rect { width: u16 }\nimpl Rect {\n    pub fn new(width: u16) -> Self {\n        Rect { width }\n    }\n" +
		"    pub fn width(&self) -> u16 {\n        self.width\n    }\n    pub fn grow(self) -> Self {\n        self\n    }\n}\n"
	bracket := strings.Replace(area, "        Rect { width }\n    }\n", "        Rect { width }\n", 1)
	renamed := strings.Replace(area, "fn width", "fn wide", 1)
	for name, saves := range map[string][]string{
		"a bracket": {bracket, area}, "a bracket, saved twice": {bracket, bracket + "\n", area},
		"another name": {renamed, area}, "another name, back in two saves": {renamed, strings.Replace(area, "        self\n    }\n", "        self\n", 1), area},
	} {
		t.Run(name, func(t *testing.T) {
			w := newStartWorkspace(t, map[string]string{
				"app/shapes/Cargo.toml": "[package]\nname = \"shapes\"\n", "app/shapes/src/lib.rs": "pub mod area;\n", "app/shapes/src/area.rs": area,
				"app/views/Cargo.toml": "[package]\nname = \"views\"\n\n[dependencies]\nshapes = { path = \"../shapes\" }\n", "app/views/src/lib.rs": "pub mod calls;\n",
				"app/views/src/calls.rs": "use shapes::area::Rect;\npub fn typed(r: Rect) { r.width(); }\npub fn chained() { Rect::new(1).grow().width(); }\npub fn short() { Rect::new(1).width(); }\n",
			}, languages.NewRustExtractor(), languages.NewTOMLExtractor())
			calls := func() []string {
				var out []string
				for e := range w.store.EdgesByKind(graph.EdgeCalls) {
					if e.FilePath == "app/views/src/calls.rs" {
						out = append(out, fmt.Sprintf("%d %s %s %s", e.Line, e.To, e.Origin, slices.Sorted(maps.Keys(e.Meta))))
					}
				}
				slices.Sort(out)
				return out
			}
			before := calls()
			for i, body := range saves {
				path := filepath.Join(w.repos[0].Path, "shapes/src/area.rs")
				bumpMtime(t, path, body)
				_, err := w.mi.IncrementalReindexRepo("app", []string{path})
				require.NoError(t, err)
				if i == 0 {
					require.NotEqual(t, before, calls())
				}
			}
			require.Equal(t, before, calls())
		})
	}
}

// A method gets another name for a while, and one other type has a method of its name. By
// that alone, the call would go there and stay. In Java, Kotlin and Scala it does.
func TestCallsDoNotStayWithTheOtherMethodOfTheName(t *testing.T) {
	type files = map[string]string
	for _, tc := range []struct {
		name, one string // the file with the method of the call
		with      files
		language  parser.Extractor
		away      map[string]string // the file while the method is missing, besides under another name
	}{
		{"go", "app/one/one.go", files{
			"app/go.mod": "module app\n\ngo 1.22\n", "app/one/one.go": "package one\n\ntype One struct{}\n\nfunc (o *One) Turn() int { return 1 }\n",
			"app/two/two.go": "package two\n\ntype Two struct{}\n\nfunc (o *Two) Turn() int { return 2 }\n",
			"app/use/use.go": "package use\n\nimport \"app/one\"\n\nfunc Use(x *one.One) int { return x.Turn() }\n",
		}, languages.NewGoExtractor(), nil},
		{"go, two types of one name", "app/one/one.go", files{
			"app/go.mod": "module app\n\ngo 1.22\n", "app/one/one.go": "package one\n\ntype One struct{}\n\nfunc (o *One) Turn() int { return 1 }\n",
			"app/two/two.go": "package two\n\ntype One struct{}\n\nfunc (o *One) Turn() int { return 2 }\n",
			"app/use/use.go": "package use\n\nimport \"app/one\"\n\nfunc Use(x *one.One) int { return x.Turn() }\n",
		}, languages.NewGoExtractor(), map[string]string{
			"half a method": "package one\n\ntype One struct{}\n\nfunc (o *One) Tu\n", "half a type": "package one\n\ntype On\n",
		}},
		{"csharp", "app/one/One.cs", files{
			"app/one/One.cs": "namespace Shop.One;\n\npublic class One {\n    public int Turn() { return 1; }\n}\n",
			"app/two/Two.cs": "namespace Shop.Two;\n\npublic class Two {\n    public int Turn() { return 2; }\n}\n",
			"app/one/Use.cs": "namespace Shop.One;\n\npublic class Use {\n    int Run(One x) { return x.Turn(); }\n}\n",
		}, languages.NewCSharpExtractor(), nil},
		{"csharp, two methods of the name in the type", "app/one/One.cs", files{
			"app/one/One.cs": "namespace Shop.One;\n\npublic class One {\n    public int Turn(int a) { return a; }\n    public int Turn(int a, int b) { return b; }\n}\n",
			"app/two/Two.cs": "namespace Shop.Two;\n\npublic class Two {\n    public int Turn(int a, int b) { return 2; }\n}\n",
			"app/one/Use.cs": "namespace Shop.One;\n\npublic class Use {\n    int Run(One x) { return x.Turn(1, 2); }\n}\n",
		}, languages.NewCSharpExtractor(), nil},
		{"php", "app/one/One.php", files{
			"app/one/One.php": "<?php\nnamespace App\\One;\n\nclass One {\n    public function Turn() { return 1; }\n}\n",
			"app/two/Two.php": "<?php\nnamespace App\\Two;\n\nclass Two {\n    public function Turn() { return 2; }\n}\n",
			"app/one/Use.php": "<?php\nnamespace App\\One;\n\nclass Caller {\n    public function run(One $x) { return $x->Turn(); }\n}\n",
		}, languages.NewPHPExtractor(), nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			w := newStartWorkspace(t, tc.with, tc.language)
			link := func() (out string) {
				for _, e := range w.store.AllEdges() {
					if e.Kind == graph.EdgeCalls && strings.HasPrefix(strings.ToLower(filepath.Base(e.FilePath)), "use.") {
						out += fmt.Sprintf("%s -> %s %s\n", e.From, e.To, e.Origin)
					}
				}
				return out
			}
			save := func(body string) string {
				path := filepath.Join(w.repos[0].Path, strings.TrimPrefix(tc.one, "app/"))
				bumpMtime(t, path, body)
				_, err := w.mi.IncrementalReindexRepo("app", []string{path})
				require.NoError(t, err)
				return link()
			}
			before := link()
			require.Contains(t, before, tc.one+"::One.Turn")
			for name, away := range tc.away {
				require.Contains(t, save(away), "unresolved::", name)
				resolver.New(w.store).ResolveAll() // neither does a pass over everything link it
				require.Contains(t, link(), "unresolved::", name)
				require.Equal(t, before, save(tc.with[tc.one]), name)
			}
			require.Contains(t, save(strings.ReplaceAll(tc.with[tc.one], "Turn", "Spin")), "unresolved::")
			require.Equal(t, before, save(tc.with[tc.one]))
		})
	}
}

// The class of the call loses its method and inherits one of the name from a class in another
// folder. That one is right, although it is of another type.
func TestCSharpCallsGoToTheInheritedMethod(t *testing.T) {
	one := func(turn string) string { return "namespace Shop.One;\n\npublic class One : Mid {\n" + turn + "}\n" }
	w := newStartWorkspace(t, map[string]string{
		"app/base/Base.cs": "namespace Shop.One;\n\npublic class Base {\n    public int Turn() { return 2; }\n}\n",
		"app/base/Mid.cs":  "namespace Shop.One;\n\npublic class Mid : Base {\n}\n",
		"app/one/One.cs":   one("    public int Turn() { return 1; }\n"),
		"app/one/Use.cs":   "namespace Shop.One;\n\npublic class Use {\n    int Run(One x) { return x.Turn(); }\n}\n",
	}, languages.NewCSharpExtractor())
	turn := func() (to string) {
		for _, e := range w.store.AllEdges() {
			if e.Kind == graph.EdgeCalls && strings.HasSuffix(e.FilePath, "Use.cs") {
				to += e.To
			}
		}
		return to
	}
	require.Equal(t, "app/one/One.cs::One.Turn", turn())
	path := filepath.Join(w.repos[0].Path, "one", "One.cs")
	bumpMtime(t, path, one(""))
	_, err := w.mi.IncrementalReindexRepo("app", []string{path})
	require.NoError(t, err)
	require.Equal(t, "app/base/Base.cs::Base.Turn", turn())
}

// A call reaches the method that its class inherits also if the classes on the way are in
// several files and only one of these names the parent. The method is not the only one of
// its name. A save changes nothing about that.
func TestCSharpCallsReachInheritedMethodsThroughPartialClasses(t *testing.T) {
	class := func(space, head, body string) string {
		return "namespace " + space + ";\n\npublic partial class " + head + " {\n" + body + "}\n"
	}
	const mark = "    public void Mark(int a) { }\n"
	for name, tc := range map[string]struct {
		file, text, want string
	}{
		"parts of each class":                      {"app/src/None.cs", "", "app/src/Token.cs::Token.Mark"},
		"a nearer method in a part elsewhere":      {"app/generated/Box.cs", class("Shop", "Box", mark), "app/generated/Box.cs::Box.Mark"},
		"parent of the same name, other namespace": {"app/src/Other.cs", class("Other", "Box", ""), "unresolved::*.Mark"},
	} {
		t.Run(name, func(t *testing.T) {
			files := map[string]string{
				"app/src/Token.cs":       class("Shop", "Token", mark),
				"app/src/Token.Async.cs": class("Shop", "Token", ""),
				"app/src/Box.cs":         class("Shop", "Box : Token", ""),
				"app/src/Box.Async.cs":   class("Shop", "Box", ""),
				"app/src/Row.cs":         class("Shop", "Row : Box", ""),
				"app/src/Row.Async.cs":   class("Shop", "Row", "    public static void Load() {\n        Row r = new Row();\n        r.Mark(1);\n    }\n"),
				"app/src/Reader.cs":      "namespace Shop;\n\npublic class Reader {\n" + mark + "}\n",
				tc.file:                  tc.text,
			}
			w := newStartWorkspace(t, files, languages.NewCSharpExtractor())
			target := func() (to string) {
				for _, e := range w.store.AllEdges() {
					if e.Kind == graph.EdgeCalls && strings.HasSuffix(e.To, ".Mark") {
						to += e.To
					}
				}
				return to
			}
			require.Equal(t, tc.want, target())
			for _, file := range []string{"Row.Async.cs", "Box.cs"} {
				path := filepath.Join(w.repos[0].Path, "src", file)
				bumpMtime(t, path, files["app/src/"+file]+"// a comment\n")
				_, err := w.mi.IncrementalReindexRepo("app", []string{path})
				require.NoError(t, err)
				require.Equal(t, tc.want, target(), file)
			}
		})
	}
}

// The only method of the name is still right for a call whose own is gone if it is in the
// same package, in the same type at another place, or in a part of the type.
func TestGoCallsStayWithTheOnlyMethodOfTheName(t *testing.T) {
	const one = "package one\n\ntype One struct{}\n\nfunc Make() *One { return &One{} }\n\nfunc (o *One) Turn() int { return 1 }\n"
	for name, tc := range map[string]struct {
		one, core string // the two files from now on
		to        string
	}{
		"another name for the type": {strings.ReplaceAll(one, "One", "Uno"), "", "app/one/one.go::Uno.Turn"},
		"a part of the type":        {strings.Replace(strings.Replace(one, "One struct{}", "One struct{ Part }\n\ntype Part struct{}", 1), "o *One", "o *Part", 1), "", "app/one/one.go::Part.Turn"},
		"another package": {"package one\n\nimport \"app/core\"\n\ntype One = core.One\n\nfunc Make() *One { return &One{} }\n",
			"package core\n\ntype One struct{}\n\nfunc (o *One) Turn() int { return 1 }\n", "app/core/core.go::One.Turn"},
		"another package, without the old name": {"package one\n\nimport \"app/core\"\n\nfunc Make() *core.One { return &core.One{} }\n",
			"package core\n\ntype One struct{}\n\nfunc (o *One) Turn() int { return 1 }\n", "app/core/core.go::One.Turn"},
		"a part of the type, in another package": {"package one\n\nimport \"app/core\"\n\ntype One struct{ core.Part }\n\nfunc Make() *One { return &One{} }\n",
			"package core\n\ntype Part struct{}\n\nfunc (o *Part) Turn() int { return 1 }\n", "app/core/core.go::Part.Turn"},
	} {
		t.Run(name, func(t *testing.T) {
			w := newStartWorkspace(t, map[string]string{
				"app/go.mod": "module app\n\ngo 1.22\n", "app/one/one.go": one, "app/core/core.go": "package core\n",
				"app/use/use.go": "package use\n\nimport \"app/one\"\n\nfunc Use() int { return one.Make().Turn() }\n\nfunc Also() int {\n\tx := one.Make()\n\treturn x.Turn()\n}\n",
			}, languages.NewGoExtractor())
			var paths []string
			for rel, body := range map[string]string{"one/one.go": tc.one, "core/core.go": tc.core} {
				if body != "" {
					paths = append(paths, filepath.Join(w.repos[0].Path, rel))
					bumpMtime(t, paths[len(paths)-1], body)
				}
			}
			_, err := w.mi.IncrementalReindexRepo("app", paths)
			require.NoError(t, err)
			var to []string
			for _, e := range w.store.AllEdges() {
				if e.Kind == graph.EdgeCalls && e.FilePath == "app/use/use.go" && !strings.HasSuffix(e.To, "Make") {
					to = append(to, e.To)
				}
			}
			require.Equal(t, []string{tc.to, tc.to}, to)
		})
	}
}

// A type moves to another package, and the file of a caller that never names it stays as it
// is. It imports the old package for something else.
func TestGoCallsFollowATypeToAnotherPackage(t *testing.T) {
	const rest = "package core\n\nfunc Rest() int { return 1 }\n"
	const one = "\ntype One struct{}\n\nfunc (o *One) Turn() int { return 1 }\n"
	made := func(in string) string {
		return "package make\n\nimport \"app/" + in + "\"\n\nfunc Make() *" + in + ".One { return &" + in + ".One{} }\n"
	}
	type files = map[string]string
	for name, steps := range map[string][]files{
		"in one save":    {{"core/core.go": rest, "base/base.go": "package base\n" + one, "make/make.go": made("base")}},
		"new file first": {{"base/base.go": "package base\n" + one}, {"make/make.go": made("base")}, {"core/core.go": rest}},
		"old file first": {{"core/core.go": rest}, {"base/base.go": "package base\n" + one}, {"make/make.go": made("base")}},
	} {
		t.Run(name, func(t *testing.T) {
			w := newStartWorkspace(t, files{
				"app/go.mod": "module app\n\ngo 1.22\n", "app/core/core.go": rest + one, "app/make/make.go": made("core"),
				"app/use/use.go": "package use\n\nimport (\n\t\"app/core\"\n\t\"app/make\"\n)\n\nfunc Use() int {\n\tx := make.Make()\n\treturn x.Turn() + core.Rest()\n}\n",
			}, languages.NewGoExtractor())
			links := func() string {
				var to []string
				for _, e := range w.store.AllEdges() {
					if e.Kind == graph.EdgeCalls && e.FilePath == "app/use/use.go" {
						to = append(to, e.To)
					}
				}
				slices.Sort(to)
				return strings.Join(to, " ")
			}
			require.Contains(t, links(), "app/core/core.go::One.Turn")
			for _, step := range steps {
				var paths []string
				for rel, body := range step {
					paths = append(paths, filepath.Join(w.repos[0].Path, rel))
					require.NoError(t, os.MkdirAll(filepath.Dir(paths[len(paths)-1]), 0o755))
					bumpMtime(t, paths[len(paths)-1], body)
				}
				_, err := w.mi.IncrementalReindexRepo("app", paths)
				require.NoError(t, err)
			}
			require.Equal(t, "app/base/base.go::One.Turn app/core/core.go::Rest app/make/make.go::Make", links())
		})
	}
}

// A function moves to another file, and the package exports it from there. That its old
// file declares one like it again later, for callers of the old path, draws no call back.
func TestReferencesStayWhereTheFunctionMoved(t *testing.T) {
	type files = map[string]string
	for _, tc := range []struct {
		name, old, moved, exports string // the files
		body, wrapper, export     string // export from the old file
		calls                     files
		language                  parser.Extractor
	}{
		{"rust", "app/src/first.rs", "app/src/second.rs", "app/src/lib.rs",
			"pub fn area(w: u16) -> u16 {\n    w\n}\n", "pub fn area(w: u16) -> u16 {\n    crate::second::area(w)\n}\n",
			"pub mod calls;\npub mod first;\npub mod second;\npub use first::area;\n",
			files{"app/src/calls.rs": "use crate::area;\npub fn plain() { area(1); }\npub fn path() { crate::area(2); }\n"}, languages.NewRustExtractor()},
		{"python", "app/pkg/first.py", "app/pkg/second.py", "app/pkg/__init__.py",
			"class Rect:\n    def area(self):\n        return 1\n", "class Rect:\n    def area(self):\n        return second.area(self)\n", "from .first import Rect\n",
			files{"app/calls.py": "from pkg import Rect\n\n\ndef plain(r: Rect):\n    return r.area()\n"}, languages.NewPythonExtractor()},
		{"typescript", "app/src/first.ts", "app/src/second.ts", "app/src/index.ts",
			"export function area(w: number): number {\n  return w;\n}\n", "export function area(w: number): number {\n  return second(w);\n}\n",
			"export { area } from './first';\n",
			files{"app/src/calls.ts": "import { area } from './index';\n\nexport function plain(): number {\n  return area(1);\n}\n"}, languages.NewTypeScriptExtractor()},
	} {
		without, export := "// nothing yet\n", strings.ReplaceAll(tc.export, "use first::", "use second::")
		switch tc.name {
		case "python":
			without, export = "# nothing yet\n", "from .second import Rect\n"
		case "typescript":
			export = "export { area } from './second';\n"
		}
		for _, order := range []string{"one save", "new file first", "old file first"} {
			t.Run(tc.name+"/"+order, func(t *testing.T) {
				tree := files{tc.old: tc.body, tc.moved: without, tc.exports: tc.export}
				maps.Copy(tree, tc.calls)
				w := newStartWorkspace(t, tree, tc.language)
				save := func(changed files, names ...string) {
					var paths []string
					for _, name := range names {
						tree[name] = changed[name]
						path := filepath.Join(w.repos[0].Path, strings.TrimPrefix(name, "app/"))
						bumpMtime(t, path, changed[name])
						paths = append(paths, path)
					}
					_, err := w.mi.IncrementalReindexRepo("app", paths)
					require.NoError(t, err)
				}
				links := func(store graph.Store) (out []string) {
					for _, e := range store.AllEdges() {
						if _, calls := tc.calls[e.FilePath]; calls && e.Kind == graph.EdgeCalls {
							out = append(out, fmt.Sprintf("%d %s", e.Line, e.To))
						}
					}
					slices.Sort(out)
					return slices.Compact(out)
				}
				require.Contains(t, strings.Join(links(w.store), " "), tc.old+"::")
				moves := files{tc.old: without, tc.moved: tc.body, tc.exports: export}
				switch order {
				case "one save":
					save(moves, tc.old, tc.moved, tc.exports)
				case "new file first":
					save(moves, tc.moved)
					save(moves, tc.exports)
					save(moves, tc.old)
				case "old file first":
					save(moves, tc.old)
					save(moves, tc.moved)
					save(moves, tc.exports)
				}
				check := func(step string, asNew bool) {
					now := links(w.store)
					for _, link := range now {
						require.Contains(t, link, tc.moved+"::", step)
					}
					if asNew {
						require.Equal(t, links(newStartWorkspace(t, tree, tc.language).store), now, step)
					}
				}
				check("moved", true)
				save(files{tc.old: tc.wrapper}, tc.old)
				// Of two such functions, a new index follows the export in TypeScript only.
				check("the old file declares it again", tc.name == "typescript")
				if tc.name == "typescript" { // the others would take the only one of the name meanwhile, and keep it
					save(files{tc.moved: without}, tc.moved)
					save(files{tc.moved: tc.body}, tc.moved)
					check("the new file was half finished", true)
				}
			})
		}
	}
}

// A function that is taken back in a linked worktree gets its calls back there. The rows
// that the worktrees share stay as they are.
func TestReferencesGoBackInTheirWorktreeOnly(t *testing.T) {
	const area = "pub fn helper() -> u16 {\n    1\n}\npub fn other() -> u16 {\n    2\n}\n"
	f := newCoordinatorFixtureWithTree(t, map[string]string{
		"Cargo.toml": "[package]\nname = \"app\"\nversion = \"0.1.0\"\nedition = \"2021\"\n",
		"src/lib.rs": "pub mod area;\npub mod calls;\n", "src/area.rs": area,
		"src/calls.rs": "use crate::area::{helper, other};\npub fn plain() { helper(); }\npub fn path() { crate::area::helper(); }\npub fn beside() { other(); }\n",
	})
	c := f.inertCoordinator(t, CheckoutCoordinatorConfig{})
	links := func(g graph.Reader) (out []string) {
		for _, e := range g.AllEdges() {
			if filepath.Base(e.FilePath) == "calls.rs" && e.Kind == graph.EdgeCalls {
				out = append(out, fmt.Sprintf("%d %s %s %s", e.Line, e.To, e.Origin, slices.Sorted(maps.Keys(e.Meta))))
			}
		}
		slices.Sort(out)
		return out
	}
	coordinatorReconcile(t, c)
	base := links(f.store.AtGeneration(0))
	require.Contains(t, strings.Join(base, " "), "area.rs::helper")
	save := func(body string) []string {
		require.NoError(t, os.WriteFile(filepath.Join(f.worktree, "src/area.rs"), []byte(body), 0o600))
		coordinatorReconcile(t, c)
		require.Equal(t, base, links(f.store.AtGeneration(0)))
		route := f.route()
		return links(coordinatorComposedReader(t, f, route.CommitGenerationID, route.DirtyGenerationID))
	}
	before := save(area + "pub fn more() {}\n")
	require.NotEqual(t, before, save(strings.ReplaceAll(area, "helper", "helped")))
	require.Equal(t, before, save(area+"pub fn more() {}\n"))
}

// A save that changes the parameters of a function changes nothing about the links to it, not
// even how sure they are. The calls here have no origin. find_usages hides a call by a bare
// name next to a proven one, but not a call without an origin.
func TestSavesKeepTheOriginOfLinks(t *testing.T) {
	const area = "def register(x):\n    return x\n\n\ndef other():\n    return [1, 2]\n"
	w := newStartWorkspace(t, map[string]string{
		"app/pkg/__init__.py": "", "app/pkg/area.py": area, "app/far/__init__.py": "",
		"app/far/one.py": "from pkg.area import register\n\n\ndef one():\n    return register(1)\n",
		"app/far/two.py": "from pkg import area\n\n\ndef two():\n    area.register(1)\n    return area.register(2)\n",
	}, languages.NewPythonExtractor())
	links := func() []string {
		var found []string
		for _, e := range w.store.AllEdges() {
			if e.To == "app/pkg/area.py::register" && e.Kind == graph.EdgeCalls {
				found = append(found, fmt.Sprintf("%s:%d origin %q, tier %q, confidence %v", e.From, e.Line, e.Origin, e.Tier, e.Confidence))
			}
		}
		slices.Sort(found)
		return found
	}
	before := links()
	require.Len(t, before, 3)
	file := filepath.Join(w.repos[0].Path, "pkg", "area.py")
	for _, content := range []string{strings.Replace(area, "(x)", "(x, y=1)", 1), area, strings.Replace(area, "2]", "2", 1), area} {
		bumpMtime(t, file, content)
		_, err := w.mi.IncrementalReindexRepo("app", []string{file})
		require.NoError(t, err)
		require.Equal(t, before, links(), content)
	}
}
