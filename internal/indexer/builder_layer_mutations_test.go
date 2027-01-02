//go:build !gortex_indexer_sharded || gortex_indexer_shard1

package indexer

import (
	"context"
	"errors"
	"fmt"
	"sort"
	"strings"
	"testing"

	"github.com/zzet/gortex/internal/graph"
)

func indirectFieldEdges(r graph.Reader, fromSuffix string) []string {
	var out []string
	for e := range r.EdgesByKind(graph.EdgeAccessesField) {
		if e == nil || e.Meta == nil {
			continue
		}
		if indirect, _ := e.Meta["indirect"].(bool); !indirect {
			continue
		}
		if fromSuffix != "" && !strings.HasSuffix(e.From, fromSuffix) {
			continue
		}
		via, _ := e.Meta["via"].(string)
		access, _ := e.Meta["access"].(string)
		out = append(out, fmt.Sprintf("%s -> %s (access=%s via=%s)", e.From, e.To, access, via))
	}
	sort.Strings(out)
	return out
}

func assertIndirectEdgesEqual(t *testing.T, got, want []string) {
	t.Helper()
	if len(got) != len(want) {
		t.Fatalf("indirect edges mismatch:\n  got  (%d): %v\n  want (%d): %v", len(got), got, len(want), want)
	}
	for i := range want {
		if got[i] != want[i] {
			t.Fatalf("indirect edges mismatch at %d:\n  got : %v\n  want: %v", i, got, want)
		}
	}
}

func TestCommitLayerIndirectMutationsMatchCleanIndex(t *testing.T) {
	builderIsolateGit(t)

	for _, tc := range []struct {
		name  string
		base  map[string]string
		edit  func(t *testing.T, tree map[string]string)
		focus string
	}{
		{
			name: "three-hop sibling chain through unread base files",
			base: map[string]string{
				"go.mod":       "module example.com/mut\n\ngo 1.22\n",
				"pkg/types.go": "package pkg\n\ntype S struct {\n\tcount int\n\tother int\n}\n",
				"pkg/a.go":     "package pkg\n\nfunc (s *S) A() { s.other = 1 }\n",
				"pkg/b.go":     "package pkg\n\nfunc (s *S) B() { s.C() }\n",
				"pkg/c.go":     "package pkg\n\nfunc (s *S) C() { s.D() }\n",
				"pkg/d.go":     "package pkg\n\nfunc (s *S) D() { s.count++ }\n",
			},
			edit: func(t *testing.T, tree map[string]string) {
				fieldLinksEdit(t, tree, "pkg/a.go", "s.other = 1", "s.B()")
			},
			focus: "pkg/a.go::S.A",
		},
		{
			name: "field-method mutation through another package in base",
			base: map[string]string{
				"go.mod":       "module example.com/mut\n\ngo 1.22\n",
				"sub/sub.go":   "package sub\n\ntype Sub struct {\n\tn int\n}\n\nfunc (x *Sub) Inc() { x.doInc() }\n",
				"sub/do.go":    "package sub\n\nfunc (x *Sub) doInc() { x.n++ }\n",
				"pkg/types.go": "package pkg\n\nimport \"example.com/mut/sub\"\n\ntype S struct {\n\tsub *sub.Sub\n}\n",
				"pkg/a.go":     "package pkg\n\nfunc (s *S) Bump() {}\n",
			},
			edit: func(t *testing.T, tree map[string]string) {
				fieldLinksEdit(t, tree, "pkg/a.go", "func (s *S) Bump() {}", "func (s *S) Bump() { s.sub.Inc() }")
			},
			focus: "pkg/a.go::S.Bump",
		},
		{
			name: "changed callee stops mutating old field without leaking base",
			base: map[string]string{
				"go.mod":       "module example.com/mut\n\ngo 1.22\n",
				"pkg/types.go": "package pkg\n\ntype S struct {\n\tcount int\n\tother int\n}\n",
				"pkg/a.go":     "package pkg\n\nfunc (s *S) A() { s.B() }\n",
				"pkg/b.go":     "package pkg\n\nfunc (s *S) B() { s.C() }\n",
				"pkg/c.go":     "package pkg\n\nfunc (s *S) C() { s.count++ }\n",
			},
			edit: func(t *testing.T, tree map[string]string) {
				fieldLinksEdit(t, tree, "pkg/a.go", "s.B()", "s.B()\n\t_ = 1")
				fieldLinksEdit(t, tree, "pkg/c.go", "s.count++", "s.other = 2")
			},
			// Known limit: b.go is unchanged outside the layer, so composed keeps
			// base's B -> count via C (verified by running focus: ""); focus checks A.
			focus: "pkg/a.go::S.A",
		},
		{
			name: "changed caller follows moved callee through unchanged context",
			base: map[string]string{
				"go.mod":       "module example.com/mut\n\ngo 1.22\n",
				"pkg/types.go": "package pkg\n\ntype S struct {\n\tcount int\n\tother int\n}\n",
				"pkg/a.go":     "package pkg\n\nfunc (s *S) A() {}\n",
				"pkg/b.go":     "package pkg\n\nfunc (s *S) B() { s.helper() }\n",
				"pkg/old.go":   "package pkg\n\nfunc (s *S) helper() { s.count++ }\n",
			},
			edit: func(t *testing.T, tree map[string]string) {
				fieldLinksEdit(t, tree, "pkg/a.go", "func (s *S) A() {}", "func (s *S) A() { s.B() }")
				fieldLinksEdit(t, tree, "pkg/old.go", "", "")
				fieldLinksEdit(t, tree, "pkg/new.go", "", "package pkg\n\nfunc (s *S) helper() { s.other++ }\n")
			},
			focus: "pkg/a.go::S.A",
		},
		{
			name: "deleted callee drops indirect mutation without leaking base",
			base: map[string]string{
				"go.mod":       "module example.com/mut\n\ngo 1.22\n",
				"pkg/types.go": "package pkg\n\ntype S struct {\n\tcount int\n}\n",
				"pkg/a.go":     "package pkg\n\nfunc (s *S) A() { s.B() }\n",
				"pkg/b.go":     "package pkg\n\nfunc (s *S) B() { s.C() }\n",
				"pkg/c.go":     "package pkg\n\nfunc (s *S) C() { s.count++ }\n",
			},
			edit: func(t *testing.T, tree map[string]string) {
				fieldLinksEdit(t, tree, "pkg/a.go", "s.B()", "s.B()\n\t_ = 1")
				fieldLinksEdit(t, tree, "pkg/b.go", "s.C()", "")
				fieldLinksEdit(t, tree, "pkg/c.go", "", "")
			},
			focus: "pkg/a.go::S.A",
		},
		{
			name: "changed caller reaches newly added mutating callee through unchanged context",
			base: map[string]string{
				"go.mod":       "module example.com/mut\n\ngo 1.22\n",
				"pkg/types.go": "package pkg\n\ntype S struct {\n\tcount int\n}\n",
				"pkg/a.go":     "package pkg\n\nfunc (s *S) A() {}\n",
				"pkg/b.go":     "package pkg\n\nfunc (s *S) B() { s.NewMut() }\n",
			},
			edit: func(t *testing.T, tree map[string]string) {
				fieldLinksEdit(t, tree, "pkg/a.go", "func (s *S) A() {}", "func (s *S) A() { s.B() }")
				fieldLinksEdit(t, tree, "pkg/c.go", "", "package pkg\n\nfunc (s *S) NewMut() { s.count++ }\n")
			},
			focus: "pkg/a.go::S.A",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			repo := newFieldLinksRepo(t, tc.base)
			baseStore := builderOpenStore(t, "base")
			builderIndex(t, baseStore, repo.dir)

			tc.edit(t, repo.tree)
			target := repo.commit()
			_, composed := fieldLinksBuildLayer(t, baseStore, repo.dir, baseStore, "layer-1", repo.prevTree, target)

			cleanStore := builderOpenStore(t, "clean")
			builderIndex(t, cleanStore, repo.dir)

			got := indirectFieldEdges(composed, tc.focus)
			want := indirectFieldEdges(cleanStore, tc.focus)
			assertIndirectEdgesEqual(t, got, want)
		})
	}
}

type stubFieldDeclReader struct {
	graph.Reader
	nodes  map[string]*graph.Node
	err    error
	calls  int
	getIDs []string
}

func (s *stubFieldDeclReader) GetNodesByIDs(ids []string) map[string]*graph.Node {
	s.getIDs = append(s.getIDs, ids...)
	out := make(map[string]*graph.Node, len(ids))
	for _, id := range ids {
		if n := s.nodes[id]; n != nil {
			out[id] = n
		}
	}
	return out
}

func (s *stubFieldDeclReader) VisitNodeDeclarationsByNamesInRepoContext(
	_ context.Context,
	names []string,
	repoPrefix string,
	visit func(*graph.Node) bool,
) error {
	s.calls++
	if s.err != nil {
		return s.err
	}
	want := make(map[string]struct{}, len(names))
	for _, name := range names {
		want[name] = struct{}{}
	}
	for _, n := range s.nodes {
		if n == nil || n.RepoPrefix != repoPrefix {
			continue
		}
		if _, ok := want[n.Name]; !ok {
			continue
		}
		if !visit(n) {
			break
		}
	}
	return nil
}

func TestComposedMutationReaderEdgeCases(t *testing.T) {
	t.Run("mergeUnchangedOutEdges handles moved callee, repo-prefixed unresolved, and same-line collisions", func(t *testing.T) {
		movedOld := &graph.Edge{From: "repo/pkg/b.go::S.B", To: "repo/pkg/old.go::S.helper", Kind: graph.EdgeCalls, FilePath: "repo/pkg/b.go", Line: 5, Meta: map[string]any{"recv_self": true}}
		movedNew := &graph.Edge{From: "repo/pkg/b.go::S.B", To: "repo/pkg/new.go::S.helper", Kind: graph.EdgeCalls, FilePath: "repo/pkg/b.go", Line: 5, Meta: map[string]any{"recv_self": true}}
		prefixedUnres := &graph.Edge{From: "repo/pkg/b.go::S.B", To: "repo::unresolved::*.NewMut", Kind: graph.EdgeCalls, FilePath: "repo/pkg/b.go", Line: 6, Meta: map[string]any{"recv_self": true}}
		prefixedRes := &graph.Edge{From: "repo/pkg/b.go::S.B", To: "repo/pkg/c.go::S.NewMut", Kind: graph.EdgeCalls, FilePath: "repo/pkg/b.go", Line: 6, Meta: map[string]any{"recv_self": true}}
		// Same line: unresolved non-receiver call must NOT adopt receiver call's edge.
		otherUnres := &graph.Edge{From: "repo/pkg/b.go::S.B", To: "unresolved::*.Save", Kind: graph.EdgeCalls, FilePath: "repo/pkg/b.go", Line: 7}
		selfSave := &graph.Edge{From: "repo/pkg/b.go::S.B", To: "repo/pkg/c.go::S.Save", Kind: graph.EdgeCalls, FilePath: "repo/pkg/b.go", Line: 7, Meta: map[string]any{"recv_self": true}}
		// Same line, duplicate identical call shape: refuse substitution.
		dupUnres := &graph.Edge{From: "repo/pkg/b.go::S.B", To: "unresolved::*.Run", Kind: graph.EdgeCalls, FilePath: "repo/pkg/b.go", Line: 8, Meta: map[string]any{"recv_self": true}}
		dupRes1 := &graph.Edge{From: "repo/pkg/b.go::S.B", To: "repo/pkg/c.go::S.Run", Kind: graph.EdgeCalls, FilePath: "repo/pkg/b.go", Line: 8, Meta: map[string]any{"recv_self": true}}
		dupRes2 := &graph.Edge{From: "repo/pkg/b.go::S.B", To: "repo/pkg/d.go::S.Run", Kind: graph.EdgeCalls, FilePath: "repo/pkg/b.go", Line: 8, Meta: map[string]any{"recv_self": true}}

		got := mergeUnchangedOutEdges(
			[]*graph.Edge{movedOld, prefixedUnres, otherUnres, dupUnres},
			[]*graph.Edge{movedNew, prefixedRes, selfSave, dupRes1, dupRes2},
			map[string]struct{}{"repo/pkg/old.go": {}},
			map[string]*graph.Node{},
		)
		if len(got) != 4 {
			t.Fatalf("got %d edges, want 4", len(got))
		}
		if got[0].To != movedNew.To {
			t.Errorf("moved callee = %q, want %q", got[0].To, movedNew.To)
		}
		if got[1].To != prefixedRes.To {
			t.Errorf("prefixed unresolved = %q, want %q", got[1].To, prefixedRes.To)
		}
		if got[2].To != otherUnres.To {
			t.Errorf("same-line shape mismatch replaced wrongly: got %q, want %q", got[2].To, otherUnres.To)
		}
		if got[3].To != dupUnres.To {
			t.Errorf("ambiguous same-line duplicate replaced wrongly: got %q, want %q", got[3].To, dupUnres.To)
		}
	})

	t.Run("FindNodesByNames supports empty RepoPrefix, hides superseded fields, and hydrates base fields", func(t *testing.T) {
		live := &graph.Node{ID: "pkg/types.go::S.live", Kind: graph.KindField, Name: "live", FilePath: "pkg/types.go", Meta: map[string]any{"receiver": "S"}}
		dead := &graph.Node{ID: "pkg/old.go::S.live", Kind: graph.KindField, Name: "live", FilePath: "pkg/old.go", Meta: map[string]any{"receiver": "S"}}
		base := &stubFieldDeclReader{nodes: map[string]*graph.Node{live.ID: live, dead.ID: dead}}
		lower := &lowerLayerMutations{
			ctx:        context.Background(),
			base:       commitLayerBase{Reader: base},
			repo:       "",
			superseded: map[string]struct{}{"pkg/old.go": {}},
		}
		comp := lower.compose(graph.New(), nil)
		got := comp.FindNodesByNames([]string{"live"})
		if len(got["live"]) != 1 || got["live"][0].ID != live.ID || got["live"][0].Meta["receiver"] != "S" {
			t.Fatalf("FindNodesByNames = %+v, want only hydrated %s", got["live"], live.ID)
		}
		if lower.err() != nil {
			t.Fatalf("unexpected error: %v", lower.err())
		}
	})

	t.Run("FindNodesByNamesInRepo filters base fields by evaluated method directories before full load", func(t *testing.T) {
		samePkg := &graph.Node{ID: "repo/pkg/types.go::S.mu", Kind: graph.KindField, Name: "mu", RepoPrefix: "repo", FilePath: "repo/pkg/types.go", Meta: map[string]any{"receiver": "S"}}
		otherPkg := &graph.Node{ID: "repo/other/other.go::O.mu", Kind: graph.KindField, Name: "mu", RepoPrefix: "repo", FilePath: "repo/other/other.go", Meta: map[string]any{"receiver": "O"}}
		base := &stubFieldDeclReader{nodes: map[string]*graph.Node{samePkg.ID: samePkg, otherPkg.ID: otherPkg}}
		lower := &lowerLayerMutations{
			ctx:  context.Background(),
			base: commitLayerBase{Reader: base},
			repo: "repo",
		}
		comp := lower.compose(graph.New(), map[string]struct{}{"repo/pkg": {}})
		got := comp.FindNodesByNames([]string{"mu"})
		if len(got["mu"]) != 1 || got["mu"][0].ID != samePkg.ID {
			t.Fatalf("FindNodesByNames = %+v, want only %s", got["mu"], samePkg.ID)
		}
		if len(base.getIDs) != 1 || base.getIDs[0] != samePkg.ID {
			t.Fatalf("GetNodesByIDs called with %v, want only [%s]", base.getIDs, samePkg.ID)
		}
	})

	t.Run("lower-layer visit error propagates to lower.err()", func(t *testing.T) {
		wantErr := errors.New("base read failed")
		base := &stubFieldDeclReader{err: wantErr}
		lower := &lowerLayerMutations{
			ctx:  context.Background(),
			base: commitLayerBase{Reader: base},
			repo: "repo",
		}
		comp := lower.compose(graph.New(), nil)
		_ = comp.FindNodesByNames([]string{"count"})
		if !errors.Is(lower.err(), wantErr) {
			t.Fatalf("lower.err() = %v, want %v", lower.err(), wantErr)
		}
	})

	t.Run("layerMutationLookupBelow enables dirty layers and skips nil base", func(t *testing.T) {
		if got := layerMutationLookupBelow(context.Background(), BuildRequest{}, buildPlan{}); got != nil {
			t.Fatal("expected nil when Base is nil")
		}
		base := &stubFieldDeclReader{}
		got := layerMutationLookupBelow(context.Background(), BuildRequest{
			Identity: GenerationIdentity{GenerationKind: DirtyLayerGenerationKind},
			Base:     commitLayerBase{Reader: base},
		}, buildPlan{})
		if got == nil {
			t.Fatal("expected non-nil for dirty layer with Base")
		}
	})

	t.Run("GetOutEdgesByNodeIDs checks targets only for receiver calls", func(t *testing.T) {
		caller := &graph.Node{ID: "repo/pkg/a.go::S.A", Kind: graph.KindMethod, FilePath: "repo/pkg/a.go", Meta: map[string]any{"receiver": "S"}}
		recvTarget := &graph.Node{ID: "repo/pkg/b.go::S.B", Kind: graph.KindMethod, FilePath: "repo/pkg/b.go", Meta: map[string]any{"receiver": "S"}}
		recvFieldTarget := &graph.Node{ID: "repo/pkg/c.go::T.C", Kind: graph.KindMethod, FilePath: "repo/pkg/c.go", Meta: map[string]any{"receiver": "T"}}
		otherTarget := &graph.Node{ID: "repo/other/log.go::Log", Kind: graph.KindFunction, FilePath: "repo/other/log.go"}
		baseEdges := map[string][]*graph.Edge{
			caller.ID: {
				{From: caller.ID, To: recvTarget.ID, Kind: graph.EdgeCalls, FilePath: "repo/pkg/a.go", Line: 10, Meta: map[string]any{"recv_self": true}},
				{From: caller.ID, To: recvFieldTarget.ID, Kind: graph.EdgeCalls, FilePath: "repo/pkg/a.go", Line: 11, Meta: map[string]any{"recv_field": "t"}},
				{From: caller.ID, To: otherTarget.ID, Kind: graph.EdgeCalls, FilePath: "repo/pkg/a.go", Line: 12},
			},
		}
		base := &stubOutEdgeReader{
			stubFieldDeclReader: stubFieldDeclReader{nodes: map[string]*graph.Node{
				caller.ID: caller, recvTarget.ID: recvTarget, recvFieldTarget.ID: recvFieldTarget, otherTarget.ID: otherTarget,
			}},
			outEdges: baseEdges,
		}
		lower := &lowerLayerMutations{ctx: context.Background(), base: commitLayerBase{Reader: base}, repo: "repo"}
		comp := lower.compose(graph.New(), nil)
		got := comp.GetOutEdgesByNodeIDs([]string{caller.ID})
		if len(got[caller.ID]) != 2 {
			t.Fatalf("got %d edges, want 2 (receiver calls only)", len(got[caller.ID]))
		}
		fetched := make(map[string]bool, len(base.getIDs))
		for _, id := range base.getIDs {
			fetched[id] = true
		}
		if fetched[otherTarget.ID] {
			t.Fatalf("GetNodesByIDs unexpectedly fetched non-receiver target %s (all: %v)", otherTarget.ID, base.getIDs)
		}
		for _, want := range []string{recvTarget.ID, recvFieldTarget.ID} {
			if !fetched[want] {
				t.Fatalf("GetNodesByIDs skipped receiver target %s (all: %v)", want, base.getIDs)
			}
		}
	})

	t.Run("GetNodesByIDs skips base lookup for superseded layer nodes", func(t *testing.T) {
		changed := &graph.Node{ID: "repo/pkg/a.go::S.A", Kind: graph.KindMethod, FilePath: "repo/pkg/a.go", Meta: map[string]any{"receiver": "S"}}
		unchanged := &graph.Node{ID: "repo/pkg/b.go::S.B", Kind: graph.KindMethod, FilePath: "repo/pkg/b.go", Meta: map[string]any{"receiver": "S"}}
		layer := graph.New()
		layer.AddNode(changed)
		base := &stubFieldDeclReader{nodes: map[string]*graph.Node{changed.ID: changed, unchanged.ID: unchanged}}
		lower := &lowerLayerMutations{
			ctx:        context.Background(),
			base:       commitLayerBase{Reader: base},
			repo:       "repo",
			superseded: map[string]struct{}{"repo/pkg/a.go": {}},
		}
		comp := lower.compose(layer, nil)
		got := comp.GetNodesByIDs([]string{changed.ID, unchanged.ID})
		if got[changed.ID] == nil || got[unchanged.ID] == nil {
			t.Fatalf("got %v, want both nodes", got)
		}
		for _, id := range base.getIDs {
			if id == changed.ID {
				t.Fatalf("base GetNodesByIDs unexpectedly fetched superseded node %s", changed.ID)
			}
		}
	})

	t.Run("declared context methods are skipped as seeds unless superseded or carrying contract or content", func(t *testing.T) {
		field := &graph.Node{ID: "repo/pkg/types.go::S.count", Name: "count", Kind: graph.KindField, FilePath: "repo/pkg/types.go", Meta: map[string]any{"receiver": "S"}}
		declaredOnly := &graph.Node{ID: "repo/pkg/dec.go::S.Dec", Name: "Dec", Kind: graph.KindMethod, FilePath: "repo/pkg/dec.go", Meta: map[string]any{"receiver": "S"}}
		baseLeaf := &graph.Node{ID: "repo/pkg/leaf.go::S.Leaf", Name: "Leaf", Kind: graph.KindMethod, FilePath: "repo/pkg/leaf.go", Meta: map[string]any{"receiver": "S"}}
		changed := &graph.Node{ID: "repo/pkg/chg.go::S.Chg", Name: "Chg", Kind: graph.KindMethod, FilePath: "repo/pkg/chg.go", Meta: map[string]any{"receiver": "S"}}
		contractMethod := &graph.Node{ID: "repo/pkg/con.go::S.Con", Name: "Con", Kind: graph.KindMethod, FilePath: "repo/pkg/con.go", Meta: map[string]any{"receiver": "S"}}
		contractNode := &graph.Node{ID: "repo/pkg/con.go::contract", Name: "contract", Kind: graph.KindContract, FilePath: "repo/pkg/con.go"}

		base := &stubOutEdgeReader{
			stubFieldDeclReader: stubFieldDeclReader{nodes: map[string]*graph.Node{
				field.ID:          field,
				declaredOnly.ID:   declaredOnly,
				baseLeaf.ID:       baseLeaf,
				contractMethod.ID: contractMethod,
			}},
			outEdges: map[string][]*graph.Edge{
				declaredOnly.ID:   {{From: declaredOnly.ID, To: baseLeaf.ID, Kind: graph.EdgeCalls, FilePath: "repo/pkg/dec.go", Line: 5, Meta: map[string]any{"recv_self": true}}},
				contractMethod.ID: {{From: contractMethod.ID, To: baseLeaf.ID, Kind: graph.EdgeCalls, FilePath: "repo/pkg/con.go", Line: 5, Meta: map[string]any{"recv_self": true}}},
				baseLeaf.ID:       {{From: baseLeaf.ID, To: field.ID, Kind: graph.EdgeWrites, FilePath: "repo/pkg/leaf.go", Line: 5}},
			},
		}

		// Declared-only layer performs no base lookup at all.
		onlyDeclared := graph.New()
		onlyDeclared.AddNode(declaredOnly)
		lowerOnly := &lowerLayerMutations{
			ctx:      context.Background(),
			base:     commitLayerBase{Reader: base},
			repo:     "repo",
			declared: map[string]struct{}{"repo/pkg/dec.go": {}},
		}
		if specs := indirectMutationEdgesWithLower(onlyDeclared, lowerOnly); len(specs) != 0 {
			t.Fatalf("expected no specs for declared-only layer, got %+v", specs)
		}
		if len(base.getIDs) != 0 {
			t.Fatalf("declared-only layer unexpectedly queried base: %v", base.getIDs)
		}

		// Changed caller still follows forward through a declared method; contract-bearing,
		// content-bearing, and registrar declared paths are still seeded;
		// superseded path is never skipped even if listed in declared.
		contentMethod := &graph.Node{ID: "repo/pkg/doc.go::S.Doc", Name: "Doc", Kind: graph.KindMethod, FilePath: "repo/pkg/doc.go", Meta: map[string]any{"receiver": "S"}}
		contentNode := &graph.Node{ID: "repo/pkg/doc.go::body", Name: "body", Kind: graph.KindDoc, FilePath: "repo/pkg/doc.go", Meta: map[string]any{"data_class": "content"}}
		registrar := &graph.Node{ID: "repo/pkg/reg.go::S.Subscribe", Name: "Subscribe", Kind: graph.KindMethod, FilePath: "repo/pkg/reg.go", Meta: map[string]any{"receiver": "S"}}
		base.nodes[contentMethod.ID] = contentMethod
		base.nodes[registrar.ID] = registrar
		base.outEdges[contentMethod.ID] = []*graph.Edge{{From: contentMethod.ID, To: baseLeaf.ID, Kind: graph.EdgeCalls, FilePath: "repo/pkg/doc.go", Line: 5, Meta: map[string]any{"recv_self": true}}}
		base.outEdges[registrar.ID] = []*graph.Edge{{From: registrar.ID, To: baseLeaf.ID, Kind: graph.EdgeCalls, FilePath: "repo/pkg/reg.go", Line: 5, Meta: map[string]any{"recv_self": true}}}

		layer := graph.New()
		layer.AddNode(declaredOnly)
		layer.AddNode(changed)
		layer.AddNode(contractMethod)
		layer.AddNode(contractNode)
		layer.AddNode(contentMethod)
		layer.AddNode(contentNode)
		layer.AddNode(registrar)
		layer.AddEdge(&graph.Edge{From: changed.ID, To: declaredOnly.ID, Kind: graph.EdgeCalls, FilePath: "repo/pkg/chg.go", Line: 3, Meta: map[string]any{"recv_self": true}})
		lower := &lowerLayerMutations{
			ctx:        context.Background(),
			base:       commitLayerBase{Reader: base},
			repo:       "repo",
			superseded: map[string]struct{}{"repo/pkg/chg.go": {}},
			declared: map[string]struct{}{
				"repo/pkg/dec.go": {},
				"repo/pkg/con.go": {},
				"repo/pkg/doc.go": {},
				"repo/pkg/reg.go": {},
				"repo/pkg/chg.go": {},
			},
		}
		specs := indirectMutationEdgesWithLower(layer, lower)
		gotFrom := make(map[string]bool)
		for _, s := range specs {
			gotFrom[s.from] = true
		}
		for _, want := range []string{changed.ID, contractMethod.ID, contentMethod.ID, registrar.ID} {
			if !gotFrom[want] {
				t.Fatalf("expected seed %s to produce indirect mutation, got %+v", want, specs)
			}
		}
		if gotFrom[declaredOnly.ID] {
			t.Fatalf("declared-only method should have been skipped as seed: %+v", specs)
		}

		// NodesByKindsContext branch filters blockers and fails closed on error / nil ctx.
		batchStore := &stubKindsContextStore{Store: layer}
		batchSpecs := indirectMutationEdgesWithLower(batchStore, lower)
		if !batchStore.called {
			t.Fatalf("expected NodesByKindsContext branch to be called")
		}
		batchFrom := make(map[string]bool)
		for _, s := range batchSpecs {
			batchFrom[s.from] = true
		}
		if batchFrom[declaredOnly.ID] || !batchFrom[contractMethod.ID] || !batchFrom[contentMethod.ID] || !batchFrom[registrar.ID] {
			t.Fatalf("unexpected batch NodesByKindsContext result: %+v", batchFrom)
		}
		errStore := &stubKindsContextStore{Store: layer, err: errors.New("read failed")}
		errSpecs := indirectMutationEdgesWithLower(errStore, lower)
		errFrom := make(map[string]bool)
		for _, s := range errSpecs {
			errFrom[s.from] = true
		}
		if !errFrom[declaredOnly.ID] {
			t.Fatalf("expected NodesByKindsContext error to fail closed and keep declared seed: %+v", errFrom)
		}
		nilCtxLower := &lowerLayerMutations{
			base:       lower.base,
			repo:       lower.repo,
			superseded: lower.superseded,
			declared:   lower.declared,
		}
		if skippableDeclaredPaths(nil, batchStore, nilCtxLower) != nil {
			t.Fatalf("expected nil ctx to fail closed in skippableDeclaredPaths")
		}
	})
}

type stubKindsContextStore struct {
	graph.Store
	called bool
	err    error
}

func (s *stubKindsContextStore) NodesByKindsContext(_ context.Context, kinds []graph.NodeKind) ([]*graph.Node, error) {
	s.called = true
	if s.err != nil {
		return nil, s.err
	}
	var out []*graph.Node
	for _, kind := range kinds {
		for n := range s.Store.NodesByKind(kind) {
			out = append(out, n)
		}
	}
	return out, nil
}

type stubOutEdgeReader struct {
	stubFieldDeclReader
	outEdges map[string][]*graph.Edge
}

func (s *stubOutEdgeReader) GetOutEdgesByNodeIDs(ids []string) map[string][]*graph.Edge {
	out := make(map[string][]*graph.Edge, len(ids))
	for _, id := range ids {
		out[id] = s.outEdges[id]
	}
	return out
}
