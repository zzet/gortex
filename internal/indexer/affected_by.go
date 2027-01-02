package indexer

import (
	"cmp"
	"fmt"
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync"

	"go.uber.org/zap"

	"github.com/zzet/gortex/internal/graph"
	"github.com/zzet/gortex/internal/parser/declparams"
	"github.com/zzet/gortex/internal/resolver"
)

// Affected-by re-resolution. When a save changes a file's symbol
// SIGNATURES — or removes symbols, or changes their kind — the files
// that referenced those symbols hold edges and persisted reference
// facts derived against the old shape. This pass re-resolves exactly
// those files, synchronously inside the incremental pipeline, bounded
// by a configurable cap: no goroutines, no whole-graph resolves. A
// body-only edit produces no signature delta and fans out to nothing —
// the delta gate is the point.
//
// The delta is computed on a LINE-INSENSITIVE identity (kind + name,
// the name already carrying any container qualifier), not the raw node
// ID: several languages embed a definition's start line in the node ID
// (TS/JS object members `name@<line>`, and the `_L<line>` disambiguator
// C++/Java/C#/Kotlin/Dart/Scala/PHP append to an overloaded or
// same-named member). A body-only edit ABOVE such a symbol shifts its
// line and rewrites its ID; keying the delta on the raw ID would read
// that as a remove + add and fan out on every line-shifting edit,
// defeating the gate. The stable key collapses the old and new IDs to
// the same slot so only a genuine shape change counts.
//
// The comparable shape is derived from more than Meta["signature"]:
// many extractors stamp no parameter-bearing signature string there, so a
// signature-only delta is blind to a real parameter/return change in
// those languages, and some stamp the whole declared header, which also
// changes when a parameter is renamed. symbolShapeFor folds in the
// language-agnostic structure the extractors emit around a definition —
// its parameter nodes (kind, position, type) reached through EdgeParamOf,
// its return types through EdgeReturns, and the C++ parameter-shape Meta
// keys — so the delta fires on a Java/C#/Kotlin/… parameter change too.
//
// The referencing files come from two sources, unioned:
//
//   - the persisted ref-facts sidecar's reverse lookup (to_id → source
//     file), which survives graph eviction and daemon restarts; and
//   - a live in-edge snapshot taken BEFORE the changed file is evicted
//     (Graph.EvictFile drops edges where the evicted node is EITHER
//     endpoint, so in-edges from unchanged files are gone afterwards).
//
// The snapshot is the only source on the in-memory backend (whose live
// edges ARE the facts); on a durable backend it also covers references
// the sidecar can't see, e.g. edges currently parked on an unresolved
// stub and cross-repo sources persisted under a sibling repo prefix.

// defaultAffectedByMax bounds the re-resolve fan-out when the config
// carries no explicit cap. See IndexConfig.AffectedByReresolveMax.
const defaultAffectedByMax = 200

// affectedByMaxFiles returns the effective fan-out cap. The cap bounds ONE
// pass — for a batch that is the whole batch, not each changed file in it: a
// per-file cap over N changed files is a bound of N*cap, which is not a bound
// at all on the batches this path actually sees (a branch switch reindexes
// hundreds of paths at once). On sparse builds, the same config key bounds the
// dependent class (builder_closure.go builderClosureCap); when it is the only
// explicit knob, values <= 1024 are inherited as the declared ceiling while
// raised values > 1024 stay at max(1024, dependentCap) (precedence: explicit
// index.declared_context_max > explicit old knob <= 1024 > default 1024,
// floored at the dependent cap and non-seed root manifests) — it no longer
// promises a single shared total ceiling across both classes.
func (idx *Indexer) affectedByMaxFiles() int {
	if n := idx.config.AffectedByReresolveMax; n > 0 {
		return n
	}
	return defaultAffectedByMax
}

// affectedByTruncation is the completeness fact a bounded affected-by pass
// emits. It is a fact, not a metric: a truncated pass leaves the dropped files
// holding edges and persisted reference facts derived against the OLD shape,
// so a caller that cannot tell a truncated fan-out from a complete one cannot
// tell a coherent graph from an incoherent one. It mirrors
// BuildReport.ClosureTruncated / ClosureCap on the sparse path, which publishes
// a cut closure as knowingly incomplete rather than silently diverging
// (builder_closure.go, builder_generation.go).
type affectedByTruncation struct {
	// Truncated is the fact itself: the bound fired.
	Truncated bool
	// Cap is the bound that fired and Considered the size of the union
	// before it.
	Cap        int
	Considered int
	// Dropped lists, sorted, the referencing files the pass did NOT
	// re-resolve. They still hold stale edges and stale durable facts.
	Dropped []string
	// Unnamed counts the dropped files the pass could not name, because it
	// stopped before reading their references. It rides the receipt as a
	// size without names (graph.ReceiptFanoutTruncation.Dropped). That size
	// is a lower bound: a cut that also names files, or a receipt fact merged
	// with one that does, reports the named files only
	// (MergeReceiptFanoutTruncation), and a name cut part way through its
	// reads names only the files read so far. The fact still reads
	// incomplete either way.
	Unnamed int
}

// boundAffectedByFiles applies the whole-batch bound to an already-sorted
// union of referencing files and returns the kept prefix plus the completeness
// fact.
//
// Sorting is the caller's job and is load-bearing: keeping the
// lexicographically smallest cap entries makes a truncated batch the same
// batch on every run of the same inputs, and — because that choice is
// order-independent — makes an incrementally maintained bound identical to a
// one-shot bound over the same union. It is the same determinism rule
// closureWalk.admitAll relies on (builder_closure.go).
//
// A non-positive cap is treated as "no bound": affectedByMaxFiles never
// returns one, but an explicit zero must not mean "re-resolve nothing".
func boundAffectedByFiles(files []string, maxFiles int) ([]string, affectedByTruncation) {
	fact := affectedByTruncation{Cap: maxFiles, Considered: len(files)}
	if maxFiles <= 0 || len(files) <= maxFiles {
		return files, fact
	}
	fact.Truncated = true
	fact.Dropped = append([]string(nil), files[maxFiles:]...)
	return files[:maxFiles], fact
}

// reportAffectedByTruncation surfaces the completeness fact exactly once per
// bound application.
//
// It is a Warn, not the Debug the pass used to emit: the sparse builder logs
// its own cut closure at Warn (builder_closure.go), and the two say the same
// thing — the pass knowingly left dependents reading a stale resolution. The
// message and the affected/cap/dropped field names are the pre-existing
// contract (affected_by_e2e_test.go reads them); scope replaces the single
// changed-file name, which a whole-batch bound no longer has.
//
// The dropped set also rides the pass-observation hook, so a caller can name
// the files that were not re-resolved without parsing logs.
func (idx *Indexer) reportAffectedByTruncation(scope string, fact affectedByTruncation) {
	if idx == nil {
		return
	}
	// Record the pass FIRST and unconditionally. A caller asking "was the
	// derived work over my edit finished" needs the positive answer as much as
	// the negative one, and the only moment that can be answered honestly is
	// the moment the bound was applied: a pass that never ran (global passes
	// deferred, an inert commit) must read as "not measured", never as
	// "complete". Everything below this line is the TRUNCATED case only.
	idx.observeDerivedFanoutPass(affectedByFanoutPass, fact)
	if !fact.Truncated {
		return
	}
	idx.logger.Warn("affected-by: re-resolve set truncated",
		zap.String("repo", idx.repoPrefix),
		zap.String("scope", scope),
		zap.Int("affected", fact.Considered),
		zap.Int("cap", fact.Cap),
		zap.Int("dropped", len(fact.Dropped)+fact.Unnamed))
	idx.observeIncrementalCatchup("affected_by_truncated", fact.Dropped)
	idx.carryAffectedByTruncationOnReceipt(fact)
}

// affectedByFanoutPass is the pass name the completeness fact rides under on
// the mutation receipt. It is the wire spelling; keep it stable.
const affectedByFanoutPass = "affected_by"

// carryAffectedByTruncationOnReceipt puts the cut on the MUTATION RECEIPT for
// the window the pass ran in, which is the only channel that outlives the
// pass.
//
// Before this, the fact stopped at a Warn line and a pass-observation hook
// whose only setters are tests: nothing a caller, an API or a receipt consumer
// can read could tell a truncated fan-out from a complete one, so the bound
// was invisible to everything except a human tailing logs. The receipt is
// already the object every incremental mutation hands its resolution decision
// (incremental_watcher_batch.go incrementalResolutionFrontier), and the
// affected-by pass runs INSIDE that window — commitStructuralIncrementalBatch
// merges or executes the plan while the token is still open — so the fact
// lands on the receipt the mutation actually returns.
//
// It rides its own additive axis, never Complete. Voiding Complete would make
// every truncated fan-out force the conservative whole-frontier fallback this
// path exists to avoid, and would also lie: the store described the mutation
// delta exactly; it was the derived pass over that delta that was cut.
//
// A store that bears receipts but cannot carry the fact is reported, loudly
// and by name. Silence there would be the same defect one layer down.
//
// The outcome is read as the three-way MutationFanoutNote, not as a boolean:
// "nothing to carry" and "this store drops the fact" are different answers,
// and only the second one is a gap. Collapsing them would make a producer that
// reports a size without names — the shape receiptDroppedCount's count
// fallback exists for — indict the store for a hole of its own making.
func (idx *Indexer) carryAffectedByTruncationOnReceipt(fact affectedByTruncation) {
	if idx == nil || idx.graph == nil || !fact.Truncated {
		return
	}
	truncation := receiptFanoutTruncationFor(affectedByFanoutPass, fact)
	dropped := truncation.DroppedFiles
	note := graph.NoteMutationFanoutTruncation(idx.graph, truncation)
	if note != graph.MutationFanoutNoteNoCarrier {
		return
	}
	if _, bearsReceipts := idx.graph.(graph.MutationReceiptStore); !bearsReceipts {
		// A store with no receipt capability at all never promised the fact a
		// carrier; its callers already take the conservative frontier.
		return
	}
	idx.logger.Warn("affected-by: truncation has no mutation-receipt carrier",
		zap.String("repo", idx.repoPrefix),
		zap.Int("dropped", len(dropped)),
		zap.String("store", fmt.Sprintf("%T", idx.graph)))
	idx.observeIncrementalCatchup("affected_by_truncated_uncarried", dropped)
}

// receiptFanoutTruncationFor lowers the pass's in-process completeness fact
// into the single wire shape BOTH carriers take — the store's mutation receipt
// and the per-mutation observation below. One lowering, so the two channels can
// never disagree about what was dropped.
func receiptFanoutTruncationFor(pass string, fact affectedByTruncation) graph.ReceiptFanoutTruncation {
	dropped := append([]string(nil), fact.Dropped...)
	return graph.ReceiptFanoutTruncation{
		Pass:         pass,
		Cap:          fact.Cap,
		Considered:   fact.Considered,
		Dropped:      len(dropped) + fact.Unnamed,
		DroppedFiles: dropped,
	}
}

// ---------------------------------------------------------------------------
// The per-mutation observation channel
// ---------------------------------------------------------------------------
//
// carryAffectedByTruncationOnReceipt puts the cut on the STORE's mutation
// receipt, which is the durable record a receipt consumer reads. That channel
// must NOT be the one a single mutation's caller reads, for two reasons the
// store's own modules state:
//
//   - A receipt window is STORE-WIDE. store_sqlite/mutation_receipt.go records
//     a cut into every receipt open on the store, so under MultiWatcher one
//     repository's bounded pass would land on a sibling repository's window and
//     that sibling's edit response would name a hole that is not its own.
//   - A receipt-active store leaves its read-free fast paths
//     (reindex_receipt.go "no-op when no receipt window is active, keeping the
//     normal reindex path read-free", plus the receipt-active arms in
//     add_batch_set.go and file_batch_evict.go). Holding a window open across a
//     whole point mutation — the resolver and derived catch-up included, which
//     incremental_watcher_batch.go keeps deliberately OUTSIDE the receipt
//     boundary — would tax every concurrent writer on that store for the
//     mutation's full duration, on the exact hot path this work exists to
//     shrink.
//
// The observation below is the cheap, repo-scoped alternative: the pass writes
// into it directly (one mutex, one merge), it is keyed by the Indexer that ran
// the pass, and it costs a store with no observer open exactly nothing.
//
// It lives in a package-level side table rather than in an Indexer field only
// because the Indexer struct is not this change's to widen. The lifetime is a
// field's: every begin is paired with a deferred close that deregisters, and a
// window whose Indexer was swapped underneath it simply observes nothing, which
// is the safe direction.
type derivedFanoutObservation struct {
	idx    *Indexer
	mu     sync.Mutex
	closed bool
	// ran is the discriminator. It is set when a bounded derived pass APPLIED
	// ITS BOUND inside this window, truncated or not — which is the only event
	// that distinguishes "the pass finished" from "the pass never ran".
	ran   bool
	facts []graph.ReceiptFanoutTruncation
}

var derivedFanoutObservers = struct {
	mu sync.Mutex
	by map[*Indexer][]*derivedFanoutObservation
}{by: make(map[*Indexer][]*derivedFanoutObservation)}

// beginDerivedFanoutObservation opens a window on one Indexer's bounded derived
// passes. A nil Indexer observes nothing; so does a nil window, so callers need
// no nil checks.
func beginDerivedFanoutObservation(idx *Indexer) *derivedFanoutObservation {
	if idx == nil {
		return nil
	}
	observation := &derivedFanoutObservation{idx: idx}
	derivedFanoutObservers.mu.Lock()
	derivedFanoutObservers.by[idx] = append(derivedFanoutObservers.by[idx], observation)
	derivedFanoutObservers.mu.Unlock()
	return observation
}

// close deregisters the window and returns its verdict. It is idempotent in
// both directions, and that is load-bearing: it is deferred as a panic leak
// guard — a stranded window would silently absorb every later pass's facts —
// while the same call is made inline to read the verdict. The second call must
// report NOTHING observed rather than re-report the first call's answer, so a
// leak guard can never be mistaken for a measurement.
func (o *derivedFanoutObservation) close() DerivedFanoutCompleteness {
	if o == nil {
		return DerivedFanoutCompleteness{}
	}
	derivedFanoutObservers.mu.Lock()
	if live := derivedFanoutObservers.by[o.idx]; len(live) > 0 {
		kept := live[:0]
		for _, candidate := range live {
			if candidate != o {
				kept = append(kept, candidate)
			}
		}
		if len(kept) == 0 {
			delete(derivedFanoutObservers.by, o.idx)
		} else {
			derivedFanoutObservers.by[o.idx] = kept
		}
	}
	derivedFanoutObservers.mu.Unlock()

	o.mu.Lock()
	defer o.mu.Unlock()
	if o.closed || !o.ran {
		o.closed = true
		return DerivedFanoutCompleteness{}
	}
	o.closed = true
	// Lower through the same receipt lowering the store axis uses, so the two
	// carriers report one fact in one shape.
	return DerivedFanoutFromReceipt(graph.MutationReceipt{FanoutTruncations: o.facts})
}

func (o *derivedFanoutObservation) record(truncation *graph.ReceiptFanoutTruncation) {
	o.mu.Lock()
	defer o.mu.Unlock()
	if o.closed {
		return
	}
	o.ran = true
	if truncation != nil {
		o.facts = graph.MergeReceiptFanoutTruncation(o.facts, *truncation)
	}
}

// observeDerivedFanoutPass tells every window open on THIS Indexer that a
// bounded derived pass applied its bound, and what it dropped if it dropped
// anything. A repository with no window open pays one map lookup.
func (idx *Indexer) observeDerivedFanoutPass(pass string, fact affectedByTruncation) {
	if idx == nil {
		return
	}
	derivedFanoutObservers.mu.Lock()
	live := append([]*derivedFanoutObservation(nil), derivedFanoutObservers.by[idx]...)
	derivedFanoutObservers.mu.Unlock()
	if len(live) == 0 {
		return
	}
	var truncation *graph.ReceiptFanoutTruncation
	if fact.Truncated {
		lowered := receiptFanoutTruncationFor(pass, fact)
		truncation = &lowered
	}
	for _, observation := range live {
		observation.record(truncation)
	}
}

// symbolShape is the per-symbol contract the delta compares under the
// stable (line-insensitive) key: kind plus a derived shape string that
// changes when, and only when, a referrer-visible aspect of the symbol
// changes (parameters, return types, signature). Body edits change none
// of these.
type symbolShape struct {
	kind  graph.NodeKind
	shape string
	ids   []string // of its declarations, in the order of the source
	// returns holds what return_type says of each declaration with a header
	// signature. The type step fills it in after the file is stored where the
	// extractor leaves it empty, so an empty one says nothing.
	returns []string
}

// sameDeclarations reports whether a name still stands for the same declarations to its
// referrers. If it has several, their IDs hold lines: a line above them more or less can
// give one of them the ID that another one had, and its referrers with it.
func sameDeclarations(old, now symbolShape) bool {
	if now.kind != old.kind || now.shape != old.shape {
		return false
	}
	for i := range min(len(old.returns), len(now.returns)) {
		if before, after := old.returns[i], now.returns[i]; before != "" && after != "" && before != after {
			return false
		}
	}
	if len(old.ids) < 2 || slices.Equal(old.ids, now.ids) {
		return true
	}
	at := make(map[string]int, len(now.ids))
	for i, id := range now.ids {
		at[id] = i
	}
	for i, id := range old.ids {
		if place, kept := at[id]; kept && place != i {
			return false
		}
	}
	return true
}

// stableSymbolKey is the line-insensitive identity the delta is keyed
// on: kind plus name. The name already carries any container qualifier
// the extractor minted (e.g. `Owner.member` for a JS object member),
// while the start line lives only in the raw node ID — so this key is
// stable across a body-only edit that shifts the definition's line and
// rewrites its `name@<line>` / `..._L<line>` ID.
func stableSymbolKey(n *graph.Node) string {
	return string(n.Kind) + "\x00" + n.Name
}

// stableSymbolKeyName recovers the NAME half of a stable key. Callers that
// reason about what a referrer in another file can bind to need the name
// rather than the (kind, name) pair: a referrer parked under
// `unresolved::<name>` is offered every kind that answers for that name, so a
// contract change on ANY kind of that name is a change for all of them.
func stableSymbolKeyName(key string) string {
	if i := strings.IndexByte(key, 0); i >= 0 {
		return key[i+1:]
	}
	return key
}

// symbolShapeAdjacency is the file-bounded graph slice needed to derive every
// symbol shape in one changed file. Both adjacency directions and any parameter
// endpoints are prefetched once and then reused for all definitions.
type symbolShapeAdjacency struct {
	inEdges  map[string][]*graph.Edge
	outEdges map[string][]*graph.Edge
	nodes    map[string]*graph.Node
}

// loadSymbolShapeAdjacency performs a constant number of bounded graph-store
// reads regardless of the number of definitions or parameters in the file.
// knownNodes should be the caller's already-loaded file/extraction nodes; using
// them avoids decoding parameter nodes from SQLite a second time.
func loadSymbolShapeAdjacency(g graph.Store, symbols, knownNodes []*graph.Node) symbolShapeAdjacency {
	ids := make([]string, 0, len(symbols))
	seenIDs := make(map[string]struct{}, len(symbols))
	for _, n := range symbols {
		if n == nil || n.ID == "" {
			continue
		}
		if _, seen := seenIDs[n.ID]; seen {
			continue
		}
		seenIDs[n.ID] = struct{}{}
		ids = append(ids, n.ID)
	}
	adj := symbolShapeAdjacency{
		nodes: make(map[string]*graph.Node, len(knownNodes)),
	}
	if len(ids) > 0 {
		adj.inEdges = g.GetInEdgesByNodeIDs(ids)
		adj.outEdges = g.GetOutEdgesByNodeIDs(ids)
	}
	for _, n := range knownNodes {
		if n != nil && n.ID != "" {
			adj.nodes[n.ID] = n
		}
	}
	missingSet := make(map[string]struct{})
	for _, edges := range adj.inEdges {
		for _, e := range edges {
			if e == nil || e.Kind != graph.EdgeParamOf || e.From == "" {
				continue
			}
			if _, known := adj.nodes[e.From]; !known {
				missingSet[e.From] = struct{}{}
			}
		}
	}
	if len(missingSet) > 0 {
		missing := make([]string, 0, len(missingSet))
		for id := range missingSet {
			missing = append(missing, id)
		}
		for id, n := range g.GetNodesByIDs(missing) {
			adj.nodes[id] = n
		}
	}
	return adj
}

// symbolShapeFor derives one comparable shape. Hot indexing paths load one
// symbolShapeAdjacency for the whole file and call symbolShapeFromAdjacency;
// this wrapper is retained for focused callers and tests.
func symbolShapeFor(g graph.Store, n *graph.Node) string {
	adj := loadSymbolShapeAdjacency(g, []*graph.Node{n}, []*graph.Node{n})
	return symbolShapeFromAdjacency(n, adj)
}

// symbolShapeFromAdjacency derives the comparable shape string for a
// referenceable symbol: the stamped signature (Go and C carry a
// parameter-bearing one), the C++ parameter-shape Meta keys, and the
// language-agnostic parameter and return structure emitted around the definition.
//
// Where the signature is the declared header, its text is left out: parameter
// names, defaults, modifiers and spacing change nothing a caller binds to. The
// parameter count stands in for it, since not every parameter has a node (a
// destructured one has none). symbolShape.returns has the return type, through
// which chained calls resolve.
func symbolShapeFromAdjacency(n *graph.Node, adj symbolShapeAdjacency) string {
	if n == nil {
		return ""
	}
	var b strings.Builder
	sig, _ := n.Meta["signature"].(string)
	headerSignature := hasHeaderSignature(n)
	if headerSignature {
		b.WriteString("|n:")
		b.WriteString(strconv.Itoa(metaToInt(n.Meta[graph.MetaParamCount])))
	} else {
		b.WriteString(sig)
	}
	// C++ stamps its parameter shape under dedicated Meta keys rather
	// than a "signature" string; fold those in so an overload's argument
	// change registers.
	if v, ok := n.Meta["cpp_param_types"].(string); ok && v != "" {
		b.WriteString("|cppt:")
		b.WriteString(v)
	}
	if v, ok := n.Meta["cpp_param_shapes"].(string); ok && v != "" {
		b.WriteString("|cpps:")
		b.WriteString(v)
	}
	if v, ok := n.Meta["cpp_req_params"]; ok {
		b.WriteString("|cppr:")
		b.WriteString(metaToString(v))
	}
	if _, ok := n.Meta["cpp_variadic"]; ok {
		b.WriteString("|cppv")
	}
	if _, ok := n.Meta["cpp_template"]; ok {
		b.WriteString("|cpptmpl")
	}
	// A qualified C++ call finds a symbol by its namespace, which its ID
	// doesn't have.
	if n.Language == "cpp" {
		for _, key := range []string{"scope_ns", "scope_ns_visible", "scope_ns_read", "scope_specialization"} {
			if ns, _ := n.Meta[key].(string); ns != "" {
				b.WriteString("|ns:")
				b.WriteString(ns)
			}
		}
	}
	// Language-agnostic parameter shape: the function-shape extractors
	// emit one KindParam node per parameter, linked to the owner by an
	// inbound EdgeParamOf, carrying position + type Meta. Sort by
	// position so the shape is order-stable regardless of edge insertion
	// order, and include the type so a same-arity type change still
	// registers.
	type paramShape struct {
		pos      int
		typ      string
		variadic bool
	}
	var params []paramShape
	for _, e := range adj.inEdges[n.ID] {
		if e == nil || e.Kind != graph.EdgeParamOf {
			continue
		}
		p := adj.nodes[e.From]
		if p == nil || p.Kind != graph.KindParam {
			continue
		}
		ps := paramShape{}
		if v, ok := p.Meta["position"]; ok {
			ps.pos = metaToInt(v)
		}
		if t, ok := p.Meta["type"].(string); ok {
			ps.typ = t
			if headerSignature {
				ps.typ = withoutSpace(t)
			}
		}
		if _, ok := p.Meta["variadic"]; ok {
			ps.variadic = true
		}
		params = append(params, ps)
	}
	if len(params) > 0 {
		sort.Slice(params, func(i, j int) bool {
			if params[i].pos != params[j].pos {
				return params[i].pos < params[j].pos
			}
			return params[i].typ < params[j].typ
		})
		b.WriteString("|p:")
		for _, p := range params {
			b.WriteString(strconv.Itoa(p.pos))
			b.WriteByte(':')
			b.WriteString(p.typ)
			if p.variadic {
				b.WriteByte('*')
			}
			b.WriteByte(';')
		}
	}
	// Return shape: one EdgeReturns per declared return type, owner →
	// type. Collect the target names (a return-type change re-points the
	// edge) ordered by the position Meta the extractors stamp.
	type retShape struct {
		pos    int
		target string
	}
	var rets []retShape
	// Go and Rust spell the results in the signature. Their edges add nothing
	// and would mislead: two results of one type share an edge identity, and
	// whether the stored row has the first or the last position depends on how
	// it was written, so an unchanged function would look changed.
	spelled := sig != "" && (n.Language == "go" || n.Language == "rust")
	for _, e := range adj.outEdges[n.ID] {
		if spelled || e == nil || e.Kind != graph.EdgeReturns {
			continue
		}
		// Reduce the return target to its bare type name so the shape is
		// resolution-insensitive: the snapshot reads the pre-resolve edge
		// (still an `unresolved::T` stub) while the delta reads it after the
		// changed file's reverse resolve may have rebound it to a concrete
		// `pkg/x.go::T` node. Both must hash to the same `T`, or a body-only
		// edit whose return type happened to (re)bind would fan out.
		rs := retShape{target: bareTypeName(e.To), pos: metaToInt(e.Meta["position"])}
		rets = append(rets, rs)
	}
	if len(rets) > 0 {
		sort.Slice(rets, func(i, j int) bool {
			if rets[i].pos != rets[j].pos {
				return rets[i].pos < rets[j].pos
			}
			return rets[i].target < rets[j].target
		})
		b.WriteString("|r:")
		for _, r := range rets {
			b.WriteString(strconv.Itoa(r.pos))
			b.WriteByte(':')
			b.WriteString(r.target)
			b.WriteByte(';')
		}
	}
	writeReExportShape(&b, n, adj)
	return b.String()
}

// hasHeaderSignature reports whether the signature of n is its declared header.
func hasHeaderSignature(n *graph.Node) bool {
	_, counted := n.Meta[graph.MetaParamCount]
	return counted && declparams.Supports(n.Language)
}

// withoutSpace drops the spacing of a type, which is stored as written.
func withoutSpace(typ string) string {
	return strings.Join(strings.Fields(typ), "")
}

// writeReExportShape folds where a re-exported name comes from into its shape:
// the module it is re-exported from and the name it has there. Moving a
// barrel's `export { run } from './a'` to `'./b'` keeps the name and kind of
// the barrel's run, so without this the shape did not change, the barrel's
// importers were not re-derived, and they kept their binding to a.ts's run.
// Both parts are the source's own spelling, the same before and after
// resolution, so the shape stays resolution-insensitive.
func writeReExportShape(b *strings.Builder, n *graph.Node, adj symbolShapeAdjacency) {
	source, _ := n.Meta["reexport_source"].(string)
	if source == "" {
		return
	}
	var originals []string
	for _, e := range adj.outEdges[n.ID] {
		if e == nil || e.Kind != graph.EdgeReExports {
			continue
		}
		if original, _ := e.Meta["reexport_original"].(string); original != "" {
			originals = append(originals, original)
		}
	}
	sort.Strings(originals)
	b.WriteString("|x:")
	b.WriteString(source)
	for _, original := range originals {
		b.WriteByte(';')
		b.WriteString(original)
	}
}

// bareTypeName reduces a type-reference edge target to a bare, line- and
// resolution-insensitive name. It strips an `unresolved::` stub prefix,
// then keeps only the trailing component after the last `::` (the
// file/repo scope) and the last `.` (an owner qualifier) — so a stub
// `unresolved::T`, a resolved `pkg/x.go::T`, and a resolved member
// `pkg/x.go::Owner.T` all reduce to `T`.
func bareTypeName(target string) string {
	if target == "" {
		return ""
	}
	if n := graph.UnresolvedName(target); n != "" {
		target = n
	}
	if i := strings.LastIndex(target, "::"); i >= 0 {
		target = target[i+2:]
	}
	if i := strings.LastIndex(target, "."); i >= 0 {
		target = target[i+1:]
	}
	return target
}

// metaToString renders an int/int64/string Meta value as a string for
// shape composition. The function-shape extractors stamp counts as int.
func metaToString(v any) string {
	switch t := v.(type) {
	case string:
		return t
	case int:
		return strconv.Itoa(t)
	case int64:
		return strconv.FormatInt(t, 10)
	default:
		return ""
	}
}

// metaToInt reads an int-ish Meta value, tolerating the int / int64 /
// float64 (JSON round-trip) forms a persisted node can carry.
func metaToInt(v any) int {
	switch t := v.(type) {
	case int:
		return t
	case int64:
		return int(t)
	case float64:
		return int(t)
	default:
		return 0
	}
}

// affectedBySnapshot captures, before a changed file's nodes are
// evicted, the two things eviction destroys: the file's referenceable
// symbol shapes (for the signature delta) and the source node IDs of
// live reference edges into those symbols (the reverse-lookup fallback).
//
// refSources holds the FROM node IDs of the in-edges, not their file
// paths: resolving each source's file is deferred to affectedFilesFor,
// which runs only when a delta exists. A body-only edit therefore never
// pays a single GetNode for a referrer — its delta is empty and the
// fallback is never consulted.
//
// idsByKey records the concrete (old) target node IDs that hashed into
// each stable key. The persisted ref-facts sidecar indexes facts by the
// exact target ID — which still embeds the pre-edit line for a
// line-suffixed language — so the durable reverse lookup must be issued
// against these old IDs, not the changed file's fresh post-edit nodes.
type affectedBySnapshot struct {
	symbols    map[string]symbolShape         // stable key → pre-edit shape
	refSources map[string]map[string]struct{} // stable key → referencing source node IDs
	idsByKey   map[string][]string            // stable key → pre-edit target node IDs
}

// snapshotAffectedBy builds the pre-evict snapshot for graphPath. Must
// run before restubIncomingRefs / EvictFile — afterwards the in-edges
// point at unresolved stubs (or are gone) and the old signatures are
// unreadable. Returns nil when the file defines no referenceable
// symbols, which callers treat as "no pass".
//
// The in-edge fan-in is read in one batched GetInEdgesByNodeIDs call so
// the durable backend pays one query for the whole file rather than one
// per symbol; the per-edge source-node lookup is deferred to the delta
// path entirely.
func (idx *Indexer) snapshotAffectedBy(graphPath string) *affectedBySnapshot {
	nodes := idx.graph.GetFileNodes(graphPath)
	if len(nodes) == 0 {
		return nil
	}
	keyByID := make(map[string]string, len(nodes))
	ownIDs := make(map[string]struct{}, len(nodes))
	for _, n := range nodes {
		if n != nil {
			ownIDs[n.ID] = struct{}{}
		}
	}
	refNodes := semanticShapeNodes(nodes)
	if len(refNodes) == 0 {
		return nil
	}
	adj := loadSymbolShapeAdjacency(idx.graph, refNodes, nodes)
	snap := &affectedBySnapshot{
		symbols:    semanticShapeSet(refNodes, adj),
		refSources: make(map[string]map[string]struct{}),
		idsByKey:   make(map[string][]string),
	}
	for _, n := range refNodes {
		key := stableSymbolKey(n)
		snap.idsByKey[key] = append(snap.idsByKey[key], n.ID)
		keyByID[n.ID] = key
	}
	// Reuse the same inbound adjacency that supplied parameter shapes for the
	// live referrer snapshot; no second backend query is needed.
	for id, edges := range adj.inEdges {
		key := keyByID[id]
		if key == "" {
			continue
		}
		for _, e := range edges {
			if e == nil || !graph.IsResolvableRefEdge(e.Kind) {
				continue
			}
			if _, ours := ownIDs[e.From]; ours {
				continue // intra-file reference: re-resolved with the file itself
			}
			set := snap.refSources[key]
			if set == nil {
				set = make(map[string]struct{})
				snap.refSources[key] = set
			}
			set[e.From] = struct{}{}
		}
	}
	return snap
}

// affectedByDelta returns the stable keys of snapshot symbols whose
// contract changed against the freshly indexed node set: shape changed,
// kind changed, or the symbol is gone. A rename is a remove of the old
// key plus an add of the new one, so it lands here through the removed
// side. Newly added symbols are never part of the delta — nothing can
// hold a stale reference to a symbol that did not exist.
func semanticShapeNodes(nodes []*graph.Node) []*graph.Node {
	out := make([]*graph.Node, 0, len(nodes))
	for _, node := range nodes {
		if node == nil || node.Name == "" || !graph.IsReferenceableSymbol(node.Kind) {
			continue
		}
		out = append(out, node)
	}
	// In the order of the source: a store returns the nodes of a file in another one,
	// and what several declarations of one name have is joined.
	slices.SortFunc(out, func(a, b *graph.Node) int {
		return cmp.Or(a.StartLine-b.StartLine, strings.Compare(a.ID, b.ID))
	})
	return out
}

// semanticShapeSet returns the shape of each stable key. A file can declare a name
// several times, as overloads or for several types. Their shapes are joined, so the one
// of the key changes if any of theirs does — coarse but correct for a fan-out gate
// (over-firing is bounded and safe, under-firing leaves a stale edge).
func semanticShapeSet(nodes []*graph.Node, adj symbolShapeAdjacency) map[string]symbolShape {
	shapes := make(map[string]symbolShape, len(nodes))
	for _, node := range semanticShapeNodes(nodes) {
		key := stableSymbolKey(node)
		shape := shapes[key]
		shape.kind = node.Kind
		shape.shape += symbolShapeFromAdjacency(node, adj) + "\n"
		shape.ids = append(shape.ids, node.ID)
		returnType := ""
		if hasHeaderSignature(node) {
			returnType, _ = node.Meta["return_type"].(string)
		}
		shape.returns = append(shape.returns, withoutSpace(returnType))
		shapes[key] = shape
	}
	return shapes
}

func semanticShapeDelta(before, after map[string]symbolShape) []string {
	var delta []string
	for key, old := range before {
		if now, exists := after[key]; !exists || !sameDeclarations(old, now) {
			delta = append(delta, key)
		}
	}
	sort.Strings(delta)
	return delta
}

func affectedByDelta(g graph.Store, snap *affectedBySnapshot, newNodes []*graph.Node) []string {
	newNodes, _ = storedExtractionIdentities(newNodes, nil)
	refNodes := semanticShapeNodes(newNodes)
	current := semanticShapeSet(refNodes, loadSymbolShapeAdjacency(g, refNodes, newNodes))
	return semanticShapeDelta(snap.symbols, current)
}

// affectedFilesFor unions the persisted reverse lookup with the
// pre-evict in-edge snapshot for the delta symbols, excluding the
// changed file itself. The snapshot stores referrer NODE IDs; their
// files are resolved here in one batched GetNodesByIDs — work that runs
// only for a real delta, never on the body-only path. Sorted for
// deterministic truncation and tests.
func (idx *Indexer) affectedFilesFor(changedPath string, deltaKeys []string, snap *affectedBySnapshot) []string {
	fileSet := make(map[string]struct{})
	// Durable reverse lookup: the sidecar answers by concrete target ID,
	// which still embeds the pre-edit line for a line-suffixed language.
	// Issue it against the OLD target IDs the snapshot recorded for each
	// delta key — the changed file's fresh nodes carry new IDs that the
	// seeded sidecar has never seen.
	if r, ok := idx.graph.(graph.RefFactsReader); ok {
		var targetIDs []string
		for _, key := range deltaKeys {
			targetIDs = append(targetIDs, snap.idsByKey[key]...)
		}
		if len(targetIDs) > 0 {
			byFile, err := r.LoadRefFactsByTargets(idx.repoPrefix, targetIDs)
			if err != nil {
				idx.logger.Debug("affected-by: ref-facts reverse lookup failed", zap.Error(err))
			}
			for file := range byFile {
				if file != "" && file != changedPath {
					fileSet[file] = struct{}{}
				}
			}
		}
	}
	// In-edge snapshot fallback: the snapshot stored referrer NODE IDs;
	// resolve them to their files in one batch — work that runs only for a
	// real delta, never on the body-only path.
	srcIDSet := make(map[string]struct{})
	for _, key := range deltaKeys {
		for from := range snap.refSources[key] {
			srcIDSet[from] = struct{}{}
		}
	}
	if len(srcIDSet) > 0 {
		ids := make([]string, 0, len(srcIDSet))
		for id := range srcIDSet {
			ids = append(ids, id)
		}
		byID := idx.graph.GetNodesByIDs(ids)
		for _, n := range byID {
			if n == nil || n.FilePath == "" || n.FilePath == changedPath {
				continue
			}
			fileSet[n.FilePath] = struct{}{}
		}
	}
	files := make([]string, 0, len(fileSet))
	for f := range fileSet {
		files = append(files, f)
	}
	sort.Strings(files)
	return files
}

// reresolveAffectedBy is the pass entry point, called from the
// incremental per-file index path after the changed file itself has
// been re-indexed, re-resolved, and had its own facts re-persisted.
// snap is the pre-evict snapshot (nil ⇒ no-op); newNodes are the
// changed file's freshly added nodes (already repo-prefixed). For each
// affected file it re-runs the per-save resolve pair (forward + reverse,
// batched so the resolver's pass indexes are built once), re-materialises
// external-call placeholders, and re-persists that file's reference
// facts — so an edge that degraded to an unresolved stub also drops its
// stale persisted fact, and a rebound edge records its new resolution.
func (idx *Indexer) reresolveAffectedBy(changedPath string, snap *affectedBySnapshot, newNodes []*graph.Node) []string {
	if snap == nil {
		return nil
	}
	delta := affectedByDelta(idx.graph, snap, newNodes)
	if len(delta) == 0 {
		return nil // body-only edit: no contract change, no fan-out
	}
	files := idx.affectedFilesFor(changedPath, delta, snap)
	if len(files) == 0 {
		return nil
	}
	files, truncation := boundAffectedByFiles(files, idx.affectedByMaxFiles())
	idx.reportAffectedByTruncation(changedPath, truncation)
	// These files did not change, so nothing waits on them for this mutation.
	stats := idx.resolver.ResolveFilesAndIncomingBounded(files)
	resolver.SynthesizeExternalCallsForFiles(idx.graph, idx.externalCallSynthesisEnabled(), files)
	idx.persistRefFactsForFiles(files)
	return stats.DroppedFiles
}
