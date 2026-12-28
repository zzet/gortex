//go:build !gortex_indexer_sharded || gortex_indexer_shard1

package indexer

import (
	"context"
	"fmt"
	"slices"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/zzet/gortex/internal/graph"
	"github.com/zzet/gortex/internal/parser"
)

func TestDirtyLayerRetargetsTypedRustReceiver(t *testing.T) {
	builderIsolateGit(t)
	root := builderTempDir(t, "rust-receiver")
	builderGit(t, root, "init", "--initial-branch=main")
	const callFile = "src/checks.rs"
	source := func(typ string) string {
		return fmt.Sprintf(`use crate::{First, Second};
#[test]
fn exercises_touch() {
    let input: %[1]s = %[1]s;
    input.touch();
    %[1]s::touch(&input);
}
`, typ)
	}
	builderWriteTree(t, root, map[string]string{
		"Cargo.toml": "[package]\nname = \"fixture\"\nversion = \"0.1.0\"\n",
		"src/lib.rs": `pub struct First;
impl First { pub fn touch(&self) {} }
pub struct Second;
impl Second { pub fn touch(&self) {} }
#[cfg(test)]
mod checks;
`,
		callFile: source("First"),
	})
	builderGit(t, root, "add", "-A")
	builderGit(t, root, "commit", "-m", "fixture")
	base := builderOpenStore(t, "base")
	builderIndex(t, base, root)

	caller := builderRepoPrefix + "/" + callFile + "::exercises_touch"
	methodCalls := func(reader graph.Reader) map[int]map[string]string {
		out := map[int]map[string]string{5: {}, 6: {}}
		for _, e := range reader.GetOutEdges(caller) {
			if e.Kind == graph.EdgeCalls && out[e.Line] != nil {
				out[e.Line][e.To] = edgeReceiverType(e) + stringMeta(e.Meta, "rust_path")
			}
		}
		return out
	}
	wantCalls := func(typ string) map[int]map[string]string {
		method := builderRepoPrefix + "/src/lib.rs::" + typ + ".touch"
		return map[int]map[string]string{5: {method: typ}, 6: {method: typ + "::touch"}}
	}
	require.Equal(t, wantCalls("First"), methodCalls(base.AtGeneration(0)))

	// Keep the method spelling, enclosing declaration, call line, and imports
	// fixed. Change the receiver type on one call and the Rust path on the other.
	builderWriteFile(t, root, callFile, source("Second"))
	generation, _, err := builderNewBuilder(base).BuildDirtyLayer(context.Background(), DirtyLayerRequest{
		Identity: builderDirtyIdentity(), Base: base, CheckoutRoot: root,
		RepoPrefix: builderRepoPrefix, WorkspaceID: builderRepoPrefix, ProjectID: builderRepoPrefix,
	})
	require.NoError(t, err)
	dirty := builderComposed(t, base, generation)
	fresh := builderOpenStore(t, "fresh")
	builderIndex(t, fresh, root)
	want := wantCalls("Second")
	require.Equal(t, want, methodCalls(fresh.AtGeneration(0)), "a full index binds the new type")
	require.Equal(t, want, methodCalls(dirty), "the dirty view must not carry the old target")
	require.Equal(t, wantCalls("First"), methodCalls(base.AtGeneration(0)), "the base must stay unchanged")
}

// A line that changes from help() to x.help(), or from key to x.key, keeps the
// function around it, its place there and the name. The layer of a worktree
// does not take over what the bare name was linked to.
func TestDirtyLayerKeepsGoMembersApartFromBareNames(t *testing.T) {
	builderIsolateGit(t)
	root := builderTempDir(t, "go-members")
	builderGit(t, root, "init", "--initial-branch=main")
	source := func(call, value string) string {
		return fmt.Sprintf("package use\n\nimport \"example.org/missing\"\n\nfunc Edit(key string) {\n\tx := missing.New()\n\t%s()\n\tshow(%s)\n\tshow(x)\n}\n\nfunc show(v any) {}\n\nfunc help() {}\n", call, value)
	}
	builderWriteTree(t, root, map[string]string{
		"go.mod":   "module example.test/use\n\ngo 1.24\n",
		"lists.go": "package use\n\ntype one struct{}\n\nfunc (one) help() {}\n\ntype two struct{}\n\nfunc (two) help() {}\n",
		"use.go":   source("help", "key"),
	})
	builderGit(t, root, "add", "-A")
	builderGit(t, root, "commit", "-m", "fixture")
	base := builderOpenStore(t, "base")
	builderIndex(t, base, root)

	const file = builderRepoPrefix + "/use.go"
	links := func(reader graph.Reader) []string {
		var out []string
		for _, e := range reader.GetOutEdges(file + "::Edit") {
			if e.Kind == graph.EdgeCalls && e.Line == 7 || e.Kind == graph.EdgeReads && e.Line == 8 {
				out = append(out, e.To)
			}
		}
		slices.Sort(out)
		return out
	}
	require.Subset(t, links(base.AtGeneration(0)), []string{file + "::help", file + "::Edit#param:key"})

	builderWriteFile(t, root, "use.go", source("x.help", "x.key"))
	generation, _, err := builderNewBuilder(base).BuildDirtyLayer(context.Background(), DirtyLayerRequest{
		Identity: builderDirtyIdentity(), Base: base, CheckoutRoot: root,
		RepoPrefix: builderRepoPrefix, WorkspaceID: builderRepoPrefix, ProjectID: builderRepoPrefix,
	})
	require.NoError(t, err)
	fresh := builderOpenStore(t, "fresh")
	builderIndex(t, fresh, root)
	want := links(fresh.AtGeneration(0))
	require.Subset(t, want, []string{graph.UnresolvedMarker + "*.help", graph.UnresolvedMarker + "*.key"})
	require.Equal(t, want, links(builderComposed(t, base, generation)))
}

func TestReuseRejectsChangedRustReceiverSyntax(t *testing.T) {
	for _, tc := range []struct{ field, old, updated, pending string }{
		{"receiver_expr", "First::default().get()", "Second::default().get()", "*.touch"},
		{"rust_recv", "self", "Self", "*.touch"},
		{"rust_recv_expr", "First::default", "Second::default", "*.touch"},
		{"rust_path", "First::touch", "Second::touch", "touch"},
	} {
		t.Run(tc.field, func(t *testing.T) {
			old := &graph.Edge{From: "repo/src/lib.rs::check", To: "repo/src/lib.rs::First.touch", Kind: graph.EdgeCalls,
				Meta: map[string]any{tc.field: tc.old}}
			target := &graph.Node{ID: old.To, Name: "touch"}
			reuse := map[reuseKey]*reuseVal{}
			recordReuseEdge(reuse, old, target, false)
			fresh := &graph.Edge{From: old.From, To: "unresolved::" + tc.pending, Kind: old.Kind,
				Meta: map[string]any{tc.field: tc.old}}
			require.NotNil(t, lookupReuseVal(reuse, fresh), "the same evidence may reuse the prior resolution")
			fresh.Meta[tc.field] = tc.updated
			require.Nil(t, lookupReuseVal(reuse, fresh), "changed evidence must invalidate reuse")
			delete(fresh.Meta, tc.field)
			require.Nil(t, lookupReuseVal(reuse, fresh), "removed evidence must invalidate reuse")
		})
	}
}

func TestReuseQualifierPreservesFieldBoundaries(t *testing.T) {
	old := &graph.Edge{From: "repo/src/lib.rs::check", To: "repo/src/lib.rs::First.touch", Kind: graph.EdgeCalls,
		Meta: map[string]any{"receiver_expr": "ab\x00", "rust_recv_expr": "c"}}
	target := &graph.Node{ID: old.To, Name: "touch"}
	reuse := make(map[reuseKey]*reuseVal)
	recordReuseEdge(reuse, old, target, false)
	fresh := &graph.Edge{From: old.From, To: "unresolved::*.touch", Kind: old.Kind, Meta: old.Meta}
	require.NotNil(t, lookupReuseVal(reuse, fresh))
	fresh.Meta = map[string]any{"receiver_expr": "ab", "rust_recv_expr": "\x00c"}
	require.Nil(t, lookupReuseVal(reuse, fresh), "moving the same bytes across fields changes the evidence")
}

func TestReuseQualifierSeparatesSelfReceiver(t *testing.T) {
	// `self.helper()` binds to the caller's own class file; `other.helper()`
	// with `other: beta.State` in the same caller carries the same bare
	// receiver_type and may stay unresolved. It must not reuse the self bind.
	old := &graph.Edge{From: "svc/zeta.py::State.merge", To: "svc/zeta.py::State.helper", Kind: graph.EdgeCalls,
		Meta: map[string]any{"receiver_type": "State", "receiver_self": true}}
	target := &graph.Node{ID: old.To, Name: "helper"}
	reuse := make(map[reuseKey]*reuseVal)
	recordReuseEdge(reuse, old, target, false)
	self := &graph.Edge{From: old.From, To: "unresolved::*.helper", Kind: old.Kind,
		Meta: map[string]any{"receiver_type": "State", "receiver_self": true}}
	require.NotNil(t, lookupReuseVal(reuse, self))
	other := &graph.Edge{From: old.From, To: "unresolved::*.helper", Kind: old.Kind,
		Meta: map[string]any{"receiver_type": "State"}}
	require.Nil(t, lookupReuseVal(reuse, other), "an annotation-typed call must not reuse a self call's binding")
}

func TestUnqualifiedReuseKeysDoNotAllocatePerEntry(t *testing.T) {
	names := [...]string{"one", "two", "three", "four"}
	reuse := make(map[reuseKey]*reuseVal, len(names))
	// Refill a preallocated map with only the key work. The values used by
	// recordReuseEdge are pointers and can allocate independently of the key.
	allocations := testing.AllocsPerRun(25, func() {
		clear(reuse)
		for _, name := range names {
			reuse[reuseKey{from: "caller", kind: graph.EdgeCalls, name: name}] = nil
		}
	})
	require.Len(t, reuse, len(names))
	require.Zero(t, allocations, "ordinary reuse keys should be stored inline by the pinned Go toolchain")
}

func TestPriorBindingsRefuseSameLineReceiverCollision(t *testing.T) {
	store := builderOpenStore(t, "same-line")
	const path = "repo/src/checks.rs"
	caller := &graph.Node{ID: path + "::check", Name: "check", Kind: graph.KindFunction, FilePath: path, StartLine: 3}
	method := &graph.Node{ID: "repo/src/lib.rs::First.touch", Name: "touch", Kind: graph.KindMethod, FilePath: "repo/src/lib.rs"}
	store.AddNode(method)
	old := &graph.Edge{From: caller.ID, To: method.ID, Kind: graph.EdgeCalls, FilePath: path, Line: 5,
		Meta: map[string]any{"receiver_type": "First"}}
	now := *caller
	now.StartLine += 4
	first := &graph.Edge{From: caller.ID, To: "unresolved::*.touch", Kind: graph.EdgeCalls, FilePath: path, Line: 9,
		Meta: map[string]any{"receiver_type": "First"}}
	second := *first
	second.Meta = map[string]any{"receiver_type": "Second"}
	stage := &incrementalBatchStage{
		graphPath: path, priorNodes: []*graph.Node{caller}, reuse: make(map[reuseKey]*reuseVal),
		result: &parser.ExtractionResult{Nodes: []*graph.Node{&now}, Edges: []*graph.Edge{first}},
	}
	view := incrementalPriorView{outByNode: map[string][]*graph.Edge{caller.ID: {old}}}
	stages := []*incrementalBatchStage{stage}
	require.Len(t, stagePriorBindings(store, stages, view, nil), 1, "shifting an unchanged call with its declaration is safe")
	stage.result.Edges = []*graph.Edge{first, &second}
	require.Empty(t, stagePriorBindings(store, stages, view, nil), "a shared carry key must not credit both calls to First.touch")
	stage.result.Edges = []*graph.Edge{&second, first}
	require.Empty(t, stagePriorBindings(store, stages, view, nil), "carry must not depend on extraction order")
}

// A type checker's link does not record the receiver type of its call. The call keeps
// the link if the method belongs to that type, and is resolved again if it doesn't.
func TestReuseKeepsCheckedMethodCalls(t *testing.T) {
	method := func(file string) *graph.Node {
		return &graph.Node{ID: file + "::Server.Halt", Name: "Halt", Kind: graph.KindMethod, FilePath: file,
			Language: "go", Meta: map[string]any{"receiver": "Server"}}
	}
	halt, other := method("repo/server.go"), method("repo/fake/server.go")
	const path = "repo/run/run.go"
	for _, tc := range []struct {
		name, origin, receiver string
		targets                []*graph.Node
		want                   string
	}{
		{"checked", graph.OriginLSPResolved, "Server", []*graph.Node{halt}, halt.ID},
		{"checked, for another type", graph.OriginLSPResolved, "Client", []*graph.Node{halt}, ""},
		{"checked, two methods", graph.OriginLSPResolved, "Server", []*graph.Node{halt, other}, ""},
		{"by name", graph.OriginASTInferred, "Server", []*graph.Node{halt}, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			reuse := make(map[reuseKey]*reuseVal)
			for i, target := range tc.targets {
				recordReuseEdge(reuse, &graph.Edge{From: path + "::Run", To: target.ID, Kind: graph.EdgeCalls, FilePath: path, Line: 12 + i, Origin: tc.origin, Confidence: 1}, target, false)
			}
			got := lookupReuseVal(reuse, &graph.Edge{From: path + "::Run", To: "unresolved::*.Halt", Kind: graph.EdgeCalls, FilePath: path, Line: 14,
				Meta: map[string]any{"receiver_type": tc.receiver}})
			if tc.want == "" {
				require.Nil(t, got)
				return
			}
			require.NotNil(t, got)
			require.Equal(t, tc.want, got.to)
			require.Equal(t, graph.OriginLSPResolved, got.origin)
		})
	}
}
