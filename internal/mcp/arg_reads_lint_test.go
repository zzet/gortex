package mcp

// A closed tool (its published schema says additionalProperties:false) must
// not read an argument key the schema omits: under GORTEX_TOOL_ARG_GUARD=reject
// such a key is refused before the handler can honour it, and in the default
// warn mode a successful result carries a rider saying the option was
// ignored, while the handler honours it anyway (#635).
//
// TestClosedToolsReadOnlyDeclaredArgs walks, for every closed tool, the
// functions its handler can reach and collects the literal argument keys they
// read. A key the tool neither declares nor gets from the guard's own exempt
// sets is a flag, one per (tool, key, reader) with the reader's number of
// read sites. The flags must equal argReadBaseline exactly: a new reader, a
// changed site count, or a new key fails (declare the key, or add a row with
// a reason), and so does a row the scan no longer raises (delete it). The
// row count is pinned: argReadBaselineRows must equal len(argReadBaseline), so
// a change that adds a row raises the constant, a visible edit, and one that
// deletes a row lowers it. A row replaced by another keeps the count; it is
// visible as a row edit. Its control subtest proves on every run that the
// scanner (a fixture per rule), the comparator (each of its three
// disagreements) and the bounds (each just outside its value) can fail.
//
// How it reads the tree:
//   - Tool to handler: every addTool / addControlTool site in the package's
//     non-test files (literal or const tool name, tool built inline or in a
//     local variable, options inline or in a variadic slice). The handler
//     must be a plain function or method value naming a declared function:
//     a function literal, a call (a handler factory, a conversion), an index
//     or a computed receiver fails the test, parenthesised or not.
//   - Declared keys and closedness: the runtime schemas of newFullTestServer
//     under GORTEX_TOOLS=full and GORTEX_TOOLS_MODE=hide plus the optional
//     subsystems it leaves out (multi-repo, checkout admin, overlay, proxy),
//     each registered through its own production register function, and
//     tools_search from a lazily registering server.
//   - Reads: every key accessor of mcp.CallToolRequest (Get*/Require*, pinned
//     to the type by the control) on a request value, index reads m["k"] on a
//     request's GetArguments() / GetRawArguments() / Params.Arguments (also
//     on a local assigned from req.Params or &req.Params) or a local
//     assigned from one, and calls of forwarding helpers (every string
//     parameter used as the key of such a read, on the request or on a map
//     parameter, found to a fixpoint, through self-calls too, e.g. stringArg,
//     intArg, requestBoolDefault). A key is a string constant expression
//     (literals, concatenation, parentheses, other constants; a conversion
//     such as string(k) is not folded) resolved in lexical scope, a name
//     entering scope where Go puts it. A request value is a parameter or
//     local of type mcp.CallToolRequest, or a local derived from one; an
//     accessor on any other receiver (a config object's GetString) is not a
//     read, and neither is a write: args[k] = v, parenthesised or not,
//     args[k]++, or a range assigning into args[k].
//   - Walk: unbounded breadth-first over packageRefs, the name-merged
//     reference graph of TestReadHandlersNeverReachReindex (one node per bare
//     function name; any identifier in a body is an edge). The merge reaches
//     functions the handler never calls, hence the over-approximation class;
//     it does not make the walk complete (below).
//
// What this scan cannot see. The scan is untyped: it resolves names
// lexically and never runs the type checker, so what only types can tell is
// out of its reach. Unseen by construction:
//   - a request reached through a type alias of the request type, a method
//     expression (mcp.CallToolRequest.GetString(req, k, d)), or a generic
//     helper;
//   - an accessor-named forwarding helper on another type, a variadic key
//     helper (keys ...string), or two forwarders sharing a name;
//   - a read moved between two same-named methods on different types: the
//     walk merges them by name;
//   - a second physical read added inside a forwarder that already reads that
//     key parameter: the row counts the forwarder's call sites;
//   - a forwarding helper's own literal reads on its map parameter (a helper
//     reading both args[k] and args["other"]): they are not attributed to the
//     tool;
//   - a tool variable reused for two registrations is caught only by the
//     population check; two tool-name constants shadowed with swapped values
//     are not caught;
//   - a request held in a struct field, behind an interface, returned by a
//     function, embedded, or in a slice;
//   - inner shadowing of a request variable's name by a non-request value
//     can over-report: a local's role is its first assignment's;
//   - a request-map variable name rebound in an inner block of a function
//     whose parameter has that name (missed), and one name reused in sibling
//     branches for the request map and for an unrelated map (over-reported);
//   - simultaneous constant declarations that refer to an outer constant of
//     the same name (const k, old = "x", k resolves old to the new k);
//   - a package constant defined differently in mutually exclusive
//     build-constrained files: the scan parses every file and keeps the first
//     definition;
//   - a parenthesised method callee (req.GetBool)("k"), and a named result of
//     the request type read before return.
//
// And the blind spots beyond the scan's reach. On every run the test logs how
// many non-literal keys and onward calls it finds and caps each count at a
// ceiling (a count below it passes; the sites print when a count goes above
// it); both counts exclude the skipped queryLogger.record:
//   - Reads by the dispatch middleware and the wrappers around a handler
//     (wrapToolHandlerMode and what it calls, reconcileToolParams, the facade
//     lowering path): no handler reaches them, so a key they honour on a
//     closed tool raises no row. requestTargetsFile is one: it reads file on
//     every call and turns off the removal-grace fallback, which get_callers,
//     find_usages and get_dependencies honour with no row; search_symbols has
//     its row only because a name merge happens to reach it.
//   - Non-literal keys (argReadMaxNonLiteral): a computed key on an accessor,
//     an index read or a forwarder call (a variable, a conversion such as
//     string(k), a constant of another package such as otherpkg.Key), and a
//     range over a request map.
//   - Onward calls (argReadMaxOnward): calls passing the request map, or an
//     alias of it the scan recognises, as an argument. Excluded by the
//     callee's name: the builtin len, delete or clear (parenthesised or not,
//     unless shadowed); x.M(...) with M a key accessor's name, on any receiver
//     (x.GetString(args)); f(...) or x.f(...) with f a forwarding helper's
//     name, whose matching reads are attributed. (x.GetString)(args) and a
//     bare GetString(args) count, and so does maps.Clone(args); a call on
//     its result does not. The callee's reads on its map parameter are not
//     attributed to the tool:
//     export_context's include_call_paths, include_flows and
//     include_confidence (smartContextSections' args) are missed so. Treating
//     a map parameter fed a request map as the request's, one hop, finds
//     those three and the facade normalisers' reads besides, so it is not
//     done.
//   - mcp.Parse*(req, key, ...) and req.BindArguments(&v), unused today, and
//     reads outside the package: respbudget.EffectiveFromArgs and
//     respbudget.NumArgInt (max_bytes / max_tokens, both exempt today) and
//     localizationauth.TakeArgument.
//   - Calls through function-valued fields or variables (s.hook(req)), aliases
//     of the argument map, struct fields holding it; nested keys (only the
//     top-level key of args["options"]["x"] is seen); function literals in
//     package-level var initialisers (not graph nodes).
//   - A changed use of a read site already counted: a row pins the reader and
//     its number of sites, not what the read does with the value, so a site
//     that starts to honour a key it used to ignore keeps its row green.
//   - Facade tools themselves are open and not scanned.

import (
	"cmp"
	"fmt"
	"go/ast"
	"go/parser"
	"go/token"
	"maps"
	"path/filepath"
	"reflect"
	"slices"
	"sort"
	"strconv"
	"strings"
	"testing"

	"github.com/mark3labs/mcp-go/mcp"
	"github.com/stretchr/testify/require"
)

// Baseline classes.
const (
	argReadReal       = "real"               // the tool honours a key its closed schema omits
	argReadDeliberate = "deliberate"         // the read exists to refuse the key
	argReadOverApprox = "over-approximation" // name merge or another tool's branch of a shared helper
	argReadUndecided  = "undecided"          // the read is real; whether it is meant needs a maintainer decision (#2289)
)

// argReadBaselineRow is one undeclared read the scan raises today: the
// tool, the key, the function that reads it and its number of read sites.
type argReadBaselineRow struct {
	tool, key, reader string
	sites             int
	class, reason     string
}

// argReadBaseline lists every (tool, key, reader) the scan flags today, with
// the reader's number of read sites of the key. Rows are removed when the
// key is declared or the read goes away; a new row needs a reason a reviewer
// can check. argReadBaselineRows pins the row count: a change that adds or
// deletes rows moves it by as many.
var argReadBaseline = []argReadBaselineRow{
	{"api_impact", "scope", "resolveRepoFilter", 1, argReadReal, whyRepoFilter},
	{"api_impact", "workspace", "resolveRepoFilter", 1, argReadReal, whyRepoFilter},
	{"audit_health", "ref", "resolveScopeForRequest", 1, argReadReal, whyScopeRef},
	{"contracts", "scope", "contractRepoAllowForRequest", 1, argReadReal, "handleCheckContracts reads scope here only " +
		"when resolveScope left no repo allow-list (a saved scope as the sole selector is refused there or supplies " +
		"one first): a scope it drops, a git-diff scope word, still turns on the resolveRepoFilter call"},
	{"contracts", "scope", "resolveRepoFilter", 1, argReadReal, whyContractBridges},
	{"contracts", "scope", "resolveScopeForRequest", 1, argReadReal, whyCheckContracts},
	{"contracts", "workspace", "resolveRepoFilter", 1, argReadReal, whyContractBridges},
	{"contracts", "workspace", "resolveScopeForRequest", 1, argReadReal, whyCheckContracts},
	{"critique_review", "project", "resolveRepoFilter", 1, argReadReal, whyReviewPolicy},
	{"critique_review", "ref", "resolveRepoFilter", 1, argReadReal, whyReviewPolicy},
	{"critique_review", "workspace", "resolveRepoFilter", 1, argReadReal, whyReviewPolicy},
	{"detect_changes", "compact", "isCompact", 1, argReadReal, whyCompact},
	{"export_context", "delta_from", "handleSmartContext", 1, argReadReal, whyExportContext},
	{"export_context", "estimate", "handleSmartContext", 1, argReadReal, whyExportContext},
	{"export_context", "fidelity", "handleSmartContext", 1, argReadReal, whyExportContext},
	{"export_context", "if_none_match", "handleSmartContext", 1, argReadReal, whyExportContext},
	{"export_context", "path", "resolvePathFilter", 1, argReadReal, whyExportContext},
	{"export_context", "project", "resolveRepoFilter", 1, argReadReal, whyExportContext},
	{"export_context", "ref", "resolveRepoFilter", 1, argReadReal, whyExportContext},
	{"export_context", "repo", "resolveRepoFilter", 1, argReadReal, whyExportContext},
	{"export_context", "scope", "resolvePathFilter", 1, argReadReal, whyExportContext},
	{"export_context", "scope", "resolveRepoFilter", 1, argReadReal, whyExportContext},
	{"export_context", "workspace", "resolveRepoFilter", 1, argReadReal, whyExportContext},
	{"find_clones", "ref", "resolveScopeForRequest", 1, argReadReal, whyScopeRef},
	{"find_files", "ref", "resolveScopeForRequest", 1, argReadReal, whyScopeRef},
	{"find_implementations", "compact", "isCompact", 1, argReadReal, whyCompact},
	{"find_overrides", "compact", "isCompact", 1, argReadReal, whyCompact},
	{"get_call_chain", "operation", "viewFacadeOperation", 1, argReadOverApprox, whyFacadeOperation},
	{"get_callers", "operation", "viewFacadeOperation", 1, argReadOverApprox, whyFacadeOperation},
	{"get_cfg", "operation", "viewFacadeOperation", 1, argReadOverApprox, whyFacadeOperation},
	{"get_class_hierarchy", "compact", "isCompact", 1, argReadReal, whyCompact},
	{"get_communities", "ref", "resolveScopeForRequest", 1, argReadReal, whyScopeRef},
	{"get_communities", "ref", "scopeNarrowingRequested", 1, argReadReal, "in a bound session, workspaceScopeBlock " +
		"asks scopeNarrowingRequested whether ref was passed and then adds a note that the requested narrowing was " +
		"widened to the workspace"},
	{"get_editing_context", "operation", "viewFacadeOperation", 1, argReadOverApprox, whyFacadeOperation},
	{"get_editing_context", "options", "auditedProjectionReadRetry", 1, argReadUndecided, whyOptionsEnvelope},
	{"get_file_summary", "detail", "auditedProjectionReadRetry", 1, argReadOverApprox, whyOtherToolBranch},
	{"get_file_summary", "operation", "viewFacadeOperation", 1, argReadOverApprox, whyFacadeOperation},
	{"get_file_summary", "options", "auditedProjectionReadRetry", 1, argReadOverApprox, whyOtherToolBranch},
	{"get_processes", "ref", "resolveScopeForRequest", 1, argReadReal, whyScopeRef},
	{"get_recent_changes", "ref", "resolveScopeForRequest", 1, argReadReal, whyScopeRef},
	{"get_symbol", "operation", "viewFacadeOperation", 1, argReadOverApprox, whyFacadeOperation},
	{"get_symbol_source", "operation", "viewFacadeOperation", 1, argReadOverApprox, whyFacadeOperation},
	{"get_symbol_source", "options", "pendingSourceMiss", 1, argReadUndecided, whyOptionsEnvelope},
	{"get_symbol_source", "project", "resolveScopeForRequest", 1, argReadReal, whyPendingProjection},
	{"get_symbol_source", "ref", "resolveScopeForRequest", 1, argReadReal, whyPendingProjection},
	{"get_symbol_source", "repo", "resolveScopeForRequest", 1, argReadReal, whyPendingProjection},
	{"get_symbol_source", "scope", "resolveScopeForRequest", 1, argReadReal, whyPendingProjection},
	{"get_symbol_source", "workspace", "resolveScopeForRequest", 1, argReadReal, whyPendingProjection},
	{"graph_query", "compact", "isCompact", 1, argReadReal, "returnSubGraph honours compact"},
	{"graph_query", "project", "resolveRepoFilter", 1, argReadReal, whyRepoFilter},
	{"graph_query", "ref", "resolveRepoFilter", 1, argReadReal, whyRepoFilter},
	{"graph_query", "repo", "resolveRepoFilter", 1, argReadReal, whyRepoFilter},
	{"graph_query", "scope", "resolveRepoFilter", 1, argReadReal, whyRepoFilter},
	{"graph_query", "workspace", "resolveRepoFilter", 1, argReadReal, whyRepoFilter},
	{"list_repos", "repo", "handleListRepos", 1, argReadDeliberate, "read only to refuse it: list_repos returns an error when repo is passed with a non-null " +
		"value; repo: null is accepted"},
	{"post_review", "project", "resolveRepoFilter", 1, argReadReal, whyReviewPolicy},
	{"post_review", "ref", "resolveRepoFilter", 1, argReadReal, whyReviewPolicy},
	{"post_review", "workspace", "resolveRepoFilter", 1, argReadReal, whyReviewPolicy},
	{"read_file", "operation", "viewFacadeOperation", 1, argReadOverApprox, whyFacadeOperation},
	{"read_file", "project", "resolveScopeForRequest", 1, argReadReal, whyFileGrants},
	{"read_file", "ref", "resolveScopeForRequest", 1, argReadReal, whyFileGrants},
	{"read_file", "repo", "resolveScopeForRequest", 1, argReadReal, whyFileGrants},
	{"read_file", "scope", "fileGrants", 1, argReadReal, whyFileGrants},
	{"read_file", "scope", "resolveScopeForRequest", 1, argReadReal, whyFileGrants},
	{"read_file", "workspace", "resolveScopeForRequest", 1, argReadReal, whyFileGrants},
	{"rename_symbol", "compact", "isCompact", 1, argReadReal, whyCompact},
	{"review_pack", "project", "resolveRepoFilter", 1, argReadReal, whyReviewPolicy},
	{"review_pack", "ref", "resolveRepoFilter", 1, argReadReal, whyReviewPolicy},
	{"review_pack", "workspace", "resolveRepoFilter", 1, argReadReal, whyReviewPolicy},
	{"run_inspections", "ref", "resolveScopeForRequest", 1, argReadReal, whyScopeRef},
	{"search_ast", "scope", "resolveRepoFilter", 1, argReadReal, whyRepoFilter},
	{"search_ast", "workspace", "resolveRepoFilter", 1, argReadReal, whyRepoFilter},
	{"search_symbols", "file", "requestTargetsFile", 1, argReadReal, whyTargetsFileGrace},
	{"search_symbols", "operation", "capabilityToolName", 1, argReadOverApprox, whyFacadeOperation},
	{"search_symbols", "operation", "viewFacadeOperation", 1, argReadOverApprox, whyFacadeOperation},
	{"search_text", "file", "requestTargetsFile", 1, argReadOverApprox, whyTargetsFileInert},
	{"search_text", "operation", "capabilityToolName", 1, argReadOverApprox, whyFacadeOperation},
	{"search_text", "operation", "viewFacadeOperation", 1, argReadOverApprox, whyFacadeOperation},
	{"search_text", "ref", "resolveScopeForRequest", 1, argReadReal, whyScopeRef},
	{"smart_context", "ref", "resolveRepoFilter", 1, argReadReal, whyRepoFilter},
	{"smart_context", "workspace", "resolveRepoFilter", 1, argReadReal, whyRepoFilter},
	{"walk_graph", "compact", "isCompact", 1, argReadReal, whyCompact},
	{"winnow_symbols", "scope", "resolveRepoFilter", 1, argReadReal, whyRepoFilter},
	{"winnow_symbols", "workspace", "resolveRepoFilter", 1, argReadReal, whyRepoFilter},
	{"workspace_info", "repo", "handleWorkspaceInfo", 1, argReadDeliberate, "read only to refuse it: workspace_info returns an error when repo is passed with a " +
		"non-null value; repo: null is accepted"},
}

// Reasons shared by several baseline rows.
const (
	whyScopeRef        = "resolveScope -> resolveScopeForRequest honours ref; the tool declares repo but not ref"
	whyRepoFilter      = "the handler calls resolveRepoFilter, which honours repo / project / ref / workspace / scope"
	whyReviewPolicy    = "reviewAccessPolicy calls resolveRepoFilter unconditionally"
	whyCompact         = "isCompact honours compact on this tool's response path"
	whyContractBridges = "handleContractBridges filters by resolveRepoFilter"
	whyCheckContracts  = "handleCheckContracts calls resolveScope -> resolveScopeForRequest, which honours scope and workspace"
	whyExportContext   = "handleExportContext copies every argument into handleSmartContext's request, so " +
		"smart_context keys change its execution; the result is forwarded whole only with format json, the Markdown " +
		"briefing renders part of it"
	whyPendingProjection = "removedByPendingProjection resolves scope from this tool's request (pending-projection path only)"
	whyFileGrants        = "fileGrant -> fileGrants resolves scope from this request when file grants are configured"
	whyOptionsEnvelope   = "reads the facade options envelope (compress_bodies) on the legacy tool; whether that is tolerance or accident needs a maintainer decision (#2289)"
	whyOtherToolBranch   = "shared switch on the tool name; this tool's case returns before the read"
	whyTargetsFileGrace  = "the dispatch middleware (wrapToolHandlerMode -> requestViewPolicy -> requestAllowsGraceBaseFallback) " +
		"calls requestTargetsFile on every call: file present turns off the removal-grace base fallback for this grace-eligible " +
		"tool, so the call fails strict; the walk reaches it only through the requestViewPolicy type / method name merge"
	whyTargetsFileInert = "requestTargetsFile runs in the dispatch middleware on every call, but search_text is never " +
		"grace-eligible, so its answer changes nothing; sent alone, file is renamed to path by reconcileToolParams before the guard"
	whyFacadeOperation = "shared helper resolving a facade operation; on a non-facade tool name the lookup finds nothing whatever operation says"
)

// argReadSkippedDecls are function declarations whose reads the scan ignores,
// keyed "Receiver.name". The walk still passes through their merged name.
var argReadSkippedDecls = map[string]string{
	"queryLogger.record": "reached only through the name merge (its callers are the dispatch middleware); " +
		"its operation / kind reads sit behind isFacadeToolName, and a closed tool is never a facade name",
}

// argReadExemptKey reports whether every closed tool accepts key without
// declaring it: the guard's own exempt sets, and nothing else.
func argReadExemptKey(key string) bool {
	if _, ok := toolArgShapingKeys[key]; ok {
		return true
	}
	_, ok := requestFreshnessArgKeys[key]
	return ok
}

// argReadPassNothing are the builtins that take a map and neither read a key
// nor pass the map on: a call of one, unless a local or a package-level func
// or var of that name shadows it, is not an onward call.
var argReadPassNothing = map[string]bool{"len": true, "delete": true, "clear": true}

// argReadMethods are the mcp.CallToolRequest accessors that read one key.
var argReadMethods = map[string]bool{
	"GetString": true, "GetInt": true, "GetBool": true, "GetFloat": true,
	"GetStringSlice": true, "GetIntSlice": true, "GetFloatSlice": true, "GetBoolSlice": true,
	"RequireString": true, "RequireInt": true, "RequireBool": true, "RequireFloat": true,
	"RequireStringSlice": true, "RequireIntSlice": true, "RequireFloatSlice": true, "RequireBoolSlice": true,
}

type argReadSite struct{ key, pos string }

type argReadTool struct {
	name, pos   string
	handlerRefs map[string]bool
}

// argReadSrc is what an argument read takes its key from: the request
// (fromReq: a request value or its argument map) or a map parameter not
// known to hold the request's arguments. idx is the function parameter it
// comes from, -1 for a request the function builds itself.
type argReadSrc struct {
	fromReq bool
	idx     int
}

// argReadForwarder is one key parameter of a forwarding helper: the string
// parameter keyIdx is the key of a read on src. A helper with two key
// parameters has two.
type argReadForwarder struct {
	keyIdx int
	src    argReadSrc
}

// argReadDecl is one function declaration with its parameters, and the
// request values and argument maps it holds, by name: a local takes the role
// of its first assignment, shadowing and reassignment are not tracked.
type argReadDecl struct {
	fd       *ast.FuncDecl
	name     string
	params   map[string]int        // every named parameter, by index
	strIdx   map[string]int        // the string parameters
	requests map[string]int        // request values: the parameter they come from, or -1
	paramsOf map[string]int        // locals holding a request's Params (or a pointer to it), as requests
	maps     map[string]argReadSrc // a request's argument map, or a map parameter
}

type argReadScan struct {
	fset    *token.FileSet
	refs    map[string]map[string]bool
	reads   map[string][]argReadSite
	tools   map[string]*argReadTool
	skipped map[string]bool
	// blind-spot sites, file:line
	nonLiteral, onward []string
	// eligible counts the closed tools undeclared was given, walked those
	// whose handler the walk found
	eligible, walked int
	unresolved       []string
}

// argReadFlag is one undeclared key one reader reads for one closed tool:
// sites is the number of read sites in the reader, pos their positions.
type argReadFlag struct {
	tool, key, reader, pos, chain string
	depth, sites                  int
}

func (s *argReadScan) pos(n ast.Node) string {
	p := s.fset.Position(n.Pos())
	return fmt.Sprintf("%s:%d", filepath.Base(p.Filename), p.Line)
}

func argReadString(e ast.Expr) (string, bool) {
	lit, ok := e.(*ast.BasicLit)
	if !ok || lit.Kind != token.STRING {
		return "", false
	}
	v, err := strconv.Unquote(lit.Value)
	return v, err == nil
}

// argReadFold folds a string constant expression: a literal, a name lookup
// resolves, a concatenation of two, through parentheses.
func argReadFold(e ast.Expr, lookup func(name string) (string, bool)) (string, bool) {
	switch x := ast.Unparen(e).(type) {
	case *ast.BasicLit:
		return argReadString(x)
	case *ast.Ident:
		return lookup(x.Name)
	case *ast.BinaryExpr:
		if x.Op != token.ADD {
			return "", false
		}
		l, ok := argReadFold(x.X, lookup)
		if !ok {
			return "", false
		}
		r, ok := argReadFold(x.Y, lookup)
		return l + r, ok
	}
	return "", false
}

func argReadCallee(e ast.Expr) (string, bool) {
	switch f := e.(type) {
	case *ast.SelectorExpr:
		return f.Sel.Name, true
	case *ast.Ident:
		return f.Name, false
	}
	return "", false
}

func argReadIsStringType(e ast.Expr) bool {
	id, ok := e.(*ast.Ident)
	return ok && id.Name == "string"
}

func argReadIsMapType(e ast.Expr) bool {
	m, ok := e.(*ast.MapType)
	if !ok || !argReadIsStringType(m.Key) {
		return false
	}
	switch v := m.Value.(type) {
	case *ast.Ident:
		return v.Name == "any"
	case *ast.InterfaceType:
		return v.Methods == nil || len(v.Methods.List) == 0
	}
	return false
}

// argReadIsRequestType: mcp.CallToolRequest or a pointer to it.
func argReadIsRequestType(e ast.Expr) bool {
	if star, ok := e.(*ast.StarExpr); ok {
		e = star.X
	}
	sel, ok := e.(*ast.SelectorExpr)
	return ok && sel.Sel.Name == "CallToolRequest"
}

func argReadReceiver(fd *ast.FuncDecl) string {
	if fd.Recv == nil || len(fd.Recv.List) == 0 {
		return ""
	}
	t := fd.Recv.List[0].Type
	if star, ok := t.(*ast.StarExpr); ok {
		t = star.X
	}
	if id, ok := t.(*ast.Ident); ok {
		return id.Name
	}
	return ""
}

func newArgReadDecl(fd *ast.FuncDecl) *argReadDecl {
	d := &argReadDecl{fd: fd, name: fd.Name.Name, params: map[string]int{}, strIdx: map[string]int{},
		requests: map[string]int{}, paramsOf: map[string]int{}, maps: map[string]argReadSrc{}}
	idx := 0
	for _, field := range fd.Type.Params.List {
		count := max(len(field.Names), 1)
		for i := range count {
			if i < len(field.Names) {
				name := field.Names[i].Name
				d.params[name] = idx
				switch {
				case argReadIsStringType(field.Type):
					d.strIdx[name] = idx
				case argReadIsRequestType(field.Type):
					d.requests[name] = idx
				case argReadIsMapType(field.Type):
					d.maps[name] = argReadSrc{idx: idx}
				}
			}
			idx++
		}
	}
	// Locals, to a fixpoint: a request value assigned from a request value or
	// built as one, an argument map assigned from a request's.
	for changed := true; changed; {
		changed = false
		bind := func(lhs ast.Expr, rhs ast.Expr) {
			id, ok := lhs.(*ast.Ident)
			if !ok || id.Name == "_" {
				return
			}
			if _, param := d.params[id.Name]; param {
				return
			}
			if _, seen := d.requests[id.Name]; !seen {
				if o, ok := d.request(rhs); ok {
					d.requests[id.Name] = o
					changed = true
				}
			}
			if _, seen := d.paramsOf[id.Name]; !seen {
				if o, ok := d.requestParams(rhs); ok {
					d.paramsOf[id.Name] = o
					changed = true
				}
			}
			if _, seen := d.maps[id.Name]; !seen {
				if src, ok := d.reqMap(rhs); ok && src.fromReq {
					d.maps[id.Name] = src
					changed = true
				}
			}
		}
		ast.Inspect(fd.Body, func(n ast.Node) bool {
			switch x := n.(type) {
			case *ast.AssignStmt:
				for i, l := range x.Lhs {
					switch {
					case len(x.Rhs) == len(x.Lhs):
						bind(l, x.Rhs[i])
					case i == 0 && len(x.Rhs) == 1:
						bind(l, x.Rhs[0])
					}
				}
			case *ast.ValueSpec:
				for i, id := range x.Names {
					if i < len(x.Values) {
						bind(id, x.Values[i])
					} else if _, seen := d.requests[id.Name]; !seen && argReadIsRequestType(x.Type) {
						d.requests[id.Name] = -1
						changed = true
					}
				}
			case *ast.FuncLit:
				for _, field := range x.Type.Params.List {
					for _, id := range field.Names {
						if _, seen := d.requests[id.Name]; !seen && argReadIsRequestType(field.Type) {
							d.requests[id.Name] = -1
							changed = true
						}
					}
				}
			}
			return true
		})
	}
	return d
}

// request answers whether e is a request value of d, and the parameter it
// comes from (-1: built in d).
func (d *argReadDecl) request(e ast.Expr) (int, bool) {
	for {
		switch x := e.(type) {
		case *ast.ParenExpr:
			e = x.X
			continue
		case *ast.StarExpr:
			e = x.X
			continue
		case *ast.UnaryExpr:
			if x.Op == token.AND {
				e = x.X
				continue
			}
		case *ast.Ident:
			o, ok := d.requests[x.Name]
			return o, ok
		case *ast.CompositeLit:
			if argReadIsRequestType(x.Type) {
				return -1, true
			}
		}
		return 0, false
	}
}

// requestParams answers whether e is a request's Params of d, or a pointer
// to it: req.Params, or a local assigned from one, and the parameter the
// request comes from. Same function, syntactic: no further data flow.
func (d *argReadDecl) requestParams(e ast.Expr) (int, bool) {
	for {
		switch x := e.(type) {
		case *ast.ParenExpr:
			e = x.X
			continue
		case *ast.StarExpr:
			e = x.X
			continue
		case *ast.UnaryExpr:
			if x.Op == token.AND {
				e = x.X
				continue
			}
		case *ast.SelectorExpr:
			if x.Sel.Name == "Params" {
				return d.request(x.X)
			}
		case *ast.Ident:
			o, ok := d.paramsOf[x.Name]
			return o, ok
		}
		return 0, false
	}
}

// reqMap answers whether e is an argument map of d: a request's
// GetArguments(), GetRawArguments() or Params.Arguments (through parentheses
// and type assertions, the Params a local assigned from req.Params or a
// pointer to it), a local assigned from one, or a map parameter.
func (d *argReadDecl) reqMap(e ast.Expr) (argReadSrc, bool) {
	for {
		switch x := e.(type) {
		case *ast.ParenExpr:
			e = x.X
			continue
		case *ast.TypeAssertExpr:
			e = x.X
			continue
		case *ast.CallExpr:
			sel, ok := x.Fun.(*ast.SelectorExpr)
			if ok && len(x.Args) == 0 && (sel.Sel.Name == "GetArguments" || sel.Sel.Name == "GetRawArguments") {
				if o, ok := d.request(sel.X); ok {
					return argReadSrc{fromReq: true, idx: o}, true
				}
			}
		case *ast.SelectorExpr:
			if x.Sel.Name == "Arguments" {
				if o, ok := d.requestParams(x.X); ok {
					return argReadSrc{fromReq: true, idx: o}, true
				}
			}
		case *ast.Ident:
			src, ok := d.maps[x.Name]
			return src, ok
		}
		return argReadSrc{}, false
	}
}

// callSrc answers, in d's terms, the source a call of forwarder f reads its
// key from: the argument passed for f's request or map parameter.
func (d *argReadDecl) callSrc(call *ast.CallExpr, f argReadForwarder) (argReadSrc, bool) {
	if f.src.idx < 0 {
		return argReadSrc{fromReq: true, idx: -1}, true
	}
	if f.src.idx >= len(call.Args) {
		return argReadSrc{}, false
	}
	arg := call.Args[f.src.idx]
	if f.src.fromReq {
		o, ok := d.request(arg)
		return argReadSrc{fromReq: true, idx: o}, ok
	}
	return d.reqMap(arg)
}

// argReadWrites answers the index expressions body assigns to, increments
// or ranges into, parenthesised or not: args[k] = v writes the key, it does
// not read it.
func argReadWrites(body ast.Node) map[*ast.IndexExpr]bool {
	writes := map[*ast.IndexExpr]bool{}
	mark := func(e ast.Expr) {
		if ix, ok := ast.Unparen(e).(*ast.IndexExpr); ok {
			writes[ix] = true
		}
	}
	ast.Inspect(body, func(n ast.Node) bool {
		switch x := n.(type) {
		case *ast.AssignStmt:
			for _, l := range x.Lhs {
				mark(l)
			}
		case *ast.IncDecStmt:
			mark(x.X)
		case *ast.RangeStmt:
			if x.Tok == token.ASSIGN {
				for _, e := range []ast.Expr{x.Key, x.Value} {
					if e != nil {
						mark(e)
					}
				}
			}
		}
		return true
	})
	return writes
}

// argReadBinding is what a name means at one point of a body: a string
// constant, a string parameter of the function (param >= 0), or anything
// else that shadows an outer constant.
type argReadBinding struct {
	value   string
	isConst bool
	param   int
}

type argReadScope struct {
	parent *argReadScope
	names  map[string]argReadBinding
}

func (sc *argReadScope) lookup(name string) (argReadBinding, bool) {
	for at := sc; at != nil; at = at.parent {
		if b, ok := at.names[name]; ok {
			return b, true
		}
	}
	return argReadBinding{}, false
}

// key resolves a key expression in scope: a string constant expression
// (ok), or a string parameter of the function (param >= 0).
func (sc *argReadScope) key(e ast.Expr) (k string, ok bool, param int) {
	if id, isID := ast.Unparen(e).(*ast.Ident); isID {
		if b, found := sc.lookup(id.Name); found && !b.isConst {
			return "", false, b.param
		}
	}
	if v, ok := argReadFold(e, sc.constant); ok {
		return v, true, -1
	}
	return "", false, -1
}

// constant answers the value of a string constant name in scope.
func (sc *argReadScope) constant(name string) (string, bool) {
	b, found := sc.lookup(name)
	return b.value, found && b.isConst
}

func argReadOpensScope(n ast.Node) bool {
	switch n.(type) {
	case *ast.BlockStmt, *ast.IfStmt, *ast.ForStmt, *ast.RangeStmt, *ast.SwitchStmt, *ast.TypeSwitchStmt,
		*ast.SelectStmt, *ast.CaseClause, *ast.CommClause, *ast.FuncLit:
		return true
	}
	return false
}

// argReadSpec is one value spec of a declaration: its token and the values
// it takes, a constant group's implicit repetition filled in.
type argReadSpec struct {
	tok  token.Token
	vals []ast.Expr
}

// argReadDeclareSpec binds a value spec's names in sc: a constant with its
// folded value, anything else as a non-constant.
func argReadDeclareSpec(vs *ast.ValueSpec, spec argReadSpec, sc *argReadScope) {
	for i, id := range vs.Names {
		b := argReadBinding{param: -1}
		if spec.tok == token.CONST && i < len(spec.vals) {
			if v, ok := argReadFold(spec.vals[i], sc.constant); ok {
				b = argReadBinding{value: v, isConst: true, param: -1}
			}
		}
		sc.names[id.Name] = b
	}
}

// argReadDeclareNames binds each identifier among exprs in sc as a
// non-constant.
func argReadDeclareNames(sc *argReadScope, exprs ...ast.Expr) {
	for _, e := range exprs {
		if id, ok := e.(*ast.Ident); ok {
			sc.names[id.Name] = argReadBinding{param: -1}
		}
	}
}

// argReadWalk visits d's body as ast.Inspect does, with the lexical scope at
// each node: package constants, then d's parameters, then each block's own
// declarations, so a key constant resolves where it is used. A name enters
// scope where Go puts it: a := or a var / const spec after its own
// right-hand side, a range variable at the loop body, a function literal's
// parameters at its body.
func argReadWalk(d *argReadDecl, consts map[string]string, visit func(n ast.Node, sc *argReadScope) bool) {
	pkg := &argReadScope{names: make(map[string]argReadBinding, len(consts))}
	for name, v := range consts {
		pkg.names[name] = argReadBinding{value: v, isConst: true, param: -1}
	}
	sc := &argReadScope{parent: pkg, names: map[string]argReadBinding{}}
	for _, fl := range []*ast.FieldList{d.fd.Recv, d.fd.Type.Results} {
		if fl == nil {
			continue
		}
		for _, field := range fl.List {
			for _, id := range field.Names {
				sc.names[id.Name] = argReadBinding{param: -1}
			}
		}
	}
	for name, idx := range d.params {
		if _, str := d.strIdx[name]; str {
			sc.names[name] = argReadBinding{param: idx}
		} else {
			sc.names[name] = argReadBinding{param: -1}
		}
	}
	specs := map[*ast.ValueSpec]argReadSpec{}
	// leave binds what n declares, once its right-hand side was visited.
	leave := func(n ast.Node) {
		switch x := n.(type) {
		case *ast.AssignStmt:
			if x.Tok == token.DEFINE {
				argReadDeclareNames(sc, x.Lhs...)
			}
		case *ast.ValueSpec:
			if spec, ok := specs[x]; ok {
				argReadDeclareSpec(x, spec, sc)
			}
		}
	}
	var stack []ast.Node
	ast.Inspect(d.fd.Body, func(n ast.Node) bool {
		if n == nil {
			top := stack[len(stack)-1]
			stack = stack[:len(stack)-1]
			if argReadOpensScope(top) {
				sc = sc.parent
			}
			leave(top)
			return false
		}
		if body, ok := n.(*ast.BlockStmt); ok && len(stack) > 0 {
			if r, ok := stack[len(stack)-1].(*ast.RangeStmt); ok && r.Body == body && r.Tok == token.DEFINE {
				argReadDeclareNames(sc, r.Key, r.Value)
			}
		}
		opens := argReadOpensScope(n)
		if opens {
			sc = &argReadScope{parent: sc, names: map[string]argReadBinding{}}
		}
		switch x := n.(type) {
		case *ast.FuncLit:
			for _, fl := range []*ast.FieldList{x.Type.Params, x.Type.Results} {
				if fl == nil {
					continue
				}
				for _, field := range fl.List {
					for _, id := range field.Names {
						sc.names[id.Name] = argReadBinding{param: -1}
					}
				}
			}
		case *ast.GenDecl:
			var last []ast.Expr
			for _, spec := range x.Specs {
				vs, ok := spec.(*ast.ValueSpec)
				if !ok {
					continue
				}
				vals := vs.Values
				if x.Tok == token.CONST {
					if len(vals) == 0 {
						vals = last // implicit repetition
					} else {
						last = vals
					}
				}
				specs[vs] = argReadSpec{tok: x.Tok, vals: vals}
			}
		}
		if !visit(n, sc) {
			if opens {
				sc = sc.parent
			}
			leave(n)
			return false
		}
		stack = append(stack, n)
		return true
	})
}

// argReadPackageConsts answers the package's string constants: a constant
// expression folded over literals and other constants, with implicit
// repetition in a group.
func argReadPackageConsts(names []string, files map[string]*ast.File) map[string]string {
	consts := map[string]string{}
	lookup := func(name string) (string, bool) {
		v, ok := consts[name]
		return v, ok
	}
	for changed := true; changed; {
		changed = false
		for _, name := range names {
			for _, decl := range files[name].Decls {
				gd, ok := decl.(*ast.GenDecl)
				if !ok || gd.Tok != token.CONST {
					continue
				}
				var last []ast.Expr
				for _, spec := range gd.Specs {
					vs := spec.(*ast.ValueSpec)
					vals := vs.Values
					if len(vals) == 0 {
						vals = last
					} else {
						last = vals
					}
					for i, id := range vs.Names {
						if _, done := consts[id.Name]; done || i >= len(vals) {
							continue
						}
						if v, ok := argReadFold(vals[i], lookup); ok {
							consts[id.Name] = v
							changed = true
						}
					}
				}
			}
		}
	}
	return consts
}

// scanArgReads parses nothing: it reads files, keyed by name, and returns the
// package's reference graph, literal argument reads per function name and
// tool registrations.
func scanArgReads(fset *token.FileSet, files map[string]*ast.File) *argReadScan {
	s := &argReadScan{
		fset:    fset,
		refs:    packageRefs(files),
		reads:   map[string][]argReadSite{},
		tools:   map[string]*argReadTool{},
		skipped: map[string]bool{},
	}
	names := make([]string, 0, len(files))
	for name := range files {
		names = append(names, name)
	}
	sort.Strings(names)

	consts := argReadPackageConsts(names, files)
	// decls holds every declaration, for registrations; readers leaves out
	// the skipped ones before forwarder discovery, so a skipped declaration
	// neither reads nor teaches the scan a forwarder. pkgValues are the
	// package-level funcs and vars: one named like a builtin shadows it.
	var decls, readers []*argReadDecl
	pkgValues := map[string]bool{}
	for _, name := range names {
		for _, decl := range files[name].Decls {
			if gd, ok := decl.(*ast.GenDecl); ok && gd.Tok == token.VAR {
				for _, spec := range gd.Specs {
					for _, id := range spec.(*ast.ValueSpec).Names {
						pkgValues[id.Name] = true
					}
				}
			}
			fd, ok := decl.(*ast.FuncDecl)
			if ok && fd.Recv == nil {
				pkgValues[fd.Name.Name] = true
			}
			if !ok || fd.Body == nil {
				continue
			}
			d := newArgReadDecl(fd)
			decls = append(decls, d)
			if recv := argReadReceiver(fd); recv != "" {
				if _, skip := argReadSkippedDecls[recv+"."+d.name]; skip {
					s.skipped[recv+"."+d.name] = true
					continue
				}
			}
			readers = append(readers, d)
		}
	}

	// Forwarding helpers, to a fixpoint: every string parameter used as the
	// key of a read, directly or through another forwarder, with the request
	// or map parameter the read is on.
	fwd := map[string]map[argReadForwarder]bool{}
	for changed := true; changed; {
		changed = false
		for _, d := range readers {
			if len(d.strIdx) == 0 {
				continue
			}
			set := func(f argReadForwarder) {
				if fwd[d.name] == nil {
					fwd[d.name] = map[argReadForwarder]bool{}
				}
				if !fwd[d.name][f] {
					fwd[d.name][f] = true
					changed = true
				}
			}
			writes := argReadWrites(d.fd.Body)
			argReadWalk(d, consts, func(n ast.Node, sc *argReadScope) bool {
				switch x := n.(type) {
				case *ast.IndexExpr:
					if writes[x] {
						return true
					}
					if _, _, ki := sc.key(x.Index); ki >= 0 {
						if src, ok := d.reqMap(x.X); ok {
							set(argReadForwarder{keyIdx: ki, src: src})
						}
					}
				case *ast.CallExpr:
					name, isSel := argReadCallee(x.Fun)
					if isSel && argReadMethods[name] && len(x.Args) > 0 {
						if _, _, ki := sc.key(x.Args[0]); ki >= 0 {
							if o, ok := d.request(x.Fun.(*ast.SelectorExpr).X); ok {
								set(argReadForwarder{keyIdx: ki, src: argReadSrc{fromReq: true, idx: o}})
							}
						}
						return true
					}
					// A copy: a self-call (a recursive helper passing its keys
					// on, permuted or not) adds to the set it ranges over.
					for _, f := range slices.Collect(maps.Keys(fwd[name])) {
						if f.keyIdx >= len(x.Args) {
							continue
						}
						if _, _, ki := sc.key(x.Args[f.keyIdx]); ki >= 0 {
							if src, ok := d.callSrc(x, f); ok {
								set(argReadForwarder{keyIdx: ki, src: src})
							}
						}
					}
				}
				return true
			})
		}
	}

	for _, d := range readers {
		s.collectReads(d, consts, fwd, pkgValues)
	}
	for _, d := range decls {
		s.collectRegistrations(d, consts)
	}
	return s
}

func (s *argReadScan) collectReads(d *argReadDecl, consts map[string]string, fwd map[string]map[argReadForwarder]bool,
	pkgValues map[string]bool) {
	// Only a request's own argument map counts: a map parameter is not known
	// to hold the request's arguments (handleExportContext's include_* keys,
	// read through smartContextSections' args parameter, are missed so).
	isArgs := func(e ast.Expr) bool {
		src, ok := d.reqMap(e)
		return ok && src.fromReq
	}
	writes := argReadWrites(d.fd.Body)
	// read records a read of key expression e at n: a literal or constant
	// key is a site; a parameter key is a forwarder's own read, counted at
	// its callers; anything else is a non-literal blind spot.
	read := func(sc *argReadScope, e ast.Expr, n ast.Node) {
		k, ok, param := sc.key(e)
		switch {
		case ok:
			s.reads[d.name] = append(s.reads[d.name], argReadSite{key: k, pos: s.pos(n)})
		case param < 0:
			s.nonLiteral = append(s.nonLiteral, s.pos(n))
		}
	}
	argReadWalk(d, consts, func(n ast.Node, sc *argReadScope) bool {
		switch x := n.(type) {
		case *ast.RangeStmt:
			if isArgs(x.X) {
				s.nonLiteral = append(s.nonLiteral, s.pos(x))
			}
		case *ast.IndexExpr:
			if !writes[x] && isArgs(x.X) {
				read(sc, x.Index, x)
			}
		case *ast.CallExpr:
			name, isSel := argReadCallee(x.Fun)
			if isSel && argReadMethods[name] && len(x.Args) > 0 {
				if _, ok := d.request(x.Fun.(*ast.SelectorExpr).X); ok {
					read(sc, x.Args[0], x)
				}
				return true
			}
			if fs := fwd[name]; len(fs) > 0 {
				keyIdx := map[int]bool{}
				for f := range fs {
					if f.keyIdx < len(x.Args) {
						if src, ok := d.callSrc(x, f); ok && src.fromReq {
							keyIdx[f.keyIdx] = true
						}
					}
				}
				for _, ki := range slices.Sorted(maps.Keys(keyIdx)) {
					read(sc, x.Args[ki], x)
				}
				return true
			}
			if id, ok := ast.Unparen(x.Fun).(*ast.Ident); ok && argReadPassNothing[id.Name] && !pkgValues[id.Name] {
				if _, local := sc.lookup(id.Name); !local {
					return true
				}
			}
			if slices.ContainsFunc(x.Args, isArgs) {
				s.onward = append(s.onward, s.pos(x))
			}
		}
		return true
	})
}

func (s *argReadScan) collectRegistrations(d *argReadDecl, consts map[string]string) {
	vars := map[string]ast.Expr{}
	ast.Inspect(d.fd.Body, func(n ast.Node) bool {
		if as, ok := n.(*ast.AssignStmt); ok {
			for i, r := range as.Rhs {
				if i < len(as.Lhs) {
					if id, ok := as.Lhs[i].(*ast.Ident); ok {
						vars[id.Name] = r
					}
				}
			}
		}
		return true
	})
	ast.Inspect(d.fd.Body, func(n ast.Node) bool {
		call, ok := n.(*ast.CallExpr)
		if !ok || len(call.Args) != 2 {
			return true
		}
		reg, ok := call.Fun.(*ast.SelectorExpr)
		if !ok || (reg.Sel.Name != "addTool" && reg.Sel.Name != "addControlTool") {
			return true
		}
		newTool, _ := call.Args[0].(*ast.CallExpr)
		if id, ok := call.Args[0].(*ast.Ident); ok {
			newTool, _ = vars[id.Name].(*ast.CallExpr)
		}
		var name string
		if newTool != nil && len(newTool.Args) > 0 {
			if v, ok := argReadString(newTool.Args[0]); ok {
				name = v
			} else if id, ok := newTool.Args[0].(*ast.Ident); ok {
				name = consts[id.Name]
			}
		}
		if name == "" {
			s.unresolved = append(s.unresolved, s.pos(call)+": the tool name is neither a literal nor a package const")
			return true
		}
		// The walk starts from the declared function or method the handler
		// names, so the handler must be a plain function or method value: a
		// function literal, a call (a factory whose key argument sits in the
		// registration, outside the walk, or a conversion), an index or a
		// computed receiver would leave reads unattributed.
		if form := argReadHandlerForm(call.Args[1]); form != "" {
			s.unresolved = append(s.unresolved, s.pos(call)+" "+name+": the handler is "+form+
				", not a function or method value")
			return true
		}
		refs := map[string]bool{}
		ast.Inspect(call.Args[1], func(n ast.Node) bool {
			if id, ok := n.(*ast.Ident); ok {
				refs[id.Name] = true
			}
			return true
		})
		declared := false
		for ref := range refs {
			if _, ok := s.refs[ref]; ok && !strings.HasPrefix(ref, "tool:") {
				declared = true
			}
		}
		switch {
		case !declared:
			s.unresolved = append(s.unresolved, s.pos(call)+" "+name+": the handler names no function declared in the package")
			return true
		}
		t := s.tools[name]
		if t == nil {
			t = &argReadTool{name: name, pos: s.pos(call), handlerRefs: map[string]bool{}}
			s.tools[name] = t
		}
		for ref := range refs {
			t.handlerRefs[ref] = true
		}
		return true
	})
}

// argReadHandlerForm answers "" for a plain function or method value (a
// name, or a selector on names, parenthesised or not), else the form the
// handler expression takes.
func argReadHandlerForm(e ast.Expr) string {
	switch x := ast.Unparen(e).(type) {
	case *ast.Ident:
		return ""
	case *ast.SelectorExpr:
		if argReadHandlerForm(x.X) == "" {
			return ""
		}
		return "a method value on a computed receiver"
	case *ast.FuncLit:
		return "a function literal"
	case *ast.CallExpr:
		return "a call (a handler factory or a conversion)"
	case *ast.IndexExpr, *ast.IndexListExpr:
		return "an index expression"
	default:
		return fmt.Sprintf("a %T", x)
	}
}

// reach walks the name-merged graph breadth-first from a handler
// expression, neighbours in sorted order: depth 0 is a function the handler
// expression names, depth d+1 a declared name in a depth-d body.
func (s *argReadScan) reach(t *argReadTool) (map[string]int, map[string]string) {
	depth, parent := map[string]int{}, map[string]string{}
	var queue []string
	push := func(refs map[string]bool, from string, d int) {
		names := make([]string, 0, len(refs))
		for name := range refs {
			names = append(names, name)
		}
		sort.Strings(names)
		for _, name := range names {
			if _, declared := s.refs[name]; !declared || strings.HasPrefix(name, "tool:") {
				continue
			}
			if _, seen := depth[name]; seen {
				continue
			}
			depth[name], parent[name] = d, from
			queue = append(queue, name)
		}
	}
	push(t.handlerRefs, "", 0)
	for len(queue) > 0 {
		cur := queue[0]
		queue = queue[1:]
		push(s.refs[cur], cur, depth[cur]+1)
	}
	return depth, parent
}

// undeclared returns every (tool, key, reader) where a closed tool reaches a
// function that reads a key the tool does not declare, with the number of
// read sites and the chain, sorted by tool, key, depth and reader. schema
// answers a tool's declared keys and whether it is closed; a tool it does
// not know is skipped.
func (s *argReadScan) undeclared(schema func(tool string) (map[string]struct{}, bool)) []argReadFlag {
	tools := make([]string, 0, len(s.tools))
	for name := range s.tools {
		tools = append(tools, name)
	}
	sort.Strings(tools)
	var out []argReadFlag
	for _, name := range tools {
		declared, closed := schema(name)
		if !closed {
			continue
		}
		s.eligible++
		depth, parent := s.reach(s.tools[name])
		if len(depth) > 0 {
			s.walked++
		}
		var flags []argReadFlag
		for fn, d := range depth {
			sites := map[string][]string{}
			for _, site := range s.reads[fn] {
				if _, ok := declared[site.key]; ok || argReadExemptKey(site.key) {
					continue
				}
				sites[site.key] = append(sites[site.key], site.pos)
			}
			if len(sites) == 0 {
				continue
			}
			chain := []string{}
			for at := fn; at != ""; at = parent[at] {
				chain = append([]string{at}, chain...)
			}
			for key, pos := range sites {
				flags = append(flags, argReadFlag{tool: name, key: key, reader: fn, depth: d, sites: len(pos),
					pos: strings.Join(pos, ", "), chain: "tool:" + name + " -> " + strings.Join(chain, " -> ")})
			}
		}
		sort.Slice(flags, func(i, j int) bool {
			a, b := flags[i], flags[j]
			if a.key != b.key {
				return a.key < b.key
			}
			if a.depth != b.depth {
				return a.depth < b.depth
			}
			return a.reader < b.reader
		})
		out = append(out, flags...)
	}
	return out
}

// argReadRuntimeSchemas answers every registered tool, with its declared
// keys when closed and nil when open, as the guard sees them: the full test
// server under GORTEX_TOOLS=full plus the optional subsystems NewServer
// registers only when their dependencies are wired, in hide mode, where the
// session filter is not applied, plus tools_search from a lazy server.
func argReadRuntimeSchemas(t *testing.T) map[string]map[string]struct{} {
	t.Helper()
	t.Setenv("GORTEX_LAZY_TOOLS", "0")
	t.Setenv("GORTEX_TOOLS", "full")
	t.Setenv("GORTEX_TOOLS_MODE", "hide")
	srv := newFullTestServer(t)
	srv.registerMultiRepoTools()     // NewServer: only with a multi-indexer or config manager
	srv.registerCheckoutAdminTools() // same condition
	srv.registerOverlayTools()       // SetOverlayManager, with the overlay branch tools
	srv.registerProxyTools()         // SetRemoteOverrideSink
	out := map[string]map[string]struct{}{}
	for name, st := range srv.mcpServer.ListTools() {
		keys, _ := toolArgGuardKeys(st.Tool)
		out[name] = keys
	}
	// tools_search is registered only when the lazy registry is enabled,
	// which also defers other tools out of ListTools: take it alone from a
	// lazy server.
	t.Setenv("GORTEX_LAZY_TOOLS", "1")
	lazy := newFullTestServer(t)
	st := lazy.mcpServer.GetTool(LazyToolsSearchName)
	require.NotNil(t, st, "%s is not registered on a lazy server", LazyToolsSearchName)
	keys, _ := toolArgGuardKeys(st.Tool)
	require.NotNil(t, keys, "%s is not closed", LazyToolsSearchName)
	out[LazyToolsSearchName] = keys
	return out
}

func parsePackageForArgReads(t *testing.T) (*token.FileSet, map[string]*ast.File) {
	t.Helper()
	paths, err := filepath.Glob("*.go")
	require.NoError(t, err)
	fset := token.NewFileSet()
	files := make(map[string]*ast.File)
	for _, path := range paths {
		if strings.HasSuffix(path, "_test.go") {
			continue
		}
		file, err := parser.ParseFile(fset, path, nil, parser.SkipObjectResolution)
		require.NoError(t, err)
		files[path] = file
	}
	dir, _ := filepath.Abs(".")
	require.NotEmpty(t, files, "no non-test .go files in %s: run this test from internal/mcp, as go test does", dir)
	for path, file := range files {
		require.Equal(t, "mcp", file.Name.Name, "%s in %s is not in package mcp: run this test from internal/mcp, "+
			"as go test does", path, dir)
	}
	return fset, files
}

// Bounds on what the scan cannot check and on the baseline. The two
// blind-spot counters have ceilings set to today's values: a count may fall
// below its ceiling (an unrelated change can drop a site), and goes above it
// only with the constant raised in a reviewed edit. The row count is pinned
// exactly, so growing the baseline is a visible edit of argReadBaselineRows.
// The walk must cover at least argReadMinScanned closed tools.
const (
	// argReadMaxNonLiteral caps the read sites whose key the scan cannot fold
	// to a constant (a computed key) and the ranges over a request map.
	argReadMaxNonLiteral = 13
	// argReadMaxOnward caps the residual onward calls: calls passing the
	// request map, or an alias of it the scan recognises, as an argument, less
	// those excluded by the callee's name (the builtin len, delete or clear;
	// x.M(...) with M a key accessor's name; a forwarding helper's name): the
	// callee's reads are not attributed to the tool.
	argReadMaxOnward = 44
	// argReadBaselineRows is len(argReadBaseline), pinned.
	argReadBaselineRows = 85
	// argReadMinScanned is the fewest closed tools the walk may cover.
	argReadMinScanned = 150
)

// argReadCeilingProblems answers one problem per count off its bound:
// nonLiteral and onward are the scan's blind-spot sites, rows is
// len(argReadBaseline), eligible the closed tools the walk was given and
// walked those whose handler it found.
func argReadCeilingProblems(nonLiteral, onward []string, rows, eligible, walked int) []string {
	// siteList prints sites sorted by file, then by line as a number.
	siteList := func(sites []string) string {
		split := func(site string) (string, int) {
			file, at, _ := strings.CutLast(site, ":")
			line, _ := strconv.Atoi(at)
			return file, line
		}
		sorted := slices.Clone(sites)
		slices.SortFunc(sorted, func(a, b string) int {
			fa, la := split(a)
			fb, lb := split(b)
			return cmp.Or(strings.Compare(fa, fb), cmp.Compare(la, lb))
		})
		return "\n      " + strings.Join(sorted, "\n      ")
	}
	var problems []string
	if len(nonLiteral) > argReadMaxNonLiteral {
		problems = append(problems, fmt.Sprintf("%d non-literal key reads, above the ceiling argReadMaxNonLiteral = %d: "+
			"the scan cannot tell which key they read. A computed key: use a literal or a string constant of this "+
			"package, which the scan folds (a conversion such as string(k) is not folded, nor otherpkg.Key). A range "+
			"over the request map: read the keys it needs by name. Or raise argReadMaxNonLiteral in a reviewed edit. "+
			"Sites:%s", len(nonLiteral), argReadMaxNonLiteral, siteList(nonLiteral)))
	}
	if len(onward) > argReadMaxOnward {
		problems = append(problems, fmt.Sprintf("%d residual onward calls, above the ceiling argReadMaxOnward = %d: "+
			"calls passing the request map (or an alias of it the scan recognises) as an argument, less those excluded "+
			"by the callee's name (the builtin len, delete or clear; x.M(...) with M a key accessor's name; a forwarding "+
			"helper's name); the callee's reads are not attributed to the tool. Extract the values the callee needs and "+
			"pass those instead of the map, or raise argReadMaxOnward in a reviewed edit. Sites:%s", len(onward),
			argReadMaxOnward, siteList(onward)))
	}
	switch {
	case rows > argReadBaselineRows:
		problems = append(problems, fmt.Sprintf("argReadBaseline has %d rows, argReadBaselineRows pins %d: a new row "+
			"needs argReadBaselineRows raised in the same, reviewed change", rows, argReadBaselineRows))
	case rows < argReadBaselineRows:
		problems = append(problems, fmt.Sprintf("argReadBaseline shrank to %d rows: lower argReadBaselineRows to %d",
			rows, rows))
	}
	switch {
	case walked >= argReadMinScanned:
	case eligible < argReadMinScanned:
		problems = append(problems, fmt.Sprintf("%d closed tools eligible, below the floor argReadMinScanned = %d: "+
			"if fewer closed tools are meant, lower it in a reviewed edit", eligible, argReadMinScanned))
	default:
		problems = append(problems, fmt.Sprintf("%d closed tools are eligible, but the walk found the handlers of "+
			"only %d, below the floor argReadMinScanned = %d: the walk lost handlers. Find the handler form it no "+
			"longer resolves", eligible, walked, argReadMinScanned))
	}
	return problems
}

// argReadChainCap is how many call chains one diagnostic block prints; the
// rest are counted.
const argReadChainCap = 8

// argReadProblems compares the scan's flags with the baseline row by row,
// (tool, key, reader) and the number of read sites, and words each
// disagreement once per (key, reader), so a read in a helper many tools
// share is one block naming the tools, not one block per tool.
func argReadProblems(flags []argReadFlag, rows []argReadBaselineRow, tools map[string]*argReadTool) []string {
	type rowKey struct{ tool, key, reader string }
	got := map[rowKey]argReadFlag{}
	for _, f := range flags {
		got[rowKey{f.tool, f.key, f.reader}] = f
	}
	want := map[rowKey]argReadBaselineRow{}
	byPair := map[[2]string][]argReadBaselineRow{}
	for _, row := range rows {
		want[rowKey{row.tool, row.key, row.reader}] = row
		byPair[[2]string{row.tool, row.key}] = append(byPair[[2]string{row.tool, row.key}], row)
	}
	type group struct {
		flags []argReadFlag
		old   int
		rows  []argReadBaselineRow
	}
	groups := map[string]*group{}
	var order []string
	add := func(id string) *group {
		g := groups[id]
		if g == nil {
			g = &group{}
			groups[id] = g
			order = append(order, id)
		}
		return g
	}
	for _, f := range flags {
		row, ok := want[rowKey{f.tool, f.key, f.reader}]
		switch {
		case !ok:
			g := add(fmt.Sprintf("new\x00%s\x00%s\x00%d", f.key, f.reader, f.sites))
			g.flags = append(g.flags, f)
		case row.sites != f.sites:
			g := add(fmt.Sprintf("sites\x00%s\x00%s\x00%d\x00%d", f.key, f.reader, row.sites, f.sites))
			g.flags, g.old = append(g.flags, f), row.sites
		}
	}
	for _, row := range rows {
		if _, ok := got[rowKey{row.tool, row.key, row.reader}]; !ok {
			g := add(fmt.Sprintf("stale\x00%s\x00%s", row.key, row.reader))
			g.rows = append(g.rows, row)
		}
	}
	toolList := func(names []string) string {
		parts := make([]string, len(names))
		for i, name := range names {
			parts[i] = name
			if t := tools[name]; t != nil {
				parts[i] += " (" + t.pos + ")"
			}
		}
		return strings.Join(parts, ", ")
	}
	// chains writes one call chain per tool, argReadChainCap at most.
	chains := func(b *strings.Builder, flags []argReadFlag) {
		b.WriteString("    chains:\n")
		for i, f := range flags {
			if i == argReadChainCap {
				fmt.Fprintf(b, "      ... %d more chain(s), one per tool listed above\n", len(flags)-i)
				break
			}
			fmt.Fprintf(b, "      %s\n", f.chain)
		}
	}
	var problems []string
	for _, id := range order {
		g := groups[id]
		switch {
		case strings.HasPrefix(id, "new\x00"):
			f := g.flags[0]
			names := make([]string, len(g.flags))
			for i, gf := range g.flags {
				names[i] = gf.tool
			}
			var b strings.Builder
			fmt.Fprintf(&b, "undeclared key %q read in %s, %d site(s) at %s, on %d closed tool(s): %s\n",
				f.key, f.reader, f.sites, f.pos, len(names), toolList(names))
			chains(&b, g.flags)
			for _, gf := range g.flags {
				for _, row := range byPair[[2]string{gf.tool, gf.key}] {
					fmt.Fprintf(&b, "    %s/%s is baselined with reader %s as %s: %s is a new reader; read it and give "+
						"its row its own class and reason\n", gf.tool, gf.key, row.reader, row.class, gf.reader)
				}
			}
			b.WriteString("    a closed tool's guard refuses an undeclared key in reject mode and calls it ignored in warn " +
				"mode, so a read the handler honours is wrong either way. Ways out:\n")
			fmt.Fprintf(&b, "    - declare %q in the tool's schema; or\n", f.key)
			b.WriteString("    - add a row per tool to argReadBaseline with a reason a reviewer can check; the class is " +
				"real (honoured), deliberate (read only to refuse it), over-approximation (reached only through a " +
				"same-name merge or another tool's branch of a shared helper) or undecided (needs a maintainer decision, " +
				"#2289); the same change raises argReadBaselineRows by the rows it adds:\n")
			for i, gf := range g.flags {
				if i == 8 {
					fmt.Fprintf(&b, "      ... %d more tool(s), the same row with their names\n", len(g.flags)-i)
					break
				}
				fmt.Fprintf(&b, "      {%q, %q, %q, %d, <class>, <reason>},\n", gf.tool, gf.key, gf.reader, gf.sites)
			}
			b.WriteString("    - a key every closed tool accepts belongs in the guard's exempt sets (toolArgShapingKeys, " +
				"requestFreshnessArgKeys in arg_schema_guard.go), not in a row per tool; a reader the walk reaches only " +
				"through a same-name merge on every tool may belong in argReadSkippedDecls, with its reason")
			problems = append(problems, b.String())
		case strings.HasPrefix(id, "sites\x00"):
			f := g.flags[0]
			names := make([]string, len(g.flags))
			for i, gf := range g.flags {
				names[i] = gf.tool
			}
			var b strings.Builder
			fmt.Fprintf(&b, "key %q in %s: the baseline counts %d read site(s), the scan finds %d at %s, on %d closed "+
				"tool(s): %s\n", f.key, f.reader, g.old, f.sites, f.pos, len(names), toolList(names))
			chains(&b, g.flags)
			b.WriteString("    a site was added or removed. Ways out:\n")
			fmt.Fprintf(&b, "    - declare %q in each tool's schema, delete its rows and lower argReadBaselineRows by as many; or\n", f.key)
			fmt.Fprintf(&b, "    - read each site, re-check the rows' class and reason against them, then set the count to %d",
				f.sites)
			problems = append(problems, b.String())
		default:
			row := g.rows[0]
			names := make([]string, len(g.rows))
			for i, r := range g.rows {
				names[i] = r.tool
			}
			problems = append(problems, fmt.Sprintf(
				"stale baseline rows: the scan no longer finds %s reading undeclared key %q on %d tool(s): %s\n"+
					"    (declared now, the read gone, or moved to another reader): delete the rows and lower "+
					"argReadBaselineRows by as many",
				row.reader, row.key, len(names), toolList(names)))
		}
	}
	sort.Strings(problems)
	return problems
}

func TestClosedToolsReadOnlyDeclaredArgs(t *testing.T) {
	t.Run("control", testArgReadControl)

	fset, files := parsePackageForArgReads(t)
	scan := scanArgReads(fset, files)
	require.Empty(t, scan.unresolved, "registrations the scan cannot attribute to a handler it can walk: name the "+
		"tool with a literal or a package const, and pass a declared function or method value as the handler")
	for decl := range argReadSkippedDecls {
		require.True(t, scan.skipped[decl], "argReadSkippedDecls names %s, which no longer exists: remove the entry", decl)
	}
	t.Logf("blind spots: %d non-literal key reads, %d residual onward calls", len(scan.nonLiteral), len(scan.onward))

	runtime := argReadRuntimeSchemas(t)

	// Population: every static registration must be on the runtime surface,
	// and every closed runtime tool must have a registration to walk from.
	var missing, open, unwalked []string
	for name, tool := range scan.tools {
		keys, ok := runtime[name]
		switch {
		case !ok:
			missing = append(missing, name+" ("+tool.pos+")")
		case keys == nil && !isFacadeToolName(name):
			open = append(open, name+" ("+tool.pos+")")
		}
	}
	for name, keys := range runtime {
		if _, ok := scan.tools[name]; !ok && keys != nil {
			unwalked = append(unwalked, name)
		}
	}
	sort.Strings(missing)
	sort.Strings(open)
	sort.Strings(unwalked)
	require.Empty(t, missing, "statically registered tools absent from the runtime surface: "+
		"register their subsystem in argReadRuntimeSchemas")
	require.Empty(t, open, "statically registered tools whose runtime schema is open although they are not facade "+
		"names: the guard checks only closed schemas, so their reads go unchecked and this lint skips them; close "+
		"the schema")
	require.Empty(t, unwalked, "closed runtime tools with no addTool/addControlTool site the scan can walk from")

	seen := map[[3]string]bool{}
	for _, row := range argReadBaseline {
		k := [3]string{row.tool, row.key, row.reader}
		require.False(t, seen[k], "argReadBaseline lists %s/%s by %s twice", row.tool, row.key, row.reader)
		seen[k] = true
		switch row.class {
		case argReadReal, argReadDeliberate, argReadOverApprox, argReadUndecided:
		default:
			t.Errorf("argReadBaseline %s/%s: class %q is not one of real, deliberate, over-approximation, undecided",
				row.tool, row.key, row.class)
		}
		require.Positive(t, row.sites, "argReadBaseline %s/%s by %s: sites counts the reader's read sites",
			row.tool, row.key, row.reader)
		require.NotEmpty(t, row.reason, "argReadBaseline %s/%s needs a reason", row.tool, row.key)
	}

	flags := scan.undeclared(func(tool string) (map[string]struct{}, bool) {
		keys := runtime[tool]
		return keys, keys != nil
	})
	t.Logf("walk: %d closed tools eligible, %d walked", scan.eligible, scan.walked)
	if bounds := argReadCeilingProblems(scan.nonLiteral, scan.onward, len(argReadBaseline), scan.eligible,
		scan.walked); len(bounds) > 0 {
		t.Errorf("%d count(s) off their bound:\n  %s", len(bounds), strings.Join(bounds, "\n  "))
	}
	if problems := argReadProblems(flags, argReadBaseline, scan.tools); len(problems) > 0 {
		t.Errorf("%d disagreement(s) between the closed-tool argument reads and argReadBaseline:\n  %s",
			len(problems), strings.Join(problems, "\n  "))
	}
	counts := map[string]int{}
	pairs := map[[2]string]bool{}
	for _, row := range argReadBaseline {
		counts[row.class]++
		pairs[[2]string{row.tool, row.key}] = true
	}
	t.Logf("flags=%d baseline=%d pairs=%d real=%d deliberate=%d over-approximation=%d undecided=%d", len(flags),
		len(argReadBaseline), len(pairs), counts[argReadReal], counts[argReadDeliberate], counts[argReadOverApprox],
		counts[argReadUndecided])
}

// argReadControlFlags scans src as the whole package and answers its flags
// as "tool/key@depth by reader xSites", with each flag's chain. schemas
// names the closed tools and their declared keys; any other tool is open.
func argReadControlFlags(t *testing.T, src string, schemas map[string][]string) (*argReadScan, []string, map[string]string) {
	t.Helper()
	fset := token.NewFileSet()
	file, err := parser.ParseFile(fset, "fixture.go", src, parser.SkipObjectResolution)
	require.NoError(t, err)
	scan := scanArgReads(fset, map[string]*ast.File{"fixture.go": file})
	var flags []string
	chains := map[string]string{}
	for _, f := range scan.undeclared(func(tool string) (map[string]struct{}, bool) {
		declared, ok := schemas[tool]
		if !ok {
			return nil, false
		}
		keys := map[string]struct{}{}
		for _, k := range declared {
			keys[k] = struct{}{}
		}
		return keys, true
	}) {
		line := fmt.Sprintf("%s/%s@%d by %s x%d", f.tool, f.key, f.depth, f.reader, f.sites)
		flags = append(flags, line)
		chains[line] = f.chain
	}
	return scan, flags, chains
}

// testArgReadControl proves on every run that the scanner, the comparator and
// the bounds can fail.
func testArgReadControl(t *testing.T) {
	t.Run("deep", func(t *testing.T) {
		// An undeclared key read two calls below the handler is flagged; the
		// twin that declares it, a write, a payload map and an exempt key are not.
		scan, flags, chains := argReadControlFlags(t, argReadFixtureDeep, map[string][]string{
			"fx_deep":  {"path"},
			"fx_clean": {"path", "secret"},
			"fx_const": {"path"},
			"fx_a":     {"path", "n"},
			"fx_b":     {"path", "n"},
		})
		require.Empty(t, scan.unresolved)
		require.Equal(t, []string{
			"fx_a/extra@0 by handleFxShared x1",
			"fx_b/extra@0 by handleFxShared x1",
			"fx_const/fwd@0 by handleFxMap x1",
			"fx_const/hidden@0 by handleFxMap x1",
			"fx_deep/secret@2 by fxStep2 x1",
		}, flags)
		require.Equal(t, "tool:fx_deep -> handleFxDeep -> fxStep1 -> fxStep2", chains["fx_deep/secret@2 by fxStep2 x1"])
		require.True(t, scan.skipped["queryLogger.record"], "the fixture's skipped declaration was not seen")
	})

	t.Run("inline_handler", func(t *testing.T) {
		// A handler the walk cannot start from is unresolved, which fails the
		// lint, rather than silently unscanned.
		// The handler must be a plain function or method value: a factory call
		// (whose key literal sits in the registration, outside the walk), a
		// conversion, an index or a method value on a computed receiver is
		// unresolved too, parenthesised or not; a parenthesised method value is
		// walked.
		schemas := map[string][]string{}
		for _, tool := range []string{"fx_inline", "fx_value", "fx_named", "fx_factory", "fx_conv", "fx_index",
			"fx_paren_call", "fx_computed", "fx_paren_value"} {
			schemas[tool] = []string{"path"}
		}
		scan, flags, _ := argReadControlFlags(t, argReadFixtureInline, schemas)
		const notValue = ", not a function or method value"
		require.Equal(t, []string{
			"fixture.go:4 fx_inline: the handler is a function literal" + notValue,
			"fixture.go:7 fx_value: the handler names no function declared in the package",
			"fixture.go:9 fx_factory: the handler is a call (a handler factory or a conversion)" + notValue,
			"fixture.go:10 fx_conv: the handler is a call (a handler factory or a conversion)" + notValue,
			"fixture.go:11 fx_index: the handler is an index expression" + notValue,
			"fixture.go:12 fx_paren_call: the handler is a call (a handler factory or a conversion)" + notValue,
			"fixture.go:13 fx_computed: the handler is a method value on a computed receiver" + notValue,
		}, scan.unresolved)
		require.Equal(t, []string{
			"fx_named/fx_named_key@0 by handleFxNamed x1",
			"fx_paren_value/fx_named_key@0 by handleFxNamed x1",
		}, flags)
	})

	t.Run("local_const", func(t *testing.T) {
		// Constant keys resolve in lexical scope: a function-local const is a
		// literal key, an inner const shadows an outer one, and a local
		// variable shadowing a package const is not a literal key.
		scan, flags, _ := argReadControlFlags(t, argReadFixtureScope, map[string][]string{"fx_scope": {"path"}})
		require.Equal(t, []string{
			"fx_scope/fx_inner@0 by handleFxScope x1",
			"fx_scope/fx_local@0 by handleFxScope x2",
			"fx_scope/fx_pkg@0 by handleFxScope x1",
		}, flags)
		require.Len(t, scan.nonLiteral, 1, "the shadowed package const is the one non-literal key")
	})

	t.Run("forwarders", func(t *testing.T) {
		// Every key parameter of a forwarding helper is tracked, on the request
		// (by value or pointer) or on a map parameter, also through a helper
		// that forwards to another, declared before or after it (discovery
		// runs to a fixpoint). A local assigned from req.Params, or a pointer
		// to it, holds the request's Arguments.
		_, flags, _ := argReadControlFlags(t, argReadFixtureForwarders, map[string][]string{"fx_two": {"path"}})
		require.Equal(t, []string{
			"fx_two/fx_assert@0 by handleFxTwo x1",
			"fx_two/fx_early@0 by handleFxTwo x1",
			"fx_two/fx_map_second@0 by handleFxTwo x1",
			"fx_two/fx_outer@0 by handleFxTwo x1",
			"fx_two/fx_params@0 by handleFxTwo x1",
			"fx_two/fx_params_ptr@0 by handleFxTwo x1",
			"fx_two/fx_ptr@0 by handleFxTwo x1",
			"fx_two/fx_second@0 by handleFxTwo x1",
		}, flags)
	})

	t.Run("receiver", func(t *testing.T) {
		// An accessor counts only on a request value: a parameter or local of
		// the request type, or one derived from it. A config object's GetString
		// and a field's GetBool are not argument reads.
		_, flags, _ := argReadControlFlags(t, argReadFixtureReceiver, map[string][]string{"fx_recv": {"path"}})
		require.Equal(t, []string{
			"fx_recv/fx_built@0 by handleFxRecv x1",
			"fx_recv/fx_derived@0 by handleFxRecv x1",
			"fx_recv/fx_ptr@0 by handleFxRecv x1",
			"fx_recv/fx_var@0 by handleFxRecv x1",
		}, flags)
	})

	t.Run("readers", func(t *testing.T) {
		// Every reader of a key is its own flag, with its number of read sites,
		// so a second reader or a second site of a baselined key is news.
		_, flags, _ := argReadControlFlags(t, argReadFixtureReaders, map[string][]string{"fx_multi": {"path"}})
		require.Equal(t, []string{
			"fx_multi/fx_k@0 by handleFxMulti x2",
			"fx_multi/fx_k@1 by fxMultiStep x1",
		}, flags)
	})

	t.Run("write_helper", func(t *testing.T) {
		// A helper that only writes args[key] is not a reader; one that writes
		// and reads is.
		_, flags, _ := argReadControlFlags(t, argReadFixtureWrite, map[string][]string{"fx_write": {"path"}})
		require.Equal(t, []string{"fx_write/fx_read@0 by handleFxWrite x1"}, flags)
	})

	t.Run("accessors", func(t *testing.T) {
		// argReadMethods is every key accessor of mcp.CallToolRequest, and the
		// scan flags a read through each one: the fixture is generated from
		// the request type, not from the table.
		var accessors []string
		for m := range reflect.TypeFor[*mcp.CallToolRequest]().Methods() {
			if (strings.HasPrefix(m.Name, "Get") || strings.HasPrefix(m.Name, "Require")) &&
				m.Type.NumIn() > 1 && m.Type.In(1).Kind() == reflect.String {
				accessors = append(accessors, m.Name)
			}
		}
		sort.Strings(accessors)
		table := make([]string, 0, len(argReadMethods))
		for name := range argReadMethods {
			table = append(table, name)
		}
		sort.Strings(table)
		require.Equal(t, accessors, table, "argReadMethods must list every key accessor of mcp.CallToolRequest")

		var src strings.Builder
		src.WriteString("package mcp\n\nfunc (s *Server) registerFixture() { s.addTool(mcp.NewTool(\"fx_acc\"), s.handleFxAcc) }\n\n" +
			"func (s *Server) handleFxAcc(ctx context.Context, req mcp.CallToolRequest) {\n")
		want := make([]string, 0, len(accessors))
		for _, name := range accessors {
			fmt.Fprintf(&src, "\t_, _ = req.%s(%q)\n", name, "acc_"+name)
			want = append(want, fmt.Sprintf("fx_acc/acc_%s@0 by handleFxAcc x1", name))
		}
		src.WriteString("}\n")
		_, flags, _ := argReadControlFlags(t, src.String(), map[string][]string{"fx_acc": nil})
		require.Equal(t, want, flags)
	})

	t.Run("rules", func(t *testing.T) {
		// One line per scanner rule no other fixture pins: a package const
		// defined as another, implicit repetition in a package and a local
		// group, (*p) on a pointer local, a request-typed closure parameter,
		// parentheses around an argument map, GetRawArguments; range and
		// closure-parameter shadowing of a const and args[k]++ are not reads;
		// a range over a request map is a non-literal read, a call passing one
		// onward is an onward call.
		scan, flags, _ := argReadControlFlags(t, argReadFixtureRules, map[string][]string{"fx_rules": {"path"}})
		require.Equal(t, []string{
			"fx_rules/fx_rule_alias@0 by handleFxRules x1",
			"fx_rules/fx_rule_closure@0 by handleFxRules x1",
			"fx_rules/fx_rule_deref@0 by handleFxRules x1",
			"fx_rules/fx_rule_paren@0 by handleFxRules x1",
			"fx_rules/fx_rule_raw@0 by handleFxRules x1",
			"fx_rules/fx_rule_rep_local@0 by handleFxRules x1",
			"fx_rules/fx_rule_rep_pkg@0 by handleFxRules x1",
		}, flags)
		require.Len(t, scan.nonLiteral, 3, "the range-shadowed and closure-shadowed const and the range over args")
		require.Len(t, scan.onward, 2, "the two residual onward calls")
	})

	t.Run("const_fold", func(t *testing.T) {
		// A key built by a constant expression folds: concatenation,
		// parentheses and references to other constants, package or local.
		scan, flags, _ := argReadControlFlags(t, argReadFixtureFold, map[string][]string{"fx_fold": {"path"}})
		require.Equal(t, []string{
			"fx_fold/fx_fold_inline@0 by handleFxFold x1",
			"fx_fold/fx_fold_local@0 by handleFxFold x1",
			"fx_fold/fx_fold_pkg@0 by handleFxFold x1",
			"fx_fold/fx_fold_pkg_ref@0 by handleFxFold x1",
		}, flags)
		require.Len(t, scan.nonLiteral, 1, "a concatenation with a variable is the one non-literal key")
	})

	t.Run("decl_rhs", func(t *testing.T) {
		// A declaration's own initializer, and a range's expression, still see
		// the outer constant the declared name is about to shadow.
		scan, flags, _ := argReadControlFlags(t, argReadFixtureDeclRHS, map[string][]string{"fx_rhs": {"path"}})
		require.Equal(t, []string{
			"fx_rhs/fx_rhs_define@0 by handleFxRHS x1",
			"fx_rhs/fx_rhs_range@0 by handleFxRHS x1",
			"fx_rhs/fx_rhs_var@0 by handleFxRHS x1",
		}, flags)
		require.Len(t, scan.nonLiteral, 2, "the shadowing local and the range variable, read after they are declared")
	})

	t.Run("write_forms", func(t *testing.T) {
		// A parenthesised index target and a range-assignment target are
		// writes, in a handler and in a helper.
		_, flags, _ := argReadControlFlags(t, argReadFixtureWriteForms, map[string][]string{"fx_wform": {"path"}})
		require.Equal(t, []string{"fx_wform/fx_w_read@0 by handleFxWForm x1"}, flags)
	})

	t.Run("self_recursion", func(t *testing.T) {
		// A forwarder that calls itself with its key parameters swapped reads
		// both.
		_, flags, _ := argReadControlFlags(t, argReadFixtureSelf, map[string][]string{"fx_self": {"path"}})
		require.Equal(t, []string{
			"fx_self/fx_self_a@0 by handleFxSelf x1",
			"fx_self/fx_self_b@0 by handleFxSelf x1",
		}, flags)
	})

	t.Run("skip_discovery", func(t *testing.T) {
		// A skipped declaration teaches the scan no forwarder: a same-named
		// method that reads nothing stays a non-reader.
		scan, flags, _ := argReadControlFlags(t, argReadFixtureSkip, map[string][]string{"fx_skip": {"path"}})
		require.True(t, scan.skipped["queryLogger.record"], "the fixture's skipped declaration was not seen")
		require.Empty(t, flags)
	})

	t.Run("onward", func(t *testing.T) {
		// A call taking the request map counts as passing it onward, maps.Clone
		// included; the builtins len, delete and clear read no key and pass
		// nothing on, parenthesised or not, unless a local or a package-level
		// func or var of that name shadows them. A method named len is not the
		// builtin.
		scan, _, _ := argReadControlFlags(t, argReadFixtureOnward, nil)
		require.Equal(t, []string{"fixture.go:9", "fixture.go:10", "fixture.go:11", "fixture.go:14"}, scan.onward,
			"fxOnwardHelper(args), maps.Clone(args), s.len(args) and the block-local len(args)")
		scan, _, _ = argReadControlFlags(t, argReadFixtureOnwardPkg, nil)
		require.Equal(t, []string{"fixture.go:9", "fixture.go:10"}, scan.onward,
			"len(args) and delete(args, k), shadowed by a package var and a package func")
	})

	t.Run("compare", func(t *testing.T) {
		// The comparator raises each of its three disagreements and nothing on
		// an exact match: a new (tool, key, reader), a changed site count, a
		// stale row. Every affected tool's chain is printed, capped.
		flag := func(tool, key string, sites int) argReadFlag {
			return argReadFlag{tool: tool, key: key, reader: "fxReader", sites: sites, pos: "fixture.go:1",
				chain: "tool:" + tool + " -> handle_" + tool + " -> fxReader"}
		}
		row := argReadBaselineRow{"fx_a", "k", "fxReader", 1, argReadReal, "a reason"}
		rows := []argReadBaselineRow{row}

		require.Empty(t, argReadProblems([]argReadFlag{flag("fx_a", "k", 1)}, rows, nil), "an exact match")

		probs := argReadProblems([]argReadFlag{flag("fx_a", "k", 1), flag("fx_a", "n", 1), flag("fx_b", "n", 1)}, rows, nil)
		require.Len(t, probs, 1, "one block for a new read shared by two tools: %v", probs)
		for _, want := range []string{
			`undeclared key "n" read in fxReader`, "tool:fx_a -> handle_fx_a -> fxReader",
			"tool:fx_b -> handle_fx_b -> fxReader", `declare "n"`, `{"fx_b", "n", "fxReader", 1, <class>, <reason>},`,
		} {
			require.Contains(t, probs[0], want)
		}

		probs = argReadProblems([]argReadFlag{flag("fx_a", "k", 2)}, rows, nil)
		require.Len(t, probs, 1, "one block for a changed site count: %v", probs)
		for _, want := range []string{
			"the baseline counts 1 read site(s), the scan finds 2", "tool:fx_a -> handle_fx_a -> fxReader",
			`declare "k"`, "set the count to 2",
		} {
			require.Contains(t, probs[0], want)
		}

		probs = argReadProblems(nil, rows, nil)
		require.Len(t, probs, 1, "one block for a stale row: %v", probs)
		require.Contains(t, probs[0], `stale baseline rows: the scan no longer finds fxReader reading undeclared key "k" on 1 tool(s): fx_a`)

		// The reader is part of a row's identity: the same tool, key and count
		// read by another function is a stale row and a new reader.
		moved := flag("fx_a", "k", 1)
		moved.reader = "fxOtherReader"
		probs = argReadProblems([]argReadFlag{moved}, rows, nil)
		require.Len(t, probs, 2, "a stale row and a new reader: %v", probs)
		require.Contains(t, probs[0], `stale baseline rows: the scan no longer finds fxReader reading undeclared key "k"`)
		for _, want := range []string{
			`undeclared key "k" read in fxOtherReader`,
			"fx_a/k is baselined with reader fxReader as real: fxOtherReader is a new reader",
		} {
			require.Contains(t, probs[1], want)
		}

		var many []argReadFlag
		for i := range argReadChainCap + 3 {
			many = append(many, flag(fmt.Sprintf("fx_m%02d", i), "m", 1))
		}
		probs = argReadProblems(many, nil, nil)
		require.Len(t, probs, 1)
		require.Contains(t, probs[0], fmt.Sprintf("tool:fx_m%02d -> ", argReadChainCap-1))
		require.NotContains(t, probs[0], fmt.Sprintf("tool:fx_m%02d -> ", argReadChainCap))
		require.Contains(t, probs[0], "... 3 more chain(s)")
	})

	t.Run("ceilings", func(t *testing.T) {
		// The two ceilings pass at, below and at zero and fail one and two over;
		// the row pin fails above and below; the walk floor passes at and above
		// and fails one below. Each count off its bound is one problem, in a
		// fixed order. A failing ceiling lists every counted site on a line of
		// its own, by file, then by line as a number: sites answers n sites from
		// the last line down, even lines in one file and odd in another, so text
		// order (":10" before ":2") and line order alone (the files interleaved)
		// both differ from inOrder. A count below zero is no site.
		site := func(prefix string, i int) string { return fmt.Sprintf("%s_%c.go:%d", prefix, "ab"[i%2], i) }
		sites := func(prefix string, n int) (out []string) {
			for i := n; i > 0; i-- {
				out = append(out, site(prefix, i))
			}
			return out
		}
		inOrder := func(prefix string, n int) (out []string) {
			for first := 2; first > 0; first-- { // the a file's even lines, then the b file's odd ones
				for i := first; i <= n; i += 2 {
					out = append(out, site(prefix, i))
				}
			}
			return out
		}
		const lit, onw, rows, floor = argReadMaxNonLiteral, argReadMaxOnward, argReadBaselineRows, argReadMinScanned
		const nl, ow, fl = "argReadMaxNonLiteral", "argReadMaxOnward", "argReadMinScanned"
		const rw = "argReadBaselineRows raised in the same, reviewed change"
		for _, c := range []struct {
			nonLiteral, onward, rows, eligible, walked int
			want                                       []string
		}{
			{lit, onw, rows, floor, floor, nil},
			{lit - 1, onw - 1, rows, floor + 1, floor + 1, nil},
			{0, 0, rows, floor + 30, floor + 30, nil},
			{lit + 1, onw, rows, floor, floor, []string{nl}},
			{lit + 2, onw, rows, floor, floor, []string{nl}},
			{lit, onw + 1, rows, floor, floor, []string{ow}},
			{lit, onw + 2, rows, floor, floor, []string{ow}},
			{lit, onw, rows + 1, floor, floor, []string{rw}},
			{lit, onw, rows + 2, floor, floor, []string{rw}},
			{lit, onw, rows - 1, floor, floor, []string{fmt.Sprintf("lower argReadBaselineRows to %d", rows-1)}},
			{lit, onw, rows, floor - 1, floor - 1, []string{"closed tools eligible, below the floor " + fl}},
			{lit, onw, rows, floor, floor - 1, []string{"the walk lost handlers"}},
			{lit + 1, onw + 1, rows + 1, floor, floor, []string{nl, ow, rw}},
			{lit + 1, onw + 1, rows + 1, floor - 1, floor - 1, []string{nl, ow, rw, fl}},
		} {
			probs := argReadCeilingProblems(sites("lit", c.nonLiteral), sites("onward", c.onward), c.rows, c.eligible,
				c.walked)
			require.Len(t, probs, len(c.want), "%+v: %v", c, probs)
			for i, want := range c.want {
				require.Contains(t, probs[i], want, "%+v", c)
				if want == nl || want == ow {
					prefix, n := "lit", c.nonLiteral
					if want == ow {
						prefix, n = "onward", c.onward
					}
					_, list, ok := strings.Cut(probs[i], "Sites:")
					require.True(t, ok, "no site list: %s", probs[i])
					lines := strings.Split(strings.TrimSpace(list), "\n")
					for j := range lines {
						lines[j] = strings.TrimSpace(lines[j])
					}
					require.Equal(t, inOrder(prefix, n), lines, "%+v: the sites of %s, one per line", c, want)
				}
			}
		}
	})

	t.Run("walk", func(t *testing.T) {
		// A tool is eligible when its schema is closed, and walked only when the
		// walk finds its handler: fx_lost's handler is not in the graph.
		handler := func(fn string) *argReadTool { return &argReadTool{handlerRefs: map[string]bool{fn: true}} }
		scan := &argReadScan{refs: map[string]map[string]bool{"handleFxWalked": {}, "handleFxOpen": {}},
			tools: map[string]*argReadTool{"fx_walked": handler("handleFxWalked"), "fx_open": handler("handleFxOpen"),
				"fx_lost": handler("handleFxLost")}}
		scan.undeclared(func(tool string) (map[string]struct{}, bool) { return nil, tool != "fx_open" })
		require.Equal(t, 2, scan.eligible, "fx_walked and fx_lost are closed, fx_open is not")
		require.Equal(t, 1, scan.walked, "the walk finds fx_walked's handler alone")
	})
}

// argReadFixtureDeep: fx_deep reads secret two calls below its handler;
// fx_clean is the same chain with secret declared.
const argReadFixtureDeep = `package mcp

const fxConstName = "fx_const"

func (s *Server) registerFixture() {
	s.addTool(mcp.NewTool("fx_deep", mcp.WithDescription("d"), mcp.WithString("path")), s.handleFxDeep)
	s.addTool(mcp.NewTool("fx_clean", mcp.WithString("path"), mcp.WithBoolean("secret")), s.handleFxClean)
	tool := mcp.NewTool(fxConstName, mcp.WithString("path"))
	s.addControlTool(tool, s.handleFxMap)
	opts := []mcp.ToolOption{mcp.WithString("path"), mcp.WithNumber("n")}
	s.addTool(mcp.NewTool("fx_a", opts...), s.handleFxShared)
	s.addTool(mcp.NewTool("fx_b", opts...), s.handleFxShared)
}
func (s *Server) handleFxDeep(ctx context.Context, req mcp.CallToolRequest)  { _ = req.GetString("path", ""); s.fxStep1(req) }
func (s *Server) handleFxClean(ctx context.Context, req mcp.CallToolRequest) { s.fxStep1(req) }
func (s *Server) fxStep1(req mcp.CallToolRequest)                            { s.fxStep2(req); s.logger.record(req) }
func (s *Server) fxStep2(req mcp.CallToolRequest)                            { _ = req.GetBool("secret", false); _ = req.GetString("format", "") }
func (q *queryLogger) record(req mcp.CallToolRequest)                        { _ = req.GetString("operation", "") }
func (s *Server) handleFxMap(ctx context.Context, req mcp.CallToolRequest) {
	args := req.GetArguments()
	_ = args["hidden"]
	_ = fxStringArg(args, "fwd")
	args["out"] = "written, not read"
	payload := map[string]any{}
	_ = payload["notreq"]
	_ = fxStringArg(payload, "notreq2")
}
func fxStringArg(args map[string]any, key string) string { v, _ := args[key].(string); return v }
func (s *Server) handleFxShared(ctx context.Context, req mcp.CallToolRequest) { _ = req.GetInt("n", 0); _ = req.GetInt("extra", 0) }
`

// argReadFixtureInline: an inline function-literal handler and a handler
// that names no declared function, beside a plain method value.
const argReadFixtureInline = `package mcp

func (s *Server) registerFixture() {
	s.addTool(mcp.NewTool("fx_inline", mcp.WithString("path")), func(ctx context.Context, req mcp.CallToolRequest) {
		_ = req.GetString("fx_hidden", "")
	})
	s.addTool(mcp.NewTool("fx_value", mcp.WithString("path")), fxHandlerValue)
	s.addTool(mcp.NewTool("fx_named", mcp.WithString("path")), s.handleFxNamed)
	s.addTool(mcp.NewTool("fx_factory", mcp.WithString("path")), s.fxFactory("fx_factory_key"))
	s.addTool(mcp.NewTool("fx_conv", mcp.WithString("path")), server.ToolHandlerFunc(s.handleFxNamed))
	s.addTool(mcp.NewTool("fx_index", mcp.WithString("path")), fxHandlers["fx_index"])
	s.addTool(mcp.NewTool("fx_paren_call", mcp.WithString("path")), (s.fxFactory("fx_paren_key")))
	s.addTool(mcp.NewTool("fx_computed", mcp.WithString("path")), s.fxBuilder().handleFxNamed)
	s.addTool(mcp.NewTool("fx_paren_value", mcp.WithString("path")), (s.handleFxNamed))
}

func (s *Server) handleFxNamed(ctx context.Context, req mcp.CallToolRequest) { _ = req.GetString("fx_named_key", "") }

func (s *Server) fxFactory(key string) server.ToolHandlerFunc {
	return func(ctx context.Context, r mcp.CallToolRequest) (*mcp.CallToolResult, error) {
		_ = r.GetBool(key, false)
		return nil, nil
	}
}

func (s *Server) fxBuilder() *Server { return s }
`

// argReadFixtureScope: constant keys in lexical scope.
const argReadFixtureScope = `package mcp

const fxPkgKey = "fx_pkg"

func (s *Server) registerFixture() {
	s.addTool(mcp.NewTool("fx_scope", mcp.WithString("path")), s.handleFxScope)
}

func (s *Server) handleFxScope(ctx context.Context, req mcp.CallToolRequest) {
	const fxLocalKey = "fx_local"
	_ = req.GetString(fxLocalKey, "")
	_ = req.GetString(fxPkgKey, "")
	{
		fxPkgKey := fxDynamic()
		_ = req.GetString(fxPkgKey, "")
	}
	if ok := true; ok {
		const fxLocalKey, fxOther = "fx_inner", "fx_other"
		_ = req.GetBool(fxLocalKey, false)
	}
	_ = req.GetInt(fxLocalKey, 0)
}
`

// argReadFixtureForwarders: helpers with two key parameters, on the request
// and on a map, one forwarding to another, a pointer request and a
// type-asserted argument map.
const argReadFixtureForwarders = `package mcp

func (s *Server) registerFixture() {
	s.addTool(mcp.NewTool("fx_two", mcp.WithString("path")), s.handleFxTwo)
}

func (s *Server) handleFxTwo(ctx context.Context, req mcp.CallToolRequest) {
	_ = fxTwoKeys(req, "path", "fx_second")
	_ = fxTwoMap(req.GetArguments(), "path", "fx_map_second")
	fxOuter(req, "fx_outer")
	_ = fxPtrArg(&req, "fx_ptr")
	args, _ := req.Params.Arguments.(map[string]any)
	_ = args["fx_assert"]
	fxEarly(req, "fx_early")
	params := req.Params
	pargs, _ := params.Arguments.(map[string]any)
	_ = pargs["fx_params"]
	pp := &req.Params
	_ = (*pp).Arguments.(map[string]any)["fx_params_ptr"]
	other := s.cfg.Params
	_ = other.Arguments.(map[string]any)["fx_not_params"]
}

func fxTwoKeys(req mcp.CallToolRequest, a, b string) bool { return req.GetBool(a, false) && req.GetBool(b, false) }
func fxTwoMap(args map[string]any, a, b string) bool     { _, x := args[a]; _, y := args[b]; return x && y }
func fxOuter(req mcp.CallToolRequest, k string)           { _ = fxTwoKeys(req, "path", k) }
func fxPtrArg(req *mcp.CallToolRequest, name string) bool { return req.GetBool(name, false) }
func fxEarly(req mcp.CallToolRequest, k string)           { _ = fxLate(req, k) }
func fxLate(req mcp.CallToolRequest, k string) bool       { return req.GetBool(k, false) }
`

// argReadFixtureReceiver: accessors on request values and on look-alikes.
const argReadFixtureReceiver = `package mcp

type fxConfig struct{}

func (c fxConfig) GetString(key, def string) string { return def }

func (s *Server) registerFixture() {
	s.addTool(mcp.NewTool("fx_recv", mcp.WithString("path")), s.handleFxRecv)
}

func (s *Server) handleFxRecv(ctx context.Context, req mcp.CallToolRequest) {
	cfg := fxConfig{}
	_ = cfg.GetString("fx_cfg", "")
	_ = s.config.GetBool("fx_field", false)
	_ = cfg.GetArguments()["fx_cfg_map"]
	inner := req
	_ = inner.GetString("fx_derived", "")
	built := mcp.CallToolRequest{}
	_ = built.GetArguments()["fx_built"]
	p := &req
	_ = p.GetInt("fx_ptr", 0)
	var later mcp.CallToolRequest
	_ = later.RequireString("fx_var")
}
`

// argReadFixtureReaders: one key read twice by the handler and once below it.
const argReadFixtureReaders = `package mcp

func (s *Server) registerFixture() {
	s.addTool(mcp.NewTool("fx_multi", mcp.WithString("path")), s.handleFxMulti)
}

func (s *Server) handleFxMulti(ctx context.Context, req mcp.CallToolRequest) {
	_ = req.GetString("fx_k", "")
	_ = req.GetString("fx_k", "")
	fxMultiStep(req)
}

func fxMultiStep(req mcp.CallToolRequest) { _ = req.GetBool("fx_k", false) }
`

// argReadFixtureWrite: a write-only helper and a write-then-read helper.
const argReadFixtureWrite = `package mcp

func (s *Server) registerFixture() {
	s.addTool(mcp.NewTool("fx_write", mcp.WithString("path")), s.handleFxWrite)
}

func (s *Server) handleFxWrite(ctx context.Context, req mcp.CallToolRequest) {
	args := req.GetArguments()
	fxSet(args, "fx_written")
	_ = fxGetSet(args, "fx_read")
}

func fxSet(args map[string]any, key string)        { args[key] = "x" }
func fxGetSet(args map[string]any, key string) any { args[key] = 1; return args[key] }
`

// argReadFixtureRules: one read per scanner rule, and the look-alikes that
// are not reads.
const argReadFixtureRules = `package mcp

const fxRuleBase = "fx_rule_alias"
const fxRuleAlias = fxRuleBase

const (
	fxRuleRepA = "fx_rule_rep_pkg"
	fxRuleRepB
)

func (s *Server) registerFixture() {
	s.addTool(mcp.NewTool("fx_rules", mcp.WithString("path")), s.handleFxRules)
}

func (s *Server) handleFxRules(ctx context.Context, req mcp.CallToolRequest) {
	_ = req.GetString(fxRuleAlias, "")
	_ = req.GetString(fxRuleRepB, "")
	const (
		fxLocalRepA = "fx_rule_rep_local"
		fxLocalRepB
	)
	_ = req.GetString(fxLocalRepB, "")
	p := &req
	_ = (*p).GetString("fx_rule_deref", "")
	func(r mcp.CallToolRequest) { _ = r.GetString("fx_rule_closure", "") }(req)
	_ = (req.GetArguments())["fx_rule_paren"]
	_ = req.GetRawArguments().(map[string]any)["fx_rule_raw"]
	for _, fxRuleAlias := range []string{"x"} {
		_ = req.GetString(fxRuleAlias, "")
	}
	func(fxRuleAlias string) { _ = req.GetString(fxRuleAlias, "") }("y")
	args := req.GetArguments()
	args["fx_rule_inc"]++
	for k := range args {
		_ = k
	}
	fxRuleOnward(args)
	fxRuleOnward(req.GetArguments())
}

func fxRuleOnward(m map[string]any) {}
`

// argReadFixtureFold: keys built by constant expressions.
const argReadFixtureFold = `package mcp

const fxFoldPkg = "fx_fold_" + "pkg"
const fxFoldRef = (fxFoldPkg + "_ref")

func (s *Server) registerFixture() {
	s.addTool(mcp.NewTool("fx_fold", mcp.WithString("path")), s.handleFxFold)
}

func (s *Server) handleFxFold(ctx context.Context, req mcp.CallToolRequest) {
	const fxFoldLocal = "fx_fold_" + ("local")
	_ = req.GetString(fxFoldPkg, "")
	_ = req.GetString(fxFoldRef, "")
	_ = req.GetString(fxFoldLocal, "")
	_ = req.GetString("fx_fold_"+"inline", "")
	k := "fx_fold_var"
	_ = req.GetString("fx_fold_"+k, "")
}
`

// argReadFixtureDeclRHS: a declaration whose initializer reads the constant
// its own name shadows.
const argReadFixtureDeclRHS = `package mcp

const fxRhsKey = "fx_rhs_define"
const fxRhsVar = "fx_rhs_var"
const fxRhsRange = "fx_rhs_range"

func (s *Server) registerFixture() {
	s.addTool(mcp.NewTool("fx_rhs", mcp.WithString("path")), s.handleFxRHS)
}

func (s *Server) handleFxRHS(ctx context.Context, req mcp.CallToolRequest) {
	fxRhsKey := req.GetString(fxRhsKey, "")
	_ = req.GetString(fxRhsKey, "")
	var fxRhsVar = req.GetString(fxRhsVar, "")
	_ = fxRhsVar
	for _, fxRhsRange := range req.GetStringSlice(fxRhsRange, nil) {
		_ = req.GetString(fxRhsRange, "")
	}
}
`

// argReadFixtureWriteForms: write-only forms beyond a bare args[k] = v.
const argReadFixtureWriteForms = `package mcp

func (s *Server) registerFixture() {
	s.addTool(mcp.NewTool("fx_wform", mcp.WithString("path")), s.handleFxWForm)
}

func (s *Server) handleFxWForm(ctx context.Context, req mcp.CallToolRequest) {
	args := req.GetArguments()
	(args["fx_w_paren"]) = "x"
	for _, args["fx_w_range"] = range []string{"a"} {
	}
	(args["fx_w_inc"])++
	fxWSet(args, "fx_w_fwd")
	_ = args["fx_w_read"]
}

func fxWSet(m map[string]any, k string) {
	(m[k]) = 1
	for _, m[k] = range []int{1} {
	}
}
`

// argReadFixtureSelf: a self-recursive forwarder that swaps its keys.
const argReadFixtureSelf = `package mcp

func (s *Server) registerFixture() {
	s.addTool(mcp.NewTool("fx_self", mcp.WithString("path")), s.handleFxSelf)
}

func (s *Server) handleFxSelf(ctx context.Context, req mcp.CallToolRequest) {
	_ = fxSelf(req, "fx_self_a", "fx_self_b", 2)
}

func fxSelf(req mcp.CallToolRequest, a, b string, n int) bool {
	if n == 0 {
		return req.GetBool(a, false)
	}
	return fxSelf(req, b, a, n-1)
}
`

// argReadFixtureSkip: the skipped queryLogger.record forwards a key; a
// same-named method on another type reads nothing.
const argReadFixtureSkip = `package mcp

type fxOtherLogger struct{}

func (s *Server) registerFixture() {
	s.addTool(mcp.NewTool("fx_skip", mcp.WithString("path")), s.handleFxSkip)
}

func (s *Server) handleFxSkip(ctx context.Context, req mcp.CallToolRequest) {
	s.other.record(req, "fx_skip_display")
}

func (q *queryLogger) record(req mcp.CallToolRequest, k string)   { _ = req.GetString(k, "") }
func (o *fxOtherLogger) record(req mcp.CallToolRequest, k string) {}
`

// argReadFixtureOnward: a request map passed to a helper, to maps.Clone, to
// a method named len and to a local shadowing len, and to the three
// builtins that pass nothing on.
const argReadFixtureOnward = `package mcp

func (s *Server) handleFxOnward(ctx context.Context, req mcp.CallToolRequest) {
	args := req.GetArguments()
	_ = len(args)
	delete(args, "fx_onward_deleted")
	clear(args)
	_ = (len)(args)
	fxOnwardHelper(args)
	_ = maps.Clone(args)
	s.len(args)
	{
		len := fxOnwardHelper
		len(args)
	}
}

func fxOnwardHelper(m map[string]any) {}

func (s *Server) len(m map[string]any) {}
`

// argReadFixtureOnwardPkg: a package var and a package func shadow len and
// delete, so passing the request map to them is an onward call.
const argReadFixtureOnwardPkg = `package mcp

var len = fxPkgHelper

func delete(m map[string]any, k string) {}

func (s *Server) handleFxOnwardPkg(ctx context.Context, req mcp.CallToolRequest) {
	args := req.GetArguments()
	len(args)
	delete(args, "fx_onward_pkg_key")
	clear(args)
}

func fxPkgHelper(m map[string]any) {}
`
