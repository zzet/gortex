package mcp

import (
	"context"
	"fmt"
	"sort"
	"strings"

	"github.com/mark3labs/mcp-go/mcp"

	"github.com/zzet/gortex/internal/graph"
)

// resolveNameToIDs returns the path-qualified node ids of every definition
// (function / method / type / …) that the given shorthand names and that the
// session may see, sorted and de-duped — so a caller can pass "Bar" or
// "Type.Bar" instead of "pkg/foo.go::Type.Bar". It matches the way the read
// facade's shorthand does: a placeholder (an external or a stdlib stub)
// counts only when no indexed definition has the name. Returns nil for an
// empty name or no match. The ids reach the agent in the ambiguity answer, so
// another workspace's definitions must never be among them.
func (s *Server) resolveNameToIDs(ctx context.Context, name string) []string {
	reader := s.readerFor(ctx)
	if reader == nil || name == "" {
		return nil
	}
	seen := map[string]bool{}
	var ids, placeholders []string
	for _, n := range s.shorthandNameCandidates(ctx, reader, name) {
		if n == nil || n.ID == "" || seen[n.ID] || !nodeIsDefinitionKind(n.Kind) || !nodeNamedByShorthand(n, name) || !s.nodeInSessionScope(ctx, n) {
			continue
		}
		seen[n.ID] = true
		if isPlaceholderNode(n) {
			placeholders = append(placeholders, n.ID)
			continue
		}
		ids = append(ids, n.ID)
	}
	if len(ids) == 0 {
		ids = placeholders
	}
	sort.Strings(ids)
	return ids
}

// hiddenPlaceholders returns the placeholder ids (externals and stdlib
// stubs) a shorthand also names but that were left out of candidates
// because indexed definitions have the name. An ambiguity answer lists them
// under their own key, so a caller who means the dependency's symbol still
// learns its full id. keep, when set, narrows the nodes considered the way
// the resolver did.
func (s *Server) hiddenPlaceholders(ctx context.Context, name string, candidates []string, keep func(*graph.Node) bool) []string {
	reader := s.readerFor(ctx)
	if reader == nil || name == "" {
		return nil
	}
	offered := make(map[string]bool, len(candidates))
	for _, id := range candidates {
		offered[id] = true
	}
	var ids []string
	for _, n := range s.shorthandNameCandidates(ctx, reader, name) {
		if n == nil || offered[n.ID] || !isPlaceholderNode(n) || (keep != nil && !keep(n)) || !nodeNamedByShorthand(n, name) || !s.nodeInSessionScope(ctx, n) {
			continue
		}
		offered[n.ID] = true
		ids = append(ids, n.ID)
	}
	sort.Strings(ids)
	return ids
}

// maxListedPlaceholders caps the placeholders an ambiguity answer lists: a
// common name (Error, New) can match hundreds of dependency stubs.
const maxListedPlaceholders = 20

// setPlaceholders lists placeholders under the placeholders key, the first
// maxListedPlaceholders of them, with placeholders_total when the cap
// applies. It adds nothing when the list is empty.
func setPlaceholders(answer map[string]any, placeholders []string) {
	if len(placeholders) == 0 {
		return
	}
	if len(placeholders) > maxListedPlaceholders {
		answer["placeholders_total"] = len(placeholders)
		placeholders = placeholders[:maxListedPlaceholders]
	}
	answer["placeholders"] = placeholders
}

// withHiddenPlaceholders adds the placeholders key to a facade ambiguity
// answer's data when the shorthand also names any.
func (s *Server) withHiddenPlaceholders(ctx context.Context, data map[string]any, name string, candidates []string) map[string]any {
	setPlaceholders(data, s.hiddenPlaceholders(ctx, name, candidates, nil))
	return data
}

// resolveSymbolTarget resolves a tool's symbol target, which may be a full node
// id or a bare symbol name. An exact (or repo-relative) id always wins — a valid
// id is never reinterpreted as a name. A bare name that matches exactly one
// definition resolves to that id; a name matching several returns ("",
// candidates) so the caller can ask the user to disambiguate; an unmatched
// target is returned unchanged so the tool surfaces its own not-found caveat.
func (s *Server) resolveSymbolTarget(ctx context.Context, target string) (id string, candidates []string) {
	if target == "" {
		return "", nil
	}
	reader := s.readerFor(ctx)
	if r := s.resolveSymbolID(ctx, target); reader != nil && reader.GetNode(r) != nil {
		return r, nil
	}
	if !strings.Contains(target, "::") {
		if ids := s.resolveNameToIDs(ctx, target); len(ids) == 1 {
			return ids[0], nil
		} else if len(ids) > 1 {
			return "", ids
		}
	}
	return target, nil
}

// symbolDisambiguationResult renders the candidate definitions a bare name
// matched, so the agent re-calls the tool with one of the path-qualified ids.
func (s *Server) symbolDisambiguationResult(ctx context.Context, req mcp.CallToolRequest, tool, name string, candidates []string) (*mcp.CallToolResult, error) {
	out := make([]map[string]any, 0, len(candidates))
	reader := s.readerFor(ctx)
	for _, id := range candidates {
		m := map[string]any{"id": id}
		if reader != nil {
			if n := reader.GetNode(id); n != nil {
				m["name"] = n.Name
				m["kind"] = string(n.Kind)
				m["file_path"] = n.FilePath
			}
		}
		out = append(out, m)
	}
	payload := map[string]any{
		"ambiguous":  true,
		"tool":       tool,
		"name":       name,
		"candidates": out,
		"hint":       fmt.Sprintf("%q matches %d definitions; re-call %s with one of the candidate ids", name, len(candidates), tool),
	}
	setPlaceholders(payload, s.hiddenPlaceholders(ctx, name, candidates, func(n *graph.Node) bool { return nodeIsDefinitionKind(n.Kind) }))
	return s.respondJSONOrTOON(ctx, req, payload)
}

// resolveSymbolID normalizes a possibly repo-relative symbol id to its
// canonical graph id. A full id that already names a node is returned
// unchanged (exact match first, so a valid id is never reinterpreted).
// Otherwise, when the calling session's working directory maps to a
// tracked repo, the repo prefix is prepended and tried — so a caller
// inside a repo can pass repo-relative ids (internal/x.go::Foo) instead of
// the prefixed form (gortex/internal/x.go::Foo). Falls back to the input
// id (which then surfaces the not-found caveat) when neither resolves.
// Safe for any id: a non-symbol id (memory/note/overlay) never matches a
// node, so it is returned unchanged.
func (s *Server) resolveSymbolID(ctx context.Context, id string) string {
	resolved, node := s.lookupSymbolID(ctx, id)
	if node != nil {
		return resolved
	}
	return id
}

// A projection may contain a new declaration missing from the reader. Keep
// its canonical candidate on a miss, but never reinterpret an exact graph
// identity (including synthetic nodes with no backing file) as a path.
func (s *Server) projectionTarget(ctx context.Context, id string) (string, string) {
	resolved, node := s.lookupSymbolID(ctx, id)
	if node != nil {
		if !graph.IsAuditableRepoSourceNode(node) {
			return resolved, ""
		}
		file, _ := splitVirtualSymbolScope(node.FilePath)
		return resolved, file
	}
	_, file, _, _, _ := parsePhysicalSymbolID(resolved)
	if file == "ext" {
		file = ""
	}
	return resolved, file
}

func (s *Server) lookupSymbolID(ctx context.Context, id string) (string, *graph.Node) {
	reader := s.readerFor(ctx)
	if id == "" || reader == nil {
		return id, nil
	}
	if node := reader.GetNode(id); node != nil {
		return id, node
	}
	// Only an unrouted bare ID needs CWD disambiguation. In a checkout
	// the path resolver owns prefix precedence, including collisions.
	if s.multiIndexer != nil && requestViewPathRoot(ctx).root == "" {
		if cwd := SessionCWDFromContext(ctx); cwd != "" && matchedRepoPrefix(s.multiIndexer, id) == "" {
			if prefix := s.cwdRepoPrefix(ctx, cwd); prefix != "" {
				candidate := prefix + "/" + id
				if node := reader.GetNode(candidate); node != nil {
					return candidate, node
				}
			}
		}
	}
	if rel := s.graphRelID(ctx, id); rel != id {
		return rel, reader.GetNode(rel)
	}
	return id, nil
}

// graphRelID normalises the file-path part of a symbol id (path[#scope]::Name)
// to the graph's stored repo-prefixed form, skipping synthetic ext:: ids and
// preserving any virtual scope (#code, #script:N).
func (s *Server) graphRelID(ctx context.Context, id string) string {
	_, diskFile, virtualScope, localPart, ok := parsePhysicalSymbolID(id)
	if !ok || diskFile == "ext" {
		return id
	}
	if graphFile := s.graphRelPath(ctx, diskFile); graphFile != "" && graphFile != diskFile {
		return graphFile + virtualScope + "::" + localPart
	}
	return id
}

// symbolIDArg extracts the required "id" argument and normalizes it via
// resolveSymbolID, so every symbol-id tool accepts repo-relative ids.
func (s *Server) symbolIDArg(ctx context.Context, req mcp.CallToolRequest) (string, error) {
	id, err := req.RequireString("id")
	if err != nil {
		return "", err
	}
	return s.resolveSymbolID(ctx, id), nil
}

// ambiguousSymbolTarget is a bare name that matched several definitions.
type ambiguousSymbolTarget struct {
	name       string
	candidates []string
}

// resolveImpactTargets resolves each change-impact id the way
// resolveSymbolTarget does for single-symbol tools, stopping at the first
// bare name that matches several definitions.
func (s *Server) resolveImpactTargets(ctx context.Context, targets []string) (ids []string, ambiguous *ambiguousSymbolTarget) {
	ids = make([]string, 0, len(targets))
	for _, target := range targets {
		id, candidates := s.resolveSymbolTarget(ctx, target)
		if len(candidates) > 0 {
			return nil, &ambiguousSymbolTarget{name: target, candidates: candidates}
		}
		if id != "" {
			ids = append(ids, id)
		}
	}
	return ids, nil
}

// splitUnresolvedImpactIDs separates the ids reader knows from the ones it
// doesn't. An id counts as known when it names a node or still has edges (a
// symbol whose file an editor buffer removed keeps its relations).
func splitUnresolvedImpactIDs(reader graph.Reader, ids []string) (resolved, unresolved []string) {
	if reader == nil {
		return ids, nil
	}
	for _, id := range ids {
		if reader.GetNode(id) == nil && len(reader.GetOutEdges(id)) == 0 && len(reader.GetInEdges(id)) == 0 {
			unresolved = append(unresolved, id)
			continue
		}
		resolved = append(resolved, id)
	}
	return resolved, unresolved
}
