package analysis

import (
	"fmt"
	"maps"
	"slices"
	"strings"

	"github.com/zzet/gortex/internal/graph"
	"github.com/zzet/gortex/internal/query"
)

// Whole-declaration checks for Rust traits and derived traits. Evidence
// rules match checkRustTrait: only explicit trait impls and proven
// (non-speculative, non-name-only) call edges count; everything else
// becomes an incomplete note. All loops are deterministic (sorted keys)
// and capped at MaxVerifiedCallers sites.

func (r *VerifyResult) traitIncomplete(traitID, detail string) {
	r.addUnknown(fmt.Sprintf("%s: Rust whole-trait verification incomplete: %s", traitID, detail))
}

// rustUnsupportedSignatureMessage preserves the structural caveat when the
// derive pass verified a struct/enum proposal: derived traits were checked
// even though the shape itself was not.
func rustUnsupportedSignatureMessage(node *graph.Node, derivesChecked bool) string {
	if derivesChecked {
		return "Rust shape verification incomplete: derived traits in the proposal were checked; struct/enum shape is not verified by this pass"
	}
	return UnsupportedSignature(node)
}

// checkRustWholeDeclaration returns handled (trait proposals, consumed
// here) and derivesChecked (struct/enum proposals whose derive list was
// verified; the caller still runs its shape handling). Nil-safe.
func (r *VerifyResult) checkRustWholeDeclaration(g graph.Reader, node *graph.Node, proposal string, cache rustImportCache) (bool, bool) {
	if node == nil || node.Language != "rust" {
		return false, false
	}
	switch node.Kind {
	case graph.KindInterface:
		r.checkRustWholeTrait(g, node, proposal, cache)
		return true, false
	case graph.KindType:
		return false, r.checkRustDeriveRemoval(g, node, proposal)
	}
	return false, false
}

type rustImplGroup struct {
	ownerID  string
	receiver string
	methods  map[string]*graph.Node
	rep      *graph.Node
}

type rustTraitImplSignals struct {
	derive, blanket, ambiguous bool
}

func (s rustTraitImplSignals) any() bool { return s.derive || s.blanket || s.ambiguous }

func (s rustTraitImplSignals) describe() string {
	var notes []string
	if s.derive {
		notes = append(notes, "derive-generated implementations are not enumerated")
	}
	if s.blanket {
		notes = append(notes, "blanket implementations are not enumerated")
	}
	if s.ambiguous {
		notes = append(notes, "some implementor methods could not be bound to this trait unambiguously")
	}
	return strings.Join(notes, "; ")
}

func (r *VerifyResult) checkRustWholeTrait(g graph.Reader, trait *graph.Node, proposal string, cache rustImportCache) {
	parsed, ok := parseRustProposedTrait(proposal, trait.Name)
	if !ok {
		r.traitIncomplete(trait.ID, fmt.Sprintf("expected one complete trait %s declaration without cfg-dependent or macro-generated members", trait.Name))
		return
	}
	indexed, memberCount, ambiguousNames, indexedOthers := indexedTraitMembers(g, trait)
	if len(ambiguousNames) > 0 {
		r.traitIncomplete(trait.ID, "duplicate indexed trait method names")
	}
	// Meta["methods"] lists signature-only (required) members only; the
	// parser never counted default methods there. Compare that inventory:
	// every listed name must have a member node, and every member stamped
	// required must be listed.
	if names, present := traitMethodNamesMeta(trait); present {
		listed := map[string]bool{}
		for _, name := range names {
			listed[name] = true
		}
		mismatch := len(listed) != len(names)
		for name := range listed {
			if indexed[name] == nil {
				mismatch = true
			}
		}
		for name, decl := range indexed {
			if hasDefault, known := rustTraitHasDefault(decl); known && !hasDefault && !listed[name] {
				mismatch = true
			}
		}
		if mismatch {
			r.traitIncomplete(trait.ID, fmt.Sprintf("indexed trait member list (%d) disagrees with member nodes (%d); reindex before trusting additions or removals", len(names), memberCount))
			return
		}
	}
	r.checkRustTraitHeader(trait, parsed.header)
	proposedOthers := map[string]string{}
	for _, other := range parsed.others {
		proposedOthers[other.name] = other.sig
	}
	var addedOthers, removedOthers []string
	for name := range proposedOthers {
		if _, ok := indexedOthers[name]; !ok {
			addedOthers = append(addedOthers, name)
		}
	}
	for name := range indexedOthers {
		if _, ok := proposedOthers[name]; !ok {
			removedOthers = append(removedOthers, name)
		}
	}
	if len(addedOthers)+len(removedOthers) > 0 {
		slices.Sort(addedOthers)
		slices.Sort(removedOthers)
		r.traitIncomplete(trait.ID, fmt.Sprintf("associated items changed (added %s, removed %s); associated type/const compatibility is not verified", strings.Join(addedOthers, ","), strings.Join(removedOthers, ",")))
	}
	for _, name := range slices.Sorted(maps.Keys(indexedOthers)) {
		propSig, kept := proposedOthers[name]
		if !kept {
			continue
		}
		indexedSig := indexedOthers[name]
		if indexedSig == "" {
			r.traitIncomplete(trait.ID, fmt.Sprintf("associated item %s declaration cannot be read from the index; compatibility is not verified", name))
		} else if normalizeRustSig(indexedSig) != propSig {
			r.traitIncomplete(trait.ID, fmt.Sprintf("associated item %s declaration changed; compatibility is not verified", name))
		}
	}

	groups, signals := collectRustTraitImpls(g, trait, indexed)
	keys := slices.Sorted(maps.Keys(groups))
	capped := len(keys) > MaxVerifiedCallers
	if capped {
		keys = keys[:MaxVerifiedCallers]
	}
	proposed := make(map[string]rustProposedTraitMethod, len(parsed.methods))
	for _, m := range parsed.methods {
		proposed[m.name] = m
	}
	names := slices.Sorted(maps.Keys(indexed))
	relevant, zeroImpls := false, false

	for _, name := range names {
		if _, kept := proposed[name]; kept {
			continue
		}
		decl := indexed[name]
		relevant = true
		for _, key := range keys {
			impl := groups[key].methods[name]
			if impl == nil {
				continue
			}
			r.CheckedImpls++
			r.Violations = append(r.Violations, ContractViolation{
				SymbolID: impl.ID, Name: impl.Name, FilePath: impl.FilePath, Line: impl.StartLine,
				Kind:        "interface_violation",
				Description: fmt.Sprintf("trait %s no longer declares method %s but %s implements it in %s; the trait impl must change", trait.ID, name, groups[key].receiver, impl.ID),
				RepoPrefix:  impl.RepoPrefix,
			})
		}
		r.checkRustTraitCallers(g, decl, trait, nil, nil)
	}

	for _, m := range parsed.methods {
		if _, existed := indexed[m.name]; existed || m.hasDefault || ambiguousNames[m.name] {
			continue
		}
		relevant = true
		if len(groups) == 0 {
			zeroImpls = true
			continue
		}
		for _, key := range keys {
			grp := groups[key]
			if grp.methods[m.name] != nil {
				continue
			}
			r.CheckedImpls++
			site := rustGroupViolationSite(g, grp)
			r.Violations = append(r.Violations, ContractViolation{
				SymbolID: site.ID, Name: site.Name, FilePath: site.FilePath, Line: site.StartLine,
				Kind:        "interface_violation",
				Description: fmt.Sprintf("implementor %s of trait %s does not implement new required method %s", grp.receiver, trait.ID, m.name),
				RepoPrefix:  site.RepoPrefix,
			})
		}
	}

	for _, name := range names {
		prop, kept := proposed[name]
		if !kept {
			continue
		}
		decl := indexed[name]
		stored, _ := decl.Meta["signature"].(string)
		returnChanged := stored != "" && rustSignatureReturnText(stored) != rustSignatureReturnText(prop.sig)
		if returnChanged {
			r.traitIncomplete(trait.ID, fmt.Sprintf("return type of method %s changed (%q -> %q); return-type compatibility is not verified", name, rustSignatureReturnText(stored), rustSignatureReturnText(prop.sig)))
		}
		if normalizeRustSig(stored) != normalizeRustSig(prop.sig) {
			relevant = true
			violationsBefore := len(r.Violations)
			imports := rustContractImports(g, decl, cache)
			oldSig, oldOK := r.contractSignature(decl, stored, "indexed", imports)
			newSig, newOK := r.contractSignature(decl, prop.sig, "proposed", imports)
			if oldOK && newOK {
				for _, key := range keys {
					impl := groups[key].methods[name]
					if impl == nil {
						continue
					}
					r.CheckedImpls++
					r.checkImplementor(impl, groups[key].receiver, &newSig, rustContractImports(g, impl, cache))
				}
				r.checkRustTraitCallers(g, decl, trait, &oldSig, &newSig)
				if !returnChanged && len(r.Violations) == violationsBefore {
					r.traitIncomplete(trait.ID, fmt.Sprintf("method %s declaration text changed outside its parameter types; compatibility is not verified", name))
				}
			}
		}
		if prop.hasDefault {
			continue
		}
		oldDefault, known := rustTraitHasDefault(decl)
		var lacking []*rustImplGroup
		for _, key := range keys {
			if groups[key].methods[name] == nil {
				lacking = append(lacking, groups[key])
			}
		}
		if !known {
			if len(lacking) > 0 {
				relevant = true
				r.traitIncomplete(trait.ID, fmt.Sprintf("indexed method %s has no recorded required/default status and %d implementor(s) have no override; they may rely on a default", decl.ID, len(lacking)))
			}
			continue
		}
		if !oldDefault {
			continue
		}
		relevant = true
		if len(groups) == 0 {
			zeroImpls = true
			continue
		}
		for _, grp := range lacking {
			r.CheckedImpls++
			site := rustGroupViolationSite(g, grp)
			r.Violations = append(r.Violations, ContractViolation{
				SymbolID: site.ID, Name: site.Name, FilePath: site.FilePath, Line: site.StartLine,
				Kind:        "interface_violation",
				Description: fmt.Sprintf("implementor %s of trait %s relied on the default method %s, which the proposal makes required", grp.receiver, trait.ID, name),
				RepoPrefix:  site.RepoPrefix,
			})
		}
	}

	if zeroImpls {
		r.traitIncomplete(trait.ID, "a required method was added or made required but no indexed implementors were verified; external implementors are not covered")
	}
	if relevant && signals.any() {
		r.traitIncomplete(trait.ID, signals.describe()+"; only indexed explicit implementations were checked")
	}
	if capped {
		r.traitIncomplete(trait.ID, fmt.Sprintf("at most %d implementors checked", MaxVerifiedCallers))
	}
}

// checkRustTraitCallers records proven callers of one declaration, sorted
// by caller and capped at MaxVerifiedCallers. Nil newSig means removal.
func (r *VerifyResult) checkRustTraitCallers(g graph.Reader, decl, trait *graph.Node, oldSig, newSig *parsedSignature) {
	var edges []*graph.Edge
	var fromIDs []string
	for _, e := range g.GetInEdges(decl.ID) {
		if e.Kind == graph.EdgeCalls && !query.IsSpeculativeUsageEdge(e) && !query.IsSuppressibleUsageNameMatch(e) {
			edges = append(edges, e)
			fromIDs = append(fromIDs, e.From)
		}
	}
	slices.SortFunc(edges, func(a, b *graph.Edge) int {
		if a.From != b.From {
			return strings.Compare(a.From, b.From)
		}
		if a.Line != b.Line {
			return a.Line - b.Line
		}
		return strings.Compare(a.To, b.To)
	})
	callers := g.GetNodesByIDs(fromIDs)
	truncated := false
	for _, e := range edges {
		caller := callers[e.From]
		if caller == nil || caller.ID == decl.ID {
			continue
		}
		if r.CheckedCallers >= MaxVerifiedCallers {
			truncated = true
			break
		}
		r.CheckedCallers++
		var description string
		switch {
		case newSig == nil:
			description = fmt.Sprintf("calls removed trait method %s of trait %s", decl.Name, trait.ID)
		case !oldSig.sameArity(newSig):
			description = fmt.Sprintf("parameter count changed from %s to %s in %s", oldSig.arity(), newSig.arity(), decl.ID)
		default:
			for i := range oldSig.Params {
				if !oldSig.sameParam(i, newSig) {
					description = fmt.Sprintf("parameter %d type changed from %s to %s in %s", i+1, oldSig.Params[i], newSig.Params[i], decl.ID)
					break
				}
			}
		}
		if description != "" {
			r.Violations = append(r.Violations, ContractViolation{
				SymbolID: caller.ID, Name: caller.Name, FilePath: caller.FilePath, Line: caller.StartLine,
				Kind: "caller_mismatch", Description: description, RepoPrefix: caller.RepoPrefix,
			})
		}
	}
	if truncated {
		r.traitIncomplete(trait.ID, fmt.Sprintf("at most %d callers checked for method %s", MaxVerifiedCallers, decl.ID))
	}
}

// indexedTraitMembers batches member lookups into one GetNodesByIDs call.
// Duplicate method names are excluded from the result and reported in
// ambiguousNames so later passes skip them instead of misreading a kept
// method as a new required one. others maps associated item names to
// their indexed declaration text ("" when the index recorded none).
func indexedTraitMembers(g graph.Reader, trait *graph.Node) (map[string]*graph.Node, int, map[string]bool, map[string]string) {
	var ids []string
	for _, e := range g.GetInEdges(trait.ID) {
		if e.Kind == graph.EdgeMemberOf {
			ids = append(ids, e.From)
		}
	}
	nodes := g.GetNodesByIDs(ids)
	out := map[string]*graph.Node{}
	others := map[string]string{}
	ambiguousNames := map[string]bool{}
	count := 0
	for _, id := range ids {
		m := nodes[id]
		if m == nil {
			continue
		}
		flavor, _ := m.Meta["type_flavor"].(string)
		if flavor == "associated_type" || m.Kind == graph.KindConstant {
			sig, _ := m.Meta["signature"].(string)
			others[m.Name] = sig
			continue
		}
		if m.Kind != graph.KindMethod || m.Meta["trait_decl"] != "true" {
			continue
		}
		count++
		if ambiguousNames[m.Name] {
			continue
		}
		if prev, dup := out[m.Name]; dup && prev != m {
			ambiguousNames[m.Name] = true
			delete(out, m.Name)
			continue
		}
		out[m.Name] = m
	}
	return out, count, ambiguousNames, others
}

// checkRustTraitHeader compares the normalized proposal header with the
// stamp recorded at extraction (item start through the body brace), so
// visibility, unsafe, generics, supertraits, and where clause are all
// covered on both sides by one string.
func (r *VerifyResult) checkRustTraitHeader(trait *graph.Node, header string) {
	indexed, ok := trait.Meta["rust_trait_header"].(string)
	if !ok || indexed == "" {
		r.traitIncomplete(trait.ID, "indexed trait header cannot be read")
	} else if indexed != header {
		display := func(s string) string { return strings.ReplaceAll(s, "\x00", " ") }
		r.traitIncomplete(trait.ID, fmt.Sprintf("trait header changed (%q -> %q); compatibility is not verified", display(indexed), display(header)))
	}
}

func traitMethodNamesMeta(trait *graph.Node) ([]string, bool) {
	switch v := trait.Meta["methods"].(type) {
	case []string:
		return v, true
	case []any:
		names := make([]string, 0, len(v))
		for _, item := range v {
			s, _ := item.(string)
			names = append(names, s)
		}
		return names, true
	}
	return nil, false
}

func rustTraitHasDefault(method *graph.Node) (bool, bool) {
	switch v := method.Meta["rust_trait_has_default"].(type) {
	case bool:
		return v, true
	case string:
		return v == "true", true
	}
	return false, false
}

// collectRustTraitImpls groups explicit implementors by MemberOf owner.
// Node lookups are batched; each impl method's out-edges are scanned once
// for both its owner and any unresolved override naming this trait.
func collectRustTraitImpls(g graph.Reader, trait *graph.Node, indexed map[string]*graph.Node) (map[string]*rustImplGroup, rustTraitImplSignals) {
	var signals rustTraitImplSignals
	groups := map[string]*rustImplGroup{}

	var implIDs []string
	declOf := map[string]string{}
	for _, name := range slices.Sorted(maps.Keys(indexed)) {
		for _, e := range g.GetInEdges(indexed[name].ID) {
			if isRustTraitOverride(e) {
				implIDs = append(implIDs, e.From)
				declOf[e.From] = name
			} else if graph.RustOverrideOpenTarget(e) != "" {
				// An incoming fallback is evidence of a possible impl, not
				// a proved contract for this trait's declaration.
				signals.ambiguous = true
			}
		}
	}
	impls := g.GetNodesByIDs(implIDs)
	for _, id := range implIDs {
		impl := impls[id]
		if impl == nil {
			continue
		}
		ownerID := ""
		for _, e := range g.GetOutEdges(impl.ID) {
			if e.Kind == graph.EdgeMemberOf && ownerID == "" {
				ownerID = e.To
			}
			if target := graph.RustOverrideOpenTarget(e); target != "" {
				if head, _, found := strings.Cut(graph.UnresolvedName(target), "."); found && head == trait.Name {
					signals.ambiguous = true
				}
			}
		}
		receiver, _ := impl.Meta["receiver"].(string)
		if receiver == "" && ownerID != "" {
			receiver = ownerID[strings.LastIndex(ownerID, "::")+2:]
			if i := strings.Index(receiver, "."); i >= 0 {
				receiver = receiver[:i]
			}
		}
		key := ownerID
		if key == "" {
			key = "receiver::" + receiver
		}
		grp := groups[key]
		if grp == nil {
			grp = &rustImplGroup{ownerID: ownerID, receiver: receiver, methods: map[string]*graph.Node{}}
			groups[key] = grp
		}
		if grp.rep == nil {
			grp.rep = impl
		}
		grp.methods[declOf[id]] = impl
	}

	// Type-level edges: marker impls, plus derive/blanket signals.
	var ownerIDs []string
	for _, e := range g.GetInEdges(trait.ID) {
		if e.Kind != graph.EdgeImplements {
			continue
		}
		switch e.Meta["via"] {
		case "derive":
			signals.derive = true
		case "impl":
			ownerIDs = append(ownerIDs, e.From)
		}
	}
	owners := g.GetNodesByIDs(ownerIDs)
	for _, id := range ownerIDs {
		owner := owners[id]
		if owner == nil || owner.Kind == graph.KindGenericParam {
			signals.blanket = true
			continue
		}
		if _, ok := groups[id]; !ok {
			groups[id] = &rustImplGroup{ownerID: id, receiver: owner.Name, methods: map[string]*graph.Node{}, rep: owner}
		}
	}
	return groups, signals
}

func rustGroupViolationSite(g graph.Reader, grp *rustImplGroup) *graph.Node {
	if grp.ownerID != "" {
		if owner := g.GetNode(grp.ownerID); owner != nil {
			return owner
		}
	}
	if grp.rep != nil {
		return grp.rep
	}
	return &graph.Node{ID: grp.ownerID, Name: grp.receiver}
}

// --- derive removal ---

// checkRustDeriveRemoval reports whether the proposal's derive list was
// verified against the indexed derives. One pass over candidate users
// attributes proven uses to every removed trait.
func (r *VerifyResult) checkRustDeriveRemoval(g graph.Reader, node *graph.Node, proposal string) bool {
	flavor, _ := node.Meta["type_flavor"].(string)
	var targetIDs []string
	var edges []*graph.Edge
	for _, e := range g.GetOutEdges(node.ID) {
		if e.Kind == graph.EdgeImplements && e.Meta["via"] == "derive" {
			edges = append(edges, e)
			targetIDs = append(targetIDs, e.To)
		}
	}
	targets := g.GetNodesByIDs(targetIDs)
	indexed := map[string]bool{}
	for _, e := range edges {
		base := rustDeriveBase(graph.UnresolvedName(e.To))
		if target := targets[e.To]; target != nil {
			base = target.Name
		}
		if base != "" {
			indexed[base] = true
		}
	}
	if len(indexed) == 0 {
		return false // no derive evidence: keep the original diagnostic
	}
	if flavor != "" && flavor != "struct" && flavor != "enum" {
		return false
	}
	proposed, ok := parseRustProposedDerives(proposal, node.Name, flavor)
	if !ok {
		return false
	}
	removed := map[string]bool{}
	for base := range indexed {
		if !proposed[base] {
			removed[base] = true
		}
	}
	if len(removed) == 0 {
		return true
	}

	userSet := map[string]bool{}
	for _, e := range g.GetInEdges(node.ID) {
		switch e.Kind {
		case graph.EdgeReferences, graph.EdgeInstantiates, graph.EdgeMemberOf, graph.EdgeTypedAs, graph.EdgeReturns:
			userSet[e.From] = true
		}
	}
	// Parameter type edges hang off the param node, not the function;
	// expand those to their enclosing function, which owns the calls.
	userNodes := g.GetNodesByIDs(slices.Sorted(maps.Keys(userSet)))
	var paramIDs []string
	for id, u := range userNodes {
		if u != nil && u.Kind == graph.KindParam {
			paramIDs = append(paramIDs, id)
		}
	}
	slices.Sort(paramIDs)
	paramEdges := g.GetOutEdgesByNodeIDs(paramIDs)
	for _, id := range paramIDs {
		for _, e := range paramEdges[id] {
			if e.Kind == graph.EdgeParamOf {
				userSet[e.To] = true
			}
		}
	}
	userIDs := slices.Sorted(maps.Keys(userSet))
	usersTruncated := len(userIDs) > MaxVerifiedCallers
	if usersTruncated {
		userIDs = userIDs[:MaxVerifiedCallers]
	}
	users := g.GetNodesByIDs(userIDs)
	// Collect candidate calls first so target and owner lookups batch
	// into one GetNodesByIDs each instead of one round trip per edge.
	type deriveCall struct {
		user *graph.Node
		edge *graph.Edge
	}
	var calls []deriveCall
	targetSet := map[string]bool{}
	userEdges := g.GetOutEdgesByNodeIDs(userIDs)
	for _, userID := range userIDs {
		user := users[userID]
		if user == nil {
			continue
		}
		for _, e := range userEdges[userID] {
			if e.Kind != graph.EdgeCalls || query.IsSpeculativeUsageEdge(e) || query.IsSuppressibleUsageNameMatch(e) {
				continue
			}
			calls = append(calls, deriveCall{user, e})
			if !graph.IsUnresolvedTarget(e.To) {
				targetSet[e.To] = true
			}
		}
	}
	callTargetIDs := slices.Sorted(maps.Keys(targetSet))
	callTargets := g.GetNodesByIDs(callTargetIDs)
	ownerIDsSet := map[string]bool{}
	memberOf := map[string][]string{}
	targetEdges := g.GetOutEdgesByNodeIDs(callTargetIDs)
	for _, id := range callTargetIDs {
		target := callTargets[id]
		if target == nil || target.Meta["trait_decl"] == "true" {
			continue
		}
		for _, out := range targetEdges[id] {
			if out.Kind == graph.EdgeMemberOf {
				ownerIDsSet[out.To] = true
				memberOf[id] = append(memberOf[id], out.To)
			}
		}
	}
	callOwners := g.GetNodesByIDs(slices.Sorted(maps.Keys(ownerIDsSet)))
	reported := map[string]bool{}
	proven := map[string]bool{}
	reportedCount := 0
	truncated := false
loop:
	for _, call := range calls {
		e := call.edge
		base := rustCallTraitBase(e, callTargets, callOwners, memberOf)
		if !removed[base] || reported[call.user.ID+"\x00"+base] || !rustCallReceiverIsType(e, node) {
			continue
		}
		if reportedCount >= MaxVerifiedCallers {
			truncated = true
			break loop
		}
		reportedCount++
		reported[call.user.ID+"\x00"+base] = true
		proven[base] = true
		line := e.Line
		if line <= 0 {
			line = call.user.StartLine
		}
		file := e.FilePath
		if file == "" {
			file = call.user.FilePath
		}
		r.Violations = append(r.Violations, ContractViolation{
			SymbolID: call.user.ID, Name: call.user.Name, FilePath: file, Line: line,
			Kind:        "derive_removal",
			Description: fmt.Sprintf("calls %s method %s on %s, but the proposal removes #[derive(%s)] from %s", base, rustCallMethodName(e, callTargets), node.Name, base, node.ID),
			RepoPrefix:  call.user.RepoPrefix,
		})
	}
	if usersTruncated {
		r.addUnknown(fmt.Sprintf("%s: Rust derive verification incomplete: at most %d referencing users checked", node.ID, MaxVerifiedCallers))
	}
	var incomplete []string
	for base := range removed {
		if !proven[base] {
			incomplete = append(incomplete, base)
		}
	}
	slices.Sort(incomplete)
	if len(incomplete) > 0 {
		r.addUnknown(fmt.Sprintf("%s: Rust derive verification incomplete: proposal removes #[derive(%s)] without a proven indexed use; generic bounds, trait objects and macro formatting that need these traits are not fully indexed", node.ID, strings.Join(incomplete, ", ")))
	}
	if truncated {
		r.addUnknown(fmt.Sprintf("%s: Rust derive verification incomplete: at most %d derive uses reported", node.ID, MaxVerifiedCallers))
	}
	return true
}

func rustCallMethodName(e *graph.Edge, targets map[string]*graph.Node) string {
	if target := targets[e.To]; target != nil && target.Name != "" {
		return target.Name
	}
	name := graph.UnresolvedName(e.To)
	if i := strings.LastIndex(name, "."); i >= 0 {
		return name[i+1:]
	}
	return name
}

// rustCallTraitBase names the trait whose method an edge calls: qualified
// path first, then unresolved identity, trait_decl receiver, owning
// interface. targets/owners are the batched lookups prepared by the caller.
func rustCallTraitBase(e *graph.Edge, targets, owners map[string]*graph.Node, memberOf map[string][]string) string {
	if path, _ := e.Meta["rust_path"].(string); path != "" {
		if base := rustTraitBaseFromPath(path); base != "" {
			return base
		}
	}
	if graph.IsUnresolvedTarget(e.To) {
		name := graph.UnresolvedName(e.To)
		if head, _, found := strings.Cut(name, "."); found {
			return rustDeriveBase(head)
		}
		return rustDeriveBase(name)
	}
	target := targets[e.To]
	if target == nil {
		return ""
	}
	if target.Meta["trait_decl"] == "true" {
		if recv, _ := target.Meta["receiver"].(string); recv != "" {
			return rustDeriveBase(recv)
		}
	}
	for _, ownerID := range memberOf[e.To] {
		if owner := owners[ownerID]; owner != nil && owner.Kind == graph.KindInterface {
			return owner.Name
		}
	}
	return ""
}

func rustCallReceiverIsType(e *graph.Edge, node *graph.Node) bool {
	if rt, _ := e.Meta["receiver_type"].(string); rt != "" {
		if rt == "Self" || rt == "self" {
			return true
		}
		return rustDeriveBase(strings.TrimPrefix(strings.TrimPrefix(strings.TrimSpace(rt), "&mut "), "&")) == node.Name
	}
	if path, _ := e.Meta["rust_path"].(string); path != "" {
		return strings.HasPrefix(strings.TrimSpace(path), "<"+node.Name+" ") || strings.HasPrefix(strings.TrimSpace(path), "<"+node.Name+">")
	}
	return false
}
