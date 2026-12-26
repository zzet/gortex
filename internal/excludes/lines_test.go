package excludes

import (
	"strings"
	"testing"

	ignore "github.com/sabhiram/go-gitignore"
)

// checkLinesParity compares ignoreLines with go-gitignore itself, which runs
// every regexp, over the file and the directory form of a pattern list.
func checkLinesParity(t *testing.T, patterns, paths []string) {
	t.Helper()
	m := New(patterns)
	_, files, directories := compilerLines(patterns)
	for _, form := range []struct {
		name string
		got  *ignoreLines
		want *ignore.GitIgnore
	}{
		{"file", m.ign, ignore.CompileIgnoreLines(files...)},
		{"directory", m.dirs, ignore.CompileIgnoreLines(directories...)},
	} {
		for _, path := range paths {
			got, by := form.got.MatchesPathHow(path)
			want, wantBy := form.want.MatchesPathHow(path)
			if got != want || (by == nil) != (wantBy == nil) {
				t.Fatalf("%s form of %q, path %q: got %v by %+v, go-gitignore %v by %+v", form.name, patterns, path, got, by, want, wantBy)
			}
			if by == nil {
				continue
			}
			if by.line != wantBy.LineNo-1 {
				t.Fatalf("%s form of %q, path %q: line %d, go-gitignore line %d", form.name, patterns, path, by.line, wantBy.LineNo-1)
			}
			if got, want := by.anyDepth(path), strings.HasPrefix(wantBy.Pattern.String(), "^(|.*/)"); got != want {
				t.Fatalf("%s form of %q, path %q: anyDepth %v, want %v", form.name, patterns, path, got, want)
			}
		}
	}
}

func TestIgnoreLinesMatchGoGitignore(t *testing.T) {
	paths := []string{
		"", "a", "a/b", "a/b/c.go", "foo", "foo/", "foo/bar", "x/foo/bar", "foo.tmp", "keep", "x/keep", "bang", "!bang", "#hash", "hash",
		"node_modules/pkg/index.js", "node_modules/keep/file", "obj/Debug/file", "café/file", "line\nbreak/foo\nx", "foo$", "a|b", " x", "x ",
	}
	for _, patterns := range [][]string{
		Builtin,
		append(append([]string{}, Builtin...), "*.log", "!keep.log", "!node_modules/keep/"),
		{"*", "!keep"},
		{"*", "!keep", "keep"},
		{"foo", "!*"}, {"foo", "!/**"}, {"foo", "!"}, {"*", "! x"},
		{"*", "!!bang"}, {"*", "!#hash"}, {"*", "!!!bang"}, {"*", `!\!bang`}, {`\#hash`, `\!bang`},
		{"foo/**", "**/foo", "a/b/*", "/foo/", "foo//", "!foo/bar"},
		{"obj/[Dd]ebug/", "[ab]", "?x", "![a]"},
		{"café/", "!café/file"},
		{"*$", "foo(bar)", "a|b", "foo[", "![", "*"},
		{"!foo", "!bar/"},
		{"foo /", "x /**", "bang\r/"},
	} {
		checkLinesParity(t, patterns, paths)
	}
}

func FuzzIgnoreLinesMatchGoGitignore(f *testing.F) {
	f.Add("node_modules/\n!node_modules/keep/", "node_modules/keep/file")
	f.Add("*\n!!bang\n!#x", "bang")
	f.Add("foo/**/\n!*", "foo/bar")
	f.Fuzz(func(t *testing.T, patterns, path string) {
		if len(patterns) > 1024 || len(path) > 1024 || strings.Contains(path, `\`) {
			t.Skip()
		}
		checkLinesParity(t, strings.Split(patterns, "\n"), []string{path})
	})
}
