//go:build !gortex_indexer_sharded || gortex_indexer_shard1

package indexer

import (
	"fmt"
	"maps"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/zzet/gortex/internal/graph"
	"github.com/zzet/gortex/internal/parser/languages"
)

// The ways in which Rust projects hand a type from the file that declares it to
// the one that calls its methods. Other has the same methods, so only the path
// tells which type is meant. A new index and every save give the same links.
func TestRustCallsReachATypeThroughTheLayoutOfItsProject(t *testing.T) {
	type files = map[string]string
	const (
		arg   = "pub struct Arg { id: u8 }\nimpl Arg {\n    pub fn new(id: u8) -> Self { Arg { id } }\n    pub fn long(self) -> Self { self }\n}\n"
		other = "pub struct Other;\nimpl Other {\n    pub fn new(id: u8) -> Self { Other }\n    pub fn long(self) -> Self { self }\n}\n"
		calls = "pub fn check() {\n    let a = Arg::new(1);\n    a.long();\n}\n"
		// Tests two modules below the file that has the type.
		deep = "mod tests {\n    use super::*;\n    mod inner {\n        use super::*;\n        fn check() {\n            Arg::new(1).long();\n        }\n    }\n}\n"
	)
	manifest := func(name string, needs ...string) string {
		text := "[package]\nname = \"" + name + "\"\nversion = \"0.1.0\"\nedition = \"2021\"\n\n[dependencies]\n"
		for _, need := range needs {
			text += need + " = { path = \"../" + need + "\" }\n"
		}
		return text
	}
	// builder declares the types, facade hands them on with lib, and user calls.
	three := func(lib, user string, more files) files {
		all := files{
			"Cargo.toml":         "[workspace]\nmembers = [\"builder\", \"facade\", \"user\"]\n",
			"builder/Cargo.toml": manifest("builder"), "builder/src/lib.rs": "mod arg;\nmod other;\npub use arg::Arg;\npub use other::Other;\n",
			"builder/src/arg.rs": arg, "builder/src/other.rs": other,
			"facade/Cargo.toml": manifest("facade", "builder"), "facade/src/lib.rs": lib,
			"user/Cargo.toml": manifest("user", "facade"), "user/src/lib.rs": user,
		}
		maps.Copy(all, more)
		return all
	}
	one := func(lib string, more files) files {
		all := files{"Cargo.toml": manifest("app"), "src/lib.rs": lib, "src/arg.rs": arg, "src/other.rs": other}
		maps.Copy(all, more)
		return all
	}
	for _, tc := range []struct {
		name  string
		files files
		from  string // the file with the calls
		to    string // the file with the type they reach, or "" while they are open
	}{
		{"a library that re-exports all of another", three("pub use builder::*;\n", "use facade::Arg;\n"+calls, nil), "user/src/lib.rs", "builder/src/arg.rs"},
		{"a library that re-exports one type of another", three("pub use builder::Arg;\n", "use facade::Arg;\n"+calls, nil), "user/src/lib.rs", "builder/src/arg.rs"},
		{"a re-export in an inline module", three("pub mod backend {\n    pub use builder::Arg;\n}\n", "use facade::backend::Arg;\n"+calls, nil), "user/src/lib.rs", "builder/src/arg.rs"},
		{"two globs, then a name", three("pub use builder::*;\n", "use facade::Arg;\n"+calls, files{
			"builder/src/lib.rs": "pub mod parts;\npub use crate::parts::*;\n", "builder/src/parts/mod.rs": "mod arg;\nmod other;\npub use arg::Arg;\npub use other::Other;\n",
			"builder/src/parts/arg.rs": arg, "builder/src/parts/other.rs": other, "builder/src/arg.rs": "", "builder/src/other.rs": "",
		}), "user/src/lib.rs", "builder/src/parts/arg.rs"},
		{"a re-export for the own crate only", three("pub use builder::*;\n", "use facade::Arg;\n"+calls, files{
			"builder/src/lib.rs": "mod arg;\nmod other;\npub(crate) use arg::Arg;\npub use other::Other;\n",
		}), "user/src/lib.rs", ""},
		{"a type of the library's module with attributes", three("#[macro_use]\n#[allow(dead_code)]\npub mod shapes;\n", "use facade::shapes::Arg;\n"+calls, files{
			"facade/src/shapes.rs": arg, "builder/src/lib.rs": "mod other;\npub use other::Other;\n", "builder/src/arg.rs": "",
		}), "user/src/lib.rs", "facade/src/shapes.rs"},
		{"modules that re-export each other", one("mod arg;\nmod other;\nmod x;\nmod y;\nmod user;\n", files{
			"src/x.rs": "pub use crate::y::*;\n", "src/y.rs": "pub use crate::x::*;\n", "src/user.rs": "use crate::x::Arg;\n" + calls,
		}), "src/user.rs", ""},
		{"tests two modules below the type", one("mod arg;\nmod other;\npub use arg::Arg;\n", files{"src/arg.rs": arg + deep}), "src/arg.rs", "src/arg.rs"},
		{"tests two modules below an import", one("mod arg;\nmod other;\nmod user;\n", files{"src/user.rs": "use crate::arg::Arg;\n" + deep}), "src/user.rs", "src/arg.rs"},
		{"the private import of the module above", one("mod arg;\nmod other;\nmod user;\n", files{
			"src/user.rs": "mod below;\nuse crate::arg::Arg;\n", "src/user/below.rs": "use super::Arg;\n" + calls,
		}), "src/user/below.rs", "src/arg.rs"},
		{"an import inside the function", one("mod arg;\nmod other;\nmod user;\n", files{
			"src/user.rs": "pub fn check() {\n    use crate::arg::Arg;\n    let a = Arg::new(1);\n    a.long();\n}\n",
		}), "src/user.rs", "src/arg.rs"},
		{"another type's import inside another function", one("mod arg;\nmod other;\nmod user;\n", files{
			"src/user.rs": "pub fn first() {\n    use std::process::Arg;\n}\npub fn check() {\n    use crate::arg::Arg;\n    let a = Arg::new(1);\n    a.long();\n}\n",
		}), "src/user.rs", "src/arg.rs"},
		{"a type alias", one("pub mod arg;\nmod other;\nmod user;\npub type Short = arg::Arg;\n", files{
			"src/user.rs": "use crate::Short;\npub fn check() {\n    let a = Short::new(1);\n    a.long();\n}\n",
		}), "src/user.rs", "src/arg.rs"},
		{"the standard library's type of the name", one("mod arg;\nmod other;\nmod user;\n", files{
			"src/user.rs": "pub fn check() {\n    std::process::Arg::new(1);\n}\n",
		}), "src/user.rs", ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var want []string
			if tc.to != "" {
				for i, line := range strings.Split(tc.files[tc.from], "\n") {
					for _, call := range []string{"new", "long"} {
						if strings.Contains(line, "::"+call+"(") || strings.Contains(line, "."+call+"()") {
							want = append(want, fmt.Sprintf("%d %s::Arg.%s", i+1, tc.to, call))
						}
					}
				}
				slices.Sort(want)
				require.Len(t, want, 2)
			}
			requireRustLinksAfterEverySave(t, tc.files, tc.from, graph.EdgeCalls, want)
		})
	}
}

// The same for constants, which another file has too, and for the variants of an enum.
func TestRustValuesReachTheirDeclarationThroughTheLayoutOfTheProject(t *testing.T) {
	type files = map[string]string
	const (
		value = "pub const LIMIT: u8 = 1;\n"
		use   = "pub fn check() -> u8 {\n    LIMIT\n}\n"
	)
	one := func(lib string, more files) files {
		all := files{"Cargo.toml": "[package]\nname = \"app\"\nversion = \"0.1.0\"\n", "src/lib.rs": lib, "src/a.rs": value, "src/b.rs": value}
		maps.Copy(all, more)
		return all
	}
	two := func(lib, user string) files {
		return files{
			"Cargo.toml": "[workspace]\nmembers = [\"values\", \"user\"]\n", "values/Cargo.toml": "[package]\nname = \"values\"\nversion = \"0.1.0\"\n",
			"values/src/lib.rs": lib, "values/src/a.rs": value, "values/src/b.rs": value,
			"user/Cargo.toml": "[package]\nname = \"user\"\nversion = \"0.1.0\"\n\n[dependencies]\nvalues = { path = \"../values\" }\n", "user/src/lib.rs": user,
		}
	}
	for _, tc := range []struct {
		name  string
		files files
		from  string
		want  []string
	}{
		{"a module re-exports the name", one("mod a;\nmod b;\nmod user;\nmod parts;\n", files{"src/parts.rs": "pub use crate::a::LIMIT;\n", "src/user.rs": "use crate::parts::LIMIT;\n" + use}), "src/user.rs", []string{"1 src/a.rs::LIMIT", "3 src/a.rs::LIMIT"}},
		{"two globs in a row", one("mod a;\nmod b;\nmod user;\nmod parts;\nmod more;\n", files{"src/parts.rs": "pub use crate::more::*;\n", "src/more.rs": "pub use super::a::*;\n", "src/user.rs": "use crate::parts::LIMIT;\n" + use}), "src/user.rs", []string{"1 src/a.rs::LIMIT", "3 src/a.rs::LIMIT"}},
		{"globs that lead to each other", one("mod a;\nmod b;\nmod user;\nmod parts;\nmod more;\n", files{"src/parts.rs": "pub use crate::more::*;\n", "src/more.rs": "pub use crate::parts::*;\n", "src/user.rs": "use crate::parts::LIMIT;\n" + use}), "src/user.rs", nil},
		{"two globs that both have it", one("mod a;\nmod b;\nmod user;\nmod parts;\n", files{"src/parts.rs": "pub use crate::a::*;\npub use crate::b::*;\n", "src/user.rs": "use crate::parts::LIMIT;\n" + use}), "src/user.rs", nil},
		{"the private import of the module above", one("mod a;\nmod b;\nmod user;\n", files{"src/user.rs": "mod below;\nuse crate::a::LIMIT;\n", "src/user/below.rs": "pub fn check() -> u8 {\n    super::LIMIT\n}\n"}), "src/user/below.rs", []string{"2 src/a.rs::LIMIT"}},
		{"a module with attributes", one("#[macro_use]\n#[allow(dead_code)]\nmod a;\nmod b;\nmod user;\n", files{"src/user.rs": "pub fn check() -> u8 {\n    crate::a::LIMIT\n}\n"}), "src/user.rs", []string{"2 src/a.rs::LIMIT"}},
		{"a module that an attribute may redirect", one("#[cfg_attr(unix, path = \"b.rs\")]\nmod a;\nmod user;\n", files{"src/user.rs": "pub fn check() -> u8 {\n    crate::a::LIMIT\n}\n"}), "src/user.rs", nil},
		{"a variant of an enum above", one("mod a;\nmod b;\nmod user;\n", files{"src/user.rs": "pub enum Shade { Round, Flat }\nmod below;\n", "src/user/below.rs": "pub fn check() {\n    let k = super::Shade::Round;\n}\n"}), "src/user/below.rs", []string{"2 src/user.rs::Shade", "2 src/user.rs::Shade.Round"}},
		{"another library re-exports it", two("mod a;\nmod b;\npub use a::*;\n", "use values::LIMIT;\n"+use), "user/src/lib.rs", []string{"1 values/src/a.rs::LIMIT", "3 values/src/a.rs::LIMIT"}},
		{"another library keeps it", two("mod a;\nmod b;\npub(crate) use a::*;\n", "use values::LIMIT;\n"+use), "user/src/lib.rs", nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			requireRustLinksAfterEverySave(t, tc.files, tc.from, graph.EdgeReferences, tc.want)
		})
	}
}

// requireRustLinksAfterEverySave checks where the links of one kind lead from a file, as
// "<line> <target>", in a new index and after a save of each Rust file. A file of files
// without a text does not exist.
func requireRustLinksAfterEverySave(t *testing.T, files map[string]string, from string, kind graph.EdgeKind, want []string) {
	t.Helper()
	tree := make(map[string]string)
	for name, body := range files {
		if body != "" {
			tree["app/"+name] = body
		}
	}
	w := newStartWorkspace(t, tree, languages.NewRustExtractor(), languages.NewTOMLExtractor())
	links := func() []string {
		var out []string
		for e := range w.store.EdgesByKind(kind) {
			if e.FilePath == "app/"+from && strings.HasPrefix(e.To, "app/") {
				out = append(out, fmt.Sprintf("%d %s", e.Line, strings.TrimPrefix(e.To, "app/")))
			}
		}
		slices.Sort(out)
		return slices.Compact(out)
	}
	require.Equal(t, want, links(), "a new index")
	for _, name := range slices.Sorted(maps.Keys(tree)) {
		if !strings.HasSuffix(name, ".rs") {
			continue
		}
		path := filepath.Join(w.repos[0].Path, strings.TrimPrefix(name, "app/"))
		bumpMtime(t, path, tree[name]+"// more\n")
		_, err := w.mi.IncrementalReindexRepo("app", []string{path})
		require.NoError(t, err)
		require.Equal(t, want, links(), "after a save of %s", name)
	}
}
