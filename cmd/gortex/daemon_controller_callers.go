package main

import (
	"context"
	"path/filepath"
	"slices"
	"strings"

	"github.com/zzet/gortex/internal/daemon"
	"github.com/zzet/gortex/internal/graph"
	"github.com/zzet/gortex/internal/graphpath"
)

// SymbolCallers lists the files and lines that call the named functions of
// one file.
//
// The PostToolUse hook tells an agent its edit broke these calls, so it is
// answered only from the graph of Path's own working copy: a fallback graph
// describes other content. Calls the resolver matched by name alone are left
// out, and so are calls through an interface, which break where the type is
// used as that interface rather than at the call.
func (c *realController) SymbolCallers(ctx context.Context, p daemon.SymbolCallersParams) (daemon.SymbolCallersResult, error) {
	var out daemon.SymbolCallersResult
	if c == nil || p.Path == "" || len(p.Symbols) == 0 {
		return out, nil
	}
	abs := p.Path
	if resolved, err := filepath.Abs(abs); err == nil {
		abs = resolved
	}
	if rec, classified := c.pendingRepoLoadForPath(abs); classified && !rec.State.Ready() {
		return out, nil
	}
	view := c.resolveProbeView(ctx, abs)
	defer view.release()
	if !view.servable || (view.answer != nil && !view.answer.Exact) {
		return out, nil
	}
	reader := view.reader
	if reader == nil {
		reader = c.graph
	}
	if reader == nil {
		return out, nil
	}
	prefix, key, ok := c.fileGraphKey(abs, view)
	if !ok {
		return out, nil
	}
	root := view.root
	if root == "" {
		if _, root, ok = c.trackedRoot(abs); !ok {
			return out, nil
		}
	}
	out.Answered = true

	canonicalKey := graphpath.Norm(key)
	nodes := reader.GetFileNodes(canonicalKey)
	if len(nodes) == 0 && key != canonicalKey {
		nodes = reader.GetFileNodes(key)
	}
	for _, symbol := range p.Symbols {
		lines := make(map[string][]int)
		for _, n := range nodes {
			if !declaresSymbol(n, prefix, symbol) {
				continue
			}
			for _, e := range reader.GetInEdges(n.ID) {
				rel, ok := callSiteFile(e, prefix)
				if ok && !slices.Contains(lines[rel], e.Line) {
					lines[rel] = append(lines[rel], e.Line)
				}
			}
		}
		files := make([]string, 0, len(lines))
		for rel := range lines {
			files = append(files, rel)
		}
		slices.Sort(files)
		for _, rel := range files {
			slices.Sort(lines[rel])
			out.Files = append(out.Files, daemon.CallingFile{
				Symbol: symbol,
				Path:   filepath.Join(root, filepath.FromSlash(rel)),
				Lines:  lines[rel],
			})
		}
	}
	return out, nil
}

// declaresSymbol reports whether n is the function or method symbol names.
func declaresSymbol(n *graph.Node, prefix string, symbol daemon.CalledSymbol) bool {
	if n == nil || n.Name != symbol.Name || (prefix != "" && n.RepoPrefix != prefix) {
		return false
	}
	if symbol.Receiver == "" {
		return n.Kind == graph.KindFunction
	}
	receiver, _ := n.Meta["receiver"].(string)
	return n.Kind == graph.KindMethod && receiver == symbol.Receiver
}

// callSiteFile returns the repository-relative file of a call edge, or false
// for an edge that is no direct, resolved call from the same repository.
func callSiteFile(e *graph.Edge, prefix string) (string, bool) {
	if e == nil || e.Kind != graph.EdgeCalls || e.FilePath == "" || e.Line <= 0 || e.IsSpeculative() {
		return "", false
	}
	switch e.EffectiveOrigin() {
	case graph.OriginLSPResolved, graph.OriginASTResolved, graph.OriginASTInferred:
	default:
		return "", false
	}
	file := graphpath.Norm(e.FilePath)
	if prefix == "" {
		return file, true
	}
	return strings.CutPrefix(file, prefix+"/")
}
