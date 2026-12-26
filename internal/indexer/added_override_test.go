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
)

func callsOfMark(g graph.Reader) (rows []string) {
	for _, e := range g.AllEdges() {
		if e.Kind == graph.EdgeCalls && strings.Contains(e.To, ".mark") {
			rows = append(rows, fmt.Sprintf("%s:%d %s %s %.2f", e.From, e.Line, e.To, e.Origin, e.Confidence))
		}
	}
	slices.Sort(rows)
	return rows
}

// Calls that reached a method through a parent of their receiver's type go to the method
// that a save gives a nearer type, and back when it goes. The file with the calls isn't
// saved. After each save the calls are those of a new index.
func TestCallsFollowAnAddedOverride(t *testing.T) {
	const (
		java   = "package shop;\n\npublic class NAME {\nBODY}\n"
		csharp = "namespace Shop;\n\npublic class NAME {\nBODY}\n"
		uses   = "public class Use {\n    public void Row() { Row a = new Row(); a.mark(1); a.mark(1, 2); }\n    public void Box() { Box b = new Box(); b.mark(1); }\n" +
			"    public void Side() { Side s = new Side(); s.mark(1); }\n    public void Token() { Token t = new Token(); t.mark(1); }\n}\n"
		one, two = "    public int mark(int a) { return a; }\n", "    public int mark(int a, int b) { return a; }\n"
		kotlin   = "package shop\n\nopen class NAME {\nBODY}\n"
		php      = "<?php\nnamespace Shop;\n\nclass NAME\n{\nBODY}\n"
	)
	for _, tc := range []struct {
		name, ext, class, extends string // class is the text of a file, extends stands before the parent's name
		one, two                  string // mark with one parameter, and with two
		uses                      string
		dir                       string // of the class between the others
		language                  parser.Extractor
	}{
		{"java", "java", java, " extends ", one, two, "package shop;\n\n" + uses, "src", languages.NewJavaExtractor()},
		{"java, other directory", "java", java, " extends ", one, two, "package shop;\n\n" + uses, "lib", languages.NewJavaExtractor()},
		{"csharp", "cs", csharp, " : ", one, two, "namespace Shop;\n\n" + uses, "src", languages.NewCSharpExtractor()},
		{"csharp, other directory", "cs", csharp, " : ", one, two, "namespace Shop;\n\n" + uses, "lib", languages.NewCSharpExtractor()},
		{"csharp, partial", "cs", strings.ReplaceAll(csharp, "class", "partial class"), " : ", one, two, "namespace Shop;\n\n" + uses, "src", languages.NewCSharpExtractor()},
		{"kotlin", "kt", kotlin, " : ", "    open fun mark(a: Int): Int { return a }\n", "    open fun mark(a: Int, b: Int): Int { return a }\n",
			"package shop\n\nfun row(a: Row) { a.mark(1) }\nfun box(b: Box) { b.mark(1) }\nfun side(s: Side) { s.mark(1) }\nfun token(t: Token) { t.mark(1) }\n",
			"src", languages.NewKotlinExtractor()},
		{"typescript", "ts", "import { Token } from './Token';\nimport { Box } from './Box';\n\nexport class NAME {\nBODY}\n", " extends ",
			"  mark(a: number): number { return a; }\n", "  mark(a: number, b: number): number { return a; }\n",
			"import { Token } from './Token';\nimport { Box } from './Box';\nimport { Row } from './Row';\nimport { Side } from './Side';\n\n" +
				"export function row() { const a = new Row(); a.mark(1); }\nexport function box() { const b = new Box(); b.mark(1); }\n" +
				"export function side() { const s = new Side(); s.mark(1); }\nexport function token() { const t = new Token(); t.mark(1); }\n",
			"src", languages.NewTypeScriptExtractor()},
		{"python", "py", "from src.Token import Token\nfrom src.Box import Box\n\n\nclass NAME:\n    \"\"\"A class.\"\"\"\nBODY", "(",
			"\n    def mark(self, a):\n        return a\n", "\n    def mark(self, a, b):\n        return a\n",
			"from src.Token import Token\nfrom src.Box import Box\nfrom src.Row import Row\nfrom src.Side import Side\n\n\ndef row():\n    a = Row()\n    a.mark(1)\n\n\n" +
				"def box():\n    b = Box()\n    b.mark(1)\n\n\ndef side():\n    s = Side()\n    s.mark(1)\n\n\ndef token():\n    t = Token()\n    t.mark(1)\n",
			"src", languages.NewPythonExtractor()},
		{"php", "php", php, " extends ", "    public function mark(int $a): int { return $a; }\n", "    public function mark(int $a, int $b = 1): int { return $a; }\n",
			"<?php\nnamespace Shop;\n\nclass Main\n{\n    public function row(Row $a): void { $a->mark(1); }\n    public function box(Box $b): void { $b->mark(1); }\n" +
				"    public function side(Side $s): void { $s->mark(1); }\n    public function token(Token $t): void { $t->mark(1); }\n}\n",
			"src", languages.NewPHPExtractor()},
		{"go", "go", "package shop\n\ntype NAME }\n\nBODY", " struct{ ", "func (x *NAME) mark(a int) int { return a }\n", "func (x *NAME) mark(a, b int) int { return a }\n",
			"package shop\n\nfunc row() { a := &Row{}; a.mark(1) }\n\nfunc box() { b := &Box{}; b.mark(1) }\n\nfunc side() { s := &Side{}; s.mark(1) }\n\nfunc token() { t := &Token{}; t.mark(1) }\n",
			"src", languages.NewGoExtractor()},
	} {
		t.Run(tc.name, func(t *testing.T) {
			class := func(name, parent, body string) string {
				head := name
				switch {
				case parent != "":
					head += tc.extends + parent
					if tc.ext == "kt" {
						head += "()"
					} else if tc.ext == "py" {
						head += ")"
					}
				case tc.ext == "go":
					head += " struct{"
				}
				return strings.ReplaceAll(strings.NewReplacer("NAME", head, "BODY", body).Replace(tc.class), "NAME", name)
			}
			box, row := "app/"+tc.dir+"/Box."+tc.ext, "app/src/Row."+tc.ext
			token, both := tc.one, tc.two // most languages have one method of a name
			if tc.dir == "src" && slices.Contains([]string{"java", "cs", "kt"}, tc.ext) {
				token, both = tc.one+tc.two, tc.two+tc.one
			}
			low := map[string]string{ // calls in a subclass
				"java": "    int own() { return mark(1) + super.mark(1); }\n", "cs": "    public int Own() { return base.mark(1); }\n", "go": "func (x *Low) own() int { return x.mark(1) }\n",
			}[tc.ext]
			files := map[string]string{
				"app/src/Token." + tc.ext: class("Token", "", token), box: class("Box", "Token", ""), row: class("Row", "Box", ""),
				"app/src/Side." + tc.ext: class("Side", "Token", ""), "app/src/Use." + tc.ext: tc.uses, "app/src/Low." + tc.ext: class("Low", "Row", low),
			}
			if tc.dir == "src" {
				files["app/src/Reader."+tc.ext] = class("Reader", "", tc.one)
			}
			switch tc.name {
			case "go":
				files["app/go.mod"] = "module app\n\ngo 1.22\n"
			case "csharp, partial":
				files["app/src/Box.More.cs"], files["app/src/Row.More.cs"] = class("Box", "", ""), class("Row", "", "")
			}
			w := newStartWorkspace(t, files, tc.language)
			fresh := map[string][]string{files[box] + files[row]: callsOfMark(w.store)}
			require.Contains(t, strings.Join(callsOfMark(w.store), " "), "src/Token."+tc.ext+"::Token.mark")
			for i, step := range []struct {
				box, row string
				single   bool // with the path for a single file
			}{
				{tc.one, "", false}, {"", "", false}, {tc.two, "", false}, {both, "", false}, {"", "", false}, {tc.one, tc.one, false},
				{"", tc.one, false}, {tc.one, "", false}, {"away", "", false}, {tc.one, "", false}, {"", "", true}, {tc.one, "", true}, {"", "", true},
			} {
				now := map[string]string{box: class("Box", "Token", step.box), row: class("Row", "Box", step.row)}
				if step.box == "away" {
					now[box] = ""
				}
				var paths []string
				for name, text := range now {
					if files[name] != text {
						files[name] = text
						paths = append(paths, filepath.Join(w.repos[0].Path, strings.TrimPrefix(name, "app/")))
						bumpMtime(t, paths[len(paths)-1], text)
					}
				}
				if step.single {
					require.NoError(t, w.mi.GetIndexer("app").IndexFile(paths[0]))
				} else {
					_, err := w.mi.IncrementalReindexRepo("app", paths)
					require.NoError(t, err)
				}
				if step.box == "away" {
					continue // only the way back matters here
				}
				want, known := fresh[files[box]+files[row]]
				if !known {
					want = callsOfMark(newStartWorkspace(t, files, tc.language).store)
					fresh[files[box]+files[row]] = want
				}
				require.Equal(t, want, callsOfMark(w.store), "save %d", i)
				if step.box == tc.one && step.row == "" {
					require.Contains(t, strings.Join(want, " "), "/Box."+tc.ext+"::Box.mark")
				}
			}
		})
	}
}

// The same for calls in a file that is saved together with the nearer type: also if a file
// that it uses goes in this step, or if the step is so large that it is taken in parts.
func TestSavedCallsFollowAnAddedOverride(t *testing.T) {
	const (
		class = "package shop;\n\npublic class NAME {\nBODY}\n"
		mark  = "    public int mark(int a) { return a; }\n"
		calls = "    public void row() { Row a = new Row(); a.mark(1); }\n    public void box() { Box b = new Box(); b.mark(1); }\n    public void token() { Token c = new Token(); c.mark(1); }\n"
	)
	java := func(head, body string) string { return strings.NewReplacer("NAME", head, "BODY", body).Replace(class) }
	for _, tc := range []struct {
		name   string
		others int  // files that are saved too
		goes   bool // a file that the calls' file uses
	}{{"one step", 0, false}, {"a file goes", 0, true}, {"in parts", incrementalBatchFiles, false}, {"in parts, a file goes", incrementalBatchFiles, true}} {
		t.Run(tc.name, func(t *testing.T) {
			files := map[string]string{
				"app/src/App.java": java("App", calls+"    public void old() { Old.old(); }\n"), "app/src/Old.java": java("Old", "    public static void old() { }\n"),
				"app/src/Token.java": java("Token", mark), "app/src/Box.java": java("Box extends Token", ""), "app/src/Row.java": java("Row extends Box", ""), "app/src/Reader.java": java("Reader", mark),
			}
			changed := map[string]string{"app/src/App.java": java("App", "    // saved too\n"+calls+"    public void old() { Old.old(); }\n"), "app/src/Box.java": java("Box extends Token", mark)}
			for i := range tc.others { // between the two in the order of their names
				name := fmt.Sprintf("B%02d", i)
				files["app/src/"+name+".java"], changed["app/src/"+name+".java"] = java(name, ""), java(name, "    // saved too\n")
			}
			w := newStartWorkspace(t, files, languages.NewJavaExtractor())
			if tc.goes {
				changed["app/src/Old.java"] = ""
			}
			var paths []string
			for name, text := range changed {
				path := filepath.Join(w.repos[0].Path, strings.TrimPrefix(name, "app/"))
				if paths = append(paths, path); text != "" {
					files[name] = text
					bumpMtime(t, path, text)
					continue
				}
				delete(files, name)
				require.NoError(t, os.Remove(path))
			}
			_, err := w.mi.IncrementalReindexRepo("app", paths)
			require.NoError(t, err)
			want := callsOfMark(newStartWorkspace(t, files, languages.NewJavaExtractor()).store)
			require.Contains(t, want[1], "/Box.java::Box.mark ast_resolved 0.85")
			require.Equal(t, want, callsOfMark(w.store))
		})
	}
}

// A method that is added in a linked worktree changes the calls there only,
// and they stay changed when other files are saved or the work is committed.
func TestCallsFollowAnOverrideInItsWorktreeOnly(t *testing.T) {
	files := map[string]string{
		"src/Token.java":  "package shop;\n\npublic class Token {\n    public int mark(int a) { return a; }\n}\n",
		"src/Box.java":    "package shop;\n\npublic class Box extends Token {\n}\n",
		"src/Row.java":    "package shop;\n\npublic class Row extends Box {\n}\n",
		"src/Reader.java": "package shop;\n\npublic class Reader {\n    public int mark(int a) { return a; }\n}\n",
		"src/Use.java":    "package shop;\n\npublic class Use {\n    public void row() {\n        Row a = new Row();\n        a.mark(1);\n    }\n    public void token() {\n        Token t = new Token();\n        t.mark(2);\n    }\n}\n",
	}
	f := newCoordinatorFixtureWithTree(t, maps.Clone(files))
	c := f.inertCoordinator(t, CheckoutCoordinatorConfig{})
	coordinatorReconcile(t, c)
	base := callsOfMark(f.store.AtGeneration(0))
	require.Equal(t, []string{
		"repo/src/Use.java::Use.row:6 repo/src/Token.java::Token.mark ast_resolved 0.85", "repo/src/Use.java::Use.token:10 repo/src/Token.java::Token.mark ast_resolved 0.95",
	}, base)
	const mark, moved = "    public int mark(int a) { return a; }\n}\n", "repo/src/Use.java::Use.row:6 repo/src/Box.java::Box.mark ast_resolved 0.85"
	with := func(name string) string { return strings.TrimSuffix(files[name], "}\n") + mark }
	line := func(name string) string { return files[name] + "// one more line\n" }
	for _, step := range []struct {
		name, target string
		save         map[string]string
	}{
		{"override added", moved, map[string]string{"src/Box.java": with("src/Box.java")}},
		{"another file", moved, map[string]string{"src/Reader.java": line("src/Reader.java")}},
		{"a third file", moved, map[string]string{"src/Row.java": line("src/Row.java")}},
		{"the calling file", moved, map[string]string{"src/Use.java": line("src/Use.java")}},
		{"another file again", moved, map[string]string{"src/Reader.java": files["src/Reader.java"]}},
		{"the parent", moved, map[string]string{"src/Token.java": line("src/Token.java")}},
		{"committed", moved, nil},
		{"another file after the commit", moved, map[string]string{"src/Reader.java": line("src/Reader.java")}},
		{"override removed", base[0], map[string]string{"src/Box.java": files["src/Box.java"]}},
		{"another file without it", base[0], map[string]string{"src/Reader.java": files["src/Reader.java"]}},
		{"both at once", moved, map[string]string{"src/Box.java": with("src/Box.java"), "src/Reader.java": line("src/Reader.java")}},
	} {
		for name, text := range step.save {
			require.NoError(t, os.WriteFile(filepath.Join(f.worktree, name), []byte(text), 0o600))
		}
		if step.save == nil {
			builderGit(t, f.worktree, "commit", "-am", "work")
		}
		coordinatorReconcile(t, c)
		clean := builderOpenStore(t, "clean")
		builderIndex(t, clean, f.worktree)
		require.Equal(t, []string{step.target, base[1]}, callsOfMark(clean.AtGeneration(0)), "new index, %s", step.name)
		require.Equal(t, []string{step.target, base[1]}, callsOfMark(dirtyChainComposed(t, f.store, routedStack(t, f, c))), step.name)
		require.Equal(t, base, callsOfMark(f.store.AtGeneration(0)), step.name)
	}
}
