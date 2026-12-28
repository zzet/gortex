package resolver

import (
	"path"
	"slices"
	"strings"

	"github.com/zzet/gortex/internal/graph"
)

// The last step for a Rust call that nothing else could answer: the receiver
// has no known type, or the path goes through a macro. A name that the
// repository declares once, and that the standard library's types do not
// have, still says which declaration is meant. The link is inferred.

// rustOnlyMethodNamed handles the calls that the Rust scope pass never sees,
// because their receiver left no evidence at all.
func (r *Resolver) rustOnlyMethodNamed(e *graph.Edge, name string) *graph.Node {
	if rustStdMethodNames[name] || rustScopeEdgeCandidate(e) {
		return nil
	}
	caller := r.cachedGetNode(e.From)
	if caller == nil {
		return nil
	}
	return rustOnlyDeclaration(r.cachedFindNodesByNameInRepoForEdge(name, caller.RepoPrefix, e), caller, graph.KindMethod)
}

// onlyNamed is the same step at the end of the Rust scope pass.
func (idx *rustScopeIndex) onlyNamed(e *graph.Edge, caller *graph.Node) string {
	name := selectorCallName(e.To)
	if name == "" || e.Meta["rust_macro"] == true {
		return ""
	}
	key := rustNameKey{repo: caller.RepoPrefix, name: name}
	var target *graph.Node
	if call, _ := e.Meta["rust_path"].(string); strings.Contains(call, "::") {
		// `utils::check()` of a module that a macro declares: the file has
		// the name of the module.
		segments := strings.Split(call, "::")
		module := segments[len(segments)-2]
		target = rustOnlyDeclaration(idx.freeFuncsByName[key], caller, graph.KindFunction)
		if target == nil || rustStandardCrate(segments[0]) || rustCrateKeyword(module) || rustFileModule(target.FilePath) != module ||
			target.Meta["rust_block_local"] == true || idx.moduleDeclared(caller, module) {
			return ""
		}
	} else {
		// A known type without the method says more than the name.
		expr, _ := rustReceiverChain(e)
		root, _, _ := strings.Cut(expr, ".")
		if idx.rootFromOutside(caller, root) || strings.Contains(e.To, "rust_self_field/") || rustStdMethodNames[name] {
			return ""
		}
		target = rustOnlyDeclaration(idx.methodsByName[key], caller, graph.KindMethod)
		if target != nil && !idx.mayDeref(e, caller, target) {
			return ""
		}
		if target != nil && idx.receiver != "" && !idx.mayHaveMethod(caller, idx.receiver, target) {
			return ""
		}
	}
	if target == nil || idx.exampleBlocked(caller, target.ID) {
		return ""
	}
	idx.inferred = false
	idx.set(graph.OriginASTInferred, 0.6, "only_name")
	return target.ID
}

// mayDeref reports whether the call can go to a method that the receiver's
// type does not have itself. A type of this repository without the method, and
// the pointers of the standard library, hand the call on to another type; a
// type of another library has methods that nobody sees here.
func (idx *rustScopeIndex) mayDeref(e *graph.Edge, caller, method *graph.Node) bool {
	typ, _ := e.Meta["receiver_type"].(string)
	if e.Meta["rust_recv"] != nil {
		typ = nodeReceiverType(caller)
	} else if typ == "" {
		return true
	}
	_, chain := rustReceiverChain(e)
	if _, async := rustAsyncReceiverExpr(e); async || chain {
		return false // typ is where the chain starts, not its result
	}
	base := rustBaseTypeName(typ)
	switch rustUseBindingName(base) {
	case rustUseBindingName(rustBaseTypeName(nodeReceiverType(method))):
		return false // the type of the same name is not this one
	case "Box", "Rc", "Arc", "Pin", "MutexGuard", "RwLockReadGuard", "RwLockWriteGuard", "Ref", "RefMut":
		if idx.rustDerefNameOK(caller, typ) {
			return true
		}
	}
	path, imported, ok := idx.ownerPath(caller, base)
	if !ok {
		return false
	}
	_, found := idx.canonicalOwner(caller, path, rustUseBindingName(path), imported)
	return found
}

// moduleDeclared reports whether the caller's crate has a `mod` item for the
// module: then its functions have been looked up with proof already.
func (idx *rustScopeIndex) moduleDeclared(caller *graph.Node, module string) bool {
	crate := idx.crateModuleOf(caller).crate
	return slices.ContainsFunc(idx.store.FindNodesByNameInRepo(module, caller.RepoPrefix), func(n *graph.Node) bool {
		return n.Kind == graph.KindPackage && n.Language == "rust" && idx.crateModuleOf(n).crate == crate
	})
}

// rootFromOutside reports whether a chain starts at a type of another library
// (`Regex::new(..)`, `foreign::Factory::new()`).
func (idx *rustScopeIndex) rootFromOutside(caller *graph.Node, root string) bool {
	i := strings.LastIndex(root, "::")
	if i <= 0 {
		return false
	}
	path, _, ok := idx.ownerPath(caller, root[:i])
	if !ok {
		return false
	}
	head, _, qualified := strings.Cut(path, "::")
	if !qualified {
		return head != "Self" && !idx.ownsType(caller.RepoPrefix, head)
	}
	if rustCrateKeyword(head) {
		return false
	}
	from := idx.crateModuleOf(caller)
	for _, module := range []string{head, joinRustUsePath(from.module, head)} {
		if idx.hasModule(caller.RepoPrefix, from.crate, module) {
			return false
		}
	}
	_, library := idx.libraryCrate(caller.RepoPrefix, head)
	return !library
}

// mayHaveMethod reports whether a receiver of a known type can still have a
// method that was not found on it: a type from outside gets methods here only
// from a trait of this repository.
func (idx *rustScopeIndex) mayHaveMethod(caller *graph.Node, receiver string, method *graph.Node) bool {
	if idx.ownsType(caller.RepoPrefix, rustUseBindingName(rustBaseTypeName(receiver))) {
		return false
	}
	trait, _ := method.Meta["rust_impl_trait"].(string)
	return trait != "" || method.Meta["trait_decl"] == "true"
}

// rustOnlyDeclaration returns the one Rust declaration among nodes. A test,
// a binary or an example is not visible from other targets.
func rustOnlyDeclaration(nodes []*graph.Node, caller *graph.Node, kind graph.NodeKind) *graph.Node {
	var hit *graph.Node
	for _, n := range nodes {
		if n == nil || n.Language != "rust" || n.Kind != kind || n.RepoPrefix != caller.RepoPrefix {
			continue
		}
		if hit != nil && hit.ID != n.ID {
			return nil
		}
		hit = n
	}
	if hit == nil || hit.FilePath == caller.FilePath {
		return hit
	}
	_, test := rustIntegrationTestRoot(hit.FilePath)
	if (test || rustNamedTypeInBinary(rustCrateOf(hit.FilePath), hit.FilePath)) && path.Dir(hit.FilePath) != path.Dir(caller.FilePath) {
		return nil
	}
	return hit
}

// rustFileModule is the module name that a file has by its place.
func rustFileModule(file string) string {
	name := strings.TrimSuffix(path.Base(file), ".rs")
	if name == "mod" {
		return path.Base(path.Dir(file))
	}
	return name
}
