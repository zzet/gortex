package mcp

import (
	"context"
	"maps"
	"path"
	"slices"
	"strings"

	"github.com/zzet/gortex/internal/graph"
	"github.com/zzet/gortex/internal/indexer"
)

// Rust's test_role, is_test and derived tests edges also describe support
// code in tests/. Only a runner attribute identifies a test entry point.
type rustTestCase struct {
	fn        *graph.Node
	seeds     []*graph.Node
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

// General caller queries also follow references and service matches, and
// may return only the first discovery edge. Filter before admitting a node
// so a shorter reference cannot hide a real call path through a helper.
func rustTestCallers(ctx context.Context, g graph.Reader, seed *graph.Node, depth int, inference *rustTestInference) []*graph.Node {
	const limit = 100 // same caller budget as change.tests
	var functions []*graph.Node
	if seed.Kind == graph.KindFunction {
		functions = append(functions, seed)
	}
	seen := map[string]bool{seed.ID: true}
	frontier := []string{seed.ID}
	for level := 0; level < depth && len(frontier) != 0 && len(seen) < limit && ctx.Err() == nil; level++ {
		incoming := g.GetInEdgesByNodeIDs(frontier)
		var next []string
		for _, id := range frontier {
			for _, e := range incoming[id] {
				if len(seen) == limit {
					break
				}
				if e.Kind != graph.EdgeCalls || seen[e.From] || e.IsSpeculative() || !graph.MeetsMinTier(e.EffectiveOrigin(), graph.OriginASTResolved) {
					continue
				}
				seen[e.From] = true
				next = append(next, e.From)
			}
		}
		if len(next) == 0 {
			break
		}
		nodes := g.GetNodesByIDs(next)
		frontier = next[:0]
		for _, id := range next {
			n := nodes[id]
			if n == nil || n.RepoPrefix != seed.RepoPrefix || n.Language != "rust" {
				continue
			}
			frontier = append(frontier, id)
			if n.Kind == graph.KindFunction {
				functions = append(functions, n)
			} else if level == 0 && inference != nil {
				inference.collect(seed, n)
			}
		}
	}
	return functions
}

type rustTestLinks struct {
	files    map[string]map[string]bool
	covered  map[string]bool
	commands []string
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
	links := rustTestLinks{files: make(map[string]map[string]bool), covered: make(map[string]bool)}
	g := s.readerFor(ctx)
	cases := make(map[string]*rustTestCase)
	byRepo := make(map[string][]*rustTestCase)
	for _, seed := range seeds {
		if ctx.Err() != nil {
			break
		}
		functions := rustTestCallers(ctx, g, seed, depth, inference)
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
				test.seeds = append(test.seeds, seed)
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
			for _, seed := range test.seeds {
				links.link(test, seed)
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
	links := s.rustLinkedTests(ctx, seeds, changeTestDepth, nil)
	local, impact := *p, *p.impact
	impact.TestFiles = slices.Sorted(maps.Keys(links.files))
	for _, file := range p.impact.TestFiles {
		if path.Ext(file) != ".rs" {
			impact.TestFiles = append(impact.TestFiles, file)
		}
	}
	local.impact = &impact
	return &local, links.commands
}
