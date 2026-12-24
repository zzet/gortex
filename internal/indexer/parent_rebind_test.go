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
)

func TestMovedParentRebindsDerivedHierarchy(t *testing.T) {
	const (
		base    = "export class Base { run() { return 1; } }\n"
		old     = "export function helper() { return 0; }\n"
		newFile = "export const other = 'x';\n"
		child   = "import { Base } from './old';\nexport class Sub extends Base { run() { return 3; } }\n"
	)
	type save struct{ path, text string }
	add := save{"new.ts", newFile + base}
	remove := save{"old.ts", old}
	reimport := save{"sub.ts", strings.Replace(child, "'./old'", "'./new'", 1)}
	initial := func() map[string]string {
		return map[string]string{"old.ts": base + old, "new.ts": newFile, "sub.ts": child}
	}
	hierarchy := func(r graph.Reader) []string {
		var edges []string
		for _, kind := range []graph.EdgeKind{graph.EdgeExtends, graph.EdgeImplements, graph.EdgeOverrides} {
			for e := range r.EdgesByKind(kind) {
				if e != nil {
					edges = append(edges, fmt.Sprintf("%s -%s-> %s", e.From, kind, e.To))
				}
			}
		}
		slices.Sort(edges)
		return edges
	}
	assertMoved := func(t *testing.T, edges []string) {
		t.Helper()
		require.True(t, slices.ContainsFunc(edges, func(e string) bool {
			return strings.Contains(e, "/sub.ts::Sub.run -overrides-> ") && strings.HasSuffix(e, "/new.ts::Base.run")
		}), "missing derived override after parent moves: %v", edges)
	}
	t.Run("same parent remains outside the changed frontier", func(t *testing.T) {
		r := newLinkRepo(t, initial())
		before := hierarchy(r.store)
		r.files["old.ts"] += "// no new parent binding\n"
		r.write("old.ts")
		result, err := r.mi.IncrementalReindexRepo("repo", []string{filepath.Join(r.root, "old.ts")})
		require.NoError(t, err)
		require.NotContains(t, result.DerivedInvalidation.TypeIDs, "repo/sub.ts::Sub")
		require.Equal(t, before, hierarchy(r.store))
	})
	for name, saves := range map[string][]save{"add first": {add, remove, reimport}, "remove first": {remove, add, reimport}} {
		t.Run(name+"/primary", func(t *testing.T) {
			r := newLinkRepo(t, initial())
			for _, step := range saves {
				r.save(map[string]string{step.path: step.text})
			}
			want := hierarchy(newLinkRepo(t, r.files).store)
			assertMoved(t, want)
			require.Equal(t, want, hierarchy(r.store))
		})
		t.Run(name+"/linked", func(t *testing.T) {
			f, _, l := mcpChainFixture(t, initial(), false)
			shared := hierarchy(f.store)
			for _, step := range saves {
				mcpEdit(t, l, f, func() { builderWriteFile(t, f.worktree, step.path, step.text) })
			}
			view := chainMaterialize(t, f)
			defer view.Close()
			want := hierarchy(kindParityClean(t, "moved-parent", f.worktree, builderIndex))
			assertMoved(t, want)
			require.Equal(t, want, hierarchy(view.Reader))
			require.Equal(t, shared, hierarchy(f.store), "the shared hierarchy changed")
		})
	}
}
