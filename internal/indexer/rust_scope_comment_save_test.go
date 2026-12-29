//go:build !gortex_indexer_sharded || gortex_indexer_shard1

package indexer

import (
	"fmt"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/zzet/gortex/internal/graph"
	"github.com/zzet/gortex/internal/parser/languages"
)

const rustScopeLoader = `use crate::server::Server;

pub trait Loader {
    fn make(&self) -> i32;
}

pub struct Context {
    server: Server,
}

impl Context {
    fn first(&self) -> i32 {
        self.server.handle()
    }

    fn second(&self) -> crate::meta::Action {
        crate::meta::Action::Load { name: 1 }
    }

    // Local names, not the methods.
    fn third(&self, first: i32) -> i32 {
        let [second] = [first];
        i32::max(second, first)
    }
}

impl<L> Loader for L {
    fn make(&self) -> i32 {
        2
    }
}
`

func rustScopeFiles(source string) map[string]string {
	files := unrelatedRustFiles()
	files["app/src/lib.rs"] = "pub mod loader;\npub mod meta;\npub mod server;\n"
	files["app/src/meta.rs"] = "pub enum Action {\n    Load { name: i32 },\n    Skip,\n}\n"
	files["app/src/server.rs"] = "pub struct Server;\n\nimpl Server {\n    pub fn handle(&self) -> i32 {\n        1\n    }\n}\n"
	files["app/src/loader.rs"] = source
	return files
}

// The Rust scope pass binds the links of this file: a variant, a call through a
// field and the methods of an impl block. A comment changes none of them.
func TestRustCommentSaveKeepsScopeLinks(t *testing.T) {
	// All that the file's nodes have, in both directions.
	links := func(g graph.Store) []string {
		var out []string
		for _, n := range g.GetFileNodes("app/src/loader.rs") {
			for _, e := range append(g.GetOutEdges(n.ID), g.GetInEdges(n.ID)...) {
				out = append(out, fmt.Sprintf("%s:%d %s %s %s", e.From, e.Line, e.Kind, e.To, e.Origin))
			}
		}
		slices.Sort(out)
		return slices.Compact(out)
	}
	for name, source := range map[string]string{"above": "// note\n" + rustScopeLoader, "at the end": rustScopeLoader + "\n// note\n"} {
		t.Run(name, func(t *testing.T) {
			w := newStartWorkspace(t, rustScopeFiles(rustScopeLoader), languages.NewRustExtractor())
			all := strings.Join(links(w.store), "\n")
			for _, target := range []string{"calls app/src/server.rs::Server.handle ", "references app/src/meta.rs::Action.Load ", "overrides app/src/loader.rs::Loader.make "} {
				require.Contains(t, all, target)
			}
			path := filepath.Join(w.repos[0].Path, "src", "loader.rs")
			bumpMtime(t, path, source)
			_, err := w.mi.IncrementalReindexRepo("app", []string{path})
			require.NoError(t, err)
			require.Equal(t, links(newStartWorkspace(t, rustScopeFiles(source), languages.NewRustExtractor()).store), links(w.store), "a new index of the same files")
		})
	}
}

// A step after the index can take back the link of a name that only looks like a
// method. A comment must not bring it back.
func TestRustCommentSaveBindsNoFunctionValueAgain(t *testing.T) {
	w := newStartWorkspace(t, rustScopeFiles(rustScopeLoader), languages.NewRustExtractor())
	const from, to = "app/src/loader.rs::Context.third", "app/src/loader.rs::Context.second"
	require.True(t, w.store.RemoveEdge(from, to, graph.EdgeReferences))
	path := filepath.Join(w.repos[0].Path, "src", "loader.rs")
	bumpMtime(t, path, rustScopeLoader+"\n// note\n")
	_, err := w.mi.IncrementalReindexRepo("app", []string{path})
	require.NoError(t, err)
	for _, e := range w.store.GetOutEdges(from) {
		require.NotEqual(t, to, e.To)
	}
}
