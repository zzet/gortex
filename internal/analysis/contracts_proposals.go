package analysis

import (
	"fmt"
	"slices"
	"strings"

	"github.com/zzet/gortex/internal/graph"
	"github.com/zzet/gortex/internal/parser"
	"github.com/zzet/gortex/internal/parser/rustparams"
	"github.com/zzet/gortex/internal/parser/tsitter/rust"
	"github.com/zzet/gortex/internal/query"
	"github.com/zzet/gortex/internal/resolver"
)

// Per-item verification statuses recorded in VerifyResult.Items. Checked
// means the item's available evidence was actually read; anything that
// could not be read is unverified or not_found, never checked.
const (
	VerifyStatusChecked    = "checked"
	VerifyStatusViolation  = "violation"
	VerifyStatusUnverified = "unverified"
	VerifyStatusNotFound   = "not_found"
)

// VerifyItemResult is the outcome for one SignatureChange, in input order.
// Violations and Errors are this item's own results before global
// deduplication; the top-level lists keep their established totals.
//
// A change whose symbol_id names no indexed node is checked as a proposed
// new Rust function or method when its file context validates against the
// index (see verifyRustProposal); other missing symbols keep the legacy
// "symbol not found" error.
type VerifyItemResult struct {
	Index          int      `json:"index"`
	SymbolID       string   `json:"symbol_id"`
	Status         string   `json:"status"`
	CheckedCallers int      `json:"checked_callers"`
	CheckedImpls   int      `json:"checked_impls"`
	Violations     int      `json:"violations"`
	Errors         []string `json:"errors,omitempty"`
	Evidence       string   `json:"evidence,omitempty"`
}

// verifyItemBase snapshots the global counters before one change is
// looked up; VerifyChanges attributes each item's delta from consecutive
// snapshots (and the final totals) in one pass after the loop, so an
// early continue in any hook still yields a complete item.
type verifyItemBase struct {
	violations int
	callers    int
	impls      int
	errors     int
}

func itemBaseOf(r *VerifyResult) verifyItemBase {
	return verifyItemBase{
		violations: len(r.Violations),
		callers:    r.CheckedCallers,
		impls:      r.CheckedImpls,
		errors:     len(r.Errors),
	}
}

type proposalOutcome struct {
	status            string
	errors            []string
	violations        []ContractViolation
	evidence          string
	repoPrefix        string
	callersLowerBound bool
	legacyNotFound    bool
}

func unverifiedProposal(message, evidence string) proposalOutcome {
	return proposalOutcome{status: VerifyStatusUnverified, errors: []string{message}, evidence: evidence}
}

// proposalCache shares the graph reads a batch of proposals needs: each
// file's nodes, each proposed name's exact-name index hits, and each
// file's root imports are read once.
type proposalCache struct {
	files   map[string][]*graph.Node
	names   map[string][]*graph.Node
	imports map[string]proposalImports
	byID    map[string]*graph.Node
}

type proposalImports struct {
	paths map[string]string
	glob  bool
	raws  []string
}

func newProposalCache() *proposalCache {
	return &proposalCache{
		files:   make(map[string][]*graph.Node),
		names:   make(map[string][]*graph.Node),
		imports: make(map[string]proposalImports),
		byID:    make(map[string]*graph.Node),
	}
}

func (c *proposalCache) fileNodes(g graph.Reader, file string) []*graph.Node {
	nodes, ok := c.files[file]
	if !ok {
		nodes = g.GetFileNodes(file)
		c.files[file] = nodes
	}
	return nodes
}

func (c *proposalCache) nodesNamed(g graph.Reader, name string) []*graph.Node {
	nodes, ok := c.names[name]
	if !ok {
		nodes = g.FindNodesByName(name)
		c.names[name] = nodes
	}
	return nodes
}

// nodesByIDs reads every not-yet-cached id in one batched lookup.
func (c *proposalCache) nodesByIDs(g graph.Reader, ids []string) map[string]*graph.Node {
	out := make(map[string]*graph.Node, len(ids))
	var missing []string
	for _, id := range ids {
		if n, ok := c.byID[id]; ok {
			if n != nil {
				out[id] = n
			}
			continue
		}
		missing = append(missing, id)
	}
	if len(missing) > 0 {
		fetched := g.GetNodesByIDs(missing)
		for _, id := range missing {
			c.byID[id] = fetched[id]
			if fetched[id] != nil {
				out[id] = fetched[id]
			}
		}
	}
	return out
}

func (c *proposalCache) fileImports(g graph.Reader, file string) proposalImports {
	imp, ok := c.imports[file]
	if !ok {
		imp.paths = resolver.RustRootUsePaths(g, file)
		for _, e := range g.GetOutEdges(file) {
			if e.Kind != graph.EdgeImports || e.Meta["rust_use_non_root"] == true {
				continue
			}
			raw, _ := e.Meta["rust_source_use_path"].(string)
			if raw == "" {
				continue
			}
			imp.raws = append(imp.raws, raw)
			if strings.Contains(raw, "*") {
				imp.glob = true
			}
		}
		c.imports[file] = imp
	}
	return imp
}

// verifyItemsVisible mirrors the compact producer's rule: per-item rows
// ride along in JSON exactly when they ride along in compact output.
func verifyItemsVisible(items []VerifyItemResult) bool {
	if len(items) > 1 {
		return true
	}
	for _, item := range items {
		if item.Evidence != "" || item.Status == VerifyStatusUnverified || item.Status == VerifyStatusNotFound {
			return true
		}
	}
	return false
}

// verifyRustProposal checks a change whose symbol_id names no indexed node
// as a proposed new Rust function or method. The symbol_id must carry its
// file context (<file>::<name> or <file>::<Owner>.<name>): the file must be
// indexed with Rust declarations, the proposed signature must parse as one
// Rust function declaration naming the same symbol, a method's owner must
// be an indexed Rust type in that file, and no indexed declaration in the
// file may already provide the name. Anything else is reported explicitly
// as unchecked rather than guessed from a similar name elsewhere. A
// change that does not validate as a Rust proposal at all keeps the
// legacy not-found outcome.
func verifyRustProposal(g graph.Reader, change SignatureChange, cache *proposalCache) proposalOutcome {
	id := change.SymbolID
	notFound := proposalOutcome{
		status:         VerifyStatusNotFound,
		errors:         []string{fmt.Sprintf("symbol not found: %s", id)},
		legacyNotFound: true,
	}
	if strings.TrimSpace(id) == "" {
		return unverifiedProposal("malformed change: symbol_id is empty; nothing was checked", "malformed id")
	}

	cut := strings.LastIndex(id, "::")
	if cut <= 0 || cut+2 >= len(id) {
		if _, _, _, ok := parseRustProposalSignature(change.NewSignature); ok {
			return unverifiedProposal(
				fmt.Sprintf("%s: proposed Rust declaration needs an indexed file context (<file>::<name>); nothing was checked", id),
				"no file context")
		}
		return notFound
	}
	file, qual := id[:cut], id[cut+2:]
	owner, name, hasOwner := "", qual, false
	if dot := strings.LastIndex(qual, "."); dot >= 0 {
		owner, name, hasOwner = qual[:dot], qual[dot+1:], true
	}
	if name == "" || (hasOwner && owner == "") {
		return unverifiedProposal(
			fmt.Sprintf("%s: malformed proposed Rust declaration id; nothing was checked", id),
			"malformed id")
	}

	nodes := cache.fileNodes(g, file)
	rustFile := false
	repoPrefix := ""
	for _, n := range nodes {
		if n.Language == "rust" {
			rustFile = true
		}
		if repoPrefix == "" && n.RepoPrefix != "" {
			repoPrefix = n.RepoPrefix
		}
	}
	if !rustFile {
		// A proposed declaration for a file that is not indexed (or is
		// indexed in another language) has no validated Rust context.
		// A .rs path or a Rust-shaped signature makes the intent clear
		// enough to say so; anything else keeps the legacy error other
		// languages have always returned for a missing symbol.
		if strings.HasSuffix(file, ".rs") {
			return unverifiedProposal(
				fmt.Sprintf("%s: proposed Rust declaration file %s is not indexed; nothing was checked", id, file),
				"file not indexed")
		}
		if _, _, _, ok := parseRustProposalSignature(change.NewSignature); ok {
			return unverifiedProposal(
				fmt.Sprintf("%s: proposed Rust declaration file %s is not an indexed Rust file; nothing was checked", id, file),
				"file not indexed")
		}
		return notFound
	}

	sigName, hasSelf, hasAsync, sigOK := parseRustProposalSignature(change.NewSignature)
	_, shapeOK := rustparams.Parse(change.NewSignature, false)
	if !sigOK || !shapeOK {
		return unverifiedProposal(
			fmt.Sprintf("%s: proposed Rust signature is not a valid Rust function declaration; nothing was checked", id),
			"signature invalid")
	}
	if sigName != name {
		return unverifiedProposal(
			fmt.Sprintf("%s: proposed Rust signature names %q but the symbol_id names %q; nothing was checked", id, sigName, name),
			"name mismatch")
	}

	ownerNode, ownerOK := validateProposalOwner(g, file, owner, hasOwner)
	if hasOwner && !ownerOK {
		return unverifiedProposal(
			fmt.Sprintf("%s: proposed Rust method owner %s is not an indexed Rust type in %s; nothing was checked", id, owner, file),
			"owner not in file")
	}
	if hasOwner && ownerNode.Kind == graph.KindInterface {
		return unverifiedProposal(
			fmt.Sprintf("%s: proposed Rust trait method on %s cannot be checked from the signature alone; nothing was checked", id, owner),
			"trait method unchecked")
	}
	if hasSelf && !hasOwner {
		return unverifiedProposal(
			fmt.Sprintf("%s: proposed Rust signature has a receiver but the symbol_id names no owner; nothing was checked", id),
			"receiver without owner")
	}

	if existing := proposalCollision(nodes, owner, name, hasOwner); existing != nil {
		return proposalOutcome{
			status: VerifyStatusViolation,
			violations: []ContractViolation{{
				SymbolID:    id,
				Name:        name,
				FilePath:    file,
				Kind:        "name_collision",
				Description: fmt.Sprintf("proposed Rust declaration %s collides with indexed declaration %s", id, existing.ID),
				RepoPrefix:  existing.RepoPrefix,
			}},
			evidence:   "collides with " + existing.ID,
			repoPrefix: repoPrefix,
		}
	}

	// Evidence beyond the file's own declarations: an imported or
	// glob-imported name would be shadowed or silently rebound, an
	// inherent method would shadow a trait method the owner already
	// offers, and a same-named declaration elsewhere may mean the
	// caller named the wrong file. None of these can be certified
	// clean from the signature alone, so they stay unverified and
	// name the indexed candidates found.
	if !hasOwner {
		imp := cache.fileImports(g, file)
		if path, imported := imp.paths[name]; imported {
			return unverifiedProposal(
				fmt.Sprintf("%s: proposed Rust function %s shadows import %s in %s; nothing was checked", id, name, path, file),
				"imported name")
		}
		if raw, bound := importRawBinds(imp.raws, name); bound {
			return unverifiedProposal(
				fmt.Sprintf("%s: proposed Rust function %s shadows import %s in %s; nothing was checked", id, name, raw, file),
				"imported name")
		}
		if targets, callers, unresolved := localNameCallers(g, cache, nodes, file, name); len(targets) > 0 {
			return unverifiedProposal(
				fmt.Sprintf("%s: callers in %s already resolve %s to %s; a local definition would rebind them (callers: %s); nothing was checked", id, file, name, candidateList(targets), candidateList(callers)),
				"callers rebind")
		} else if imp.glob && len(unresolved) > 0 {
			return unverifiedProposal(
				fmt.Sprintf("%s: %s is called in %s and may be glob-imported there; a local definition could rebind those callers (callers: %s); nothing was checked", id, name, file, candidateList(unresolved)),
				"glob callers may rebind")
		}
	} else if shadowed := traitMethodShadow(g, cache, ownerNode, name); len(shadowed) > 0 {
		return unverifiedProposal(
			fmt.Sprintf("%s: proposed inherent method %s.%s shadows trait method %s; existing callers may rebind; nothing was checked", id, bareOwner(owner), name, candidateList(shadowed)),
			"trait method shadow")
	} else if traits, callers := unenumerableTraitShadow(g, cache, nodes, ownerNode, owner, name); len(callers) > 0 {
		return unverifiedProposal(
			fmt.Sprintf("%s: proposed inherent method %s.%s may shadow %s, whose members are not indexed; existing calls on %s in %s (callers: %s); nothing was checked", id, bareOwner(owner), name, candidateList(traits), bareOwner(owner), file, candidateList(callers)),
			"unenumerable trait shadow")
	}
	if elsewhere := elsewhereCandidates(g, cache, file, owner, name, hasOwner); len(elsewhere) > 0 {
		return unverifiedProposal(
			fmt.Sprintf("%s: same-named %s outside %s: %s; the file may be wrong; nothing was checked", id, proposalKindWord(hasOwner), file, candidateList(elsewhere)),
			"same-name declaration elsewhere")
	}

	kind := "function " + name
	if hasOwner {
		kind = "method " + owner + "." + name
	}
	if hasAsync {
		kind = "async " + kind
	}
	return proposalOutcome{
		status:            VerifyStatusChecked,
		evidence:          fmt.Sprintf("new %s in %s; no collision, no indexed callers", kind, file),
		repoPrefix:        repoPrefix,
		callersLowerBound: true,
	}
}

// importRawBinds reports whether any recorded root use path binds name
// explicitly (a trailing ::name segment, or a name item inside a use
// group), covering bindings the root-paths index drops as ambiguous.
func importRawBinds(raws []string, name string) (string, bool) {
	for _, raw := range raws {
		trimmed := strings.TrimSpace(raw)
		if strings.HasSuffix(trimmed, "::"+name) {
			return trimmed, true
		}
		if open := strings.IndexByte(trimmed, '{'); open >= 0 {
			if close := strings.IndexByte(trimmed[open:], '}'); close >= 0 {
				for _, item := range strings.Split(trimmed[open+1:open+close], ",") {
					item = strings.TrimSpace(item)
					if item == name || strings.HasSuffix(item, "::"+name) {
						return trimmed, true
					}
				}
			}
		}
	}
	return "", false
}

func proposalKindWord(hasOwner bool) string {
	if hasOwner {
		return "method"
	}
	return "function"
}

// candidateList renders a bounded, sorted, deduplicated candidate list
// for diagnostics.
func candidateList(ids []string) string {
	if len(ids) == 0 {
		return ""
	}
	sorted := slices.Clone(ids)
	slices.Sort(sorted)
	sorted = slices.Compact(sorted)
	if len(sorted) > 3 {
		sorted = append(sorted[:3], fmt.Sprintf("+%d more", len(sorted)-3))
	}
	return strings.Join(sorted, ", ")
}

// localNameCallers finds callers declared in file that already invoke the
// proposed name: targets resolved outside the file, and unresolved
// targets (which a glob import in the file may currently supply).
// Resolved targets are read in one batched lookup, not per call edge.
func localNameCallers(g graph.Reader, cache *proposalCache, fileNodes []*graph.Node, file, name string) (targets, callers, unresolved []string) {
	type resolvedCall struct{ caller, to string }
	var resolved []resolvedCall
	seenTarget := make(map[string]bool)
	var targetIDs []string
	for _, n := range fileNodes {
		for _, e := range g.GetOutEdges(n.ID) {
			if e.Kind != graph.EdgeCalls || query.IsSpeculativeUsageEdge(e) {
				continue
			}
			if graph.IsUnresolvedTarget(e.To) {
				// Bare free calls only: a selector call (*.name) invokes
				// some receiver's method, never this free function.
				if graph.UnresolvedName(e.To) == name {
					unresolved = append(unresolved, n.ID)
				}
				continue
			}
			if query.IsSuppressibleUsageNameMatch(e) {
				continue
			}
			resolved = append(resolved, resolvedCall{caller: n.ID, to: e.To})
			if !seenTarget[e.To] {
				seenTarget[e.To] = true
				targetIDs = append(targetIDs, e.To)
			}
		}
	}
	nodesByID := cache.nodesByIDs(g, targetIDs)
	for _, call := range resolved {
		if target := nodesByID[call.to]; target != nil && target.Name == name && target.Language == "rust" && target.FilePath != file {
			targets = append(targets, target.ID)
			callers = append(callers, call.caller)
		}
	}
	return targets, callers, unresolved
}

// unenumerableTraitShadow covers traits whose members are not in the
// index (derived traits, traits from other crates): when the owner
// implements such a trait and existing calls in the file already invoke
// the proposed name on this type — a typed receiver, or self inside the
// owner's own impl — an inherent method would shadow them. Calls on
// other receivers, or with no receiver evidence, do not count.
func unenumerableTraitShadow(g graph.Reader, cache *proposalCache, fileNodes []*graph.Node, ownerNode *graph.Node, owner, name string) (traits, callers []string) {
	traitNames := make(map[string]bool)
	for _, e := range g.GetOutEdges(ownerNode.ID) {
		if e.Kind != graph.EdgeImplements {
			continue
		}
		trait := g.GetNode(e.To)
		if trait == nil {
			if graph.IsUnresolvedTarget(e.To) {
				if traitName := graph.UnresolvedName(e.To); traitName != "" {
					traitNames[traitName] = true
				}
			}
			continue
		}
		if trait.Language != "rust" {
			continue
		}
		enumerable := false
		for _, member := range g.GetInEdges(trait.ID) {
			if member.Kind != graph.EdgeMemberOf {
				continue
			}
			if m := g.GetNode(member.From); m != nil && (m.Kind == graph.KindMethod || m.Kind == graph.KindFunction) {
				enumerable = true
				break
			}
		}
		if !enumerable {
			traitNames[trait.Name] = true
		}
	}
	if len(traitNames) == 0 {
		return nil, nil
	}
	type resolvedCall struct{ caller, to string }
	var resolved []resolvedCall
	seenTarget := make(map[string]bool)
	var targetIDs []string
	for _, n := range fileNodes {
		for _, e := range g.GetOutEdges(n.ID) {
			if e.Kind != graph.EdgeCalls || query.IsSpeculativeUsageEdge(e) {
				continue
			}
			if !callOnOwner(e, n, owner) {
				continue
			}
			if graph.IsUnresolvedTarget(e.To) {
				if unresolvedCallNamed(e.To, name) {
					callers = append(callers, n.ID)
				}
				continue
			}
			if query.IsSuppressibleUsageNameMatch(e) {
				continue
			}
			resolved = append(resolved, resolvedCall{caller: n.ID, to: e.To})
			if !seenTarget[e.To] {
				seenTarget[e.To] = true
				targetIDs = append(targetIDs, e.To)
			}
		}
	}
	nodesByID := cache.nodesByIDs(g, targetIDs)
	for _, call := range resolved {
		target := nodesByID[call.to]
		if target == nil || target.Name != name || target.Language != "rust" {
			continue
		}
		if targetOwner, has := nodeOwnerSegment(target); has && traitNames[targetOwner] {
			callers = append(callers, call.caller)
		}
	}
	if len(callers) == 0 {
		return nil, nil
	}
	for traitName := range traitNames {
		traits = append(traits, traitName)
	}
	return traits, callers
}

// unresolvedCallNamed reports whether an unresolved call target names the
// proposed symbol, in either parked form: free calls park on
// "unresolved::<name>", selector (method) calls on
// "unresolved::*.<name>" — graph.UnresolvedName alone returns
// "*.clone" for the latter, never the bare name. Method proposals only:
// callers must also carry receiver evidence for the owner, so an
// unrelated object's *.name call never counts. Free-function proposals
// match the bare form exactly.
func unresolvedCallNamed(to, name string) bool {
	suffix := graph.UnresolvedName(to)
	return suffix == name || suffix == "*."+name
}

// receiverBaseName reduces a stamped receiver type to its base type
// spelling: references (&Book, &mut Book, &'a Book) and generics around
// it do not change which type a call is on, but a module path prefix
// (other::Book) is preserved — it names a different type than bare Book.
func receiverBaseName(rt string) string {
	for tok := range strings.FieldsFuncSeq(rt, func(r rune) bool {
		return r == '&' || r == ' ' || r == '\t' || r == '\r' || r == '\n'
	}) {
		if tok == "mut" || strings.HasPrefix(tok, "'") {
			continue
		}
		return bareOwner(tok)
	}
	return ""
}

// callOnOwner reports whether a call edge carries receiver evidence tying
// it to owner: a typed receiver naming the owner, or self/self.* inside
// a method of the owner itself.
func callOnOwner(e *graph.Edge, caller *graph.Node, owner string) bool {
	if rt, _ := e.Meta["receiver_type"].(string); rt != "" {
		return receiverBaseName(rt) == bareOwner(owner)
	}
	if r, _ := e.Meta["rust_recv"].(string); r == "self" || r == "Self" {
		if callerOwner, has := nodeOwnerSegment(caller); has {
			return bareOwner(callerOwner) == bareOwner(owner)
		}
	}
	if ex, _ := e.Meta["rust_recv_expr"].(string); ex == "self" || ex == "Self" {
		if callerOwner, has := nodeOwnerSegment(caller); has {
			return bareOwner(callerOwner) == bareOwner(owner)
		}
	}
	return false
}

// traitMethodShadow returns the trait methods named name on traits the
// owner type implements. An inherent method of the same name takes
// precedence over them, silently rebinding existing callers.
func traitMethodShadow(g graph.Reader, cache *proposalCache, ownerNode *graph.Node, name string) []string {
	// Implements edges commonly target the trait by its unresolved
	// name ("unresolved::Named"); resolution to the trait node is
	// not guaranteed, so collect trait names first and match methods
	// by owner segment against them.
	traitNames := make(map[string]bool)
	var traits []*graph.Node
	for _, e := range g.GetOutEdges(ownerNode.ID) {
		if e.Kind != graph.EdgeImplements {
			continue
		}
		if trait := g.GetNode(e.To); trait != nil {
			if trait.Language == "rust" {
				traits = append(traits, trait)
				traitNames[trait.Name] = true
			}
			continue
		}
		if graph.IsUnresolvedTarget(e.To) {
			if traitName := graph.UnresolvedName(e.To); traitName != "" {
				traitNames[traitName] = true
			}
		}
	}
	if len(traitNames) == 0 {
		return nil
	}
	var ids []string
	for _, trait := range traits {
		for _, member := range g.GetInEdges(trait.ID) {
			if member.Kind != graph.EdgeMemberOf {
				continue
			}
			if m := g.GetNode(member.From); m != nil && m.Name == name && (m.Kind == graph.KindMethod || m.Kind == graph.KindFunction) {
				ids = append(ids, m.ID)
			}
		}
	}
	if len(ids) == 0 {
		for _, cand := range cache.nodesNamed(g, name) {
			if cand.Language != "rust" {
				continue
			}
			if candOwner, has := nodeOwnerSegment(cand); has && traitNames[candOwner] {
				ids = append(ids, cand.ID)
			}
		}
	}
	return ids
}

// elsewhereCandidates returns same-named indexed callables outside the
// proposed file: free functions for a function proposal, and methods
// under the same owner base for a method proposal.
func elsewhereCandidates(g graph.Reader, cache *proposalCache, file, owner, name string, hasOwner bool) []string {
	var ids []string
	for _, cand := range cache.nodesNamed(g, name) {
		if cand.FilePath == file || cand.Language != "rust" {
			continue
		}
		if !hasOwner {
			if cand.Kind == graph.KindFunction {
				ids = append(ids, cand.ID)
			}
			continue
		}
		if cand.Kind != graph.KindMethod {
			continue
		}
		if candOwner, has := nodeOwnerSegment(cand); has && bareOwner(candOwner) == bareOwner(owner) {
			ids = append(ids, cand.ID)
		}
	}
	return ids
}

// validateProposalOwner resolves a proposed method's owner segment to an
// indexed type or trait declared in the same file. Generic spellings
// (Replacer<M>) resolve through their bare type node.
func validateProposalOwner(g graph.Reader, file, owner string, hasOwner bool) (*graph.Node, bool) {
	if !hasOwner {
		return nil, true
	}
	ownerNode := g.GetNode(file + "::" + owner)
	if ownerNode == nil {
		if base, _, generic := strings.Cut(owner, "<"); generic {
			ownerNode = g.GetNode(file + "::" + base)
		}
	}
	if ownerNode == nil || ownerNode.FilePath != file || ownerNode.Language != "rust" {
		return nil, false
	}
	if ownerNode.Kind != graph.KindType && ownerNode.Kind != graph.KindInterface {
		return nil, false
	}
	return ownerNode, true
}

// proposalCollision returns an indexed callable among the file's own nodes
// that already provides the proposed name under the proposed owner.
func proposalCollision(fileNodes []*graph.Node, owner, name string, hasOwner bool) *graph.Node {
	var found *graph.Node
	for _, cand := range fileNodes {
		if cand.Name != name || cand.Language != "rust" {
			continue
		}
		if cand.Kind != graph.KindFunction && cand.Kind != graph.KindMethod {
			continue
		}
		candOwner, candHas := nodeOwnerSegment(cand)
		if candHas != hasOwner {
			continue
		}
		if hasOwner && bareOwner(candOwner) != bareOwner(owner) {
			continue
		}
		if found == nil || cand.ID < found.ID {
			found = cand
		}
	}
	return found
}

// nodeOwnerSegment splits an indexed callable's owner segment from its id
// of the form <file>::[<Owner>.]<name>.
func nodeOwnerSegment(n *graph.Node) (owner string, hasOwner bool) {
	qual, found := strings.CutPrefix(n.ID, n.FilePath+"::")
	if !found {
		// Fall back to the receiver meta (generic spellings preserved).
		if recv, _ := n.Meta["receiver"].(string); recv != "" {
			return recv, true
		}
		return "", false
	}
	if dot := strings.LastIndex(qual, "."); dot >= 0 {
		return qual[:dot], true
	}
	return "", false
}

func bareOwner(owner string) string {
	base, _, _ := strings.Cut(owner, "<")
	return base
}

// parseRustProposalSignature reads the declared name, receiver presence and
// async qualifier of one complete Rust function declaration, using the same
// grammar acceptance as rustparams.Parse.
func parseRustProposalSignature(signature string) (name string, hasSelf, hasAsync, ok bool) {
	sig := strings.TrimSpace(signature)
	if sig == "" {
		return "", false, false, false
	}
	src := append([]byte(sig), '\n', ';')
	tree, err := parser.ParseFile(src, rust.GetLanguage())
	if err != nil {
		return "", false, false, false
	}
	defer tree.Close()
	root := tree.RootNode()
	if root.HasError() {
		return "", false, false, false
	}
	var fnFound bool
	for item := range root.NamedChildren() {
		switch item.Type() {
		case "line_comment", "block_comment":
		case "attribute_item":
			if fnFound {
				return "", false, false, false
			}
		case "empty_statement":
			if int(item.StartByte()) != len(src)-1 {
				return "", false, false, false
			}
		case "function_item", "function_signature_item":
			if fnFound {
				return "", false, false, false
			}
			fnFound = true
			nameNode := item.ChildByFieldName("name")
			if nameNode == nil {
				return "", false, false, false
			}
			name = nameNode.Content(src)
			for i := range int(item.ChildCount()) {
				child := item.Child(i)
				if child.Type() == "function_modifiers" {
					for j := range int(child.ChildCount()) {
						if tok := child.Child(j); tok != nil && tok.Content(src) == "async" {
							hasAsync = true
						}
					}
				} else if !child.IsNamed() && child.Content(src) == "async" {
					hasAsync = true
				}
			}
			if params := item.ChildByFieldName("parameters"); params != nil {
				for param := range params.NamedChildren() {
					if param.Type() == "self_parameter" {
						hasSelf = true
					}
					if pat := param.ChildByFieldName("pattern"); pat != nil && pat.Type() == "self" {
						hasSelf = true
					}
				}
			}
		default:
			return "", false, false, false
		}
	}
	if !fnFound || name == "" {
		return "", false, false, false
	}
	return name, hasSelf, hasAsync, true
}
