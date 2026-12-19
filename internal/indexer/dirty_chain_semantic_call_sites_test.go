//go:build !gortex_indexer_sharded || gortex_indexer_shard2

package indexer

import (
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/zzet/gortex/internal/graph"
)

// callSitesSource is a file whose A uses the in-repo B on two lines. uses
// "value" takes B as a value, then calls it: go/types records both uses as
// calls of B, while the AST extractor makes an edge only for the call. uses
// "calls" calls B on both lines. edit "" is the indexed form; "after" adds a
// statement after both uses, "move" puts a statement between them, so the
// second use moves down a line.
func callSitesSource(uses, edit string) string {
	first, between, second, result := "\tf := B\n", "\t_ = f\n", "\tx := B()\n", "x + f()"
	if uses == "calls" {
		first, between, result = "\ty := B()\n", "\t_ = y\n", "x + y"
	}
	body := first + second
	switch edit {
	case "after":
		body += "\tx++\n"
	case "move":
		body = first + between + second
	}
	return "package ab\n\n// B is used twice.\nfunc B() int { return 1 }\n\n// A uses B on two lines.\nfunc A() int {\n" + body + "\treturn " + result + "\n}\n"
}

// callSiteEdges renders A's calls edges to B, one row per edge: line,
// confidence, origin, confidence label and the provider's confirmation meta.
func callSiteEdges(r graph.Reader) []string {
	var out []string
	for _, e := range r.AllEdges() {
		if e == nil || e.Kind != graph.EdgeCalls || !strings.HasSuffix(e.From, "ab/ab.go::A") || !strings.HasSuffix(e.To, "ab/ab.go::B") {
			continue
		}
		out = append(out, fmt.Sprintf("line %d conf %.2f origin %s label %s semantic_source %v confirmed_from_origin %v",
			e.Line, e.Confidence, e.Origin, e.ConfidenceLabel, e.Meta["semantic_source"], e.Meta["confirmed_from_origin"]))
	}
	slices.Sort(out)
	return out
}

// Given a Go repo whose A uses the in-repo B on two lines, indexed with the
// go/types pass, when A's body changes in a chained child layer (a statement
// after both uses, or one between them, which moves the second use down a
// line), then A's calls edges to B, per line (confidence, origin, confidence
// label, confirmation meta), equal those of a clean index plus go/types pass
// of the edited source: one site's confirmation does not move to the other.
func TestDirtyChainChildKeepsPerSiteCallConfirmation(t *testing.T) {
	for _, tc := range []struct{ uses, edit string }{{"value", "after"}, {"value", "move"}, {"calls", "move"}} {
		t.Run(tc.uses+" "+tc.edit, func(t *testing.T) {
			tree := semanticBindingTree()
			tree["ab/ab.go"] = callSitesSource(tc.uses, "")
			f, c, mgr := semanticGoChainFixture(t, tree, false)
			coordinatorReconcile(t, c)

			// A direct chain root, as in TestDirtyChainChildRunsSemanticEnrichment.
			for i := 0; i < 8; i++ {
				semanticWriteUnit(t, f.worktree, accumulatedDirtyIndependent, i, true)
			}
			if root := coordinatorReconcile(t, c); root.DirtyParentGenerationID != 0 || !goTypesRan(root.DirtyWork) {
				t.Fatalf("chain root = %+v, want a direct build that ran go/types", root)
			}

			if err := os.WriteFile(filepath.Join(f.worktree, "ab", "ab.go"), []byte(callSitesSource(tc.uses, tc.edit)), 0o644); err != nil {
				t.Fatal(err)
			}
			child := coordinatorReconcile(t, c)
			if child.DirtyParentGenerationID == 0 || !goTypesRan(child.DirtyWork) {
				t.Fatalf("edit = %+v, want a chained build that ran go/types", child)
			}

			view := chainMaterialize(t, f)
			defer view.Close()
			clean := builderOpenStore(t, "call-sites-clean")
			semanticIndexOver(mgr, builderGoRegistry)(t, clean, f.worktree)
			served, want := callSiteEdges(view.Reader), callSiteEdges(clean)
			// For "value", the clean index adds its own edge for the value
			// use and confirms the call's extractor edge: both sites are
			// EXTRACTED and only the call carries confirmed_from_origin, so
			// the edit's reuse key is one whose binds differ in confirmation
			// meta alone. For "calls", it confirms both extractor edges.
			wantFromExtractor := map[string]int{"value": 1, "calls": 2}[tc.uses]
			extracted, fromExtractor := 0, 0
			for _, row := range want {
				if strings.Contains(row, " label EXTRACTED ") {
					extracted++
				}
				if strings.HasSuffix(row, " confirmed_from_origin ast_resolved") {
					fromExtractor++
				}
			}
			if len(want) != 2 || extracted != 2 || fromExtractor != wantFromExtractor {
				t.Fatalf("clean index %v: want two EXTRACTED sites, %d confirmed from the extractor", want, wantFromExtractor)
			}
			if !slices.Equal(served, want) {
				t.Errorf("A's calls to B differ from a clean index:\n  served %v\n  clean  %v", served, want)
			}
		})
	}
}
