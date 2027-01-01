package mcp

import (
	"context"
	"maps"
	"path"
	"slices"
	"strings"

	"github.com/zzet/gortex/internal/graph"
	"github.com/zzet/gortex/internal/indexer"
	"github.com/zzet/gortex/internal/query"
)

// Rust's test_role, is_test and derived tests edges also describe support
// code in tests/. Only a runner attribute identifies a test entry point.
type rustTestCase struct {
	fn        *graph.Node
	walks     []*rustTestWalk
	generated bool
	ignored   bool
}

func rustRunner(fn *graph.Node, edges []*graph.Edge) *rustTestCase {
	var test, generated, ignored bool
	for _, e := range edges {
		if e.Kind != graph.EdgeAnnotated {
			continue
		}
		_, name, ok := strings.Cut(e.To, "annotation::rust::")
		if !ok {
			continue
		}
		if i := strings.LastIndex(name, "::"); i >= 0 {
			name = name[i+2:]
		}
		test = test || indexer.AnnotationTestRole("rust", name) == "test"
		generated = generated || name == "rstest" || name == "test_case"
		ignored = ignored || name == "ignore"
	}
	if !test {
		return nil
	}
	return &rustTestCase{fn: fn, generated: generated, ignored: ignored}
}

// The scope pass resolves module paths by unique trailing name, not by
// module membership. Keep alternative routes until the test target is known:
// an invalid shortcut must not hide a real call through another helper.
type rustTestWalk struct {
	truncated bool
	seed      *graph.Node
	depth     int
	nodes     map[string]*graph.Node
	calls     map[string][]*graph.Edge
}

func rustTestCall(e *graph.Edge) bool {
	if e.Kind != graph.EdgeCalls || e.IsSpeculative() {
		return false
	}
	origin := e.EffectiveOrigin()
	if origin != graph.OriginASTInferred {
		return graph.MeetsMinTier(origin, graph.OriginASTResolved)
	}
	p, _ := e.Meta["rust_path"].(string)
	if e.CrossRepo {
		// The Rust cross-repo resolver requires an imported library and a
		// unique public item, including for bare calls through a use binding.
		return p != "" || e.Meta["rust_bare_call"] == true
	}
	return e.Meta["rust_resolution"] == "module_path" && strings.Contains(p, "::")
}

func rustTestCallers(ctx context.Context, g graph.Reader, seed *graph.Node, depth int, inference *rustTestInference, scope query.QueryOptions) ([]*graph.Node, *rustTestWalk) {
	const limit = testCallerLimit
	var functions []*graph.Node
	if seed.Kind == graph.KindFunction {
		functions = append(functions, seed)
	}
	walk := &rustTestWalk{seed: seed, depth: depth, nodes: map[string]*graph.Node{seed.ID: seed}, calls: make(map[string][]*graph.Edge)}
	frontier := []string{seed.ID}
	for level := 0; level < depth && len(frontier) != 0 && len(walk.nodes) < limit && ctx.Err() == nil; level++ {
		incoming := g.GetInEdgesByNodeIDs(frontier)
		var next []string
		for _, id := range frontier {
			for _, e := range incoming[id] {
				if !rustTestCall(e) {
					continue
				}
				// Foreign callers outside a hard repo ceiling must not spend
				// the walk's node budget. Check hydrated ownership below too.
				if e.CrossRepo && len(scope.RepoAllow) != 0 && !scope.RepoAllow[graph.RepoPrefixOfID(e.From)] {
					continue
				}
				if len(walk.nodes) == limit {
					walk.truncated = true
					break
				}
				walk.calls[e.From] = append(walk.calls[e.From], e)
				if _, seen := walk.nodes[e.From]; !seen {
					walk.nodes[e.From] = nil
					next = append(next, e.From)
				}
			}
		}
		if len(next) == 0 {
			break
		}
		nodes := g.GetNodesByIDs(next)
		frontier = next[:0]
		for _, id := range next {
			n := nodes[id]
			if n == nil || n.Language != "rust" || !scope.ScopeAllows(n) {
				continue
			}
			walk.nodes[id] = n
			frontier = append(frontier, id)
			if n.Kind == graph.KindFunction {
				functions = append(functions, n)
			} else if level == 0 && inference != nil && n.RepoPrefix == seed.RepoPrefix {
				inference.collect(seed, n)
			}
		}
		if len(walk.nodes) == limit && level+1 < depth && len(frontier) != 0 {
			walk.truncated = true
		}
	}
	return functions, walk
}

// Check the bounded candidate graph against this particular Cargo target.
// Without a working tree only calls proven by the graph itself can qualify.
func (w *rustTestWalk) reaches(fn *graph.Node, module string, target *rustTestTarget) bool {
	if fn.ID == w.seed.ID {
		return true
	}
	seen := map[string]bool{fn.ID: true}
	frontier := []*graph.Node{fn}
	for level := 0; level < w.depth && len(frontier) != 0; level++ {
		var next []*graph.Node
		for _, from := range frontier {
			for _, e := range w.calls[from.ID] {
				to := w.nodes[e.To]
				if seen[e.To] || (from.RepoPrefix != to.RepoPrefix) != e.CrossRepo {
					continue
				}
				if !e.CrossRepo && e.EffectiveOrigin() == graph.OriginASTInferred {
					p, _ := e.Meta["rust_path"].(string)
					if target == nil || !target.matches(from, to, p, fn, module) {
						continue
					}
				}
				if to.ID == w.seed.ID {
					return true
				}
				seen[to.ID] = true
				next = append(next, to)
			}
		}
		frontier = next
	}
	return false
}

type rustTestLinks struct {
	truncated map[string]bool
	files     map[string]map[string]bool
	covered   map[string]bool
	commands  []string
}

func (r *rustTestLinks) link(test *rustTestCase, seed *graph.Node) {
	if r.files[test.fn.FilePath] == nil {
		r.files[test.fn.FilePath] = make(map[string]bool)
	}
	r.files[test.fn.FilePath][test.fn.Name] = true
	r.covered[seed.ID] = true
}

func (s *Server) rustLinkedTests(ctx context.Context, seeds []*graph.Node, depth int, inference *rustTestInference) rustTestLinks {
	if depth <= 0 {
		depth = changeTestDepth
	}
	links := rustTestLinks{files: make(map[string]map[string]bool), covered: make(map[string]bool), truncated: make(map[string]bool)}
	scope, _ := s.sessionScopeOptions(ctx)
	g := s.readerFor(ctx)
	cases := make(map[string]*rustTestCase)
	byRepo := make(map[string][]*rustTestCase)
	for _, seed := range seeds {
		if ctx.Err() != nil {
			break
		}
		if !scope.ScopeAllows(seed) {
			continue
		}
		functions, walk := rustTestCallers(ctx, g, seed, depth, inference, scope)
		if walk.truncated {
			links.truncated[seed.ID] = true
		}
		var ids []string
		for _, fn := range functions {
			if _, ok := cases[fn.ID]; !ok {
				ids = append(ids, fn.ID)
			}
		}
		var annotations map[string][]*graph.Edge
		if len(ids) != 0 {
			annotations = g.GetOutEdgesByNodeIDs(ids)
		}
		for _, fn := range functions {
			test, ok := cases[fn.ID]
			if !ok {
				test = rustRunner(fn, annotations[fn.ID])
				cases[fn.ID] = test
				if test != nil {
					byRepo[fn.RepoPrefix] = append(byRepo[fn.RepoPrefix], test)
				}
			}
			if test != nil {
				test.walks = append(test.walks, walk)
			}
		}
	}
	search := rustTestSearch{ctx: ctx}
	for _, prefix := range slices.Sorted(maps.Keys(byRepo)) {
		search.disk = s.rustTestDisk(ctx, prefix)
		search.manifests = make(map[string]*cargoTestManifest)
		byPackage := make(map[string][]*rustTestCase)
		for _, test := range byRepo[prefix] {
			if search.disk != nil {
				file := repoLocalVerificationPath(test.fn.FilePath, prefix, true)
				if dir, ok := search.packageDir(file); ok {
					byPackage[dir] = append(byPackage[dir], test)
					continue
				}
			}
			// A ref or an index without Cargo metadata still has graph
			// evidence, but no working copy selector we can promise.
			for _, walk := range test.walks {
				if walk.reaches(test.fn, "", nil) {
					links.link(test, walk.seed)
				}
			}
		}
		for _, dir := range slices.Sorted(maps.Keys(byPackage)) {
			search.linkCargoTests(dir, byPackage[dir], &links)
		}
		if search.disk != nil {
			search.disk.Close()
		}
	}
	if inference != nil {
		for id := range links.covered {
			delete(inference.helpers, id)
		}
	}
	slices.Sort(links.commands)
	links.commands = slices.Compact(links.commands)
	return links
}

func (s *Server) rustTestDisk(ctx context.Context, prefix string) *reviewDiskConfine {
	if requestReadsCommittedTree(ctx) || ctx.Err() != nil {
		return nil
	}
	root := s.repoRootFor(prefix)
	if view := requestViewPathRoot(ctx); view.root != "" {
		if !view.serves(prefix) {
			return nil
		}
		root = view.root
	}
	if root == "" {
		return nil
	}
	disk, err := openReviewDiskConfine(root, s.reviewRootAuthorityForRequest(ctx))
	if err != nil {
		return nil
	}
	return disk
}

// Impact includes non-call dependents and test helpers. Replace only the
// Rust part of the contract's test inventory, never the shared impact walk.
func (s *Server) rustContractTests(ctx context.Context, p *prediction) (*prediction, []string) {
	if p.impact == nil {
		return p, nil
	}
	var seeds []*graph.Node
	for _, n := range p.nodes {
		if n != nil && n.Language == "rust" {
			seeds = append(seeds, n)
		}
	}
	if len(seeds) == 0 {
		return p, nil
	}
	if p.rustLinks == nil {
		found := s.rustLinkedTests(ctx, seeds, changeTestDepth, nil)
		p.rustLinks = &found
	}
	links := p.rustLinks
	local, impact := *p, *p.impact
	impact.TestFiles = slices.Sorted(maps.Keys(links.files))
	for _, file := range p.impact.TestFiles {
		if path.Ext(file) != ".rs" {
			impact.TestFiles = append(impact.TestFiles, file)
		}
	}
	local.impact = &impact
	// The tests report may already have appended its own Go commands to
	// this array. Appending contract verification must not overwrite those.
	return &local, slices.Clip(links.commands)
}
