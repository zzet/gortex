package resolver

import (
	"crypto/sha256"
	"encoding/hex"
	"strconv"
	"strings"
)

// The resolution contract's version, as a value a cache key can carry.
//
// A generation's payload is a function of what resolution emits over its file
// set. The catalog stores that dependence as one column, `resolver_version`,
// and every reuse guard compares it: a stored generation whose resolver
// version is not this binary's is not what this binary would produce, so it is
// refused rather than served.
//
// Until this file existed the column was the compile-time literal "1" in two
// places (`indexer.checkoutResolverVersion`, `indexer.refViewResolverVersion`).
// A literal only invalidates when a human remembers to raise it, and the two
// copies could disagree; what a reuse guard needs instead is a value that
// MOVES when the contract moves. Version() derives one.

// ResolutionSemanticsVersion names the resolution contract's semantics —
// everything about what resolution emits that the registries below do not
// name: the binding cascade, the candidate gates, the confidence tiers, the
// restub and incoming-edge rules, and the internals of any single pass.
//
// It is hand maintained ON PURPOSE. A fingerprint over the registered pass
// names catches a pass that joins, leaves or is renamed; it cannot catch an
// edit INSIDE a pass, and no cheap derivation can. Raise it in the same change
// that alters what resolution emits for an unchanged corpus, exactly as an
// extractor's policy version is raised (`indexer.extractorVersionsSnapshot`).
//
// Raising it re-keys every stored generation once: nothing an older binary
// published matches, every layer rebuilds on first contact, and from then on
// the cache is keyed by the contract that produced it.
// Same-repository folder matching changes import bindings for an unchanged corpus.
// Package-scoped same-receiver field fallback changes edges for an unchanged corpus.
// Convergence winner payloads and surviving outgoing order change stored edges
// for an unchanged corpus.
// Go module binding changes candidate order, cross-repo provenance and import identity.
// Import evidence on single-candidate JS/TS calls raises those edges out of text_matched.
// Lua/Luau requires bind by path in the Lua pass instead of the generic import
// cascade, changing import edges for an unchanged corpus.
// Relative tsconfig extends can change bindings without changing source bytes.
// Direct named JS/TS import bindings now disambiguate otherwise competing files,
// and lexically shadowed bare calls no longer bind by name.
// A local bound by an unshadowed static JS/TS require() binds against its
// required module instead of file-wide imports.
// The method-set implements guess links a type only to interfaces of a
// language sharing its runtime, and no longer runs for Razor.
// Exact JS/TS and Nuxt calls follow module exports, aliases and lexical scope,
// including CommonJS assignments and the normal script of a Vue component.
// Vue forwarding exports bind through the normal script's symbol scope.
// Scoped imports require export evidence; compiled CommonJS defaults can bind.
// Relative Markdown path links bind to the linked file in the same repository.
// Kotlin, Dart and Objective-C emit declared implements edges, and the
// method-set guess no longer runs for them.
// JS/TS `.static` builtins use named-import / unshadowed-global receiver
// evidence (and refuse shadowed or lowercase `buffer` bindings), and known
// constructor receivers are encoded in unresolved To so same-line sites survive.
// Rust links use declaration and scope evidence from the current extraction.
// Rust factory chains bind only to a qualified, in-crate owner.
// Rust Arc trait-object calls require evidence that wrapper methods cannot win.
// Scoped Rust enum variant and payload references bind only with local owner evidence.
// Rust assertion fields resolve through proven type paths and file-root imports.
// Standard Arc assertions resolve only when the inner method has no competing wrapper dispatch.
// An LSP bind sheds a heuristic resolution tag that no longer describes its
// target and recomputes the confidence label. Fn-pointer field copies and
// Temporal const aliases resolve to convergence; Temporal aliases follow the
// literal ambiguity rule. A Go field read or write whose only evidence is a
// same-directory match among two or more same-named fields stays unresolved.
// A layer build counts same-named Go fields in the same folder in the layer
// below (excluding paths the layer changed or deleted), so a field read that a
// new index leaves unresolved stays unresolved in the layer too.
// Java string constants sharing a name with different values are dropped from
// the Temporal const deref map, as Go constants are.
// Working-tree layers withdraw a stdlib stub (and its emptied module) whose last
// reference the layer replaces, so stored layers carrying it must rebuild.
// JS/TS vue_import references bind to Vue SFC component nodes (including Nuxt ~/
// and @/ aliases in the vue language scope), and store-factory EdgeCalls are
// exempted from generic name resolution so SynthStoreFactory owns their binding.
// Rust qualified and bare calls no longer fall through to workspace name matching.
// Go argument links into the caller's own module resolve in the first pass when
// their source is still a placeholder.
// The Swift closure-collection, Gin middleware, SQL call-site and KMP
// expect/actual steps read only the functions and methods of their language.
// The cross-repository pass no longer binds a call to the first of several
// same-named methods or functions of the caller's own repository, nor to the
// only one in the languages where the main resolver decides about it.
// Overloads in one file count as one declaration there, if nothing else has
// their name.
// Go argument links into another tracked repository's module resolve after their
// source was replaced.
// A bare name in a Go file no longer binds to a method: `append(ids, id)` is
// the builtin, and a variable passed by name is the variable. Nor does it bind
// to a function of another package but through a dot import.
// A link to one of several functions with the same name in the caller's file or
// folder carries no origin, so answers show it instead of hiding it.
// Taking a guessed call back keeps another call's link in the same row.
// Go imports in a module with replace directives or a go.work bind only to the
// package they name, not to a folder sharing the last path segment.
// C# types merge only as parts of one type: declared `partial`, with the same
// namespace, enclosing types and number of type parameters. An unqualified C#
// type name means the nested type of a type around it before any other type.
// A C function-pointer call whose slot has no registered function goes back to
// its unresolved field, also when the graph has no registrations at all.
// A receiver type that declares no method of the called name, and is no
// interface, no longer lets a call bind to one of several same-named methods.
// A method that the receiver type inherits binds to the nearest parent that
// declares it.
// A Go receiver assigned from a constructor has the type the constructor returns,
// not the type its name suggests.
// A bare Go name passed as a value binds to a function of its file, never to a
// method.
// A Python self/cls method call binds to the method in the caller's file; other
// Python class-typed calls with matches in two or more modules of the caller's
// directory stay unresolved instead of taking the first.
// A bare call in a C++ method binds to a method of the caller's class, or of the
// nearest class it derives from, before any other candidate.
// A call on an object waits for rebinding under the form the parser recorded,
// so after a save it binds again the way a fresh index binds it.
// A Python call on a value of a built-in type never binds to a method of the
// project.
// A Go selector used as a value binds only to a declaration of its own package or
// of one the file imports, and other repositories don't decide what is unique.
// Bare Go calls distinguish same-folder package clauses (such as foo and
// foo_test), confirming unique own-package calls as ast_resolved.
// A relative Python import binds to its file also on a save and in a repository
// with a prefix.
// A Python call to a module function declared with `@overload` stubs binds to
// the one implementation in that file.
// In a graph indexed without a repository prefix, a save resolves an import
// of an in-repository package like a fresh index instead of making it external.
// A save gives a Python or Dart import of a standard-library or third-party
// module the same module target and depends_on_module edge as a fresh index.
// A Go call into another package binds inside its repository only to the folder
// of that package: whole folder names are compared, a standard-library import
// never ends at an ordinary folder, and equal matches leave the call open.
// A Python call through a package that re-exports a name in its __init__.py binds
// to the definition, also through a chain of packages and a renamed re-export.
// A Rust call `<X as Trait>::name()` binds to the method of the repository trait
// or of X, never to a free function with the same name.
// A Go import of a package in another tracked repository binds by the module
// path of that repository's go.mod, not by the names of its folders.
// A Go use of a root package without a go.mod binds to the root folder of the
// repository when its own imports show the module path, not to an external package.
// A Go or C# call whose method is away for a while is not linked to the only other
// method of the name, and a Rust call on a value never binds to a function.
// A commit or working-tree layer no longer hides the outgoing links that other
// files record at a builtin or at an external symbol of the type checker, so
// stored layers that hide them must rebuild.
// The import of a dotted Python module (`import a.b`, `from a.b import f`) binds
// to the module's file in the repository, not to an external package.
// The parts of a C# `partial` type each keep their own outgoing links, so a save
// or a deletion of one part leaves the links of the others.
// Python calls through a relative import bind to the imported module even
// when a sibling defines a function with the same name.
// While a layer is built, a method counts as the only one of its name only if the
// layer below has no other one in a file that the build leaves to it.
// A method call whose receiver type has the name of several types binds only to the
// one that its file declares, imports or shares a folder with. A bare Python name
// never binds to a function of a file that isn't imported.
// A Go import or call into a nested module of another tracked repository binds by
// that module's go.mod, and an argument's link into another repository is marked
// as crossing repositories.
// A qualified C++ call binds to the namespace or class written in front of it.
// Rust links retain their qualified owner and import scope.
// A bare Kotlin call of a function that the file imports by name binds to that
// function, and to no other one of the name.
// A member of a Rust impl block or a Swift extension belongs to the type in
// another file that the block names, if only one type fits.
// A Go use of a root package without a go.mod keeps its import path, so a save
// that moves the declaration to another file of the package links it again.
// A save binds the callers waiting on a name that more references wait on than one
// admission takes; a layer built before that has them unresolved.
// Every import edge is resolved before any other edge, so the links of a
// project depend far less on how many processors index it.
// A class extends the parent of that name in its own file, before one of another file, and never
// itself.
// A call left linked by name alone is decided again when a save adds a class or
// method that it now means.
// A call on a value whose type declares the method more than once binds to that type, not
// to a class near the caller.
// A Rust method overrides a trait method only where an impl block of that trait declares it.
// A Java type that a file imports by name binds only to that type, not to another one of the name.
// Every overload of a method overrides the overload that it matches, not only the last one.
// A Lua or Luau require binds to its file also on a save, and only to a file of its
// own repository.
// A C++ call through a namespace alias, or on a temporary such as `T(1).c()`, binds inside the
// namespace or class that it names.
// A function passed as a value binds to the function that its name means on that
// line when the file has several of the name, not to the first of them. In Python the
// line also tells which of several definitions in one function has run.
// Rust Self receivers retain their named implementation types.
// Lua module calls follow require aliases and resolve again when a saved
// file restores the member registration.
// Saved worktree declarations rederive the importers that use them.
// Introduced-name rebinding bounds the total incident call rows it reads.
// Rebind Go arguments to resolved methods and admit supported generated TypeScript configs.
// Restore Go local calls and bare hierarchy parents after saves.
// An edit of go.mod or go.work rederives the importers that it binds to another folder, so
// stored layers that kept the old one must rebuild, and a go.work directive that only picks
// a version takes the place of a folder in go.mod.
const ResolutionSemanticsVersion = 60

// resolverVersionDomain versions the ENCODING below, not the contract. Two
// fingerprints that disagree about how the preimage is rendered must not be
// comparable, so the domain is digested with everything else and the version
// string carries the semantics version in clear text.
const resolverVersionDomain = "gortex.resolver.contract.v1"

// Version renders the resolution contract this binary implements as one
// comparable string, in the shape the other identity columns use:
// `resolver-<semantics>:<digest>`.
//
// The digest covers the registered pass set — every framework synthesizer and
// every claiming resolver, in canonical execution order
// (`FrameworkSynthesizerNames`) — plus the hand-maintained semantics version.
// Order is digested rather than sorted away because it is load-bearing: the
// synthesizers run in a fixed sequence and some read the edges an earlier one
// landed (`defaultFrameworkSynthesizers`), so two registries with the same
// members in a different order do not emit the same graph.
//
// What it does NOT cover is stated plainly so no reader over-trusts it: a
// change inside a pass's body, a new binding rule in the cascade, a changed
// confidence tier. Those move ResolutionSemanticsVersion, which is digested
// here, and a golden test pins the produced value so an unaccompanied drift in
// either half fails the build rather than silently serving stale payload.
func Version() string {
	return resolverVersionFingerprint(FrameworkSynthesizerNames(), ResolutionSemanticsVersion)
}

// resolverVersionFingerprint is the pure half: the encoding, over inputs a
// test can supply. Every value is length-delimited, so no pass name can
// imitate a delimiter and make two distinct registries collide.
func resolverVersionFingerprint(passes []string, semantics int) string {
	var b strings.Builder
	field := func(label, value string) {
		b.WriteString(label)
		b.WriteByte(':')
		b.WriteString(strconv.Itoa(len(value)))
		b.WriteByte(':')
		b.WriteString(value)
		b.WriteByte(0)
	}
	field("domain", resolverVersionDomain)
	field("semantics", strconv.Itoa(semantics))
	field("passes", strconv.Itoa(len(passes)))
	for _, pass := range passes {
		field("pass", pass)
	}
	sum := sha256.Sum256([]byte(b.String()))
	return "resolver-" + strconv.Itoa(semantics) + ":" + hex.EncodeToString(sum[:16])
}
