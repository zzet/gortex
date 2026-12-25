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
	confidence float64
	confLabel  string
	origin     string
	tier       string
	// resolution is the C# visibility tag (extension_method or
	// using_static) when the captured bind carries one. It rides the reuse
	// because the visibility restub (restubCSharpExtensionBinds) finds the
	// edges to re-price BY this tag: a reused bind that lost it would never
	// be re-priced again. Every other resolver-authored tag is left to the
	// fresh resolve, as before.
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
	// lines is on how many lines the file had this bind under this key.
	lines int
}

// reuseResolutionTag reads the provenance tag a reuse must carry —
// exactly the two the visibility restub consumes, nothing else.
func reuseResolutionTag(e *graph.Edge) string {
	if e == nil || e.Meta == nil {
		return ""
	}
	switch res, _ := e.Meta["resolution"].(string); res {
	case "extension_method", "using_static":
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

// recordReuseEdge records one resolved out-edge under its reuse keys.
// includeSemanticMeta keeps the bind's confirmation provenance; only a
// caller that later strips or prunes it per stage passes true.
func recordReuseEdge(reuse map[reuseKey]*reuseVal, e *graph.Edge, target *graph.Node, includeSemanticMeta bool) {
	var semMeta map[string]any
	if includeSemanticMeta {
		semMeta = reuseSemanticMeta(e)
	}
	k := reuseKey{from: e.From, kind: e.Kind, recv: edgeReceiverType(e), qualifier: edgeBindingQualifier(e).reuseKey(), name: target.Name}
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

// dropReuseOfAddedNames makes the resolver decide every reference whose name
// gained a declaration in the reparse. The captured target may have been a
// guess: a call to a method its type did not declare yet binds to another
// type's method of that name.
//
// What a type check confirmed in Go was no guess and stays: with one more
// declaration of the name the resolver often leaves the reference open, and a
// save does not check the types again. That ends where the added declaration
// may be meant: its type is the receiver, a call can reach it through another
// type (addPromotedNames), the file imports the name from another package now,
// or the function has references of this kind on more lines in fresh than were
// confirmed, and nothing here tells which one is new. Other languages have more
// ways to mean it, such as overloads.
func dropReuseOfAddedNames(reuse map[reuseKey]*reuseVal, added map[string]struct{}, fresh []*graph.Edge) {
	if len(added) == 0 {
		return
	}
	confirmed := make(map[*reuseVal]reuseKey)
	for key, bind := range reuse {
		if _, ok := added[key.name]; !ok {
			continue
		}
		if bind != nil && bind.origin == graph.OriginLSPResolved && !mayMeanAddedMember(key, bind, added) {
			confirmed[bind] = key
			continue
		}
		poisonReuse(reuse, key)
	}
	if len(confirmed) == 0 {
		return
	}
	// Two references on one line are one link in the store, so they count once
	// here too.
	type place struct {
		bind *reuseVal
		line int
	}
	counted := make(map[place]struct{})
	references := make(map[*reuseVal]int)
	for _, e := range fresh {
		bind := lookupReuseVal(reuse, e)
		if bind == nil {
			continue
		}
		if key, ok := confirmed[bind]; ok && importedFromElsewhere(e, bind.to) {
			poisonReuse(reuse, key)
			continue
		}
		at := place{bind, e.Line}
		if _, ok := counted[at]; !ok {
			counted[at] = struct{}{}
			references[bind]++
		}
	}
	for bind, key := range confirmed {
		if references[bind] > bind.lines {
			poisonReuse(reuse, key)
		}
	}
}

// addedMember is the entry of collectAddedNames for a member of a known type.
func addedMember(receiver, name string) string { return receiver + "\x00" + name }

// anyReceiver makes addedMember the entry of addPromotedNames.
const anyReceiver = "*"

// mayMeanAddedMember reports whether a reference with this key, which was
// confirmed to mean bind, may mean a member that was added. Outside Go the
// answer is always yes.
func mayMeanAddedMember(key reuseKey, bind *reuseVal, added map[string]struct{}) bool {
	if file, _, _ := strings.Cut(key.from, "::"); !strings.HasSuffix(file, ".go") {
		return true
	}
	if _, own := added[addedMember(key.recv, key.name)]; own {
		return true
	}
	// Only a member can give way to a promoted one, never `strings.ToUpper`.
	if bind.target != nil && bind.target.Kind != graph.KindMethod && bind.target.Kind != graph.KindField {
		return false
	}
	_, promoted := added[addedMember(anyReceiver, key.name)]
	return promoted
}

// importedFromElsewhere reports whether a Go reference names another package
// than the one of to, a declaration in another module. The code may read as
// before: `errors.Wrap` after the import of errors has changed.
func importedFromElsewhere(e *graph.Edge, to string) bool {
	spec, qualified := strings.CutPrefix(graph.UnresolvedName(e.To), "extern::")
	had, external := strings.CutPrefix(to, "ext::go:")
	if !qualified || !external {
		return false
	}
	now, _, _ := strings.Cut(spec, "::")
	had, _, _ = strings.Cut(had, "::")
	return now != had
}

// reparsedFile is a file as a save has just read it.
type reparsedFile struct {
	path  string // as in the store
	nodes []*graph.Node
	edges []*graph.Edge
}

// addPromotedNames adds to names, which collectAddedNames has filled, an entry
// for every added member of a Go type that embeds another one or is embedded
// itself: a call on any type may reach such a member. It has to run while g
// still holds the files as they were: a type may be declared in a file that is
// not among the reparsed ones, and only one that embedded another before this
// save can have led a call to that one's member. A type that is not found
// counts as embedded.
func addPromotedNames(g graph.Store, repoPrefix string, names map[string]struct{}, files []reparsedFile) {
	gained := make(map[goTypeKey][]string)
	var receivers []string
	for _, file := range files {
		if !strings.HasSuffix(file.path, ".go") {
			continue
		}
		for _, n := range file.nodes {
			if n == nil || !graph.IsReferenceableSymbol(n.Kind) {
				continue
			}
			receiver := stringMeta(n.Meta, "receiver")
			if _, added := names[addedMember(receiver, n.Name)]; !added || receiver == "" {
				continue
			}
			key := goTypeKeyOf(file.path, receiver)
			gained[key] = append(gained[key], n.Name)
			receivers = append(receivers, receiver)
		}
	}
	if len(gained) == 0 {
		return
	}
	slices.Sort(receivers)
	receivers = slices.Compact(receivers)

	// An unresolved link to an embedded type has only the type's name, and a
	// resolved one may lead to another type of that name. So embedded has no
	// directory.
	found, embeds, embedded := make(map[goTypeKey]bool), make(map[goTypeKey]bool), make(map[string]bool)
	kinds := []graph.EdgeKind{graph.EdgeComposes, graph.EdgeExtends, graph.EdgeAliases}
	isType := func(n *graph.Node) bool {
		return n != nil && n.Language == "go" && (n.Kind == graph.KindType || n.Kind == graph.KindInterface)
	}
	for _, file := range files {
		for _, n := range file.nodes {
			if isType(n) {
				found[goTypeKeyOf(file.path, n.Name)] = true
			}
		}
		for _, e := range file.edges {
			if e != nil && slices.Contains(kinds, e.Kind) {
				embedded[e.To[strings.LastIndexAny(e.To, ":.")+1:]] = true
			}
		}
	}
	types := make(map[string]goTypeKey)
	targets := make(map[string]string) // what a link to an embedded type may lead to, and the type's name
	for _, name := range receivers {
		for _, id := range graph.UnresolvedNameCandidateIDsForName(name, repoPrefix) {
			targets[id] = name
		}
	}
	for name, nodes := range nodesNamedInRepo(g, receivers, repoPrefix) {
		for _, n := range nodes {
			if isType(n) && n.RepoPrefix == repoPrefix {
				types[n.ID] = goTypeKeyOf(n.FilePath, name)
				found[types[n.ID]] = true
				targets[n.ID] = name
			}
		}
	}
	for id, edges := range graph.OutEdgesByNodeIDsOfKinds(g, slices.Collect(maps.Keys(types)), kinds) {
		if len(edges) > 0 {
			embeds[types[id]] = true
		}
	}
	for id, edges := range graph.InEdgesByNodeIDsOfKinds(g, slices.Collect(maps.Keys(targets)), kinds) {
		if len(edges) > 0 {
			embedded[targets[id]] = true
		}
	}

	for key, members := range gained {
		if found[key] && !embeds[key] && !embedded[key.name] {
			continue
		}
		for _, name := range members {
			names[addedMember(anyReceiver, name)] = struct{}{}
		}
	}
}

// pendingWithoutAddedNames does the same for the references that were open
// before the reparse. The forward pass skips what looks like one of them, by
// name and whatever stands before it: an open `s.get()` would keep a
// `requests.get()` open whose link dropReuseOfAddedNames has just dropped.
func pendingWithoutAddedNames(pending []*graph.Edge, added map[string]struct{}) []*graph.Edge {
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

// collectAddedNames adds to names every name that fresh declares more often
// than prior does for one kind and receiver, and a member's name with its
// receiver as well (addedMember). It ignores IDs, because some contain a line
// and change when the declaration only moves.
func collectAddedNames(names map[string]struct{}, prior, fresh []*graph.Node) {
	type declaration struct {
		kind           graph.NodeKind
		receiver, name string
	}
	counts := make(map[declaration]int)
	count := func(nodes []*graph.Node, step int) {
		for _, n := range nodes {
			if n != nil && n.Name != "" && graph.IsReferenceableSymbol(n.Kind) {
				counts[declaration{n.Kind, stringMeta(n.Meta, "receiver"), n.Name}] += step
			}
		}
	}
	count(prior, -1)
	count(fresh, 1)
	for d, n := range counts {
		if n > 0 {
			names[d.name] = struct{}{}
			if d.receiver != "" {
				names[addedMember(d.receiver, d.name)] = struct{}{}
			}
		}
	}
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
	v := reuse[reuseKey{from: e.From, kind: e.Kind, recv: recv, qualifier: edgeBindingQualifier(e).reuseKey(), name: name}]
	if v != nil && otherGoForm(e, v.target) {
		return nil
	}
	return v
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
		return strings.HasPrefix(name, "*.") && path.Dir(target.FilePath) == path.Dir(e.FilePath)
	case graph.KindLocal, graph.KindParam, graph.KindBuiltin:
		return strings.HasPrefix(name, "*.")
	case graph.KindMethod, graph.KindField:
		return !strings.ContainsAny(name, ".:")
	}
	return false
}

// applyReuseVal points a pending edge at a captured resolution.
func applyReuseVal(e *graph.Edge, v *reuseVal) {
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
	for _, n := range nodes {
		if n == nil {
			continue
		}
		for _, e := range byNode[n.ID] {
			if e == nil || e.To == "" {
				continue
			}
			if graph.IsUnresolvedTarget(e.To) {
				prior := *e
				priorUnresolved = append(priorUnresolved, &prior)
				poisonUnresolvedJSReuseEdge(reuse, e)
				continue
			}
			if !reuseKeyClaimant(e) {
				continue
			}
			tgt := targets[e.To]
			if tgt == nil || tgt.Name == "" {
				continue
			}
			// Neither indexFile nor the metadata refresh strips confirmation
			// provenance, so it is not captured here.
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
	if len(idx) == 0 {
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
// unresolved skip would park a call the new usings can bind. Non-C#
// files carry none of these keys and always stamp to the zero value.
type csharpVisibilityStamp struct {
	all     string // every using stamp, canonicalised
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
	}, "\x1e")
	if all == "\x1e\x1e\x1e" {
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
			e.To = graph.UnresolvedMarker + tgt.Name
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
	batch.recordResolveStats(idx.resolver.ResolveFilesAndIncoming(resolveList))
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
	return e.CrossRepo && e.Kind == graph.EdgeCalls && (e.Meta["rust_bare_call"] == true || e.Meta["rust_path"] != nil)
}

func reusableResolvedEdge(e *graph.Edge) bool {
	if e == nil || e.To == "" || rustImportedCall(e) {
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
	return ""
}

// bindingQualifier is extractor evidence that survives resolution even after
// an unresolved target has been replaced by a symbol ID.
type bindingQualifier struct {
	factory, rustPath, rustReceiver, rustReceiverExpr string
	storeBinding, refContext                          string
	rustParentGlob                                    bool
}

func edgeBindingQualifier(e *graph.Edge) bindingQualifier {
	return bindingQualifier{
		factory:          stringMeta(e.Meta, "receiver_expr"),
		rustPath:         stringMeta(e.Meta, "rust_path"),
		rustReceiver:     stringMeta(e.Meta, "rust_recv"),
		rustReceiverExpr: stringMeta(e.Meta, "rust_recv_expr"),
		storeBinding:     stringMeta(e.Meta, "store_binding"),
		refContext:       stringMeta(e.Meta, "ref_context"),
		rustParentGlob:   e.Meta["rust_parent_glob"] == true,
	}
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
	for _, field := range [...]string{q.factory, q.rustPath, q.rustReceiver, q.rustReceiverExpr, q.storeBinding, q.refContext} {
		key = binary.AppendUvarint(key, uint64(len(field)))
		key = append(key, field...)
	}
	return string(key)
}

// reuseIdentifier mirrors resolver.identifierFromTarget for the reuse key:
// it extracts the bare referenced name and returns "" for targets a dedicated
// global pass owns (import/pyrel/grpc), so those are never reused here.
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
	case strings.HasPrefix(target, "import::"),
		strings.HasPrefix(target, "pyrel::"),
		strings.HasPrefix(target, "grpc::"),
		strings.HasPrefix(target, "rust_self_field/"):
		return ""
	}
	return target
}
