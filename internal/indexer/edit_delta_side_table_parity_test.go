//go:build !gortex_indexer_sharded || gortex_indexer_shard1

package indexer

import (
	"fmt"
	"strings"
	"testing"

	"github.com/zzet/gortex/internal/graph"
	"github.com/zzet/gortex/internal/graph/store_sqlite"
)

// Side-table parity: what a composed view serves from each per-file side table
// for the rows it holds, against a clean whole index of the same working tree,
// triangulated against the primary per-save path.
//
// A side table is not composed by the view reader; each consumer composes it
// over the stack's generation handles:
//
//   - symbol full-text documents: every generation's corpus is searched and a
//     hit is dropped when a higher generation speaks for its file or identity
//     (query.viewTextCandidates), so a node is searchable exactly when the
//     topmost generation speaking for it holds its document;
//   - constant values and clone shingles are keyed by node ID and read, by the
//     derivations that consume them, from the generation that owns the node;
//   - reference facts are the union over the stack (ancestryRefFacts), a
//     superset by design: a fact a clean index lacks is reported, not failed
//     on, and a fact a clean index holds that the union lacks is a loss.
//
// The rules are applied per node the view and the clean index both hold (node
// parity itself is the kind-parity tests' job). The kind-parity fixture's
// states (each sibling edit on a clean checkout, the chain to depth 8, and the
// MCP edits before, over and after a stepped fold) get their side-table
// comparison from the kind-parity tests that build them
// (TestKindParityCleanCheckout, TestKindParityChain,
// TestKindParityFoldAndRebase), against the same clean index as their kind
// comparison (kindAndSideTableCheck); TestSideTableParityContent below adds
// content sections over a chain.

// sideTableCheck compares the stack's side tables with a clean index and the
// primary per-save store, per table. A table row the view and the primary
// share against the clean index is an engine residual; a reference fact only
// the union holds is the union's superset by design; anything else fails.
func sideTableCheck(t *testing.T, label, repoDir string, view graph.Reader, sources []sideSource, primary *store_sqlite.Store) {
	t.Helper()
	clean := builderOpenStore(t, "side-clean-"+strings.NewReplacer("/", "-", " ", "-").Replace(label))
	builderIndex(t, clean, repoDir)
	sideTableCheckAgainst(t, label, view, sources, clean, primary)
}

// sideContentTree is the kind-parity fixture plus a content file (plain text,
// which the content index takes as sections) and a Markdown file.
func sideContentTree() map[string]string {
	tree := kindParityTree()
	tree["notes/plan.txt"] = "Plan for the producers package.\n\nThe quartz milestone ships the route.\nThe basalt milestone ships the clone pair.\n"
	tree["docs/guide.md"] = "# Guide\n\n## Producers\n\nThe producers file holds every producer.\n\n## Siblings\n\nSiblings are edited, renamed and deleted.\n"
	return tree
}

func sideContentEdits() []kindParityEdit {
	return []kindParityEdit{
		{name: "text_direct", write: map[string]string{"notes/plan.txt": "Plan for the producers package.\n\nThe quartz milestone ships the route.\nThe obsidian milestone replaces basalt.\n"}},
		{name: "sibling", write: map[string]string{"prod/sib_b.go": "package prod\n\n// Other is a sibling whose body changes.\nfunc Other() int {\n\t_ = 3\n\treturn Limit + 3\n}\n"}},
		{name: "markdown_direct", write: map[string]string{"docs/guide.md": "# Guide\n\n## Producers\n\nThe producers file holds every producer and the clone pair.\n\n## Siblings\n\nSiblings are edited, renamed and deleted.\n"}},
		{name: "text_again", write: map[string]string{"notes/plan.txt": "Plan for the producers package.\n\nThe quartz milestone ships the route.\n"}},
		{name: "text_delete", drop: []string{"notes/plan.txt"}},
	}
}

// Content full-text over a chain: a direct edit of the text file, a sibling
// edit, a direct edit of the Markdown file, another text edit and the text
// file's deletion, each compared as the other side tables are.
func TestSideTableParityContent(t *testing.T) {
	builderIsolateGit(t)
	store := builderOpenStore(t, "side-content")
	repoDir := builderTempDir(t, "checkout-side-content")
	builderGit(t, repoDir, "init", "--initial-branch=main")
	builderWriteTree(t, repoDir, sideContentTree())
	builderGit(t, repoDir, "add", "-A")
	builderGit(t, repoDir, "commit", "-q", "-m", "base")
	builderIndex(t, store, repoDir)
	if n := len(collectSideTables(nil, []sideSource{{handle: store.AtGeneration(0)}})["content_fts"]); n == 0 {
		t.Fatal("fixture precondition: the base index holds no content section")
	}
	builder := builderNewBuilder(store)
	h := newDirtyChainBuilder(t, builder, store, repoDir, true)
	h.compact = false
	primary := newKindParityPrimary(t, repoDir)
	for _, edit := range sideContentEdits() {
		applyKindParityEdit(t, repoDir, edit)
		primary.save(edit.paths())
		_, _, chain := h.build()
		sideTableCheck(t, fmt.Sprintf("content depth %d/%s", len(chain), edit.name), repoDir, dirtyChainComposed(t, store, chain), sideSourcesOfChain(t, store, chain), primary.store)
	}
}
