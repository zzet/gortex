package analysis

import (
	"fmt"
	"strings"

	"github.com/zzet/gortex/internal/graph"
	"github.com/zzet/gortex/internal/parser"
	"github.com/zzet/gortex/internal/parser/rustparams"
	"github.com/zzet/gortex/internal/parser/tsitter/rust"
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

// fileNodesCache returns the indexed nodes of file, reading the graph once
// per distinct file in a batch.
func fileNodesCache(g graph.Reader, cache map[string][]*graph.Node, file string) []*graph.Node {
	nodes, ok := cache[file]
	if !ok {
		nodes = g.GetFileNodes(file)
		cache[file] = nodes
	}
	return nodes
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
func verifyRustProposal(g graph.Reader, change SignatureChange, fileCache map[string][]*graph.Node) proposalOutcome {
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

	nodes := fileNodesCache(g, fileCache, file)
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
