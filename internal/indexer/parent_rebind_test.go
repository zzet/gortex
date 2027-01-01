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
	"github.com/zzet/gortex/internal/graph/store_sqlite"
	"github.com/zzet/gortex/internal/resolver"
)

// A change to the import alone must move both the parent and the method
// it overrides. The unedited checkout must keep its own choice of parent.
func TestImportedParentWithDuplicateName(t *testing.T) {
	const jsBase = "export class Base { run() { return 1; } }\n"
	const jsSub = "import { Base } from './b2';\nexport class Sub extends Base { run() { return 3; } }\n"
	for _, tc := range []struct {
		lang, child, path, base, sub, method string
		kind                                 graph.EdgeKind
	}{
		{"typescript", "sub.ts", "b2.ts", jsBase, jsSub, "run", graph.EdgeExtends},
		{"javascript", "sub.js", "b2.js", jsBase, jsSub, "run", graph.EdgeExtends},
		{"python", "sub.py", "b2.py", "class Base:\n    def run(self): return 1\n",
			"from b2 import Base\nclass Sub(Base):\n    def run(self): return 3\n", "run", graph.EdgeExtends},
		{"go", "sub.go", "b2/base.go", "package base\ntype Base struct{}\nfunc (Base) Run() {}\n",
			"package sub\nimport base \"example.org/m/b2\"\ntype Sub struct { base.Base }\nfunc (Sub) Run() {}\n", "Run", graph.EdgeComposes},
	} {
		first := func(s string) string { return strings.Replace(s, "b2", "b1", 1) }
		tree := map[string]string{tc.path: tc.base, first(tc.path): tc.base, tc.child: tc.sub}
		if tc.lang == "go" {
			tree["go.mod"] = "module example.org/m\n\ngo 1.23\n"
		}
		check := func(t *testing.T, g graph.Reader, file string) {
			t.Helper()
			parent, child := "repo/"+file+"::Base", "repo/"+tc.child+"::Sub"
			for _, pair := range []struct {
				kind     graph.EdgeKind
				from, to string
			}{
				{tc.kind, child, parent},
				{graph.EdgeOverrides, child + "." + tc.method, parent + "." + tc.method},
			} {
				var targets []string
				for _, e := range g.GetOutEdgesByNodeIDs([]string{pair.from})[pair.from] {
					if e.Kind == pair.kind {
						targets = append(targets, e.To)
					}
				}
				require.Equalf(t, []string{pair.to}, targets, "%s %s", pair.from, pair.kind)
			}
		}
		t.Run(tc.lang+"/primary", func(t *testing.T) {
			r := newLinkRepo(t, tree)
			check(t, r.store, tc.path)
			// An unresolved import must fall back to the usual name ranking.
			r.save(map[string]string{tc.child: strings.Replace(tc.sub, "b2", "missing", 1)})
			check(t, r.store, first(tc.path))
			r.save(map[string]string{tc.child: tc.sub})
			check(t, r.store, tc.path)
			r.save(map[string]string{tc.child: first(tc.sub)})
			check(t, r.store, first(tc.path))
			r.save(map[string]string{tc.child: tc.sub})
			check(t, r.store, tc.path)
		})
		t.Run(tc.lang+"/linked", func(t *testing.T) {
			f, _, l := mcpChainFixture(t, tree, false)
			mcpEdit(t, l, f, func() {
				builderWriteFile(t, f.worktree, tc.child, first(tc.sub))
			})
			view := chainMaterialize(t, f)
			defer view.Close()
			check(t, view.Reader, first(tc.path))
			check(t, kindParityClean(t, "imported-parent", f.worktree, builderIndex), first(tc.path))
			check(t, f.store, tc.path)
		})
	}
}

// Bare Go hierarchy references must prefer the caller's package, even
// when an ordinary package and an external test package share a directory.
func TestGoExternalTestPackageEmbeddedHierarchy(t *testing.T) {
	const app = "package gopkg\ntype Base struct{}\nfunc (Base) Run() {}\ntype BaseIface interface { Run() }\n"
	const definitions = "type Base struct{}\nfunc (Base) Run() {}\ntype BaseIface interface { Run() }\n"
	const child = "type Top struct { Base }\nfunc (Top) Run() {}\ntype Local Base\ntype LocalIface interface { BaseIface }\ntype Qualified gopkg.Base\ntype QualifiedEmbed struct { gopkg.Base }\n"
	for _, sameFile := range []bool{true, false} {
		name := "cross_file"
		parentFile := "gopkg/base_test.go"
		tree := map[string]string{
			"go.mod":            "module example.org/m\n\ngo 1.23\n",
			"gopkg/app.go":      app,
			"gopkg/top_test.go": "package gopkg_test\nimport \"example.org/m/gopkg\"\n",
		}
		if sameFile {
			name = "same_file"
			parentFile = "gopkg/top_test.go"
			tree["gopkg/top_test.go"] += definitions
		} else {
			tree[parentFile] = "package gopkg_test\n" + definitions
		}
		tree["gopkg/top_test.go"] += child
		t.Run(name, func(t *testing.T) {
			r := newLinkRepo(t, tree)
			parent := "repo/" + parentFile + "::Base"
			appParent := "repo/gopkg/app.go::Base"
			const topFile = "repo/gopkg/top_test.go::"
			check := func(topParent, localParent, interfaceParent string) {
				t.Helper()
				for _, pair := range []struct {
					kind     graph.EdgeKind
					from, to string
				}{
					{graph.EdgeComposes, topFile + "Top", topParent},
					{graph.EdgeOverrides, topFile + "Top.Run", topParent + ".Run"},
					{graph.EdgeExtends, topFile + "Local", localParent},
					{graph.EdgeComposes, topFile + "LocalIface", interfaceParent},
					{graph.EdgeExtends, topFile + "Qualified", appParent},
					{graph.EdgeComposes, topFile + "QualifiedEmbed", appParent},
				} {
					var targets []string
					for _, e := range r.store.GetOutEdgesByNodeIDs([]string{pair.from})[pair.from] {
						if e.Kind == pair.kind {
							targets = append(targets, e.To)
						}
					}
					require.Equalf(t, []string{pair.to}, targets, "%s %s", pair.from, pair.kind)
				}
			}
			interfaceParent := "repo/" + parentFile + "::BaseIface"
			check(parent, parent, interfaceParent)
			qualified := strings.NewReplacer(
				"type Top struct { Base }", "type Top struct { gopkg.Base }",
				"type Local Base", "type Local gopkg.Base",
				"type LocalIface interface { BaseIface }", "type LocalIface interface { gopkg.BaseIface }",
			).Replace(tree["gopkg/top_test.go"])
			r.save(map[string]string{"gopkg/top_test.go": qualified})
			check(appParent, appParent, "repo/gopkg/app.go::BaseIface")
			r.save(map[string]string{"gopkg/top_test.go": tree["gopkg/top_test.go"]})
			check(parent, parent, interfaceParent)
			if sameFile {
				return
			}
			targets := func(from string, kind graph.EdgeKind) []string {
				t.Helper()
				var got []string
				for _, e := range r.store.GetOutEdgesByNodeIDs([]string{from})[from] {
					if e.Kind == kind {
						got = append(got, e.To)
					}
				}
				return got
			}
			r.save(map[string]string{parentFile: ""})
			for _, pair := range []struct {
				from string
				kind graph.EdgeKind
				to   []string
			}{
				{topFile + "Top", graph.EdgeComposes, []string{"unresolved::Base"}},
				{topFile + "Top.Run", graph.EdgeOverrides, nil},
				{topFile + "Local", graph.EdgeExtends, []string{"unresolved::Base"}},
				{topFile + "LocalIface", graph.EdgeComposes, []string{"unresolved::BaseIface"}},
				{topFile + "Qualified", graph.EdgeExtends, []string{appParent}},
				{topFile + "QualifiedEmbed", graph.EdgeComposes, []string{appParent}},
			} {
				require.Equalf(t, pair.to, targets(pair.from, pair.kind), "absent parent: %s %s", pair.from, pair.kind)
			}
			r.save(map[string]string{parentFile: tree[parentFile]})
			check(parent, parent, interfaceParent)
			storePath := r.store.Path()
			require.NoError(t, r.store.Close())
			reopened, err := store_sqlite.Open(storePath)
			require.NoError(t, err)
			t.Cleanup(func() { _ = reopened.Close() })
			r.store = reopened
			check(parent, parent, interfaceParent)
		})
	}
}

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
	t.Run("unrelated import keeps prior hierarchy", func(t *testing.T) {
		r := newLinkRepo(t, initial())
		before := parentRebindHierarchy(r.store)
		r.files["sub.ts"] = "import { other } from './new';\n" + child
		r.write("sub.ts")
		result, err := r.mi.IncrementalReindexRepo("repo", []string{filepath.Join(r.root, "sub.ts")})
		require.NoError(t, err)
		require.True(t, result.DerivedInvalidation.Flags.Has(DerivedInvalidatesImports))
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

// An import-only save whose first binding pass cannot complete has to carry
// the parent's hierarchy invalidation through the pending retry. The retry
// cannot recover the pre-eviction concrete target from the replacement rows.
func TestRefusedParentBindingQueuesHierarchyRetry(t *testing.T) {
	for _, reportDropped := range []bool{false, true} {
		t.Run(fmt.Sprintf("reports_dropped_%t", reportDropped), func(t *testing.T) {
			testRefusedParentBindingQueuesHierarchyRetry(t, reportDropped)
		})
	}
}

func testRefusedParentBindingQueuesHierarchyRetry(t *testing.T, reportDropped bool) {
	const child = "import { Base } from './old';\nexport class Sub extends Base { run() {return 3;} }\n"
	r := newLinkRepo(t, map[string]string{
		"old.ts": "export class Base { run() {return 1;} }\n",
		"new.ts": "export const other = 'x';\n",
		"sub.ts": child,
	})
	const id = "repo/sub.ts::Sub"
	parent := func() string {
		for _, edge := range r.store.GetOutEdgesByNodeIDs([]string{id})[id] {
			if edge.Kind == graph.EdgeExtends {
				return edge.To
			}
		}
		return ""
	}
	require.Equal(t, "repo/old.ts::Base", parent())
	idx := r.mi.GetIndexer("repo")
	idx.incrementalResolveFilesHook = func(files []string) *resolver.ResolveStats {
		stats := &resolver.ResolveStats{WriteRefused: true}
		if reportDropped {
			stats.DroppedFiles = files
		}
		return stats
	}
	r.files["sub.ts"] = "import { other } from './new';\n" + child
	r.write("sub.ts")
	path := filepath.Join(r.root, "sub.ts")
	failed, err := r.mi.IncrementalReindexRepo("repo", []string{path})
	idx.incrementalResolveFilesHook = nil
	require.NoError(t, err)
	require.True(t, failed.ResolutionWriteRefused)
	require.True(t, idx.hasPendingResolutionRetry())
	require.True(t, graph.IsUnresolvedTarget(parent()), "the original concrete parent is no longer available to the retry")
	require.True(t, failed.DerivedInvalidation.Flags.Has(DerivedInvalidatesDeclarations), "retry must retain hierarchy invalidation when the old parent's binding is no longer known")
	require.Empty(t, failed.DerivedInvalidation.HierarchyUnchanged)
	// This is an inert retry: no second parse can recover the old target.
	repaired, err := r.mi.IncrementalReindexRepo("repo", []string{path})
	require.NoError(t, err)
	require.False(t, repaired.ResolutionWriteRefused)
	require.False(t, idx.hasPendingResolutionRetry())
	require.True(t, repaired.DerivedInvalidation.Flags.Has(DerivedInvalidatesDeclarations))
	require.Equal(t, "repo/old.ts::Base", parent())
	require.Equal(t, parentRebindHierarchy(newLinkRepo(t, r.files).store), parentRebindHierarchy(r.store))
}

// A full retry inherited from an unrelated file bypasses the scoped parent
// comparison. The saved child still needs hierarchy inference from its
// indeterminate old binding, even when the full resolver succeeds.
func TestFullRetryRetainsSavedParentHierarchy(t *testing.T) {
	const child = "import { Base } from './old';\nexport class Sub extends Base { run() {return 3;} }\n"
	initial := map[string]string{
		"old.ts": "export class Base { run() {return 1;} }\n",
		"new.ts": "export const other = 'x';\n",
		"sub.ts": child,
	}
	updated := "import { other } from './new';\n" + child
	verify := func(t *testing.T, result *IndexResult, idx *Indexer, prefix string) {
		t.Helper()
		require.True(t, result.retriedResolution)
		require.False(t, result.ResolutionWriteRefused)
		require.False(t, idx.hasPendingResolutionRetry())
		require.True(t, result.DerivedInvalidation.Flags.Has(DerivedInvalidatesImports))
		require.True(t, result.DerivedInvalidation.Flags.Has(DerivedInvalidatesDeclarations))
		require.Contains(t, result.DerivedInvalidation.TypeIDs, prefix+"sub.ts::Sub")
		require.Empty(t, result.DerivedInvalidation.HierarchyUnchanged)
	}
	for _, inline := range []bool{false, true} {
		t.Run(fmt.Sprintf("standalone_inline_%t", inline), func(t *testing.T) {
			root := t.TempDir()
			for name, content := range initial {
				writeFile(t, filepath.Join(root, name), content)
			}
			idx, store := newSQLiteIndexer(t)
			_, err := idx.Index(root)
			require.NoError(t, err)
			before := parentRebindHierarchy(store)
			require.Contains(t, before, "sub.ts::Sub -extends-> old.ts::Base")
			idx.recordPendingResolutionRetry([]string{"new.ts"}, true, DerivedInvalidationPlan{Files: []string{"new.ts"}})
			path := filepath.Join(root, "sub.ts")
			writeFile(t, path, updated)
			mode := incrementalPathMode{detectDeletions: true, forceExplicitFiles: true}
			var result *IndexResult
			if inline {
				result, err = idx.incrementalReindexPathsMode(root, []string{path}, mode)
			} else {
				result, err = idx.incrementalWatcherPaths(root, []string{path}, mode)
			}
			require.NoError(t, err)
			verify(t, result, idx, "")
			require.Equal(t, before, parentRebindHierarchy(store))
		})
	}
	t.Run("multi", func(t *testing.T) {
		r := newLinkRepo(t, initial)
		idx := r.mi.GetIndexer("repo")
		before := parentRebindHierarchy(r.store)
		require.Contains(t, before, "repo/sub.ts::Sub -extends-> repo/old.ts::Base")
		idx.recordPendingResolutionRetry([]string{"repo/new.ts"}, true, DerivedInvalidationPlan{Files: []string{"repo/new.ts"}})
		r.files["sub.ts"] = updated
		r.write("sub.ts")
		result, err := r.mi.IncrementalReindexRepo("repo", []string{filepath.Join(r.root, "sub.ts")})
		require.NoError(t, err)
		verify(t, result, idx, "repo/")
		require.Equal(t, before, parentRebindHierarchy(r.store))
	})
}

func TestUnrelatedCSharpPartialImportKeepsPriorHierarchy(t *testing.T) {
	const fragment = "namespace App;\npublic partial class Box : IBox { public void B() {} }\n"
	for _, duplicate := range []bool{false, true} {
		t.Run(fmt.Sprintf("duplicate_parent_%t", duplicate), func(t *testing.T) {
			canonical := "namespace App;\npublic partial class Box { public void A() {} }\n"
			if duplicate {
				canonical = strings.Replace(canonical, "class Box {", "class Box : IBox {", 1)
			}
			r := newLinkRepo(t, map[string]string{
				"A.cs": canonical, "B.cs": fragment,
				"IBox.cs": "namespace App;\npublic interface IBox {}\n",
			})
			const owner = "repo/A.cs::Box"
			const child = "repo/B.cs::Box"
			require.Equal(t, owner, r.store.GetNode(child).Meta["partial_merged_into"])
			require.True(t, slices.ContainsFunc(r.store.GetOutEdgesByNodeIDs([]string{owner})[owner], func(e *graph.Edge) bool {
				return e.Kind == graph.EdgeImplements && e.To == "repo/IBox.cs::IBox"
			}))
			before := parentRebindHierarchy(r.store)
			oldHierarchy := storedDerivedFingerprints(r.store.GetFileNodesByPaths([]string{"repo/B.cs"})["repo/B.cs"]).hierarchy
			r.files["B.cs"] = "using System.Text;\n" + fragment
			r.write("B.cs")
			result, err := r.mi.IncrementalReindexRepo("repo", []string{filepath.Join(r.root, "B.cs")})
			require.NoError(t, err)
			require.True(t, result.DerivedInvalidation.Flags.Has(DerivedInvalidatesImports))
			newHierarchy := storedDerivedFingerprints(r.store.GetFileNodesByPaths([]string{"repo/B.cs"})["repo/B.cs"]).hierarchy
			require.Contains(t, result.DerivedInvalidation.HierarchyUnchanged, "repo/B.cs", "fingerprints equal: %t; plan: %+v", oldHierarchy == newHierarchy, result.DerivedInvalidation)
			require.False(t, result.DerivedInvalidation.Flags.Has(DerivedInvalidatesDeclarations))
			require.False(t, result.DerivedInvalidation.CSharpHierarchyChanged)
			require.Equal(t, before, parentRebindHierarchy(r.store))
		})
	}
}

func TestUnrelatedCSharpPartialImportOnFirstPartKeepsPriorHierarchy(t *testing.T) {
	const canonical = "namespace App;\npublic partial class Box { public void A() {} }\n"
	const fragment = "namespace App;\npublic partial class Box : IBox { public void B() {} }\n"
	r := newLinkRepo(t, map[string]string{
		"A.cs": canonical, "B.cs": fragment,
		"IBox.cs": "namespace App;\npublic interface IBox {}\n",
	})
	require.Equal(t, "repo/A.cs::Box", r.store.GetNode("repo/B.cs::Box").Meta["partial_merged_into"])
	before := parentRebindHierarchy(r.store)
	r.files["A.cs"] = "using System.Text;\n" + canonical
	r.write("A.cs")
	result, err := r.mi.IncrementalReindexRepo("repo", []string{filepath.Join(r.root, "A.cs")})
	require.NoError(t, err)
	require.True(t, result.DerivedInvalidation.Flags.Has(DerivedInvalidatesImports))
	require.Contains(t, result.DerivedInvalidation.HierarchyUnchanged, "repo/A.cs", "plan: %+v", result.DerivedInvalidation)
	require.False(t, result.DerivedInvalidation.Flags.Has(DerivedInvalidatesDeclarations))
	require.False(t, result.DerivedInvalidation.CSharpHierarchyChanged)
	require.Equal(t, before, parentRebindHierarchy(r.store))
}

func TestUnrelatedImportKeepsEmbeddedParentHierarchy(t *testing.T) {
	const child = "package p\ntype Sub struct { Base }\nfunc (Sub) Run() {}\n"
	r := newLinkRepo(t, map[string]string{
		"base.go": "package p\ntype Base struct{}\nfunc (Base) Run() {}\n",
		"sub.go":  child,
	})
	const id = "repo/sub.go::Sub"
	parents := func() []string {
		var targets []string
		for _, edge := range r.store.GetOutEdgesByNodeIDs([]string{id})[id] {
			if edge.Kind == graph.EdgeComposes {
				targets = append(targets, edge.To)
			}
		}
		return targets
	}
	require.Equal(t, []string{"repo/base.go::Base"}, parents())
	before := parentRebindHierarchy(r.store)
	r.files["sub.go"] = strings.Replace(child, "package p\n", "package p\nimport _ \"fmt\"\n", 1)
	r.write("sub.go")
	result, err := r.mi.IncrementalReindexRepo("repo", []string{filepath.Join(r.root, "sub.go")})
	require.NoError(t, err)
	require.True(t, result.DerivedInvalidation.Flags.Has(DerivedInvalidatesImports))
	require.Contains(t, result.DerivedInvalidation.HierarchyUnchanged, "repo/sub.go")
	require.False(t, result.DerivedInvalidation.Flags.Has(DerivedInvalidatesDeclarations))
	require.Equal(t, []string{"repo/base.go::Base"}, parents())
	require.Equal(t, before, parentRebindHierarchy(r.store))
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
