package analysis

import (
	"fmt"
	"slices"
	"strings"

	"github.com/zzet/gortex/internal/graph"
	"github.com/zzet/gortex/internal/parser"
	sitter "github.com/zzet/gortex/internal/parser/tsitter"
	rustgrammar "github.com/zzet/gortex/internal/parser/tsitter/rust"
	"github.com/zzet/gortex/internal/resolver"
)

// rustTraitMove is a parsed proposal `impl Trait for Owner { fn ... }`
// offered as the new signature of one indexed inherent method. Only a
// plain type path may name the owner; wrappers (references, slices,
// dyn) and generic owners are unsupported rather than normalized.
type rustTraitMove struct {
	Trait        string
	TraitBase    string
	TraitSegs    []string
	hasTraitArgs bool
	Owner        string
	OwnerSegs    []string
	ownerGeneric bool
	Method       string
	Signature    string // inner fn signature text, body stripped
	Receiver     string
	HasReceiver  bool
	receiverKey  string
}

func rustProposalPrefix(s string) string {
	for {
		s = strings.TrimSpace(s)
		switch {
		case strings.HasPrefix(s, "#["):
			end := strings.IndexByte(s, ']')
			if end < 0 {
				return s
			}
			s = s[end+1:]
		case strings.HasPrefix(s, "//"):
			line, _, _ := strings.Cut(s, "\n")
			s = strings.TrimPrefix(s[len(line):], "\n")
		case strings.HasPrefix(s, "/*"):
			end := strings.Index(s, "*/")
			if end < 0 {
				return s
			}
			s = s[end+2:]
		case rustWordAt(s) == "unsafe":
			s = s[len("unsafe"):]
		default:
			return s
		}
	}
}

func rustWordAt(s string) string {
	i := 0
	for i < len(s) && (s[i] == '_' || s[i] >= 'a' && s[i] <= 'z' || s[i] >= 'A' && s[i] <= 'Z') {
		i++
	}
	return s[:i]
}

func rustTraitMoveCandidate(sig string) bool {
	rest := rustProposalPrefix(sig)
	if rustWordAt(rest) == "pub" {
		rest = strings.TrimSpace(rest[len("pub"):])
		if rustWordAt(rest) == "unsafe" {
			rest = strings.TrimSpace(rest[len("unsafe"):])
		}
	}
	return rustWordAt(rest) == "impl"
}

// parseRustTraitMove parses a candidate impl proposal with the Rust
// grammar. The string result is a malformed reason ("" when valid).
func parseRustTraitMove(sig string) (rustTraitMove, string, bool) {
	if !rustTraitMoveCandidate(sig) {
		return rustTraitMove{}, "", false
	}
	if rustWordAt(rustProposalPrefix(sig)) == "pub" {
		return rustTraitMove{}, "pub impl is not valid Rust", true
	}
	src := []byte(strings.TrimSpace(sig))
	tree, err := parser.ParseFile(src, rustgrammar.GetLanguage())
	if err != nil {
		return rustTraitMove{}, "unparseable Rust impl block", true
	}
	defer tree.Close()
	root := tree.RootNode()
	if root == nil || root.HasError() {
		return rustTraitMove{}, "unparseable Rust impl block", true
	}
	var impl *sitter.Node
	for item := range root.NamedChildren() {
		switch item.Type() {
		case "attribute_item", "line_comment", "block_comment":
		case "impl_item":
			if impl != nil {
				return rustTraitMove{}, "more than one impl block", true
			}
			impl = item
		default:
			return rustTraitMove{}, "expected a single impl block", true
		}
	}
	if impl == nil {
		return rustTraitMove{}, "expected a single impl block", true
	}
	traitNode := impl.ChildByFieldName("trait")
	if traitNode == nil {
		return rustTraitMove{}, "impl block has no trait; expected impl <Trait> for <Owner>", true
	}
	typeNode := impl.ChildByFieldName("type")
	if typeNode == nil {
		return rustTraitMove{}, "impl block has no implementing type", true
	}
	body := impl.ChildByFieldName("body")
	if body == nil || body.Type() != "declaration_list" {
		return rustTraitMove{}, "impl block has no body", true
	}
	var fns []*sitter.Node
	for item := range body.NamedChildren() {
		switch item.Type() {
		case "function_item", "function_signature_item":
			fns = append(fns, item)
		case "attribute_item", "line_comment", "block_comment":
		default:
			return rustTraitMove{}, "impl block contains declarations other than a single method", true
		}
	}
	if len(fns) != 1 {
		return rustTraitMove{}, fmt.Sprintf("impl block must contain exactly one method, found %d", len(fns)), true
	}
	fn := fns[0]
	nameNode := fn.ChildByFieldName("name")
	if nameNode == nil || nameNode.Content(src) == "" {
		return rustTraitMove{}, "impl method has no name", true
	}
	traitSegs, traitArgs, traitOK := rustTypePath(traitNode, src)
	if !traitOK || len(traitSegs) == 0 {
		return rustTraitMove{}, "unsupported trait path in impl block", true
	}
	ownerSegs, ownerArgs, ownerOK := rustTypePath(typeNode, src)
	if !ownerOK || len(ownerSegs) == 0 {
		return rustTraitMove{}, "unsupported implementing type; only a plain type path is supported", true
	}
	receiver, hasReceiver := rustReceiverOf(fn, src)
	signature := fn.Content(src)
	if fnBody := fn.ChildByFieldName("body"); fnBody != nil {
		signature = string(src[fn.StartByte():fnBody.StartByte()])
	}
	return rustTraitMove{
		Trait:        collapseRustWS(traitNode.Content(src)),
		TraitBase:    traitSegs[len(traitSegs)-1],
		TraitSegs:    traitSegs,
		hasTraitArgs: traitArgs,
		Owner:        collapseRustWS(typeNode.Content(src)),
		OwnerSegs:    ownerSegs,
		ownerGeneric: ownerArgs,
		Method:       nameNode.Content(src),
		Signature:    strings.TrimSpace(signature),
		Receiver:     receiver,
		HasReceiver:  hasReceiver,
		receiverKey:  rustReceiverKey(receiver, hasReceiver),
	}, "", true
}

// rustTypePath reads plain and generic type paths from the AST and
// returns their segments. Any other type node is unsupported.
func rustTypePath(n *sitter.Node, src []byte) ([]string, bool, bool) {
	if n == nil {
		return nil, false, false
	}
	switch n.Type() {
	case "generic_type":
		segs, _, ok := rustTypePath(n.ChildByFieldName("type"), src)
		hasArgs := false
		for child := range n.NamedChildren() {
			hasArgs = hasArgs || child.Type() == "type_arguments"
		}
		return segs, hasArgs, ok
	case "scoped_type_identifier":
		var segs []string
		if p := n.ChildByFieldName("path"); p != nil {
			var ok bool
			segs, _, ok = rustTypePath(p, src)
			if !ok {
				return nil, false, false
			}
		}
		name := n.ChildByFieldName("name")
		if name == nil {
			return nil, false, false
		}
		return append(segs, name.Content(src)), false, true
	default:
		if n.ChildCount() == 0 {
			return []string{n.Content(src)}, false, true
		}
		return nil, false, false
	}
}

// mismatchReason returns "" when the proposal names the indexed method
// and exactly its indexed owner path, or why it cannot be that move.
func (m rustTraitMove) mismatchReason(node *graph.Node) string {
	if m.Method != node.Name {
		return fmt.Sprintf("names method %s, not %s", m.Method, node.Name)
	}
	owner, ok := rustIndexedOwner(node)
	if !ok {
		return fmt.Sprintf("indexed owner of %s cannot be identified", node.ID)
	}
	if m.ownerGeneric || strings.Contains(owner, "<") {
		return fmt.Sprintf("generic owner %s is not a supported trait-move owner", m.Owner)
	}
	if !slices.Equal(m.OwnerSegs, rustPathSegmentsText(owner)) {
		return fmt.Sprintf("for %s, which does not match indexed owner %s of %s", m.Owner, owner, node.ID)
	}
	return ""
}

func rustIndexedOwner(node *graph.Node) (string, bool) {
	if owner, _ := node.Meta["receiver"].(string); strings.TrimSpace(owner) != "" {
		return strings.TrimSpace(owner), true
	}
	qualified := strings.TrimPrefix(node.ID, node.FilePath+"::")
	if idx := strings.LastIndex(qualified, "."+node.Name); idx > 0 {
		return qualified[:idx], true
	}
	return "", false
}

func rustPathSegmentsText(s string) []string {
	var segs []string
	for _, part := range strings.Split(s, "::") {
		if part = strings.TrimSpace(part); part != "" {
			segs = append(segs, part)
		}
	}
	return segs
}

func collapseRustWS(s string) string { return strings.Join(strings.Fields(s), " ") }

func rustReceiverKey(display string, has bool) string {
	if !has {
		return ""
	}
	return strings.Join(strings.Fields(display), "")
}

func rustReceiverDisplay(display string, has bool) string {
	if !has {
		return "no receiver"
	}
	return display
}

func rustReceiverOf(fn *sitter.Node, src []byte) (string, bool) {
	params := fn.ChildByFieldName("parameters")
	if params == nil {
		return "", false
	}
	for i := range int(params.ChildCount()) {
		decl := params.Child(i)
		if decl.Type() == "self_parameter" {
			return collapseRustWS(decl.Content(src)), true
		}
		if decl.Type() == "parameter" {
			if p := decl.ChildByFieldName("pattern"); p != nil && p.Type() == "self" {
				return collapseRustWS(decl.Content(src)), true
			}
		}
	}
	return "", false
}

func rustSignatureReceiver(sig string) (string, bool, bool) {
	src := append([]byte(strings.TrimSpace(sig)), '\n', ';')
	tree, err := parser.ParseFile(src, rustgrammar.GetLanguage())
	if err != nil {
		return "", false, false
	}
	defer tree.Close()
	root := tree.RootNode()
	if root == nil || root.HasError() {
		return "", false, false
	}
	var fn *sitter.Node
	for item := range root.NamedChildren() {
		switch item.Type() {
		case "attribute_item", "line_comment", "block_comment":
		case "function_item", "function_signature_item":
			if fn != nil {
				return "", false, false
			}
			fn = item
		case "empty_statement":
			if int(item.StartByte()) != len(src)-1 {
				return "", false, false
			}
		default:
			return "", false, false
		}
	}
	if fn == nil {
		return "", false, false
	}
	display, has := rustReceiverOf(fn, src)
	return display, has, true
}

func rustKeyHasSelf(key string) bool {
	for _, tok := range strings.Split(key, "\x00") {
		if tok == "Self" {
			return true
		}
	}
	return false
}

func rustReturnDisplay(key string) string {
	return strings.TrimSpace(strings.ReplaceAll(key, "\x00", " "))
}

// checkRustTraitMove verifies a validated inherent-to-trait move. The
// proposed method is checked directly against an identified trait
// declaration (parameters, receiver, return); anything that cannot be
// proved — generic traits, unidentifiable declarations, callers without
// provable trait scope — is reported unknown, never clean.
func (r *VerifyResult) checkRustTraitMove(g graph.Reader, node *graph.Node, newSig *parsedSignature, move *rustTraitMove, cache rustImportCache, callerEdges []*graph.Edge) {
	if node.Meta["trait_decl"] == "true" {
		return
	}
	for _, e := range g.GetOutEdges(node.ID) {
		if base, isTrait := rustExistingTraitBase(g, e); isTrait {
			if base != move.TraitBase {
				r.addUnknown(fmt.Sprintf("%s: already implements %s; proposed move to %s is not verified", node.ID, base, move.Trait))
			}
			return
		}
	}

	stored, _ := node.Meta["signature"].(string)
	oldReceiver, oldHasReceiver, oldReceiverOK := rustSignatureReceiver(stored)
	receiverChanged := false
	if oldReceiverOK && rustReceiverKey(oldReceiver, oldHasReceiver) != move.receiverKey {
		receiverChanged = true
		r.Violations = append(r.Violations, ContractViolation{
			SymbolID: node.ID, Name: node.Name, FilePath: node.FilePath, Line: node.StartLine,
			Kind:        "receiver_change",
			Description: fmt.Sprintf("receiver changed from %s to %s moving %s to trait %s; review method sets and method-call dispatch", rustReceiverDisplay(oldReceiver, oldHasReceiver), rustReceiverDisplay(move.Receiver, move.HasReceiver), node.ID, move.Trait),
			RepoPrefix:  node.RepoPrefix,
		})
	}

	traitDecl, unidentified := rustTraitDeclForMove(g, node, move)
	if traitDecl == nil {
		r.addUnknown(fmt.Sprintf("%s: cannot verify Rust trait move to %s: %s; trait contract is unproven", node.ID, move.Trait, unidentified))
	} else {
		r.checkRustTraitMoveContract(g, node, newSig, move, traitDecl, receiverChanged, cache)
	}

	checked, provable := 0, 0
	for _, e := range callerEdges {
		if e.Kind != graph.EdgeCalls {
			continue
		}
		checked++
		if rustTraitScopeProvable(g, g.GetNode(e.From), move, traitDecl) {
			provable++
		}
	}
	switch {
	case checked == 0:
		r.addUnknown(fmt.Sprintf("%s: Rust trait move to %s: no verified call sites; method-call dispatch scope is unproven", node.ID, move.Trait))
	case provable != checked:
		r.addUnknown(fmt.Sprintf("%s: Rust trait move to %s changes method-call dispatch scope: trait in scope provable at %d of %d verified call sites; calls where %s is not in scope will not resolve as trait method calls", node.ID, move.Trait, provable, checked, move.TraitBase))
	}
}

func rustExistingTraitBase(g graph.Reader, e *graph.Edge) (string, bool) {
	if isRustTraitOverride(e) {
		if decl := g.GetNode(e.To); decl != nil {
			if recv, _ := decl.Meta["receiver"].(string); recv != "" {
				return recv, true
			}
			return decl.Name, true
		}
		segs := rustPathSegmentsText(e.To)
		if len(segs) > 0 {
			return segs[len(segs)-1], true
		}
		return "", true
	}
	if e.Kind == graph.EdgeOverrides && graph.IsUnresolvedTarget(e.To) {
		name := graph.UnresolvedName(e.To)
		if i := strings.LastIndex(name, "."); i > 0 {
			name = name[:i]
		}
		segs := rustPathSegmentsText(name)
		if len(segs) > 0 {
			return segs[len(segs)-1], true
		}
	}
	return "", false
}

// rustTraitDeclForMove identifies a trait declaration only by same-file
// root proof: a simple or self:: name in a root-level method's file,
// naming a trait declared at that file's root. Qualified paths and
// namesakes elsewhere are never identified by uniqueness.
func rustTraitDeclForMove(g graph.Reader, node *graph.Node, move *rustTraitMove) (*graph.Node, string) {
	simple := len(move.TraitSegs) == 1 ||
		len(move.TraitSegs) == 2 && move.TraitSegs[0] == "self"
	if simple && node.Meta["scope_mod"] == nil && node.Meta["rust_file_root"] == true {
		if decl := g.GetNode(node.FilePath + "::" + move.TraitBase); decl != nil &&
			decl.Language == "rust" && decl.Kind == graph.KindInterface && decl.Name == move.TraitBase &&
			decl.Meta["rust_file_root"] == true && decl.Meta["scope_mod"] == nil {
			return decl, ""
		}
		return nil, fmt.Sprintf("trait %s is not declared at the root of %s", move.TraitBase, node.FilePath)
	}
	return nil, "trait declaration is not identified by a same-file root declaration"
}

func (r *VerifyResult) checkRustTraitMoveContract(g graph.Reader, node *graph.Node, newSig *parsedSignature, move *rustTraitMove, traitDecl *graph.Node, receiverChanged bool, cache rustImportCache) {
	declMethod, ambiguous := rustTraitMethodNode(g, traitDecl, node.Name)
	if ambiguous {
		r.addUnknown(fmt.Sprintf("%s: cannot verify Rust trait move to %s: trait method %s is ambiguous in %s", node.ID, move.Trait, node.Name, traitDecl.ID))
		return
	}
	if declMethod == nil {
		r.Violations = append(r.Violations, ContractViolation{
			SymbolID: traitDecl.ID, Name: traitDecl.Name, FilePath: traitDecl.FilePath, Line: traitDecl.StartLine,
			Kind:        "interface_violation",
			Description: fmt.Sprintf("trait %s has no method %s; proposed implementation %s cannot move %s into impl %s for %s", traitDecl.ID, node.Name, node.ID, node.Name, move.Trait, move.Owner),
			RepoPrefix:  traitDecl.RepoPrefix,
		})
		return
	}
	if move.hasTraitArgs || node.Meta["type_params"] != nil || declMethod.Meta["type_params"] != nil || rustTraitHasGenericParams(g, traitDecl) {
		r.addUnknown(fmt.Sprintf("%s: cannot verify Rust trait contract for move to %s: generic substitution is unproven", node.ID, move.Trait))
		return
	}

	r.CheckedImpls++
	declStored, _ := declMethod.Meta["signature"].(string)
	declSig, ok := r.contractSignature(declMethod, declStored, "trait", rustContractImports(g, declMethod, cache))
	if !ok {
		return
	}
	unproven := false
	var description string
	switch {
	case !declSig.sameArity(newSig):
		description = fmt.Sprintf("trait method %s requires %s params but proposed implementation %s has %s", declMethod.ID, declSig.arity(), node.ID, newSig.arity())
	default:
		for i := range declSig.Params {
			if rustKeyHasSelf(declSig.typeKeys[i]) || rustKeyHasSelf(newSig.typeKeys[i]) {
				unproven = true
				continue
			}
			if !declSig.sameParam(i, newSig) {
				description = fmt.Sprintf("trait method %s requires %s for param %d but proposed implementation %s has %s", declMethod.ID, declSig.Params[i], i+1, node.ID, newSig.Params[i])
				break
			}
		}
	}
	if !receiverChanged {
		declReceiver, declHas, declOK := rustSignatureReceiver(declStored)
		switch {
		case !declOK:
			unproven = true
		case rustReceiverKey(declReceiver, declHas) != move.receiverKey:
			if description == "" {
				description = fmt.Sprintf("trait method %s requires receiver %s but proposed implementation %s has %s", declMethod.ID, rustReceiverDisplay(declReceiver, declHas), node.ID, rustReceiverDisplay(move.Receiver, move.HasReceiver))
			}
		}
	}
	if declSig.rust != nil && newSig.rust != nil {
		declRet, newRet := declSig.rust.Return.Value.Key, newSig.rust.Return.Value.Key
		switch {
		case declRet == "" || newRet == "" || rustKeyHasSelf(declRet) || rustKeyHasSelf(newRet):
			unproven = true
		case declRet != newRet && description == "":
			description = fmt.Sprintf("trait method %s requires return %s but proposed implementation %s returns %s", declMethod.ID, rustReturnDisplay(declRet), node.ID, rustReturnDisplay(newRet))
		}
	} else {
		unproven = true
	}
	if description != "" {
		r.Violations = append(r.Violations, ContractViolation{
			SymbolID: declMethod.ID, Name: declMethod.Name, FilePath: declMethod.FilePath, Line: declMethod.StartLine,
			Kind: "interface_violation", Description: description, RepoPrefix: declMethod.RepoPrefix,
		})
	}
	if unproven {
		r.addUnknown(fmt.Sprintf("%s: cannot verify Rust trait contract for move to %s: comparison is unproven", node.ID, move.Trait))
	}
}

func rustTraitHasGenericParams(g graph.Reader, traitDecl *graph.Node) bool {
	for _, edges := range [][]*graph.Edge{g.GetInEdges(traitDecl.ID), g.GetOutEdges(traitDecl.ID)} {
		for _, e := range edges {
			for _, id := range []string{e.From, e.To} {
				if n := g.GetNode(id); n != nil && n.Kind == graph.KindGenericParam {
					return true
				}
			}
		}
	}
	return false
}

func rustTraitMethodNode(g graph.Reader, trait *graph.Node, name string) (*graph.Node, bool) {
	var found []*graph.Node
	seen := map[string]bool{}
	for _, e := range g.GetInEdges(trait.ID) {
		if e.Kind != graph.EdgeMemberOf || seen[e.From] {
			continue
		}
		if m := g.GetNode(e.From); m != nil && m.Kind == graph.KindMethod && m.Name == name {
			seen[e.From] = true
			found = append(found, m)
		}
	}
	if len(found) == 1 {
		return found[0], false
	}
	if len(found) > 1 {
		return nil, true
	}
	if m := g.GetNode(trait.FilePath + "::" + trait.Name + "." + name); m != nil && m.Meta["trait_decl"] == "true" {
		return m, false
	}
	return nil, false
}

// rustTraitScopeProvable reports whether the graph proves the trait is
// in scope at a caller: the identified trait is declared at the
// caller's file root, or the caller file root imports the trait by the
// exact crate:: path named in the proposal. Same-leaf namesakes and
// local aliases of other paths never prove scope.
func rustTraitScopeProvable(g graph.Reader, caller *graph.Node, move *rustTraitMove, traitDecl *graph.Node) bool {
	if caller == nil || caller.FilePath == "" || caller.Meta["scope_mod"] != nil {
		return false
	}
	if traitDecl != nil && traitDecl.FilePath == caller.FilePath && traitDecl.Meta["rust_file_root"] == true {
		return true
	}
	if len(move.TraitSegs) < 2 || move.TraitSegs[0] != "crate" {
		return false
	}
	for _, path := range resolver.RustRootUsePaths(g, caller.FilePath) {
		if slices.Equal(rustPathSegmentsText(path), move.TraitSegs) {
			return true
		}
	}
	return false
}
