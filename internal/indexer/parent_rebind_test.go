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
	type save = map[string]string
	add := save{"new.ts": newFile + base}
	remove := save{"old.ts": old}
	reimport := save{"sub.ts": strings.Replace(child, "'./old'", "'./new'", 1)}
	both := save{"new.ts": add["new.ts"], "old.ts": remove["old.ts"]}
	initial := func() map[string]string {
		return map[string]string{"old.ts": base + old, "new.ts": newFile, "sub.ts": child}
	}

	assertHierarchy := func(t *testing.T, want, got []string, duplicate bool, step int) {
		t.Helper()
		if !duplicate {
			require.Equalf(t, want, got, "step %d", step)
			return
		}
		// While both definitions exist, the type resolver's bare-name
		// tiebreak may select a different Base in a fresh index than the
		// previously bound one in an incremental index. Compare the same
		// hierarchy after canonicalizing just that ambiguous target; in
		// either index the override must belong to the selected parent.
		canonical := func(edges []string) []string {
			t.Helper()
			require.Len(t, edges, 2, "step %d: exactly one parent and one override", step)
			for _, file := range []string{"old.ts", "new.ts"} {
				parent := "repo/" + file + "::Base"
				if slices.Contains(edges, "repo/sub.ts::Sub -extends-> "+parent) {
					require.Containsf(t, edges, "repo/sub.ts::Sub.run -overrides-> "+parent+".run", "step %d: derived override must follow the actual parent", step)
					out := slices.Clone(edges)
					for i := range out {
						out[i] = strings.Replace(out[i], parent, "repo/duplicate::Base", 1)
					}
					return out
				}
			}
			t.Fatalf("step %d: no Base parent in %v", step, edges)
			return nil
		}
		require.Equalf(t, canonical(want), canonical(got), "step %d", step)
	}
	assertMoved := func(t *testing.T, edges []string) {
		t.Helper()
		require.True(t, slices.ContainsFunc(edges, func(e string) bool {
			return strings.Contains(e, "/sub.ts::Sub.run -overrides-> ") && strings.HasSuffix(e, "/new.ts::Base.run")
		}), "missing derived override after parent moves: %v", edges)
	}
	t.Run("child body-only save keeps prior hierarchy", func(t *testing.T) {
		r := newLinkRepo(t, initial())
		before := parentRebindHierarchy(r.store)
		r.files["sub.ts"] = strings.Replace(child, "return 3", "return 4", 1)
		r.write("sub.ts")
		result, err := r.mi.IncrementalReindexRepo("repo", []string{filepath.Join(r.root, "sub.ts")})
		require.NoError(t, err)
		require.Contains(t, result.DerivedInvalidation.HierarchyUnchanged, "repo/sub.ts")
		require.False(t, result.DerivedInvalidation.Flags.Has(DerivedInvalidatesDeclarations))
		require.Equal(t, before, parentRebindHierarchy(r.store))
	})
	t.Run("same parent remains outside the changed frontier", func(t *testing.T) {
		r := newLinkRepo(t, initial())
		before := parentRebindHierarchy(r.store)
		r.files["old.ts"] += "// no new parent binding\n"
		r.write("old.ts")
		result, err := r.mi.IncrementalReindexRepo("repo", []string{filepath.Join(r.root, "old.ts")})
		require.NoError(t, err)
		require.NotContains(t, result.DerivedInvalidation.TypeIDs, "repo/sub.ts::Sub")
		require.Equal(t, before, parentRebindHierarchy(r.store))
	})
	for name, saves := range map[string][]save{
		"add first/child last":         {add, remove, reimport},
		"remove first/child last":      {remove, add, reimport},
		"add first/child first":        {reimport, add, remove},
		"remove first/child first":     {reimport, remove, add},
		"add first/child between":      {add, reimport, remove},
		"remove first/child between":   {remove, reimport, add},
		"parents together/child first": {reimport, both},
		"parents together/child last":  {both, reimport},
	} {
		t.Run(name+"/primary", func(t *testing.T) {
			r := newLinkRepo(t, initial())
			for i, step := range saves {
				r.save(step)
				want := parentRebindHierarchy(newLinkRepo(t, r.files).store)
				if i == len(saves)-1 {
					assertMoved(t, want)
				}
				duplicate := strings.Contains(r.files["old.ts"], base) && strings.Contains(r.files["new.ts"], base)
				assertHierarchy(t, want, parentRebindHierarchy(r.store), duplicate, i+1)
			}
		})
		t.Run(name+"/linked", func(t *testing.T) {
			f, _, l := mcpChainFixture(t, initial(), false)
			shared := parentRebindHierarchy(f.store)
			files := initial()
			for i, step := range saves {
				mcpEdit(t, l, f, func() {
					for path, text := range step {
						builderWriteFile(t, f.worktree, path, text)
						files[path] = text
					}
				})
				view := chainMaterialize(t, f)
				got := parentRebindHierarchy(view.Reader)
				view.Close()
				want := parentRebindHierarchy(kindParityClean(t, fmt.Sprintf("moved-parent-%d", i+1), f.worktree, builderIndex))
				if i == len(saves)-1 {
					assertMoved(t, want)
				}
				duplicate := strings.Contains(files["old.ts"], base) && strings.Contains(files["new.ts"], base)
				assertHierarchy(t, want, got, duplicate, i+1)
				require.Equal(t, shared, parentRebindHierarchy(f.store), "the shared hierarchy changed")
			}
		})
	}
}

func parentRebindHierarchy(r graph.Reader) []string {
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

func TestMovedParentRebindFrontierIsLimitedToItsChildren(t *testing.T) {
	const base = "export class Base { run() { return 1; } }\n"
	const old = "export function helper() { return 0; }\n"
	const newFile = "export const other = 'x';\n"
	files := map[string]string{
		"old.ts":       base + old,
		"new.ts":       newFile,
		"unrelated.ts": "export class Unrelated { run() { return 2; } }\nexport class Independent extends Unrelated { run() { return 3; } }\n",
	}
	// The changed file's old declaration belongs to the usual extraction frontier.
	// Every other type in this mutation must be a child whose parent was rebound.
	wantTypes := []string{"repo/old.ts::Base"}
	for i := range 200 {
		name := fmt.Sprintf("child%03d.ts", i)
		child := fmt.Sprintf("Sub%03d", i)
		files[name] = fmt.Sprintf("import { Base } from './old';\nexport class %s extends Base { run() { return %d; } }\n", child, i)
		wantTypes = append(wantTypes, "repo/"+name+"::"+child)
	}
	r := newLinkRepo(t, files)
	r.save(map[string]string{"new.ts": newFile + base})
	r.files["old.ts"] = old
	r.write("old.ts")
	result, err := r.mi.IncrementalReindexRepo("repo", []string{filepath.Join(r.root, "old.ts")})
	require.NoError(t, err)
	require.ElementsMatch(t, wantTypes, result.DerivedInvalidation.TypeIDs)
	want := parentRebindHierarchy(newLinkRepo(t, r.files).store)
	require.Equal(t, want, parentRebindHierarchy(r.store))
}
