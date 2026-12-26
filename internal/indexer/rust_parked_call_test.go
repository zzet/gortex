//go:build !gortex_indexer_sharded || gortex_indexer_shard1

package indexer

import (
	"fmt"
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

// A save that changes the signature of a Rust function leaves the calls alone
// that other files make to it, by a path or by the name they import, as a new
// index of the same files does. So does one that changes another function of
// that name in the file.
func TestSaveKeepsRustCallsIntoTheFile(t *testing.T) {
	const (
		builder = `pub struct Builder;
impl Builder {
    pub fn create() -> Builder { Builder }
}

pub struct Pool;
impl Pool {
    pub fn start() -> Pool { Pool }
}

pub struct Queue;
impl Queue {
    pub fn start() -> Queue { Queue }
}

pub fn helper() -> u8 { 1 }
`
		caller = `use crate::builder::{helper, Builder, Pool, Queue};

pub fn run() {
    Builder::create();
    Pool::start();
    Queue::start();
    crate::builder::helper();
    helper();
}
`
		create = "4 repo/src/builder.rs::Builder.create ast_resolved 0.90"
		pool   = "5 repo/src/builder.rs::Pool.start ast_resolved 0.90"
		queue  = "6 repo/src/builder.rs::Queue.start ast_resolved 0.90"
		helper = "7 repo/src/builder.rs::helper ast_inferred 0.75"
		bare   = "8 repo/src/builder.rs::helper ast_resolved 0.90"
		open   = "4 unresolved::create  0.00"
		// A second type with the name and the function of the first.
		inner = "pub mod inner {\n    pub struct Builder;\n    impl Builder {\n        pub fn create() -> u8 { 1 }\n    }\n}\n"
	)
	edit := func(from, to string) string {
		require.Contains(t, builder, from)
		return strings.Replace(builder, from, to, 1)
	}
	kept, lost := []string{create, pool, queue, helper, bare}, []string{open, pool, queue, helper, bare}
	for _, tc := range []struct {
		name, edited string
		want         []string
		other        string // what other.rs has after the save
	}{
		{"another result type", edit("create() -> Builder", "create() -> Pool"), kept, ""},
		{"one more parameter", edit("create()", "create(size: u8)"), kept, ""},
		{"another result type of one of two types", edit("start() -> Pool", "start() -> Queue"), kept, ""},
		{"a third type with the name", builder + "\npub struct Third;\nimpl Third {\n    pub fn start() -> Third { Third }\n}\n", kept, ""},
		{"another result type of a function of the module", edit("helper() -> u8", "helper() -> u16"), kept, ""},
		// The new ones are not what the calling file imports. A new index does
		// not go by that and leaves these calls open.
		{"while another file gets the same names", strings.Replace(edit("create() -> Builder", "create() -> Pool"), "helper() -> u8", "helper() -> u16", 1), kept,
			"pub struct Builder;\nimpl Builder {\n    pub fn create() -> u8 { 1 }\n}\npub fn helper() -> u8 { 1 }\n"},
		{"renamed", edit("create()", "make()"), lost, ""},
		{"removed", edit("    pub fn create() -> Builder { Builder }\n", ""), lost, ""},
		// The plain ID may mean the other type now.
		{"declared by a type of the same name before it", inner + builder, lost, ""},
		{"declared by a type of the same name after it", builder + inner, lost, ""},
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
				index := func() (*MultiIndexer, func() []string) {
					cm := newTestConfigManager(t)
					cm.Global().ReplaceRepos([]config.RepoEntry{{Path: root, Name: "repo"}})
					store := openTestSqlite(t)
					reg := parser.NewRegistry()
					reg.Register(languages.NewRustExtractor())
					mi := NewMultiIndexer(store, reg, search.NewNull(), cm, zap.NewNop())
					_, err := mi.IndexAll()
					require.NoError(t, err)
					mi.ResetBatch()
					return mi, func() (out []string) {
						for _, edge := range store.GetOutEdges("repo/src/call.rs::run") {
							if edge.Kind != graph.EdgeCalls {
								continue
							}
							out = append(out, fmt.Sprintf("%d %s %s %.2f", edge.Line, edge.To, edge.Origin, edge.Confidence))
							for key := range edge.Meta {
								require.False(t, strings.HasPrefix(key, "restub_"), "%s keeps %s", edge.To, key)
							}
						}
						slices.Sort(out)
						return out
					}
				}
				write("lib.rs", "pub mod builder;\npub mod call;\npub mod other;\n")
				write("call.rs", caller)
				write("other.rs", "")
				write("builder.rs", builder)
				mi, calls := index()
				require.Equal(t, kept, calls())
				paths := []string{write("builder.rs", tc.edited)}
				if tc.other != "" {
					paths = append(paths, write("other.rs", tc.other))
				}
				if entry == "batch" {
					_, err := mi.IncrementalReindexRepo("repo", paths)
					require.NoError(t, err)
				} else {
					for _, path := range slices.Backward(paths) {
						require.NoError(t, mi.GetIndexer("repo").IndexFile(path))
					}
				}
				require.Equal(t, tc.want, calls())
				if tc.other == "" {
					_, fresh := index()
					require.Equal(t, fresh(), calls(), "a new index of the same files")
				}
			})
		}
	}
}
