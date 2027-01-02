package indexer

import (
	"encoding/binary"
	"maps"
	"path"
	"slices"
	"sort"
	"strings"

	"github.com/zzet/gortex/internal/graph"
	"github.com/zzet/gortex/internal/resolver"
)

// Incremental resolution reuse for the single-file edit path.
//
// A normal save evicts the whole file, re-parses it (every edge comes back
// unresolved), and re-resolves all of them — on a large file that means
// fetching tens of thousands of candidate nodes and scoring thousands of
// edges, even for a one-line change. But only the edited region's references
// actually changed; the rest resolve to exactly what they did before.
//
// So before eviction we snapshot the file's already-resolved outgoing edges,
// keyed by their *source-side shape* (origin symbol, kind, receiver type,
// referenced name) — independent of line number and of the resolved target.
// After the re-parse, any freshly extracted edge whose shape matches a unique
// captured resolution is pre-pointed at that target before it enters the
// graph, so the resolver skips it and only touches genuinely-new edges.
//
// Correctness is conservative by construction: a shape whose resolved edges
// differ in target or provenance (the key cannot tell them apart: one call
// site confirmed by a semantic pass and another left at its heuristic tier
// share it) is dropped and re-resolved from scratch (reuseBindDiffers), and a
// captured target that no longer exists is ignored. The
// reuse therefore can only ever reproduce a prior resolution or fall back to
// the full resolver — never invent a wrong target.

// jsReuseScope separates bare JS/TS calls whose binding the resolver derives
// from scope evidence the plain key does not encode. Each scoped key holds
// only calls that resolve the same way again while that evidence is
// unchanged; the plain key keeps everything else.
type jsReuseScope uint8

const (
	jsScopeNone jsReuseScope = iota
	// jsScopeExact: a bare call bound through an import or a Nuxt
	// auto-import (JSBindingNameMeta), keyed by the caller's spelling.
	jsScopeExact
	// jsScopeModuleShadow: a bare call a same-file top-level declaration
	// shadows (JSAmbientShadowMeta == JSShadowModule).
	jsScopeModuleShadow
)

type reuseKey struct {
	from      string
	kind      graph.EdgeKind
	recv      string // receiver type for method calls; "" otherwise
	qualifier string
	name      string // referenced identifier (the caller's spelling for jsScopeExact)
	jsScope   jsReuseScope
}

type reuseVal struct {
	to         string
	target     *graph.Node // set under the plain key only
	openAt     []int       // lines where another reference with the key is open (linksOfDeletionImporter)
	confidence float64
	confLabel  string
	origin     string
	tier       string
	// resolution is the C# visibility tag (extension_method or
	// using_static) or graph.ResolutionFirstOverload when the captured bind
	// carries one. The first two ride the reuse because the visibility restub
	// (restubCSharpExtensionBinds) finds the edges to re-price BY this tag: a
	// reused bind that lost it would never be re-priced again. The third lets
	// a type analysis name another overload later. Every other
	// resolver-authored tag is left to the fresh resolve, as before.
	resolution string
	// semanticMeta is the provenance a semantic confirmation stamped on the
	// captured bind (confirmed_from_origin, semantic_source) plus the
	// importer-owned markers in reuseCarriedMetaKeys (go_import). Only a
	// per-file delta's change set keeps the provenance (pruneBuiltinReuse);
	// every other caller strips it and keeps the markers.
	semanticMeta map[string]any
	// jsBindingName / jsBindingModule restore an exact JS/TS bind's binding
	// evidence (JSBindingNameMeta, JSBindingModuleMeta), which the reverse
	// module index and later export deltas read.
	jsBindingName   string
	jsBindingModule string
	// lines is on how many lines the file had this bind under the plain key.
	lines int
}

// reuseResolutionTag reads the provenance tag a reuse must carry: the two
// that the visibility restub consumes and the one of an open overload.
func reuseResolutionTag(e *graph.Edge) string {
	if e == nil || e.Meta == nil {
		return ""
	}
	switch res, _ := e.Meta["resolution"].(string); res {
	case "extension_method", "using_static", graph.ResolutionFirstOverload:
		return res
	}
	return ""
}

// exactReuseResolution is the resolution tag an exact JS/TS bind carries, and
// whether a reuse can restore it: import and Nuxt evidence, or none at all
// (a semantic rebind). Any other tag is left to the fresh resolve.
func exactReuseResolution(e *graph.Edge) (string, bool) {
	res, _ := e.Meta["resolution"].(string)
	switch res {
	case "", "import_binding", "nuxt_auto_import":
		return res, true
	}
	return "", false
}

// applyReuseJSBindingMeta restores an exact bind's binding evidence.
func applyReuseJSBindingMeta(e *graph.Edge, v *reuseVal) {
	if v == nil || v.jsBindingName == "" {
		return
	}
	if e.Meta == nil {
		e.Meta = map[string]any{}
	}
	e.Meta[graph.JSBindingNameMeta] = v.jsBindingName
	if v.jsBindingModule != "" {
		e.Meta[graph.JSBindingModuleMeta] = v.jsBindingModule
	}
}

// poisonReuse marks key ambiguous; lookups then stop at it.
func poisonReuse(reuse map[reuseKey]*reuseVal, key reuseKey) {
	reuse[key] = nil
}

// poisonJSScopes poisons both scoped keys of a bare name.
func poisonJSScopes(reuse map[reuseKey]*reuseVal, from string, kind graph.EdgeKind, name string) {
	if name == "" {
		return
	}
	poisonReuse(reuse, reuseKey{from: from, kind: kind, name: name, jsScope: jsScopeExact})
	poisonReuse(reuse, reuseKey{from: from, kind: kind, name: name, jsScope: jsScopeModuleShadow})
}

// jsOtherShadow reports a lexical binding or a non-module ambient shadow:
// scope evidence no reuse key encodes.
func jsOtherShadow(e *graph.Edge) bool {
	if e.Meta[graph.JSLexicalBindingMeta] != nil {
		return true
	}
	ambient := e.Meta[graph.JSAmbientShadowMeta]
	return ambient != nil && ambient != graph.JSShadowModule
}

// poisonUnresolvedJSReuseEdge records a still-pending bare JS/TS call: its
// scoped key must stop the lookup, or a fresh pending call of the same
// spelling would fall through to a same-named member call's target.
func poisonUnresolvedJSReuseEdge(reuse map[reuseKey]*reuseVal, e *graph.Edge) {
	if e == nil || e.Kind != graph.EdgeCalls || e.Meta == nil {
		return
	}
	if e.Meta["via"] == nil {
		if local, _ := e.Meta[graph.JSBindingNameMeta].(string); local != "" {
			poisonReuse(reuse, reuseKey{from: e.From, kind: e.Kind, name: local, jsScope: jsScopeExact})
		}
	}
	name := graph.UnresolvedName(e.To)
	if jsOtherShadow(e) {
		poisonJSScopes(reuse, e.From, e.Kind, name)
		poisonJSScopes(reuse, e.From, e.Kind, stringMeta(e.Meta, graph.JSLexicalRequireLocalMeta))
		return
	}
	if e.Meta[graph.JSAmbientShadowMeta] == graph.JSShadowModule && name != "" {
		poisonReuse(reuse, reuseKey{from: e.From, kind: e.Kind, name: name, jsScope: jsScopeModuleShadow})
	}
}

// pythonImportSeenKey marks that a caller had a call through the import path of
// qualifier q. No reference has an empty name, so no lookup takes the mark for
// a binding.
func pythonImportSeenKey(e *graph.Edge, q bindingQualifier) reuseKey {
	return reuseKey{from: e.From, kind: e.Kind, qualifier: q.reuseKey()}
}

// notePythonImport records the import path of a prior call, bound or not.
func notePythonImport(reuse map[reuseKey]*reuseVal, e *graph.Edge) {
	if e.Kind == graph.EdgeCalls && stringMeta(e.Meta, "py_import_path") != "" {
		poisonReuse(reuse, pythonImportSeenKey(e, edgeBindingQualifier(e)))
	}
}

// pythonReexportWaitQualifier keys, in the reuse map, the re-export stamps of
// a reference parked off a re-export (#3062). No binding qualifier spells it.
const pythonReexportWaitQualifier = "\x00py_reexport_wait"

func pythonReexportWaitKey(from string, kind graph.EdgeKind, placeholder string) reuseKey {
	return reuseKey{from: from, kind: kind, qualifier: pythonReexportWaitQualifier, name: placeholder}
}

// notePythonReexportWait records the stamps of a reference that waits for a
// re-export (graph.PyReexportWaits) under its caller, kind and placeholder.
func notePythonReexportWait(reuse map[reuseKey]*reuseVal, e *graph.Edge) {
	stub, via := stringMeta(e.Meta, graph.PyReexportStubMeta), stringMeta(e.Meta, graph.PyReexportViaMeta)
	if stub == "" || via == "" || !graph.PyReexportWaits(e.To) {
		return
	}
	reuse[pythonReexportWaitKey(e.From, e.Kind, stub)] = &reuseVal{
		semanticMeta: map[string]any{graph.PyReexportViaMeta: via, graph.PyReexportStubMeta: stub},
	}
}

// carryPythonReexportWaits gives a freshly extracted reference still on the
// placeholder of one that waited for a re-export that reference's stamps, so a
// caller saved, or reparsed, while the re-export is missing still wakes when
// it comes back.
func carryPythonReexportWaits(edges []*graph.Edge, waits map[reuseKey]*reuseVal) {
	if len(waits) == 0 {
		return
	}
	for _, e := range edges {
		if e == nil || !graph.IsUnresolvedTarget(e.To) || e.Meta[graph.PyReexportViaMeta] != nil {
			continue
		}
		v := waits[pythonReexportWaitKey(e.From, e.Kind, e.To)]
		if v == nil {
			continue
		}
		if e.Meta == nil {
			e.Meta = make(map[string]any, len(v.semanticMeta))
		}
		for k, val := range v.semanticMeta {
			e.Meta[k] = val
		}
	}
}

// takePythonReexportWaits removes the re-export stamps notePythonReexportWait
// recorded from reuse and returns them, right after capture: they record no
// binding, so they stay out of the reuse a save may drop, and are handed to
// carryPythonReexportWaits on their own. A file that isn't Python has none.
func takePythonReexportWaits(graphPath string, reuse map[reuseKey]*reuseVal) map[reuseKey]*reuseVal {
	if !pythonSourcePath(graphPath) {
		return nil
	}
	var waits map[reuseKey]*reuseVal
	for key, val := range reuse {
		if key.qualifier == pythonReexportWaitQualifier {
			if waits == nil {
				waits = make(map[reuseKey]*reuseVal)
			}
			waits[key] = val
			delete(reuse, key)
		}
	}
	return waits
}

// hasReuseCarriedMeta reports whether e carries one of the markers in
// reuseCarriedMetaKeys, which a reused bind keeps even when the confirmation
// provenance is left out.
func hasReuseCarriedMeta(e *graph.Edge) bool {
	for _, key := range reuseCarriedMetaKeys {
		if e.Meta[key] != nil {
			return true
		}
	}
	return false
}

// recordReuseEdge records one resolved out-edge under its reuse keys.
// includeSemanticMeta keeps the bind's confirmation provenance; only a
// caller that later strips or prunes it per stage passes true.
func recordReuseEdge(reuse map[reuseKey]*reuseVal, e *graph.Edge, target *graph.Node, includeSemanticMeta bool) {
	var semMeta map[string]any
	if includeSemanticMeta {
		semMeta = reuseSemanticMeta(e)
	} else if e.Meta["via"] == "rust_test_mount" || hasReuseCarriedMeta(e) {
		semMeta = reuseSemanticMeta(e)
		for _, key := range reuseSemanticMetaKeys {
			delete(semMeta, key)
		}
	}
	k := plainReuseKey(e, target)
	if !reusableResolvedEdge(e) {
		poisonReuse(reuse, k) // a bound call shares the key -> never reuse
	} else if cur, seen := reuse[k]; seen {
		if cur != nil && reuseBindDiffers(cur, e, semMeta) {
			poisonReuse(reuse, k) // ambiguous -> never reuse
		} else if cur != nil {
			cur.lines++
		}
	} else {
		reuse[k] = &reuseVal{
			to: e.To, target: target, confidence: e.Confidence, confLabel: e.ConfidenceLabel,
			origin: e.Origin, tier: e.Tier, resolution: reuseResolutionTag(e), semanticMeta: semMeta, lines: 1,
		}
	}
	if e.Kind != graph.EdgeCalls || e.Meta == nil {
		return
	}
	if jsOtherShadow(e) {
		poisonJSScopes(reuse, e.From, e.Kind, target.Name)
		poisonJSScopes(reuse, e.From, e.Kind, stringMeta(e.Meta, graph.JSLexicalRequireLocalMeta))
		return
	}
	if e.Meta["via"] != nil {
		// A framework-routed call (store-factory) keeps its binding name
		// but not its binding: it never claims a scoped key.
		return
	}
	if local, _ := e.Meta[graph.JSBindingNameMeta].(string); local != "" {
		ek := reuseKey{from: e.From, kind: e.Kind, name: local, jsScope: jsScopeExact}
		module := stringMeta(e.Meta, graph.JSBindingModuleMeta)
		res, restorable := exactReuseResolution(e)
		if e.CrossRepo || e.Meta[graph.JSAmbientShadowMeta] != nil || !restorable {
			poisonReuse(reuse, ek)
			return
		}
		if cur, seen := reuse[ek]; seen {
			if cur != nil && (reuseBindDiffers(cur, e, semMeta) || cur.jsBindingModule != module || cur.resolution != res) {
				poisonReuse(reuse, ek)
			}
			return
		}
		reuse[ek] = &reuseVal{
			to: e.To, confidence: e.Confidence, confLabel: e.ConfidenceLabel,
			origin: e.Origin, tier: e.Tier, resolution: res, semanticMeta: semMeta,
			jsBindingName: local, jsBindingModule: module,
		}
		return
	}
	if e.Meta[graph.JSAmbientShadowMeta] != graph.JSShadowModule {
		return
	}
	// Only the resolver's file-local function/method tier is reproduced: it
	// outranks every cross-file tier and stamps nothing else. A const/let
	// value callee keeps its value_callee resolution and precedence.
	mk := reuseKey{from: e.From, kind: e.Kind, name: target.Name, jsScope: jsScopeModuleShadow}
	res, _ := e.Meta["resolution"].(string)
	if e.CrossRepo || edgeReceiverType(e) != "" || target.FilePath != e.FilePath || graph.IsReExportNode(target) ||
		(target.Kind != graph.KindFunction && target.Kind != graph.KindMethod) || res != "" {
		poisonReuse(reuse, mk)
		return
	}
	if cur, seen := reuse[mk]; seen {
		if cur != nil && reuseBindDiffers(cur, e, semMeta) {
			poisonReuse(reuse, mk)
		}
		return
	}
	reuse[mk] = &reuseVal{
		to: e.To, confidence: e.Confidence, confLabel: e.ConfidenceLabel,
		origin: e.Origin, tier: e.Tier, semanticMeta: semMeta,
	}
}

// reuseTargetName is the name a fresh edge must carry to take e's binding
// (reuseIdentifier): the target's, or, for a Python import that leads to a file,
// the stem a relative import of that file has.
func reuseTargetName(e *graph.Edge, target *graph.Node) string {
	if e.Kind != graph.EdgeImports || target.Kind != graph.KindFile {
		return target.Name
	}
	stem, ok := strings.CutSuffix(target.ID, ".py")
	if !ok {
		return target.Name
	}
	return "pyrel::" + strings.TrimSuffix(stem, "/__init__")
}

// reuseBindDiffers reports an edge whose bind a key's captured value cannot
// stand for: another target, or the same target with other provenance
// (confidence, label, origin, tier or the captured confirmation meta). The
// key carries no line, so one call site confirmed by a semantic pass and
// another left at its heuristic tier share it; reusing either bind for both
// would move the confirmation from one site to the other.
func reuseBindDiffers(cur *reuseVal, e *graph.Edge, semMeta map[string]any) bool {
	return cur.to != e.To || cur.confidence != e.Confidence || cur.confLabel != e.ConfidenceLabel ||
		cur.origin != e.Origin || cur.tier != e.Tier || !maps.Equal(cur.semanticMeta, semMeta)
}

// pendingWithoutAddedNames makes the resolver decide again about the references
// that were open before the reparse and whose name gained a declaration, as
// addedDeclarations.dropReuse does for the linked ones. The forward pass skips
// what looks like one of them, by name and whatever stands before it: an open
// `s.get()` would keep a `requests.get()` open whose link dropReuse has just
// dropped.
func pendingWithoutAddedNames[V any](pending []*graph.Edge, added map[string]V) []*graph.Edge {
	if len(added) == 0 {
		return pending
	}
	return slices.DeleteFunc(pending, func(e *graph.Edge) bool {
		if e == nil {
			return true
		}
		_, ok := added[reuseIdentifier(graph.UnresolvedName(e.To))]
		return ok
	})
}

// lookupReuseVal finds the captured resolution a freshly extracted pending
// edge may take, or nil. A bare JS/TS call consults its scoped key first; a
// poisoned scoped key ends the lookup rather than falling through to the
// plain key a same-named member call shares.
func lookupReuseVal(reuse map[reuseKey]*reuseVal, e *graph.Edge) *reuseVal {
	if e == nil || !graph.IsUnresolvedTarget(e.To) || e.Meta[graph.JSLexicalBindingMeta] != nil {
		return nil
	}
	if e.Meta != nil && (e.Meta["via"] == "store-factory" || e.Meta["ref_context"] == "vue_import") {
		return nil
	}
	if kotlinImportedCall(e) {
		return nil // the import may be new, and the captured link made without it
	}
	if methodArgument(e) {
		return nil // it goes where its call goes now
	}
	ambient := e.Meta[graph.JSAmbientShadowMeta]
	if ambient != nil && ambient != graph.JSShadowModule {
		return nil
	}
	raw := graph.UnresolvedName(e.To)
	recv := edgeReceiverType(e)
	isBareCall := e.Kind == graph.EdgeCalls && recv == "" && (e.Meta == nil || e.Meta["via"] == nil) &&
		raw != "" && !strings.Contains(raw, ".") && !strings.Contains(raw, "::")
	if ambient == graph.JSShadowModule {
		if !isBareCall {
			return nil
		}
		return reuse[reuseKey{from: e.From, kind: e.Kind, name: raw, jsScope: jsScopeModuleShadow}]
	}
	if isBareCall {
		if v, ok := reuse[reuseKey{from: e.From, kind: e.Kind, name: raw, jsScope: jsScopeExact}]; ok {
			return v
		}
	}
	name := reuseIdentifier(raw)
	if name == "" {
		return nil
	}
	q := edgeBindingQualifier(e)
	key := reuseKey{from: e.From, kind: e.Kind, recv: recv, qualifier: q.reuseKey(), name: name}
	v, known := reuse[key]
	if !known && q.pythonImport != "" {
		// The type check adds the method that `Class.method()` calls as a link
		// of its own, without the import path. It still holds if the caller
		// used the same import before.
		if _, same := reuse[pythonImportSeenKey(e, q)]; same {
			q.pythonImport, q.pythonAttr = "", false
			key.qualifier = q.reuseKey()
			v = reuse[key]
		}
	}
	if !known && recv != "" {
		// The type check also adds the method of a call that the rules for names
		// have left open, without the receiver type of the call. The method has it.
		key.recv = ""
		if added := reuse[key]; added != nil && added.origin == graph.OriginLSPResolved && stringMeta(added.target.Meta, "receiver") == recv {
			v = added
		}
	}
	if v != nil && (otherGoForm(e, v.target) || goReuseFormMismatch(e, v.semanticMeta) || slices.Contains(v.openAt, e.Line)) {
		return nil
	}
	return v
}

// goReuseFormMismatch keeps a Go call from stealing a same-caller binding that
// was written with another package. priorMeta is the Meta of that binding, with
// the package in go_selector or go_import. Bindings are looked up by name, so
// `log.Error` and `web.Error` look alike, and so does a bare `Error`. A binding
// without such a note may still be taken.
func goReuseFormMismatch(e *graph.Edge, priorMeta map[string]any) bool {
	if !strings.HasSuffix(e.FilePath, ".go") || len(priorMeta) == 0 {
		return false
	}
	name := graph.UnresolvedName(e.To)
	written, qualified := strings.CutPrefix(name, "extern::")
	if !qualified && strings.ContainsAny(name, ".:") {
		return false
	}
	for _, key := range reuseCarriedMetaKeys {
		if noted := priorMeta[key]; noted != nil && (!qualified || noted != written) {
			return true
		}
	}
	return false
}

// otherGoForm reports a pending Go reference that is written in a form which
// never means this target. The name alone does not tell: a function may use a
// variable `key` next to `entry.key`, or append next to `list.append`. A member
// is never a variable of the function, a builtin or a function of the package
// itself, and a bare name is never a method or a field.
func otherGoForm(e *graph.Edge, target *graph.Node) bool {
	if !strings.HasSuffix(e.FilePath, ".go") {
		return false
	}
	name := graph.UnresolvedName(e.To)
	switch target.Kind {
	case graph.KindFunction:
		if strings.HasPrefix(name, "*.") && path.Dir(target.FilePath) == path.Dir(e.FilePath) {
			return true
		}
		if strings.HasPrefix(name, "extern::") {
			if pkg, _ := target.Meta[graph.MetaGoPackage].(string); strings.HasSuffix(target.FilePath, "_test.go") && strings.HasSuffix(pkg, "_test") {
				return true
			}
		}
		return false
	case graph.KindLocal, graph.KindParam, graph.KindBuiltin:
		return strings.HasPrefix(name, "*.")
	case graph.KindMethod, graph.KindField:
		return !strings.ContainsAny(name, ".:")
	}
	return false
}

// applyReuseVal points a pending edge at a captured resolution. The re-export
// stamps a bind carries are those of the reference its edge stood for: one
// edge stands for the references of a line that land on one definition. They
// stay only on the reference that waits on the same placeholder.
func applyReuseVal(e *graph.Edge, v *reuseVal) {
	spelled := e.To
	defer func() {
		if stub := stringMeta(e.Meta, graph.PyReexportStubMeta); stub != "" && stub != spelled {
			delete(e.Meta, graph.PyReexportStubMeta)
			delete(e.Meta, graph.PyReexportViaMeta)
		}
	}()
	e.To = v.to
	e.Confidence = v.confidence
	e.ConfidenceLabel = v.confLabel
	e.Origin = v.origin
	e.Tier = v.tier
	applyReuseResolutionTag(e, v.resolution)
	applyReuseSemanticMeta(e, v.semanticMeta)
	applyReuseJSBindingMeta(e, v)
}

// applyReuseResolutionTag re-stamps a reused edge with its captured tag.
func applyReuseResolutionTag(e *graph.Edge, res string) {
	if res == "" {
		return
	}
	if e.Meta == nil {
		e.Meta = map[string]any{}
	}
	e.Meta["resolution"] = res
}

// plainReuseKey is the source-side shape both recordReuseEdge and
// recordDeletedReuseKeys claim for a resolved edge.
func plainReuseKey(e *graph.Edge, target *graph.Node) reuseKey {
	return reuseKey{
		from:      e.From,
		kind:      e.Kind,
		recv:      edgeReceiverType(e),
		qualifier: edgeBindingQualifier(e).reuseKey(),
		name:      reuseTargetName(e, target),
	}
}

// lineReuseKey identifies one call inside an unchanged deletion importer.
// The plain reuse key has no line, so two same-named calls share it. Poisoning
// that key after a deletion must not drop the surviving call: the importer's
// bytes did not change, so the line and the receiver evidence still name it.
type lineReuseKey struct {
	from string
	line int
	kind graph.EdgeKind
	name string
	recv string
}

func lineReuseRecv(e *graph.Edge) string {
	if e == nil {
		return ""
	}
	if recv := edgeReceiverType(e); recv != "" {
		return recv
	}
	if path := stringMeta(e.Meta, "php_property_path"); path != "" {
		return "php:" + path
	}
	// A self-field call has no receiver_type until the Rust scope pass.
	// The field expression is on both the prior bind and the fresh edge.
	if expr := stringMeta(e.Meta, "rust_recv_expr"); expr != "" {
		return "rust:" + expr
	}
	// The plain key tells same-named methods apart by the receiver as spelled
	// (staticReceiver); so does the line key, or the one link left on a line
	// whose other call lost its target (`Causes.getCause(t)` beside
	// `ExceptionUtils.getCause(t)` once ExceptionUtils is deleted) goes to
	// whichever call asks first. PHP keeps its own path above.
	switch ExtractorLangForFile(e.FilePath) {
	case "csharp", "java", "kotlin", "python":
		if name := stringMeta(e.Meta, "receiver_name"); name != "" {
			return "name:" + name
		}
	}
	return ""
}

func lineReuseName(e *graph.Edge, target *graph.Node) string {
	if target != nil && target.Name != "" {
		return target.Name
	}
	if e == nil {
		return ""
	}
	if raw := graph.UnresolvedName(e.To); raw != "" {
		// Plain reuse refuses rust_self_field so the Rust scope pass
		// re-resolves the field. An unchanged deletion importer still
		// needs the method name: with two types of that field's name the
		// scope pass cannot put the surviving call back.
		if method := rustSelfFieldMethod(raw); method != "" {
			return method
		}
		return reuseIdentifier(raw)
	}
	name := e.To
	if i := strings.LastIndex(name, "::"); i >= 0 {
		name = name[i+2:]
	}
	if i := strings.LastIndex(name, "."); i >= 0 {
		name = name[i+1:]
	}
	return name
}

func lookupLineReuse(lines map[lineReuseKey]*reuseVal, e *graph.Edge) *reuseVal {
	if len(lines) == 0 || e == nil || e.Line <= 0 || !graph.IsUnresolvedTarget(e.To) || methodArgument(e) {
		return nil
	}
	name := lineReuseName(e, nil)
	if name == "" {
		return nil
	}
	return lines[lineReuseKey{from: e.From, line: e.Line, kind: e.Kind, name: name, recv: lineReuseRecv(e)}]
}

// confirmedCallSite is one semantic confirmation, keyed by caller, line, and
// method name. A confirmed call does not hide an unconfirmed same-line call of
// another method. A line with two calls of one name keeps both when the prior
// source is available to count them.
type confirmedCallSite struct {
	from string
	line int
	name string
}

// isSemanticConfirmedCall reports an EdgeCalls edge that a semantic provider
// confirmed or added.
func isSemanticConfirmedCall(e *graph.Edge) bool {
	if e == nil || e.Kind != graph.EdgeCalls {
		return false
	}
	if e.Origin == graph.OriginLSPResolved || e.Origin == graph.OriginLSPDispatch {
		return true
	}
	return stringMeta(e.Meta, "semantic_source") != ""
}

// confirmedCallSites collects the sites where outByNode holds at least one
// semantic-confirmed EdgeCalls edge. The answer is only used to hide an
// override fan-out, so a file with no such fan-out skips the source scan.
// With source, a site is recorded only when that line contains exactly one
// call of the confirmed method: a second call of the same name may be the
// unconfirmed one, and its fan-out must still poison reuse. Without source,
// the site is still keyed by method name so a confirmed call does not hide a
// different method on the same line.
func confirmedCallSites(nodes []*graph.Node, outByNode map[string][]*graph.Edge, nodesByID map[string]*graph.Node, lines *sourceLines) map[confirmedCallSite]struct{} {
	if !fileHasOverrideFanout(nodes, outByNode) {
		return nil
	}
	var sites map[confirmedCallSite]struct{}
	for _, n := range nodes {
		if n == nil {
			continue
		}
		for _, e := range outByNode[n.ID] {
			if e == nil || e.Line <= 0 || !isSemanticConfirmedCall(e) {
				continue
			}
			name := lineReuseName(e, nodesByID[e.To])
			if name == "" {
				continue
			}
			if lines != nil && lines.methodCallCount(e.Line, name) != 1 {
				continue
			}
			if sites == nil {
				sites = make(map[confirmedCallSite]struct{})
			}
			sites[confirmedCallSite{from: e.From, line: e.Line, name: name}] = struct{}{}
		}
	}
	return sites
}

// fileHasOverrideFanout reports an unconfirmed override-dispatch edge. Go and
// TypeScript confirmations do not need a source scan when the file has none.
func fileHasOverrideFanout(nodes []*graph.Node, outByNode map[string][]*graph.Edge) bool {
	for _, n := range nodes {
		if n == nil {
			continue
		}
		for _, e := range outByNode[n.ID] {
			if e == nil || e.Kind != graph.EdgeCalls || e.Meta == nil {
				continue
			}
			if e.Meta["dispatch"] == "override" && !isSemanticConfirmedCall(e) {
				return true
			}
		}
	}
	return false
}

// isShadowedOverrideDispatchFanout reports an unconfirmed override-dispatch
// fan-out edge (PHP/Java Meta["dispatch"] == "override") at a call site where
// a semantic provider confirmed the target. Both lsp/provider.go and tstypes
// confirm the declared target in place (or add it) and leave the sibling
// fan-out edges at their heuristic tier; those siblings must not poison reuse
// or prior-binding carry of the confirmed target at the same site.
func isShadowedOverrideDispatchFanout(e *graph.Edge, confirmed map[confirmedCallSite]struct{}, nodesByID map[string]*graph.Node) bool {
	if len(confirmed) == 0 || e == nil || e.Kind != graph.EdgeCalls || e.Line <= 0 || e.Meta == nil {
		return false
	}
	if e.Meta["dispatch"] != "override" || isSemanticConfirmedCall(e) {
		return false
	}
	name := lineReuseName(e, nodesByID[e.To])
	if name == "" {
		return false
	}
	_, ok := confirmed[confirmedCallSite{from: e.From, line: e.Line, name: name}]
	return ok
}

// overrideFanoutBesideBoundCallLines reports an unconfirmed override fan-out that
// shares a call with a resolved bind of the same method and property path.
// A deletion reparse can restore those siblings after the surviving bind has
// lost semantic confirmation. The siblings must not poison the plain reuse
// key, or the next save drops the bind. A line with two calls of that name
// keeps the fan-out, and a fan-out whose property path differs stays visible
// so an untyped call on the same line still re-resolves.
func overrideFanoutBesideBoundCallLines(e *graph.Edge, outs []*graph.Edge, nodesByID map[string]*graph.Node, lines *sourceLines) bool {
	if e == nil || e.Kind != graph.EdgeCalls || e.Line <= 0 || e.Meta == nil {
		return false
	}
	if e.Meta["dispatch"] != "override" || isSemanticConfirmedCall(e) {
		return false
	}
	name := lineReuseName(e, nodesByID[e.To])
	path := stringMeta(e.Meta, "php_property_path")
	if name == "" || path == "" {
		return false
	}
	if lines != nil && lines.methodCallCount(e.Line, name) != 1 {
		return false
	}
	for _, other := range outs {
		if other == nil || other == e || other.Kind != graph.EdgeCalls || other.From != e.From || other.Line != e.Line {
			continue
		}
		if graph.IsUnresolvedTarget(other.To) {
			continue
		}
		if other.Meta != nil && other.Meta["dispatch"] == "override" && !isSemanticConfirmedCall(other) {
			continue
		}
		if lineReuseName(other, nodesByID[other.To]) != name {
			continue
		}
		if other.Meta != nil && stringMeta(other.Meta, "php_property_path") == path {
			return true
		}
	}
	return false
}

// sourceLines indexes newline offsets once so a later line lookup does not
// walk the file from the start.
type sourceLines struct {
	src    []byte
	starts []int
}

func indexSourceLines(src []byte) *sourceLines {
	if len(src) == 0 {
		return nil
	}
	starts := make([]int, 1, 1+len(src)/32)
	for i, c := range src {
		if c == '\n' {
			starts = append(starts, i+1)
		}
	}
	return &sourceLines{src: src, starts: starts}
}

func (s *sourceLines) text(line int) string {
	if s == nil || line <= 0 || line > len(s.starts) {
		return ""
	}
	start := s.starts[line-1]
	end := len(s.src)
	if line < len(s.starts) {
		end = s.starts[line] - 1
	}
	if start > end {
		return ""
	}
	return string(s.src[start:end])
}

func (s *sourceLines) methodCallCount(line int, name string) int {
	text := s.text(line)
	if text == "" || name == "" {
		return 0
	}
	count := 0
	for i := 0; i+len(name) <= len(text); i++ {
		if text[i:i+len(name)] != name {
			continue
		}
		if i > 0 && identByte(text[i-1]) {
			continue
		}
		j := i + len(name)
		if j < len(text) && identByte(text[j]) {
			continue
		}
		for j < len(text) && (text[j] == ' ' || text[j] == '\t') {
			j++
		}
		if j < len(text) && text[j] == '(' {
			count++
		}
	}
	return count
}

func identByte(b byte) bool {
	return b == '_' || b >= '0' && b <= '9' || b >= 'A' && b <= 'Z' || b >= 'a' && b <= 'z'
}

func fileSemanticFingerprint(nodes []*graph.Node) string {
	for _, n := range nodes {
		if n != nil && n.Kind == graph.KindFile {
			return stringMeta(n.Meta, sourceSemanticFingerprintMeta)
		}
	}
	return ""
}

func fileMetadataFingerprint(nodes []*graph.Node) string {
	for _, n := range nodes {
		if n != nil && n.Kind == graph.KindFile {
			return stringMeta(n.Meta, sourceMetadataFingerprintMeta)
		}
	}
	return ""
}

// fileLinesUnchanged reports that prior edges still sit on the lines the fresh
// extraction will use. The semantic fingerprint ignores line numbers, so a
// blank-line shift can keep it and still move every later line. The metadata
// fingerprint includes those lines.
func fileLinesUnchanged(prior, fresh []*graph.Node) bool {
	semantic := fileSemanticFingerprint(prior)
	metadata := fileMetadataFingerprint(prior)
	return semantic != "" && metadata != "" &&
		semantic == fileSemanticFingerprint(fresh) &&
		metadata == fileMetadataFingerprint(fresh)
}

// fanoutSourceLines indexes src once when the file has override fan-out.
// A file with no fan-out does not need the line counts.
func fanoutSourceLines(nodes []*graph.Node, outByNode map[string][]*graph.Edge, src []byte) *sourceLines {
	if len(src) == 0 || !fileHasOverrideFanout(nodes, outByNode) {
		return nil
	}
	return indexSourceLines(src)
}

// priorCallSource returns src only when it is the source the prior edges were
// recorded from. A changed file's new lines must not decide whether an old
// call site was unique.
func priorCallSource(unchanged bool, src []byte) []byte {
	if !unchanged {
		return nil
	}
	return src
}

// stagePriorLinesStable reports that a batch stage's prior edges still match
// the source about to be reused. Semantic equality alone is not enough: that
// fingerprint ignores line numbers.
func stagePriorLinesStable(stage *incrementalBatchStage) bool {
	if stage == nil {
		return false
	}
	return stage.storedGraph.semantic != "" && stage.storedGraph.metadata != "" &&
		stage.probe.fingerprints.semantic == stage.storedGraph.semantic &&
		stage.probe.fingerprints.metadata == stage.storedGraph.metadata
}

// captureIncrementalState snapshots, in one walk of the file's outgoing edges:
//   - reuse: resolved in-repo edges keyed by source shape, so an unchanged
//     reference recovers its exact target (ambiguous keys poisoned to nil).
//   - priorUnresolved: shallow copies of the edges that were still unresolved,
//     so the resolver's forward pass can skip re-trying them (they point at
//     stubs the incoming pass binds when a target appears).
//   - vis: the file's using-visibility stamp at snapshot time — callers must
//     drop BOTH captures when the re-parsed file's stamp differs (the key
//     carries no visibility evidence, so reuse across a using edit would
//     restore verdicts the new visibility refuses).
//
// external:: edges are neither reused nor skipped here: they are not
// IsUnresolvedTarget, so the resolver already leaves them alone.
func captureIncrementalState(g graph.Store, graphPath string) (reuse map[reuseKey]*reuseVal, priorUnresolved []*graph.Edge, vis csharpVisibilityStamp) {
	return captureIncrementalStateSrc(g, graphPath, nil)
}

func captureIncrementalStateSrc(g graph.Store, graphPath string, src []byte) (reuse map[reuseKey]*reuseVal, priorUnresolved []*graph.Edge, vis csharpVisibilityStamp) {
	reuse = map[reuseKey]*reuseVal{}
	nodes := g.GetFileNodes(graphPath)
	vis = csharpVisibilityStampForNodes(nodes)
	ids := make([]string, 0, len(nodes))
	for _, n := range nodes {
		if n != nil {
			ids = append(ids, n.ID)
		}
	}
	byNode := graph.OutEdgesForNodes(g, ids)
	// Resolve every reusable target in one bounded lookup. The old point lookup
	// below made this path one SQLite query per resolved reference in the edited
	// file, which dominates warm/partial saves for generated or call-heavy code.
	targetIDSet := make(map[string]struct{})
	for _, n := range nodes {
		if n == nil {
			continue
		}
		for _, e := range byNode[n.ID] {
			if reuseKeyClaimant(e) {
				targetIDSet[e.To] = struct{}{}
			}
		}
	}
	targetIDs := make([]string, 0, len(targetIDSet))
	for id := range targetIDSet {
		targetIDs = append(targetIDs, id)
	}
	var targets map[string]*graph.Node
	if len(targetIDs) > 0 {
		targets = g.GetNodesByIDs(targetIDs)
	}
	lines := fanoutSourceLines(nodes, byNode, src)
	confirmed := confirmedCallSites(nodes, byNode, targets, lines)
	for _, n := range nodes {
		if n == nil {
			continue
		}
		for _, e := range byNode[n.ID] {
			if e == nil || e.To == "" || canonicalPartialForeignEdge(n, e) {
				continue
			}
			notePythonImport(reuse, e)
			notePythonReexportWait(reuse, e)
			if graph.IsUnresolvedTarget(e.To) {
				prior := *e
				priorUnresolved = append(priorUnresolved, &prior)
				poisonUnresolvedJSReuseEdge(reuse, e)
				continue
			}
			if !reuseKeyClaimant(e) || isShadowedOverrideDispatchFanout(e, confirmed, targets) || overrideFanoutBesideBoundCallLines(e, byNode[n.ID], targets, lines) {
				continue
			}
			tgt := targets[e.To]
			if tgt == nil || tgt.Name == "" {
				continue
			}
			// Keep importer-owned markers even though this path does not
			// carry semantic confirmation. A bare Go call must not inherit
			// the previous selector's target.
			recordReuseEdge(reuse, e, tgt, false)
		}
	}
	return reuse, priorUnresolved, vis
}

// applyResolvedOutEdges pre-resolves freshly extracted unresolved edges that
// match a captured resolution, BEFORE they are added to the graph (so no edge
// re-keying is needed). Returns how many edges were reused.
//
// newIDs holds the IDs of the nodes about to be re-added by the caller's
// AddBatch. It exists for the same-file case: when a call's target lives in the
// re-parsed file, eviction removed the target node before this runs, so a bare
// point lookup for v.to would miss and the edge would fall through to a full
// re-resolve — which rebinds the target correctly but drops its origin/tier to
// the resolver's heuristic default. Because node IDs are file::Name (line- and
// content-independent), a same-file target re-appears under an identical ID, so
// "present in newIDs" recovers exactly the reuse that a not-yet-added target
// would otherwise lose. A target absent from BOTH the graph and newIDs was
// genuinely deleted and is still skipped.
func applyResolvedOutEdges(g graph.Store, edges []*graph.Edge, idx map[reuseKey]*reuseVal, newIDs map[string]struct{}) int {
	return applyResolvedOutEdgesRestoring(g, edges, idx, newIDs, nil)
}

func applyResolvedOutEdgesRestoring(g graph.Store, edges []*graph.Edge, idx map[reuseKey]*reuseVal, newIDs map[string]struct{}, lines map[lineReuseKey]*reuseVal) int {
	if len(idx) == 0 && len(lines) == 0 {
		return 0
	}
	// Determine the small set of captured targets actually referenced by this
	// extraction, then check their existence once. Same-file targets are about
	// to be re-added and deliberately do not need a store lookup.
	type match struct {
		edge *graph.Edge
		val  *reuseVal
	}
	var matches []match
	targetIDSet := make(map[string]struct{})
	for _, e := range edges {
		v := lookupReuseVal(idx, e)
		if v == nil {
			v = lookupLineReuse(lines, e)
		}
		if v == nil {
			continue // miss, poisoned key, or a target a global pass owns
		}
		matches = append(matches, match{edge: e, val: v})
		if _, reAdded := newIDs[v.to]; !reAdded {
			targetIDSet[v.to] = struct{}{}
		}
	}
	targetIDs := make([]string, 0, len(targetIDSet))
	for id := range targetIDSet {
		targetIDs = append(targetIDs, id)
	}
	var existingTargets map[string]struct{}
	if len(targetIDs) > 0 {
		existingTargets = graph.LookupExistingNodeIDs(g, targetIDs)
	}
	var retargeted []graph.EdgeReindex
	for _, m := range matches {
		if _, exists := existingTargets[m.val.to]; !exists {
			if _, reAdded := newIDs[m.val.to]; !reAdded {
				continue // captured target genuinely deleted since the snapshot
			}
			// Same-file target: evicted above, re-added by AddBatch below under
			// an identical ID — reuse its prior resolution and provenance tier.
		}
		oldTo := m.edge.To
		applyReuseVal(m.edge, m.val)
		retargeted = append(retargeted, graph.EdgeReindex{Edge: m.edge, OldTo: oldTo})
	}
	// As in applyResolvedOutEdgesFromView.
	resolver.RepointPlaceholderSourcesInBatch(edges, retargeted)
	return len(retargeted)
}

// csharpVisibilityStamp canonicalises the file-node using stamps that
// price C# visibility verdicts. The reuse key is source-side shape only
// — it carries no evidence about the usings a captured extension bind
// was narrowed under — so a stamp change must drop the whole snapshot:
// reuse would restore a target the new usings refuse, and the prior-
// unresolved skip would park a call the new usings can bind. The types a
// Java file imports one by one count for the same reason: they decide what
// a type name binds to. Files of other languages carry none of these keys
// and always stamp to the zero value.
type csharpVisibilityStamp struct {
	all     string // every using or import stamp, canonicalised
	globals string // the global_usings component alone (compilation-scoped)
}

func csharpVisibilityStampFromMeta(meta map[string]any) csharpVisibilityStamp {
	if len(meta) == 0 {
		return csharpVisibilityStamp{}
	}
	section := func(key string) string {
		var vals []string
		switch v := meta[key].(type) {
		case []string:
			vals = append(vals, v...)
		case []any:
			for _, u := range v {
				if s, ok := u.(string); ok {
					vals = append(vals, s)
				}
			}
		}
		sort.Strings(vals)
		return strings.Join(vals, "\x1f")
	}
	// Both compilation-scoped forms ride the globals component — an edit
	// to either re-prices every dependent file of the unit.
	globals := section("global_usings")
	if gs := section("global_using_static"); gs != "" {
		globals += "\x1e" + gs
	}
	all := strings.Join([]string{
		section("usings"), globals, section("using_static"), section("scoped_usings"),
		section("java_imports"),
	}, "\x1e")
	if all == "\x1e\x1e\x1e\x1e" {
		all = ""
	}
	return csharpVisibilityStamp{all: all, globals: globals}
}

// csharpVisibilityStampForNodes stamps the file node of an extraction
// result (or a prior-nodes snapshot).
func csharpVisibilityStampForNodes(nodes []*graph.Node) csharpVisibilityStamp {
	for _, n := range nodes {
		if n != nil && n.Kind == graph.KindFile {
			return csharpVisibilityStampFromMeta(n.Meta)
		}
	}
	return csharpVisibilityStamp{}
}

// restubCSharpExtensionBinds rewrites the resolved extension-method
// out-edges of the given files back to unresolved member stubs so a
// scoped re-resolve re-runs the type-directed extension rule under the
// CURRENT visibility. Extension binds are the re-priced set here;
// visibility also feeds type-reference narrowing, whose already-
// resolved edges are NOT restubbed (known simplification — a global
// using swap between same-named types keeps the old type-ref target
// until the referencing file is next edited). Same simplification for a
// directive ADDED to a warm store: a receiverless call the locality
// cascade already bound (untagged) is not re-priced by the new
// `global using static` until its file is next edited or the store is
// rebuilt. The edges keep their receiver stamps and the tag, which
// routes them straight back through their rule.
func (idx *Indexer) restubCSharpExtensionBinds(files []string) []string {
	var batch []graph.EdgeReindex
	for _, f := range files {
		nodes := idx.graph.GetFileNodes(f)
		if len(nodes) == 0 {
			continue
		}
		ids := make([]string, 0, len(nodes))
		for _, n := range nodes {
			if n != nil {
				ids = append(ids, n.ID)
			}
		}
		byNode := graph.OutEdgesForNodes(idx.graph, ids)
		var extEdges []*graph.Edge
		targetIDSet := map[string]struct{}{}
		for _, id := range ids {
			for _, e := range byNode[id] {
				if e == nil || e.Meta == nil || e.To == "" || graph.IsUnresolvedTarget(e.To) {
					continue
				}
				// The using-static bind of a receiverless call is priced
				// by the same visibility — a `global using static` swap
				// re-prices it exactly like an extension bind.
				if res, _ := e.Meta["resolution"].(string); res != "extension_method" && res != "using_static" {
					continue
				}
				extEdges = append(extEdges, e)
				targetIDSet[e.To] = struct{}{}
			}
		}
		if len(extEdges) == 0 {
			continue
		}
		targetIDs := make([]string, 0, len(targetIDSet))
		for id := range targetIDSet {
			targetIDs = append(targetIDs, id)
		}
		targets := idx.graph.GetNodesByIDs(targetIDs)
		for _, e := range extEdges {
			tgt := targets[e.To]
			if tgt == nil || tgt.Name == "" {
				continue
			}
			oldTo := e.To
			graph.StashRestubProvenance(e)
			e.To, _ = restubStubForEdge(e, tgt, graph.UnresolvedMarker+tgt.Name)
			batch = append(batch, graph.EdgeReindex{Edge: e, OldTo: oldTo})
		}
	}
	return idx.applyParkingReindexes(batch)
}

// reresolveCSharpGlobalUsingDependents re-resolves the files a
// global-using edit is visible to: a `global using` is compilation-
// scoped, so editing one changes every dependent file's visibility
// without touching the files themselves — nothing else re-prices their
// extension binds. Rare by nature (a Usings.cs edit), so the unit-wide
// re-resolve is the correctness cost, not a hot path.
func (idx *Indexer) reresolveCSharpGlobalUsingDependents(changed []string, exclude map[string]struct{}, batch *reparsePendingEnrichmentBatch) {
	if len(changed) == 0 {
		return
	}
	depSet := map[string]struct{}{}
	for _, f := range changed {
		for _, dep := range idx.resolver.CSharpGlobalUsingDependents(f) {
			if _, own := exclude[dep]; !own {
				depSet[dep] = struct{}{}
			}
		}
	}
	if len(depSet) == 0 {
		return
	}
	deps := make([]string, 0, len(depSet))
	for dep := range depSet {
		deps = append(deps, dep)
	}
	sort.Strings(deps)
	batch.recordDropped(idx.restubCSharpExtensionBinds(deps))
	// The changed files ride along so the resolve entry reconciles THEIR
	// stamps before the dependents re-narrow. On a non-deferred save
	// their pending edges were already resolved and they hit the
	// no-pending early return; on a deferred batch they resolve here,
	// and the later catch-up naming them becomes the cheap no-op.
	resolveList := deps
	for _, f := range changed {
		if _, dup := depSet[f]; !dup {
			resolveList = append(resolveList, f)
		}
	}
	idx.observeIncrementalCatchup("resolve", resolveList)
	if batch != nil {
		batch.csharpDependentsResolved = true
	}
	batch.recordResolveStats(idx.resolver.ResolveFilesAndIncoming(resolveList))
}

// canonicalPartialForeignEdge reports an outgoing row that a C# partial merge
// parked on the canonical type even though another file recorded it. Reusing
// that row while saving the canonical file would copy the other part's link
// onto this file's fresh edges. Other languages keep their existing reuse.
func canonicalPartialForeignEdge(n *graph.Node, e *graph.Edge) bool {
	if n == nil || e == nil || e.FilePath == "" || n.FilePath == "" || e.FilePath == n.FilePath {
		return false
	}
	partial, _ := n.Meta["partial"].(bool)
	return partial && n.Language == "csharp"
}

// reuseKeyClaimant reports a resolved edge whose target name claims its reuse
// key, reusable or not. reuseKey cannot tell a bare call bound through an
// import or a lexical scope from a same-named member call, so a bound edge that
// is not itself reusable must still make its key ambiguous; otherwise the one
// remaining candidate is copied onto the bound call.
func reuseKeyClaimant(e *graph.Edge) bool {
	return e != nil && e.To != "" && !graph.IsUnresolvedTarget(e.To) && !strings.HasPrefix(e.To, "external::")
}

// reusableResolvedEdge reports a bind the plain reuse key may carry. An exact
// JS/TS bind or a scope-shadowed call is not: the plain key names the
// implementation, not the caller's binding or scope, so it only poisons the
// plain key. recordReuseEdge captures the exact and module-shadow binds under
// their own scoped keys (jsScopeExact, jsScopeModuleShadow) instead.
// A Rust import can change providers while the call itself is unchanged.
// Neither the reuse key nor the same-line carry encodes the use tree.
func rustImportedCall(e *graph.Edge) bool {
	return e.Kind == graph.EdgeCalls && (e.Meta["resolution"] == "rust_use" || e.CrossRepo && (e.Meta["rust_bare_call"] == true || e.Meta["rust_path"] != nil))
}

// kotlinImportedCall reports a Kotlin call of a name that its file imports. The
// import decides its target, and an edit can change the import alone.
func kotlinImportedCall(e *graph.Edge) bool {
	return e.Meta["kotlin_import"] != nil
}

// methodArgument reports an argument of a method call. Its link names the
// argument and the method, but not the receiver, which an edit can change alone.
func methodArgument(e *graph.Edge) bool {
	return e.Kind == graph.EdgeArgOf && strings.HasPrefix(graph.UnresolvedName(e.To), "*.")
}

func reusableResolvedEdge(e *graph.Edge) bool {
	if e == nil || e.To == "" || rustImportedCall(e) || kotlinImportedCall(e) {
		return false
	}
	if _, exact := e.Meta[graph.JSBindingNameMeta]; exact {
		return false // the reuse key names the implementation, not the caller's binding
	}
	if e.Meta[graph.JSBindingModuleMeta] != nil {
		return false // recompute an import's reverse module key along with its target
	}
	if graph.IsUnresolvedTarget(e.To) || strings.HasPrefix(e.To, "external::") {
		return false
	}
	// Lexical shadows, module shadows, and local require() bindings depend on
	// enclosing-scope declarations that reuseKey does not encode; always re-resolve them.
	if e.Meta[graph.JSLexicalBindingMeta] != nil || e.Meta[graph.JSAmbientShadowMeta] != nil {
		return false
	}
	if e.Meta != nil && (e.Meta["via"] == "store-factory" || e.Meta["ref_context"] == "vue_import") {
		return false
	}
	return true
}

func edgeReceiverType(e *graph.Edge) string {
	if e == nil || e.Meta == nil {
		return ""
	}
	if rt, ok := e.Meta["receiver_type"].(string); ok {
		return rt
	}
	// Builtin receivers ride their own stamp (kept out of receiver_type
	// for the receiver-gate passes). The reuse key must see the same
	// evidence fresh resolution acts on — blind reuse would re-pin a
	// stale typed bind after an edit changes the local's builtin type.
	if rb, ok := e.Meta["receiver_builtin"].(string); ok {
		return rb
	}
	// A bare Rust call cannot reuse an untyped selector's method, even
	// when the edit preserves the caller, line and trailing name.
	if e.Meta["rust_bare_call"] == true {
		return "rust:bare"
	}
	// A Python call on an object is kept off module-level functions, so its
	// key must not share the binding a module-qualified call of the same name
	// from the same caller resolved to.
	if v, _ := e.Meta["py_object_receiver"].(bool); v {
		return "py:object"
	}
	// A bare C++ call in a method looks in the caller's class first, so its key
	// must not share the binding of `::size()` or `other.size()`.
	if e.Meta["scope_kind"] == "unqualified" {
		return "cpp:bare"
	}
	// `fmt::format()` and `text::format()` are different functions, and
	// `using namespace` decides which `detail::format()` is meant.
	if q, _ := e.Meta["scope_qualifier"].(string); q != "" {
		around, _ := e.Meta["scope_lookup"].(string)
		return "cpp::" + q + "|" + around
	}
	// So are the methods in `Reader(1).size()` and `Writer(1).size()`.
	if made, _ := e.Meta["scope_temporary"].(string); made != "" {
		around, _ := e.Meta["scope_lookup"].(string)
		return "cpp:temporary:" + made + "|" + around
	}
	return ""
}

// bindingQualifier is extractor evidence that survives resolution even after
// an unresolved target has been replaced by a symbol ID.
type bindingQualifier struct {
	factory, rustPath, rustReceiver, rustReceiverExpr string
	rustChainRoot                                     string
	storeBinding, refContext, staticReceiver          string
	swiftImports                                      string
	rustParentGlob                                    bool
	// Resolution replaces the extern target with a node ID. Keep the Python
	// import path so a different module's same-named symbol gets a fresh lookup.
	pythonImport string
	pythonAttr   bool
	// The same for the module that a Lua receiver requires.
	luaModule string
	// The class name and source line can stay identical while its import moves.
	// Compare the module for both same-line carry and resolved-edge reuse.
	parentImport string
	goBareParent bool
	// receiverSelf separates a Python self./cls. call from a call typed
	// by an annotation of the same name in the same caller: the resolver
	// binds the first to the caller's own file and may leave the second
	// unresolved, so they must not share a reused binding.
	receiverSelf bool
}

func edgeBindingQualifier(e *graph.Edge) bindingQualifier {
	q := bindingQualifier{
		factory:          stringMeta(e.Meta, "receiver_expr"),
		rustPath:         stringMeta(e.Meta, "rust_path"),
		rustReceiver:     stringMeta(e.Meta, "rust_recv"),
		rustReceiverExpr: stringMeta(e.Meta, "rust_recv_expr"),
		rustChainRoot:    stringMeta(e.Meta, "rust_chain_root"),
		storeBinding:     stringMeta(e.Meta, "store_binding"),
		refContext:       stringMeta(e.Meta, "ref_context"),
		staticReceiver:   staticReceiver(e),
		swiftImports:     stringMeta(e.Meta, "swift_imports"),
		pythonImport:     stringMeta(e.Meta, "py_import_path"),
		luaModule:        stringMeta(e.Meta, graph.LuaModuleMeta),
		parentImport:     stringMeta(e.Meta, graph.ParentImportMeta),
		goBareParent:     e.Meta[graph.GoBareParentMeta] == true,
		pythonAttr:       e.Meta["py_import_attr"] == true,
		rustParentGlob:   e.Meta["rust_parent_glob"] == true,
		receiverSelf:     e.Meta["receiver_self"] == true,
	}
	// Async descriptors replace ordinary receiver expressions and use
	// their own pipe-delimited grammar. Never reuse a previous factory.
	if expr := stringMeta(e.Meta, "rust_async_recv_expr"); expr != "" {
		q.rustReceiverExpr = expr
	}
	return q
}

// staticReceiver separates same-named methods when the extractor knows the
// receiver spelling but not its type. JS and TS also stamp receiver_name on
// local variables: renaming one must not discard a confirmed call.
func staticReceiver(e *graph.Edge) string {
	if e.Meta == nil {
		return ""
	}
	switch ExtractorLangForFile(e.FilePath) {
	case "csharp", "java", "kotlin", "python":
		return stringMeta(e.Meta, "receiver_name")
	case "ruby":
		return stringMeta(e.Meta, "recv_const")
	case "php":
		return stringMeta(e.Meta, "scope_kind")
	}
	return ""
}

// reuseKey keeps the ordinary map key small enough to store inline. Most
// edges have no qualifier. For the others, each field's length preserves
// both its boundary and any separator bytes in the original evidence.
func (q bindingQualifier) reuseKey() string {
	if q == (bindingQualifier{}) {
		return ""
	}
	var scratch [128]byte
	key := scratch[:0]
	for _, field := range [...]string{q.factory, q.rustPath, q.rustReceiver, q.rustReceiverExpr, q.rustChainRoot, q.storeBinding, q.refContext, q.staticReceiver, q.pythonImport, q.swiftImports, q.parentImport, q.luaModule} {
		key = binary.AppendUvarint(key, uint64(len(field)))
		key = append(key, field...)
	}
	if q.goBareParent {
		key = append(key, 'b')
	}
	if q.rustParentGlob {
		key = append(key, 'g')
	}
	if q.receiverSelf {
		key = append(key, 's')
	}
	if q.pythonAttr {
		key = append(key, 'a')
	}
	return string(key)
}

// rustSelfFieldMethod returns the method in rust_self_field/self.<field>.<method>.
func rustSelfFieldMethod(raw string) string {
	rest, ok := strings.CutPrefix(raw, "rust_self_field/")
	if !ok {
		return ""
	}
	if i := strings.LastIndex(rest, "."); i >= 0 && i+1 < len(rest) {
		return rest[i+1:]
	}
	return ""
}

// reuseIdentifier mirrors resolver.identifierFromTarget for the reuse key:
// it extracts the bare referenced name and returns "" for targets a dedicated
// global pass owns (import/grpc), so those are never reused here.
func reuseIdentifier(target string) string {
	switch {
	case strings.HasPrefix(target, "*."):
		return strings.TrimPrefix(target, "*.")
	case strings.HasPrefix(target, "extern::"):
		spec := strings.TrimPrefix(target, "extern::")
		if sep := strings.LastIndex(spec, "::"); sep >= 0 {
			return spec[sep+2:]
		}
		return ""
	case strings.HasPrefix(target, "pyrel::"):
		return target // the whole path: reuseTargetName
	case strings.HasPrefix(target, "import::"),
		strings.HasPrefix(target, "grpc::"),
		strings.HasPrefix(target, "rust_self_field/"):
		return ""
	}
	return target
}
