package indexer

import (
	"encoding/json"
	"path/filepath"
	"slices"
	"sort"
	"strconv"
	"strings"

	"go.uber.org/zap"

	"github.com/zzet/gortex/internal/graph"
)

const (
	// postExtractionPolicySnapshotKey is a reserved RepoIndexState extractor-
	// version key. It versions admission rules that run after every language
	// extractor, so it must never be returned as a language to re-stage.
	postExtractionPolicySnapshotKey = "_post_extraction_policy"
	postExtractionPolicyVersion     = 2
)

// extractorVersions records the logic version of each language's
// extractor. Bump a language's entry when its extraction logic changes
// in a way that should re-extract already-indexed files whose content
// did not change (a new edge kind, a corrected node shape, a fixed
// parser bug). The version is mixed into the Merkle leaf salt (see
// merkleSaltFor), so a bump re-flags exactly that language's files as
// stale on the next reconcile — without re-reading unchanged content
// and without disturbing other languages.
//
// A language absent here, or pinned at 1, carries no salt and therefore
// behaves exactly as before: the registry is dormant until a version is
// deliberately raised. This is the surgical alternative to the
// binary-wide snapshot invalidation (which restages the whole repo on
// any binary change): a Go-extractor fix re-extracts only `.go` files.
var extractorVersions = map[string]int{
	// Languages default to version 1 (no salt). Raise an entry here in
	// the same change that alters a language's extraction logic, e.g.
	//   "go": 2,
	"c":          4,  // member calls through structs declared in a header or named by a typedef are function-pointer calls (was: generated parser projection covers all strictly detected table sizes); never below generatedParserProjectionPolicyVersion
	"cobol":      2,  // COPY, CALL and PERFORM in a comment are no imports or calls (was: unversioned, the implicit baseline 1)
	"php":        10, // keep parent:: and self:: calls apart when reusing a target; a constructor parameter with only `readonly` or `final` is a promoted property (was: nullable types lose the leading `?` in full names (was: the methods of an anonymous class declared inside a function or method are indexed, and several anonymous classes on one line stay apart (was: `new Foo` records the full name of the class it constructs, so its constructor call no longer ends at a class of the same name in another namespace (was: HTTP client consumers record host/external metadata and skip unresolved dynamic root calls (was: framework edges and attribute args are emitted in a stable order; re-resolve so implements edges guessed from method names are dropped; only declared ones are kept; class/interface inheritance now emits typed structural edges)))))
	"csharp":     32, // attributes link to properties, fields, constructors and enum members
	"rust":       20, // names of a grouped import no longer hide the functions of use super::* (was: retain named Self and typed closure receivers)
	"vbnet":      3,  // a call through a receiver keeps its edge inside a member of the same name, as `_conn.Dispose()` inside `Dispose` (was: re-resolve so implements edges guessed from method names are dropped; only declared ones are kept)
	"dfm":        2,  // a control after a collection with items keeps its parent instead of becoming a form of its own (was: unversioned, the implicit baseline 1)
	"pascal":     2,  // a method whose class is declared in the same file has the lines of its implementation, so its body's constant reads and passed routines are linked (was: unversioned, the implicit baseline 1)
	"css":        2,  // an @import path ends at its own quote or `)` (was: unversioned, the implicit baseline 1)
	"scala":      5,  // a trait keeps every overload of a method, not only the first (was: tree-sitter-scala v0.26.15 parses `val a, List(b) = …` as one val_definition instead of an ERROR (was: HTTP client consumers record host/external metadata and skip unresolved dynamic root calls; explicitly instantiated generic calls emit call edges))
	"python":     20, // a function defined in a branch or a loop records where that ends (was: a parent class records that its own file declares it, or the module of its import (was: base classes retain their import at the class definition; signatures are the declared header with its real parameter list; untyped class calls keep the receiver name for incremental resolution; calls through relative imports carry the source module and original name (was: absolute imports and calls through them retain their import path for reuse after a save (was: `import a.b` binds the package `a`, so `a.f()` no longer names `a.b` (was: an `__init__.py` records the names it re-exports, so a call through the package reaches the definition (was: imports, parameters and variables apply to their own scope, and a receiver of a built-in type is recorded, a relative import (`from .util import f`) carries the repository prefix its file has, and `@overload` functions and methods are marked (was: self./cls. method calls mark their receiver as the caller's own class (was: a bare `@name` decorator the file defines or imports is a call to it (was: a call that names a class of the same file declaring the method (`Pos.from_dict(d)`) binds to that method; leading underscores don't hide class names, so `_Entry(...)` and `_Entry` annotations emit type edges; parameter annotations record shadowing and imported qualifiers; HTTP client consumers record host/external metadata from URL literals and same-file constants, keep interpolated path parameters, and skip unresolved dynamic root calls; os.environ.get / os.getenv reads that handle an unset var on the spot (or, ==, in, is) count as defaulted; optional env-var consumer reads record has_default and cover os.environ.get / single quotes; each name in `from X import a, b` gets its own imports edge, so import lines reach find_usages and rename; decorated functions carry decorated_from_line so a route on a decorator line attributes to its handler)))))))))
	"go":         26, // preserve local Go callees and identify bare hierarchy parents; re-derive go-types output: an argument of a call that only the type check links goes where the call goes (was: embedded structs retain the imported package of the embedded type (was: only the first name of `x, err := NewFoo()` takes the constructed type, and a parameter or receiver hides any import of its name (was: contract shapes: a bare `{}` names no response type instead of panicking (was: SQL calls keep quoted table names whole and read the query's escapes (was: a value passed twice in one call records every position it is passed at (was: field reads that share a line keep the typed one, and composite literals and type assertions of a qualified type keep its import path (was: executes_process links of calls the go-types check confirmed, and Go files, functions and methods record their package clause so foo and foo_test stay separate (was: a bare name is no reference to a method of the same name; calls on a variable keep the constructor its type is guessed from; parameter types retain package, imported qualifier and receiver generic evidence; method signatures preserve the receiver as written, without an extra pair of parentheses; a method whose receiver type is parenthesized (`func (t *(T)) M()`) gets the same ID and receiver as the plain form; one-line Go types (`type Status string`) no longer carry the next struct's fields as their contract shape, and a type in a grouped `type ( ... )` block spans only its own spec; HTTP consumers record host/external metadata and skip unresolved dynamic root calls; re-derive go-types output: constants of an iota block map to their enum-member nodes, so their uses are linked; a method's named receiver and named results get their own nodes; a function-local var x is no package variable; grouped package-level var ( ... ) blocks emit a variable node per name; re-derive go-types output: one call/reference edge per use line, nested modules of the main build loaded; implements confirmed only for verified pairs, owner-qualified external field nodes, no external nodes for in-repo replace targets)))))))))
	"cpp":        13, // member calls record the declared class of their object, classes the types of their data members, and files their other names for types (was: a member call on a temporary like `Reader(1).size()` records what stands in front of its arguments; an alias in an unnamed or inline namespace applies around it, and one in a named namespace in its later blocks (was: the arguments of a call are counted without comments and without the commas in template arguments, and a pack like `args...` is marked (was: a qualified call records the namespace or class in front of it, and members of an inline namespace the one around it (was: a function that the parser puts into a type whose braces close before it is no member of that type (was: bare calls in a method are marked, and classes and structs record all their bases (was: method declarations no longer count as function-pointer fields, and function-pointer receivers take their type from the enclosing function (was: functions in a struct body and member templates are methods of their type; Unreal reflection/export macros and delegates, multi-base export heads, a definition replaces its forward declaration; explicit C++ dispatch for .C and .H)))))))
	"mql":        2,  // the arguments of a call are counted without comments and without the commas in template arguments (was: unversioned, the implicit baseline 1)
	"thrift":     2,  // fallback namespace selection orders scopes instead of depending on map iteration
	"elixir":     5,  // control-flow forms such as if, case, with, for and raise are no calls (was: signatures are the declared header with its real parameter list; every clause of a function records its calls, including `, do:` clauses, and same-named functions of separate top-level `defimpl` or `defprotocol` blocks keep their own node (was: Phoenix plug and HEEx component edges are emitted in a stable order))
	"haskell":    4,  // an operator definition such as `a ~~> b = ...` is named after its operator (was: the arrow of a type signature is no function, so `area :: a -> Double` no longer adds a function called a (was: two instances of one class in a file each keep their own node (was: unversioned, the implicit baseline 1)))
	"groovy":     2,  // a method is named by its own name, not by the return type before it, so `List<String> names()` is the function names (was: unversioned, the implicit baseline 1)
	"elisp":      2,  // a definition no longer ends at its docstring, and `cl-defun` and similar forms are indexed (was: unversioned, the implicit baseline 1)
	"imba":       1,  // initial Tree-sitter extractor
	"ruby":       5,  // record class_attribute default receiver types; preserve literal ordinary require and nested constant evidence; literal require_relative records its exact source-file path; setter and operator methods such as `value=`, `==` and `[]` have a node, so calls inside them have a caller; signatures are the declared header with its real parameter list; keep calls on different constants apart when reusing a target (was: HTTP client consumers keep interpolated path parameters, record host/external metadata, and skip unresolved dynamic root calls (was: Rails callback edges are emitted in a stable action order))
	"perl":       3,  // quote-like operators such as `qw(a b)` and variables such as `$item` in `for my $item (@list)` are no calls (was: POD, comments and the text after `__END__` are no code, a package ends where the next one starts, and each keeps its own `new` (was: unversioned, the implicit baseline 1))
	"tcl":        4,  // `package require -exact Foo 1.2` imports Foo, not "-exact" (was: a source command names only a literal file: no computed path, option or trailing text (was: a declaration after a blank line starts at its own line (was: unversioned, the implicit baseline 1)))
	"tact":       2,  // a declaration after a blank line starts at its own line (was: unversioned, the implicit baseline 1)
	"cairo":      3,  // a grouped use imports each name it lists, not the trailing "::" (was: 2)
	"move":       3,  // a grouped use imports each name it lists, not the trailing "::" (was: 2)
	"apex":       2,  // a declaration after a blank line starts at its own line (was: unversioned, the implicit baseline 1)
	"v":          2,  // a declaration after a blank line starts at its own line (was: unversioned, the implicit baseline 1)
	"stata":      2,  // a program is a function also when `capture program drop` comes before it, and calls of the programs in a file are recorded (was: unversioned, the implicit baseline 1)
	"swift":      7,  // record attributes on imports, parameter types and inherited protocols
	"java":       10, // the file node lists the types it imports one by one (was: untyped class calls keep the receiver name for incremental resolution (was: records have a type node, component fields and compact constructors, and their members and implements clause belong to them (was: contract shapes: a JAX-RS parameter bound to the path, query, headers or context is not the request body (was: constructors, fields and methods of enums and records belong to their own type rather than an outer class (was: methods of a top-level record carry their record as the receiver (was: a type name with a leading underscore (`@_Internal`) passes the case test; parameter scope evidence and class ownership of extends/implements references; HTTP client consumers record host/external metadata and skip unresolved dynamic root calls))))))
	"kotlin":     8,  // property annotations link to the property or its enclosing symbol
	"dart":       3,  // HTTP consumers record host/external metadata and skip unresolved dynamic root calls (was: a type's `implements` clause emits declared implements edges)
	"twig":       2,  // a tag that opens with a whitespace control modifier, as in `{%- block content -%}`, keeps its block, macro and imports (was: unversioned, the implicit baseline 1)
	"ada":        3,  // a renamed package, as in `package IO renames Ada.Text_IO;`, is no package (was: every form of a context clause is an import and an aspect is none, private packages have a node, and a declaration after a blank line starts at its own line (was: unversioned, the implicit baseline 1))
	"solidity":   5,  // the `Error` and `Panic` of a catch clause are not calls (was: `returns`, `override`, `catch` and `type` before a parenthesis are not calls (was: a declaration after a blank line starts at its own line (was: names that only start like a sized type, such as interestRate or internalTransfer, keep their variable and calls (was: unversioned, the implicit baseline 1))))
	"clojure":    2,  // definitions and namespaces with metadata before the name, such as `(defn ^:private f [x] x)`, are indexed (was: unversioned, the implicit baseline 1)
	"racket":     2,  // a definition ends at its closing parenthesis, `struct` gives a type, and every module of a `require` is imported (was: unversioned, the implicit baseline 1)
	"objc":       4,  // a declaration after a blank line starts at its own line (was: the same method in a second @implementation gets its own node and keeps its calls)
	"objcpp":     4,  // a declaration after a blank line starts at its own line (was: .mm files run the Objective-C extractor: a repeated method in a second @implementation gets its own node)
	"vim":        2,  // calls of user functions are recorded, and local variables are no file-level variables (was: unversioned, the implicit baseline 1)
	"ballerina":  2,  // a declaration after a blank line starts at its own line (was: unversioned, the implicit baseline 1)
	"raku":       2,  // a declaration after a blank line starts at its own line; calls are recorded, a `unit` declaration reaches to the end of the file, and POD is no code (was: unversioned, the implicit baseline 1)
	"makefile":   5,  // an include names only the files it lists: no `$(wildcard ...)` pieces, no variable alone, no comment words, continued lines included (was: a word after the shell operator that ends a make call, as `test` in `$(MAKE) -s; test -f out`, is no call (was: a make call with options or NAME=value settings before the target is a call to it; every target of a rule such as `clean distclean:` and `export` or `override` variables are indexed (was: the same recipe call eight lines apart keeps both call edges))
	"batch":      2,  // a jump behind `if`, `else`, `do`, `&` or `|` is linked, and labels match without regard to case (was: unversioned, the implicit baseline 1)
	"autohotkey": 2,  // functions of every form have a node and the right end, hotkeys and labels keep their calls, and comments and strings give neither nodes nor calls (was: unversioned, the implicit baseline 1)
	"protobuf":   2,  // messages and enums declared inside a message are indexed, under the name of the message around them
	"cmake":      2,  // a declaration after a blank line starts at its own line; calls of functions and macros are recorded, and text in strings and bracket comments is no code (was: unversioned, the implicit baseline 1)
	"sql":        5,  // materialized views are indexed as views (was: retain schema-qualified routine identity and overloads for SQL call sites)
	"nelua":      1,  // initial Tree-sitter extractor
	"lua":        3,  // a call through a required module records the module (was: re-read stored files so each require and the calls through it get their link (was: unversioned, the implicit baseline 1))
	"luau":       3,  // a call through a required module records the module (was: re-read stored files so each require and the calls through it get their link (was: unversioned, the implicit baseline 1))
	"julia":      3,  // callee and macro decoding from CST children (chained/parametric callees, Base.@time, Base.:(==)), macro/operator exports, member_of for module consts and nested modules, @doc and public metadata (was: bespoke tree-sitter extractor replaced the regex extractor)
	"r":          2,  // an R6Class without a class name takes the name it is assigned to (was: unversioned, the implicit baseline 1)
	"noir":       3,  // a declaration after a blank line starts at its own line (was: a second `fn` with the same short name in a file, such as `new` in two `impl` blocks, gets its own node (was: unversioned, the implicit baseline 1))
	"fortran":    2,  // a definition ends at its own `end`, so calls after the first `end if` or `end do` keep their caller, and more header and call forms are read (was: unversioned, the implicit baseline 1)
	"ocaml":      3,  // signatures are the declared header with its real parameter list; a type with parameters such as `'a tree` is named `tree`, not `'a` (was: function applications emit calls edges: extractCalls matched an "application" node the bundled grammar never produces, so no OCaml function had any (was: unversioned, the implicit baseline 1))
	"javascript": 16, // parent edges retain named import paths; signatures are the declared header with its real parameter list, and class methods have one; the actions of a curried Zustand store (`create<T>()(...)`) belong to the store (was: contract shapes: Next.js pages under src/pages give routes (was: a top-level declaration keeps its plain ID and is kept beside a nested function of the same name (was: a named class expression is a type with its own methods and parent, and the methods of a class expression no longer belong to the class around it (was: a route with an inline handler belongs to that handler; routes and HTTP calls in comments are no contracts; Vue SFC default-import value/JSX reference capture, lexical Pinia store action binding and in-place EdgeCalls upgrade, ParseChecked verdict; HTTP consumers record host/external metadata and skip unresolved dynamic root calls; optional env-var consumer reads record has_default for ?? / || fallbacks; known constructor receivers encode into unresolved To so same-line Buffer.from/Array.from survive staging; module export lists, CommonJS exports, require-bound locals and lexical shadowing for exact call binding))))
	"typescript": 26, // generator function declarations are indexed (was: parent edges retain named import paths; signatures are the declared header with its real parameter list, and class and interface methods have one; the parts of a union in which each part has its own parentheses are linked (was: the actions of a curried Zustand store (`create<T>()(...)`) belong to the store (was: contract shapes: Next.js pages under src/pages give routes, and a union drops every trailing `| null` / `| undefined` (was: a named class expression is a type with its own methods and parent, and the methods of a class expression no longer belong to the class around it (was: Qt translation files (.ts) are read as XML; a bare `@name` decorator is a call to it (was: a route with an inline handler belongs to that handler; routes and HTTP calls in comments are no contracts; parameter annotations record optionality, wrapped types and shadowing; Vue SFC default-import value/JSX reference capture, lexical Pinia store action binding and in-place EdgeCalls upgrade; HTTP consumers record host/external metadata and skip unresolved dynamic root calls; an exported class with @Component is detected as an Angular component; optional env-var consumer reads record has_default for ?? / || fallbacks; gRPC import detection is limited to TS/JS files and picks the TSX grammar for any-case .tsx; a comment between a decorator and its class member no longer drops the decorator; decorated methods carry decorated_from_line so a route on a decorator line attributes to its handler; known constructor receivers encode into unresolved To; named-import/unshadowed-global evidence for .static builtins; same export and shadowing evidence as JavaScript, plus ambient function declarations))))))
	"vue":        13, // embedded TypeScript generator function declarations are indexed (was: parent edges in embedded scripts retain named import paths; embedded JS/TS signatures carry the real parameter list; the parts of a union in which each part has its own parentheses are linked (was: comments, regular expressions and nested markup text in a `{...}` group no longer hide the template calls after them (was: an apostrophe in the markup text no longer hides the template calls after it (was: embedded scripts: a top-level declaration keeps its plain ID and is kept beside a nested function of the same name (was: embedded scripts: a named class expression is a type with its own methods and parent, and the methods of a class expression no longer belong to the class around it (was: embedded TypeScript: a bare `@name` decorator is a call to it; embedded TypeScript parameter evidence and optionality; embedded script parse-check verdict propagation, <script lang="tsx"> TSX grammar routing, and <script setup> Pinia/Vue-import reference extraction; embedded JS/TS export bindings (normal script) and shared script-tag parsing))))))
	"svelte":     12, // embedded TypeScript generator function declarations are indexed (was: parent edges in embedded scripts retain named import paths; embedded JS/TS signatures carry the real parameter list; the parts of a union in which each part has its own parentheses are linked (was: comments, regular expressions and nested markup text in a `{...}` group no longer hide the template calls after them (was: an apostrophe in the markup text no longer hides the template calls after it (was: embedded scripts: a top-level declaration keeps its plain ID and is kept beside a nested function of the same name (was: embedded scripts: a named class expression is a type with its own methods and parent, and the methods of a class expression no longer belong to the class around it (was: embedded TypeScript: a bare `@name` decorator is a call to it; embedded TypeScript parameter evidence and optionality))))))
	"astro":      12, // embedded TypeScript generator function declarations are indexed (was: parent edges in embedded scripts retain named import paths; embedded JS/TS signatures carry the real parameter list; the parts of a union in which each part has its own parentheses are linked (was: comments, regular expressions and nested markup text in a `{...}` group no longer hide the template calls after them (was: an apostrophe in the markup text no longer hides the template calls after it (was: embedded scripts: a top-level declaration keeps its plain ID and is kept beside a nested function of the same name (was: embedded scripts: a named class expression is a type with its own methods and parent, and the methods of a class expression no longer belong to the class around it (was: embedded TypeScript: a bare `@name` decorator is a call to it; embedded TypeScript parameter evidence and optionality))))))
	"html":       5,  // embedded JavaScript signatures carry the real parameter list; attributes written without quotes, such as href=style.css, give their import and anchor (was: embedded scripts: a top-level declaration keeps its plain ID and is kept beside a nested function of the same name)
	"jupyter":    2,  // a cell with a malformed source no longer costs the notebook its other cells (was: unversioned, the implicit baseline 1)
	"quarto":     2,  // a raw `{=html}` block, a block with Pandoc attributes and an escaped chunk are no functions (was: unversioned, the implicit baseline 1)
	"helm":       2,  // an include after an inner `{{ end }}` is called by the define around it, and actions quoted in a comment are not calls (was: unversioned, the implicit baseline 1)
	"markdown":   4,  // link syntax inside a code span is literal and emits no edge; a link around an image keeps its own target, so badge links reach the page they point to (was: relative path links are marked so the resolver binds them to the linked file)
	"orgmode":    2,  // an explicit relative file: link is marked so the resolver binds it to the linked file (was: unversioned, the implicit baseline 1)
	"erlang":     2,  // the current grammar reads native records and other OTP 29 syntax, so the functions after them are indexed (was: unversioned, the implicit baseline 1)
	"rescript":   2,  // the current grammar reads dict, spread and other newer syntax and a last line without a newline (was: unversioned, the implicit baseline 1)
	"fsharp":     3,  // the current grammar reads far more F#, among it types and functions the old one lost to parse errors (was: 2, a type with attributes is named after itself)
	"gleam":      2,  // the current grammar (was: unversioned, the implicit baseline 1)
	"d":          3,  // files read at the same time could be given up (was: 2, the current grammar, whose query also indexes aliases and mixin templates)

	"shader":       2, // calls are recorded with their function, a declaration has its own start and end, HLSL resources and interface blocks are indexed, and comments give nothing (was: unversioned, the implicit baseline 1)
	"nix":          2, // comments and string contents define and import nothing, a comparison is no binding, and a binding starts at its own line after a blank line (was: unversioned, the implicit baseline 1)
	"assembly":     2, // a call has its own line and its target no @PLT suffix, a global or extern list gives every name, and block comments give nothing (was: unversioned, the implicit baseline 1)
	"coffeescript": 2, // a function whose default value has parentheses, such as `f = (a, b = (1)) -> a`, is a function, and `f = (g (x) -> x)` is not (was: unversioned, the implicit baseline 1)
	"nim":          2, // every module of a comma list, a `std/[os, strutils]` group or a list that goes on at the next line has its own import (was: unversioned, the implicit baseline 1)

	// Config files: node metadata (signatures, search signatures) now has
	// credential values redacted at extraction, so stores re-extract them
	// once on upgrade instead of keeping the old, unredacted signatures.
	"yaml":       4, // Ansible: a task with async, poll or another task keyword beside its module keeps the module call (was: contract shapes: only a Compose service's environment block gives environment variables, not every later KEY=value)
	"graphql":    2, // contract shapes: arguments of a field are not query fields
	"toml":       5, // Cargo test target discovery and path mounts (was: Cargo manifest and target evidence for Rust references)
	"json":       3, // JSON5 keys written without quotes or in single quotes are top-level keys too
	"hcl":        2,
	"properties": 3, // files read at the same time could mix up their keys (was: 2, the redaction policy)
	"vhdl":       2, // files read at the same time could lose declarations (was: unversioned, the implicit baseline 1)
	"ini":        2,
	// 5: commented `# VAR=value` lines in .env.example-style template files
	// yield optional env-var providers.
	// 4: `export VAR=` lines and `*.env` files (prod.env) yield env-var
	// providers.
	// 3: env-var provider contracts are now extracted from dotenv files,
	// so stores re-extract their .env files once (.env.* files were not
	// admitted before and index fresh).
	"dotenv": 5,
	// 2: a comparison such as `g[x] == 2` is no function definition (was:
	// unversioned, the implicit baseline 1).
	"mathematica":    2,
	"godot_resource": 2, // a section header that holds an array, as in groups=["a"], is read as a header, so its node is kept (was: unversioned, the implicit baseline 1)
}

// extractorRestateVersions marks the bumps whose restage must re-derive every
// file of the language from source without reusing the file's prior
// resolutions. An ordinary bump keeps the stored rows of a file whose
// extraction did not change, which is right when only extraction changed.
// When a bump is about output the extraction cannot show — what a semantic
// provider such as go-types confirms or adds on top of the parsed rows —
// those stored rows are the stale part: an index whose stored version for the
// language is below the entry restates each of its files, dropping that
// output, and owes the whole-repository semantic pass, which writes the
// current output. Record the language's new version here in the same change
// that raises it in extractorVersions.
var extractorRestateVersions = map[string]int{
	"csharp": 30, // re-read partial fragments so each part records the outgoing rows an older merge collapsed
	"go":     26, // re-derive Go local calls, hierarchy links and argument links (was: re-derive argument links from current Go type checking (was: re-derive Go calls with package-clause evidence so foo and foo_test stay separate (was: drop stored calls and argument links of older resolver rules; links an earlier upgrade left without their go-types mark are checked again)))
	"rust":   19, // re-derive receiver links using Self annotations and typed closure bindings
	"php":    10, // drop calls on parent that an earlier save bound to self
	"ruby":   5,  // re-resolve calls with literal require receiver evidence, class_attribute defaults and relative-import reachability (was: drop calls an earlier save bound to a method on a different constant)
	"cpp":    13, // drop member calls that ended at a method of another class than the declared one of their object (was: drop calls on temporaries and through aliases that ended at a method of another class)
	"pascal": 2,  // derive the calls anew that older resolver rules left open
	"lua":    3,  // re-derive calls when the module registration is restored
	"luau":   3,  // re-derive calls when the module registration is restored
}

// extractorSaltExtLang maps a freshness extension key to the language
// key used in extractorVersions. It need not be exhaustive: an unmapped
// extension simply carries no extractor-version salt (content-only
// staleness, the pre-existing behaviour). Extensions are grouped to the
// extractor that owns them.
var extractorSaltExtLang = map[string]string{
	".go":     "go",
	".hs":     "haskell",
	".groovy": "groovy",
	".gvy":    "groovy",
	".gy":     "groovy",
	".gradle": "groovy",
	".lhs":    "haskell",
	".el":     "elisp",
	".elc":    "elisp",
	".py":     "python",
	".pyi":    "python",
	".js":     "javascript",
	".jsx":    "javascript",
	".imba":   "imba",
	".imba2":  "imba",
	".mjs":    "javascript",
	".cjs":    "javascript",
	".ts":     "typescript",
	".tsx":    "typescript",
	".mts":    "typescript",
	".cts":    "typescript",
	".vue":    "vue",
	".svelte": "svelte",
	".astro":  "astro",
	".html":   "html",
	".htm":    "html",
	".qmd":    "quarto",
	".tpl":    "helm",
	".ada":    "ada",
	".adb":    "ada",
	".ads":    "ada",
	".gpr":    "ada",
	".java":   "java",

	".rb":      "ruby",
	".rake":    "ruby",
	".gemspec": "ruby",

	".pl":     "perl",
	".pm":     "perl",
	".t":      "perl",
	".pod":    "perl",
	".tcl":    "tcl",
	".tk":     "tcl",
	".itcl":   "tcl",
	".tact":   "tact",
	".cairo":  "cairo",
	".move":   "move",
	".glsl":   "shader",
	".vert":   "shader",
	".frag":   "shader",
	".geom":   "shader",
	".comp":   "shader",
	".tesc":   "shader",
	".tese":   "shader",
	".hlsl":   "shader",
	".fx":     "shader",
	".fxh":    "shader",
	".hlsli":  "shader",
	".psh":    "shader",
	".nix":    "nix",
	".asm":    "assembly",
	".s":      "assembly",
	".nasm":   "assembly",
	".masm":   "assembly",
	".a65":    "assembly",
	".ahk":    "autohotkey",
	".ahkl":   "autohotkey",
	".ah2":    "autohotkey",
	".thrift": "thrift",
	".rkt":    "racket",
	".rktl":   "racket",
	".rktd":   "racket",
	".scrbl":  "racket",
	".rs":     "rust",
	".c":      "c",
	".cob":    "cobol",
	".cbl":    "cobol",
	".cpy":    "cobol",
	".h":      "c",
	".C":      "cpp",
	".H":      "cpp",
	".cc":     "cpp",
	".cpp":    "cpp",
	".cxx":    "cpp",
	".hpp":    "cpp",
	".hh":     "cpp",
	".hxx":    "cpp",
	".metal":  "cpp",
	".mq4":    "mql",
	".mq5":    "mql",
	".mqh":    "mql",
	".cs":     "csharp",

	".bal":      "ballerina",
	".raku":     "raku",
	".rakumod":  "raku",
	".rakutest": "raku",
	".p6":       "raku",
	".pm6":      "raku",

	// Razor templates are extracted by the C# extractor over their
	// embedded code blocks, so a C# extraction fix has to re-flag them
	// too — otherwise the same stale extraction survives on exactly the
	// files whose C# is hardest to re-trigger by hand.
	".razor":  "csharp",
	".cshtml": "csharp",
	".css":    "css",
	".php":    "php",
	".cmake":  "cmake",
	".vb":     "vbnet",
	".vim":    "vim",
	".vimrc":  "vim",
	".gvimrc": "vim",
	".nvim":   "vim",
	".dfm":    "dfm",
	".fmx":    "dfm",
	".pas":    "pascal",
	".pp":     "pascal",
	".dpr":    "pascal",
	".dpk":    "pascal",
	".lpr":    "pascal",
	".lfm":    "pascal",
	".do":     "stata",
	".ado":    "stata",
	".swift":  "swift",
	".kt":     "kotlin",
	".kts":    "kotlin",
	".scala":  "scala",
	".wl":     "mathematica",
	".wls":    "mathematica",
	".nb":     "mathematica",
	".sol":    "solidity",
	".bat":    "batch",
	".cmd":    "batch",
	".clj":    "clojure",
	".cljs":   "clojure",
	".cljc":   "clojure",
	".edn":    "clojure",
	".twig":   "twig",
	".vhd":    "vhdl",
	".vhdl":   "vhdl",
	".m":      "objc",
	".mm":     "objcpp",
	".lua":    "lua",
	".luau":   "luau",
	".nelua":  "nelua",
	".nr":     "noir",
	".dart":   "dart",
	".ex":     "elixir",
	".exs":    "elixir",
	".sh":     "bash",
	".bash":   "bash",
	".jl":     "julia",
	".r":      "r",
	".rmd":    "r",
	".coffee": "coffeescript",
	".nim":    "nim",
	".nims":   "nim",
	".nimble": "nim",
	".f":      "fortran",
	".for":    "fortran",
	".ftn":    "fortran",
	".f90":    "fortran",
	".f95":    "fortran",
	".f03":    "fortran",
	".f08":    "fortran",
	".ml":     "ocaml",
	".mli":    "ocaml",
	".sql":    "sql",
	".gleam":  "gleam",
	".d":      "d",
	".di":     "d",
	".ipynb":  "jupyter",
	".dbc":    "jupyter",
	".md":     "markdown",
	".mdx":    "markdown",
	".org":    "orgmode",

	// Assembly, Pascal and C also use .inc, so a PHP version bump reads a few
	// files of those languages again.
	".phtml":   "php",
	".module":  "php",
	".install": "php",
	".inc":     "php",
	".theme":   "php",
	".profile": "php",
	".engine":  "php",

	// Config formats, so a redaction-policy bump re-extracts only them.
	".yaml":       "yaml",
	".yml":        "yaml",
	".toml":       "toml",
	".json":       "json",
	".json5":      "json",
	".jsonc":      "json",
	".tf":         "hcl",
	".tfvars":     "hcl",
	".hcl":        "hcl",
	".properties": "properties",
	".ini":        "ini",
	".env":        "dotenv",
	".mk":         "makefile",
	".make":       "makefile",
	".proto":      "protobuf",
	".fs":         "fsharp",
	".fsi":        "fsharp",
	".fsx":        "fsharp",
	".res":        "rescript",
	".resi":       "rescript",
	".erl":        "erlang",
	".hrl":        "erlang",
	".graphql":    "graphql",
	".gql":        "graphql",
	".tscn":       "godot_resource",
	".tres":       "godot_resource",
	".xsjs":       "javascript",
	".xsjslib":    "javascript",

	".cls":     "apex",
	".trigger": "apex",
	".apex":    "apex",
	".v":       "v",
	".vsh":     "v",
}

// ExtractorLangForFile returns the primary extractor-staleness language key for a
// repo-relative path (by file extension), or "" when the extension carries no
// extractor-version tracking. Used to tell whether a touched file belongs to a
// language whose extractor is stale.
func ExtractorLangForFile(rel string) string {
	return extractorSaltExtLang[extractorVersionExtension(rel)]
}

func extractorVersionExtension(rel string) string {
	// .env.example, .env.local and other .env.* files are dotenv files whose
	// extension is their suffix; key them as .env so a dotenv bump reaches them.
	base := rel
	if i := strings.LastIndexAny(base, `/\`); i >= 0 {
		base = base[i+1:]
	}
	if strings.HasPrefix(base, ".env.") {
		return ".env"
	}
	switch base {
	case "Makefile", "GNUmakefile", "makefile":
		return ".mk"
	case "CMakeLists.txt":
		return ".cmake"
	}
	ext := filepath.Ext(rel)
	switch ext {
	case ".C", ".H":
		return ext
	default:
		return strings.ToLower(ext)
	}
}

// A .h file can select C++ or Objective-C from its contents. Path-only
// reconciliation includes these versions alongside the default C version.
var additionalExtractorLangs = map[string][]string{
	".h": {"cpp", "objc"},
}

// trackedExtractorLangs holds the languages extractorSaltExtLang maps to,
// which are the languages that carry an extractor version.
var trackedExtractorLangs = func() map[string]bool {
	out := make(map[string]bool, len(extractorSaltExtLang))
	for _, lang := range extractorSaltExtLang {
		out[lang] = true
	}
	return out
}()

// transformedExtractorLang returns the version-tracked language a transform
// rule's as_language re-types rel to, or "" when rel keeps its own language.
// It follows effectiveLanguage's order: a path the registry recognizes keeps
// its native language, so only an unrecognized one is re-typed. Without this,
// a bump of that language would restage the native files and leave the
// re-typed ones on the old extraction (#2526).
func (idx *Indexer) transformedExtractorLang(rel string) string {
	if idx == nil || idx.transforms == nil {
		return ""
	}
	if extractorSaltExtLang[extractorVersionExtension(rel)] != "" {
		return ""
	}
	if idx.registry != nil {
		if _, ok := idx.registry.DetectLanguage(rel); ok {
			return ""
		}
	}
	if lang := idx.transforms.languageFor(rel); trackedExtractorLangs[lang] {
		return lang
	}
	return ""
}

// extractorLangsForPath returns the language whose extractor produced rel's
// payload, plus any other a content probe may have picked instead.
func (idx *Indexer) extractorLangsForPath(rel string) (primary string, others []string) {
	if lang := idx.transformedExtractorLang(rel); lang != "" {
		return lang, nil
	}
	ext := extractorVersionExtension(rel)
	return extractorSaltExtLang[ext], additionalExtractorLangs[ext]
}

// StaleExtractorLangsForFile narrows the repository's stale extractors to
// those that could have produced the payload stored for rel.
func (idx *Indexer) StaleExtractorLangsForFile(rel, versions string) []string {
	primary, others := idx.extractorLangsForPath(rel)
	if primary == "" {
		return nil
	}
	stale := ExtractorVersionStaleLangs(versions)
	if len(stale) == 0 {
		return nil
	}
	canExtract := func(lang string) bool { return lang == primary || slices.Contains(others, lang) }
	stale = slices.DeleteFunc(stale, func(lang string) bool { return !canExtract(lang) })
	if len(stale) == 0 || len(others) == 0 {
		return stale
	}

	// The stored payload determines which extractor actually ran. If its file
	// node is missing or unrecognized, keep all plausible stale languages.
	if file := idx.graph.GetNode(idx.graphFilePath(rel)); file != nil && file.Kind == graph.KindFile && canExtract(file.Language) {
		if slices.Contains(stale, file.Language) {
			return []string{file.Language}
		}
		return nil
	}
	return stale
}

// extractorVersionForLang returns the registered extractor version for a
// language, defaulting to 1.
func extractorVersionForLang(lang string) int {
	if v, ok := extractorVersions[lang]; ok && v > 0 {
		return v
	}
	return 1
}

// merkleSaltFor returns the Merkle leaf salt for a repo-relative path whose
// language comes from its extension. Every mapped source language carries the
// global post-extraction policy epoch; a bumped language additionally carries
// its extractor version, and a file several extractors may own carries each
// bumped one's. An unmapped extension remains content-only and therefore has
// no salt.
func merkleSaltFor(rel string) string {
	ext := extractorVersionExtension(rel)
	return merkleSaltForLangs(extractorSaltExtLang[ext], additionalExtractorLangs[ext])
}

// merkleLeafSalt is merkleSaltFor for the language the indexer extracts rel
// as, so a file a transform re-types carries that language's version.
func (idx *Indexer) merkleLeafSalt(rel string) string {
	if lang := idx.transformedExtractorLang(rel); lang != "" {
		return merkleSaltForLangs(lang, nil)
	}
	return merkleSaltFor(rel)
}

func merkleSaltForLangs(lang string, others []string) string {
	if lang == "" {
		return ""
	}
	salt := postExtractionPolicySnapshotKey + "@" + strconv.Itoa(postExtractionPolicyVersion)
	addVersion := func(lang string) {
		if v := extractorVersionForLang(lang); v > 1 {
			salt += "|" + lang + "@" + strconv.Itoa(v)
		}
	}
	addVersion(lang)
	for _, other := range others {
		addVersion(other)
	}
	return salt
}

// ExtractorVersionStaleLangs reports which indexed languages were extracted
// under different versions from the running binary. Epochs identify compatible
// extraction, not just age: switching back from a newer fork can require
// restaging just as an upgrade does. Returns the stale languages, sorted.
//
// This is the per-LANGUAGE precision that turns "your index is from an older
// binary" into "reindex only Go + Python" — a scoped reindex instead of a full
// cold rebuild. An empty/absent stored map (no baseline) reports nothing.
func ExtractorVersionStaleLangs(storedJSON string) []string {
	storedJSON = strings.TrimSpace(storedJSON)
	if storedJSON == "" {
		return nil
	}
	var stored map[string]int
	if err := json.Unmarshal([]byte(storedJSON), &stored); err != nil || len(stored) == 0 {
		return nil
	}
	return staleLangsBetween(stored, extractorVersionsSnapshot())
}

// staleLangsBetween returns the languages whose recorded version differs
// from the current version. Iteration is over CURRENT, not stored: a language the
// stored snapshot never recorded is compared against the implicit baseline
// version 1 that every untracked language carries, and flagged only when the
// running binary has raised it above that baseline.
//
// The reserved post-extraction policy epoch is global: when current tracks it
// and stored is missing or different, every real current language is stale. A
// language present in stored but absent from current is dropped because its
// extension is no longer version-tracked.
func staleLangsBetween(stored, current map[string]int) []string {
	// No baseline at all is "we do not know what produced this graph",
	// not "everything is behind".
	if len(stored) == 0 {
		return nil
	}

	staleSet := make(map[string]struct{})
	if currentPolicy, tracked := current[postExtractionPolicySnapshotKey]; tracked {
		storedPolicy, found := stored[postExtractionPolicySnapshotKey]
		if !found || storedPolicy != currentPolicy {
			for lang := range current {
				if lang != postExtractionPolicySnapshotKey {
					staleSet[lang] = struct{}{}
				}
			}
		}
	}

	for lang, cur := range current {
		if lang == postExtractionPolicySnapshotKey {
			continue
		}
		storedV, recorded := stored[lang]
		if !recorded {
			// Never recorded means the snapshot's binary tracked no
			// version for this language: the implicit baseline is 1.
			if cur > 1 {
				staleSet[lang] = struct{}{}
			}
			continue
		}
		if storedV != cur {
			staleSet[lang] = struct{}{}
		}
	}

	var stale []string
	for lang := range staleSet {
		stale = append(stale, lang)
	}
	sort.Strings(stale)
	return stale
}

// carryStaleExtractorVersions returns the versions a freshness write records
// when the pass did not restage every stale language: the running binary's
// snapshot, except that each language stale against storedJSON keeps its
// stored version (or stays unrecorded), and so does a stale policy epoch. The
// result is stale in exactly the languages storedJSON is. With no parseable
// baseline nothing is stale, so the current snapshot is returned.
func carryStaleExtractorVersions(storedJSON string) string {
	current := extractorVersionsSnapshot()
	var stored map[string]int
	if s := strings.TrimSpace(storedJSON); s != "" {
		if err := json.Unmarshal([]byte(s), &stored); err != nil {
			stored = nil
		}
	}
	if len(stored) > 0 {
		for _, lang := range staleLangsBetween(stored, current) {
			if v, ok := stored[lang]; ok {
				current[lang] = v
			} else {
				delete(current, lang)
			}
		}
		if v, ok := stored[postExtractionPolicySnapshotKey]; !ok {
			delete(current, postExtractionPolicySnapshotKey)
		} else if v != current[postExtractionPolicySnapshotKey] {
			current[postExtractionPolicySnapshotKey] = v
		}
	}
	encoded, _ := json.Marshal(current)
	return string(encoded)
}

// restateLangsBetween returns the stale languages whose stored version is
// below their extractorRestateVersions entry. A language the stored snapshot
// never recorded carries the implicit baseline version 1.
func restateLangsBetween(stored map[string]int, stale []string) []string {
	var restate []string
	for _, lang := range stale {
		from, ok := extractorRestateVersions[lang]
		if !ok {
			continue
		}
		storedV, recorded := stored[lang]
		if !recorded {
			storedV = 1
		}
		if storedV < from {
			restate = append(restate, lang)
		}
	}
	return restate
}

// extractorVersionStaleLangSet reads the repo's persisted extractor
// versions and returns the languages the running binary has bumped
// since. nil when the backend has no durable index state (the
// in-memory graph), no row was recorded, or nothing is stale — the
// non-Merkle upgrade path is then inert, exactly the pre-feature
// behaviour.
func (idx *Indexer) extractorVersionStaleLangSet() map[string]struct{} {
	stale, _ := idx.extractorVersionStaleLangSets()
	return stale
}

// extractorVersionStaleLangSets is extractorVersionStaleLangSet plus the stale
// languages whose files a restage must re-derive in full (restateLangsBetween).
func (idx *Indexer) extractorVersionStaleLangSets() (stale, restate map[string]struct{}) {
	r, ok := graph.Store(idx.graph).(graph.RepoIndexStateReader)
	if !ok {
		return nil, nil
	}
	st, found, err := r.GetRepoIndexState(idx.repoPrefix)
	if err != nil {
		// Fail-safe (no restage this pass) but not silent: the ledger
		// would otherwise report the tree clean while stale extractions
		// persist until an unrelated edit.
		idx.logger.Warn("extractor version state read failed; skipping restage check", zap.Error(err))
		return nil, nil
	}
	if !found {
		return nil, nil
	}
	langs := ExtractorVersionStaleLangs(st.ExtractorVersions)
	if len(langs) == 0 {
		return nil, nil
	}
	stale = make(map[string]struct{}, len(langs))
	for _, lang := range langs {
		stale[lang] = struct{}{}
	}
	// ExtractorVersionStaleLangs found langs, so the stored map parses.
	var stored map[string]int
	_ = json.Unmarshal([]byte(st.ExtractorVersions), &stored)
	for _, lang := range restateLangsBetween(stored, langs) {
		if restate == nil {
			restate = make(map[string]struct{})
		}
		restate[lang] = struct{}{}
	}
	return stale, restate
}

// extractorLangStale reports whether rel may belong to a language in set.
func (idx *Indexer) extractorLangStale(set map[string]struct{}, rel string) bool {
	if len(set) == 0 {
		return false
	}
	primary, others := idx.extractorLangsForPath(rel)
	if _, ok := set[primary]; ok {
		return true
	}
	for _, lang := range others {
		if _, ok := set[lang]; ok {
			return true
		}
	}
	return false
}

// extractorVersionsSnapshot returns the current per-language extractor versions
// plus the reserved global post-extraction policy epoch for persistence in
// repo_index_state.
func extractorVersionsSnapshot() map[string]int {
	out := make(map[string]int, len(extractorSaltExtLang)+1)
	seen := map[string]bool{}
	for _, lang := range extractorSaltExtLang {
		if seen[lang] {
			continue
		}
		seen[lang] = true
		out[lang] = extractorVersionForLang(lang)
	}
	out[postExtractionPolicySnapshotKey] = postExtractionPolicyVersion
	return out
}
