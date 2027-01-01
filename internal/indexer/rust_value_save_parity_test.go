//go:build !gortex_indexer_sharded || gortex_indexer_shard1

package indexer

import (
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
	"go.uber.org/zap"

	"github.com/zzet/gortex/internal/config"
	"github.com/zzet/gortex/internal/graph"
	"github.com/zzet/gortex/internal/parser"
	"github.com/zzet/gortex/internal/parser/languages"
	"github.com/zzet/gortex/internal/search"
)

// A save that only edits the use lines of a Rust file must re-point the
// struct literals and constant reads bound through those imports at the new
// provider — exactly as a fresh index of the same files does — instead of
// keeping the previous provider. Covers grouped, aliased and glob imports,
// line-shifting edits, removal, restoring a target, and the negatives (an
// unchanged import, a same-file type).
func TestRustValueSaveParityAfterImportOnlyEdits(t *testing.T) {
	const (
		lib = "pub mod a;\npub mod b;\npub mod user;\n"
		a   = "pub struct TaskMeta { pub id: u8 }\npub struct Widget { pub size: u8 }\npub const STEP: u32 = 1;\n"
		b   = "pub struct TaskMeta { pub id: u8 }\npub struct Widget { pub size: u8 }\npub const STEP: u32 = 2;\n"
		run = `pub fn run() -> u32 {
    let meta = TaskMeta { id: 7 };
    let w = Widget { size: 1 };
    STEP + meta.id as u32 + w.size as u32
}
`
		runMeta = `pub fn run() -> u32 {
    let meta = Meta { id: 7 };
    let w = Widget { size: 1 };
    RATE + meta.id as u32 + w.size as u32
}
`
		runLocal = `pub fn run() -> u32 {
    let meta = TaskMeta { id: 7 };
    let local = Local { n: 1 };
    STEP + meta.id as u32 + local.n as u32
}
`
	)
	fromA := "use crate::a::{TaskMeta, STEP, Widget};\n\n"
	fromB := "use crate::b::{TaskMeta, STEP, Widget};\n\n"
	type save struct {
		body   string
		want   []string // exact snapshot entries that must be present after the save
		forbid []string // snapshot entries that must be gone (no stale provider)
	}
	aValues := []string{"instantiates repo/src/a.rs::TaskMeta", "instantiates repo/src/a.rs::Widget", "references repo/src/a.rs::STEP"}
	bValues := []string{"instantiates repo/src/b.rs::TaskMeta", "instantiates repo/src/b.rs::Widget", "references repo/src/b.rs::STEP"}
	for _, tc := range []struct {
		name  string
		first string // user.rs at the cold index
		saves []save
	}{
		{"grouped provider switch", fromA + run, []save{
			{fromB + run, bValues, aValues},
		}},
		{"grouped import expands and shifts the body", fromA + run, []save{
			{"use crate::b::{\n    TaskMeta,\n    STEP,\n    Widget,\n};\n\n" + run, bValues, aValues},
		}},
		{"aliased provider switch", fromA + run, []save{
			{"use crate::b::TaskMeta as Meta;\nuse crate::b::STEP as RATE;\nuse crate::b::Widget;\n\n" + runMeta, bValues, aValues},
		}},
		{"glob provider switch", "use crate::a::*;\n\n" + run, []save{
			{"use crate::b::*;\n\n" + run, bValues, aValues},
		}},
		{"import removed", fromA + run, []save{
			{run, nil, aValues},
		}},
		{"target restored after removal", fromA + run, []save{
			{run, nil, aValues},
			{fromB + run,
				[]string{"instantiates repo/src/b.rs::TaskMeta", "references repo/src/b.rs::STEP"},
				[]string{"instantiates repo/src/a.rs::TaskMeta", "references repo/src/a.rs::STEP"}},
		}},
		{"body edit with the import unchanged", fromA + run, []save{
			{fromA + strings.Replace(run, "id: 7", "id: 8", 1), aValues, nil},
		}},
		{"same-file type stays put on a provider switch",
			"use crate::a::{TaskMeta, STEP};\nstruct Local { pub n: u8 }\n\n" + runLocal, []save{
				{"use crate::b::{TaskMeta, STEP};\nstruct Local { pub n: u8 }\n\n" + runLocal,
					[]string{"instantiates repo/src/b.rs::TaskMeta", "references repo/src/b.rs::STEP", "instantiates repo/src/user.rs::Local"},
					[]string{"instantiates repo/src/a.rs::TaskMeta", "references repo/src/a.rs::STEP"}},
			}},
	} {
		for _, entry := range []string{"batch", "file"} {
			t.Run(tc.name+"/"+entry, func(t *testing.T) {
				root := t.TempDir()
				write := func(name, body string) string {
					path := filepath.Join(root, "src", name)
					require.NoError(t, os.MkdirAll(filepath.Dir(path), 0o755))
					require.NoError(t, os.WriteFile(path, []byte(body), 0o600))
					return path
				}
				type edgeReader interface{ GetOutEdges(string) []*graph.Edge }
				snapshot := func(store edgeReader) []string {
					set := make(map[string]struct{})
					for _, edge := range store.GetOutEdges("repo/src/user.rs::run") {
						switch edge.Kind {
						case graph.EdgeInstantiates:
							set["instantiates "+edge.To] = struct{}{}
						case graph.EdgeReferences, graph.EdgeReads:
							set["references "+edge.To] = struct{}{}
						}
					}
					out := make([]string, 0, len(set))
					for entry := range set {
						out = append(out, entry)
					}
					slices.Sort(out)
					return out
				}
				index := func() (*MultiIndexer, edgeReader) {
					cm := newTestConfigManager(t)
					cm.Global().ReplaceRepos([]config.RepoEntry{{Path: root, Name: "repo"}})
					store := openTestSqlite(t)
					reg := parser.NewRegistry()
					reg.Register(languages.NewRustExtractor())
					mi := NewMultiIndexer(store, reg, search.NewNull(), cm, zap.NewNop())
					_, err := mi.IndexAll()
					require.NoError(t, err)
					mi.ResetBatch()
					return mi, store
				}
				write("lib.rs", lib)
				write("a.rs", a)
				write("b.rs", b)
				write("user.rs", tc.first)
				mi, store := index()
				before := snapshot(store)
				// The cold index binds the literals and the constant.
				for _, want := range []string{"instantiates repo/src/a.rs::TaskMeta", "references repo/src/a.rs::STEP"} {
					require.Contains(t, before, want, "cold index")
				}
				if strings.Contains(tc.first, "struct Local") {
					require.Contains(t, before, "instantiates repo/src/user.rs::Local", "cold index")
				}
				for _, step := range tc.saves {
					path := write("user.rs", step.body)
					if entry == "batch" {
						_, err := mi.IncrementalReindexRepo("repo", []string{path})
						require.NoError(t, err)
					} else {
						require.NoError(t, mi.GetIndexer("repo").IndexFile(path))
					}
					got := snapshot(store)
					for _, want := range step.want {
						require.Contains(t, got, want, "after save")
					}
					for _, stale := range step.forbid {
						require.NotContains(t, got, stale, "stale previous provider")
					}
					_, freshStore := index()
					require.Equal(t, snapshot(freshStore), got, "a new index of the same files")
				}
			})
		}
	}
}

// The same import-only provider switch across Cargo crates: both path
// dependencies declare a TaskMeta and a STEP, and changing only the use
// line of the caller must move the literal and the constant read to the
// other crate, exactly as a fresh index binds them.
func TestRustValueSaveParityAcrossCratesAfterImportOnlyEdit(t *testing.T) {
	const (
		callerA = "use alpha::{TaskMeta, STEP};\n\npub fn run() -> u32 {\n    let meta = TaskMeta { id: 7 };\n    STEP + meta.id as u32\n}\n"
		callerB = "use beta::{TaskMeta, STEP};\n\npub fn run() -> u32 {\n    let meta = TaskMeta { id: 7 };\n    STEP + meta.id as u32\n}\n"
		alphaLn = "instantiates repo/alpha/src/lib.rs::TaskMeta"
		alphaCn = "references repo/alpha/src/lib.rs::STEP"
		betaLn  = "instantiates repo/beta/src/lib.rs::TaskMeta"
		betaCn  = "references repo/beta/src/lib.rs::STEP"
	)
	for _, entry := range []string{"batch", "file"} {
		t.Run("crate switch/"+entry, func(t *testing.T) {
			root := t.TempDir()
			write := func(rel, body string) string {
				path := filepath.Join(root, filepath.FromSlash(rel))
				require.NoError(t, os.MkdirAll(filepath.Dir(path), 0o755))
				require.NoError(t, os.WriteFile(path, []byte(body), 0o600))
				return path
			}
			type edgeReader interface{ GetOutEdges(string) []*graph.Edge }
			snapshot := func(store edgeReader) []string {
				set := make(map[string]struct{})
				for _, edge := range store.GetOutEdges("repo/app/src/main.rs::run") {
					switch edge.Kind {
					case graph.EdgeInstantiates:
						set["instantiates "+edge.To] = struct{}{}
					case graph.EdgeReferences, graph.EdgeReads:
						set["references "+edge.To] = struct{}{}
					}
				}
				out := make([]string, 0, len(set))
				for entry := range set {
					out = append(out, entry)
				}
				slices.Sort(out)
				return out
			}
			index := func() (*MultiIndexer, edgeReader) {
				cm := newTestConfigManager(t)
				cm.Global().ReplaceRepos([]config.RepoEntry{{Path: root, Name: "repo"}})
				store := openTestSqlite(t)
				reg := parser.NewRegistry()
				reg.Register(languages.NewRustExtractor())
				reg.Register(languages.NewTOMLExtractor())
				mi := NewMultiIndexer(store, reg, search.NewNull(), cm, zap.NewNop())
				_, err := mi.IndexAll()
				require.NoError(t, err)
				mi.ResetBatch()
				return mi, store
			}
			write("Cargo.toml", "[workspace]\nmembers = [\"app\", \"alpha\", \"beta\"]\n")
			write("alpha/Cargo.toml", "[package]\nname = \"alpha\"\n")
			write("beta/Cargo.toml", "[package]\nname = \"beta\"\n")
			write("app/Cargo.toml", "[package]\nname = \"app\"\n[dependencies]\nalpha = { path = \"../alpha\" }\nbeta = { path = \"../beta\" }\n")
			write("alpha/src/lib.rs", "pub struct TaskMeta { pub id: u8 }\npub const STEP: u32 = 1;\n")
			write("beta/src/lib.rs", "pub struct TaskMeta { pub id: u8 }\npub const STEP: u32 = 2;\n")
			write("app/src/main.rs", callerA)
			mi, store := index()
			before := snapshot(store)
			require.Contains(t, before, alphaLn, "cold index")
			require.Contains(t, before, alphaCn, "cold index")
			path := write("app/src/main.rs", callerB)
			if entry == "batch" {
				_, err := mi.IncrementalReindexRepo("repo", []string{path})
				require.NoError(t, err)
			} else {
				require.NoError(t, mi.GetIndexer("repo").IndexFile(path))
			}
			got := snapshot(store)
			require.Contains(t, got, betaLn, "after save")
			require.Contains(t, got, betaCn, "after save")
			require.NotContains(t, got, alphaLn, "stale previous provider")
			require.NotContains(t, got, alphaCn, "stale previous provider")
			_, freshStore := index()
			require.Equal(t, snapshot(freshStore), got, "a new index of the same files")
		})
	}
}
