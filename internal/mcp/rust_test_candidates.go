package mcp

import (
	"context"
	"fmt"
	"io/fs"
	"maps"
	"path"
	"slices"
	"strings"

	"github.com/zzet/gortex/internal/graph"
	"github.com/zzet/gortex/internal/query"
)

const noStaticTests = "no statically linked tests found"

type inferredTestCandidate struct {
	File             string `json:"file"`
	SuggestingSymbol string `json:"suggesting_symbol"`
	Reason           string `json:"reason"`
}

// Collect from the same bounded graph walk used to find static tests. Only a
// direct call is evidence: references, graph matches and transitive callers
// say nothing about the command implemented by this particular helper.
type rustTestInference struct{ callers map[string]*graph.Node }

func (r *rustTestInference) collect(helper *graph.Node, callers *query.SubGraph) {
	if helper.Language != "rust" || len(r.callers) >= 16 {
		return
	}
	for _, n := range callers.Nodes {
		if n == nil || n.Kind != graph.KindMethod || n.Name != "run" || n.Language != "rust" || n.RepoPrefix != helper.RepoPrefix || r.callers[n.ID] != nil {
			continue
		}
		for _, e := range callers.Edges {
			if e.From == n.ID && e.To == helper.ID && e.Kind == graph.EdgeCalls {
				if r.callers == nil {
					r.callers = make(map[string]*graph.Node)
				}
				r.callers[n.ID] = n
				if len(r.callers) >= 16 {
					return
				}
				break
			}
		}
	}
}

func (s *Server) rustTestCandidates(ctx context.Context, r *rustTestInference) ([]inferredTestCandidate, []string) {
	if len(r.callers) == 0 || requestReadsCommittedTree(ctx) {
		return nil, nil
	}
	byRepo := map[string][]*graph.Node{}
	for _, id := range slices.Sorted(maps.Keys(r.callers)) {
		n := r.callers[id]
		byRepo[n.RepoPrefix] = append(byRepo[n.RepoPrefix], n)
	}
	var candidates []inferredTestCandidate
	filters := map[rustTestBinary][]string{}
	for _, prefix := range slices.Sorted(maps.Keys(byRepo)) {
		root := s.repoRootFor(prefix)
		if view := requestViewPathRoot(ctx); view.root != "" {
			if !view.serves(prefix) {
				continue
			}
			root = view.root
		}
		if root == "" {
			continue
		}
		disk, err := openReviewDiskConfine(root, s.reviewRootAuthorityForRequest(ctx))
		if err != nil {
			continue
		}
		search := rustTestSearch{ctx: ctx, disk: disk, manifests: make(map[string]*cargoTestManifest)}
		byPackage := map[string]map[string][]nuCommandCaller{}
		for _, n := range byRepo[prefix] {
			file := strings.TrimPrefix(n.FilePath, prefix+"/")
			if !fs.ValidPath(file) || path.Ext(file) != ".rs" {
				continue
			}
			src, err := search.read(file)
			if err != nil {
				continue
			}
			cmd := rustCallerCommand(src, n)
			if cmd == "" {
				continue
			}
			dir, ok := search.packageDir(file)
			if !ok {
				continue
			}
			if byPackage[dir] == nil {
				byPackage[dir] = make(map[string][]nuCommandCaller)
			}
			module := strings.ReplaceAll(cmd, "-", "_")
			byPackage[dir][module] = append(byPackage[dir][module], nuCommandCaller{cmd, n.ID})
		}
		for _, dir := range slices.Sorted(maps.Keys(byPackage)) {
			search.modules(dir, byPackage[dir], func(file, module string, bin rustTestBinary, evidence nuCommandCaller) {
				candidates = append(candidates, inferredTestCandidate{File: path.Join(prefix, file), SuggestingSymbol: evidence.caller, Reason: fmt.Sprintf("test harness invokes %q, the command declared by this direct caller", evidence.command)})
				if bin.runnable && len(byRepo) == 1 {
					filters[bin] = append(filters[bin], module)
				}
			})
		}
		disk.Close()
	}
	slices.SortFunc(candidates, func(a, b inferredTestCandidate) int {
		if c := strings.Compare(a.File, b.File); c != 0 {
			return c
		}
		return strings.Compare(a.SuggestingSymbol, b.SuggestingSymbol)
	})
	return slices.Compact(candidates), rustFilteredCommands(filters)
}

// Group siblings only when one whole module name filters the others too
// (uniq and uniq_by). Never widen a filter to a namespace or a crate.
func rustFilteredCommands(byBinary map[rustTestBinary][]string) []string {
	var commands []string
	for bin, modules := range byBinary {
		slices.Sort(modules)
		var selected []string
		for _, mod := range slices.Compact(modules) {
			if slices.ContainsFunc(selected, func(prefix string) bool { return strings.HasPrefix(mod, prefix+"_") }) {
				continue
			}
			selected = append(selected, mod)
			commands = append(commands, fmt.Sprintf("cargo test -p %s --test %s -- %s", bin.pkg, bin.target, mod))
		}
	}
	slices.Sort(commands)
	return commands
}
