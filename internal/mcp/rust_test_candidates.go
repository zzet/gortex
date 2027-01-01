package mcp

import (
	"context"
	"fmt"
	"io/fs"
	"maps"
	"path"
	"path/filepath"
	"slices"
	"strings"

	"github.com/zzet/gortex/internal/graph"
	"github.com/zzet/gortex/internal/textsafe"
)

const noStaticTests = "no statically linked tests found"

type inferredTestCandidate struct {
	File             string `json:"file"`
	SuggestingSymbol string `json:"suggesting_symbol"`
	Reason           string `json:"reason"`
}

// Bound graph screening separately from source reads: unrelated run methods
// must not spend any of the command caller budget.
const (
	maxRustTestSeeds      = 64
	maxRustRunMethods     = 64
	maxRustCommandCallers = 16
)

type rustTestInference struct {
	helpers map[string]string // changed Rust symbol ID -> repository prefix
	runs    map[string]string // possible run method ID -> repository prefix
}

func (r *rustTestInference) addHelper(n *graph.Node) {
	if r.helpers == nil {
		r.helpers = make(map[string]string)
	}
	r.helpers[n.ID] = n.RepoPrefix
}

func (r *rustTestInference) addRun(id, repo string) {
	if r.runs == nil {
		r.runs = make(map[string]string)
	}
	if len(r.runs) < maxRustRunMethods {
		r.runs[id] = repo
	}
}

// Only a direct caller can suggest a command harness.
func (r *rustTestInference) collect(helper, caller *graph.Node) {
	if caller.Kind == graph.KindMethod && caller.Name == "run" && len(r.runs) < maxRustRunMethods {
		r.addHelper(helper)
		r.addRun(caller.ID, caller.RepoPrefix)
	}
}

// Impact already ran for the changed set. Its first tier includes non-call
// edges and excludes the seeds themselves, so include changed run methods
// too, and check the actual outgoing call and override together below.
func contractRustInference(p *prediction) rustTestInference {
	var r rustTestInference
	if p.impact == nil || len(p.impact.TestFiles) != 0 {
		return r
	}
	for _, n := range p.nodes[:min(len(p.nodes), maxRustTestSeeds)] {
		if n == nil || n.Language != "rust" {
			continue
		}
		r.addHelper(n)
		if n.Kind == graph.KindMethod && n.Name == "run" {
			r.addRun(n.ID, n.RepoPrefix)
		}
	}
	if len(r.helpers) != 0 {
		for _, entry := range p.impact.ScoredAtDepth(1) {
			if entry.Kind == string(graph.KindMethod) && entry.Name == "run" {
				r.addRun(entry.ID, entry.RepoPrefix)
			}
		}
	}
	return r
}

func (r *rustTestInference) commandCallers(g graph.Reader) map[string][]*graph.Node {
	ids := slices.Sorted(maps.Keys(r.runs))
	edges := g.GetOutEdgesByNodeIDs(ids)
	selected := ids[:0]
	for _, id := range ids {
		var override, direct bool
		for _, e := range edges[id] {
			switch e.Kind {
			case graph.EdgeOverrides:
				// Both unresolved::Command.run and <file>::Command.run. The
				// source check still requires the actual impl and name literal.
				override = override || strings.HasSuffix(e.To, "::Command.run")
			case graph.EdgeCalls:
				if repo, ok := r.helpers[e.To]; ok && repo == r.runs[id] {
					direct = true
				}
			}
		}
		if override && direct {
			selected = append(selected, id)
			if len(selected) == maxRustCommandCallers {
				break
			}
		}
	}
	if len(selected) == 0 {
		return nil
	}
	nodes := g.GetNodesByIDs(selected)
	byRepo := make(map[string][]*graph.Node)
	for _, id := range selected {
		n := nodes[id]
		if n == nil || n.Language != "rust" {
			continue
		}
		byRepo[n.RepoPrefix] = append(byRepo[n.RepoPrefix], n)
	}
	return byRepo
}

func (s *Server) rustTestCandidates(ctx context.Context, r *rustTestInference) ([]inferredTestCandidate, []string) {
	if len(r.helpers) == 0 || len(r.runs) == 0 || requestReadsCommittedTree(ctx) || ctx.Err() != nil {
		return nil, nil
	}
	byRepo := r.commandCallers(s.readerFor(ctx))
	var candidates []inferredTestCandidate
	filters := map[rustTestBinary][]string{}
	search := rustTestSearch{ctx: ctx}
	for _, prefix := range slices.Sorted(maps.Keys(byRepo)) {
		if !s.repoPrefixVisible(ctx, prefix) {
			continue
		}
		disk := s.rustTestDisk(ctx, prefix)
		if disk == nil {
			continue
		}
		search.disk = disk
		search.manifests = make(map[string]*cargoTestManifest)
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
				if bin.runnable {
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
		manifest, ok := textsafe.ShellQuote(filepath.FromSlash(bin.manifest))
		if !ok {
			continue
		}
		slices.Sort(modules)
		var selected []string
		for _, mod := range slices.Compact(modules) {
			if slices.ContainsFunc(selected, func(prefix string) bool { return strings.HasPrefix(mod, prefix+"_") }) {
				continue
			}
			selected = append(selected, mod)
			commands = append(commands, fmt.Sprintf("cargo test --manifest-path %s -p %s --test %s -- %s", manifest, bin.pkg, bin.target, mod))
		}
	}
	slices.Sort(commands)
	return commands
}
