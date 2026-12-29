package analysis

import (
	"fmt"
	"go/ast"
	"go/format"
	"go/parser"
	"go/token"
	"slices"
	"strconv"
	"strings"

	"github.com/zzet/gortex/internal/graph"
	"github.com/zzet/gortex/internal/parser/declparams"
	"github.com/zzet/gortex/internal/parser/rustparams"
	"github.com/zzet/gortex/internal/query"
)

// SignatureChange describes a proposed change to a symbol's signature.
type SignatureChange struct {
	SymbolID     string `json:"symbol_id"`
	NewSignature string `json:"new_signature"` // e.g. "func(ctx context.Context, id string) (Result, error)"
}

// ContractViolation describes a single contract violation found during verification.
type ContractViolation struct {
	SymbolID    string `json:"symbol_id"`
	Name        string `json:"name"`
	FilePath    string `json:"file_path"`
	Line        int    `json:"line"`
	Kind        string `json:"kind"` // "caller_mismatch", "interface_violation", "removed_param", "receiver_change"
	Description string `json:"description"`
	RepoPrefix  string `json:"repo_prefix,omitempty"`
}

// VerifyResult is the output of contract violation verification.
type VerifyResult struct {
	Violations          []ContractViolation  `json:"violations"`
	CheckedCallers      int                  `json:"checked_callers"`
	CheckedImpls        int                  `json:"checked_impls"`
	Clean               bool                 `json:"clean"`
	Errors              []string             `json:"errors,omitempty"`
	CrossRepoViolations bool                 `json:"cross_repo_violations,omitempty"`
	ReturnUsage         []ReturnUsageSummary `json:"return_usage,omitempty"`
	CallersLowerBound   bool                 `json:"callers_lower_bound,omitempty"`
	Items               []VerifyItemResult   `json:"items,omitempty"`
}

// ReturnUsageSummary aggregates how the call sites of one changed
// function or method consume its return value — the "who actually uses
// the return?" answer an agent needs before changing a return
// signature. Counts come from the extractor-stamped return-usage label
// on each incoming call edge; call sites the classifier could not
// place are reported as unclassified rather than guessed.
type ReturnUsageSummary struct {
	SymbolID     string         `json:"symbol_id"`
	CallSites    int            `json:"call_sites"`
	Counts       map[string]int `json:"counts,omitempty"`
	Unclassified int            `json:"unclassified,omitempty"`
}

// HasCallSignature reports whether node is a function or method. Other symbols,
// such as fields and Rust data types, don't have a call signature.
func HasCallSignature(node *graph.Node) bool {
	return node != nil && (node.Kind == graph.KindFunction || node.Kind == graph.KindMethod)
}

// UnsupportedSignature explains why VerifyChanges does not check node.
func UnsupportedSignature(node *graph.Node) string {
	if node.Language == "rust" && (node.Kind == graph.KindField || node.Meta["kind"] == "enum_variant") {
		return "Rust shape verification incomplete: propose the complete declaration on the owning struct or enum and inspect relations.references on this member"
	}
	return fmt.Sprintf("signature verification does not support %s symbols; nothing was checked", node.Kind)
}

// summarizeReturnUsage builds the return-usage distribution for one
// function/method's incoming call edges. Returns nil when the symbol
// has no call sites at all (nothing to report).
func summarizeReturnUsage(g graph.Reader, node *graph.Node) *ReturnUsageSummary {
	if !HasCallSignature(node) {
		return nil
	}
	summary := &ReturnUsageSummary{SymbolID: node.ID}
	for _, e := range g.GetInEdges(node.ID) {
		if e.Kind != graph.EdgeCalls {
			continue
		}
		// Skip speculative dispatch edges: the read surfaces (find_usages
		// and the rest) hide them by default, so counting them here would
		// make this distribution disagree with the call sites a user
		// actually sees.
		if query.IsSpeculativeUsageEdge(e) || node.Language == "rust" && query.IsSuppressibleUsageNameMatch(e) {
			continue
		}
		summary.CallSites++
		if usage := graph.ReturnUsageOf(e); usage != "" {
			if summary.Counts == nil {
				summary.Counts = map[string]int{}
			}
			summary.Counts[usage]++
		} else {
			summary.Unclassified++
		}
	}
	if summary.CallSites == 0 {
		return nil
	}
	return summary
}

// parsedSignature keeps a Go method's receiver separate from explicit arguments.
type parsedSignature struct {
	Params       []string
	Returns      []string
	receiverBase string   // Go type name without type arguments
	receiverKind string   // "value" or "pointer" when known
	typeKeys     []string // grammar tokens, independent of display spelling; empty for a parameter without a type
	variadic     bool     // Rust C variadics accept additional arguments after Params

	rust        *rustparams.Shape
	declaration *graph.Node // Rust import scope; proposals share the indexed node
	traitMove   *rustTraitMove
}

func (s *parsedSignature) sameArity(other *parsedSignature) bool {
	return len(s.Params) == len(other.Params) && s.variadic == other.variadic
}

func (s *parsedSignature) arity() string {
	n := strconv.Itoa(len(s.Params))
	if s.variadic {
		return "at least " + n
	}
	return n
}

func (s *parsedSignature) sameParam(i int, other *parsedSignature) bool {
	// Compare import evidence only across declarations. Within a proposal
	// the expanded keys must still catch a new generic shadowing an import.
	if s.rust != nil && other.rust != nil && s.declaration.ID != other.declaration.ID {
		return s.rust.SameType(i, other.rust, s.declaration.FilePath == other.declaration.FilePath)
	}
	if s.typeKeys != nil && other.typeKeys != nil {
		a, b := s.typeKeys[i], other.typeKeys[i]
		return a == b || a == "" || b == ""
	}
	return s.Params[i] == other.Params[i]
}

// MaxVerifiedCallers is how many direct callers VerifyChanges reads for one
// change. A result that reached it may be missing callers.
const MaxVerifiedCallers = 500

// VerifyChanges checks Rust structs and enums against indexed constructions
// and patterns. It checks parameter changes against direct callers and interface
// implementors, and reports Go receiver changes on the method itself. It
// summarizes return usage and checks Rust tuple and iterator consumers.
func VerifyChanges(g graph.Reader, engine *query.Engine, changes []SignatureChange) *VerifyResult {
	result := &VerifyResult{Items: make([]VerifyItemResult, 0, len(changes))}
	cache := rustImportCache{}
	proposalCacheShared := newProposalCache()
	proposalRepos := make(map[string]bool)
	proposedSigs := make(map[string]string)
	bases := make([]verifyItemBase, 0, len(changes))

	for _, change := range changes {
		result.Items = append(result.Items, VerifyItemResult{Index: len(result.Items), SymbolID: change.SymbolID})
		bases = append(bases, itemBaseOf(result))
		node := g.GetNode(change.SymbolID)
		// Whole Rust trait declarations are handled here; struct/enum
		// proposals only record derived-trait findings and fall through
		// to the shape check below.
		handled, derivesChecked := result.checkRustWholeDeclaration(g, node, change.NewSignature, cache)
		if handled {
			continue
		}
		if node == nil {
			// Report error for missing symbol, continue checking others
			item := result.currentItem()
			outcome := verifyRustProposal(g, change, proposalCacheShared)
			if !outcome.legacyNotFound {
				normalized := strings.Join(strings.Fields(change.NewSignature), " ")
				if prev, seen := proposedSigs[change.SymbolID]; seen && prev != normalized {
					outcome = unverifiedProposal(
						fmt.Sprintf("%s: this batch also proposes a different signature for the same new declaration; nothing was checked", change.SymbolID),
						"contradictory proposals")
				} else if !seen {
					proposedSigs[change.SymbolID] = normalized
				}
			}
			item.Status = outcome.status
			item.Evidence = outcome.evidence
			if outcome.legacyNotFound {
				result.Errors = append(result.Errors, fmt.Sprintf("symbol not found: %s", change.SymbolID))
				item.Errors = append(item.Errors, outcome.errors...)
			} else {
				result.Violations = append(result.Violations, outcome.violations...)
				for _, message := range outcome.errors {
					result.addUnknown(message)
				}
				result.CallersLowerBound = result.CallersLowerBound || outcome.callersLowerBound
				if outcome.repoPrefix != "" {
					proposalRepos[outcome.repoPrefix] = true
				}
			}
			continue
		}
		if HasRustTypeShape(node) {
			result.checkRustShape(g, node, change.NewSignature)
			continue
		}
		if !HasCallSignature(node) {
			result.addUnknown(fmt.Sprintf("%s: %s", node.ID, rustUnsupportedSignatureMessage(node, derivesChecked)))
			continue
		}

		stored, _ := node.Meta["signature"].(string)
		imports := rustContractImports(g, node, cache)
		oldSig, oldOK := result.contractSignature(node, stored, "indexed", imports)
		newSig, newOK := result.contractSignature(node, change.NewSignature, "proposed", imports)
		if newSig.traitMove != nil {
			// Later checks that read change.NewSignature see the inner
			// method signature, not the impl wrapper.
			change.NewSignature = newSig.traitMove.Signature
		}

		// For a function/method, summarise how its call sites consume
		// the return value — the sites that bind / return / branch on the
		// result are the ones a return-type change touches. The discarded
		// count is not a blanket all-clear: a discarded label also folds
		// every-sink-blank multi-assignment (Go `_, _ = f()`), which still
		// breaks on a return-arity change because the blank list must
		// match the result count. Read it as "the value is unused here",
		// not "this site is safe to change".
		if summary := summarizeReturnUsage(g, node); summary != nil {
			result.ReturnUsage = append(result.ReturnUsage, *summary)
			if node.Language == "rust" && oldOK && newOK {
				result.checkRustReturns(g, node, oldSig.rust.Return, newSig.rust.Return)
			}
		}

		// A changed Rust borrow relationship needs review, not a definite
		// mismatch on every caller. Report a concrete type change first.
		if oldOK && newOK && oldSig.rust != nil && !oldSig.rust.SameLifetimeConstraints(newSig.rust) && oldSig.sameParams(&newSig) {
			result.addUnknown(fmt.Sprintf("%s: Rust parameter lifetime constraints may have changed; caller compatibility unknown", change.SymbolID))
		}

		// Check callers for parameter mismatches
		callerSG := engine.GetCallers(change.SymbolID, query.QueryOptions{Depth: 1, Limit: MaxVerifiedCallers})
		if node.Language == "rust" {
			// GetCallers also includes references (such as passing a function
			// as a value). Neither those nor name-only matches prove a call.
			before := len(callerSG.Edges)
			callerSG.Edges = slices.DeleteFunc(callerSG.Edges, func(e *graph.Edge) bool {
				return e.Kind != graph.EdgeCalls || query.IsSpeculativeUsageEdge(e) || query.IsSuppressibleUsageNameMatch(e)
			})
			if len(callerSG.Edges) != before {
				query.SelectCallerGraph(callerSG, node.ID, "", false) // prune disconnected nodes
			}
		}
		for _, callerNode := range callerSG.Nodes {
			if callerNode.ID == change.SymbolID {
				continue
			}
			result.CheckedCallers++
			if !oldOK || !newOK {
				continue
			}

			if !oldSig.sameArity(&newSig) {
				result.Violations = append(result.Violations, ContractViolation{
					SymbolID:    callerNode.ID,
					Name:        callerNode.Name,
					FilePath:    callerNode.FilePath,
					Line:        callerNode.StartLine,
					Kind:        "caller_mismatch",
					Description: fmt.Sprintf("parameter count changed from %s to %s in %s", oldSig.arity(), newSig.arity(), change.SymbolID),
					RepoPrefix:  callerNode.RepoPrefix,
				})
			} else {
				// Check for type changes in parameters
				for i := range oldSig.Params {
					if !oldSig.sameParam(i, &newSig) {
						result.Violations = append(result.Violations, ContractViolation{
							SymbolID:    callerNode.ID,
							Name:        callerNode.Name,
							FilePath:    callerNode.FilePath,
							Line:        callerNode.StartLine,
							Kind:        "caller_mismatch",
							Description: fmt.Sprintf("parameter %d type changed from %s to %s in %s", i+1, oldSig.Params[i], newSig.Params[i], change.SymbolID),
							RepoPrefix:  callerNode.RepoPrefix,
						})
						break // one violation per caller is enough
					}
				}
			}
		}

		if !oldOK || !newOK {
			continue
		}
		// A pointer/value change affects the method set, but the call edges
		// don't tell us which receivers are addressable.
		if node.Kind == graph.KindMethod && oldSig.receiverBase != "" &&
			oldSig.receiverBase == newSig.receiverBase && oldSig.receiverKind != newSig.receiverKind {
			result.Violations = append(result.Violations, ContractViolation{
				SymbolID:    node.ID,
				Name:        node.Name,
				FilePath:    node.FilePath,
				Line:        node.StartLine,
				Kind:        "receiver_change",
				Description: fmt.Sprintf("receiver changed from %s to %s in %s; review method sets and method expressions", oldSig.receiverKind, newSig.receiverKind, node.ID),
				RepoPrefix:  node.RepoPrefix,
			})
		}

		// Argument slots don't identify which bindings were removed. Where the
		// grammar gave exact ones, report the arity change above, not a guess that
		// the last slots disappeared.
		if oldSig.typeKeys == nil && len(newSig.Params) < len(oldSig.Params) {
			for i := len(newSig.Params); i < len(oldSig.Params); i++ {
				// Find callers that pass the removed parameter
				for _, callerNode := range callerSG.Nodes {
					if callerNode.ID == change.SymbolID {
						continue
					}
					result.Violations = append(result.Violations, ContractViolation{
						SymbolID:    callerNode.ID,
						Name:        callerNode.Name,
						FilePath:    callerNode.FilePath,
						Line:        callerNode.StartLine,
						Kind:        "removed_param",
						Description: fmt.Sprintf("parameter %d (%s) removed from %s", i+1, oldSig.Params[i], change.SymbolID),
						RepoPrefix:  callerNode.RepoPrefix,
					})
				}
			}
		}

		if newSig.traitMove != nil {
			result.checkRustTraitMove(g, node, &newSig, newSig.traitMove, cache, callerSG.Edges)
		}

		if node.Language == "rust" {
			violations, errors := len(result.Violations), len(result.Errors)
			if node.Kind == graph.KindMethod {
				result.checkRustTrait(g, node, &oldSig, &newSig, cache)
			}
			result.checkRustReturnProjections(g, node, stored, change.NewSignature, imports)
			// Reverse edges cannot prove all Cargo targets and receiver dispatches
			// were resolved. The seed itself is not a checked caller.
			if !oldSig.sameArity(&newSig) {
				result.CallersLowerBound = true
				if len(callerSG.Nodes) <= 1 && len(result.Violations) == violations && len(result.Errors) == errors {
					result.addUnknown(node.ID + ": Rust arity changed but no direct callers were verified; check unresolved dispatch and Cargo test targets")
				}
			}
		} else if node.Kind == graph.KindMethod {
			checkInterfaceViolations(g, engine, node, &newSig, result)
		}
	}

	// Attribute the global counters to each item from the snapshots taken
	// before its lookup, before deduplication shrinks the violation list.
	// Items whose status was set explicitly (proposals) keep it; the rest
	// are derived from what their pass actually found.
	totals := verifyItemBase{violations: len(result.Violations), callers: result.CheckedCallers, impls: result.CheckedImpls, errors: len(result.Errors)}
	for i := range result.Items {
		next := totals
		if i+1 < len(bases) {
			next = bases[i+1]
		}
		item := &result.Items[i]
		item.CheckedCallers = next.callers - bases[i].callers
		item.CheckedImpls = next.impls - bases[i].impls
		item.Violations = next.violations - bases[i].violations
		if item.Status == "" {
			switch {
			case item.Violations > 0:
				item.Status = VerifyStatusViolation
			case len(item.Errors) > 0 || next.errors > bases[i].errors:
				item.Status = VerifyStatusUnverified
			default:
				item.Status = VerifyStatusChecked
			}
		}
	}

	// JSON carries per-item rows under the same rule as compact output.
	if !verifyItemsVisible(result.Items) {
		result.Items = nil
	}

	// Deduplicate violations by (SymbolID, Kind, Description)
	result.Violations = deduplicateViolations(result.Violations)

	// One return-usage summary per changed symbol, however often the
	// batch repeats it; per-item rows in Items still repeat.
	seenUsage := make(map[string]bool, len(result.ReturnUsage))
	result.ReturnUsage = slices.DeleteFunc(result.ReturnUsage, func(row ReturnUsageSummary) bool {
		if seenUsage[row.SymbolID] {
			return true
		}
		seenUsage[row.SymbolID] = true
		return false
	})

	// Detect cross-repo violations: check if any violation comes from
	// a different repo than the changed symbol.
	changedRepos := make(map[string]bool)
	for _, change := range changes {
		if n := g.GetNode(change.SymbolID); n != nil && n.RepoPrefix != "" {
			changedRepos[n.RepoPrefix] = true
		}
	}
	for prefix := range proposalRepos {
		changedRepos[prefix] = true
	}
	for _, v := range result.Violations {
		if v.RepoPrefix != "" && !changedRepos[v.RepoPrefix] {
			result.CrossRepoViolations = true
			break
		}
	}

	result.Clean = len(result.Violations) == 0 && len(result.Errors) == 0
	return result
}

// contractSignature uses the same parameter rules for indexed declarations,
// proposals and sibling implementors. A missing signature is reported as
// unknown, never read as a declaration without parameters.
func (r *VerifyResult) contractSignature(node *graph.Node, sig, side string, imports map[string]string) (parsedSignature, bool) {
	if node.Language != "rust" && strings.TrimSpace(sig) == "" {
		r.addUnknown(fmt.Sprintf("%s: %s signature arity unknown", node.ID, side))
		return parsedSignature{}, false
	}
	if node.Language == "go" || (node.Language == "" && strings.HasPrefix(sig, "func")) {
		if parsed, ok := parseGoSignature(sig); ok {
			return parsed, true
		}
	}
	if declparams.Supports(node.Language) {
		// An object literal's member is stored under its owner-qualified name.
		if i := strings.LastIndexByte(node.Name, '.'); i >= 0 {
			sig = strings.Replace(sig, node.Name, node.Name[i+1:], 1)
		}
		shape, ok := declparams.Parse(node.Language, sig)
		if !ok {
			r.addUnknown(fmt.Sprintf("%s: %s signature arity unknown", node.ID, side))
		}
		return parsedSignature{Params: shape.Params, typeKeys: shape.Keys}, ok
	}
	if node.Language != "rust" {
		return parseSignature(sig), true
	}
	var traitMove *rustTraitMove
	if side == "proposed" && node.Kind == graph.KindMethod && node.Meta["trait_decl"] != "true" {
		if move, reason, candidate := parseRustTraitMove(sig); candidate {
			if reason != "" {
				r.addUnknown(fmt.Sprintf("%s: proposed Rust trait move is malformed: %s; expected impl <Trait> for <Owner> { fn %s(...) }", node.ID, reason, node.Name))
				return parsedSignature{}, false
			}
			if why := move.mismatchReason(node); why != "" {
				r.addUnknown(fmt.Sprintf("%s: proposed Rust trait move %s", node.ID, why))
				return parsedSignature{}, false
			}
			traitMove = &move
			sig = move.Signature
		}
	}
	foreign, _ := node.Meta["external"].(bool)
	shape, ok := rustparams.ParseWithImports(sig, foreign, imports)
	if !ok {
		r.addUnknown(fmt.Sprintf("%s: %s Rust signature arity unknown", node.ID, side))
	}
	parsed := parsedSignature{Params: shape.Types, typeKeys: shape.Keys, rust: &shape, declaration: node, variadic: shape.Variadic, traitMove: traitMove}
	return parsed, ok
}

// addUnknown reports a signature once: an implementor is read again for every
// interface it shares with the changed type.
func (r *VerifyResult) addUnknown(message string) {
	if item := r.currentItem(); item != nil {
		item.Errors = append(item.Errors, message)
	}
	if !slices.Contains(r.Errors, message) {
		r.Errors = append(r.Errors, message)
	}
}

// currentItem returns the item being checked, or nil outside the
// VerifyChanges loop. Items is preallocated at full capacity, so the
// pointer stays valid while the item is being filled.
func (r *VerifyResult) currentItem() *VerifyItemResult {
	if n := len(r.Items); n > 0 {
		return &r.Items[n-1]
	}
	return nil
}

// Rust implements traits explicitly. For other languages follow the owning
// type's interfaces to their sibling implementations.
func checkInterfaceViolations(g graph.Reader, engine *query.Engine, node *graph.Node, newSig *parsedSignature, result *VerifyResult) {
	// Find parent type via EdgeMemberOf
	outEdges := g.GetOutEdges(node.ID)
	for _, edge := range outEdges {
		if edge.Kind != graph.EdgeMemberOf {
			continue
		}
		parentNode := g.GetNode(edge.To)
		if parentNode == nil {
			continue
		}

		// Find interfaces this parent type implements via EdgeImplements
		parentOutEdges := g.GetOutEdges(parentNode.ID)
		for _, implEdge := range parentOutEdges {
			if implEdge.Kind != graph.EdgeImplements {
				continue
			}
			interfaceNode := g.GetNode(implEdge.To)
			if interfaceNode == nil {
				continue
			}

			// Find all other types that implement this interface
			implNodes := engine.FindImplementations(interfaceNode.ID)
			for _, implNode := range implNodes {
				if implNode.ID == parentNode.ID {
					continue // skip the type we're changing
				}
				result.CheckedImpls++

				// Find the corresponding method on this implementor
				implMethods := findMemberMethods(g, implNode.ID)
				for _, method := range implMethods {
					if method.Name != node.Name {
						continue
					}

					result.checkImplementor(method, implNode.Name, newSig, nil)
				}
			}
		}
	}
}

// Only an explicit impl Trait for Type connects a Rust method to a trait.
// A type-level implements edge can describe a different method, and generic
// override inference also pairs inherent methods with defaults by name.
func isRustTraitOverride(e *graph.Edge) bool {
	return e.Kind == graph.EdgeOverrides && e.Meta["rust_resolution"] == "trait_override"
}

func (r *VerifyResult) checkRustTrait(g graph.Reader, node *graph.Node, oldSig, newSig *parsedSignature, cache rustImportCache) {
	declaration := node.ID
	if node.Meta["trait_decl"] != "true" {
		declaration = ""
		var unresolved string
		for _, e := range g.GetOutEdges(node.ID) {
			if e.Kind == graph.EdgeOverrides && graph.IsUnresolvedTarget(e.To) {
				unresolved = e.To
			} else if isRustTraitOverride(e) {
				declaration = e.To
				break
			}
		}
		if declaration == "" {
			// External traits remain unresolved even in a complete index.
			// A body-only edit needs no new parameter compatibility proof.
			if unresolved != "" && !oldSig.sameParams(newSig) {
				r.addUnknown(fmt.Sprintf("%s: unresolved Rust trait override %s", node.ID, graph.UnresolvedName(unresolved)))
			}
			return
		}
		if !oldSig.sameParams(newSig) {
			r.checkRustDeclaration(g, declaration, node.ID, oldSig, newSig, cache)
		}
	}
	for _, e := range g.GetInEdges(declaration) {
		if e.From == node.ID || !isRustTraitOverride(e) {
			continue
		}
		if method := g.GetNode(e.From); method != nil {
			owner, _ := method.Meta["receiver"].(string)
			r.CheckedImpls++
			r.checkImplementor(method, owner, newSig, rustContractImports(g, method, cache))
		}
	}
}

// A lone impl still has to satisfy its declaration. Generic and associated
// types can be specialized in the impl, so only report a type discrepancy
// when the indexed parameter previously matched the trait.
func (r *VerifyResult) checkRustDeclaration(g graph.Reader, id, impl string, oldSig, newSig *parsedSignature, cache rustImportCache) {
	decl := g.GetNode(id)
	if decl == nil {
		r.addUnknown(fmt.Sprintf("%s: missing Rust trait declaration %s", impl, id))
		return
	}
	stored, _ := decl.Meta["signature"].(string)
	sig, ok := r.contractSignature(decl, stored, "trait", rustContractImports(g, decl, cache))
	if !ok {
		return
	}
	var description string
	if !sig.sameArity(newSig) {
		description = fmt.Sprintf("trait method %s requires %s params but proposed implementation %s has %s", id, sig.arity(), impl, newSig.arity())
	} else if sig.sameArity(oldSig) {
		for i := range sig.Params {
			if sig.sameParam(i, oldSig) && !sig.sameParam(i, newSig) {
				description = fmt.Sprintf("trait method %s requires %s for param %d but proposed implementation %s has %s", id, sig.Params[i], i+1, impl, newSig.Params[i])
				break
			}
		}
	}
	if description != "" {
		r.Violations = append(r.Violations, ContractViolation{
			SymbolID: id, Name: decl.Name, FilePath: decl.FilePath, Line: decl.StartLine,
			Kind: "interface_violation", Description: description, RepoPrefix: decl.RepoPrefix,
		})
	}
}

func (r *VerifyResult) checkImplementor(method *graph.Node, owner string, newSig *parsedSignature, imports map[string]string) {
	stored, _ := method.Meta["signature"].(string)
	implSig, ok := r.contractSignature(method, stored, "implementor", imports)
	if !ok {
		return
	}
	var description string
	if !implSig.sameArity(newSig) {
		description = fmt.Sprintf("implementor %s has %s params but interface method now requires %s", owner, implSig.arity(), newSig.arity())
	} else {
		for i := range implSig.Params {
			if !implSig.sameParam(i, newSig) {
				description = fmt.Sprintf("implementor %s param %d is %s but interface method now requires %s", owner, i+1, implSig.Params[i], newSig.Params[i])
				break
			}
		}
	}
	if description != "" {
		r.Violations = append(r.Violations, ContractViolation{
			SymbolID:    method.ID,
			Name:        method.Name,
			FilePath:    method.FilePath,
			Line:        method.StartLine,
			Kind:        "interface_violation",
			Description: description,
		})
	}
}

// findMemberMethods returns all method nodes that are members of the given type.
func findMemberMethods(g graph.Reader, typeID string) []*graph.Node {
	inEdges := g.GetInEdges(typeID)
	var methods []*graph.Node
	for _, edge := range inEdges {
		if edge.Kind != graph.EdgeMemberOf {
			continue
		}
		n := g.GetNode(edge.From)
		if n != nil && n.Kind == graph.KindMethod {
			methods = append(methods, n)
		}
	}
	return methods
}

// parseGoSignature accepts declarations and unnamed function types. A leading
// list is a receiver only when followed by a method name and an argument list.
func parseGoSignature(sig string) (parsedSignature, bool) {
	sig = strings.TrimSpace(strings.TrimPrefix(strings.TrimSpace(sig), "func"))
	prefix := "package p\nfunc "
	if strings.HasPrefix(sig, "(") {
		recv, rest := extractBalancedParens(sig)
		if name, _, ok := strings.Cut(rest, "("); !ok || !token.IsIdentifier(strings.TrimSpace(name)) {
			prefix += "_"
		} else if strings.HasPrefix(recv, "(") && strings.HasSuffix(recv, ")") {
			// Older indexes stored ((r *T)). Removing one pair also preserves
			// the meaning of a valid unnamed receiver such as ((T)).
			sig = recv + rest
		}
	}
	fset := token.NewFileSet()
	file, err := parser.ParseFile(fset, "", prefix+sig, parser.SkipObjectResolution)
	if err != nil {
		return parsedSignature{}, false
	}
	decl := file.Decls[0].(*ast.FuncDecl)
	fields := decl.Type.Params
	params := make([]string, 0, fields.NumFields())
	for _, field := range fields.List {
		var typ strings.Builder
		if err := format.Node(&typ, fset, field.Type); err != nil {
			return parsedSignature{}, false
		}
		for range max(1, len(field.Names)) {
			params = append(params, typ.String())
		}
	}
	base, kind := goContractReceiver(decl.Recv)
	return parsedSignature{Params: params, receiverBase: base, receiverKind: kind}, true
}

func goContractReceiver(recv *ast.FieldList) (base, kind string) {
	if recv.NumFields() != 1 {
		return "", ""
	}
	typ := ast.Unparen(recv.List[0].Type)
	kind = "value"
	if ptr, ok := typ.(*ast.StarExpr); ok {
		typ = ast.Unparen(ptr.X)
		kind = "pointer"
	}
	switch inst := typ.(type) {
	case *ast.IndexExpr:
		typ = inst.X
	case *ast.IndexListExpr:
		typ = inst.X
	}
	if id, ok := ast.Unparen(typ).(*ast.Ident); ok {
		return id.Name, kind
	}
	return "", ""
}

// parseSignature extracts parameter types and return types from a Go-style
// function signature string like "func(ctx context.Context, id string) (Result, error)".
func parseSignature(sig string) parsedSignature {
	result := parsedSignature{}
	sig = strings.TrimSpace(sig)

	if sig == "" {
		return result
	}

	// Strip leading "func" keyword if present
	if strings.HasPrefix(sig, "func") {
		sig = strings.TrimPrefix(sig, "func")
		sig = strings.TrimSpace(sig)
	}

	// Find the parameter list: first balanced parentheses
	params, rest := extractBalancedParens(sig)
	if params != "" {
		result.Params = parseParamList(params)
	}

	// Find return types: remaining balanced parentheses or single type
	rest = strings.TrimSpace(rest)
	if rest != "" {
		if strings.HasPrefix(rest, "(") {
			returns, _ := extractBalancedParens(rest)
			if returns != "" {
				result.Returns = parseParamList(returns)
			}
		} else {
			// Single return type
			result.Returns = []string{strings.TrimSpace(rest)}
		}
	}

	return result
}

// extractBalancedParens extracts the content of the first balanced parentheses
// and returns the content (without parens) and the remaining string.
func extractBalancedParens(s string) (content, rest string) {
	start := strings.IndexByte(s, '(')
	if start < 0 {
		return "", s
	}

	depth := 0
	for i := start; i < len(s); i++ {
		switch s[i] {
		case '(':
			depth++
		case ')':
			depth--
			if depth == 0 {
				return s[start+1 : i], s[i+1:]
			}
		}
	}
	// Unbalanced — return what we have
	return s[start+1:], ""
}

// parseParamList splits a comma-separated parameter list and extracts the types.
// Handles named params like "ctx context.Context, id string" and unnamed like "int, string".
func parseParamList(params string) []string {
	params = strings.TrimSpace(params)
	if params == "" {
		return nil
	}

	// Split by comma, respecting nested generics/parens
	parts := splitParams(params)
	var types []string

	for _, part := range parts {
		part = strings.TrimSpace(part)
		if part == "" {
			continue
		}
		typ := extractType(part)
		types = append(types, typ)
	}

	return types
}

// splitParams splits a parameter string by commas, respecting nested brackets.
func splitParams(s string) []string {
	var parts []string
	depth := 0
	start := 0

	for i := 0; i < len(s); i++ {
		switch s[i] {
		case '(', '[', '{':
			depth++
		case ')', ']', '}':
			depth--
		case ',':
			if depth == 0 {
				parts = append(parts, s[start:i])
				start = i + 1
			}
		}
	}
	parts = append(parts, s[start:])
	return parts
}

// extractType extracts the type from a parameter declaration.
// "ctx context.Context" → "context.Context"
// "id string" → "string"
// "string" → "string" (unnamed)
// "...string" → "...string" (variadic)
func extractType(param string) string {
	param = strings.TrimSpace(param)

	// Split by whitespace
	fields := strings.Fields(param)
	if len(fields) == 0 {
		return ""
	}

	// If only one field, it's the type itself (unnamed parameter)
	if len(fields) == 1 {
		return fields[0]
	}

	// Last field is the type (handles "ctx context.Context" and "x, y int" patterns)
	return fields[len(fields)-1]
}

// deduplicateViolations removes duplicate violations based on (SymbolID, Kind, Description).
func deduplicateViolations(violations []ContractViolation) []ContractViolation {
	type key struct {
		symbolID    string
		kind        string
		description string
	}
	seen := make(map[key]bool)
	var result []ContractViolation

	for _, v := range violations {
		k := key{symbolID: v.SymbolID, kind: v.Kind, description: v.Description}
		if !seen[k] {
			seen[k] = true
			result = append(result, v)
		}
	}
	return result
}
