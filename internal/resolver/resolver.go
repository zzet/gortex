package resolver

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"iter"
	"maps"
	"os"
	"path/filepath"
	"runtime"
	"runtime/pprof"
	"slices"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"go.uber.org/zap"
	"go.uber.org/zap/zapcore"

	"github.com/zzet/gortex/internal/graph"
	"github.com/zzet/gortex/internal/graph/store_sqlite"
	"github.com/zzet/gortex/internal/progress"
)

const unresolvedPrefix = "unresolved::"

const (
	// resolvePendingScanPageRows amortises the fixed SQLite lookup-cache and
	// worker-barrier cost across a larger keyset page. The independent byte cap
	// remains the hard payload bound; compute, mutation, deferred-LSP, guard,
	// and legacy-store chunks deliberately stay at resolvePendingPageRows.
	resolvePendingScanPageRows = 16 * 1024
	resolvePendingPageRows     = 2048
	resolvePendingPageBytes    = 16 << 20
)

type unresolvedStreamPhase uint8

const (
	unresolvedPhaseImports unresolvedStreamPhase = iota
	unresolvedPhaseNonImports
)

func isImportPhaseEdgeKind(kind graph.EdgeKind) bool {
	return kind == graph.EdgeImports || kind == graph.EdgeReExports
}

// unresolvedEdgeStream keeps ResolveAll's raw pending corpus outside Go's
// retained heap. SQLite uses a stable rowid high-water/keyset scan; legacy
// stores use the early-stoppable iterator and retain at most one bounded page
// per bucket. Both backends replay all pending EdgeImports and EdgeReExports
// pages before any non-import page so import-derived reachability and barrel
// re-export evidence do not depend on shard order or page boundaries.
type unresolvedEdgeStream struct {
	ctx             context.Context
	pager           graph.UnresolvedEdgePager
	scan            graph.UnresolvedEdgeScan
	legacy          *unresolvedLegacySpool
	afterID         int64
	initErr         error
	countKnown      bool
	exhausted       bool
	phase           unresolvedStreamPhase
	lastPageImports bool
	pageRows        int
}

func newUnresolvedEdgeStream(store graph.Store) *unresolvedEdgeStream {
	return newUnresolvedEdgeStreamContext(context.Background(), store)
}

func newUnresolvedEdgeStreamContext(ctx context.Context, store graph.Store) *unresolvedEdgeStream {
	if ctx == nil {
		ctx = context.Background()
	}
	stream := &unresolvedEdgeStream{ctx: ctx}
	if pager, ok := store.(graph.UnresolvedEdgePager); ok {
		scan, err := pager.BeginUnresolvedEdgeScan(ctx)
		if err != nil {
			// A store advertising a native pager never falls back to the legacy
			// spool on pager failure. Besides masking the real database error, that
			// fallback walks the complete unresolved corpus; on cancellation it
			// turned a prompt warmup stop into minutes of extra work.
			stream.initErr = err
			return stream
		}
		stream.pager = pager
		stream.scan = scan
		stream.countKnown = scan.PendingBefore >= 0
		stream.exhausted = scan.HighWaterID == 0
		return stream
	}
	legacy, err := newUnresolvedLegacySpoolContext(ctx, store)
	if err != nil {
		stream.initErr = err
		return stream
	}
	stream.legacy = legacy
	stream.scan.PendingBefore = legacy.count
	stream.countKnown = true
	stream.exhausted = legacy.count == 0
	return stream
}

func (s *unresolvedEdgeStream) close() {
	if s.legacy != nil {
		s.legacy.close()
	}
}

func (s *unresolvedEdgeStream) nextPage() ([]*graph.Edge, bool, error) {
	if s.exhausted {
		s.lastPageImports = false
		return nil, true, nil
	}
	if s.initErr != nil {
		return nil, false, s.initErr
	}
	if s.pager != nil {
		return s.nextPagerPage()
	}

	maxRows := resolvePendingPageRows
	if s.pageRows > 0 {
		maxRows = s.pageRows
	}
	page, isImports, exhausted, err := s.legacy.nextPage(maxRows, resolvePendingPageBytes)
	if err != nil {
		return nil, false, err
	}
	s.lastPageImports = isImports
	s.exhausted = exhausted
	return page, exhausted, nil
}

func (s *unresolvedEdgeStream) nextPagerPage() ([]*graph.Edge, bool, error) {
	maxRows := resolvePendingScanPageRows
	if s.pageRows > 0 {
		maxRows = s.pageRows
	}
	for {
		if s.phase == unresolvedPhaseImports {
			importScan := s.scan
			importScan.Kinds = []graph.EdgeKind{graph.EdgeImports, graph.EdgeReExports}
			page, err := s.pager.ReadUnresolvedEdgePage(
				s.ctx, importScan, s.afterID, maxRows, resolvePendingPageBytes,
			)
			if err != nil {
				return nil, false, err
			}
			if page.NextID <= s.afterID && !page.Exhausted {
				return nil, false, fmt.Errorf("unresolved edge pager did not advance after %d", s.afterID)
			}
			// Defensive filter: scan.Kinds is part of the pager contract, and
			// phase 2 visits any non-import row that slips through here.
			var imports []*graph.Edge
			for _, edge := range page.Edges {
				if edge != nil && isImportPhaseEdgeKind(edge.Kind) {
					imports = append(imports, edge)
				}
			}
			if page.Exhausted {
				s.phase = unresolvedPhaseNonImports
				s.afterID = 0
				if len(imports) > 0 {
					s.lastPageImports = true
					s.exhausted = false
					return imports, false, nil
				}
				continue
			}
			s.afterID = page.NextID
			if len(imports) > 0 {
				s.lastPageImports = true
				s.exhausted = false
				return imports, false, nil
			}
			continue
		}

		// Phase 2: non-import edges only. Filter out import-phase kinds in Go
		// so EdgeImports and EdgeReExports that remained unresolved after
		// phase 1 are neither re-processed nor double-counted.
		page, err := s.pager.ReadUnresolvedEdgePage(
			s.ctx, s.scan, s.afterID, maxRows, resolvePendingPageBytes,
		)
		if err != nil {
			return nil, false, err
		}
		if page.NextID <= s.afterID && !page.Exhausted {
			return nil, false, fmt.Errorf("unresolved edge pager did not advance after %d", s.afterID)
		}
		s.afterID = page.NextID
		nonImports := make([]*graph.Edge, 0, len(page.Edges))
		for _, edge := range page.Edges {
			if edge != nil && !isImportPhaseEdgeKind(edge.Kind) {
				nonImports = append(nonImports, edge)
			}
		}
		if page.Exhausted {
			s.lastPageImports = false
			s.exhausted = true
			return nonImports, true, nil
		}
		if len(nonImports) > 0 {
			s.lastPageImports = false
			s.exhausted = false
			return nonImports, false, nil
		}
	}
}

// resolveProfileStarted guards the one-shot GORTEX_RESOLVE_CPUPROFILE capture
// so only the first full resolve pass is profiled.
var resolveProfileStarted atomic.Bool

// ErrReindexWriteRefused reports that the backing store refused or dropped an
// edge reindex batch (for example because the SQLite writer gate stayed
// contended past its bounded retry window). Callers that certify durable policy
// state must leave it uncertified until a subsequent pass applies the rebinds.
var ErrReindexWriteRefused = errors.New("resolver: edge reindex batch refused")

func reindexEdgesApplied(g graph.Store, batch []graph.EdgeReindex) bool {
	if len(batch) == 0 {
		return true
	}
	if writer, ok := g.(interface {
		ReindexEdgesApplied([]graph.EdgeReindex) bool
	}); ok {
		return writer.ReindexEdgesApplied(batch)
	}
	g.ReindexEdges(batch)
	return true
}

func reindexEdgesAppliedWithWindow(g graph.Store, batch []graph.EdgeReindex, maxWait time.Duration) bool {
	if len(batch) == 0 {
		return true
	}
	if maxWait > 0 {
		if writer, ok := g.(interface {
			ReindexEdgesTryApplied([]graph.EdgeReindex, time.Duration) bool
		}); ok {
			return writer.ReindexEdgesTryApplied(batch, maxWait)
		}
	}
	return reindexEdgesApplied(g, batch)
}

func reindexUnresolvedTargetsApplied(
	targeter graph.UnresolvedEdgeTargetBatchReindexer,
	batch []graph.UnresolvedEdgeTargetReindex,
) bool {
	if len(batch) == 0 {
		return true
	}
	if writer, ok := targeter.(interface {
		ReindexUnresolvedEdgeTargetsApplied([]graph.UnresolvedEdgeTargetReindex) bool
	}); ok {
		return writer.ReindexUnresolvedEdgeTargetsApplied(batch)
	}
	targeter.ReindexUnresolvedEdgeTargets(batch)
	return true
}

// ResolveStats holds counts from a resolution pass.
type ResolveStats struct {
	Resolved   int `json:"resolved"`
	Unresolved int `json:"unresolved"`
	External   int `json:"external"`
	// DroppedFiles must be re-extracted before certifying incremental resolution.
	DroppedFiles []string `json:"-"`
	// WriteRefused reports that the backing store refused or dropped at least
	// one edge reindex batch during this pass. Callers that certify durable
	// policy state must not certify a pass whose writes were refused.
	WriteRefused bool `json:"write_refused,omitempty"`
	// RefusedRebindFiles names sources whose incremental rebind batch the
	// store could not confirm. Only stores with a checked apply report it.
	RefusedRebindFiles map[string]struct{} `json:"-"`
	// ReboundFiles names the sources of waiting references the incoming leg
	// bound to a declaration other than the one they held before the edit.
	// Their files are not in the edit's own frontier.
	ReboundFiles map[string]struct{} `json:"-"`
	// ReboundParentTypes names child types whose declared parent targets
	// changed: incoming rebinds excluding restub round trips, and changes
	// compared with a re-parsed file's pre-eviction parent surface.
	ReboundParentTypes  []string `json:"-"`
	ReboundCSharpParent bool     `json:"-"`
	PartialTypeIDs      []string `json:"-"`
	RebindPartialNames  []string `json:"-"`
	boundParentTargets  map[string]map[ParentTarget]struct{}
	// boundFiles names the files of every waiting reference that a pass over
	// files or over names bound, except to something in the files the pass
	// resolves (ownFiles). Beside ReboundFiles these are the references that came
	// back to the target they held before the edit, and those bound to a file or
	// to a name outside the graph: their edges were written too. boundKnown says
	// that no file is missing. BoundFiles reports both.
	boundFiles map[string]struct{}
	ownFiles   map[string]struct{}
	boundKnown bool
	// LSP* exposes the deferred whole-pass circuit-breaker outcome. These are
	// diagnostic counters: skipped edges keep the heuristic result produced by
	// the normal resolve cascade and remain eligible for a later full pass.
	LSPDeferred        int  `json:"lsp_deferred,omitempty"`
	LSPAttempted       int  `json:"lsp_attempted,omitempty"`
	LSPResolved        int  `json:"lsp_resolved,omitempty"`
	LSPBudgetSkipped   int  `json:"lsp_budget_skipped,omitempty"`
	LSPBudgetExhausted bool `json:"lsp_budget_exhausted,omitempty"`
	// PendingBefore / PendingAfter record the pending-edge count before and
	// after the scope filter (see SetScope). Diagnostic only — the
	// warm-restart master-resolve log surfaces them so a scoped pass's
	// reduction is visible. Zero (omitted) on the unscoped whole-graph path.
	PendingBefore int `json:"pending_before,omitempty"`
	PendingAfter  int `json:"pending_after,omitempty"`
	// AttributionSkipped is set when ResolveAllContext returned before the
	// attribution tail, including the C# partial merge. A full pass can also
	// run with zero pending edges and still attribute, so callers must not
	// treat PendingBefore == 0 as "the merge was skipped".
	AttributionSkipped bool `json:"-"`
	// IncomingAdmission* carry the bounded incoming-stub admission's
	// completeness fact for this pass (graph.IncomingSourceAdmission). A file
	// defining a common name parks unbound references from the whole corpus on
	// its stub ids, so the admission is charged against the shared
	// incoming-source CEILING (MaxIncomingSourceCandidateRows). What every leg
	// shares is that constant, not one budget object: each call site passes a
	// nil budget and AdmitIncomingRowsBounded then allocates a fresh
	// IncomingSourceBudget per admission (bounded_incoming_sources_scoped.go:99-101),
	// so the legs refuse independently. Refused means the ceiling fired and the pass
	// admitted NOTHING from the incoming leg — the parked edges are untouched,
	// not partially rebound. A caller that cannot read this fact cannot tell a
	// complete reverse pass from a bounded one.
	IncomingAdmissionInspected int  `json:"incoming_admission_inspected,omitempty"`
	IncomingAdmissionLimit     int  `json:"incoming_admission_limit,omitempty"`
	IncomingAdmissionRefused   bool `json:"incoming_admission_refused,omitempty"`
	// IncomingAdmissionDropped is the size of the hole: the parked references
	// a refused leg left unadmitted. A pass with Dropped > 0 did LESS work than
	// a complete one, and it is the number a consumer needs to say so.
	//
	// Each physical row is counted ONCE, which is what separates it from
	// Inspected. A pass runs its incoming leg twice over the SAME stub keys —
	// once in the preparation frontier (recordFrontierIncomingAdmission, reached
	// from ResolveFileAndIncoming and ResolveFilesAndIncoming) and once in the
	// resolve leg (resolveIncomingStubKeysLocked:3417, charged at :3428) — and
	// both refuse independently: each admission gets its own budget. Inspected is
	// documented as "admissions, not unique edges" and accumulates; Dropped
	// makes a claim about a count of REFERENCES, so charging the second leg
	// again would report twice the hole that exists.
	IncomingAdmissionDropped int `json:"incoming_admission_dropped,omitempty"`
	// IncomingPages is how many pages resolved an incoming leg that the ceiling
	// had refused (finishIncomingLeg). Refused and Dropped then report only what
	// the pages left for a later pass (IncomingBacklog).
	IncomingPages int `json:"incoming_pages,omitempty"`

	// pageIncoming is set for a pass that resolves a refused incoming leg in
	// pages, and incomingOverflow is what is left for them.
	pageIncoming     bool
	incomingOverflow *incomingOverflow
	// changedKeys is what IncomingEvidence reports, nil without evidence.
	changedKeys map[string]struct{}

	// incomingAdmissionCharged is the set of refused key sets already charged
	// to IncomingAdmissionDropped: each admission's key-set digest
	// (incomingAdmissionChargeKey), appended with a `;` separator. Unexported:
	// it is bookkeeping for the field above, never part of the wire shape. Two
	// legs over the same keys refuse the same physical rows; two legs over
	// DIFFERENT key sets refuse disjoint ones and both are charged.
	//
	// A STRING rather than a set, deliberately. ResolveStats is copied whole in
	// at least one place — `beforeIncoming := *stats` (:2956), which reads the
	// copy for the phase log's int deltas — and a map field would make that
	// copy alias this bookkeeping, so a later edit that charged through the
	// copy would silently corrupt the original's charge set. A string is
	// immutable: appending to the copy cannot be seen by the original, and the
	// worst a stray copy can do is re-charge a hole it already owns.
	incomingAdmissionCharged string
}

// recordIncomingAdmission puts a bounded incoming admission's completeness
// fact on the pass stats. Refused is set only for the typed limit error: a
// cancellation is a different outcome and must not read as "the bound fired".
//
// Every consumer of a bounded admission calls this before acting on what the
// admission returned — including the consumers whose leg then collapses to
// "nothing to do", because a refused leg and an empty leg are the same shape
// and only this fact separates them.
//
// keys is the key set the admission read for, and it is what keeps Dropped a
// count of references rather than of refusals: a pass that runs both incoming
// legs refuses the same physical rows twice, and only the identity of the key
// set can say so. Inspected keeps accumulating — its contract is "admissions,
// not unique edges".
func recordIncomingAdmission(stats *ResolveStats, keys []string, fact graph.IncomingSourceAdmission, err error) {
	if stats == nil {
		return
	}
	stats.IncomingAdmissionInspected += fact.Inspected
	if fact.Dropped > 0 {
		if charge := incomingAdmissionChargeKey(keys); charge != "" {
			// Every entry is a fixed-width hex digest followed by `;`, and a
			// digest carries no `;`, so a substring hit can only be a whole
			// entry — no boundary-straddling false positive is expressible.
			if !strings.Contains(stats.incomingAdmissionCharged, charge) {
				stats.incomingAdmissionCharged += charge + ";"
				stats.IncomingAdmissionDropped += fact.Dropped
			}
		}
	}
	if fact.Limit > 0 {
		stats.IncomingAdmissionLimit = fact.Limit
	}
	var limit *graph.BoundedLocalizationLimitError
	if errors.As(err, &limit) {
		stats.IncomingAdmissionRefused = true
	}
}

// incomingAdmissionChargeKey is the identity of one admission's key set: the
// deduplicated keys in sorted order, hashed so the bookkeeping entry stays a
// fixed 64 hex characters whatever the frontier's size. The two legs of a pass
// build their stub keys independently (the frontier's incomingStubKeys walk vs
// resolveIncomingLocked's per-node walk), so they agree on the SET and not on
// the order — sorting is what makes them the same charge.
//
// An empty key set can never produce a drop (AdmitIncomingRowsBounded returns
// before charging), so "" is not a chargeable identity and is reported as such.
func incomingAdmissionChargeKey(keys []string) string {
	if len(keys) == 0 {
		return ""
	}
	uniq := make([]string, 0, len(keys))
	seen := make(map[string]struct{}, len(keys))
	for _, key := range keys {
		if key == "" {
			continue
		}
		if _, dup := seen[key]; dup {
			continue
		}
		seen[key] = struct{}{}
		uniq = append(uniq, key)
	}
	if len(uniq) == 0 {
		return ""
	}
	sort.Strings(uniq)
	sum := sha256.New()
	for _, key := range uniq {
		_, _ = sum.Write([]byte(key))
		_, _ = sum.Write([]byte{0})
	}
	return hex.EncodeToString(sum.Sum(nil))
}

// logIncomingAdmissionRefusal is the one Warn shape every bounded incoming leg
// uses. Nothing else in the package logs a refusal, so a leg that forgets the
// fact is visible as a missing call site rather than as a differently worded
// log line. A nil error is not a refusal and logs nothing.
func logIncomingAdmissionRefusal(logger *zap.Logger, leg string, stubKeys int, fact graph.IncomingSourceAdmission, err error) {
	if err == nil || logger == nil {
		return
	}
	logger.Warn("resolver: incoming stub admission refused",
		zap.String("leg", leg),
		zap.Int("stub_keys", stubKeys),
		zap.Int("inspected", fact.Inspected),
		zap.Int("dropped", fact.Dropped),
		zap.Int("limit", fact.Limit),
		zap.Error(err))
}

// recordFrontierIncomingAdmission is the frontier-shaped pair of the two calls
// above: a consumer that holds an incrementalFileFrontier must publish its
// incoming leg's completeness fact before it looks at frontier.pending, which
// a refusal has already emptied of every incoming entry.
func recordFrontierIncomingAdmission(logger *zap.Logger, stats *ResolveStats, frontier incrementalFileFrontier, leg string) {
	stats.noteChangedKeys(frontier)
	recordIncomingAdmission(stats, frontier.stubKeys, frontier.incomingAdmission, frontier.incomingRefusal)
	if frontier.incomingAdmission.Refused && stats.pageIncoming {
		stats.incomingOverflow = &incomingOverflow{parked: frontier.parkedRows, carry: frontier.carry}
		return
	}
	logIncomingAdmissionRefusal(logger, leg, len(frontier.stubKeys), frontier.incomingAdmission, frontier.incomingRefusal)
}

// Resolver resolves unresolved edge targets to actual graph node IDs.
//
// dirIndex / lastDirIndex are scratch maps populated for the duration
// of a single ResolveAll/ResolveFile pass so resolveImport can look up
// candidate file nodes in O(1) instead of scanning the whole graph per
// import edge. On large repos (vscode ≈ 150k nodes / 5k imports) the
// old full scan made ResolveAll the dominant cost of a cold index
// (8m of a 9m wall-clock). Maps are cleared between passes.
//
// mu serializes ResolveAll and ResolveFile because both reset and
// repopulate the scratch maps as part of their first step. Without
// it, two concurrent file-watcher debounce goroutines firing on the
// same per-repo Indexer (each calls Resolver.ResolveFile via
// Indexer.IndexFile) crash the daemon with "concurrent map writes"
// in buildDirIndexes.
type Resolver struct {
	goPackageOwnership          GoPackageOwnershipLookup
	goPackageOwnershipFactory   GoPackageOwnershipFactory
	goPackageOwnershipInventory bool
	goPackageOwnershipPrepared  map[string]GoPackageOwnershipLookup
	graph                       graph.Store
	writeCounters               func() store_sqlite.VFSIOMark
	writeCounterDefault         atomic.Pointer[func() store_sqlite.VFSIOMark]
	logger                      *zap.Logger
	dirIndex                    map[string][]graph.FileNodeIdentity
	lastDirIndex                map[string][]graph.FileNodeIdentity
	// cppIncludeMemo and cppFileMemo hold what cppIncludes found out in one pass,
	// or while the guard checks one batch of calls.
	cppIncludeMemo sync.Map // file path -> cppIncludeSet
	cppFileMemo    sync.Map // file path -> bool
	// pythonInitMemo memoizes Python package __init__ lookups for re-export
	// following; it is replaced whenever dirIndex is built, grown or cleared.
	pythonInitMemo       *sync.Map
	luaByBase            map[string][]graph.FileNodeIdentity
	buildPendingDirIndex func()
	// OnComputeDone, when set, fires once per ResolveAll immediately after
	// the parallel compute loop has committed — BEFORE the deferred LSP
	// batch and the serial refinement tail (guard, attribution, dispatch
	// reconcile, terminal stamping). At that point every same-repo reference
	// the pass will resolve is already queryable; the LSP batch and the tail
	// only verify, override, and revert on top of a queryable graph. The
	// deferred LSP batch deliberately sits past this hook: its store-standing
	// yield measured 0.19% of the pending set while costing 450–512s of cold
	// wall, and the daemon uses this hook to mark the graph queryable minutes
	// before that verification work completes.
	OnComputeDone func()
	// receiverTypeIdxByDir memoizes, per package directory, the Go type index
	// the per-file method-receiver rebind builds. On a scoped tail that visits
	// every file of a D-file package, building it once per package (O(D)) rather
	// than once per file (O(D^2) GetFileNodes) removes the quadratic. Cleared
	// with dirIndex — it is only valid while the type nodes it indexes are held
	// stable for the duration of one ResolveAll/ResolveFile pass.
	receiverTypeIdxByDir map[string]map[pkgKey]string
	// cppIncludeDirs maps a repo-relative C/C++ source file to its ordered
	// include search path (the `-I` / `-isystem` dirs from compile_commands.json),
	// so a quoted/angle include resolves against the real compiler dir set
	// (deterministic, collision-breaking) before the suffix-unique fallback.
	// Populated by the indexer via SetCppIncludeDirs before ResolveAll.
	cppIncludeDirs map[string][]string
	// cppFallbackDirs is the heuristic include-root search path used when a
	// repo has no compile_commands.json: conventional dirs (include/src/inc/
	// api/lib) plus top-level header dirs, in priority order. The ordered
	// probe runs against it so collisions break deterministically even with
	// no compile DB. Populated by the indexer via SetCppFallbackIncludeDirs.
	cppFallbackDirs []string
	// providesForIdx maps `provides_for: AbstractName` (from @Module
	// useClass entries) → the set of concrete class names bound to it.
	// Populated once at the start of ResolveAll; consulted in O(1) by
	// resolveMethodCall's DI-binding fallback instead of re-walking
	// graph.AllEdges per call edge. Nil outside a resolution pass and
	// empty-but-non-nil when the graph has no @Module bindings, so
	// callers can short-circuit with len().
	providesForIdx map[string]map[string]struct{}
	// providesRowsSource, when set, answers the pass's provides rows by
	// source repository instead of a scan of every provides edge
	// (SetProvidesRowsSource).
	providesRowsSource func() map[string][]*graph.Edge
	// depContractSource, when set, answers the pass's dependency-module
	// contract read (SetDepContractSource).
	depContractSource func(repoPrefixes []string) iter.Seq[graph.RepoNodeIdentity]
	// reachableDirsByFile maps caller-file ID → set of directories
	// reachable from that file (own dir ∪ directories of files reached
	// via EdgeImports ∪ tagged exact file paths). Populated once at the start of ResolveAll/
	// ResolveFile; consulted by resolveMethodCall to drop candidates
	// that live in packages the caller doesn't import. Without this,
	// the name-only fallback picks an arbitrary alphabetically-first
	// candidate across the whole graph, which produced bugs like
	// `RegisterAll` resolving to `OverlayManager.Register` simply
	// because "OverlayManager" sorts before "Registry".
	reachableDirsByFile map[string]map[string]struct{}
	// dirByFilePath memoises filePathDir(path) for every indexed file,
	// built once alongside reachableDirsByFile. filterByReachability runs in
	// the parallel resolver workers and otherwise recomputes filePathDir
	// per candidate per edge — ~20% of resolution CPU on a large TS monorepo
	// (filepathlite.Dir/Clean dominate). Read-only after build, so the
	// workers share it lock-free.
	dirByFilePath map[string]string
	// retargetedTestCallFiles accumulates the caller files of EdgeCalls
	// edges a resolution pass bound where the caller is test-classified
	// (test file path, or an is_test-stamped source symbol). The test
	// projection skips unresolved calls, so a call that resolves LATER
	// needs its caller reconciled — but the definition-side derived plan
	// never names the caller file. Consumers drain this frontier via
	// TakeRetargetedTestCallFiles after resolution and re-run the scoped
	// test projection over it. Guarded by retargetedMu: the parallel
	// apply loop holds r.mu, but single-file passes and the deferred LSP
	// apply note entries on their own paths.
	retargetedMu            sync.Mutex
	retargetedTestCallFiles map[string]struct{}
	// importEdgeGen counts imports-kind edge writes noted while a resolve
	// pass may hold pass-scoped import-adjacency retention. Write-site
	// verdicts live at noteImportEdgeWrite's callers.
	importEdgeGen uint64
	// importDirtyFiles names caller files whose stored import adjacency was
	// rewritten with known provenance; prepare deletes exactly these keys
	// from the pass-scoped retention instead of clearing it wholesale.
	importDirtyFiles map[string]struct{}
	// depModuleIndex bridges Go imports to dep::<module> contract
	// nodes emitted from go.mod. Keyed by RepoPrefix (the dep node's
	// owning repo) so we never link an import in repo A to a dep
	// declared by repo B's go.mod. Each entry list is sorted by
	// modulePath length descending so longest-prefix wins when
	// modules nest (e.g. aws-sdk-go-v2 vs aws-sdk-go-v2/service/s3).
	// Without this index, every dep::* contract node sits in the
	// graph with zero incoming edges — go.mod records the dependency
	// but no edge points consumers at it. Built once per Resolve*
	// pass, torn down at the end.
	depModuleIndex map[string][]depModuleEntry
	// mu serialises resolution phases against the shared graph.
	// Pointer so every Resolver built from the same graph.Store
	// locks the same mutex — necessary for MultiIndexer's per-repo
	// goroutines, each of which spawns its own Resolver instance.
	// Without the shared lock, concurrent ResolveAll passes race on
	// edge mutations (resolveImport writes e.To while another goroutine
	// iterates a shared edge projection).
	mu *sync.Mutex
	// scratchGeneration changes whenever a pass tears down shared Resolver
	// scratch. ResolveAll snapshots it before releasing mu between chunks; a
	// same-instance interactive resolve that interleaves and clears the caches
	// forces the current page's indexes and lookup cache to be rebuilt after
	// relock. Guarded by mu.
	scratchGeneration uint64
	// chunkYieldHook is a deterministic same-instance interleave seam used by
	// resolver tests. Nil in production.
	chunkYieldHook func()
	// validateLiveness turns on the concurrent-edit guard on the chunked
	// ResolveAll path: it releases mu between chunks so an interactive edit
	// can interleave and evict an edge the pass already resolved. With it on,
	// the per-chunk apply and guardCrossPackageCallEdges skip an evicted edge
	// (reindexing one half-resurrects it and can panic). Off (the default and
	// every non-chunked path) it is a no-op — nothing mutates the graph
	// mid-pass. Set only inside ResolveAll.
	validateLiveness bool

	// bulkMode is set true by ResolveAll for the duration of its parallel
	// worker fan-out and dropped around the inter-chunk mutex yield. While it
	// is on, resolveEdge skips the synchronous per-edge tryResolveViaLSP
	// round-trip: an LSP definition lookup serialises inside the helper, so a
	// TS/JS-dense chunk otherwise degenerates to serial-LSP-latency × chunk
	// size while every other worker idles at the barrier. The heuristic
	// cascade still runs; edges it leaves unresolved that the helper could
	// bind are collected and resolved once, off the barrier, in a deferred
	// batch after the loop (see resolveDeferredLSP). Dropped around the yield
	// so an interactive ResolveFile that interleaves on a shared Resolver
	// instance still gets inline LSP precision. Independent of scope /
	// validateLiveness; never set on any single-file path.
	bulkMode bool

	// passWriteRefused points at the active non-yielding locked pass's
	// refused-write flag, guarded by r.mu. Any sub-pass write that SQLite drops
	// under writer-gate contention flips it so the enclosing pass refuses to
	// report a clean apply. Never held across an r.mu yield.
	passWriteRefused *bool

	// pendingGuardReverts retains cross-package guard reverts whose write was
	// refused under writer-gate contention so a subsequent resolve pass finishes
	// reverting the weak-tier edges even when they are no longer unresolved.
	pendingGuardReverts []PendingGuardRevert

	// pendingTailRetryAll marks that an unscoped ResolveAllContext pass aborted
	// on a refused write so a subsequent unscoped retry does not short-circuit
	// on len(pending) == 0 before completing tail passes and terminal stamping.
	pendingTailRetryAll bool

	// pendingTailRetryScopes tracks per-repo scopes whose ResolveAllContext
	// pass aborted on a refused write so a scoped pass for another repo cannot
	// clear pending tail work belonging to this scope or an unscoped pass.
	pendingTailRetryScopes map[string]struct{}

	// pendingAttribFiles remembers incremental file frontiers whose attribution
	// pass was refused so a retry with len(pending) == 0 still runs full
	// per-file attribution instead of taking the no_pending fast path.
	pendingAttribFiles map[string]struct{}

	// takeRetryState / saveRetryState hand off MasterRetryState strictly while
	// r.mu (g.ResolveMutex()) is held so concurrent short-lived resolvers on
	// separate repo lanes cannot dequeue another lane's pending retry items.
	// retryBridgeGraph pins the bridge to the store installed alongside it so a
	// temporary SetGraph(inMemShadow) cold build never touches durable retry state.
	takeRetryState       func(RetryTakeOpts) (MasterRetryState, uint64)
	saveRetryState       func(MasterRetryState, RetryBridgeSaveMeta)
	hasPendingBridgeRepo func(string) bool
	knownBridgePrefixes  func() []string
	retryRepoPrefix      string
	retryBridgeGraph     graph.Store
	passReindexMaxWait   time.Duration
	beforeResolveLock    func()

	// lookupCache holds per-pass batched results from GetNodesByIDs /
	// FindNodesByNames. Populated by ResolveAll/ResolveFile before
	// the worker fan-out and cleared on return. Workers consult these
	// maps first; misses fall through to the underlying Store.
	//
	// Without the cache, the resolver fires ~3-10 store point lookups
	// per pending edge — across 10-30k unresolved edges that's 100k+
	// queries, each one a round trip on disk backends (~ms each).
	// With the cache the same information lands in two batched
	// queries per pass.
	nodeByID map[string]*graph.Node
	// missingNodeByID contains only IDs requested by the current page's
	// completed source hydration that the backend omitted (or returned nil).
	// It prevents dangling From IDs from falling into a point-query N+1 while
	// remaining generation-local; clearLookupCache tears it down on every page
	// and interleaving resolver mutation boundary.
	missingNodeByID map[string]struct{}
	// targetMarks holds declarationMarks by file, for the targets that references
	// remember. The workers of a pass fill it.
	targetMarksMu sync.Mutex
	targetMarks   map[string]map[string]string
	rustReexports map[string][]string // the paths that a file re-exports, under the same lock
	rustLibraries rustLibraryNames    // under the same lock
	rustExamples  rustExampleCache    // Cargo example target keys, cleared with the lookup caches
	swiftPackages map[string]bool     // manifests looked for, under the same lock

	nodesByName     map[string][]*graph.Node
	nodesByQualName map[string][]*graph.Node
	// nodesByRepoLanguageName is the authoritative per-pending-page cache for
	// normal resolution. It is keyed by exact repository plus compatible source
	// language family, so a Go call never materialises or examines Python
	// definitions merely because they share a name. nodesByRepoName is the
	// repository-only compatibility cache for tail passes that lack an edge
	// language; unlike the former nodesByName scan it never crosses repositories.
	nodesByRepoLanguageName map[resolverNameLookupScope]map[string][]*graph.Node
	nodesByRepoName         map[string]map[string][]*graph.Node
	// nameLookupKeepsAllKinds makes the name warm-up read every kind for Go
	// bare-name references too, as it did before goBareNameIgnoredKinds;
	// tests compare the two.
	nameLookupKeepsAllKinds bool
	// nodesByExternLanguageName is the authoritative global candidate cache for
	// explicit extern targets. Its language-family key prevents same-named Go,
	// Python, and other definitions from leaking into one another while retaining
	// language-neutral candidates.
	nodesByExternLanguageName map[string]map[string][]*graph.Node
	// namesMiss keeps, for the rest of a page, the answers namesInScopeMiss
	// read for names the warm-up did not: written by the parallel resolve
	// workers, so namesMissMu guards it. Cleared with the page caches, and
	// before an edit can interleave.
	namesMiss   map[resolverNameLookupScope]map[string][]*graph.Node
	namesMissMu sync.RWMutex
	// namesMissFailLogged is set once namesInScopeMiss has logged a failed
	// lookup at Warn in this pass; the pass's later failures log at Debug, so
	// a failing store does not log one Warn line per edge.
	namesMissFailLogged atomic.Bool
	// lowerLayerFields, when set, answers the same-directory Go field
	// ambiguity check against the layer beneath a sparse layer build. It is
	// installed for that pass only (SetLowerLayerFieldLookup).
	lowerLayerFields *lowerLayerFieldState
	// lowerLayerMethods, when set, answers which other methods of a name the
	// layer beneath a sparse layer build has (SetLowerLayerMethodLookup).
	lowerLayerMethods *lowerLayerMethodState

	// Shared by parallel resolution workers and the subsequent guard jobs.
	goImportsByFile sync.Map // file path -> func() goFileImports, cleared after each pass
	goRootPathProof sync.Map // goRootPath -> func() bool, cleared after each pass
	declSpansByFile sync.Map // file path -> []declSpan, cleared after each pass
	javaImports     sync.Map // file path -> func() []string, cleared after each pass

	// Page-local JS/TS and Rust import evidence. Adjacency is prefetched
	// for callers and loaded on demand for barrels outside that frontier.
	importsByCaller    map[string]*callerImportEvidence
	importOutByFile    map[string][]*graph.Edge
	requireNodeByID    map[string]*graph.Node
	rustValueProviders rustCargoProviders
	importFilesMu      sync.RWMutex

	// csharpNSByFile memoises each C# file's visible namespaces (usings
	// + own namespace chain). Built lazily inside the parallel resolve
	// workers — csharpNSMu guards it — and cleared with the per-pass
	// lookup caches. See csharp_ns_narrow.go.
	csharpNSByFile map[string]csharpFileNS
	csharpNSMu     sync.RWMutex

	// javaImportsByFile memoises the types that each Java file imports one by
	// one. It lives as long as csharpNSByFile, under the same lock. See
	// java_import_narrow.go.
	javaImportsByFile map[string]map[string]string

	// csharpGlobalByDir maps a compilation-unit key (nearest-ancestor
	// csproj directory, else the declaring file's directory) to the
	// namespaces its files' `global using` directives import;
	// csharpProjDirs is the csproj-owning directory set the keying
	// uses. nil = not built; derived lazily under csharpNSMu from the
	// persistent sources below — NOT rebuilt by a workspace scan per
	// scoped resolve (see scopedCSharpVisibilityInvalidate), and NOT
	// cleared by the per-page clearLookupCache.
	csharpGlobalByDir map[string][]string
	csharpProjDirs    map[string]struct{}

	// csharpGlobalDecls / csharpGlobalStaticDecls / csharpProjFiles are
	// the SOURCES the derived index above is built from: fileID → its
	// global_usings / global_using_static stamps, and the csproj file
	// IDs. Seeded by ONE workspace scan and then maintained by
	// scopedCSharpVisibilityInvalidate, so the scoped resolve entries
	// stop paying an O(all files) rebuild per save.
	// csharpGlobalStaticByDir is the static form's derived unit index —
	// same keying and lifetime as csharpGlobalByDir.
	csharpGlobalDecls       map[string][]string
	csharpGlobalStaticDecls map[string][]string
	csharpGlobalStaticByDir map[string][]string
	csharpProjFiles         map[string]struct{}
	csharpVisSeeded         bool

	// csharpTypeNodesByName memoises the repo-scoped type/interface
	// lookup the extension binder's eligibility rules repeat per call
	// edge, and csharpAncestorsByType the transitive base/interface
	// closure per type node — one hierarchy walk per unique receiver
	// type per pass instead of one per call site. Same lifetime and
	// lock as csharpGlobalByDir above.
	csharpTypeNodesByName map[string][]*graph.Node
	csharpAncestorsByType map[string]*csharpAncestors
	// csharpMemberNamesByType memoises each type's declared member-name
	// set for the instance-member claims gate. Same lifetime and lock.
	csharpMemberNamesByType map[string]map[string]struct{}

	// incrementalSkip holds the source-shapes of a single re-resolved file's
	// out-edges that were already unresolved before the edit; the forward
	// pass skips them. Set/cleared around ResolveFileAndIncoming by the
	// single-file index path. nil on every batch/whole-graph pass.
	incrementalSkip      map[string]struct{}
	incrementalTerminals map[graph.EdgeIdentity]*graph.Edge
	// carryOverFiles: see SetCarryOverFiles. Same lifetime as incrementalSkip.
	carryOverFiles map[string]struct{}
	// phpDispatchFiles, when set, limits a PHP override-dispatch pass to
	// calls recorded in those files. A deletion importer is re-resolved
	// without the whole-graph tail, and its untyped calls have to fan out
	// the way a full index does.
	phpDispatchFiles map[string]struct{}
	// phpDispatchDirect / phpDispatchClosure cache the PHP hierarchy for one
	// file-scoped dispatch. That pass used to rebuild it for the unresolved
	// walk, the heuristic rebind, and the interface sibling restore.
	// phpDispatchLazy fills those maps for the names the scoped pass asks
	// about, instead of walking every type in the store.
	phpDispatchDirect         map[string]map[string]bool
	phpDispatchClosure        map[string]map[string]bool
	phpDispatchHierarchyBuilt bool
	phpDispatchLazy           *phpLazyHierarchy
	// priorBindings are the forward leg's carried bindings (prior_bindings.go);
	// carriedReindex / carriedJobs are the carried edges awaiting the outgoing
	// leg's apply.
	priorBindings  map[string]PriorBinding
	carriedReindex []graph.EdgeReindex
	carriedJobs    []reindexJob
	// applyLegs, when set, times the reindex apply's legs for the resolve
	// leg running it (the "resolver: resolve legs" record).
	applyLegs *attributionLegs

	// priorDeclarations holds the changed files' declaration surfaces as they
	// were immediately before the mutation an incremental resolve catches up,
	// and incomingCarried the stub keys whose declarations that mutation left
	// unchanged (see incoming_declaration_scope.go). Both are set and cleared
	// around one incremental file resolve; nil on every other pass.
	priorDeclarations   map[string]DeclarationSurface
	priorParentBindings map[string]PriorParentBinding
	priorCSharpPartials []PriorCSharpPartial
	incomingCarried     *incomingCarry
	// parentsOfType keeps the answers of parentTypes; nil unless one step asks for
	// the same types many times and changes no link meanwhile.
	parentsOfType map[typeQuestion][]*graph.Node
	// incomingRepos are the repositories whose files the running incoming pass is
	// about; nil for any. incomingFiles are the files, if it knows them.
	incomingRepos map[string]struct{}
	incomingFiles []string
	// evidenceScopingOff is the configuration turning evidence scoping off
	// (SetEvidenceScoping(false)); the zero value is on. EvidenceScopeEnv
	// overrides it.
	evidenceScopingOff bool

	// incrementalNodesByFile / incrementalOutByNode are the bounded file and
	// adjacency frontier preloaded by ResolveFilesAndIncoming. The attribution
	// tail reuses them across its six passes so a package-sized partial resolve
	// never falls back to GetFileNodes/file adjacency once per pass per file.
	incrementalNodesByFile        map[string][]*graph.Node
	incrementalOutByNode          map[string][]*graph.Edge
	incrementalDetached           map[string][]*graph.Edge // by recording file
	incrementalAttributionReindex []graph.EdgeReindex
	// incrementalSiblingPaths are the frontier's same-package files whose
	// nodes are not loaded yet: the first attribution read of any of them
	// batch-loads them all (incrementalFileNodes).
	incrementalSiblingPaths map[string]struct{}

	// lspHelper, when non-nil, is consulted before falling back to
	// AST heuristics for cross-file dispatch in languages whose
	// helper-reported extensions match (today: TS/JS/JSX/TSX via
	// tsserver). See lsp_helper.go for the contract. Set via
	// SetLSPHelper before ResolveAll runs.
	lspHelper LSPHelper
	// passLSPHelper is active while a resolve pass owns mu. Interactive
	// resolves start with their own helper when a bulk pass yields mu.
	passLSPHelper LSPHelper
	// lspResolvePassBudget bounds when NEW helper attempts may start in the
	// deferred LSP batch of a whole-graph ResolveAll — it is not a phase
	// wall bound. Per-page spool/hydration/liveness overhead is bounded by
	// the expensive-path cutoff derived from it (4×, floor 60s): once
	// tripped, remaining spool pages drain record-only. Zero intentionally
	// means unlimited for compatibility and disables the cutoff. Individual
	// helper calls retain their own timeout, so attempts can overrun by at
	// most the one call already in flight.
	lspResolvePassBudget time.Duration

	// lspSpoolPageRows overrides the deferred-LSP spool page size; zero uses
	// resolvePendingPageRows. Test-only injection point so multi-page drain
	// behaviour is exercisable without thousand-row fixtures.
	lspSpoolPageRows int
	// pendingPageRows overrides the unresolved-edge stream page size; zero uses
	// resolvePendingScanPageRows (native pager) or resolvePendingPageRows
	// (legacy spool). Test-only injection point for page-boundary tests.
	pendingPageRows int
	// lspNow overrides the clock the expensive-path cutoff reads; nil uses
	// time.Now. Test-only injection point — cutoff tests must not sleep.
	lspNow func() time.Time

	// hotCache retains node-by-ID and repository-scoped name-group lookups
	// across the pages of one resolver pass (see resolve_hot_cache.go). It is
	// mutated only from the pass's serial phases — page prepare, lookup warm,
	// and guard warm — never from parallel resolve workers.
	hotCache *resolveHotCache
	// placeholderSrcIdx caches, for one ResolveAll pass, the exact identities
	// of dataflow edges sourced from unresolved placeholders. Each compute
	// chunk refetches only its matching sites instead of decoding a shared
	// placeholder's complete adjacency again (see placeholder_sources.go).
	// Reset at pass start; touched only from the pass's serial apply phases.
	placeholderSrcIdx placeholderSourceIndex
	// incomingBacklog has the parked references that passes left to a later one.
	incomingBacklog *IncomingBacklog
	// lspDeferredRetry preserves only budget-skipped LSP work across
	// ResolveAll calls. This is required for heuristic-resolved edges: after
	// the heuristic rewrites To they no longer appear in
	// EdgesWithUnresolvedTarget, but still need the type-aware correction the
	// exhausted pass did not attempt. The cursor is the stable key of the first
	// skipped item, making the next bounded pass resume fairly even if the
	// candidate set changes between calls. All three fields are protected by
	// mu; retries run synchronously in the next compatible ResolveAll.
	lspDeferredRetry     map[deferredLSPWorkKey]deferredLSPEdge
	lspDeferredSpool     *deferredLSPSpool
	lspSpoolOpen         atomic.Bool // whether there is a spool, for Close without mu
	singlePass           bool        // see SetSinglePass
	lspDeferredCursor    deferredLSPWorkKey
	lspDeferredCursorSet bool

	// lspIndex caches a (filePath, oneBasedLine) → *graph.Node
	// lookup table populated lazily on first LSP hit per pass so
	// matchNodeByLocation runs in O(1) instead of scanning every
	// node in the file. Cleared between passes.
	lspIndex   map[lspLocKey]*graph.Node
	lspIndexMu sync.RWMutex

	// npmAlias, when non-nil, rewrites a JS/TS import specifier that
	// matches an npm-alias dependency key in the importing file's
	// nearest-ancestor package.json. See npm_alias.go for the
	// contract. Set via SetNpmAliasResolver before ResolveAll runs.
	npmAlias NpmAliasResolver

	// npmDep, when non-nil, reports whether a bare JS/TS specifier is
	// declared by the importer as a dependency resolving outside the
	// repository. See npm_dependency.go for the contract. Set via
	// SetNpmDependencyLookup before ResolveAll runs.
	npmDep NpmDependencyLookup

	// pathAlias, when non-nil, expands a JS/TS tsconfig/jsconfig
	// `compilerOptions.paths` / `baseUrl` import specifier to the
	// repo-prefixed file stem it targets. See jsts_imports.go for the
	// contract. Set via SetPathAliasResolver before ResolveAll runs.
	pathAlias PathAliasResolver

	nuxtAutoImport NuxtAutoImportResolver

	// workspaceMembers, when non-nil, maps a file path to the
	// package-manager workspace it belongs to. Used to break a
	// same-named import collision in favour of the candidate that
	// shares the importing file's workspace. See
	// workspace_membership.go for the contract. Set via
	// SetWorkspaceMembership before ResolveAll runs.
	workspaceMembers WorkspaceMembership

	goModules                 map[string]string                 // folder of a go.mod in the graph → module path
	publishedGoModules        atomic.Pointer[map[string]string] // goModules for readers without the lock
	goModulePaths             goModulePathIndex
	goModuleRepos             goModuleRepos
	goModuleReplacements      map[string][]GoModuleReplacement
	goModuleReplacementLookup func() map[string][]GoModuleReplacement
	crossWorkspaceLookup      CrossWorkspaceDepLookup
	goModuleLookup            func() map[string]string
	deferGoModuleMisses       bool
	deferredGoMu              sync.Mutex
	deferredGoEdges           map[graph.EdgeIdentity]*graph.Edge

	// scope, when non-empty, restricts the next ResolveAll pass to the
	// pending edges that could resolve into one of the named repo
	// prefixes — the warm-restart optimisation that avoids a whole-graph
	// resolve when only a few of many tracked repos re-indexed. nil or
	// empty means whole-graph, exactly the pre-scoping behaviour. Set via
	// SetScope. Independent of any backend bulk-mode flag.
	scope map[string]struct{}

	// stampTerminal, when true, lets a FULL (unscoped) ResolveAll durably mark
	// the edges it concludes are permanently external / stdlib / definition-
	// less so a later SCOPED warm resolve can skip re-feeding them (see
	// terminal.go). Only the whole-graph master resolve — which has global
	// evidence — enables it; per-repo and single-file passes leave it false so
	// a partially-indexed graph never stamps a false "no definition". Set via
	// SetStampTerminal.
	stampTerminal bool
}

// lspLocKey identifies a node by (filePath, 1-based line) and is the
// key for lspIndex. Tsserver's textDocument/definition reports the
// declaration's start position, which graph.Node.StartLine matches.
type lspLocKey struct {
	filePath string
	line     int
}

// depModuleEntry pairs a Go module path (parsed from a dep:: contract
// node ID) with the compact target identity used by import resolution.
type depModuleEntry struct {
	modulePath string
	nodeID     string
}

// New creates a Resolver for the given store. The returned Resolver
// shares store.ResolveMutex() with every other Resolver built from
// the same Store, so their ResolveAll / ResolveFile calls serialise
// end-to-end across cross-repo / temporal / external passes.
func New(g graph.Store) *Resolver {
	r := &Resolver{
		graph:                g,
		mu:                   g.ResolveMutex(),
		logger:               zap.NewNop(),
		lspResolvePassBudget: lspResolvePassBudgetFromEnv(),
		incomingBacklog:      NewIncomingBacklog(),
	}
	r.setDefaultWriteCounterSource(g)
	return r
}

// SetLogger attaches a logger so ResolveAll emits pass-progress
// (pending count, periodic compute progress, compute/apply elapsed).
// A nil logger is replaced with a no-op so the resolver never panics
// when constructed without one (every direct caller of New gets Nop).
func (r *Resolver) SetLogger(l *zap.Logger) {
	if l == nil {
		l = zap.NewNop()
	}
	r.logger = l
}

// SetScope restricts the next ResolveAll pass to pending edges that could
// resolve into one of the given repo prefixes (see the scope field). A nil
// or empty map restores whole-graph resolution — byte-for-byte the
// pre-scoping behaviour. The scope persists across calls until reset,
// mirroring the other Set* configuration setters.
func (r *Resolver) SetScope(prefixes map[string]struct{}) {
	r.scope = prefixes
}

// SetStampTerminal enables durable terminal-edge stamping for the next FULL
// (unscoped) ResolveAll pass (see the stampTerminal field and terminal.go). It
// is a no-op on scoped passes, which lack the global evidence to conclude an
// edge is permanently unbindable. Only the whole-graph master resolve should
// enable it.
func (r *Resolver) SetStampTerminal(on bool) {
	r.stampTerminal = on
}

// SetGraph retargets the Resolver at a different Store. The indexer's
// in-memory shadow-swap path needs this: the Resolver is constructed
// against the disk Store at indexer-New time, but during IndexCtx the
// indexer reassigns its own graph pointer to an in-memory shadow.
// Without SetGraph the Resolver kept reading the (empty) disk Store
// and short-circuited on len(pending) == 0, silently disabling every
// resolver pass for backends that opt into the shadow swap.
//
// Holds the resolve mutex so a concurrent ResolveAll / ResolveFile
// can't observe a half-rotated graph reference, and switches mu to
// the new store's resolve mutex so subsequent passes serialise
// against any Resolver built directly on the new Store.
func (r *Resolver) SetGraph(g graph.Store) {
	if g == nil {
		return
	}
	oldMu := r.mu
	if oldMu != nil {
		oldMu.Lock()
	}
	r.graph = g
	r.setDefaultWriteCounterSource(g)
	r.mu = g.ResolveMutex()
	// Deferred entries hold edge pointers from the previous store. Carrying
	// them across a graph swap could reindex an unrelated/stale row.
	r.lspDeferredRetry = nil
	r.closeLSPSpoolLocked()
	r.lspDeferredCursor = deferredLSPWorkKey{}
	r.lspDeferredCursorSet = false
	r.placeholderSrcIdx = placeholderSourceIndex{}
	r.pendingGuardReverts = nil
	r.pendingTailRetryAll = false
	r.pendingTailRetryScopes = nil
	r.pendingAttribFiles = nil
	r.goImportsByFile.Clear()
	r.javaImports.Clear()
	r.goRootPathProof.Clear()
	r.declSpansByFile.Clear()
	r.cppIncludeMemo.Clear()
	r.cppFileMemo.Clear()
	r.clearImportEvidence()
	if oldMu != nil {
		oldMu.Unlock()
	}
}

// RetryTakeOpts scopes which per-repository retry buckets a resolver pass
// dequeues from its retry bridge.
type RetryTakeOpts struct {
	Repos       map[string]struct{} // specific repo prefixes when !AllRepos
	AllRepos    bool                // true only for unscoped ResolveAllContext (and empty-prefix ResolveIncomingForNames)
	TakeTailAll bool                // true ONLY for unscoped ResolveAllContext (takes & clears mi.pendingMasterTailRetryAll)
	PeekTailAll bool                // true ONLY for scoped ResolveAllContext (copies mi.pendingMasterTailRetryAll read-only so scoped tail still runs)
	HasMaxEpoch bool                // false at pass start; true on post-yield re-absorption (avoids MaxEpoch==0 sentinel collision)
	MaxEpoch    uint64              // passEpoch when HasMaxEpoch == true (skips repos cleared > MaxEpoch)
}

// RetryBridgeSaveMeta carries pass-level accounting and untrack-epoch metadata
// back to the bridge owner when saving remaining retry state.
type RetryBridgeSaveMeta struct {
	TakenRepos   map[string]int // net pre-existing per-repo item count owned by this pass (0-count keys deleted)
	TakenTailAll bool           // true when pass took a pre-existing pendingMasterTailRetryAll == true (and did not leave it yielded)
	TakeEpoch    uint64         // epoch captured ONCE at pass start (never overwritten on post-yield re-absorb)
	IsYield      bool           // true during ResolveAllContext inter-chunk yields (suppresses Warn spam)
	Refused      bool           // live refusal status evaluated via refused() closure at defer exit
}

// MasterRetryState bundles unapplied refused-write state that short-lived
// Resolvers hand off strictly under g.ResolveMutex().
type MasterRetryState struct {
	PlaceholderRepoints []graph.PlaceholderRepoint
	GuardReverts        []PendingGuardRevert
	TailRetryAll        bool
	TailRetryScopes     []string
	AttributionFiles    []string

	DefaultRepoPrefix string
	TakenRepos        map[string]int
	NeedsDedup        bool
	GuardPruned       bool
	HasUniformRepo    bool
	UniformRepo       string
	HeadDropped       int
}

// CrossRepoRetryState bundles unapplied cross-repo placeholder repoints and
// O(1) handoff metadata across short-lived CrossRepoResolver instances.
type CrossRepoRetryState struct {
	Repoints          []graph.PlaceholderRepoint
	DefaultRepoPrefix string
	TakenRepos        map[string]int
	NeedsDedup        bool
	HasUniformRepo    bool
	UniformRepo       string
	HeadDropped       int
}

// PendingRetryStats reports the in-memory refused-write retry backlog retained
// directly on a standalone Resolver.
type PendingRetryStats struct {
	PlaceholderRepoints int
	GuardReverts        int
	TailRetryAll        bool
	TailRetryScopes     int
	AttributionFiles    int
}

// RepoForFilePath maps a graph file path to its tracked repository prefix
// using the known prefix set, falling back to defaultPrefix when unprefixed or
// unknown (preserving TrackRepoCtx/ReconcileRepoCtx before mi.repos install).
func RepoForFilePath(fp string, known map[string]struct{}, defaultPrefix string) string {
	p := graph.RepoPrefixOfID(fp)
	if p != "" {
		if _, ok := known[p]; ok || p == defaultPrefix {
			return p
		}
	}
	return defaultPrefix
}

// repoForFilePath is the package-internal alias for RepoForFilePath.
func repoForFilePath(fp string, known map[string]struct{}, defaultPrefix string) string {
	return RepoForFilePath(fp, known, defaultPrefix)
}

// PendingRetryStats snapshots the standalone in-memory retry backlog on r.
func (r *Resolver) PendingRetryStats() PendingRetryStats {
	r.mu.Lock()
	defer r.mu.Unlock()
	guardItems := 0
	for i := range r.pendingGuardReverts {
		guardItems += r.pendingGuardReverts[i].ItemCount()
	}
	return PendingRetryStats{
		PlaceholderRepoints: len(r.placeholderSrcIdx.deferred),
		GuardReverts:        guardItems,
		TailRetryAll:        r.pendingTailRetryAll,
		TailRetryScopes:     len(r.pendingTailRetryScopes),
		AttributionFiles:    len(r.pendingAttribFiles),
	}
}

// SetRetryBridgeRepoPrefix tags single-repository passes on r with their known
// repository prefix so incremental retry bridging avoids RepoPrefixes() SQL.
func (r *Resolver) SetRetryBridgeRepoPrefix(prefix string) {
	r.retryRepoPrefix = prefix
}

// SetBeforeResolveLockForTest installs a deterministic hook invoked
// immediately before r.mu.Lock() in resolveFilesAndIncoming.
func (r *Resolver) SetBeforeResolveLockForTest(fn func()) {
	r.beforeResolveLock = fn
}

// SetRetryStateBridge installs callbacks invoked strictly while r.mu
// (g.ResolveMutex()) is held so concurrent short-lived resolvers on separate
// repository lanes cannot steal another lane's pending retry items. The bridge
// is pinned to the graph store currently attached to r so temporary cold shadow
// swaps (SetGraph(inMemShadow)) leave durable retry state untouched.
func (r *Resolver) SetRetryStateBridge(
	take func(RetryTakeOpts) (MasterRetryState, uint64),
	save func(MasterRetryState, RetryBridgeSaveMeta),
	hasPendingRepo func(string) bool,
	knownPrefixes func() []string,
) {
	r.takeRetryState = take
	r.saveRetryState = save
	r.hasPendingBridgeRepo = hasPendingRepo
	r.knownBridgePrefixes = knownPrefixes
	if take != nil || save != nil {
		r.retryBridgeGraph = r.graph
	} else {
		r.retryBridgeGraph = nil
	}
}

func (r *Resolver) retryBridgeActiveLocked() bool {
	return r.retryBridgeGraph != nil && r.graph == r.retryBridgeGraph
}

func (r *Resolver) knownRepoPrefixes() []string {
	if r.knownBridgePrefixes != nil && r.retryBridgeActiveLocked() {
		return r.knownBridgePrefixes()
	}
	if r.graph == nil {
		return nil
	}
	return r.graph.RepoPrefixes()
}

func (r *Resolver) knownRepoPrefixesSet() map[string]struct{} {
	prefixes := r.knownRepoPrefixes()
	if len(prefixes) == 0 {
		return nil
	}
	out := make(map[string]struct{}, len(prefixes))
	for _, p := range prefixes {
		if p != "" {
			out[p] = struct{}{}
		}
	}
	return out
}

// inMemoryRepoForEdge resolves an edge caller's RepoPrefix strictly from
// already-hydrated in-memory maps (never firing store point lookups).
func (r *Resolver) inMemoryRepoForEdge(e *graph.Edge) string {
	if e != nil && e.From != "" {
		if r.nodeByID != nil {
			if n := r.nodeByID[e.From]; n != nil && n.RepoPrefix != "" {
				return n.RepoPrefix
			}
		}
		if n, ok := r.hotCache.peekNode(e.From); ok && n != nil && n.RepoPrefix != "" {
			return n.RepoPrefix
		}
	}
	return r.retryRepoPrefix
}

func (r *Resolver) retryOptsForFilesLocked(filePaths []string) RetryTakeOpts {
	noLocalPending := len(r.placeholderSrcIdx.deferred) == 0 &&
		len(r.pendingGuardReverts) == 0 &&
		!r.pendingTailRetryAll &&
		len(r.pendingTailRetryScopes) == 0 &&
		len(r.pendingAttribFiles) == 0
	if r.retryRepoPrefix != "" {
		if r.hasPendingBridgeRepo != nil && r.retryBridgeActiveLocked() &&
			!r.hasPendingBridgeRepo(r.retryRepoPrefix) && noLocalPending {
			return RetryTakeOpts{}
		}
		return RetryTakeOpts{Repos: map[string]struct{}{r.retryRepoPrefix: {}}}
	}
	known := r.knownRepoPrefixesSet()
	repos := make(map[string]struct{}, 1)
	if len(known) > 0 {
		for _, fp := range filePaths {
			p := graph.RepoPrefixOfID(fp)
			if _, ok := known[p]; ok {
				repos[p] = struct{}{}
			} else {
				repos[""] = struct{}{}
			}
		}
	} else if !r.retryBridgeActiveLocked() {
		repos[""] = struct{}{}
	} else {
		repos[""] = struct{}{}
		for _, fp := range filePaths {
			if p := graph.RepoPrefixOfID(fp); p != "" {
				repos[p] = struct{}{}
			}
		}
	}
	if r.hasPendingBridgeRepo != nil && r.retryBridgeActiveLocked() && noLocalPending {
		anyPending := false
		for repo := range repos {
			if r.hasPendingBridgeRepo(repo) {
				anyPending = true
				break
			}
		}
		if !anyPending {
			return RetryTakeOpts{}
		}
	}
	return RetryTakeOpts{Repos: repos}
}

func (r *Resolver) retryOptsForNamesLocked(repoPrefixes []string) RetryTakeOpts {
	var repos map[string]struct{}
	for _, p := range repoPrefixes {
		if p == "" {
			continue
		}
		if repos == nil {
			repos = make(map[string]struct{}, len(repoPrefixes))
		}
		repos[p] = struct{}{}
	}
	if len(repos) == 0 {
		if r.retryRepoPrefix != "" {
			repos = map[string]struct{}{r.retryRepoPrefix: {}}
		} else {
			return RetryTakeOpts{AllRepos: true, TakeTailAll: false}
		}
	}
	if r.hasPendingBridgeRepo != nil && r.retryBridgeActiveLocked() &&
		len(r.placeholderSrcIdx.deferred) == 0 &&
		len(r.pendingGuardReverts) == 0 &&
		!r.pendingTailRetryAll &&
		len(r.pendingTailRetryScopes) == 0 &&
		len(r.pendingAttribFiles) == 0 {
		anyPending := false
		for repo := range repos {
			if r.hasPendingBridgeRepo(repo) {
				anyPending = true
				break
			}
		}
		if !anyPending {
			return RetryTakeOpts{}
		}
	}
	return RetryTakeOpts{Repos: repos, AllRepos: false, TakeTailAll: false}
}

func (r *Resolver) allowedRepoFuncForOptsLocked(opts RetryTakeOpts) func(string) bool {
	if opts.AllRepos {
		return nil
	}
	if len(opts.Repos) == 0 {
		prefix := r.retryRepoPrefix
		return func(repo string) bool { return repo == prefix }
	}
	repos := opts.Repos
	return func(repo string) bool {
		_, ok := repos[repo]
		return ok
	}
}

func (r *Resolver) allowedRepointFuncForOptsLocked(opts RetryTakeOpts, allowedRepo func(string) bool) func(graph.PlaceholderRepoint) bool {
	if allowedRepo == nil {
		return nil
	}
	var known map[string]struct{}
	knownLoaded := false
	return func(rp graph.PlaceholderRepoint) bool {
		if rp.RepoPrefix != "" {
			return allowedRepo(rp.RepoPrefix)
		}
		if !knownLoaded {
			known = r.knownRepoPrefixesSet()
			knownLoaded = true
		}
		if len(known) > 0 {
			return allowedRepo(RepoForFilePath(rp.FilePath, known, r.retryRepoPrefix))
		}
		return allowedRepo("")
	}
}

func (r *Resolver) adoptRetryStateLocked(state MasterRetryState) {
	wasEmpty := len(r.placeholderSrcIdx.deferred) == 0 && len(r.pendingGuardReverts) == 0
	if len(state.PlaceholderRepoints) > 0 {
		r.placeholderSrcIdx.adoptOwnedDeferred(
			state.PlaceholderRepoints,
			state.NeedsDedup,
			state.GuardPruned && wasEmpty,
			state.UniformRepo,
			state.HasUniformRepo,
			state.HeadDropped,
		)
	} else if wasEmpty {
		r.placeholderSrcIdx.guardPruned = state.GuardPruned
	}
	if len(state.GuardReverts) > 0 {
		if len(r.pendingGuardReverts) == 0 {
			r.pendingGuardReverts = state.GuardReverts
		} else {
			for _, rev := range state.GuardReverts {
				r.appendPendingGuardRevertLocked(rev)
			}
		}
	}
	if state.TailRetryAll {
		r.pendingTailRetryAll = true
	}
	if len(state.TailRetryScopes) > 0 {
		if r.pendingTailRetryScopes == nil {
			r.pendingTailRetryScopes = make(map[string]struct{}, len(state.TailRetryScopes))
		}
		for _, s := range state.TailRetryScopes {
			if s != "" {
				r.pendingTailRetryScopes[s] = struct{}{}
			}
		}
	}
	if len(state.AttributionFiles) > 0 {
		r.notePendingAttributionFilesLocked(state.AttributionFiles)
	}
}

func (r *Resolver) countMasterStateByRepoLocked(state MasterRetryState) map[string]int {
	if len(state.PlaceholderRepoints) == 0 && len(state.GuardReverts) == 0 && len(state.TailRetryScopes) == 0 && len(state.AttributionFiles) == 0 {
		return nil
	}
	var known map[string]struct{}
	knownLoaded := false
	resolveRepo := func(explicit, fp string) string {
		if explicit != "" {
			return explicit
		}
		if !knownLoaded {
			known = r.knownRepoPrefixesSet()
			knownLoaded = true
		}
		return RepoForFilePath(fp, known, r.retryRepoPrefix)
	}
	counts := make(map[string]int, 2)
	for _, rp := range state.PlaceholderRepoints {
		counts[resolveRepo(rp.RepoPrefix, rp.FilePath)]++
	}
	for i := range state.GuardReverts {
		rev := &state.GuardReverts[i]
		n := rev.ItemCount()
		if n == 0 {
			continue
		}
		fp := ""
		if len(rev.Reindexes) > 0 && rev.Reindexes[0].Edge != nil {
			fp = rev.Reindexes[0].Edge.FilePath
		} else if len(rev.SourceReverts) > 0 {
			fp = rev.SourceReverts[0].FilePath
		}
		counts[resolveRepo(rev.RepoPrefix, fp)] += n
	}
	for _, s := range state.TailRetryScopes {
		if s != "" {
			counts[s]++
		}
	}
	for _, fp := range state.AttributionFiles {
		if fp != "" {
			counts[resolveRepo("", fp)]++
		}
	}
	if len(counts) == 0 {
		return nil
	}
	return counts
}

type retryBridgeSession struct {
	r              *Resolver
	active         bool
	opts           RetryTakeOpts
	refused        func() bool
	passEpoch      uint64
	takenRepos     map[string]int
	takenTailAll   bool
	yielded        map[string]int
	yieldedTailAll bool
}

func (r *Resolver) beginRetryBridgeLocked(opts RetryTakeOpts, refused func() bool) retryBridgeSession {
	s := retryBridgeSession{
		r:       r,
		opts:    opts,
		refused: refused,
	}
	if !r.retryBridgeActiveLocked() {
		return s
	}
	s.active = true
	if r.takeRetryState != nil {
		initial, ep := r.takeRetryState(opts)
		s.passEpoch = ep
		if len(initial.TakenRepos) > 0 {
			s.takenRepos = initial.TakenRepos
		} else if len(initial.PlaceholderRepoints) > 0 || len(initial.GuardReverts) > 0 || len(initial.TailRetryScopes) > 0 || len(initial.AttributionFiles) > 0 {
			s.takenRepos = r.countMasterStateByRepoLocked(initial)
		}
		s.takenTailAll = opts.TakeTailAll && initial.TailRetryAll
		r.adoptRetryStateLocked(initial)
	}
	return s
}

// releaseForYield returns non-in-flight tail/attribution retry demands to
// saveRetryState before an inter-chunk r.mu.Unlock() yield so a concurrent
// repository retry can observe and drain its own pending files instead of
// falsely certifying on an empty bridge.
func (s *retryBridgeSession) releaseForYield() {
	if !s.active || s.r.saveRetryState == nil || !s.r.retryBridgeActiveLocked() {
		return
	}
	r := s.r
	var out MasterRetryState
	out.DefaultRepoPrefix = r.retryRepoPrefix
	out.TailRetryAll = s.opts.TakeTailAll && r.pendingTailRetryAll
	r.pendingTailRetryAll = false
	if len(r.pendingTailRetryScopes) > 0 {
		out.TailRetryScopes = make([]string, 0, len(r.pendingTailRetryScopes))
		for sc := range r.pendingTailRetryScopes {
			out.TailRetryScopes = append(out.TailRetryScopes, sc)
		}
		r.pendingTailRetryScopes = nil
	}
	if len(r.pendingAttribFiles) > 0 {
		out.AttributionFiles = make([]string, 0, len(r.pendingAttribFiles))
		for p := range r.pendingAttribFiles {
			out.AttributionFiles = append(out.AttributionFiles, p)
		}
		r.pendingAttribFiles = nil
	}
	if !out.TailRetryAll && len(out.TailRetryScopes) == 0 && len(out.AttributionFiles) == 0 {
		return
	}
	if out.TailRetryAll {
		s.yieldedTailAll = true
	}
	if counts := r.countMasterStateByRepoLocked(out); len(counts) > 0 {
		if s.yielded == nil {
			s.yielded = make(map[string]int, len(counts))
		}
		for repo, n := range counts {
			s.yielded[repo] += n
		}
	}
	r.saveRetryState(out, RetryBridgeSaveMeta{
		TakeEpoch: s.passEpoch,
		IsYield:   true,
	})
}

func (s *retryBridgeSession) reabsorb(opts RetryTakeOpts) {
	if !s.active || s.r.takeRetryState == nil || !s.r.retryBridgeActiveLocked() {
		return
	}
	opts.HasMaxEpoch = true
	opts.MaxEpoch = s.passEpoch
	reabsorbed, _ := s.r.takeRetryState(opts)
	reabCounts := reabsorbed.TakenRepos
	if len(reabCounts) == 0 && (len(reabsorbed.PlaceholderRepoints) > 0 || len(reabsorbed.GuardReverts) > 0 || len(reabsorbed.TailRetryScopes) > 0 || len(reabsorbed.AttributionFiles) > 0) {
		reabCounts = s.r.countMasterStateByRepoLocked(reabsorbed)
	}
	if len(reabCounts) > 0 || len(s.yielded) > 0 {
		// Update net takenRepos across the union of reabCounts and s.yielded
		// keys so repos drained to 0 by an interleaver during yield drop cleanly.
		for repo, add := range reabCounts {
			net := s.takenRepos[repo] + add - s.yielded[repo]
			if net <= 0 {
				delete(s.takenRepos, repo)
			} else {
				if s.takenRepos == nil {
					s.takenRepos = make(map[string]int, len(reabCounts))
				}
				s.takenRepos[repo] = net
			}
		}
		for repo, sub := range s.yielded {
			if _, handled := reabCounts[repo]; handled {
				continue
			}
			net := s.takenRepos[repo] - sub
			if net <= 0 {
				delete(s.takenRepos, repo)
			} else {
				s.takenRepos[repo] = net
			}
		}
		if len(s.takenRepos) == 0 {
			s.takenRepos = nil
		}
	}
	s.takenTailAll = (s.takenTailAll && !s.yieldedTailAll) || (s.opts.TakeTailAll && reabsorbed.TailRetryAll)
	s.yielded = nil
	s.yieldedTailAll = false
	s.r.adoptRetryStateLocked(reabsorbed)
}

func (s *retryBridgeSession) finish() {
	r := s.r
	if !s.active || r.saveRetryState == nil || !r.retryBridgeActiveLocked() {
		if !s.active && s.refused != nil && s.refused() && r.logger != nil {
			if r.placeholderSrcIdx.hasDeferred() || r.hasPendingGuardReverts() || r.pendingTailRetryAll || len(r.pendingTailRetryScopes) > 0 || len(r.pendingAttribFiles) > 0 {
				guardItems := 0
				for i := range r.pendingGuardReverts {
					guardItems += r.pendingGuardReverts[i].ItemCount()
				}
				r.logger.Warn("resolver: standalone retry backlog retained after refused write",
					zap.Int("placeholder_repoints", len(r.placeholderSrcIdx.deferred)),
					zap.Int("guard_reverts", guardItems),
					zap.Bool("tail_retry_all", r.pendingTailRetryAll),
					zap.Int("tail_retry_scopes", len(r.pendingTailRetryScopes)),
					zap.Int("attrib_files", len(r.pendingAttribFiles)))
			}
		}
		return
	}
	snap := r.placeholderSrcIdx.takeDeferredSnapshot()
	out := MasterRetryState{
		PlaceholderRepoints: snap.repoints,
		DefaultRepoPrefix:   r.retryRepoPrefix,
		NeedsDedup:          snap.needsDedup,
		GuardPruned:         snap.guardPruned,
		HasUniformRepo:      snap.hasUniformRepo,
		UniformRepo:         snap.uniformRepo,
		HeadDropped:         snap.headDropped,
	}
	if len(r.pendingGuardReverts) > 0 {
		out.GuardReverts = r.pendingGuardReverts
		r.pendingGuardReverts = nil
	}
	out.TailRetryAll = s.opts.TakeTailAll && r.pendingTailRetryAll
	r.pendingTailRetryAll = false
	if len(r.pendingTailRetryScopes) > 0 {
		out.TailRetryScopes = make([]string, 0, len(r.pendingTailRetryScopes))
		for sc := range r.pendingTailRetryScopes {
			out.TailRetryScopes = append(out.TailRetryScopes, sc)
		}
		r.pendingTailRetryScopes = nil
	}
	if len(r.pendingAttribFiles) > 0 {
		out.AttributionFiles = make([]string, 0, len(r.pendingAttribFiles))
		for p := range r.pendingAttribFiles {
			out.AttributionFiles = append(out.AttributionFiles, p)
		}
		r.pendingAttribFiles = nil
	}
	for repo, sub := range s.yielded {
		net := s.takenRepos[repo] - sub
		if net <= 0 {
			delete(s.takenRepos, repo)
		} else {
			s.takenRepos[repo] = net
		}
	}
	if len(s.takenRepos) == 0 {
		s.takenRepos = nil
	}
	finalTakenTailAll := s.takenTailAll && !s.yieldedTailAll
	hasOut := len(out.PlaceholderRepoints) > 0 || len(out.GuardReverts) > 0 || out.TailRetryAll || len(out.TailRetryScopes) > 0 || len(out.AttributionFiles) > 0
	if hasOut || len(s.takenRepos) > 0 || finalTakenTailAll {
		isRefused := s.refused != nil && s.refused()
		r.saveRetryState(out, RetryBridgeSaveMeta{
			TakenRepos:   s.takenRepos,
			TakenTailAll: finalTakenTailAll,
			TakeEpoch:    s.passEpoch,
			IsYield:      false,
			Refused:      isRefused,
		})
	}
}

func (r *Resolver) notePendingTailRetryLocked() {
	if len(r.scope) == 0 {
		r.pendingTailRetryAll = true
		return
	}
	if r.pendingTailRetryScopes == nil {
		r.pendingTailRetryScopes = make(map[string]struct{}, len(r.scope))
	}
	for prefix := range r.scope {
		if prefix != "" {
			r.pendingTailRetryScopes[prefix] = struct{}{}
		}
	}
}

func (r *Resolver) hasPendingTailWorkForScopeLocked() bool {
	if len(r.scope) == 0 {
		return r.pendingTailRetryAll || len(r.pendingTailRetryScopes) > 0 || len(r.pendingAttribFiles) > 0
	}
	if r.pendingTailRetryAll {
		return true
	}
	for prefix := range r.scope {
		if _, ok := r.pendingTailRetryScopes[prefix]; ok {
			return true
		}
	}
	for fp := range r.pendingAttribFiles {
		if _, ok := r.scope[graph.RepoPrefixOfID(fp)]; ok {
			return true
		}
	}
	return false
}

func (r *Resolver) clearPendingTailRetryForScopeLocked() {
	if len(r.scope) == 0 {
		r.pendingTailRetryAll = false
		r.pendingTailRetryScopes = nil
		r.pendingAttribFiles = nil
		return
	}
	for prefix := range r.scope {
		delete(r.pendingTailRetryScopes, prefix)
	}
	if len(r.pendingTailRetryScopes) == 0 {
		r.pendingTailRetryScopes = nil
	}
	if len(r.pendingAttribFiles) > 0 {
		for fp := range r.pendingAttribFiles {
			if _, ok := r.scope[graph.RepoPrefixOfID(fp)]; ok {
				delete(r.pendingAttribFiles, fp)
			}
		}
		if len(r.pendingAttribFiles) == 0 {
			r.pendingAttribFiles = nil
		}
	}
}

// flushPendingRetryWritesForScopeLocked drains deferred placeholder repoints
// first (after pruning against pending guard reverts) and queued cross-package
// guard reverts second for ResolveAllContext's scope. Caller holds r.mu.
func (r *Resolver) flushPendingRetryWritesForScopeLocked(
	allowedRepo func(string) bool,
	allowedRepoint func(graph.PlaceholderRepoint) bool,
) (int, bool) {
	r.pruneDeferredAgainstPendingGuardsLocked()
	if r.placeholderSrcIdx.hasDeferred() {
		if _, ok := r.placeholderSrcIdx.applyDeferredForScopeApplied(r.graph, allowedRepoint); !ok {
			r.notePassWriteRefused()
			return 0, false
		}
	}
	if r.hasPendingGuardReverts() {
		return r.flushPendingGuardRevertsLocked(allowedRepo)
	}
	return 0, true
}

func (r *Resolver) declaredStubNamesForFilesLocked(filePaths []string) func(string) bool {
	if !r.hasPendingGuardReverts() || len(filePaths) == 0 || r.graph == nil {
		return nil
	}
	nodesByFile := r.graph.GetFileNodesByPaths(filePaths)
	var names map[string]struct{}
	add := func(name string) {
		if name == "" {
			return
		}
		if names == nil {
			names = make(map[string]struct{})
		}
		names[name] = struct{}{}
	}
	for _, path := range filePaths {
		for _, node := range nodesByFile[path] {
			if node == nil || node.Name == "" || !graph.IsReferenceableSymbol(node.Kind) {
				continue
			}
			add(node.Name)
			for _, key := range graph.UnresolvedNameCandidateIDs(node) {
				add(unresolvedBareSymbolName(key))
			}
		}
	}
	for _, key := range r.vanishedDeclarationKeys(filePaths, nodesByFile) {
		add(unresolvedBareSymbolName(key))
	}
	if len(names) == 0 {
		return nil
	}
	return func(sym string) bool {
		_, ok := names[sym]
		return ok
	}
}

// flushFrontierRetryWritesLocked executes Step 1 of an incremental save:
// fail-closed direct-probe flushing of deferred repoints and guard reverts
// belonging strictly to this save's frontier (and declared/vanished symbol
// names for incoming passes). Unrelated backlog is left untouched for Step 3.
func (r *Resolver) flushFrontierRetryWritesLocked(
	filePaths []string,
	matchStubName func(string) bool,
	allowedRepo func(string) bool,
) bool {
	if !r.placeholderSrcIdx.hasDeferred() && !r.hasPendingGuardReverts() {
		return true
	}
	r.pruneDeferredAgainstPendingGuardsLocked()
	var matchFile func(string) bool
	if len(filePaths) == 1 {
		target := filePaths[0]
		matchFile = func(fp string) bool { return fp == target }
	} else if len(filePaths) > 1 {
		fileSet := make(map[string]struct{}, len(filePaths))
		for _, fp := range filePaths {
			if fp != "" {
				fileSet[fp] = struct{}{}
			}
		}
		matchFile = func(fp string) bool {
			_, ok := fileSet[fp]
			return ok
		}
	}
	if r.placeholderSrcIdx.hasDeferred() {
		var matchRepoint func(graph.PlaceholderRepoint) bool
		if matchFile != nil {
			matchRepoint = func(rp graph.PlaceholderRepoint) bool {
				return matchFile(rp.FilePath)
			}
		} else if matchStubName != nil {
			allowedRepoint := r.allowedRepointFuncForOptsLocked(RetryTakeOpts{}, allowedRepo)
			if allowedRepo == nil {
				allowedRepoint = nil
			}
			matchRepoint = func(rp graph.PlaceholderRepoint) bool {
				if allowedRepoint != nil && !allowedRepoint(rp) {
					return false
				}
				return matchStubName(unresolvedBareSymbolName(rp.OldFrom))
			}
		}
		if matchRepoint != nil {
			if _, ok := r.placeholderSrcIdx.flushMatchingDirectApplied(r.graph, matchRepoint, r.passReindexMaxWait); !ok {
				r.notePassWriteRefused()
				return false
			}
		}
	}
	if r.hasPendingGuardReverts() {
		if _, ok := r.flushFrontierGuardRevertsLocked(matchFile, matchStubName, allowedRepo, r.passReindexMaxWait); !ok {
			return false
		}
	}
	return true
}

// drainNonFrontierRetryWritesLocked executes Step 3 of a clean incremental
// save: opportunistically drains up to 64 same-repo repoints and 64 probed
// same-repo guard reverts using a 50ms contention budget under an isolated
// local drainRefused flag so unrelated backlog never fails this save.
func (r *Resolver) drainNonFrontierRetryWritesLocked(
	allowedRepo func(string) bool,
	allowedRepoint func(graph.PlaceholderRepoint) bool,
	drainRefused *bool,
) {
	if !r.placeholderSrcIdx.hasDeferred() && !r.hasPendingGuardReverts() {
		return
	}
	restore := r.trackPassWriteRefused(drainRefused)
	defer restore()
	r.pruneDeferredAgainstPendingGuardsLocked()
	if r.placeholderSrcIdx.hasDeferred() {
		if _, ok := r.placeholderSrcIdx.flushBoundedDirectApplied(
			r.graph,
			incrementalFlushRepointBudget,
			allowedRepoint,
			opportunisticDrainWriteTimeout,
		); !ok {
			*drainRefused = true
		}
	}
	if !*drainRefused && r.hasPendingGuardReverts() {
		if _, ok := r.flushPendingGuardRevertsBoundedLocked(
			incrementalFlushGuardRevertBudget,
			allowedRepo,
			opportunisticDrainWriteTimeout,
		); !ok {
			*drainRefused = true
		}
	}
	if *drainRefused && r.logger != nil {
		guardItems := 0
		for i := range r.pendingGuardReverts {
			guardItems += r.pendingGuardReverts[i].ItemCount()
		}
		if r.retryBridgeActiveLocked() {
			r.logger.Info("resolver: opportunistic retry drain deferred under contention",
				zap.Int("remaining_repoints", len(r.placeholderSrcIdx.deferred)),
				zap.Int("remaining_guard_reverts", guardItems))
		} else {
			r.logger.Warn("resolver: opportunistic retry drain refused under contention; keeping tail queued",
				zap.Int("remaining_repoints", len(r.placeholderSrcIdx.deferred)),
				zap.Int("remaining_guard_reverts", guardItems))
		}
	}
}

func (r *Resolver) notePendingAttributionFilesLocked(paths []string) {
	if len(paths) == 0 {
		return
	}
	if r.pendingAttribFiles == nil {
		r.pendingAttribFiles = make(map[string]struct{}, len(paths))
	}
	for _, p := range paths {
		if p != "" {
			r.pendingAttribFiles[p] = struct{}{}
		}
	}
}

func (r *Resolver) hasPendingAttributionFilesLocked(paths []string) bool {
	if len(r.pendingAttribFiles) == 0 {
		return false
	}
	for _, p := range paths {
		if _, ok := r.pendingAttribFiles[p]; ok {
			return true
		}
	}
	return false
}

func (r *Resolver) clearPendingAttributionFilesLocked(paths []string) {
	if len(r.pendingAttribFiles) == 0 {
		return
	}
	for _, p := range paths {
		delete(r.pendingAttribFiles, p)
	}
	if len(r.pendingAttribFiles) == 0 {
		r.pendingAttribFiles = nil
	}
}

// TakePendingPlaceholderRepoints detaches any deferred placeholder dataflow
// source repoints that a refused write left unapplied so a caller constructing
// a fresh Resolver can hand them to the retry pass.
func (r *Resolver) TakePendingPlaceholderRepoints() []graph.PlaceholderRepoint {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.placeholderSrcIdx.takeDeferred()
}

// InheritPendingPlaceholderRepoints attaches unapplied placeholder repoints
// from a prior refused pass on the same store.
func (r *Resolver) InheritPendingPlaceholderRepoints(repoints []graph.PlaceholderRepoint) {
	if len(repoints) == 0 {
		return
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	r.placeholderSrcIdx.inheritDeferred(repoints)
}

func (r *Resolver) trackPassWriteRefused(flag *bool) func() {
	prev := r.passWriteRefused
	r.passWriteRefused = flag
	return func() { r.passWriteRefused = prev }
}

func (r *Resolver) writeRefused() bool {
	return r.passWriteRefused != nil && *r.passWriteRefused
}

func (r *Resolver) notePassWriteRefused() {
	if r.passWriteRefused != nil {
		*r.passWriteRefused = true
	}
}

func (r *Resolver) applyReindexEdges(batch []graph.EdgeReindex) bool {
	return r.applyReindexEdgesWithWindow(batch, r.passReindexMaxWait)
}

func (r *Resolver) applyReindexEdgesWithWindow(batch []graph.EdgeReindex, maxWait time.Duration) bool {
	applied := reindexEdgesAppliedWithWindow(r.graph, batch, maxWait)
	if !applied {
		r.notePassWriteRefused()
	}
	return applied
}

func (r *Resolver) applyUnresolvedTargetReindexes(
	targeter graph.UnresolvedEdgeTargetBatchReindexer,
	batch []graph.UnresolvedEdgeTargetReindex,
) bool {
	applied := reindexUnresolvedTargetsApplied(targeter, batch)
	if !applied {
		r.notePassWriteRefused()
	}
	return applied
}

// ResolveAll resolves all unresolved edges in the graph.
//
// Edge resolution is partitioned across runtime.NumCPU() workers.
// Each worker iterates a disjoint slice and calls resolveEdge, which:
//
//   - mutates only its own e.To field (per-edge ownership, no
//     write-write races between workers),
//   - reads graph state via Find/Get methods that take per-shard
//     RLocks (concurrent-safe),
//   - calls graph.ReindexEdge which acquires write locks on three
//     specific shards (e.From, oldTo, newTo) — concurrency between
//     workers serialises only on shard collisions, not globally.
//
// Stats are aggregated per-worker and summed at the end so
// `Resolved++` etc. don't race. r.mu serialises ResolveAll calls
// against each other; nothing inside this function takes that lock.
func (r *Resolver) ResolveAll() *ResolveStats {
	stats, err := r.ResolveAllContext(context.Background())
	if err != nil {
		r.logger.Error("resolver: ResolveAll", zap.Error(err))
	}
	return stats
}

// ResolveAllContext is ResolveAll with cancellation propagated through the
// native unresolved-edge pager. On error (including ErrReindexWriteRefused) it
// returns early with the counts accumulated for applied batches up to the
// failure and does not publish compute readiness, run refinement tails, or
// stamp terminal edges. ResolveAll retains the historical best-effort API for
// callers that do not own a lifecycle context.
func (r *Resolver) ResolveAllContext(ctx context.Context) (retStats *ResolveStats, retErr error) {
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return &ResolveStats{}, err
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	defer r.finishLSPSpoolLocked()
	if _, durable := r.graph.(graph.InEdgePageReader); durable {
		restore := r.incomingBacklog.settle(false, r.scope)
		defer func() {
			if retErr != nil || retStats == nil || retStats.WriteRefused {
				restore()
			}
		}()
	}
	retryOpts := RetryTakeOpts{
		Repos:       r.scope,
		AllRepos:    len(r.scope) == 0,
		TakeTailAll: len(r.scope) == 0,
		PeekTailAll: len(r.scope) > 0,
	}
	allowedRepo := r.allowedRepoFuncForOptsLocked(retryOpts)
	allowedRepoint := r.allowedRepointFuncForOptsLocked(retryOpts, allowedRepo)
	bridge := r.beginRetryBridgeLocked(retryOpts, func() bool {
		return (retStats != nil && retStats.WriteRefused) || errors.Is(retErr, ErrReindexWriteRefused)
	})
	defer bridge.finish()
	r.refreshGoModules()
	defer r.refreshDeferredGoSources()
	if err := ctx.Err(); err != nil {
		return &ResolveStats{}, err
	}

	r.logUnresolvedFrontier("start")
	defer r.logUnresolvedFrontier("end")

	// A full pass follows wholesale graph mutation (bulk index, retrack)
	// no scoped reconcile ever named — rebuild the C# visibility state
	// from scratch. Scoped resolves maintain it incrementally instead.
	r.clearCSharpVisibilityCaches()

	// Fresh placeholder-source census per pass while retaining any deferred
	// repoints a prior refused write left unapplied.
	r.placeholderSrcIdx.beginPass()
	r.placeholderSrcIdx.passRepos = nil

	// Drain any prior refused placeholder repoints (first) and cross-package
	// guard reverts (second) BEFORE scanning pending edges or running deferred
	// LSP so reverted weak-tier edges never clobber LSP/AST upgrades and are
	// visible to attribution/tail passes.
	var startWriteRefused bool
	if r.placeholderSrcIdx.hasDeferred() || r.hasPendingGuardReverts() {
		restoreRefused := r.trackPassWriteRefused(&startWriteRefused)
		_, ok := r.flushPendingRetryWritesForScopeLocked(allowedRepo, allowedRepoint)
		restoreRefused()
		if !ok || startWriteRefused {
			r.notePendingTailRetryLocked()
			return &ResolveStats{WriteRefused: true}, fmt.Errorf("%w: pending retry writes", ErrReindexWriteRefused)
		}
	}

	// Keep the unresolved corpus disk-resident. SQLite captures a rowid
	// high-water mark and keyset-pages beneath it; legacy stores are consumed
	// through the early-stoppable iterator. Scope and terminal predicates are
	// applied to each page before any lookup cache is built. The initial scan
	// deliberately precedes every workspace index and backend bulk pass: a warm
	// no-op pays one indexed pending query, not several whole-graph scans.
	pendingStream := r.prepareResolveAllStream(ctx)
	pendingStream.pageRows = r.pendingPageRows
	defer pendingStream.close()
	// Push the scoped pass's row filters into the store: ScopeFilter drops
	// rows edgeInResolveScope provably never reconsiders, and SkipTerminal
	// additionally drops durably-stamped edges the pass would skip. Both are
	// tested on the generated repo / unresolved_repo columns (SQL
	// mirrors of the Go prefix helpers, parity-asserted), with NULL shapes
	// failing open. The Go-side filters below still run and stay the
	// semantic authority — they cover legacy pagers, the shapes only Go can
	// parse, and stamps that only exist in memory.
	if len(r.scope) > 0 {
		for prefix := range r.scope {
			pendingStream.scan.ScopeAnchors = append(pendingStream.scan.ScopeAnchors, prefix)
		}
		sort.Strings(pendingStream.scan.ScopeAnchors)
		pendingStream.scan.ScopeFilter = true
		pendingStream.scan.SkipTerminal = !warmupFullResolve()
	}
	pendingBefore := pendingStream.scan.PendingBefore
	if !pendingStream.countKnown {
		pendingBefore = 0
	}
	pendingAfter := 0
	var pendingTotal atomic.Int64
	var pendingLoaded atomic.Int64
	pendingTotal.Store(int64(pendingBefore))
	terminalSkipped := 0
	terminalLoaded := 0
	loadElapsed := time.Duration(0)
	streamDone := false
	loadPendingPage := func() ([]*graph.Edge, error) {
		loadStart := time.Now()
		defer func() { loadElapsed += time.Since(loadStart) }()
		for {
			if err := ctx.Err(); err != nil {
				return nil, err
			}
			raw, done, err := pendingStream.nextPage()
			if err != nil {
				return nil, err
			}
			streamDone = done
			if !pendingStream.countKnown {
				pendingBefore += len(raw)
				pendingTotal.Store(int64(pendingBefore))
			}
			pending := raw
			if len(r.scope) > 0 {
				pending = filterPendingByScope(pending, r.scope)
			}
			if len(r.scope) > 0 && !warmupFullResolve() {
				var skipped int
				pending, skipped = filterTerminalSkip(pending, r.scope)
				terminalSkipped += skipped
			}
			// Durably-terminal edges that still enter compute — the volume a
			// terminal skip on this pass's shape would have saved.
			for _, e := range pending {
				if edgeTerminalFlag(e) {
					terminalLoaded++
				}
			}
			pendingAfter += len(pending)
			pendingLoaded.Store(int64(pendingAfter))
			if len(pending) > 0 || done {
				return pending, nil
			}
		}
	}
	pending, pendingErr := loadPendingPage()
	if pendingErr != nil {
		return &ResolveStats{PendingBefore: pendingBefore, PendingAfter: pendingAfter}, pendingErr
	}
	if len(pending) == 0 && streamDone && !r.hasDeferredLSPRetryForScope() && !r.hasPendingTailWorkForScopeLocked() {
		return &ResolveStats{PendingBefore: pendingBefore, PendingAfter: pendingAfter, AttributionSkipped: true}, nil
	}
	// A sparse layer installs the field fallback lookup; collect every field
	// name the pass can ask for and read the layer below once before workers
	// start. If that cannot cover the pass, Pass 4 keeps the read unresolved.
	r.prefetchLowerLayerFields(ctx)
	if err := ctx.Err(); err != nil {
		return &ResolveStats{PendingBefore: pendingBefore, PendingAfter: pendingAfter}, err
	}

	passIndexes := newResolveAllPassIndexes(r)
	defer passIndexes.close()
	r.namesMissFailLogged.Store(false)

	// Pass-scoped hot lookup cache: answers repeat node/name hydration across
	// pages (and the guard's re-reads) without re-touching the store. Torn
	// down with the pass; see resolve_hot_cache.go for the immutability and
	// flush rules that make this safe.
	if resolveHotCacheEnabled() {
		r.hotCache = newResolveHotCache(resolveHotCacheBudgetBytes(), len(pending))
		defer func() {
			if c := r.hotCache; c != nil {
				r.logger.Info("resolver: hot cache stats",
					zap.Int64("node_hits", c.nodeHits),
					zap.Int64("node_misses", c.nodeMisses),
					zap.Int64("name_hits", c.nameHits),
					zap.Int64("name_misses", c.nameMisses))
			}
			r.hotCache = nil
		}()
	}

	passStart := time.Now()
	// Process-interval write counters for the whole pass, sampled from the
	// same source as the incremental phases so a delta graph keeps its
	// store's fallback. Concurrent writers contribute to the interval.
	passWriteSample := r.writeCounterSampler()
	passWrites := passWriteSample()
	// The first page fetched above predates the pass clock: drop it from
	// page_load so the interior buckets stay inside compute_loop — on a
	// scoped pass that first fetch dominates load time and would overrun it.
	loadElapsed = 0
	r.logger.Info("resolver: pass start",
		zap.Int("pending", pendingBefore),
		zap.Int("first_page", len(pending)),
		zap.Int("terminal_skipped", terminalSkipped),
		zap.Bool("backend_bulk", backendResolverEnabled()),
		zap.String("first_page_shapes", pendingShapeSummary(pending)))
	// Diagnostic: capture a CPU profile of the first full (unscoped) resolve
	// pass when GORTEX_RESOLVE_CPUPROFILE names a path. Env-gated and one-shot
	// so it never touches steady-state resolution.
	if p := os.Getenv("GORTEX_RESOLVE_CPUPROFILE"); p != "" && len(r.scope) == 0 &&
		resolveProfileStarted.CompareAndSwap(false, true) {
		if f, err := os.Create(p); err == nil {
			if pprof.StartCPUProfile(f) == nil {
				defer pprof.StopCPUProfile()
			}
		}
	}
	var processed atomic.Int64
	progressDone := make(chan struct{})
	progressExited := make(chan struct{})
	var progressOnce sync.Once
	// stopProgress also waits for the ticker goroutine, so no late tick can
	// report "resolving references" after the caller has moved on.
	stopProgress := func() {
		progressOnce.Do(func() { close(progressDone) })
		<-progressExited
	}
	defer stopProgress()
	// The same tick feeds the caller's progress reporter (a CLI spinner, an
	// MCP progress token), so a long pass shows counts instead of a bare
	// "resolving references" stage.
	reporter := progress.FromContext(ctx)
	go func() {
		defer close(progressExited)
		t := time.NewTicker(3 * time.Second)
		defer t.Stop()
		for {
			select {
			case <-progressDone:
				return
			case <-t.C:
				done, total := processed.Load(), pendingTotal.Load()
				r.logger.Info("resolver: compute progress",
					zap.Int64("processed", done),
					zap.Int64("pending_loaded", pendingLoaded.Load()),
					zap.Int64("pending_total", total),
					zap.Duration("elapsed", time.Since(passStart)))
				if total < done {
					total = 0 // still counting: report an open-ended stage
				}
				reporter.Report("resolving references", int(done), int(total))
			}
		}
	}()

	// Chunked compute + apply: process pending in super-chunks and release the
	// resolve mutex between chunks so an interactive single-file edit can
	// interleave instead of waiting out the whole pass. Each chunk's
	// compute+apply runs under the lock (atomic, fresh reads); only the
	// inter-chunk gap is unlocked, where the pass holds no partial graph state.
	// resolveEdge mutates a clone, so the live edge is only written at the
	// per-chunk apply, which skips an edge a yielded edit evicted (reindexing
	// it half-resurrects it and can panic). Accumulated jobs/stats feed the
	// post-resolve passes once, after the loop. GORTEX_RESOLVE_CHUNK=0 restores
	// the whole-pass-locked path.
	r.validateLiveness = resolveChunkEnabled()
	// Bulk mode: the parallel workers below skip the synchronous per-edge LSP
	// round-trip (see the bulkMode field) and instead collect the still-
	// unresolved LSP-eligible edges into deferredLSP, which one deferred batch
	// binds after the loop. Reset unconditionally on return so a leaked true
	// can never disable inline LSP on a later single-file ResolveFile.
	r.bulkMode = true
	defer func() { r.bulkMode = false }()
	passLSPHelper := r.newPassLSPHelper()
	r.passLSPHelper = passLSPHelper
	defer func() { r.passLSPHelper = nil }()
	if r.lspHelper != nil && r.lspDeferredSpool == nil {
		var err error
		r.lspDeferredSpool, err = newDeferredLSPSpool()
		if err != nil {
			r.logger.Error("resolver: create deferred LSP spool", zap.Error(err))
			return &ResolveStats{PendingBefore: pendingBefore, PendingAfter: pendingAfter}, err
		}
		r.lspSpoolOpen.Store(true)
		if len(r.lspDeferredRetry) > 0 {
			carried := make([]deferredLSPEdge, 0, len(r.lspDeferredRetry))
			for _, deferred := range r.lspDeferredRetry {
				deferred.carried = true
				carried = append(carried, deferred)
			}
			if err := r.lspDeferredSpool.append(carried); err != nil {
				r.logger.Error("resolver: migrate deferred LSP retries", zap.Error(err))
				return &ResolveStats{PendingBefore: pendingBefore, PendingAfter: pendingAfter}, err
			}
			r.lspDeferredRetry = nil
		}
	}
	superChunk := resolvePendingPageRows
	if r.validateLiveness && resolveChunkSize() < superChunk {
		superChunk = resolveChunkSize()
	}
	if superChunk < 1 {
		superChunk = 1
	}
	guardSpool, guardSpoolErr := newResolveGuardSpool()
	if guardSpoolErr != nil {
		r.logger.Error("resolver: create guard spool", zap.Error(guardSpoolErr))
		return &ResolveStats{PendingBefore: pendingBefore, PendingAfter: pendingAfter}, guardSpoolErr
	}
	defer guardSpool.close()
	guardDrained := false
	guardRepos := make(map[string]struct{})
	var tailWriteRefused bool
	yielded := false
	total := &ResolveStats{}
	// A refused LSP correction fails the pass only after the guard has run, so
	// unrelated name-only bindings are still reverted.
	var lspWriteErr error
	resolveError := func(err error) (*ResolveStats, error) {
		if tailWriteRefused {
			total.WriteRefused = true
		}
		if !errors.Is(err, ErrReindexWriteRefused) && !total.WriteRefused {
			// Moves the pass deferred belong to references it already bound; an
			// interrupted (non-refusal) pass flushes them immediately.
			r.pruneDeferredAgainstPendingGuardsLocked()
			if _, ok := r.placeholderSrcIdx.applyDeferredForScopeApplied(r.graph, allowedRepoint); !ok {
				total.WriteRefused = true
			}
		}
		if errors.Is(err, ErrReindexWriteRefused) || total.WriteRefused {
			// Retain tail completion demand so a retry with len(pending) == 0
			// still runs non-unresolved attribution/tail passes, and evaluate
			// any already-spooled weak-tier guard jobs read-only so committed
			// chunks are never left permanently unguarded.
			r.notePendingTailRetryLocked()
			if guardSpoolErr == nil && guardSpool.count > 0 && !guardDrained {
				guardDrained = true
				r.drainGuardSpoolToPendingLocked(guardSpool, guardRepos)
			}
		}
		total.PendingBefore = pendingBefore
		total.PendingAfter = pendingAfter
		return total, err
	}
	reindexTotal := 0
	// Conversion-vs-churn split of the reindex volume. A pass once applied a
	// 666k-entry reindex batch while net pending moved only 30k — without
	// this split there is no way to tell corpus conversion (an unresolved
	// target became a real node) from identity churn (kind promotions,
	// origin upgrades, re-corrections of already-resolved edges).
	reindexConversions := 0
	reindexChurn := 0
	churnRetargeted := 0
	churnKindPromoted := 0
	churnAttrsOnly := 0
	warmElapsed := time.Duration(0)
	prepareElapsed := time.Duration(0)
	workersElapsed := time.Duration(0)
	applyElapsed := time.Duration(0)
	applyLivenessElapsed := time.Duration(0)
	applyNoteElapsed := time.Duration(0)
	applyStoreElapsed := time.Duration(0)
	applyPlaceholderElapsed := time.Duration(0)
	applyGuardSpoolElapsed := time.Duration(0)
	// Next receivers of merged calls the pages bind (co_receivers.go).
	var passCoCalls []coReceiverCall
	sawImportsPhase := len(pending) > 0 && pendingStream.lastPageImports
	for {
		if err := ctx.Err(); err != nil {
			return resolveError(err)
		}
		if sawImportsPhase && !pendingStream.lastPageImports {
			// Clear caches that can retain pre-resolution EdgeImports or
			// EdgeReExports targets loaded during phase 1: goImportsByFile
			// records filePathDir(e.To) from callerOutEdges, and
			// clearImportEvidence drops importOutByFile, importsByCaller, and
			// requireNodeByID. reachabilityFiles never stores files with
			// unresolved imports, and importAdjacency is already invalidated
			// per file via importDirtyFiles/importEdgeGen.
			r.goImportsByFile.Clear()
			r.javaImports.Clear()
			r.clearImportEvidence()
			sawImportsPhase = false
		} else if len(pending) > 0 && pendingStream.lastPageImports {
			sawImportsPhase = true
		}
		// The pending page is a stable edge snapshot taken while mu is held.
		// Production stores expose a cheap edge mutation revision. As long as
		// it stays unchanged across yields, no edge in this page can have been
		// evicted or replaced and the expensive liveness query is unnecessary.
		// Once an interleave mutates the store, retain exact validation for all
		// remaining edges from this old page; only a freshly loaded page resets
		// the fast path. Stores without the optional capability conservatively
		// keep the former per-chunk validation.
		pageRevision, pageRevisionKnown := loadEdgeMutationRevision(r.graph)
		pageMutationRevision, pageMutationRevisionKnown := loadMutationRevision(r.graph)
		pageLivenessRequired := false
		var pageLiveness resolveJobLiveness
		var pageDeferredLSP []deferredLSPEdge
		if len(pending) > 0 {
			prepareStart := time.Now()
			sources := passIndexes.prepare(pending)
			prepareElapsed += time.Since(prepareStart)
			warmStart := time.Now()
			if err := r.warmLookupCacheWithSources(ctx, pending, sources); err != nil {
				return resolveError(err)
			}
			warmElapsed += time.Since(warmStart)
		}
		for base := 0; base < len(pending); base += superChunk {
			if err := ctx.Err(); err != nil {
				return resolveError(err)
			}
			hi := base + superChunk
			if hi > len(pending) {
				hi = len(pending)
			}
			scPending := pending[base:hi]

			if r.validateLiveness && pageRevisionKnown {
				currentRevision, _ := loadEdgeMutationRevision(r.graph)
				if currentRevision != pageRevision {
					// One set-oriented read covers every old-snapshot edge still
					// present in this page. Reuse it across later chunks until a
					// subsequent real interleave advances the revision again.
					pageLiveness = loadEdgeLiveness(r.graph, pending[base:])
					pageLivenessRequired = true
					pageRevision = currentRevision
				}
			}

			r.prefetchImportEdges(scPending, nil)
			workersStart := time.Now()
			workers := runtime.NumCPU()
			if workers < 1 {
				workers = 1
			}
			if workers > len(scPending) {
				workers = len(scPending)
			}
			perWorkerStats := make([]ResolveStats, workers)
			perWorkerJobs := make([][]reindexJob, workers)
			perWorkerDeferred := make([][]deferredLSPEdge, workers)
			perWorkerCoCalls := make([][]coReceiverCall, workers)
			var wg sync.WaitGroup
			chunk := (len(scPending) + workers - 1) / workers
			for w := 0; w < workers; w++ {
				start := w * chunk
				end := start + chunk
				if end > len(scPending) {
					end = len(scPending)
				}
				if start >= end {
					continue
				}
				wg.Add(1)
				go func(idx int, slice []*graph.Edge) {
					defer wg.Done()
					ws := &perWorkerStats[idx]
					jobs := make([]reindexJob, 0, len(slice))
					var deferred []deferredLSPEdge
					var coCalls []coReceiverCall
					for _, e := range slice {
						if ctx.Err() != nil {
							break
						}
						// Capture LSP eligibility + the pre-heuristic identifier
						// BEFORE resolveEdge runs: e.To is still the `unresolved::`
						// stub here (the real edge is rewritten only in the apply
						// phase below), so this sees the pre-heuristic target even
						// for an edge the heuristic then confidently (mis)binds.
						// Collecting EVERY LSP-eligible edge — not only the ones the
						// heuristic leaves unresolved — is what preserves the LSP-
						// first override the inline path applies: the post-loop batch
						// re-binds via the type-aware helper, correcting a confident-
						// but-wrong heuristic bind (see resolveDeferredLSP).
						lspTarget, lspElig := r.lspDeferTarget(e)
						oldKind := e.Kind
						clone := cloneEdgeForResolve(e)
						pre, oldTo, changed := r.resolveMergedEdge(clone, ws)
						processed.Add(1)
						if changed {
							// e is untouched: resolveEdge mutated only clone.
							if c, ok := splitCoReceivers(&pre, clone); ok {
								coCalls = append(coCalls, c)
							}
							// A now-resolved edge sheds any durable terminal-skip
							// flag it carried (full self-healing pass): it has left
							// the pending set, so a later scoped pass must not treat
							// the flag as live. The cleared Meta rides the reindex
							// below (To changed => the row is rewritten).
							if !graph.IsUnresolvedTarget(clone.To) {
								clearEdgeTerminal(clone)
							}
							job := reindexJob{
								edge:       e,
								oldTo:      oldTo,
								oldKind:    oldKind,
								newTo:      clone.To,
								kind:       clone.Kind,
								crossRepo:  clone.CrossRepo,
								confidence: clone.Confidence,
								origin:     clone.Origin,
								tier:       clone.Tier,
								meta:       clone.Meta,

								restubRoundTrip: linkedByMemory(clone, graph.HasRestubProvenance(e), len(graph.FormerTargets(e)) > 0),
							}
							if clone.CrossRepo && clone.Meta["go_import"] != nil {
								job.moduleLabel, job.hasModuleLabel = clone.ConfidenceLabel, true
							}
							if r.validateLiveness {
								// resolveEdge mutates only clone, so e still holds the
								// exact persisted payload observed before resolution.
								job.preResolution = snapshotPersistedEdge(e)
							}
							jobs = append(jobs, job)
						}
						if lspElig {
							// Bulk mode skipped the inline LSP round-trip; collect the
							// edge for the post-loop deferred batch so the helper is
							// consulted off the parallel worker barrier. Independent of
							// `changed`: a heuristic-resolved edge is still deferred so
							// LSP retains override authority.
							deferred = append(deferred, deferredLSPEdge{edge: e, target: lspTarget})
						}
						releaseResolverClone(clone)
					}
					perWorkerJobs[idx] = jobs
					perWorkerDeferred[idx] = deferred
					perWorkerCoCalls[idx] = coCalls
				}(w, scPending[start:end])
			}
			wg.Wait()
			for i := range perWorkerCoCalls {
				passCoCalls = append(passCoCalls, perWorkerCoCalls[i]...)
			}
			workersElapsed += time.Since(workersStart)
			if err := ctx.Err(); err != nil {
				return resolveError(err)
			}
			applyStart := time.Now()

			// Apply this chunk's mutations under the lock. An edit during a PRIOR
			// inter-chunk yield may have evicted an edge this chunk resolved;
			// reindexing it would half-resurrect it, so drop it (filter in place
			// so the guard spool carries only applied jobs for the post-pass).
			// Resolve liveness in one set-oriented store query for the chunk;
			// SQLite must never pay one EdgeExists SELECT per successful edge.
			var liveJobs resolveJobLiveness
			validateLiveJobs := false
			if r.validateLiveness {
				livenessStart := time.Now()
				switch {
				case !pageRevisionKnown:
					// Unknown stores cannot prove that the page stayed stable.
					liveJobs = loadResolveJobLiveness(r.graph, perWorkerJobs)
					validateLiveJobs = true
				case pageLivenessRequired:
					liveJobs = pageLiveness
					validateLiveJobs = true
				}
				applyLivenessElapsed += time.Since(livenessStart)
			}
			jobCount := resolveJobCount(perWorkerJobs)
			clones := make([]graph.Edge, 0, jobCount)
			reindexBatch := make([]graph.EdgeReindex, 0, jobCount)
			for i := range perWorkerJobs {
				kept := perWorkerJobs[i][:0]
				for _, j := range perWorkerJobs[i] {
					if validateLiveJobs && !liveJobs.contains(j) {
						continue
					}
					c := *j.edge
					c.To = j.newTo
					c.Kind = j.kind
					c.CrossRepo = j.crossRepo
					c.Confidence = j.confidence
					c.Origin = j.origin
					c.Meta = j.meta
					if j.hasModuleLabel {
						c.ConfidenceLabel = j.moduleLabel
					}
					clones = append(clones, c)
					reindexBatch = append(reindexBatch, graph.EdgeReindex{Edge: &clones[len(clones)-1], OldTo: j.oldTo, OldKind: j.oldKind})
					kept = append(kept, j)
				}
				perWorkerJobs[i] = kept
			}
			if len(reindexBatch) > 0 {
				namedCallsFirst(reindexBatch)
				storeStart := time.Now()
				applied := total.applyReindexesWithWindow(r.graph, reindexBatch, r.passReindexMaxWait)
				applyStoreElapsed += time.Since(storeStart)
				if !applied {
					total.WriteRefused = true
					for i := range perWorkerStats {
						total.Unresolved += perWorkerStats[i].Unresolved + perWorkerStats[i].Resolved + perWorkerStats[i].External
					}
					return resolveError(total.bindingWriteError())
				}
				for i := range perWorkerJobs {
					for _, j := range perWorkerJobs[i] {
						j.edge.To = j.newTo
						j.edge.Kind = j.kind
						j.edge.CrossRepo = j.crossRepo
						j.edge.Confidence = j.confidence
						j.edge.Origin = j.origin
						j.edge.Meta = j.meta
						if j.hasModuleLabel {
							j.edge.ConfidenceLabel = j.moduleLabel
						}
						if j.restubRoundTrip {
							j.edge.Tier = j.tier
						}
						if graph.IsUnresolvedTarget(j.oldTo) && !graph.IsUnresolvedTarget(j.newTo) {
							reindexConversions++
						} else {
							reindexChurn++
							switch churnShape(j.oldTo, j.newTo, j.oldKind, j.kind) {
							case churnShapeRetarget:
								churnRetargeted++
							case churnShapeKind:
								churnKindPromoted++
							default:
								churnAttrsOnly++
							}
						}
					}
				}
				noteStart := time.Now()
				r.noteImportEdgeReindexes(reindexBatch)
				applyNoteElapsed += time.Since(noteStart)
				placeholderStart := time.Now()
				// Moves wait for the last page (placeholderSourceIndex.deferRepoints):
				// applying them per page made the result depend on the paging.
				r.placeholderSrcIdx.deferRepoints(r.graph, reindexBatch, r.inMemoryRepoForEdge)
				applyPlaceholderElapsed += time.Since(placeholderStart)
				for _, ri := range reindexBatch {
					r.noteRetargetedCall(ri.Edge)
				}
				// Without a cold shadow this pass can bind straight into another
				// tracked repository; give those calls their parallel here.
				DetectCrossRepoEdgesForReindexes(r.graph, crossRepoReindexes(reindexBatch))
				reindexTotal += len(reindexBatch)
				if pageRevisionKnown {
					// Ignore this pass's own committed mutations. A later delta
					// can then only come from work that ran while mu was yielded.
					pageRevision, _ = loadEdgeMutationRevision(r.graph)
				}
				if pageMutationRevisionKnown {
					pageMutationRevision, _ = loadMutationRevision(r.graph)
				}
			}
			if guardSpoolErr == nil {
				spoolStart := time.Now()
				guardSpoolErr = guardSpool.appendJobs(perWorkerJobs)
				applyGuardSpoolElapsed += time.Since(spoolStart)
				if guardSpoolErr != nil {
					r.logger.Error("resolver: append guard spool", zap.Error(guardSpoolErr))
				}
			}
			for i := range perWorkerJobs {
				for j := range perWorkerJobs[i] {
					if guardCandidateJob(&perWorkerJobs[i][j]) {
						guardRepos[graph.RepoPrefixOfID(perWorkerJobs[i][j].edge.From)] = struct{}{}
					}
				}
			}
			applyElapsed += time.Since(applyStart)
			for i := range perWorkerStats {
				total.Resolved += perWorkerStats[i].Resolved
				total.Unresolved += perWorkerStats[i].Unresolved
				total.External += perWorkerStats[i].External
			}
			for i := range perWorkerDeferred {
				pageDeferredLSP = append(pageDeferredLSP, perWorkerDeferred[i]...)
			}

			// Hand the resolve mutex to any waiting interactive edit before the
			// next chunk. Drop bulk mode across the hand-off so an interleaving
			// single-file ResolveFile on a shared instance resolves LSP-first.
			// Return non-in-flight tail/attribution retry demands to the bridge
			// before unlocking so a concurrent repository retry can see and
			// drain its own pending files instead of falsely certifying.
			if r.validateLiveness && (hi < len(pending) || !streamDone) {
				r.bulkMode = false
				r.passLSPHelper = nil
				// An edit that runs now must not see the names this pass has
				// kept from before it, nor the pass use them afterwards.
				hotCache := r.hotCache
				r.hotCache = nil
				r.clearNamesMiss()
				bridge.releaseForYield()
				yielded = true
				yieldHook := r.chunkYieldHook
				r.mu.Unlock()
				if yieldHook != nil {
					yieldHook()
				}
				runtime.Gosched()
				r.mu.Lock()
				// Back for a pass that ends here too; refreshAfterInterleave
				// empties it if anything has changed.
				r.hotCache = hotCache
				if err := ctx.Err(); err != nil {
					return resolveError(err)
				}
				forceRefresh := false
				if pageMutationRevisionKnown {
					currentRevision, _ := loadMutationRevision(r.graph)
					forceRefresh = currentRevision != pageMutationRevision
					if forceRefresh {
						// The refreshed indexes/cache now represent this shared-store
						// generation. Keep the edge-only baseline untouched so the
						// next chunk still performs exact stale-job validation.
						pageMutationRevision = currentRevision
					}
				}
				if forceRefresh {
					// The shared-store generation changed under us — the
					// pass-lifetime C# global-usings index may describe
					// the old generation; rebuild it with the rest.
					r.clearCSharpVisibilityCaches()
				}
				if _, err := passIndexes.refreshAfterInterleave(ctx, pending, forceRefresh); err != nil {
					return resolveError(err)
				}
				r.passLSPHelper = passLSPHelper
				r.bulkMode = true
			}
		}
		if r.lspDeferredSpool != nil && len(pageDeferredLSP) > 0 {
			if err := r.lspDeferredSpool.append(pageDeferredLSP); err != nil {
				r.logger.Error("resolver: append deferred LSP spool", zap.Error(err))
			}
		}
		r.clearLookupCache()
		passIndexes.clearPage()
		if streamDone {
			break
		}
		var err error
		pending, err = loadPendingPage()
		if err != nil {
			return resolveError(err)
		}
	}
	// The pages bound merged calls; their other receivers get the slots now.
	r.resolveCoReceiverCallsLocked(passCoCalls, total)
	defer r.trackPassWriteRefused(&tailWriteRefused)()
	if yielded {
		// Re-absorb any remaining bridged retry state now that no further
		// r.mu yields will occur so pending repoints/reverts are flushed before
		// the tail runs and only this pass's scope is cleared on completion.
		bridge.reabsorb(retryOpts)
	}
	placeholderFlushStart := time.Now()
	r.pruneDeferredAgainstPendingGuardsLocked()
	_, placeholderOK := r.placeholderSrcIdx.applyDeferredForScopeApplied(r.graph, allowedRepoint)
	applyPlaceholderElapsed += time.Since(placeholderFlushStart)
	stopProgress()
	loopElapsed := time.Since(passStart) - warmElapsed
	if !placeholderOK {
		total.WriteRefused = true
		return resolveError(fmt.Errorf("%w: deferred placeholder sources", ErrReindexWriteRefused))
	}
	if r.hasPendingGuardReverts() {
		if _, ok := r.flushPendingGuardRevertsLocked(allowedRepo); !ok || tailWriteRefused {
			total.WriteRefused = true
			return resolveError(fmt.Errorf("%w: pending guard reverts", ErrReindexWriteRefused))
		}
	}
	if err := ctx.Err(); err != nil {
		return resolveError(err)
	}

	// Publish compute readiness BEFORE the deferred LSP batch. The batch is
	// verification/override work whose store-standing yield measured 2,409
	// edges of a 1.29M pending set (0.19%) while costing 450–512s of wall on
	// a cold pass — it has no business inside the time-to-queryable window.
	// Like the guard and cross-repo tails that already run after this hook,
	// its rewrites land on an already-queryable graph.
	if r.OnComputeDone != nil {
		r.OnComputeDone()
	}

	// Deferred LSP work is replayed in the same stable source-key order as the
	// former whole-pass slice, but from a disk-backed dedup spool. Completed
	// keys are deleted in batches; budget-skipped keys remain carried in the
	// spool for the next compatible pass, so retry state never grows a Go map.
	lspDeferred := 0
	lspResult := deferredLSPBatchResult{}
	lspFolded := false
	syncLSPStats := func() {
		total.LSPDeferred = lspDeferred
		total.LSPAttempted = lspResult.attempted
		total.LSPResolved = lspResult.resolved
		total.LSPBudgetSkipped = lspResult.skipped
		total.LSPBudgetExhausted = lspResult.budgetExhausted
		if !lspFolded {
			lspFolded = true
			if lspResult.newlyResolved > 0 {
				total.Resolved += lspResult.newlyResolved
				total.Unresolved = max(0, total.Unresolved-lspResult.newlyResolved)
			}
		}
	}
	lspStart := time.Now()
	lspCtx := ctx
	lspPassBudget := &deferredLSPPassBudget{duration: r.lspResolvePassBudget}
	// The attempt budget bounds helper calls only. Every other per-page cost —
	// spool reads, edge hydration, liveness projection, bookkeeping — runs
	// outside its clock, and on a cold-cache host those pages were measured at
	// ~11s each with zero attempts. The expensive-path cutoff below is the
	// bound on that work: once it trips (or the attempt budget exhausts), the
	// remaining spool pages take a record-only drain — exclusions and carried
	// marks straight from spool keys, no hydration, no liveness. The drain
	// itself remains unbounded (it is a cheap key scan), so this is a cutoff
	// of the expensive path, NOT a whole-phase wall bound. Budget zero keeps
	// today's unlimited mode: no attempt budget, no cutoff.
	lspClock := r.lspNow
	if lspClock == nil {
		lspClock = time.Now
	}
	var lspCutoffAt time.Time
	if r.lspResolvePassBudget > 0 {
		wall := r.lspResolvePassBudget * 4
		if wall < r.lspResolvePassBudget {
			// Saturate the multiply for absurd configured budgets.
			wall = time.Duration(1<<63 - 1)
		}
		if wall < lspPhaseCutoffFloor {
			wall = lspPhaseCutoffFloor
		}
		if anchor := lspClock(); anchor.Add(wall).After(anchor) {
			lspCutoffAt = anchor.Add(wall)
		}
	}
	lspCutoffTripped := func() bool {
		return !lspCutoffAt.IsZero() && !lspClock().Before(lspCutoffAt)
	}
	lspPageRows := r.lspSpoolPageRows
	if lspPageRows <= 0 {
		lspPageRows = resolvePendingPageRows
	}
	var (
		lspPhaseCutoff    bool
		lspPagesHydrated  int
		lspPagesDrained   int
		lspRecordsDrained int
		lspSpoolReadDur   time.Duration
		lspHydrateDur     time.Duration
	)
	if r.lspDeferredSpool != nil {
		var start *deferredLSPWorkKey
		if r.lspDeferredCursorSet {
			cursor := r.lspDeferredCursor
			start = &cursor
		}
		iterator := r.lspDeferredSpool.iterator(start)
		attemptCursorSet := false
		drainCursorPinned := false
		excludeDrained := func(keys []deferredLSPWorkKey) {
			if len(keys) == 0 {
				return
			}
			if lspResult.terminalityExcluded == nil {
				lspResult.terminalityExcluded = make(map[deferredLSPWorkKey]struct{}, len(keys))
			}
			for _, key := range keys {
				lspResult.terminalityExcluded[key] = struct{}{}
			}
			lspRecordsDrained += len(keys)
			if !drainCursorPinned && !attemptCursorSet {
				// Cutoff before any attempt was skipped: pin the resume
				// cursor to the first unprocessed (drained) key so the next
				// pass starts exactly where this one stopped.
				r.lspDeferredCursor = keys[0]
				r.lspDeferredCursorSet = true
				drainCursorPinned = true
			}
		}
		// drainRecordsPage retires one already-read page without the
		// expensive path. Hydration knowledge is respected: only when the
		// page WAS hydrated may its proven-stale rows be deleted; an
		// unhydrated row can never be classified from its snapshot alone and
		// is always retained as carried.
		drainRecordsPage := func(records []lspSpoolRecord, staleKeys []deferredLSPWorkKey, hydrated bool) bool {
			keys := make([]deferredLSPWorkKey, 0, len(records))
			if hydrated && len(staleKeys) > 0 {
				staleSet := make(map[deferredLSPWorkKey]struct{}, len(staleKeys))
				for _, key := range staleKeys {
					staleSet[key] = struct{}{}
				}
				for _, record := range records {
					if _, dead := staleSet[record.key]; dead {
						continue
					}
					keys = append(keys, record.key)
				}
				if err := r.lspDeferredSpool.deleteKeys(staleKeys); err != nil {
					r.logger.Error("resolver: delete stale deferred LSP work", zap.Error(err))
					return false
				}
			} else {
				for _, record := range records {
					keys = append(keys, record.key)
				}
			}
			excludeDrained(keys)
			if err := r.lspDeferredSpool.markCarried(keys); err != nil {
				r.logger.Error("resolver: mark drained deferred LSP work", zap.Error(err))
				return false
			}
			lspPagesDrained++
			return true
		}
		drainKeySegment := func(from, to *deferredLSPWorkKey) bool {
			after := from
			for {
				readStart := time.Now()
				keys, segDone, err := r.lspDeferredSpool.keysPage(after, to, lspPageRows)
				lspSpoolReadDur += time.Since(readStart)
				if err != nil {
					r.logger.Error("resolver: drain deferred LSP spool keys", zap.Error(err))
					return false
				}
				if len(keys) == 0 {
					return true
				}
				excludeDrained(keys)
				lspPagesDrained++
				last := keys[len(keys)-1]
				after = &last
				if segDone {
					return true
				}
			}
		}
		// drainRemaining retires every not-yet-read spool row: exclusions via
		// key-only pages (no payload decode), then ONE carried range-update
		// per traversal segment. Rows stay durable in the spool for the next
		// pass — work may be retried unnecessarily, but is never lost.
		drainRemaining := func() {
			from := iterator.after
			if iterator.wrapped || iterator.start == nil {
				var to *deferredLSPWorkKey
				if iterator.wrapped {
					to = iterator.start
				}
				if drainKeySegment(from, to) {
					if err := r.lspDeferredSpool.markCarriedRange(from, to); err != nil {
						r.logger.Error("resolver: mark drained deferred LSP range", zap.Error(err))
					}
				}
				return
			}
			// Un-wrapped traversal with a resume cursor: the remaining rows
			// are the tail (after, end] plus the wrapped head [begin, start).
			if !drainKeySegment(from, nil) {
				return
			}
			if err := r.lspDeferredSpool.markCarriedRange(from, nil); err != nil {
				r.logger.Error("resolver: mark drained deferred LSP range", zap.Error(err))
				return
			}
			if drainKeySegment(nil, iterator.start) {
				if err := r.lspDeferredSpool.markCarriedRange(nil, iterator.start); err != nil {
					r.logger.Error("resolver: mark drained deferred LSP range", zap.Error(err))
				}
			}
		}
		for {
			spoolReadStart := time.Now()
			records, done, err := iterator.next(lspPageRows)
			lspSpoolReadDur += time.Since(spoolReadStart)
			if err != nil {
				r.logger.Error("resolver: read deferred LSP spool", zap.Error(err))
				break
			}
			if len(records) == 0 && done {
				break
			}
			// Cutoff site 1 — after the spool read, before hydration.
			if lspResult.budgetExhausted || lspCutoffTripped() {
				if !lspResult.budgetExhausted {
					lspPhaseCutoff = true
				}
				if drainRecordsPage(records, nil, false) && !done {
					drainRemaining()
				}
				break
			}
			hydrateStart := time.Now()
			edges, stale := lspEdgesFromRecords(r.graph, records, r.scope)
			lspHydrateDur += time.Since(hydrateStart)
			lspDeferred += len(edges)
			lspPagesHydrated++
			// Cutoff site 2 — after hydration, before the liveness projection
			// inside the batch resolver.
			if lspCutoffTripped() {
				lspPhaseCutoff = true
				if drainRecordsPage(records, stale, true) && !done {
					drainRemaining()
				}
				break
			}
			origKeys := make([]deferredLSPWorkKey, len(edges))
			for i, edge := range edges {
				origKeys[i] = deferredLSPWorkKeyFor(edge)
			}
			pageResult := r.resolveDeferredLSPWithPassBudget(lspCtx, edges, lspPassBudget)
			lspResult.newlyResolved += pageResult.newlyResolved
			lspResult.resolved += pageResult.resolved
			lspResult.attempted += pageResult.attempted
			lspResult.skipped += pageResult.skipped
			lspResult.budgetExhausted = lspResult.budgetExhausted || pageResult.budgetExhausted
			lspResult.livenessDur += pageResult.livenessDur
			lspResult.attemptsDur += pageResult.attemptsDur
			if len(pageResult.dropped) != 0 || pageResult.writeRefused {
				syncLSPStats()
				total.WriteRefused = true
				total.DroppedFiles = append(total.DroppedFiles, pageResult.dropped...)
				lspWriteErr = total.bindingWriteError()
				break // leave this spool page pending
			}
			if pageResult.budgetExhausted && pageResult.skipped > 0 {
				// resolveDeferredLSPWithPassBudget pinned the resume cursor
				// to its first skipped key.
				attemptCursorSet = true
			}
			// Merge the skip exclusions: terminal stamping runs even on a
			// budget-exhausted pass and must see every edge whose LSP verdict
			// is still pending, across all spool pages.
			if len(pageResult.terminalityExcluded) > 0 {
				if lspResult.terminalityExcluded == nil {
					lspResult.terminalityExcluded = make(map[deferredLSPWorkKey]struct{}, len(pageResult.terminalityExcluded))
				}
				for key := range pageResult.terminalityExcluded {
					lspResult.terminalityExcluded[key] = struct{}{}
				}
			}
			// A skipped edge must not remain durably terminal: it still has
			// higher-quality LSP work queued. Clear any prior full-pass stamp in
			// one batch; successful heuristic resolutions already cleared it.
			terminalClears := make([]graph.EdgeReindex, 0, len(pageResult.retry))
			termClones := make([]graph.Edge, 0, len(edges))
			origTerm := make([]*graph.Edge, 0, len(pageResult.retry))
			for i, edge := range edges {
				key := origKeys[i]
				if _, retry := pageResult.retry[key]; !retry || edge.edge == nil || !edgeTerminalFlag(edge.edge) {
					continue
				}
				c := *edge.edge
				c.Meta = maps.Clone(edge.edge.Meta)
				clearEdgeTerminal(&c)
				termClones = append(termClones, c)
				origTerm = append(origTerm, edge.edge)
				terminalClears = append(terminalClears, graph.EdgeReindex{Edge: &termClones[len(termClones)-1], OldTo: edge.edge.To})
			}
			if len(terminalClears) > 0 {
				if !total.applyReindexesWithWindow(r.graph, terminalClears, r.passReindexMaxWait) {
					syncLSPStats()
					total.WriteRefused = true
					return resolveError(total.bindingWriteError())
				}
				for i, orig := range origTerm {
					orig.Meta = termClones[i].Meta
				}
				r.noteImportEdgeReindexes(terminalClears)
			}

			completed := append([]deferredLSPWorkKey(nil), stale...)
			carried := make([]deferredLSPWorkKey, 0, len(pageResult.retry))
			for i, edge := range edges {
				key := origKeys[i]
				if _, retry := pageResult.retry[key]; retry {
					if edge.edge != nil && graph.IsUnresolvedTarget(edge.edge.To) {
						// The graph's normal pending set is already the durable
						// retry queue for an unresolved edge.
						completed = append(completed, key)
					} else {
						carried = append(carried, key)
					}
				} else {
					completed = append(completed, key)
				}
			}
			if err := r.lspDeferredSpool.markCarried(carried); err != nil {
				r.logger.Error("resolver: mark deferred LSP retries", zap.Error(err))
				break
			}
			if err := r.lspDeferredSpool.deleteKeys(completed); err != nil {
				r.logger.Error("resolver: delete completed deferred LSP work", zap.Error(err))
				break
			}
			if done {
				break
			}
		}
		if r.lspDeferredSpool.count() == 0 {
			r.closeLSPSpoolLocked()
		}
	}
	lspElapsed := time.Since(lspStart)
	if lspResult.budgetExhausted || lspPhaseCutoff {
		r.logger.Warn("resolver: deferred LSP expensive path stopped early",
			zap.Bool("attempt_budget_exhausted", lspResult.budgetExhausted),
			zap.Bool("phase_cutoff_triggered", lspPhaseCutoff),
			zap.Duration("budget", r.lspResolvePassBudget),
			zap.Duration("elapsed", lspElapsed),
			zap.Int("attempted", lspResult.attempted),
			zap.Int("resolved", lspResult.resolved),
			zap.Int("skipped", lspResult.skipped),
			zap.Int("pages_drained", lspPagesDrained),
			zap.Int("records_drained", lspRecordsDrained),
			zap.String("bound", "attempt budget bounds helper calls; the cutoff stops per-page hydration and liveness — the record-only drain that follows is an unbounded cheap key scan"))
	}
	// Bulk mode covers only the parallel compute + the deferred LSP batch; the
	// guard and tail attribution passes below run identically to the single-
	// file path. (The deferred defer() is the panic-safety net.)
	r.bulkMode = false
	syncLSPStats()
	if err := ctx.Err(); err != nil {
		return resolveError(err)
	}

	computeElapsed := time.Since(passStart)
	r.logger.Info("resolver: compute done",
		zap.Int("pending", pendingAfter),
		zap.Int("reindex_batch", reindexTotal),
		zap.Int("reindex_conversions", reindexConversions),
		zap.Int("reindex_churn", reindexChurn),
		zap.Int("churn_retargeted", churnRetargeted),
		zap.Int("churn_kind_promoted", churnKindPromoted),
		zap.Int("churn_attrs_only", churnAttrsOnly),
		zap.Int("super_chunk", superChunk),
		zap.Int("lsp_deferred", lspDeferred),
		zap.Int("lsp_attempted", lspResult.attempted),
		zap.Int("lsp_batch_resolved", lspResult.resolved),
		zap.Int("lsp_budget_skipped", lspResult.skipped),
		zap.Bool("lsp_budget_exhausted", lspResult.budgetExhausted),
		zap.Bool("lsp_phase_cutoff", lspPhaseCutoff),
		zap.Int("lsp_pages_hydrated", lspPagesHydrated),
		zap.Int("lsp_pages_drained", lspPagesDrained),
		zap.Int("lsp_records_drained", lspRecordsDrained),
		zap.Duration("lsp_spool_read", lspSpoolReadDur),
		zap.Duration("lsp_hydrate", lspHydrateDur),
		zap.Duration("lsp_liveness", lspResult.livenessDur),
		zap.Duration("lsp_attempts", lspResult.attemptsDur),
		zap.Duration("lsp_budget", r.lspResolvePassBudget),
		zap.Duration("warm_lookup", warmElapsed),
		zap.Duration("compute_loop", loopElapsed),
		zap.Duration("deferred_lsp", lspElapsed),
		zap.Duration("elapsed", computeElapsed))

	tailStart := time.Now()

	// The serial tail below (guard → attribution → lang dispatch → terminal
	// stamping) historically ran for minutes between "compute done" and its
	// retrospective breakdown lines — an unattributable silent span for
	// anyone watching the log. Each phase now announces itself up front.
	tailPhase := func(phase string) {
		r.logger.Info("resolver: tail phase starting", zap.String("phase", phase))
	}

	// Cross-package name-match guard. The heuristic fallbacks above can
	// resolve a call by name alone to a candidate in a package the
	// caller never imports. Now that every EdgeImports edge in this pass
	// is resolved, re-check each weak-tier call edge against the import
	// closure and revert the ones whose target is unreachable. The
	// closure is built once and shared; each job still carries its
	// pre-resolution target so a reverted edge is restored exactly.
	tailPhase("cross_package_guard")
	guarded := 0
	// The guard consults the import-reachability closure only for the caller
	// files of the jobs the compute loop resolved. On a scoped warm pass those
	// jobs live in the changed repos (plus any repo whose bare-name call
	// resolved in place), so build the closure for just those repos rather than
	// scanning every file + import edge in the workspace — the entries for the
	// queried callers stay byte-identical, so the guard's verdicts are
	// unchanged. An empty scope builds the whole-graph closure.
	var guardClosure map[string]map[string]struct{}
	if len(r.scope) == 0 {
		guardClosure = r.buildImportClosure()
	} else {
		guardClosure = r.buildImportClosureFiltered(guardRepos)
	}
	if guardSpoolErr == nil && len(guardClosure) > 0 {
		var guardWriteRefused bool
		restoreGuard := r.trackPassWriteRefused(&guardWriteRefused)
		guardPages := 0
		guardJobs := 0
		lastGuardLog := time.Now()
		for done := false; !done; {
			if err := ctx.Err(); err != nil {
				restoreGuard()
				return resolveError(err)
			}
			records, exhausted, err := guardSpool.nextPage(resolvePendingPageRows)
			if err != nil {
				r.logger.Error("resolver: read guard spool", zap.Error(err))
				break
			}
			jobs := guardJobsFromRecords(r.graph, records)
			r.warmGuardLookupCache(jobs)
			guarded += r.guardCrossPackageCallEdges(jobs, guardClosure)
			r.clearLookupCache()
			guardPages++
			guardJobs += len(jobs)
			if time.Since(lastGuardLog) > 10*time.Second {
				lastGuardLog = time.Now()
				r.logger.Info("resolver: guard progress",
					zap.Int("pages", guardPages),
					zap.Int("jobs_checked", guardJobs),
					zap.Int("reverted", guarded))
			}
			done = exhausted
		}
		restoreGuard()
		guardDrained = true
		if guardWriteRefused {
			tailWriteRefused = true
			total.WriteRefused = true
			return resolveError(total.bindingWriteError())
		}
	}
	guardDrained = true
	tAfterGuard := time.Now()
	if err := ctx.Err(); err != nil {
		return resolveError(err)
	}
	if lspWriteErr != nil {
		return resolveError(total.bindingWriteError())
	}

	// Post-resolution Go attribution passes: method-receiver rebind, bare-name
	// and generic-param binding, builtin + external-call materialisation. Each
	// pass carries its own rationale on its definition; the order is
	// load-bearing (bare-name binding precedes builtin attribution so a local
	// named `len` shadows the builtin). On a scoped warm restart the same five
	// passes run per-file over just the changed repos: the per-file equivalents
	// reproduce the whole-graph effect without the whole-graph index builds
	// (scanning every KindLocal, every Go type) that dominate a warm restart,
	// and unchanged repos are already in their post-full-resolve steady state,
	// so their edges are no-ops here.
	// Past a per-repo file budget the per-file dispatch's O(files) store round
	// trips (plus the per-package type-index builds behind the receiver rebind)
	// cost more than a single whole-graph streaming sweep. The two produce the
	// identical edge set — the attribution passes are idempotent and re-running
	// them over an unchanged repo is a no-op — so a large changed repo is routed
	// through the streaming path instead of the per-file storm.
	// The attribution passes below materialise builtin/external nodes; the
	// hot cache's immutability argument ends here.
	r.hotCache.flush()
	passIndexes.prepareTail()
	tailPhase("go_attribution")
	if len(r.scope) == 0 || r.scopedTailExceedsFileBudget() {
		// The whole-graph arm is the one whose plans depend on the store
		// believing its own size: the receiver rebind and the bare-name /
		// builtin passes below join the node and edge corpora, and a planner
		// costing them against a fraction of the real cardinality inverts the
		// outer loop (issue #651). This is a whole-graph boundary, not a
		// per-file resolve, so the check is paid once per full pass and is a
		// handful of seeks unless the store has actually outgrown its
		// statistics.
		//
		// The store's write gate is not held here, but the resolver's own
		// ResolveMutex is, and on the daemon's paths so is the caller's batch
		// gate. A refresh that queued on the store gate — or held it across a
		// whole-store ANALYZE — would hold ResolveMutex for the same span and
		// block every other resolve pass on this store. EnsurePlannerStatsFresh
		// is cooperative for exactly that reason: it try-locks the store gate,
		// analyzes ONE index per hold under a per-index timeout, and stops
		// rather than waits, so other store writers — including the
		// bounded-gate writers that drop their batches after 15 s — keep
		// making progress.
		//
		// That bounds what this pass pays while holding ResolveMutex; it does
		// not make it zero. A stale store costs this boundary the refresh's
		// pass budget, plus the one index already in flight, plus one bounded
		// sqlite_schema reload at the end of a completed pass, for each family
		// of indexes that is due, and the
		// remaining indexes ride a resume cursor to the next boundary rather
		// than being re-started from the head there. Outside that bound, and
		// still under ResolveMutex: two health probes, the present-index list
		// and the stat-row set — read-pool queries taking no store lock.
		graph.MaybeEnsurePlannerStatsFresh(ctx, r.graph)
		r.runFileAttributionPassesLocked()
	} else {
		for _, fp := range r.scopedFiles() {
			if err := ctx.Err(); err != nil {
				return resolveError(err)
			}
			r.runFileAttributionPassesForFileLocked(fp, nil)
			if tailWriteRefused {
				break
			}
		}
	}
	tAfterAttrib := time.Now()
	if tailWriteRefused {
		total.WriteRefused = true
		return resolveError(fmt.Errorf("%w: go attribution", ErrReindexWriteRefused))
	}
	if err := ctx.Err(); err != nil {
		return resolveError(err)
	}

	// Relative-import resolution for Python and Dart files. Runs
	// before module attribution so internal-target stems never get
	// mis-mapped to a phantom pypi/pub package.
	tailPhase("lang_dispatch_reconcile")
	ldStart := time.Now()
	r.resolveRelativeImports()
	ld1 := time.Now()
	if tailWriteRefused {
		total.WriteRefused = true
		return resolveError(fmt.Errorf("%w: relative imports", ErrReindexWriteRefused))
	}
	if err := ctx.Err(); err != nil {
		return resolveError(err)
	}

	// Godot `res://` binding — scene `[ext_resource]` references and
	// GDScript `preload(...)`. Same settle window as the relative imports
	// above, and the same kind of path-suffix net as Lua requires have.
	r.resolveGodotResPaths()
	ld2 := time.Now()
	if tailWriteRefused {
		total.WriteRefused = true
		return resolveError(fmt.Errorf("%w: godot res paths", ErrReindexWriteRefused))
	}
	if err := ctx.Err(); err != nil {
		return resolveError(err)
	}

	// Razor / Blazor `@using` namespace-cascade binding. Same settle window;
	// binds simple-type references reachable only via an imported namespace.
	r.resolveRazorUsings()
	ld3 := time.Now()
	if tailWriteRefused {
		total.WriteRefused = true
		return resolveError(fmt.Errorf("%w: razor usings", ErrReindexWriteRefused))
	}
	if err := ctx.Err(); err != nil {
		return resolveError(err)
	}

	// Module attribution for ecosystems without a CGO type-checker
	// path (Python, Dart, …). Runs serially on the post-resolution
	// graph so it sees the final `external::*` set after the
	// dep-module bridge has had its chance.
	r.attributeNonGoModuleImports()
	ld4 := time.Now()
	if tailWriteRefused {
		total.WriteRefused = true
		return resolveError(fmt.Errorf("%w: non-go module imports", ErrReindexWriteRefused))
	}
	if err := ctx.Err(); err != nil {
		return resolveError(err)
	}

	// Java override-dispatch fan-out. An ambiguous member call on a
	// supertype-typed receiver (`x.toString()` with two candidate
	// overrides) stays unresolved after the cross-package guard reverts
	// the name-only guess; this pass fans it out to every override in the
	// hierarchy, the call-hierarchy semantics the language server presents.
	// Runs after the guard so its ast_inferred edges are never reverted.
	overrideDispatchCandidates := r.collectOverrideDispatchCandidates()
	r.resolveJavaOverrideDispatchCandidates(overrideDispatchCandidates)
	ld5 := time.Now()
	if tailWriteRefused {
		total.WriteRefused = true
		return resolveError(fmt.Errorf("%w: java override dispatch", ErrReindexWriteRefused))
	}
	if err := ctx.Err(); err != nil {
		return resolveError(err)
	}

	// PHP dispatch resolution: bind ambiguous member/scoped calls the guard
	// left unresolved via the class hierarchy — parent::/self:: up the extends
	// chain, and interface/abstract/trait override families fanned out to
	// every implementation. Same post-guard placement as the Java pass.
	r.resolvePHPOverrideDispatchCandidates(overrideDispatchCandidates)
	ld6 := time.Now()
	if tailWriteRefused {
		total.WriteRefused = true
		return resolveError(fmt.Errorf("%w: php override dispatch", ErrReindexWriteRefused))
	}
	if err := ctx.Err(); err != nil {
		return resolveError(err)
	}
	// Diagnostic sub-phase breakdown of lang_dispatch_reconcile. Several of
	// these passes independently EdgesByKind-scan the SAME kind (EdgeImports:
	// relative_imports, lua_imports, razor_using, module_attribution all scan
	// it) — this line exists to catch a future regression there, the same
	// blind spot go_attribution's breakdown covers for its own six passes.
	r.logger.Info("resolver: lang-dispatch sub-passes",
		zap.Duration("relative_imports", ld1.Sub(ldStart)),
		zap.Duration("lua_requires", ld2.Sub(ld1)),
		zap.Duration("razor_usings", ld3.Sub(ld2)),
		zap.Duration("nongo_module_imports", ld4.Sub(ld3)),
		zap.Duration("java_override_dispatch", ld5.Sub(ld4)),
		zap.Duration("php_override_dispatch", ld6.Sub(ld5)))

	// Terminal-edge reconciliation: only a FULL (unscoped) pass has the global
	// evidence to conclude an edge is permanently unbindable, so it durably
	// stamps the newly-terminal edges and un-stamps any that regained a
	// candidate. Gated to the master resolve via SetStampTerminal so a
	// partially-indexed per-repo pass never stamps a false "no definition".
	// An exhausted deferred-LSP budget does NOT disable stamping: the edges
	// whose LSP verdict is still pending are excluded individually (the
	// heuristic cascade DID run to completion for everything else), and on a
	// cold start the LSP budget is always exhausted — a whole-pass abort here
	// left the entire unresolved residual unstamped, so every subsequent
	// full pass re-paged ~300k edges that the first pass had already proven
	// unbindable.
	if tailWriteRefused {
		total.WriteRefused = true
		return resolveError(fmt.Errorf("%w: post-resolution tail", ErrReindexWriteRefused))
	}
	if r.stampTerminal && len(r.scope) == 0 {
		if err := ctx.Err(); err != nil {
			return resolveError(err)
		}
		tailPhase("terminal_stamping")
		stamped, unstamped := r.reconcileTerminalStampsExcluding(lspResult.terminalityExcluded)
		if stamped > 0 || unstamped > 0 {
			r.logger.Info("resolver: terminal stamps",
				zap.Int("stamped", stamped),
				zap.Int("unstamped", unstamped))
		}
	}
	if tailWriteRefused {
		total.WriteRefused = true
		return resolveError(fmt.Errorf("%w: terminal stamping", ErrReindexWriteRefused))
	}
	r.clearPendingTailRetryForScopeLocked()
	// Unresolved skipped work is already represented by the graph's pending
	// set; retain explicit pointers only for skipped edges a heuristic or tail
	// pass resolved, since those would otherwise vanish from the next pass.
	r.compactDeferredLSPRetries()

	// Diagnostic sub-phase breakdown of the whole ResolveAll pass. The
	// compute loop is parallel; the tail passes (guard, Go/lang attribution,
	// dispatch, terminal reconcile) run serially under the resolve lock and
	// are otherwise unlogged — this is the split used to target cold-index
	// resolve optimisation. page_load / prepare_indexes / compute_workers /
	// commit_apply attribute compute_loop's interior (page_load counts
	// in-pass fetches only); their shortfall against it is chunk-yield gaps,
	// revision loads, the set-oriented liveness preload, deferred-LSP
	// spooling and post-interleave index refreshes. The apply_* fields split
	// commit_apply itself — apply_liveness times only the unknown-store
	// fallback (the set-oriented preload runs pre-workers, outside every
	// bucket), then import-invalidation notes, the store reindex write,
	// placeholder reconcile, guard-spool append — with the remainder being
	// the job-apply loop, post-reindex revision reloads and guard
	// bookkeeping.
	r.logger.Info("resolver: pass complete",
		zap.Duration("total", time.Since(passStart)),
		zap.Duration("warm_lookup", warmElapsed),
		zap.Duration("compute_loop", loopElapsed),
		zap.Duration("page_load", loadElapsed),
		zap.Duration("prepare_indexes", prepareElapsed),
		zap.Duration("compute_workers", workersElapsed),
		zap.Duration("commit_apply", applyElapsed),
		zap.Duration("apply_liveness", applyLivenessElapsed),
		zap.Duration("apply_note_reindex", applyNoteElapsed),
		zap.Duration("apply_store_reindex", applyStoreElapsed),
		zap.Duration("apply_placeholder", applyPlaceholderElapsed),
		zap.Duration("apply_guard_spool", applyGuardSpoolElapsed),
		zap.Int("terminal_loaded", terminalLoaded),
		zap.Duration("deferred_lsp", lspElapsed),
		zap.Duration("guard", tAfterGuard.Sub(tailStart)),
		zap.Duration("go_attribution", tAfterAttrib.Sub(tAfterGuard)),
		zap.Duration("lang_dispatch_reconcile", time.Since(tAfterAttrib)),
		zap.Inline(passWriteFields(passWriteSample().Since(passWrites))))

	// A guarded edge was counted as resolved by the fallback that
	// produced it; reverting it moves the tally back to unresolved.
	if guarded > 0 {
		if total.Resolved >= guarded {
			total.Resolved -= guarded
		} else {
			total.Resolved = 0
		}
		total.Unresolved += guarded
	}
	total.PendingBefore = pendingBefore
	total.PendingAfter = pendingAfter
	return total, nil
}

// filterPendingByScope keeps only the pending edges a scoped ResolveAll must
// reconsider for the given changed-repo set. It is a conservative superset:
// an unchanged repo's own edges that are already resolved never appear in
// EdgesWithUnresolvedTarget, and the ones that remain unresolved there stay
// unresolved whether or not this pass reconsiders them — so dropping them is
// a pure work saving with no effect on the final resolved edge set. Filters
// in place; the returned slice reuses pending's backing array.
func filterPendingByScope(pending []*graph.Edge, scope map[string]struct{}) []*graph.Edge {
	out := pending[:0]
	for _, e := range pending {
		if e == nil {
			continue
		}
		if edgeInResolveScope(e, scope) {
			out = append(out, e)
		}
	}
	return out
}

// edgeInResolveScope reports whether a scoped ResolveAll pass must reconsider
// a pending edge. An edge is in scope when any of three rules hold:
//
//	(a) it originates in a changed repo (its source could re-target),
//	(b) its unresolved target is repo-qualified to a changed repo, or
//	(c) its target is a bare, unqualified unresolved::Name — which could
//	    newly bind into any changed repo, so it is always reconsidered.
//
// Everything else — an edge from an unchanged repo whose target is
// repo-qualified to another unchanged repo — is excluded.
func edgeInResolveScope(e *graph.Edge, scope map[string]struct{}) bool {
	// (a) Source repo is in scope.
	if _, ok := scope[graph.RepoPrefixOfID(e.From)]; ok {
		return true
	}
	// Repo prefix the target is pinned to, over both the unresolved
	// (`<repo>::unresolved::Name`) and the general stub (`<repo>::kind::…`)
	// encodings. Never a literal HasPrefix check — the helpers normalise the
	// bare and repo-qualified forms.
	targetRepo := graph.UnresolvedRepoPrefix(e.To)
	if targetRepo == "" {
		targetRepo = graph.StubRepoPrefix(e.To)
	}
	if targetRepo == "" {
		// (c) Bare, unqualified unresolved::Name — could resolve anywhere.
		return true
	}
	// (b) Target repo-qualified to a changed repo.
	_, ok := scope[targetRepo]
	return ok
}

// edgeFromInScope reports whether an edge's source repo is within the active
// resolve scope. An empty scope (whole-graph resolve) returns true for every
// edge, so a scoped tail pass degenerates to today's behaviour. Backs the
// post-resolve passes that have no per-file sibling: an unchanged repo's edges
// are already in their post-full-resolve steady state, so re-running these
// passes over them is a no-op and skipping them is a pure work saving.
func (r *Resolver) edgeFromInScope(from string) bool {
	if len(r.scope) == 0 {
		return true
	}
	_, ok := r.scope[graph.RepoPrefixOfID(from)]
	return ok
}

// scopedTailFileBudget bounds how many files a single changed repo may hold
// before the scoped per-file attribution tail is abandoned for the whole-graph
// streaming passes. Above it the per-file store round trips dominate one
// streaming sweep, so a large changed repo among small siblings would otherwise
// make the "incremental" warm restart's pre-ready phase slower than a full one.
// A var (not const) so tests can drive both branches on small fixtures.
var scopedTailFileBudget = 2000

// scopedTailExceedsFileBudget reports whether any repo in the active scope holds
// more KindFile nodes than scopedTailFileBudget. It reads the already-built
// dirIndex (no extra store materialization) and early-returns as soon as one
// repo crosses the budget, so a large changed repo never pays the per-file
// dispatch's O(files) query storm just to discover it should have streamed.
// Callers gate on len(r.scope) > 0 first.
func (r *Resolver) scopedTailExceedsFileBudget() bool {
	perRepo := make(map[string]int, len(r.scope))
	for _, nodes := range r.dirIndex {
		for _, n := range nodes {
			prefix := n.RepoPrefix
			if prefix == "" {
				prefix = graph.RepoPrefixOfID(n.ID)
			}
			if _, ok := r.scope[prefix]; !ok {
				continue
			}
			perRepo[prefix]++
			if perRepo[prefix] > scopedTailFileBudget {
				return true
			}
		}
	}
	return false
}

// scopedFiles returns the file paths of every KindFile node owned by a repo in
// the active resolve scope. Callers gate on len(r.scope) > 0 first, so an empty
// scope yields nothing. Backs the per-file dispatch of the post-resolve Go
// attribution passes on a scoped warm restart.
func (r *Resolver) scopedFiles() []string {
	var files []string
	for prefix := range r.scope {
		for _, n := range r.graph.GetRepoNodes(prefix) {
			if n != nil && n.Kind == graph.KindFile && n.FilePath != "" {
				files = append(files, n.FilePath)
			}
		}
	}
	return files
}

// buildDirIndexes builds two lookup maps for resolveImport. Populated
// once per ResolveAll / ResolveFile pass and torn down after.
//
//   - dirIndex     keys on filePathDir(file.FilePath) for exact
//     importPath == dir matches.
//   - lastDirIndex keys on the last path component of that directory
//     so an import of "logger" matches any file under .../logger/.
func (r *Resolver) buildDirIndexes() {
	r.luaByBase = nil
	r.dirIndex = make(map[string][]graph.FileNodeIdentity, 128)
	r.lastDirIndex = make(map[string][]graph.FileNodeIdentity, 128)
	r.pythonInitMemo = &sync.Map{}
	for file := range graph.FileNodeIdentitiesSeq(r.graph, nil) {
		dir := filePathDir(file.FilePath)
		r.indexLuaModule(file)
		r.dirIndex[dir] = append(r.dirIndex[dir], file)
		last := lastPathComponent(dir)
		if last != "" && last != dir {
			r.lastDirIndex[last] = append(r.lastDirIndex[last], file)
		}
	}
	// Path order, not store order (sortFileIdentities).
	for _, files := range r.dirIndex {
		sortFileIdentities(files)
	}
	for _, files := range r.lastDirIndex {
		sortFileIdentities(files)
	}
}

func (r *Resolver) clearDirIndexes() {
	r.dirIndex = nil
	r.lastDirIndex = nil
	r.pythonInitMemo = nil
	r.luaByBase = nil
	r.buildPendingDirIndex = nil
	r.receiverTypeIdxByDir = nil
}

// ensurePendingDirIndex builds the interactive pass's directory buckets at
// first use. Full passes populate their buckets before concurrent readers.
func (r *Resolver) ensurePendingDirIndex() bool {
	if build := r.buildPendingDirIndex; build != nil {
		r.buildPendingDirIndex = nil
		build()
	}
	return r.dirIndex != nil
}

// warmLookupCache batches the per-edge GetNode / FindNodesByName
// queries the worker loop would otherwise fire serially. We collect
// every From/To node ID across the pending slice and the bare
// identifier name embedded in each `unresolved::*` target, then issue
// the two batched queries the Store exposes. Workers consult the
// resulting maps via cachedGetNode / cachedFindNodesByName; misses
// fall through to the underlying store.
func (r *Resolver) warmLookupCache(pending []*graph.Edge) error {
	return r.warmLookupCacheWithSources(context.Background(), pending, nil)
}

// warmLookupCacheWithSources reuses source nodes already hydrated while
// deriving a scoped page's repository prefixes. A non-nil map is a completed
// hydration, even when empty; requested IDs absent from that result become
// authoritative negatives only for the current page/generation, preventing a
// dangling source from falling into a point-query N+1.
func (r *Resolver) warmLookupCacheWithSources(ctx context.Context, pending []*graph.Edge, sources map[string]*graph.Node) error {
	if len(pending) == 0 {
		return nil
	}
	warmStart := time.Now()
	idSet := make(map[string]struct{}, len(pending))
	qualNameSet := make(map[string]struct{})
	for _, e := range pending {
		if e == nil {
			continue
		}
		if e.From != "" {
			idSet[e.From] = struct{}{}
		}
		// Import targets resolve by qualified name: resolveImport's first
		// lookup needs every qualified-name candidate. Seed the import path so
		// the disk backend performs one indexed batch probe and the workers hit
		// the complete candidate cache (or its authoritative negative).
		if t := graph.UnresolvedName(e.To); strings.HasPrefix(t, "import::") {
			if qn := strings.TrimPrefix(t, "import::"); qn != "" {
				qualNameSet[qn] = struct{}{}
			}
		}
		addPythonStemFiles(idSet, e)
	}
	ids := make([]string, 0, len(idSet))
	for id := range idSet {
		ids = append(ids, id)
	}
	// Load source nodes once, then query definitions by bounded
	// repository+compatible-language groups. Both positive and negative group
	// results are authoritative for the worker page.
	sort.Strings(ids)
	idStart := time.Now()
	if sources != nil {
		r.nodeByID = sources
	} else {
		r.nodeByID = r.cachedParallelGetNodesByIDs(ids)
	}
	// A completed batch is authoritative for exactly this page's requested
	// source IDs. Normalize nil/all-missing backends to a non-nil positive map
	// and record misses separately so a dangling From cannot trigger one point
	// query per edge. The negative set is cleared with the page/generation.
	if r.nodeByID == nil {
		r.nodeByID = make(map[string]*graph.Node)
	}
	r.missingNodeByID = make(map[string]struct{})
	for _, id := range ids {
		if node, ok := r.nodeByID[id]; !ok || node == nil {
			r.missingNodeByID[id] = struct{}{}
		}
	}
	if len(r.missingNodeByID) == 0 {
		r.missingNodeByID = nil
	}
	idElapsed := time.Since(idStart)
	ownershipStart, ownershipFaults := time.Now(), processMajorFaults()
	if err := r.prepareGoPackageOwnership(ctx, pending, r.nodeByID); err != nil {
		return err
	}
	ownershipElapsed, ownershipFaults := time.Since(ownershipStart), processMajorFaults()-ownershipFaults
	nameStart, nameFaults := time.Now(), processMajorFaults()
	nameGroups, names, nameErr := r.warmRepoLanguageNameCache(pending)
	nameElapsed, nameFaults := time.Since(nameStart), processMajorFaults()-nameFaults
	foldStart := time.Now()
	// Fold every candidate node returned by the name lookup into the
	// id cache too: when a worker picks a candidate and the
	// downstream guard (cross_pkg / cross_repo) calls GetNode on the
	// chosen target, the cache should hit instead of falling through
	// to a per-id store call.
	if r.nodeByID == nil && (len(r.nodesByRepoLanguageName) > 0 || len(r.nodesByExternLanguageName) > 0 || len(r.nodesByName) > 0) {
		r.nodeByID = make(map[string]*graph.Node)
	}
	cacheCandidate := func(n *graph.Node) {
		if n == nil || n.ID == "" {
			return
		}
		if existing, ok := r.nodeByID[n.ID]; !ok || existing == nil {
			r.nodeByID[n.ID] = n
		}
		delete(r.missingNodeByID, n.ID)
	}
	for _, byName := range r.nodesByRepoLanguageName {
		for _, hits := range byName {
			for _, n := range hits {
				cacheCandidate(n)
			}
		}
	}
	for _, hits := range r.nodesByName {
		for _, n := range hits {
			cacheCandidate(n)
		}
	}
	for _, byName := range r.nodesByExternLanguageName {
		for _, hits := range byName {
			for _, n := range hits {
				cacheCandidate(n)
			}
		}
	}
	foldElapsed := time.Since(foldStart)
	qualStart := time.Now()
	// Pre-warm the complete import qualified-name candidate cache and record
	// authoritative negatives, avoiding one indexed store probe per edge.
	if len(qualNameSet) > 0 {
		qns := make([]string, 0, len(qualNameSet))
		for q := range qualNameSet {
			qns = append(qns, q)
		}
		r.nodesByQualName = r.graph.GetNodesByQualNames(qns)
		if r.nodesByQualName == nil {
			r.nodesByQualName = make(map[string][]*graph.Node, len(qualNameSet))
		}
		for q := range qualNameSet {
			if _, ok := r.nodesByQualName[q]; !ok {
				r.nodesByQualName[q] = nil
			}
		}
	}
	qualElapsed := time.Since(qualStart)
	// Make the previously-silent warm phase observable — the batched store
	// reads over ~0.5M keys land before the first compute progress tick.
	r.logger.Info("resolver: warm lookup cache",
		zap.Int("ids", len(ids)),
		zap.Bool("ids_reused", sources != nil),
		zap.Int("id_misses", len(r.missingNodeByID)),
		zap.Int("name_groups", nameGroups),
		zap.Int("names", names),
		zap.Error(nameErr),
		zap.Int("qual_names", len(qualNameSet)),
		zap.Duration("id_lookup", idElapsed),
		zap.Duration("go_ownership", ownershipElapsed),
		zap.Int64("go_ownership_faults", ownershipFaults),
		zap.Duration("name_lookup", nameElapsed),
		zap.Int64("name_lookup_faults", nameFaults),
		zap.Duration("candidate_fold", foldElapsed),
		zap.Duration("qual_lookup", qualElapsed),
		zap.Duration("elapsed", time.Since(warmStart)))
	return nil
}

// parallelGetNodesByIDs is the concurrent form of Store.GetNodesByIDs used to
// pre-warm the resolver's per-pass id cache: it splits ids into up to NumCPU
// batches issued on their own goroutines and merges the per-batch maps. ids is
// already deduped by warmLookupCache, so a key lands in exactly one batch and
// the merge never has to reconcile collisions. Small inputs fall through to a
// single call, where the goroutine + merge overhead would dominate.
func (r *Resolver) parallelGetNodesByIDs(ids []string) map[string]*graph.Node {
	batches := lookupWarmBatches(len(ids))
	if batches <= 1 {
		return r.graph.GetNodesByIDs(ids)
	}
	parts := make([]map[string]*graph.Node, batches)
	chunk := (len(ids) + batches - 1) / batches
	var wg sync.WaitGroup
	for b := 0; b < batches; b++ {
		start := b * chunk
		end := start + chunk
		if end > len(ids) {
			end = len(ids)
		}
		if start >= end {
			continue
		}
		wg.Add(1)
		go func(bi int, sub []string) {
			defer wg.Done()
			parts[bi] = r.graph.GetNodesByIDs(sub)
		}(b, ids[start:end])
	}
	wg.Wait()
	out := make(map[string]*graph.Node, len(ids))
	for _, m := range parts {
		for k, v := range m {
			out[k] = v
		}
	}
	return out
}

// parallelFindNodesByNames is the concurrent form of Store.FindNodesByNames.
// names is deduped by warmLookupCache, so each name resolves in exactly one
// batch and the merge is a plain key copy (no per-name slice concat across
// batches). Small inputs fall through to a single call.
func (r *Resolver) parallelFindNodesByNames(names []string) map[string][]*graph.Node {
	batches := lookupWarmBatches(len(names))
	if batches <= 1 {
		return r.graph.FindNodesByNames(names)
	}
	parts := make([]map[string][]*graph.Node, batches)
	chunk := (len(names) + batches - 1) / batches
	var wg sync.WaitGroup
	for b := 0; b < batches; b++ {
		start := b * chunk
		end := start + chunk
		if end > len(names) {
			end = len(names)
		}
		if start >= end {
			continue
		}
		wg.Add(1)
		go func(bi int, sub []string) {
			defer wg.Done()
			parts[bi] = r.graph.FindNodesByNames(sub)
		}(b, names[start:end])
	}
	wg.Wait()
	out := make(map[string][]*graph.Node, len(names))
	for _, m := range parts {
		for k, v := range m {
			out[k] = v
		}
	}
	return out
}

// lookupWarmBatches picks the goroutine count for the parallel warm-cache
// helpers: one per minLookupWarmBatch keys, capped at NumCPU, and 1 (serial)
// below the threshold so tiny key sets skip the fan-out overhead entirely.
func lookupWarmBatches(n int) int {
	const minLookupWarmBatch = 4096
	if n <= minLookupWarmBatch {
		return 1
	}
	batches := (n + minLookupWarmBatch - 1) / minLookupWarmBatch
	if cpus := runtime.NumCPU(); batches > cpus {
		batches = cpus
	}
	if batches < 1 {
		batches = 1
	}
	return batches
}

func (r *Resolver) clearLookupCache() {
	r.scratchGeneration++
	r.nodeByID = nil
	r.missingNodeByID = nil
	r.nodesByName = nil
	r.nodesByQualName = nil
	r.nodesByRepoLanguageName = nil
	r.nodesByRepoName = nil
	r.nodesByExternLanguageName = nil
	r.clearNamesMiss()
	r.clearTargetMarks()
	r.clearImportEvidence()
	r.rustExamples.Clear()
	r.csharpNSMu.Lock()
	r.csharpNSByFile = nil
	r.javaImportsByFile = nil
	r.csharpNSMu.Unlock()
}

func (r *Resolver) clearNamesMiss() {
	r.namesMissMu.Lock()
	r.namesMiss = nil
	r.namesMissMu.Unlock()
}

// clearCSharpVisibilityCaches drops the pass-lifetime C# caches — the
// global-usings index, the per-file namespace sets (they bake the
// propagated globals in, so a rebuilt index behind stale per-file sets
// would keep serving the old store generation), and the type-lookup /
// ancestor memos the extension eligibility walk uses. Separate from
// clearLookupCache: that runs per pending page, and these cost an
// O(graph) scan or one hierarchy walk per type to rebuild.
func (r *Resolver) clearCSharpVisibilityCaches() {
	r.csharpNSMu.Lock()
	r.csharpGlobalByDir = nil
	r.csharpProjDirs = nil
	r.csharpNSByFile = nil
	r.javaImportsByFile = nil
	r.csharpTypeNodesByName = nil
	r.csharpAncestorsByType = nil
	r.csharpMemberNamesByType = nil
	r.csharpGlobalDecls = nil
	r.csharpGlobalStaticDecls = nil
	r.csharpGlobalStaticByDir = nil
	r.csharpProjFiles = nil
	r.csharpVisSeeded = false
	r.csharpNSMu.Unlock()
}

// cachedGetNode returns the node for id, consulting the per-pass
// lookup cache first and falling through to the underlying store on
// miss. The cache is a positive-only fast path — absence means "not
// pre-warmed" only when it was never requested by the completed page batch;
// requested omissions are authoritative until the page/generation is cleared.
// Outside a ResolveAll pass both caches are nil and every call goes straight to
// the store.
func (r *Resolver) cachedGetNode(id string) *graph.Node {
	if id == "" {
		return nil
	}
	if r.nodeByID != nil {
		if n, ok := r.nodeByID[id]; ok && n != nil {
			return n
		}
	}
	if _, missing := r.missingNodeByID[id]; missing {
		return nil
	}
	return r.graph.GetNode(id)
}

// cachedFindNodesByNameWithStubs returns every node of name, stubs included,
// consulting the per-pass cache first and falling through to the store on
// miss. Returns the in-cache slice directly when hit — callers MUST treat the
// result as read-only. It is deliberately unfiltered: its caller, the terminal
// classifier, classifies rather than binds, and "matches only a stub"
// (stub_only) is an outcome of its own. Binding lookups
// (cachedFindNodesByNameInRepo / …ForEdge) drop the attributed terminals
// (withoutAttributedTerminals), which a whole index's resolution never sees.
func (r *Resolver) cachedFindNodesByNameWithStubs(name string) []*graph.Node {
	if name == "" {
		return nil
	}
	if r.nodesByName != nil {
		if hits, ok := r.nodesByName[name]; ok {
			return hits
		}
	}
	return r.graph.FindNodesByName(name)
}

// cachedFindNodesByQualName serves resolveImport's complete candidate lookup
// from the per-pass cache. A present nil slice is an authoritative negative;
// an absent key falls through to one indexed batch probe.
func (r *Resolver) cachedFindNodesByQualName(qualName string) []*graph.Node {
	if qualName == "" {
		return nil
	}
	if r.nodesByQualName != nil {
		if nodes, ok := r.nodesByQualName[qualName]; ok {
			return nodes
		}
	}
	return r.graph.GetNodesByQualNames([]string{qualName})[qualName]
}

// cachedFindNodesByNameInRepo is the repo-scoped twin of
// cachedFindNodesByName: name-matched candidates whose RepoPrefix == repo,
// served from the per-pass name cache (filtered in Go) so the
// method/function/type/field cascade doesn't fire one
// FindNodesByNameInRepo query per pending edge — the warmup storm that
// the multi-repo prefixed-stub population (100k+ edges) turned into a
// hang. Falls through to the store on a cache miss, preserving
// correctness; the cache is positive-only (absence means "not
// pre-warmed", not "doesn't exist").
func (r *Resolver) cachedFindNodesByNameInRepo(name, repo string) []*graph.Node {
	if name == "" {
		return nil
	}
	// Tail and guard callers that do not carry source-language context use the
	// repository-only compatibility view. It is already repository-scoped and
	// never rescans/filter-copies a global cross-language hit slice per edge.
	if r.nodesByRepoName != nil {
		if byName, warmed := r.nodesByRepoName[repo]; warmed {
			if hits, queried := byName[name]; queried {
				return withoutAttributedTerminals(hits)
			}
		}
	}
	return withoutAttributedTerminals(r.graph.FindNodesByNameInRepo(name, repo))
}

// buildDepModuleIndex collects every dep::<module-path> contract node
// (one per non-indirect `require` line in a tracked go.mod) and groups
// them by the owning repo's prefix so resolveImport can bridge a Go
// import to the dep node it satisfies. Entries are sorted by
// modulePath length descending, which keeps longest-prefix-wins for
// nested modules (e.g. importing "github.com/aws/aws-sdk-go-v2/service/s3"
// must hit the s3 dep, not the parent aws-sdk-go-v2 dep).
//
// Skips dep IDs of the form `dep::<repoName>::<shortName>`, which
// GoModExtractor emits when the dependency is itself a tracked sibling
// repo — those resolve through the cross-repo file graph instead and
// have no module path embedded in the ID.
func (r *Resolver) buildDepModuleIndex() {
	by := make(map[string][]depModuleEntry)
	for n := range graph.RepoNodeIdentitiesSeq(r.graph, nil, graph.KindContract) {
		if !strings.HasPrefix(n.ID, "dep::") {
			continue
		}
		mp := strings.TrimPrefix(n.ID, "dep::")
		if mp == "" || strings.Contains(mp, "::") {
			continue
		}
		by[n.RepoPrefix] = append(by[n.RepoPrefix], depModuleEntry{
			modulePath: mp,
			nodeID:     n.ID,
		})
	}
	for k := range by {
		entries := by[k]
		sort.Slice(entries, func(i, j int) bool {
			return len(entries[i].modulePath) > len(entries[j].modulePath)
		})
	}
	r.depModuleIndex = by
}

func (r *Resolver) clearDepModuleIndex() {
	r.depModuleIndex = nil
}

// lookupDepModule returns the dep::<module> contract ID whose module path is a
// prefix of importPath, scoped to the caller's repo. Empty means no match.
func (r *Resolver) lookupDepModule(callerRepo, importPath string) string {
	for _, entry := range r.depModuleIndex[callerRepo] {
		if importPath == entry.modulePath || strings.HasPrefix(importPath, entry.modulePath+"/") {
			return entry.nodeID
		}
	}
	return ""
}

// buildPassIndexes builds the four per-pass lookup indexes every
// resolve pass needs and returns the matching teardown (which also
// drops the lazily-built LSP index). Factored so entry points that
// run several passes under one lock — the per-save ResolveFile +
// ResolveIncomingForFile pair — build them once instead of once per
// pass.
func (r *Resolver) buildPassIndexes() (clear func()) {
	r.passLSPHelper = r.newPassLSPHelper()
	r.buildDirIndexes()
	r.buildDepModuleIndex()
	r.buildProvidesForIndex()
	r.buildReachabilityIndex()
	return r.clearPassIndexes
}

func (r *Resolver) clearPassIndexes() {
	r.goImportsByFile.Clear()
	r.javaImports.Clear()
	r.goRootPathProof.Clear()
	r.declSpansByFile.Clear()
	r.cppIncludeMemo.Clear()
	r.cppFileMemo.Clear()
	r.passLSPHelper = nil
	r.clearGoPackageOwnership()
	r.clearImportEvidence()
	r.scratchGeneration++
	r.clearDirIndexes()
	r.clearDepModuleIndex()
	r.clearProvidesForIndex()
	r.clearReachabilityIndex()
	r.clearLSPIndex()
	// The C# visibility state is deliberately NOT pass-lifetime any
	// more: the global-using sources persist across scoped resolves
	// (each entry reconciles the files it names), and wholesale
	// invalidation lives at the ResolveAll entry — clearing here would
	// re-introduce the per-save workspace rescan.
}

// buildPassIndexesForPending bounds the interactive path to the caller files
// represented by the pending frontier. Directory/dependency scans are paid only
// when a directory consumer or unresolved import actually needs them; the DI
// provides index is gated on wildcard member targets.
func (r *Resolver) buildPassIndexesForPending(pending []*graph.Edge) (clear func()) {
	r.passLSPHelper = r.newPassLSPHelper()
	indexes := newPendingFrontierPassIndexes(r)
	indexes.prepare(pending)
	return indexes.close
}

// ResolveFile resolves unresolved edges originating from a specific file.
func (r *Resolver) ResolveFile(filePath string) *ResolveStats {
	r.mu.Lock()
	defer r.mu.Unlock()
	stats := &ResolveStats{}
	retryOpts := r.retryOptsForFilesLocked([]string{filePath})
	allowedRepo := r.allowedRepoFuncForOptsLocked(retryOpts)
	allowedRepoint := r.allowedRepointFuncForOptsLocked(retryOpts, allowedRepo)
	var drainRefused bool
	bridge := r.beginRetryBridgeLocked(retryOpts, func() bool { return stats.WriteRefused || drainRefused })
	defer bridge.finish()
	defer r.trackPassWriteRefused(&stats.WriteRefused)()
	r.refreshGoModules()
	r.scopedCSharpVisibilityInvalidate([]string{filePath})
	if !r.flushFrontierRetryWritesLocked([]string{filePath}, nil, allowedRepo) {
		r.notePendingAttributionFilesLocked([]string{filePath})
		return stats
	}

	clear := r.buildPassIndexes()
	defer clear()

	r.resolveFileLocked(filePath, stats)
	if stats.WriteRefused {
		r.notePendingAttributionFilesLocked([]string{filePath})
		return stats
	}
	r.drainNonFrontierRetryWritesLocked(allowedRepo, allowedRepoint, &drainRefused)
	return stats
}

// ResolveFileAndIncoming runs the forward (this file's outgoing
// references) and reverse (other files' references to symbols defined
// here) passes under one lock with one build of the per-pass indexes.
// The per-save hot path calls this instead of ResolveFile +
// ResolveIncomingForFile back-to-back, which built and tore down the
// same four indexes twice per save.
func (r *Resolver) ResolveFileAndIncoming(filePath string) *ResolveStats {
	stats := &ResolveStats{pageIncoming: true}
	r.resolveFileAndIncoming(filePath, stats)
	files := []string{filePath}
	r.finishIncomingLeg(stats, files, func() RetryTakeOpts { return r.retryOptsForFilesLocked(files) }, nil, 0)
	return stats
}

func (r *Resolver) resolveFileAndIncoming(filePath string, stats *ResolveStats) {
	started := time.Now()
	r.mu.Lock()
	defer r.mu.Unlock()
	retryOpts := r.retryOptsForFilesLocked([]string{filePath})
	allowedRepo := r.allowedRepoFuncForOptsLocked(retryOpts)
	allowedRepoint := r.allowedRepointFuncForOptsLocked(retryOpts, allowedRepo)
	var drainRefused bool
	bridge := r.beginRetryBridgeLocked(retryOpts, func() bool { return stats.WriteRefused || drainRefused })
	defer bridge.finish()
	defer r.trackPassWriteRefused(&stats.WriteRefused)()
	r.refreshGoModules()
	// The edited file may have (re)stamped global usings — reconcile the
	// persistent index instead of paying the workspace rescan per save.
	r.scopedCSharpVisibilityInvalidate([]string{filePath})
	matchStub := r.declaredStubNamesForFilesLocked([]string{filePath})
	if !r.flushFrontierRetryWritesLocked([]string{filePath}, matchStub, allowedRepo) {
		r.notePendingAttributionFilesLocked([]string{filePath})
		return
	}

	// Establish whether this edit left any work before building the four
	// graph-wide pass indexes. Generated assets and source saves that carry
	// only already-resolved/structural edges are common watcher events; the
	// old ordering rebuilt every index even though both scoped passes were
	// guaranteed to visit zero pending edges. On a disk-backed multi-repo
	// graph that no-op cost can be minutes and holds the shared resolver lock
	// for the whole duration.
	pendingStarted := time.Now()
	frontier := r.collectIncrementalFileFrontier([]string{filePath})
	r.parkOverriddenCalls(&frontier, stats)
	if stats.WriteRefused {
		r.notePendingAttributionFilesLocked([]string{filePath})
		return
	}
	r.incomingCarried, r.incomingRepos, r.incomingFiles = frontier.carry, frontier.reposOf(), frontier.paths
	defer func() { r.incomingCarried, r.incomingRepos, r.incomingFiles = nil, nil, nil }()
	pending := frontier.pending
	pendingDuration := time.Since(pendingStarted)
	// The bound is a fact about THIS save before it is anything else. A refused
	// incoming leg contributes zero entries to pending, so a changed file with
	// no outgoing work of its own — the ordinary shape for a widely referenced
	// definition file — reaches the early return below with a frontier that is
	// empty for the opposite of the usual reason. Recording (and logging) the
	// refusal here is what keeps "the save had nothing to do" distinguishable
	// from "the save refused to look at what there was to do"; both callers of
	// this entrypoint discard the stats, so the Warn is the channel that
	// survives for them.
	recordFrontierIncomingAdmission(r.logger, stats, frontier, "preparation")
	if len(pending) == 0 {
		if r.hasPendingAttributionFilesLocked([]string{filePath}) {
			r.buildDirIndexes()
			defer r.clearDirIndexes()
			r.runFileAttributionPassesForFileLocked(filePath, stats)
			if stats.WriteRefused {
				r.notePendingAttributionFilesLocked([]string{filePath})
				return
			}
			r.clearPendingAttributionFilesLocked([]string{filePath})
			if !stats.IncomingAdmissionRefused {
				r.restoreIncrementalTerminalStampsLocked([]string{filePath})
			}
			r.drainNonFrontierRetryWritesLocked(allowedRepo, allowedRepoint, &drainRefused)
			return
		}
		r.rebindFrontierGoReceivers(frontier)
		if !stats.WriteRefused {
			r.attributeFrontierGoBuiltins(frontier)
		}
		if !stats.WriteRefused {
			stats.recordPartialMerge(r.mergeCSharpPartialTypesForFiles(frontier.nodesByFile))
		}
		if stats.WriteRefused {
			r.notePendingAttributionFilesLocked([]string{filePath})
			return
		}
		if !stats.IncomingAdmissionRefused {
			r.restoreIncrementalTerminalStampsLocked([]string{filePath})
		}
		r.drainNonFrontierRetryWritesLocked(allowedRepo, allowedRepoint, &drainRefused)
		return
	}

	indexStarted := time.Now()
	clear := r.buildPassIndexesForPending(pending)
	indexDuration := time.Since(indexStarted)
	defer clear()

	// Warm the per-edge lookup cache for this file's pending forward and
	// incoming edges. Without it the single-file path fires a fresh
	// FindNodesByNameInRepo — a scanNode + meta-decode of every same-name
	// candidate — once PER edge, re-materialising the same candidates for
	// every edge that shares a name. Seeding the cache once (one batched
	// FindNodesByNames, like ResolveAll) materialises each candidate once
	// and the passes read it from memory.
	warmStarted := time.Now()
	if err := r.warmLookupCache(pending); err != nil {
		r.clearLookupCache()
		r.logger.Warn("resolver: Go package preparation failed", zap.Error(err))
		stats.Unresolved = len(pending)
		return
	}
	warmDuration := time.Since(warmStarted)
	defer r.clearLookupCache()

	forwardStarted := time.Now()
	r.resolveFileEdgesLocked(filePath, stats, frontier.detached...)
	forwardDuration := time.Since(forwardStarted)
	if stats.WriteRefused {
		r.notePendingAttributionFilesLocked([]string{filePath})
		return
	}
	attributionStarted := time.Now()
	r.incrementalDetached = map[string][]*graph.Edge{filePath: frontier.detached}
	r.runFileAttributionPassesForFileLocked(filePath, stats)
	r.incrementalDetached = nil
	attributionDuration := time.Since(attributionStarted)
	if stats.WriteRefused {
		r.notePendingAttributionFilesLocked([]string{filePath})
		return
	}
	r.clearPendingAttributionFilesLocked([]string{filePath})
	incomingStarted := time.Now()
	r.resolveIncomingLocked(filePath, stats)
	incomingDuration := time.Since(incomingStarted)
	if !stats.IncomingAdmissionRefused && !stats.WriteRefused {
		r.restoreIncrementalTerminalStampsLocked([]string{filePath})
	}
	if !stats.WriteRefused {
		r.drainNonFrontierRetryWritesLocked(allowedRepo, allowedRepoint, &drainRefused)
	}
	if elapsed := time.Since(started); elapsed >= time.Second {
		r.logger.Info("resolver: incremental file phases",
			zap.String("file", filePath),
			zap.Int("pending", len(pending)),
			zap.Int("carried_keys", frontier.carriedKeys()),
			zap.Int("carried_skipped", frontier.carriedSkipped),
			zap.Duration("pending_collect", pendingDuration),
			zap.Duration("build_indexes", indexDuration),
			zap.Duration("warm_lookup", warmDuration),
			zap.Duration("forward", forwardDuration),
			zap.Duration("attribution", attributionDuration),
			zap.Duration("incoming", incomingDuration),
			zap.Duration("total", elapsed))
	}
}

// incrementalFileFrontier gathers the unresolved edges the forward and reverse
// passes will visit — the files' own outgoing unresolved edges plus the
// unresolved in-edges parked on the stub ids of the referenceable symbols they
// define. It mirrors the edge walks resolveFileEdgesLocked /
// resolveIncomingLocked perform, but only to seed warmLookupCache; the result
// feeds caching, never resolution directly.
//
// It is deliberately the whole struct that travels: an earlier revision handed
// callers only .pending, and the per-save entrypoint then reported a refused
// reverse leg as a clean no-op because a refusal and an empty frontier look
// identical from that field alone. Take the frontier, publish the fact
// (recordFrontierIncomingAdmission), then read .pending.
type incrementalFileFrontier struct {
	paths       []string
	nodesByFile map[string][]*graph.Node
	outByNode   map[string][]*graph.Edge
	// detached are the unresolved edges recorded in the frontier files whose
	// source is not a node of theirs: dataflow edges keyed from a call's
	// placeholder, from the stub it was moved to, or from a symbol of another
	// file. They are the files' own outgoing references like any node's
	// out-edge, but no by-node read reaches them.
	detached []*graph.Edge
	stubKeys []string
	pending  []*graph.Edge
	// Admissions may overlap between outgoing and incoming frontiers.
	outgoingPending int
	outgoingCollect time.Duration
	incomingCollect time.Duration
	// The carry path's laps: the declaration evidence (carryFor), the
	// identity-only admission read, and the full-row read of parked keys.
	carryCollect time.Duration
	incomingIDs  time.Duration
	incomingRows time.Duration
	// incomingAdmission is the completeness fact of the bounded incoming-stub
	// admission and incomingRefusal the typed limit error when the shared
	// ceiling fired. A refused admission contributes to pending no incoming
	// entries but those that outlive it (admitParked). Nothing downstream may
	// treat a refused frontier as an exhaustive one.
	incomingAdmission graph.IncomingSourceAdmission
	incomingRefusal   error
	// parkedRows counts the references per stub key that the admission read.
	parkedRows []parkedKey
	// declared is what the save has newly declared, if it was refused.
	declared []newDeclaration
	// carry is the set of stub keys the mutation provably left unchanged
	// (nil without prior declaration evidence); carriedSkipped counts the
	// parked references on those keys the incoming leg did not admit and
	// carriedAdmitted the restubbed ones it still admitted there.
	carry           *incomingCarry
	carriedSkipped  int
	carriedAdmitted int
	// parkedKeys, when non-nil, is the subset of stubKeys that parked an
	// unresolved reference when the frontier was collected: the incoming leg
	// re-reads only those.
	parkedKeys []string
}

// incomingKeys is the stub keys the incoming leg re-reads.
func (f incrementalFileFrontier) incomingKeys() []string {
	if f.parkedKeys != nil {
		return f.parkedKeys
	}
	return f.stubKeys
}

// collectIncrementalFileFrontier performs the complete read side of a
// multi-file incremental resolve with a constant number of logical store
// calls: one batched file-node read, one outgoing-adjacency read, and one
// incoming-stub read. Backends may chunk each request at their bind limit.
// The incoming-stub read stays ONE logical call after the bound was added:
// graph.AdmitIncomingRowsBounded charges the whole returned batch instead of
// chunking the key set, so the ceiling governs what is admitted (and therefore
// written back) without multiplying the pass's statements. See
// TestIncrementalFrontierKeepsOneIncomingReadPastTheScopedKeyCap.
func (r *Resolver) collectIncrementalFileFrontier(filePaths []string) incrementalFileFrontier {
	frontier := collectIncrementalFileFrontierKeys(
		r.graph, filePaths, r.incrementalSkipped, true, r.incomingCarryFor, r.vanishedDeclarationKeys)
	frontier.admitParked(r.graph, r.priorDeclarations)
	return frontier
}

func collectIncrementalFileFrontier(
	g graph.Store,
	filePaths []string,
	skip func(*graph.Edge) bool,
) incrementalFileFrontier {
	return collectIncrementalFileFrontierMode(g, filePaths, skip, false)
}

func collectIncrementalFileFrontierMode(
	g graph.Store,
	filePaths []string,
	skip func(*graph.Edge) bool,
	lightweightIncoming bool,
) incrementalFileFrontier {
	return collectIncrementalFileFrontierCarry(g, filePaths, skip, lightweightIncoming, nil)
}

// collectIncrementalFileFrontierCarry is collectIncrementalFileFrontierMode
// with the incoming leg scoped by declaration evidence: carryFor, when
// non-nil, names the stub keys whose declarations the mutation left unchanged,
// and on those keys only restubbed references are admitted. The incoming read
// is the same single bounded call over the same keys either way — only the
// admitted subset differs — so the ceiling and its refusal are unchanged.
func collectIncrementalFileFrontierCarry(
	g graph.Store,
	filePaths []string,
	skip func(*graph.Edge) bool,
	lightweightIncoming bool,
	carryFor func([]string, map[string][]*graph.Node) *incomingCarry,
) incrementalFileFrontier {
	return collectIncrementalFileFrontierKeys(g, filePaths, skip, lightweightIncoming, carryFor, nil)
}

// collectIncrementalFileFrontierKeys is collectIncrementalFileFrontierCarry
// whose incoming leg also enumerates the stub keys extraKeys names for the
// frontier (vanishedDeclarationKeys: the names the files declared before the
// mutation and no longer declare).
func collectIncrementalFileFrontierKeys(
	g graph.Store,
	filePaths []string,
	skip func(*graph.Edge) bool,
	lightweightIncoming bool,
	carryFor func([]string, map[string][]*graph.Node) *incomingCarry,
	extraKeys func([]string, map[string][]*graph.Node) []string,
) incrementalFileFrontier {
	var frontier incrementalFileFrontier
	if g == nil {
		return frontier
	}
	frontier.paths = incrementalFilePaths(filePaths)
	if len(frontier.paths) == 0 {
		return frontier
	}

	outgoingStarted := time.Now()
	frontier.nodesByFile = g.GetFileNodesByPaths(frontier.paths)
	var nodeIDs []string
	for _, path := range frontier.paths {
		for _, node := range frontier.nodesByFile[path] {
			if node != nil && node.ID != "" {
				nodeIDs = append(nodeIDs, node.ID)
			}
		}
	}
	frontier.outByNode = g.GetOutEdgesByNodeIDs(nodeIDs)
	frontier.detached = detachedPendingAt(g, frontier.paths, frontier.outByNode)
	for _, edge := range frontier.detached {
		if skip == nil || !skip(edge) {
			frontier.pending = append(frontier.pending, edge)
		}
	}

	for _, path := range frontier.paths {
		for _, node := range frontier.nodesByFile[path] {
			if node == nil {
				continue
			}
			for _, edge := range frontier.outByNode[node.ID] {
				if graph.IsUnresolvedTarget(edge.To) && (skip == nil || !skip(edge)) {
					frontier.pending = append(frontier.pending, edge)
				}
			}
		}
	}
	// PreflightIncomingFiles builds its key set through the same helper, so
	// its admission answer is the one this leg would reach.
	var extra []string
	if extraKeys != nil {
		extra = extraKeys(frontier.paths, frontier.nodesByFile)
	}
	frontier.stubKeys = incomingStubKeys(func(yield func(*graph.Node) bool) {
		for _, path := range frontier.paths {
			for _, node := range frontier.nodesByFile[path] {
				if !yield(node) {
					return
				}
			}
		}
	}, extra)
	frontier.outgoingPending = len(frontier.pending)
	frontier.outgoingCollect = time.Since(outgoingStarted)
	if carryFor != nil {
		carryStarted := time.Now()
		frontier.carry = carryFor(frontier.paths, frontier.nodesByFile)
		frontier.carryCollect = time.Since(carryStarted)
	}
	incomingStarted := time.Now()
	// The unresolved target string is the incoming-edge bucket key even when
	// no node with that ID exists.
	//
	// The admission is bounded: a changed file that defines a common name
	// (Close, Get, New) parks every unbound reference to that name in the whole
	// corpus on its stub ids, and admitting them all is the reverse leg's write
	// amplification. graph.AdmitIncomingRowsBounded charges the physical rows
	// against the shared incoming-source ceiling and refuses the WHOLE leg at
	// the ceiling — the parked edges stay exactly as they are, and the refusal
	// rides the frontier as a completeness fact instead of being a silent
	// truncation. It neither widens nor splits the read: the same keys in the
	// same single batched call, the same rows.
	if frontier.carry != nil {
		// Identities first: the admission is charged on them (the same keys,
		// the same single bounded call, the same physical rows), and most stub
		// keys park no unresolved reference at all. Only the keys that do are
		// read in full: a carried key admits only restubbed references, and
		// the restub mark rides the edge Meta, which the identity projection
		// omits.
		idsByStub, fact, err := admitIncomingIdentities(context.Background(), g, frontier.stubKeys, &frontier.parkedRows)
		frontier.incomingAdmission, frontier.incomingRefusal = fact, err
		frontier.incomingIDs = time.Since(incomingStarted)
		parked := make([]string, 0)
		for _, key := range frontier.stubKeys {
			for _, identity := range idsByStub[key] {
				if graph.IsUnresolvedTarget(identity.To) {
					parked = append(parked, key)
					break
				}
			}
		}
		frontier.parkedKeys = parked
		inByStub := map[string][]*graph.Edge{}
		if err == nil && len(parked) > 0 {
			rowsStarted := time.Now()
			inByStub = g.GetInEdgesByNodeIDs(parked)
			frontier.incomingRows = time.Since(rowsStarted)
		}
		for _, key := range parked {
			carried := frontier.carry.carried(key)
			for _, edge := range inByStub[key] {
				if edge == nil || !graph.IsUnresolvedTarget(edge.To) {
					continue
				}
				if !frontier.carry.admits(key, edge) {
					frontier.carriedSkipped++
					continue
				}
				if carried {
					frontier.carriedAdmitted++
				}
				frontier.pending = append(frontier.pending, edge)
			}
		}
	} else if lightweightIncoming {
		inByStub, fact, err := admitIncomingIdentities(context.Background(), g, frontier.stubKeys, &frontier.parkedRows)
		frontier.incomingAdmission, frontier.incomingRefusal = fact, err
		for _, key := range frontier.stubKeys {
			for _, identity := range inByStub[key] {
				if !graph.IsUnresolvedTarget(identity.To) {
					continue
				}
				// Preparation needs only the logical identity. Resolution performs a
				// fresh full-edge read after forward reindexing has settled.
				frontier.pending = append(frontier.pending, &graph.Edge{
					From: identity.From, To: identity.To, Kind: identity.Kind,
					FilePath: identity.FilePath, Line: identity.Line,
				})
			}
		}
	} else {
		inByStub, fact, err := graph.AdmitIncomingRowsBounded(
			context.Background(), notingParked(g.GetInEdgesByNodeIDs, &frontier.parkedRows), frontier.stubKeys, nil)
		frontier.incomingAdmission, frontier.incomingRefusal = fact, err
		for _, key := range frontier.stubKeys {
			for _, edge := range inByStub[key] {
				if edge != nil && graph.IsUnresolvedTarget(edge.To) {
					frontier.pending = append(frontier.pending, edge)
				}
			}
		}
	}
	frontier.incomingCollect = time.Since(incomingStarted)
	return frontier
}

// resolveFilesAndIncoming runs the forward and reverse passes for a
// batch of files under one lock, one build of the per-pass indexes, and
// one run of the attribution passes. The affected-by re-resolution path
// uses this: calling ResolveFileAndIncoming per file would rebuild the
// four pass indexes and re-run the whole-graph attribution sweeps once
// per file, turning a bounded fan-out into N whole-graph passes.
func (r *Resolver) resolveFilesAndIncoming(filePaths []string, observe func(started, acquired time.Time), maxWait time.Duration) *ResolveStats {
	stats := &ResolveStats{pageIncoming: true}
	r.resolveFilesAndIncomingPass(filePaths, stats, observe, maxWait)
	r.finishIncomingLeg(stats, filePaths, func() RetryTakeOpts { return r.retryOptsForFilesLocked(filePaths) }, observe, maxWait)
	return stats
}

func (r *Resolver) resolveFilesAndIncomingPass(filePaths []string, stats *ResolveStats, observe func(started, acquired time.Time), maxWait time.Duration) {
	if len(filePaths) == 0 {
		return
	}
	started := time.Now()
	logger := r.logger.With(zap.Int("input_files", len(filePaths)))
	var frontier incrementalFileFrontier
	var lockDuration, visibilityDuration, pendingDuration, indexDuration, warmDuration time.Duration
	var outgoingDuration, incomingDuration, attributionDuration time.Duration
	outcome := "interrupted"
	defer func() {
		// A pass whose incoming leg was refused did not finish the work a
		// complete one does, and "complete" / "no_pending" is the dimension the
		// phase logging keys on. Relabel it at the one place every exit passes
		// through, so no future early return can reintroduce the mislabel.
		if stats.IncomingAdmissionRefused && (outcome == "complete" || outcome == "no_pending") {
			outcome = "incoming_refused"
			if stats.incomingOverflow != nil {
				outcome = "incoming_paged"
			}
		}
		logger.Info("resolver: incremental files phases",
			zap.String("outcome", outcome),
			zap.Bool("incoming_admission_refused", stats.IncomingAdmissionRefused),
			zap.Int("incoming_admission_dropped", stats.IncomingAdmissionDropped),
			zap.Int("files", len(frontier.paths)),
			zap.Int("pending", len(frontier.pending)),
			zap.Int("outgoing_pending", frontier.outgoingPending),
			zap.Int("incoming_pending", len(frontier.pending)-frontier.outgoingPending),
			zap.Int("carried_keys", frontier.carriedKeys()),
			zap.Int("carried_skipped", frontier.carriedSkipped),
			zap.Int("carried_admitted", frontier.carriedAdmitted),
			zap.Duration("wait_lock", lockDuration),
			zap.Duration("visibility", visibilityDuration),
			zap.Duration("pending_collect", pendingDuration),
			zap.Duration("outgoing_collect", frontier.outgoingCollect),
			zap.Duration("incoming_collect", frontier.incomingCollect),
			zap.Duration("build_indexes", indexDuration),
			zap.Duration("warm_lookup", warmDuration),
			zap.Duration("resolve_outgoing", outgoingDuration),
			zap.Duration("resolve_incoming", incomingDuration),
			zap.Duration("resolve", outgoingDuration+incomingDuration),
			zap.Duration("attribution", attributionDuration),
			zap.Duration("total", time.Since(started)))
	}()
	finish := r.startIncrementalPhase(logger, "wait_lock")
	var mutexStarted, mutexAcquired time.Time
	if observe != nil {
		mutexStarted = time.Now()
	}
	if hook := r.beforeResolveLock; hook != nil {
		hook()
	}
	r.mu.Lock()
	if observe != nil {
		mutexAcquired = time.Now()
	}
	defer r.mu.Unlock()
	prevMaxWait := r.passReindexMaxWait
	r.passReindexMaxWait = maxWait
	defer func() {
		r.passReindexMaxWait = prevMaxWait
		if maxWait > 0 && stats != nil && stats.WriteRefused && r.logger != nil {
			r.logger.Info("resolver: bounded incremental pass deferred under contention")
		}
	}()
	retryOpts := r.retryOptsForFilesLocked(filePaths)
	allowedRepo := r.allowedRepoFuncForOptsLocked(retryOpts)
	allowedRepoint := r.allowedRepointFuncForOptsLocked(retryOpts, allowedRepo)
	var drainRefused bool
	bridge := r.beginRetryBridgeLocked(retryOpts, func() bool { return stats.WriteRefused || drainRefused })
	defer bridge.finish()
	defer r.trackPassWriteRefused(&stats.WriteRefused)()
	stats.boundKnown = r.nothingLeftBehindLocked()
	if observe != nil {
		observe(mutexStarted, mutexAcquired)
	}
	r.refreshGoModules()
	lockDuration = finish()
	// The edited files may have (re)stamped global usings — reconcile the
	// persistent index instead of paying the workspace rescan per save.
	finish = r.startIncrementalPhase(logger, "visibility")
	r.scopedCSharpVisibilityInvalidate(filePaths)
	visibilityDuration = finish()
	// Step 1: Flush prior refused placeholder repoints and guard reverts
	// belonging to this save's frontier BEFORE collecting the frontier so
	// frontier.outByNode and frontier.pending observe reverted rows cleanly.
	matchStub := r.declaredStubNamesForFilesLocked(filePaths)
	if !r.flushFrontierRetryWritesLocked(filePaths, matchStub, allowedRepo) {
		r.notePendingAttributionFilesLocked(filePaths)
		outcome = "write_refused"
		return
	}

	finish = r.startIncrementalPhase(logger, "pending_collect")
	frontier = r.collectIncrementalFileFrontier(filePaths)
	r.parkOverriddenCalls(&frontier, stats)
	if stats.WriteRefused {
		r.notePendingAttributionFilesLocked(frontier.paths)
		outcome = "write_refused"
		return
	}
	stats.ownFiles = make(map[string]struct{}, len(frontier.paths))
	for _, path := range frontier.paths {
		stats.ownFiles[path] = struct{}{}
	}
	// Compare after both legs: the incoming one may bind a still-pending
	// outgoing parent. A refused outgoing write has no complete new surface.
	outgoingComplete := false
	if len(r.priorParentBindings) > 0 {
		defer func() {
			switch {
			case !outgoingComplete:
			case stats.incomingOverflow != nil:
				// The incoming leg is not over: finishIncomingLeg compares.
				stats.incomingOverflow.compare = &frontier
			default:
				r.recordOutgoingParentBindings(frontier, stats)
			}
		}()
	}
	r.incomingCarried, r.incomingRepos, r.incomingFiles = frontier.carry, frontier.reposOf(), frontier.paths
	defer func() { r.incomingCarried, r.incomingRepos, r.incomingFiles = nil, nil, nil }()
	pendingDuration = finish(
		zap.Int("files", len(frontier.paths)),
		zap.Int("outgoing_pending", frontier.outgoingPending),
		zap.Int("incoming_pending", len(frontier.pending)-frontier.outgoingPending),
		zap.Int("stub_keys", len(frontier.stubKeys)),
		zap.Int("carried_keys", frontier.carriedKeys()),
		zap.Int("carried_skipped", frontier.carriedSkipped),
		zap.Int("carried_admitted", frontier.carriedAdmitted),
		zap.Duration("outgoing_collect", frontier.outgoingCollect),
		zap.Duration("incoming_collect", frontier.incomingCollect),
		zap.Duration("carry_collect", frontier.carryCollect),
		zap.Duration("incoming_identities", frontier.incomingIDs),
		zap.Duration("incoming_rows", frontier.incomingRows),
		zap.Int("parked_keys", len(frontier.parkedKeys)))
	// The preparation leg's bound is a fact about this batch, not a log line:
	// the incoming leg admitted nothing and the parked edges stay unresolved.
	recordFrontierIncomingAdmission(logger, stats, frontier, "preparation")
	var carried []*graph.Edge
	if len(r.priorBindings) > 0 {
		finish = r.startIncrementalPhase(logger, "carry_prior_bindings")
		carried = r.carryPriorBindingsLocked(&frontier, stats)
		finish(zap.Int("carried", len(carried)), zap.Int("pending", len(frontier.pending)))
		// Normally applied by the outgoing leg; an exit before it applies
		// them here, so no carried edge is left unwritten.
		defer func() {
			if batch, jobs := r.takeCarriedReindexes(); len(batch) > 0 {
				r.applyIncrementalReindexesLocked(batch, jobs, stats)
				if stats.WriteRefused {
					r.notePendingAttributionFilesLocked(frontier.paths)
				}
			}
		}()
	}
	if len(frontier.pending) == 0 && len(carried) == 0 {
		outgoingComplete = true
		if r.hasPendingAttributionFilesLocked(frontier.paths) {
			r.buildDirIndexes()
			defer r.clearDirIndexes()
			finish = r.startIncrementalPhase(logger, "attribution")
			r.prepareIncrementalAttributionCache(frontier)
			r.runFileAttributionPassesForFilesLocked(frontier, stats)
			r.clearIncrementalAttributionCache()
			attributionDuration = finish()
			if stats.WriteRefused {
				r.notePendingAttributionFilesLocked(frontier.paths)
				outcome = "write_refused"
				return
			}
			r.clearPendingAttributionFilesLocked(frontier.paths)
			if !stats.IncomingAdmissionRefused {
				r.restoreIncrementalTerminalStampsLocked(frontier.paths)
			}
			r.drainNonFrontierRetryWritesLocked(allowedRepo, allowedRepoint, &drainRefused)
			outcome = "complete"
			return
		}
		outcome = "no_pending"
		r.rebindFrontierGoReceivers(frontier)
		if !stats.WriteRefused {
			r.attributeFrontierGoBuiltins(frontier)
		}
		if !stats.WriteRefused {
			stats.recordPartialMerge(r.mergeCSharpPartialTypesForFiles(frontier.nodesByFile))
		}
		if stats.WriteRefused {
			r.notePendingAttributionFilesLocked(frontier.paths)
			outcome = "write_refused"
			return
		}
		if !stats.IncomingAdmissionRefused {
			r.restoreIncrementalTerminalStampsLocked(frontier.paths)
		}
		r.drainNonFrontierRetryWritesLocked(allowedRepo, allowedRepoint, &drainRefused)
		return
	}
	// The pass indexes cover the carried edges too (the attribution passes
	// below read them for the changed files, as they do after any resolve);
	// only the lookup warm-up, which serves resolution, is left to the edges
	// still pending.
	finish = r.startIncrementalPhase(logger, "build_indexes")
	clear := r.buildPassIndexesForPending(append(append([]*graph.Edge(nil), frontier.pending...), carried...))
	indexDuration = finish(zap.Int("pending", len(frontier.pending)), zap.Int("carried", len(carried)))
	defer clear()
	finish = r.startIncrementalPhase(logger, "warm_lookup")
	if err := r.warmLookupCache(frontier.pending); err != nil {
		r.clearLookupCache()
		outcome = "metadata_error"
		stats.Unresolved = len(frontier.pending)
		logger.Warn("resolver: Go package preparation failed", zap.Error(err))
		return
	}
	warmDuration = finish()
	defer r.clearLookupCache()
	repos, omittedRepos, omittedAdmissions := incrementalAdmissionSummary(frontier, r.nodeByID)
	logger.Info("resolver: incremental pending admissions",
		zap.Any("repositories", repos),
		zap.Int("repositories_omitted", omittedRepos),
		zap.Int("admissions_omitted", omittedAdmissions),
		zap.Int("outgoing_pending", frontier.outgoingPending),
		zap.Int("incoming_pending", len(frontier.pending)-frontier.outgoingPending))

	// Resolve every changed file from the preloaded frontier, flush once, then
	// read the incoming restub buckets afresh. The fresh read preserves the
	// old forward-before-reverse semantics without one query/transaction per
	// file. Phase durations include each leg's batched graph mutation.
	finish = r.startIncrementalPhase(logger, "resolve_outgoing")
	r.resolvePreparedFileEdgesLocked(frontier.paths, frontier.nodesByFile, frontier.outByNode, stats, frontier.detached...)
	outgoingDuration = finish(
		zap.Int("resolved", stats.Resolved), zap.Int("unresolved", stats.Unresolved), zap.Int("external", stats.External))
	if stats.WriteRefused {
		r.notePendingAttributionFilesLocked(frontier.paths)
		outcome = "write_refused"
		return
	}
	outgoingComplete = true
	beforeIncoming := *stats
	finish = r.startIncrementalPhase(logger, "resolve_incoming")
	r.resolveIncomingStubKeysLocked(frontier.incomingKeys(), frontier.declared, stats, frontier.detached...)
	incomingDuration = finish(
		zap.Int("resolved", stats.Resolved-beforeIncoming.Resolved),
		zap.Int("unresolved", stats.Unresolved-beforeIncoming.Unresolved),
		zap.Int("external", stats.External-beforeIncoming.External))
	if stats.WriteRefused {
		r.notePendingAttributionFilesLocked(frontier.paths)
		outcome = "write_refused"
		return
	}
	finish = r.startIncrementalPhase(logger, "attribution")
	r.prepareIncrementalAttributionCache(frontier)
	r.runFileAttributionPassesForFilesLocked(frontier, stats)
	r.clearIncrementalAttributionCache()
	attributionDuration = finish()
	if stats.WriteRefused {
		r.notePendingAttributionFilesLocked(frontier.paths)
		outcome = "write_refused"
		return
	}
	r.clearPendingAttributionFilesLocked(frontier.paths)
	if !stats.IncomingAdmissionRefused {
		r.restoreIncrementalTerminalStampsLocked(frontier.paths)
	}
	r.drainNonFrontierRetryWritesLocked(allowedRepo, allowedRepoint, &drainRefused)
	outcome = "complete"
}

// Keep one bounded summary per pass, never one log record per admitted edge.
const incrementalRepoLogLimit = 32

type incrementalRepoAdmission struct {
	Repo     string `json:"repo"`
	Outgoing int    `json:"outgoing"`
	Incoming int    `json:"incoming"`
}

// incrementalAdmissionSummary only inspects the already hydrated frontier and
// lookup cache. Missing provenance is reported explicitly, never hydrated with
// an extra store query just for logging. Counts are admissions, not unique
// edges: one edge may legitimately occur in both the outgoing and incoming legs.
func incrementalAdmissionSummary(frontier incrementalFileFrontier, sources map[string]*graph.Node) ([]incrementalRepoAdmission, int, int) {
	byRepo := make(map[string]*incrementalRepoAdmission)
	for i, edge := range frontier.pending {
		repo := "(unknown)"
		if edge != nil {
			if source := sources[edge.From]; source != nil && source.RepoPrefix != "" {
				repo = source.RepoPrefix
			}
		}
		counts := byRepo[repo]
		if counts == nil {
			counts = &incrementalRepoAdmission{Repo: repo}
			byRepo[repo] = counts
		}
		if i < frontier.outgoingPending {
			counts.Outgoing++
		} else {
			counts.Incoming++
		}
	}
	repos := make([]incrementalRepoAdmission, 0, len(byRepo))
	for _, counts := range byRepo {
		repos = append(repos, *counts)
	}
	sort.Slice(repos, func(i, j int) bool {
		left, right := repos[i].Outgoing+repos[i].Incoming, repos[j].Outgoing+repos[j].Incoming
		if left != right {
			return left > right
		}
		return repos[i].Repo < repos[j].Repo
	})
	omittedRepos, omittedAdmissions := 0, 0
	if len(repos) > incrementalRepoLogLimit {
		omittedRepos = len(repos) - incrementalRepoLogLimit
		for _, counts := range repos[incrementalRepoLogLimit:] {
			omittedAdmissions += counts.Outgoing + counts.Incoming
		}
		repos = repos[:incrementalRepoLogLimit]
	}
	return repos, omittedRepos, omittedAdmissions
}

// Publish the default separately from the setup-only override. Sampling the
// wait-lock phase precedes r.mu.Lock, so it must not inspect r.graph while
// SetGraph retargets it. Each phase captures one source for both endpoints.
func (r *Resolver) setDefaultWriteCounterSource(g graph.Store) {
	sample := store_sqlite.WriteMark
	if source, ok := g.(interface{ WriteMark() store_sqlite.VFSIOMark }); ok {
		sample = source.WriteMark
	}
	r.writeCounterDefault.Store(&sample)
}

// SetWriteCounterSource preserves the underlying store's WAL-position fallback
// when the resolver reads through a delta graph. Install before using the resolver.
func (r *Resolver) SetWriteCounterSource(sample func() store_sqlite.VFSIOMark) {
	r.writeCounters = sample
}

// writeCounterSampler returns the explicit source, else the published default,
// else the process-wide mark. Callers capture it once per interval so both
// endpoints read the same source.
func (r *Resolver) writeCounterSampler() func() store_sqlite.VFSIOMark {
	if r.writeCounters != nil {
		return r.writeCounters
	}
	if current := r.writeCounterDefault.Load(); current != nil {
		return *current
	}
	return store_sqlite.WriteMark
}

// passWriteFields are the write counters on "resolver: pass complete":
// bytes_written is every main-database and log byte written in the interval,
// wal_bytes the log share. rows counts node, edge and FTS statement rows;
// txns counts begun write transactions. They are process-interval activity,
// not costs owned exclusively by the pass.
type passWriteFields store_sqlite.VFSIOSplit

func (f passWriteFields) MarshalLogObject(enc zapcore.ObjectEncoder) error {
	d := store_sqlite.VFSIOSplit(f)
	enc.AddInt64("bytes_written", d.WriterMainWriteBytes+d.OtherMainWriteBytes+d.WALBytes())
	enc.AddInt64("wal_bytes", d.WALBytes())
	enc.AddInt64("rows", d.Rows.Total())
	enc.AddInt64("txns", d.Transactions)
	return nil
}

// A start event leaves the active operation visible even if it blocks or never
// returns. Durations use the monotonic component of time.Now, not wall-clock
// subtraction or sleeps.
func (r *Resolver) startIncrementalPhase(logger *zap.Logger, phase string) func(...zap.Field) time.Duration {
	started, faults := time.Now(), processMajorFaults()
	sample := r.writeCounterSampler()
	writes := sample()
	logger.Info("resolver: incremental phase starting", zap.String("phase", phase), zap.Int64("phase_wal_bytes", 0), zap.Int64("phase_main_bytes", 0), zap.Int64("phase_rows", 0), zap.Int64("phase_txns", 0), zap.Bool("phase_wal_bytes_reset", false))
	return func(fields ...zap.Field) time.Duration {
		elapsed := time.Since(started)
		fields = append(fields, zap.String("phase", phase), zap.Duration("elapsed", elapsed),
			zap.Int64("major_faults", processMajorFaults()-faults))
		d := sample().Since(writes)
		fields = append(fields, zap.Int64("phase_wal_bytes", d.WALBytes()), zap.Int64("phase_main_bytes", d.WriterMainWriteBytes+d.OtherMainWriteBytes), zap.Int64("phase_rows", d.Rows.Total()), zap.Int64("phase_txns", d.Transactions), zap.Bool("phase_wal_bytes_reset", d.WALReset))
		logger.Info("resolver: incremental phase complete", fields...)
		return elapsed
	}
}

// resolveFileLocked is the forward-pass core. Caller holds r.mu and
// has built the per-pass indexes.
func (r *Resolver) resolveFileLocked(filePath string, stats *ResolveStats) {
	r.resolveFileEdgesLocked(filePath, stats)
	if stats.WriteRefused {
		r.notePendingAttributionFilesLocked([]string{filePath})
		return
	}
	r.runFileAttributionPassesForFileLocked(filePath, stats)
	if stats.WriteRefused {
		r.notePendingAttributionFilesLocked([]string{filePath})
		return
	}
	r.clearPendingAttributionFilesLocked([]string{filePath})
}

// fileOutEdges returns every outgoing edge of every node defined in
// filePath — the scope a single-file attribution pass needs in place of
// a whole-graph EdgesByKind sweep. Builtin / external / bare-name
// attributions all act on edges whose source is inside the edited file,
// so this is the complete candidate set for those passes.
func (r *Resolver) fileOutEdges(filePath string) []*graph.Edge {
	nodes := r.incrementalFileNodes(filePath)
	var out []*graph.Edge
	if r.incrementalOutByNode != nil {
		for _, node := range nodes {
			if node != nil {
				out = append(out, r.incrementalOutByNode[node.ID]...)
			}
		}
		return out
	}
	ids := make([]string, 0, len(nodes))
	for _, node := range nodes {
		if node != nil {
			ids = append(ids, node.ID)
		}
	}
	byNode := graph.OutEdgesForNodes(r.graph, ids)
	for _, node := range nodes {
		if node != nil {
			out = append(out, byNode[node.ID]...)
		}
	}
	return out
}

// resolveFileEdgesLocked walks one file's outgoing unresolved edges and
// binds them, without the attribution tail — batch callers run the
// attribution passes once after the whole batch instead of once per
// file. Caller holds r.mu and has built the per-pass indexes.
func (r *Resolver) resolveFileEdgesLocked(filePath string, stats *ResolveStats, detached ...*graph.Edge) {
	nodesByFile := r.graph.GetFileNodesByPaths([]string{filePath})
	ids := make([]string, 0, len(nodesByFile[filePath]))
	for _, node := range nodesByFile[filePath] {
		if node != nil && node.ID != "" {
			ids = append(ids, node.ID)
		}
	}
	byNode := r.graph.GetOutEdgesByNodeIDs(ids)
	r.resolvePreparedFileEdgesLocked([]string{filePath}, nodesByFile, byNode, stats, detached...)
}

// resolvePreparedFileEdgesLocked resolves a preloaded multi-file frontier and
// persists every changed edge in one batched mutation. Caller holds r.mu and
// has built the per-pass indexes.
func (r *Resolver) resolvePreparedFileEdgesLocked(
	filePaths []string,
	nodesByFile map[string][]*graph.Node,
	outByNode map[string][]*graph.Edge,
	stats *ResolveStats,
	detached ...*graph.Edge,
) {
	legs := newAttributionLegs()
	r.applyLegs = legs
	attempted := 0
	defer func() {
		r.applyLegs = nil
		r.logger.Info("resolver: resolve legs", append(legs.fields(),
			zap.String("leg", "outgoing"), zap.Int("attempted", attempted))...)
	}()
	// Carried bindings (prior_bindings.go) ride this leg's single apply.
	reindexBatch, jobs := r.takeCarriedReindexes()
	pending, err := r.prepareGoPackageFileFrontier(filePaths, nodesByFile, outByNode)
	legs.lap("go_package_prepare")
	if err != nil {
		stats.Unresolved += pending
		r.logger.Warn("resolver: Go package preparation failed", zap.Error(err))
		r.applyIncrementalReindexesLocked(reindexBatch, jobs, stats)
		return
	}
	var coCalls []coReceiverCall
	resolveOne := func(edge *graph.Edge) {
		if edge == nil || !graph.IsUnresolvedTarget(edge.To) || r.incrementalSkipped(edge) {
			return
		}
		oldKind := edge.Kind
		attempted++
		stashed, former := graph.HasRestubProvenance(edge), len(graph.FormerTargets(edge)) > 0
		pre, oldTo, changed := r.resolveMergedEdge(edge, stats)
		if !changed {
			return
		}
		if c, ok := splitCoReceivers(&pre, edge); ok {
			coCalls = append(coCalls, c)
		}
		reindexBatch = append(reindexBatch, graph.EdgeReindex{Edge: edge, OldTo: oldTo, OldKind: oldKind})
		jobs = append(jobs, reindexJob{
			edge:       edge,
			oldTo:      oldTo,
			oldKind:    oldKind,
			newTo:      edge.To,
			kind:       edge.Kind,
			confidence: edge.Confidence,
			origin:     edge.Origin,

			restubRoundTrip: linkedByMemory(edge, stashed, former),
		})
	}
	pageEdges := append([]*graph.Edge(nil), detached...)
	for _, filePath := range filePaths {
		for _, node := range nodesByFile[filePath] {
			if node != nil {
				pageEdges = append(pageEdges, outByNode[node.ID]...)
			}
		}
	}
	r.prefetchImportEdges(pageEdges, outByNode)
	for _, filePath := range filePaths {
		for _, node := range nodesByFile[filePath] {
			if node == nil {
				continue
			}
			for _, edge := range outByNode[node.ID] {
				resolveOne(edge)
			}
		}
	}
	for _, edge := range detached {
		resolveOne(edge)
	}
	legs.lap("resolve_edges")
	r.applyIncrementalReindexesLocked(reindexBatch, jobs, stats)
	// Binding a reference moved the stored dataflow edges that started at its
	// placeholder. Move these copies too, or the attribution passes look for
	// rows that are gone.
	if !stats.WriteRefused {
		RepointPlaceholderSourcesInBatch(detached, reindexBatch)
	}
	r.resolveCoReceiverCallsLocked(coCalls, stats)
}

func (stats *ResolveStats) applyReindexesWithWindow(g graph.Store, batch []graph.EdgeReindex, maxWait time.Duration) bool {
	if maxWait <= 0 {
		dropped := graph.ApplyEdgeReindexes(g, batch)
		if len(dropped) == 0 {
			return true
		}
		stats.WriteRefused = true
		stats.DroppedFiles = append(stats.DroppedFiles, dropped...)
		return false
	}
	if reindexEdgesAppliedWithWindow(g, batch, maxWait) {
		return true
	}
	stats.WriteRefused = true
	for _, move := range batch {
		if move.Edge != nil && move.Edge.FilePath != "" {
			stats.DroppedFiles = append(stats.DroppedFiles, move.Edge.FilePath)
		}
	}
	return false
}

func (stats *ResolveStats) bindingWriteError() error {
	if len(stats.DroppedFiles) == 0 && !stats.WriteRefused {
		return nil
	}
	return fmt.Errorf("%w: binding write did not apply; %d caller edges need retry", ErrReindexWriteRefused, len(stats.DroppedFiles))
}

func (r *Resolver) applyIncrementalReindexesLocked(
	reindexBatch []graph.EdgeReindex,
	jobs []reindexJob,
	stats *ResolveStats,
) {
	r.applyReindexesLocked(reindexBatch, jobs, stats, true)
}

// applyReindexesLocked is applyIncrementalReindexesLocked; reconcile false
// leaves the dataflow edges keyed from the placeholder where they are.
func (r *Resolver) applyReindexesLocked(
	reindexBatch []graph.EdgeReindex,
	jobs []reindexJob,
	stats *ResolveStats,
	reconcile bool,
) {
	legs := r.applyLegs
	if len(reindexBatch) > 0 {
		jobs = withoutSharedRows(r.graph, jobs)
		namedCallsFirst(reindexBatch)
		applied := stats.applyReindexesWithWindow(r.graph, reindexBatch, r.passReindexMaxWait)
		legs.lap("reindex")
		recordRefusedRebindFiles := func() {
			if stats.RefusedRebindFiles == nil {
				stats.RefusedRebindFiles = make(map[string]struct{})
			}
			for _, rebind := range reindexBatch {
				if rebind.Edge == nil {
					continue
				}
				if file := r.edgeCallerFile(rebind.Edge); file != "" {
					stats.RefusedRebindFiles[file] = struct{}{}
				}
			}
		}
		if !applied {
			stats.WriteRefused = true
			recordRefusedRebindFiles()
			r.notePassWriteRefused()
			return
		}
		for _, job := range jobs {
			if len(r.priorParentBindings) == 0 {
				if job.parentRebind {
					stats.ReboundParentTypes = append(stats.ReboundParentTypes, job.edge.From)
				}
				continue
			}
			if job.edge == nil {
				continue
			}
			prior, observed := r.priorParentBindings[job.edge.From]
			_, own := stats.ownFiles[prior.File]
			if observed && own && job.edge.FilePath == prior.File {
				if target, ok := concreteParentTarget(job.edge); ok {
					if stats.boundParentTargets == nil {
						stats.boundParentTargets = make(map[string]map[ParentTarget]struct{})
					}
					if stats.boundParentTargets[job.edge.From] == nil {
						stats.boundParentTargets[job.edge.From] = make(map[ParentTarget]struct{})
					}
					stats.boundParentTargets[job.edge.From][target] = struct{}{}
				}
			} else if job.parentRebind {
				stats.ReboundParentTypes = append(stats.ReboundParentTypes, job.edge.From)
			}
		}
		r.noteImportEdgeReindexes(reindexBatch)
		// nil index: incremental batches are file-sized, direct probes
		// stay under the single-save latency budget.
		if !reconcile {
			// Nothing to move.
		} else if _, ok := reconcilePlaceholderSourcesWithWindow(r.graph, nil, reindexBatch, r.passReindexMaxWait); !ok {
			r.placeholderSrcIdx.retainRepoints(repointsFromReindexes(reindexBatch, r.inMemoryRepoForEdge))
			stats.WriteRefused = true
			recordRefusedRebindFiles()
			r.notePassWriteRefused()
		}
		for _, ri := range reindexBatch {
			r.noteRetargetedCall(ri.Edge)
		}
		legs.lap("placeholder_reconcile")
	}
	// Cross-package name-match guard — same contract as in ResolveAll.
	if len(jobs) == 0 {
		return
	}
	// The guard reads the closure only for these jobs' caller files; build
	// just their entries (identical to the whole-graph build's).
	callerFiles := make([]string, 0, len(jobs))
	for i := range jobs {
		if file := r.edgeCallerFile(jobs[i].edge); file != "" {
			callerFiles = append(callerFiles, file)
		}
	}
	closure := r.buildImportClosureForCallerFiles(callerFiles)
	legs.lap("import_closure")
	defer legs.lap("cross_package_guard")
	if len(closure) > 0 {
		if guarded := r.guardCrossPackageCallEdges(jobs, closure); guarded > 0 {
			if stats.Resolved >= guarded {
				stats.Resolved -= guarded
			} else {
				stats.Resolved = 0
			}
			stats.Unresolved += guarded
		}
	}
}

// runFileAttributionPassesLocked re-runs the attribution passes that
// ResolveAll runs. The per-file resolve paths handle incremental
// updates — a re-parse of one file emits fresh `unresolved::<name>`
// edges that haven't been seen by these passes yet, so without
// re-running them the incremental graph diverges from a cold re-index
// (caught by TestIncrementalReindex_ConvergesToFullIndex). Each pass is
// idempotent on already-rewritten edges (the `unresolved::` prefix
// check makes a second sweep a no-op). Caller holds r.mu.
func (r *Resolver) runFileAttributionPassesLocked() {
	// Announce each sub-pass up front: several run 30-90s on a large cold
	// graph, and the retrospective breakdown below only lands after ALL passes —
	// until then the log was silent for the whole sweep.
	sub := func(pass string) {
		r.logger.Info("resolver: attribution sub-pass starting", zap.String("pass", pass))
	}
	t0 := time.Now()
	sub("rebind_go_method_receivers")
	r.rebindGoMethodReceivers()
	if r.writeRefused() {
		return
	}
	t1 := time.Now()
	sub("bind_bare_name_scope_refs")
	r.bindBareNameScopeRefs()
	if r.writeRefused() {
		return
	}
	t2 := time.Now()
	sub("shared_dataflow_generic_census")
	census, censusStats := r.buildPostBareAttributionCensus(defaultAttributionCensusLimits)
	censusDone := time.Now()
	censusUsed := census != nil
	if census != nil {
		defer census.close()
	}
	r.logger.Info("resolver: shared attribution census",
		zap.Bool("used", censusUsed),
		zap.String("fallback_reason", censusStats.fallbackReason),
		zap.Int("rows_scanned", censusStats.rowsScanned),
		zap.Int("dataflow_candidates", censusStats.dataflowCandidates),
		zap.Int("generic_candidates", censusStats.genericCandidates),
		zap.Int64("retained_bytes_estimate", censusStats.retainedBytes),
		zap.Int("candidate_cap", defaultAttributionCensusLimits.maxCandidates),
		zap.Int64("retained_bytes_cap", defaultAttributionCensusLimits.maxRetainedBytes),
		zap.Duration("elapsed", censusDone.Sub(t2)))
	sub("bind_dataflow_callee_refs")
	if census != nil {
		r.bindDataflowCalleeRefsFromCensus(census)
		// The callee index and dataflow identities are the largest retained
		// census state. Drop both before generic-owner indexing starts.
		census.releaseDataflow()
	} else {
		r.bindDataflowCalleeRefs()
	}
	if r.writeRefused() {
		return
	}
	t3 := time.Now()
	sub("bind_generic_param_refs")
	if census != nil {
		r.bindGenericParamRefsFromCensus(census)
		census.releaseGeneric()
	} else {
		r.bindGenericParamRefs()
	}
	if r.writeRefused() {
		return
	}
	t4 := time.Now()
	sub("attribute_go_builtins")
	r.attributeGoBuiltins()
	if r.writeRefused() {
		return
	}
	t5 := time.Now()
	sub("attribute_go_external_calls")
	r.attributeGoExternalCalls()
	if r.writeRefused() {
		return
	}
	t6 := time.Now()
	// Last, so refs the passes above just bound to a partial fragment are
	// folded onto the canonical node in the same sweep.
	sub("merge_csharp_partial_types")
	r.mergeCSharpPartialTypes()
	t7 := time.Now()
	// Diagnostic sub-phase breakdown of the whole-graph attribution sweep,
	// mirroring the framework-synthesizer per-pass timing — go_attribution
	// was previously one opaque duration in "resolver: pass complete", so a
	// future single-pass regression here had no per-pass breadcrumb.
	r.logger.Info("resolver: attribution sub-passes",
		zap.Duration("rebind_go_method_receivers", t1.Sub(t0)),
		zap.Duration("bind_bare_name_scope_refs", t2.Sub(t1)),
		zap.Duration("shared_dataflow_generic_census", censusDone.Sub(t2)),
		zap.Bool("shared_dataflow_generic_census_used", censusUsed),
		zap.Duration("bind_dataflow_callee_refs", t3.Sub(censusDone)),
		zap.Duration("bind_generic_param_refs", t4.Sub(t3)),
		zap.Duration("attribute_go_builtins", t5.Sub(t4)),
		zap.Duration("attribute_go_external_calls", t6.Sub(t5)),
		zap.Duration("merge_csharp_partial_types", t7.Sub(t6)))
}

// runFileAttributionPassesForFileLocked is the single-file equivalent of
// runFileAttributionPassesLocked. Builtin / external-call / bare-name
// attribution only ever rewrite edges originating in the edited file, so
// they run over that file's outgoing edges instead of sweeping the whole
// graph once per save — the dominant per-edit resolver cost on a large
// graph. The two passes that genuinely need cross-file context (method-
// receiver rebind reads the package's type index; generic-param binding)
// stay whole-graph; both are already batched and cheap. The pass ORDER
// matches runFileAttributionPassesLocked: bare-name binding runs before
// builtin attribution so a local named `len` shadows the builtin.
func (r *Resolver) runFileAttributionPassesForFileLocked(filePath string, stats *ResolveStats) {
	r.rebindGoMethodReceiversForFile(filePath)
	if r.writeRefused() {
		return
	}
	r.bindBareNameScopeRefsForFile(filePath)
	if r.writeRefused() {
		return
	}
	r.bindDataflowCalleeRefsForFile(filePath)
	if r.writeRefused() {
		return
	}
	r.bindGenericParamRefsForFile(filePath)
	if r.writeRefused() {
		return
	}
	r.attributeGoBuiltinsForFile(filePath)
	if r.writeRefused() {
		return
	}
	r.attributeGoExternalCallsForFile(filePath)
	if r.writeRefused() {
		return
	}
	nodesByFile := map[string][]*graph.Node{filePath: r.incrementalFileNodes(filePath)}
	stats.recordPartialMerge(r.mergeCSharpPartialTypesForFiles(nodesByFile))
	if r.writeRefused() {
		return
	}
	r.attributeNonGoModuleImportsForFiles(nodesByFile)
}

// ResolveIncomingForFile is the reverse of ResolveFile: instead of
// resolving the file's own OUTGOING references, it binds pending
// `unresolved::<Name>` edges in OTHER files that reference a symbol
// (re)defined in this file. After a definition is added or re-indexed,
// callers elsewhere still point at an unresolved stub — either one
// emitted at their own extraction time, or one restubIncomingRefs
// re-created when this file's prior concrete node was evicted. This
// rebinds them, scoped to this file's symbol names, so it costs
// O(references to those names), not a whole-graph ResolveAll. It uses
// the same reachability / import gates as ResolveFile (via resolveEdge),
// so an ambiguous name binds no differently and unsafe matches stay
// pending for the periodic ResolveAll.
func (r *Resolver) ResolveIncomingForFile(filePath string) *ResolveStats {
	stats := &ResolveStats{pageIncoming: true}
	r.resolveIncomingForFile(filePath, stats)
	files := []string{filePath}
	r.finishIncomingLeg(stats, files, func() RetryTakeOpts { return r.retryOptsForFilesLocked(files) }, nil, 0)
	return stats
}

func (r *Resolver) resolveIncomingForFile(filePath string, stats *ResolveStats) {
	r.mu.Lock()
	defer r.mu.Unlock()
	retryOpts := r.retryOptsForFilesLocked([]string{filePath})
	allowedRepo := r.allowedRepoFuncForOptsLocked(retryOpts)
	allowedRepoint := r.allowedRepointFuncForOptsLocked(retryOpts, allowedRepo)
	var drainRefused bool
	bridge := r.beginRetryBridgeLocked(retryOpts, func() bool { return stats.WriteRefused || drainRefused })
	defer bridge.finish()
	defer r.trackPassWriteRefused(&stats.WriteRefused)()
	r.refreshGoModules()
	r.scopedCSharpVisibilityInvalidate([]string{filePath})
	matchStub := r.declaredStubNamesForFilesLocked([]string{filePath})
	if !r.flushFrontierRetryWritesLocked([]string{filePath}, matchStub, allowedRepo) {
		return
	}

	clear := r.buildPassIndexes()
	defer clear()

	r.resolveIncomingLocked(filePath, stats)
	if !stats.WriteRefused {
		r.drainNonFrontierRetryWritesLocked(allowedRepo, allowedRepoint, &drainRefused)
	}
}

// ResolveIncomingForNames rebinds the pending references parked under the
// given symbol names' unresolved stubs, probing the bare and the
// `<repoPrefix>::` multi-repo stub forms for every supplied prefix. The
// receipt-exact eviction path records the names whose definitions were
// removed; their pending references live OUTSIDE any file frontier (the
// definition's file no longer declares the name, so a file-scoped incoming
// pass never enumerates its stub) and were previously retried only by the
// whole-graph fallback the exact receipt now avoids. The gates are unchanged:
// resolveEdge refuses ambiguity identically here, so a name whose surviving
// candidates are still ambiguous binds no differently and stays pending.
func (r *Resolver) ResolveIncomingForNames(names, repoPrefixes []string) *ResolveStats {
	stats := &ResolveStats{pageIncoming: true}
	if len(names) == 0 {
		return stats
	}
	r.resolveIncomingForNames(names, repoPrefixes, stats)
	r.finishIncomingLeg(stats, nil, func() RetryTakeOpts { return r.retryOptsForNamesLocked(repoPrefixes) }, nil, 0)
	return stats
}

func (r *Resolver) resolveIncomingForNames(names, repoPrefixes []string, stats *ResolveStats) {
	r.mu.Lock()
	defer r.mu.Unlock()
	retryOpts := r.retryOptsForNamesLocked(repoPrefixes)
	allowedRepo := r.allowedRepoFuncForOptsLocked(retryOpts)
	allowedRepoint := r.allowedRepointFuncForOptsLocked(retryOpts, allowedRepo)
	var drainRefused bool
	bridge := r.beginRetryBridgeLocked(retryOpts, func() bool { return stats.WriteRefused || drainRefused })
	defer bridge.finish()
	defer r.trackPassWriteRefused(&stats.WriteRefused)()
	stats.boundKnown = r.nothingLeftBehindLocked()
	r.refreshGoModules()
	var matchStub func(string) bool
	if r.placeholderSrcIdx.hasDeferred() || r.hasPendingGuardReverts() {
		nameSet := make(map[string]struct{}, len(names))
		for _, n := range names {
			if n != "" {
				nameSet[n] = struct{}{}
			}
		}
		if len(nameSet) > 0 {
			matchStub = func(sym string) bool {
				_, ok := nameSet[sym]
				return ok
			}
		}
	}
	if !r.flushFrontierRetryWritesLocked(nil, matchStub, allowedRepo) {
		return
	}

	seen := make(map[string]struct{}, len(names))
	var stubKeys []string
	appendKeys := func(keys []string) {
		for _, key := range keys {
			if _, duplicate := seen[key]; duplicate {
				continue
			}
			seen[key] = struct{}{}
			stubKeys = append(stubKeys, key)
		}
	}
	for _, name := range names {
		if name == "" {
			continue
		}
		appendKeys(graph.UnresolvedNameCandidateIDsForName(name, ""))
		for _, prefix := range repoPrefixes {
			if prefix != "" {
				appendKeys(graph.UnresolvedNameCandidateIDsForName(name, prefix))
			}
		}
	}
	if len(stubKeys) == 0 {
		r.drainNonFrontierRetryWritesLocked(allowedRepo, allowedRepoint, &drainRefused)
		return
	}
	// Probe the pending buckets before paying for the pass indexes: the
	// receipt consumers call this on every apply, and the common case is
	// that no edge is parked under any requested name. buildPassIndexes is
	// graph-wide (it scales with the store, not with the request), so a
	// no-work call must cost one bounded read instead. The probe's
	// materialized read is retained and handed to the resolution helper:
	// it is exactly the batch that helper needs, and re-reading it doubled
	// the hit path's store time and allocations at scale.
	// The probe's read is the same admission the resolution helper below then
	// writes back from, so it carries the same bound and the same whole-batch
	// refusal (graph.AdmitIncomingRowsBounded).
	inByStub, _ := r.admitWaitingLocked("names_probe", stubKeys, nil, stats)
	var pending []*graph.Edge
	for _, edges := range inByStub {
		for _, edge := range edges {
			if edge != nil && graph.IsUnresolvedTarget(edge.To) {
				pending = append(pending, edge)
			}
		}
	}
	if len(pending) == 0 {
		r.drainNonFrontierRetryWritesLocked(allowedRepo, allowedRepoint, &drainRefused)
		return
	}
	// The pass indexes for exactly these references (their repositories and
	// caller files), not graph-wide ones: the whole-graph build scales with
	// the store and cost tens of seconds per renamed declaration on a large
	// one.
	clear := r.buildPassIndexesForPending(pending)
	defer clear()
	if len(repoPrefixes) > 0 {
		r.incomingRepos = make(map[string]struct{}, len(repoPrefixes))
		for _, prefix := range repoPrefixes {
			r.incomingRepos[prefix] = struct{}{}
		}
		defer func() { r.incomingRepos = nil }()
	}
	r.resolveIncomingStubEdgesLocked(stubKeys, inByStub, stats)
	if !stats.WriteRefused {
		r.drainNonFrontierRetryWritesLocked(allowedRepo, allowedRepoint, &drainRefused)
	}
}

// nothingLeftBehindLocked reports that no earlier pass left a write behind. A
// pass finishes those of its repository, whatever file they belong to.
func (r *Resolver) nothingLeftBehindLocked() bool {
	return !r.placeholderSrcIdx.hasDeferred() && !r.hasPendingGuardReverts()
}

// noteBound records the file of a waiting reference that the pass bound. One
// bound to something in the pass's own files is found from there.
func (stats *ResolveStats) noteBound(edge *graph.Edge) {
	target, _, _ := strings.Cut(edge.To, "::")
	if _, own := stats.ownFiles[target]; own || graph.IsUnresolvedTarget(edge.To) {
		return
	}
	if edge.FilePath == "" {
		stats.boundKnown = false
		return
	}
	if stats.boundFiles == nil {
		stats.boundFiles = make(map[string]struct{})
	}
	stats.boundFiles[edge.FilePath] = struct{}{}
}

// BoundFiles lists, sorted, the files of the waiting references that
// ResolveFilesAndIncoming or ResolveIncomingForNames bound, except to something
// in the files that the pass resolved. Every edge the pass gave another end, the
// reference itself and the dataflow edges that hung at its placeholder, is then
// sited in a listed file or in a resolved one, or ends at a node of a resolved
// one. complete is false when that may not hold: a write was refused, the pass
// finished the writes of an earlier one, or a reference has no file.
func (stats *ResolveStats) BoundFiles() (files []string, complete bool) {
	if stats == nil || !stats.boundKnown || stats.WriteRefused || len(stats.DroppedFiles) > 0 {
		return nil, false
	}
	return slices.Sorted(maps.Keys(stats.boundFiles)), true
}

// resolveIncomingLocked is the core of the reverse pass. Caller holds
// r.mu and has built the per-pass indexes. For each distinct
// referenceable symbol name defined in filePath it looks up the pending
// edges parked under that name's unresolved-stub id — GetInEdges keyed
// by the `unresolved::<Name>` target, so no new index is needed: the
// stub id IS the in-edge bucket key — and runs the normal per-edge
// resolution against them. Both the bare and the `<repoPrefix>::`
// multi-repo stub forms are probed.
func (r *Resolver) resolveIncomingLocked(filePath string, stats *ResolveStats) {
	defNodes := r.graph.GetFileNodes(filePath)
	if len(defNodes) == 0 {
		return
	}
	seen := make(map[string]struct{}, len(defNodes))
	var stubKeys []string
	for _, n := range defNodes {
		if n == nil || n.Name == "" || !graph.IsReferenceableSymbol(n.Kind) {
			continue
		}
		if _, dup := seen[n.Name]; dup {
			continue
		}
		seen[n.Name] = struct{}{}
		stubKeys = append(stubKeys, graph.UnresolvedNameCandidateIDs(n)...)
	}
	if len(stubKeys) == 0 {
		return
	}

	r.resolveIncomingStubKeysLocked(stubKeys, nil, stats)
}

// resolveIncomingStubKeysLocked binds a deduped unresolved-target frontier in
// one incoming-edge read and one batched mutation. detached are the copies of
// dataflow edges the pass still reads after this leg. Caller holds r.mu.
func (r *Resolver) resolveIncomingStubKeysLocked(stubKeys []string, declared []newDeclaration, stats *ResolveStats, detached ...*graph.Edge) {
	if len(stubKeys) == 0 {
		return
	}
	// This read is the reverse leg's write amplification: every row it admits
	// is an edge resolveIncomingStubEdgesLocked may rebind and reindex. It is
	// charged against the shared incoming-source ceiling — the same constant the
	// preparation leg charged, against a budget of its own — and refuses whole, so a
	// corpus-wide fan-out on a common name cannot become a corpus-wide write.
	inByStub, refused := r.admitWaitingLocked("resolve", stubKeys, declared, stats)
	if refused && len(inByStub) == 0 {
		return
	}
	r.resolveIncomingStubEdgesLocked(stubKeys, inByStub, stats, detached...)
}

// SetCarryOverFiles names the files of the next pass whose references the
// incoming leg leaves as the outgoing leg did when they are on the skip list:
// files read again with the bytes they were indexed with, whose open
// references nothing in the file itself can have changed. nil clears it.
func (r *Resolver) SetCarryOverFiles(paths []string) {
	r.carryOverFiles = nil
	if len(paths) == 0 {
		return
	}
	r.carryOverFiles = make(map[string]struct{}, len(paths))
	for _, path := range paths {
		r.carryOverFiles[path] = struct{}{}
	}
}

// carryOverChangedKeys returns the stub keys whose declarations the pass's
// files changed, added or removed, against the prior declaration surfaces, or
// nil when no carry-over file is named or the pass's files are not known. A
// carry-over file has its indexed bytes, so its declarations count as
// unchanged (their digests can still differ by metadata a pass adds); another
// file without prior evidence counts every key it declares, and a file with
// evidence outside the pass (deleted) every key it declared.
func (r *Resolver) carryOverChangedKeys() map[string]struct{} {
	if len(r.carryOverFiles) == 0 || len(r.incomingFiles) == 0 || r.graph == nil {
		return nil
	}
	nodesByFile := r.graph.GetFileNodesByPaths(r.incomingFiles)
	changed := make(map[string]struct{})
	read := make(map[string]struct{}, len(r.incomingFiles))
	for _, path := range r.incomingFiles {
		read[path] = struct{}{}
		if _, same := r.carryOverFiles[path]; same {
			continue
		}
		current := DeclarationSurfaceOf(nodesByFile[path])
		prior, known := r.priorDeclarations[path]
		if !known {
			for key := range current {
				changed[key] = struct{}{}
			}
			continue
		}
		for key, digest := range current {
			if before, had := prior[key]; !had || before != digest {
				changed[key] = struct{}{}
			}
		}
		for key := range prior {
			if _, still := current[key]; !still {
				changed[key] = struct{}{}
			}
		}
	}
	for path, prior := range r.priorDeclarations {
		if _, ok := read[path]; !ok {
			for key := range prior {
				changed[key] = struct{}{}
			}
		}
	}
	return changed
}

// resolveIncomingStubEdgesLocked is resolveIncomingStubKeysLocked over a
// caller-supplied incoming-edge batch, for callers that already materialized
// the frontier (the names-pass probe). Caller holds r.mu.
func (r *Resolver) resolveIncomingStubEdgesLocked(stubKeys []string, inByStub map[string][]*graph.Edge, stats *ResolveStats, detached ...*graph.Edge) {
	if len(stubKeys) == 0 {
		return
	}
	legs := newAttributionLegs()
	prevLegs := r.applyLegs
	r.applyLegs = legs
	attempted := 0
	defer func() {
		r.applyLegs = prevLegs
		r.logger.Info("resolver: resolve legs", append(legs.fields(),
			zap.String("leg", "incoming"), zap.Int("keys", len(stubKeys)), zap.Int("attempted", attempted))...)
	}()
	// A carried key's parked references were last attempted against the same
	// candidates; only the restubbed ones are re-attempted (and prepared).
	inByStub = r.incomingCarried.filter(stubKeys, inByStub)
	pending, err := r.prepareGoPackageIncomingFrontier(stubKeys, inByStub)
	legs.lap("go_package_prepare")
	if err != nil {
		stats.Unresolved += pending
		r.logger.Warn("resolver: Go package preparation failed", zap.Error(err))
		return
	}
	var reindexBatch []graph.EdgeReindex
	var jobs []reindexJob
	var coCalls []coReceiverCall
	var incoming []*graph.Edge
	for _, key := range stubKeys {
		incoming = append(incoming, inByStub[key]...)
	}
	r.prefetchImportEdges(incoming, nil)
	attempt := func(key string, edge *graph.Edge, calls *calleeIndex) {
		oldKind := edge.Kind
		attempted++
		stashed, prevTo := restubStash(edge)
		former := len(graph.FormerTargets(edge)) > 0
		pre, oldTo, changed := r.resolveMergedEdge(edge, stats)
		if calls != nil {
			open := bindDataflowCalleeEdge(edge, calls)
			if open == "" && stashed {
				open = rebindSharedLineArgument(edge, prevTo, calls)
			}
			if open != "" {
				oldTo, changed = open, true
				stats.Unresolved--
				stats.Resolved++
			}
		}
		followed := linkedByMemory(edge, stashed, former)
		// Restore the provenance the restub stashed when the stub rebound
		// to the same target it had before the re-parse.
		restored := graph.RestoreRestubProvenance(edge)
		if stashed && edge.To != prevTo && stats.changedKeys != nil {
			stats.changedKeys[key] = struct{}{}
		}
		switch {
		case changed:
			stats.noteBound(edge)
			if c, ok := splitCoReceivers(&pre, edge); ok {
				coCalls = append(coCalls, c)
			}
			roundTrip := stashed && prevTo != "" && prevTo == edge.To
			// A binding to the module's file, or to a name outside the
			// graph, says nothing about the declaration it waits for.
			declaration := !graph.IsUnresolvedTarget(edge.To) && !graph.IsStub(edge.To) && strings.Contains(edge.To, "::")
			if !roundTrip && declaration && edge.FilePath != "" {
				if stats.ReboundFiles == nil {
					stats.ReboundFiles = make(map[string]struct{})
				}
				stats.ReboundFiles[edge.FilePath] = struct{}{}
			}
			reindexBatch = append(reindexBatch, graph.EdgeReindex{Edge: edge, OldTo: oldTo, OldKind: oldKind})
			jobs = append(jobs, reindexJob{
				edge:       edge,
				oldTo:      oldTo,
				oldKind:    oldKind,
				newTo:      edge.To,
				kind:       edge.Kind,
				confidence: edge.Confidence,
				origin:     edge.Origin,
				// The re-parse parked this reference and it bound back to
				// the very target it held: the binding, its caller's file
				// and the target's file are the ones the whole index
				// already judged, so the guard must not judge it again
				// on the restub's bare-name placeholder — a whole index
				// never sees that placeholder (it resolves the
				// extractor's own, often import-pinned, target).
				restubRoundTrip: roundTrip || followed,
				parentRebind:    !roundTrip && concreteParentBinding(edge),
			})
		case restored:
			// Persist an in-place provenance restore even when To is unchanged.
			reindexBatch = append(reindexBatch, graph.EdgeReindex{Edge: edge, OldTo: edge.To})
		case stashed:
			// The reference stays unresolved. RestoreRestubProvenance
			// dropped the transient stash keys in place; persist that, or
			// the row keeps restub bookkeeping a whole index never writes.
			// Only the stash keys are persisted: an unresolved edge keeps
			// the provenance the restub cleared.
			reindexBatch = append(reindexBatch, graph.EdgeReindex{Edge: edge, OldTo: edge.To})
		}
	}
	type argument struct {
		key  string
		edge *graph.Edge
	}
	var arguments []argument
	changedKeys := r.carryOverChangedKeys()
	for _, key := range stubKeys {
		for _, edge := range inByStub[key] {
			if edge == nil || !graph.IsUnresolvedTarget(edge.To) {
				continue
			}
			// The outgoing leg of this pass kept a reference of one of its own
			// files open as a carry-over: open before the save, with the same
			// shape and no name declared anew. The incoming leg leaves it so as
			// well when nothing in the pass changed a declaration of its name.
			// Its file's imports may be bound only by that leg, after the
			// reachability this leg reads was taken, so a name-only pick here
			// could see one candidate where a fresh index sees several.
			if _, own := r.carryOverFiles[edge.FilePath]; own && changedKeys != nil && r.incrementalSkipped(edge) {
				if _, changed := changedKeys[key]; !changed {
					continue
				}
			}
			if isMethodArgument(edge) {
				arguments = append(arguments, argument{key, edge})
				continue
			}
			attempt(key, edge, nil)
		}
	}
	legs.lap("resolve_edges")
	reindexBatch = r.linkOpenRustPathCalls(incoming, reindexBatch, stats)
	legs.lap("rust_path_calls")
	r.applyIncrementalReindexesLocked(reindexBatch, jobs, stats)
	if len(arguments) > 0 && !stats.WriteRefused {
		// They wait under the name of their call, and go where it goes once
		// the guard has judged it.
		calls := newCalleeIndex()
		for _, edge := range incoming {
			if edge != nil && (edge.Kind == graph.EdgeCalls || edge.Kind == graph.EdgeReferences) {
				calls.indexCallSite(edge)
			}
		}
		bound := len(reindexBatch)
		for _, arg := range arguments {
			attempt(arg.key, arg.edge, calls)
		}
		r.applyIncrementalReindexesLocked(reindexBatch[bound:], nil, stats)
	}
	// The outgoing leg leaves a reference that was unresolved before the save
	// to this one. Move the copies that start at its placeholder here too.
	if !stats.WriteRefused {
		RepointPlaceholderSourcesInBatch(detached, reindexBatch)
	}
	r.resolveCoReceiverCallsLocked(coCalls, stats)
}

// reindexJob captures the resolved state for an edge whose target
// changed during a parallel resolution pass.
//
// Workers operate on shallow clones of each edge (cloneEdgeForResolve
// below) so mutating helpers can write to the clone freely without
// racing with: (a) other workers reading neighbouring edges' fields
// during bucket maintenance, or (b) the serial post-pass that reads
// each edge's To via keyOf. Once the worker phase completes, the
// resolved fields (To, Kind, CrossRepo, Confidence, Origin, Meta) are
// copied onto the real edge and graph.ReindexEdge is called — both
// serially.
//
// Kind is propagated because resolveEdge may promote it after
// resolution (e.g. `*.foo` with EdgeReads that lands on a method gets
// promoted to EdgeReferences so get_callers / find_usages surface the
// method-value reference).
type reindexJob struct {
	edge          *graph.Edge
	preResolution persistedEdgeSnapshot
	oldTo         string
	oldKind       graph.EdgeKind
	newTo         string
	kind          graph.EdgeKind
	crossRepo     bool
	confidence    float64
	origin        string
	tier          string
	meta          map[string]any
	// moduleLabel carries the label a cross-repository Go module binding
	// sets (bindGoModuleEdge), which the other provenance fields don't.
	moduleLabel    string
	hasModuleLabel bool
	// restubRoundTrip marks an incoming-leg job whose parked reference
	// bound back to the target it held before the re-parse; the
	// cross-package guard leaves it alone (guardCrossPackageCallEdges).
	restubRoundTrip bool
	parentRebind    bool
}

// restubPrevToKey is the edge Meta key graph.StashRestubProvenance records
// the pre-restub target under.
const restubPrevToKey = "restub_prev_to"

// restubStash reports whether e carries the restub stash and, if so, the
// target it held before the re-parse parked it.
func restubStash(e *graph.Edge) (bool, string) {
	if !graph.HasRestubProvenance(e) {
		return false, ""
	}
	prev, _ := e.Meta[restubPrevToKey].(string)
	return true, prev
}

// resolverClonePool recycles the *graph.Edge shells handed out by
// cloneEdgeForResolve. The clone is per-iteration garbage in the
// ResolveAll worker — Get / Put across the inner loop turns the per-
// edge alloc into pool churn. Profile #4 (post lineBytesUpTo) showed
// cloneEdgeForResolve still pulling its share of the resolver's flat
// CPU; pooling removes it. The cloned Edge's Meta map is intentionally
// NOT pooled — when a resolution succeeds, the map travels onto the
// real edge via reindexJob.meta and is owned there afterwards.
var resolverClonePool = sync.Pool{
	New: func() any { return &graph.Edge{} },
}

// cloneEdgeForResolve returns a deep-enough copy of e for safe
// worker-local mutation by resolveEdge: every scalar / string field
// is value-copied; Meta is duplicated when present so a helper
// writing `clone.Meta["resolution"] = ...` doesn't mutate a map
// shared with the original (and therefore with other goroutines
// inspecting that map). Meta is the only reference-typed field on
// Edge that resolveEdge may write to today; any future Edge field
// of map / slice type will need handling here too.
//
// The returned *Edge must be released with releaseResolverClone once
// the worker is done with it (after any reindexJob has captured the
// Meta pointer). Forgetting to release just means the clone falls
// back to GC, not a leak.
func cloneEdgeForResolve(e *graph.Edge) *graph.Edge {
	clone := resolverClonePool.Get().(*graph.Edge)
	*clone = *e
	if clone.Meta != nil {
		dup := make(map[string]any, len(clone.Meta))
		for k, v := range clone.Meta {
			dup[k] = v
		}
		clone.Meta = dup
	}
	return clone
}

// releaseResolverClone returns a clone produced by cloneEdgeForResolve
// to the pool. Safe to call after the worker has copied any needed
// fields (To, Kind, Origin, Meta, …) into a reindexJob — the job
// retains its own references to those values, and the Edge shell is
// no longer needed. Zeroing prevents the next Get from seeing stale
// pointer fields the GC would otherwise be unable to reclaim.
func releaseResolverClone(clone *graph.Edge) {
	if clone == nil {
		return
	}
	*clone = graph.Edge{}
	resolverClonePool.Put(clone)
}

// resolveEdge mutates e.To in place and returns the prior value
// when a resolution actually happened (i.e. e.To != oldTo). The
// caller decides whether to call graph.ReindexEdge immediately
// (single-threaded ResolveFile) or to defer the reindex (parallel
// ResolveAll). When nothing changed the returned bool is false.
// resolutionExempt reports whether the resolver must never bind this edge
// independently, on ANY path — the heuristic cascade, the inline LSP
// hot-path, the deferred bulk LSP batch, and the cross-repository pass all
// consult it. A tests edge is DERIVED: the test-linkage pass clones a test
// caller's calls edges, meta-free. Re-running the bind WITHOUT the
// original's receiver evidence bypasses every receiver-gated guard (a
// List<int> site's clone bound a `this List<string>` extension the guarded
// calls edge itself refuses). The tests layer follows its calls edge; the
// resolver never binds it.
func resolutionExempt(e *graph.Edge) bool {
	return e != nil && (e.Kind == graph.EdgeTests || (e.Kind == graph.EdgeCalls && e.Meta != nil && e.Meta["via"] == storeFactoryVia))
}

func (r *Resolver) resolveEdge(e *graph.Edge, stats *ResolveStats) (oldTo string, changed bool) {
	oldTo = e.To
	// A link parked while another repository is replaced points out of this
	// one; the cross-repository pass puts it back or names it again.
	replaced, byName := graph.ReplacedTarget(e)
	if replaced != "" && e.To != byName || resolutionExempt(e) {
		if stats != nil && graph.IsUnresolvedTarget(e.To) {
			stats.Unresolved++
		}
		return oldTo, false
	}
	if replaced != "" {
		defer func() {
			if changed && !graph.IsUnresolvedTarget(e.To) {
				graph.ClearReplacedTarget(e)
			}
		}()
	}
	// Resolution processes the edge now, whichever path binds it or leaves
	// it unresolved: it no longer waits as a parked reference.
	graph.ClearParkedPrevTo(e)
	// A reference parked off a re-export keeps the re-export's stamps while
	// it waits (graph.PyReexportWaits), so a save that puts the re-export
	// back finds it (#3062). A bind through re-exports stamps its own; a bind
	// to a definition any other way drops them.
	if via, ok := e.Meta[graph.PyReexportViaMeta].(string); ok && graph.IsUnresolvedTarget(e.To) {
		stub := e.Meta[graph.PyReexportStubMeta]
		delete(e.Meta, graph.PyReexportViaMeta)
		delete(e.Meta, graph.PyReexportStubMeta)
		defer func() {
			if !graph.PyReexportWaits(e.To) {
				return
			}
			if e.Meta == nil {
				e.Meta = make(map[string]any, 2)
			}
			e.Meta[graph.PyReexportViaMeta] = via
			if stub != nil {
				e.Meta[graph.PyReexportStubMeta] = stub
			}
		}()
	}
	var priorBinding, priorModule string
	if e.Meta != nil {
		if v, ok := e.Meta[graph.JSPendingBindingMeta]; ok {
			priorBinding, _ = v.(string)
			delete(e.Meta, graph.JSPendingBindingMeta)
		}
		priorModule, _ = e.Meta[graph.JSBindingModuleMeta].(string)
		if e.Meta[graph.JSImportSourceMeta] != nil && (e.Kind == graph.EdgeReExports || e.Meta[graph.JSForwardsImportMeta] == true) {
			if stem := r.jsBindingStem(e); stem != "" {
				e.Meta[graph.JSBindingModuleMeta] = graph.JSModuleStem(stem)
			}
		}
	}
	// graph.UnresolvedName handles both `unresolved::Name` (legacy)
	// and `<repoPrefix>::unresolved::Name` (multi-repo COPY rewrite).
	// strings.TrimPrefix only stripped the bare form, leaving every
	// multi-repo edge with target=full-id and no downstream pattern
	// match — that was the root cause of find_usages returning zero
	// callers across the whole gortex repo.
	target := graph.UnresolvedName(e.To)
	if target == "" {
		// Not an unresolved stub at all — fall through with the raw
		// id so the pattern dispatch below sees the original value.
		target = strings.TrimPrefix(e.To, unresolvedPrefix)
	}

	// Resolve-time LSP hot-path. Consulted for TS/JS/JSX/TSX files
	// (and any other languages a future helper claims via
	// SupportsPath). When the LSP wins, the edge is stamped with
	// OriginLSPResolved and resolved_by=lsp; the heuristic path is
	// skipped. When it loses (no helper, no answer, no match), we
	// fall through to the existing heuristic cascade unchanged so
	// the edge still gets the best best-effort target.
	//
	// In bulk mode (a whole-graph ResolveAll warmup pass) the inline
	// round-trip is skipped: the definition lookup serialises inside the
	// helper, so paying it here parks the parallel workers on the helper
	// lock. ResolveAll instead collects EVERY LSP-eligible edge and binds
	// them in one deferred batch after the loop (see resolveDeferredLSP +
	// lspDeferTarget). Deferring only the heuristic-unresolved edges would
	// let a confident heuristic mis-bind escape LSP correction, so the batch
	// re-binds heuristic-resolved edges too — retaining the LSP-first
	// override this inline branch gives single-file paths, where bulkMode is
	// false and an interactive edit still resolves LSP-first.
	if !r.bulkMode && r.tryResolveViaLSP(e, target, stats) {
		if e.To != oldTo && !graph.IsUnresolvedTarget(e.To) && e.Meta != nil {
			delete(e.Meta, "guard_reverted")
		}
		return oldTo, e.To != oldTo
	}

	switch {
	case r.linkFormerTarget(e, stats):
	case r.followParkedRustCall(e, stats):
	case graph.RestubWaits(e):
		// The type that it was linked to is away. The rules below would take another
		// method of that name, and a link stays.
		stats.Unresolved++
		return oldTo, false
	case r.tryResolvePreservedGoSelector(e, target, stats):
		// A proven same-module selector restored from restub metadata re-enters
		// the module binder with the same proof a cold index records.
	case e.Kind == graph.EdgeCalls && phpEdgeMetaString(e, "eloquent_model") != "" && r.resolvePHPDeclaredStatic(e, stats):
		// A PHP class's declared method wins over the Eloquent shortcut.
	case strings.HasPrefix(target, "grpc::"):
		// gRPC client-stub call placeholder
		// (`unresolved::grpc::<Service>::<Method>`). Landed on the
		// server-side handler by the graph-wide ResolveGRPCStubCalls
		// pass, which needs the whole graph plus InferImplements — the
		// per-edge resolver can't see that. Leave the edge untouched.
		return oldTo, false
	case strings.HasPrefix(target, graph.RustOpaqueMacroSelectorPrefix):
		// The macro token scan saw a method, but not a receiver type.
		// Do not award test credit on the strength of the name alone.
		stats.Unresolved++
		return oldTo, false
	case strings.HasPrefix(target, "pyrel::"):
		// Python relative-import placeholder
		// (`unresolved::pyrel::<stem>`). It is settled here, hit or miss, so
		// a save and a whole index agree.
		r.resolvePythonRelativeImport(e, strings.TrimPrefix(target, "pyrel::"), stats)
	case strings.HasPrefix(target, "import::"):
		r.resolveImport(e, strings.TrimPrefix(target, "import::"), stats)
	case ownedInOtherFile(e):
		r.resolveMemberOwner(e, target, stats)
	case strings.HasPrefix(target, "extern::"):
		// Package-qualified call (json.NewEncoder): the parser attached
		// the full import path + symbol so we don't have to guess a
		// receiver type. resolveExtern accepts type candidates too, so a
		// package-qualified embedded type (`extern::pkg::Base`) keeps
		// its precise import-path evidence here rather than falling to
		// the same-repo-only resolveTypeRef below.
		r.resolveExtern(e, strings.TrimPrefix(target, "extern::"), stats)
	case e.Kind == graph.EdgeExtends || e.Kind == graph.EdgeImplements || e.Kind == graph.EdgeComposes ||
		e.Kind == graph.EdgeReturns || e.Kind == graph.EdgeTypedAs:
		// Type-hierarchy and type-position edges must land on a type
		// or interface — never a function or method. Without this
		// gate the default case routes them through resolveFunctionCall
		// which happily matches any same-named function (e.g.
		// `*tsitter.Language` as a return type landed on a method
		// named `Language` instead of the `Language` type alias,
		// hiding every cross-package type reference from the graph
		// and making aliased types look completely unused). The four
		// kinds covered here:
		//   - EdgeExtends/EdgeImplements/EdgeComposes: type hierarchy
		//   - EdgeReturns: function/method return types
		//   - EdgeTypedAs: parameter / variable / field declared types
		// resolveTypeRef accepts only KindType / KindInterface
		// candidates and is placed ahead of the `*.` cases so a
		// selector-shaped supertype target can't slip into method
		// resolution. extern:: targets are handled above — their
		// import path is real cross-repo evidence.
		r.resolveTypeRef(e, target, stats)
	case strings.HasPrefix(target, "*.") && (e.Kind == graph.EdgeWrites || e.Kind == graph.EdgeReads):
		// Field write/read: prefer a KindField candidate whose
		// receiver matches the edge's receiver_type hint. Falls back
		// to the method-resolution path when no field candidate
		// lands — gives degraded-but-useful behaviour for graphs
		// where the field-node pass hasn't caught up yet.
		//
		// When the fallback resolves to a method, the extractor's
		// EdgeReads label was a placeholder for "selector used as a
		// value" (e.g. `mux.HandleFunc("/p", h.foo)` — h.foo passed,
		// not called). Promote to EdgeReferences so find_usages and
		// get_callers surface the method-value reference. Writes stay
		// as EdgeWrites: assigning a func value to a method-typed
		// field slot is still a write semantically.
		fieldName := strings.TrimPrefix(target, "*.")
		if !r.resolveFieldRef(e, fieldName, stats) {
			before := e.To
			r.resolveMethodCall(e, fieldName, stats)
			if e.Kind == graph.EdgeReads && e.To != before {
				e.Kind = graph.EdgeReferences
			}
		}
	case strings.HasPrefix(target, "rust_self_field/"):
		// The Rust scope pass can follow the declared fields. Generic
		// selector fallback would instead borrow the caller's impl owner.
		stats.Unresolved++
	case strings.HasPrefix(target, "rust_assert_arc/"):
		// Only the Rust scope pass can prove the standard Arc receiver.
		stats.Unresolved++
	case isMethodArgument(e):
		// The edge starts at the argument, so what follows would take the
		// argument for the caller. bindDataflowCalleeRefs sends it where the
		// call at its site goes.
		stats.Unresolved++
	case strings.HasPrefix(target, "*."):
		// Method call or method-value reference (e.g. h.handleHealth)
		r.resolveMethodCall(e, strings.TrimPrefix(target, "*."), stats)
	case e.Kind == graph.EdgeCalls && jsStaticReceiverTarget(target) && r.jsStaticReceiverRewriteOK(e):
		// Bare constructor receivers are encoded in To (`Buffer.from`)
		// so same-line sites keep distinct edge identities; resolve the
		// terminal method with that receiver evidence still on Meta.
		// Restricted to JS/TS (and Vue/Svelte/Astro inline scripts whose
		// FilePath keeps the host extension): Julia module-qualified
		// calls can share the same dotted spelling, and stripping the
		// qualifier would bind a same-named local decoy.
		r.resolveMethodCall(e, target[strings.LastIndex(target, ".")+1:], stats)
	case e.Kind == graph.EdgeProvides || e.Kind == graph.EdgeConsumes:
		// DI-token reference — the target is a named value (injection
		// token), usually an `export const`, that the resolver's
		// function/method passes would miss because they only accept
		// method/function candidates.
		r.resolveTokenRef(e, target, stats)
	case e.Kind == graph.EdgeReferences && ((strings.HasSuffix(e.FilePath, ".vue") && e.Meta["template"] == true) || e.Meta["ref_context"] == "vue_import"):
		if !r.resolveVueTemplateImport(e, target, stats) {
			r.resolveTypeOrFunc(e, target, stats)
		}
	case e.Kind == graph.EdgeRendersChild:
		// A rendered child component (`<Button/>`) binds FIRST against the
		// caller file's import bindings — ground truth that pins the exact
		// component even when the name is ambiguous repo-wide — and only
		// falls through to the name / dir-proximity cascade when the
		// component is locally defined (no matching import).
		r.resolveRendersChild(e, target, stats)
	default:
		// For instantiates/references edges, try to resolve as a type first;
		// for calls edges, resolve as a function (original behavior).
		if e.Kind == graph.EdgeInstantiates || e.Kind == graph.EdgeReferences {
			r.resolveTypeOrFunc(e, target, stats)
		} else if spec, _ := e.Meta["py_import_path"].(string); strings.HasPrefix(spec, graph.PyRelativeReexportSource) {
			// A save that removes the target parks the call under its
			// bare name. Keep that key for a later save, but only bind
			// within the module the caller actually imported.
			r.resolveExtern(e, spec, stats)
		} else if rp, _ := e.Meta["rust_path"].(string); strings.Contains(rp, "::") {
			// A Rust qualified path call (`MatchStrategy::new`,
			// `crate::mod::baz`) keeps its full path in Meta["rust_path"].
			// The generic function-call cascade only sees the trailing
			// segment ("new"), so it would mis-bind the call to the first
			// same-named symbol. Leave it unresolved for the SynthRustScope
			// pass, which reads the qualifier and binds the right owner.
			// That pass does not see a call from an unchanged file: what a
			// save has parked, followParkedRustCall has linked above, and
			// linkOpenRustPathCalls decides the others.
		} else {
			before := e.To
			r.resolveFunctionCall(e, target, stats)
			// Promote EdgeReads → EdgeReferences when the resolved
			// target is a function or method. The extractor emits
			// EdgeReads for "bare identifier as value" (e.g. a cobra
			// command's `RunE: runClean` or `&Command{RunE: runFoo}`),
			// because at parse time it can't tell a function pointer
			// from a variable read. Now that we know the target is a
			// function, treat it as a reference so get_callers /
			// find_usages surface the wire-up site. Without this,
			// every CLI-wired command and command-table entry looks
			// like dead code.
			if e.Kind == graph.EdgeReads && e.To != before {
				if n := r.cachedGetNode(e.To); n != nil && (n.Kind == graph.KindFunction || n.Kind == graph.KindMethod) {
					e.Kind = graph.EdgeReferences
				}
			}
		}
	}

	if e.To != oldTo && !graph.IsUnresolvedTarget(e.To) && e.Meta != nil {
		delete(e.Meta, "guard_reverted")
	}
	binding, _ := e.Meta[graph.JSPendingBindingMeta].(string)
	module, _ := e.Meta[graph.JSBindingModuleMeta].(string)
	return oldTo, e.To != oldTo || binding != priorBinding || module != priorModule
}

// resolveExtern handles "extern::<importPath>::<symbol>" targets produced
// by the parser when a selector call's receiver matches an import alias.
//
// Resolution order:
//  1. For Go, match a tracked go.mod module and its package-relative directory.
//  2. Fall back to <symbol> in a file whose dir matches the import path; for
//     Go, goImportFolder decides which folder that is.
//  3. Otherwise, keep the package-qualified target so the UI can render
//     "crosses web → encoding/json" instead of a bare em-dash. The
//     prefix chosen encodes whether the path looks stdlib-like (no dot
//     in first segment, for Go) vs a module path (dotted or vendored).
//
// Nothing is created as a graph node — these are bookkeeping strings,
// same as the existing "external::<path>" stubs for unresolved imports.
func (r *Resolver) resolveExtern(e *graph.Edge, spec string, stats *ResolveStats) {
	sep := strings.LastIndex(spec, "::")
	if sep < 0 {
		// Malformed — treat as unresolved so we don't leak the
		// "unresolved::extern::" prefix into the graph.
		e.To = "external::" + spec
		stats.External++
		return
	}
	importPath := spec[:sep]
	symbol := spec[sep+2:]
	caller := r.cachedGetNode(e.From)
	callerRepo := ""
	if caller != nil {
		callerRepo = caller.RepoPrefix
	}

	// Python absolute imports carry a dotted module path, which the
	// directory match below cannot read — see python_absolute_imports.go.
	if r.resolvePythonModuleExtern(e, importPath, symbol, callerRepo, stats) {
		return
	}
	// A Python per-name import (`from mod import name`) that names no
	// indexed function or class. A third-party name belongs to its module
	// like the statement-level import edge; a `dep::` stub would invent a
	// dependency per imported name. A name from a module in the repository
	// (a submodule, a constant, a re-export) stays unresolved: module
	// attribution would record `external::<mod>` as a pypi package.
	if module, ok := pythonFromImportModule(e, importPath, symbol); ok {
		if r.pythonModuleInRepo(e, module) {
			stats.Unresolved++
			return
		}
		e.To = "external::" + module
		stats.External++
		return
	}
	goOwnership := r.goImportGateForEdge(e, importPath)

	// Pass 1: does the symbol live in a file under this import path?
	// Reuse dirIndex populated by buildDirIndexes — no extra scan.
	// cachedFindNodesByName lands in the per-pass batch cache for
	// the common worker hot path; falls through to the store when
	// called outside ResolveAll.
	candidates, lookupErr := r.cachedFindExternNodesByName(symbol, e)
	if lookupErr != nil {
		r.logger.Warn("resolver: extern candidate lookup failed",
			zap.String("symbol", symbol),
			zap.Error(lookupErr))
		stats.Unresolved++
		return
	}
	if r.resolveGoModuleExtern(e, importPath, callerRepo, goOwnership.filterNodes(candidates), stats) {
		return
	}
	// A configured module may not be visible in this repository's cold
	// shadow yet. Preserve its symbol for the whole-store cross-repo pass.
	if r.pendingGoModuleExtern(e) {
		r.noteDeferredGoModuleEdge(e)
		stats.Unresolved++
		return
	}
	var modules map[string]string
	if strings.HasSuffix(e.FilePath, ".go") {
		modules = r.goModules
	}
	goCaller := strings.HasSuffix(e.FilePath, ".go")
	trackedImport := goCaller && trackedGoImport(r.goModulePaths, importPath)
	goFolder := ""
	if goCaller {
		goFolder = r.goImportFolder(candidates, callerRepo, importPath, goOwnership)
	}
	// A Go selector into a caller-local package must agree with resolveImport,
	// which prefers the caller's own instance of a duplicated module. Keep the
	// first eligible foreign candidate as a fallback instead of letting global
	// candidate order hide a later local package. The ownership and path guards
	// below still decide eligibility; this does not invent package evidence.
	preferLocal := callerRepo != "" && caller != nil && caller.Language == "go"
	var foreignFallback *graph.Node
	for _, c := range candidates {
		crossRepo := callerRepo != "" && c.RepoPrefix != "" && c.RepoPrefix != callerRepo
		if crossRepo {
			if _, module := goModuleOf(modules, c.RepoPrefix, r.dirFor(c.FilePath)); module != "" || trackedImport {
				continue // a cross-repo module identity cannot fall back to a directory guess
			}
		}
		if c.Kind != graph.KindFunction && c.Kind != graph.KindMethod && c.Kind != graph.KindType && c.Kind != graph.KindInterface {
			continue
		}
		if strings.HasSuffix(e.FilePath, ".go") && goExternalTestPackage(c.FilePath, r.goPackageForNode(c)) {
			continue // a Go import cannot target an external *_test package
		}
		if !goOwnership.retainNode(c) {
			continue
		}
		dir := r.dirFor(c.FilePath)
		var matches bool
		if crossRepo {
			if !r.externWorkspaceEligible(e, c, importPath) {
				continue
			}
			// Cross-repo extern call: require a precise import-path
			// suffix match. The old loose last-component test
			// (`*/go`) resolved every tree-sitter binding's
			// `Language` to whichever repo sorted first.
			matches = dirMatchesImport(dir, importPath)
		} else if goCaller {
			matches = goFolder != "" && dir == goFolder && goPackageLevelKind(c.Kind)
		} else {
			matches = strings.HasSuffix(dir, "/"+lastPathComponent(importPath)) || dir == importPath || strings.HasSuffix(dir, importPath)
		}
		if matches {
			if preferLocal && crossRepo {
				if foreignFallback == nil {
					foreignFallback = c
				}
				continue
			}
			e.To = c.ID
			if crossRepo {
				e.CrossRepo = true
			} else if preferLocal {
				// A restub can retain the prior target's foreign flag.
				e.CrossRepo = false
			}
			stats.Resolved++
			return
		}
	}

	if foreignFallback != nil {
		e.To = foreignFallback.ID
		e.CrossRepo = true
		stats.Resolved++
		return
	}

	if r.bindGoRootPackage(e, importPath, callerRepo, candidates, goOwnership) {
		stats.Resolved++
		return
	}

	// Pass 2: classify the import path. "stdlib::" when the path looks
	// like a Go stdlib package (no dot in the first segment and not a
	// known module vendor prefix). "dep::" otherwise. Callers can treat
	// both as external for edge-walk purposes. The stdlib stub carries
	// the caller's repo prefix (see internal/graph/stub.go) so two repos
	// pinned to different Go SDK versions get distinct fmt::Errorf nodes
	// instead of one shared, version-conflated terminal.
	if isStdlibLike(importPath) && !trackedImport {
		e.To = graph.StubID(r.stubRepoPrefix(e), graph.StubKindStdlib, importPath, symbol)
	} else {
		e.To = "dep::" + importPath + "::" + symbol
	}
	stats.External++
}

// isStdlibLike reports whether the import path looks like a Go stdlib
// package. Heuristic: the first path segment must have no dot (module
// paths like github.com/foo, golang.org/x, etc. always dot the first
// segment). Vetted against the list of real stdlib roots used by
// go/build — any new single-word non-stdlib package (very rare) is
// mis-classified as stdlib, which is cosmetic only.
func isStdlibLike(importPath string) bool {
	first := importPath
	if i := strings.Index(importPath, "/"); i >= 0 {
		first = importPath[:i]
	}
	return first != "" && !strings.Contains(first, ".")
}

// pendingShapeSummary buckets a pending edge set by unresolved-target shape so
// the resolver's per-pass log shows where the work concentrates (extern stdlib
// vs external module, receiver-unknown method calls, bare names, imports).
// Diagnostic only — never influences resolution. Note extern_stdlib here uses
// the same isStdlibLike heuristic the resolver applies as a post-scan fallback,
// so it over-counts dot-less local modules; it is a coarse population estimate,
// not a resolution decision.
func pendingShapeSummary(pending []*graph.Edge) string {
	var externStdlib, externDep, starMethod, importStub, qualified, bareName, other int
	for _, e := range pending {
		if e == nil {
			continue
		}
		if !graph.IsUnresolvedTarget(e.To) {
			other++
			continue
		}
		name := graph.UnresolvedName(e.To)
		switch {
		case strings.HasPrefix(name, "extern::"):
			rest := name[len("extern::"):]
			if sep := strings.LastIndex(rest, "::"); sep >= 0 && isStdlibLike(rest[:sep]) {
				externStdlib++
			} else {
				externDep++
			}
		case strings.HasPrefix(name, "*."):
			starMethod++
		case strings.HasPrefix(name, "import::"):
			importStub++
		case strings.Contains(name, "::"):
			qualified++
		default:
			bareName++
		}
	}
	return fmt.Sprintf("extern_stdlib=%d extern_dep=%d star_method=%d import=%d qualified=%d bare_name=%d other=%d",
		externStdlib, externDep, starMethod, importStub, qualified, bareName, other)
}

func (r *Resolver) resolveImport(e *graph.Edge, importPath string, stats *ResolveStats) {
	if isGodotResPlaceholder(e.To) {
		// resolveGodotResPaths owns this one; see the note on the helper.
		stats.Unresolved++
		return
	}
	if nelua := isNeluaRequire(e); nelua || isLuaRequireEdge(e) {
		// Resolve before the call guard builds its import closure, on a save
		// and on a whole index alike.
		r.ensurePendingDirIndex()
		repo := r.callerRepoPrefix(e)
		var target string
		if nelua {
			target = r.resolveNeluaRequire(e.From, repo, importPath)
		} else {
			target = r.resolveLuaRequire(e, repo, importPath)
		}
		if target != "" {
			e.To, e.Origin = target, graph.OriginASTResolved
			stats.Resolved++
		} else {
			stats.Unresolved++
		}
		return
	}
	callerRepo := r.callerRepoPrefix(e)
	callerWorkspace := r.callerWorkspaceID(e)
	goOwnership := r.goImportGateForEdge(e, importPath)
	ambiguousQualName := false
	// A grouped Rust use can reach a sibling crate whose package and
	// checkout names differ. Only an explicit Cargo path can prove it.
	if raw, ok := e.Meta["rust_source_use_path"].(string); ok && callerRepo != "" {
		head, _, _ := strings.Cut(strings.TrimPrefix(raw, "::"), "::")
		if head != "" && !rustCrateKeyword(head) && !rustStandardCrate(head) {
			if entry, _ := r.rustValueProviders.lookupProvider(r.requireGetNode, callerRepo, e.FilePath, head, true); entry != "" {
				target := r.requireGetNode(entry)
				if target != nil && r.externWorkspaceEligible(e, target, head) {
					e.To, e.CrossRepo = target.ID, true
					stats.Resolved++
					return
				}
			}
		}
	}

	// JS/TS relative + tsconfig-path-alias / baseUrl import: resolve the
	// specifier onto the in-repo file (or exported symbol) it names. The
	// dirIndex cascade below is package-directory-oriented and never
	// matches a JS/TS file stem, so without this every cross-directory
	// JS/TS import would fall through to an `external::*` stub — starving
	// buildImportClosure of reachability and letting the cross-package
	// guard revert the callers (issue #136). A no-op for non-JS/TS callers
	// and for genuine third-party specifiers.
	//
	// This runs BEFORE the npm-alias rewrite, mirroring tsserver's
	// precedence: `compilerOptions.paths` beats node_modules. A library
	// whose test suite imports its own published name (zustand's tests
	// import 'zustand', mapped by tsconfig paths onto ./src) must land on
	// the in-repo source, not on its own installed dist inside
	// node_modules.
	callerFile := jsTSImportCallerFile(e)
	origImportPath := importPath
	to, aliasStem := jstsImportTargetAndAliasStem(r.cachedGetNode, r.pathAlias, callerFile, importPath)
	if aliasStem != "" {
		if e.Meta == nil {
			e.Meta = make(map[string]any)
		}
		e.Meta[graph.JSImportSourceMeta] = importPath
		e.Meta[graph.JSBindingModuleMeta] = aliasStem
	}
	if to != "" && goOwnership.retainTarget(r, to) {
		e.To = to
		if callerRepo != "" {
			if n := r.cachedGetNode(to); n != nil && n.RepoPrefix != "" && n.RepoPrefix != callerRepo {
				e.CrossRepo = true
			}
		}
		stats.Resolved++
		return
	}
	if target := graph.RelativeFileLinkTarget(e.Meta); target != "" {
		// An exact relative path names a file, never a package.
		if to := relativeFileLinkTarget(r.cachedGetNode, callerFile, callerRepo, target); to != "" {
			e.To = to
			stats.Resolved++
			return
		}
		e.To = "external::" + target
		stats.External++
		return
	}

	// npm-alias rewrite: a JS/TS import of a package.json alias key
	// (`"shared": "npm:@acme/shared-lib@1.4.0"`) actually targets the
	// real package. Rewrite the specifier before any further lookup so a
	// locally-vendored `@acme/shared-lib` resolves to its real node
	// instead of falling through to an external stub. A no-op for
	// non-aliased specifiers and non-JS/TS callers.
	importPath, npmAliased := rewriteNpmAliasImport(r.npmAlias, callerFile, importPath)
	goOwnership.query.ImportPath = importPath
	if npmAliased {
		// The rewritten specifier may itself be tsconfig-paths/relative
		// resolvable (an alias onto a workspace member).
		if to := resolveJSTSImportTarget(r.cachedGetNode, r.pathAlias, callerFile, importPath); to != "" && goOwnership.retainTarget(r, to) {
			e.To = to
			if callerRepo != "" {
				if n := r.cachedGetNode(to); n != nil && n.RepoPrefix != "" && n.RepoPrefix != callerRepo {
					e.CrossRepo = true
				}
			}
			stats.Resolved++
			return
		}
	}

	// PHP: a `use App\Log\Handler;` names a CLASS, not a directory. The
	// cascade below is package-directory-oriented, so every PHP import fell
	// through to an external stub — which starved buildImportClosure and left
	// the cross-package guard reverting cross-directory PHP calls as
	// unreachable. The extractor records the fully-qualified name on the edge;
	// binding it to the class node makes that class's directory reachable.
	if fqn := phpEdgeMetaString(e, "fqn"); fqn != "" {
		if matches := r.phpFindByFQN(fqn, callerRepo); len(matches) == 1 && goOwnership.retainNode(matches[0]) {
			node := matches[0]
			e.To = node.ID
			if callerRepo != "" && node.RepoPrefix != "" && node.RepoPrefix != callerRepo {
				e.CrossRepo = true
			}
			stats.Resolved++
			return
		}
	}

	// Look for every package node with this qualified name. The same import
	// path may legitimately exist in several tracked repositories/workspaces;
	// bind the caller-local instance instead of whichever row sorted first.
	if candidates := goOwnership.filterNodes(withoutSynthesizedExternalCalls(r.cachedFindNodesByQualName(importPath))); len(candidates) > 0 {
		node, ambiguous := pickResolverQualNameCandidate(candidates, callerRepo, callerWorkspace)
		if node != nil {
			e.To = node.ID
			if callerRepo != "" && node.RepoPrefix != "" && node.RepoPrefix != callerRepo {
				e.CrossRepo = true
			}
			stats.Resolved++
			return
		}
		ambiguousQualName = ambiguous
	}

	// Inverted-index lookup instead of a per-edge AllNodes() scan —
	// the old scan was O(N) per import and the dominant cost of
	// ResolveAll on large repos (e.g. vscode: 5k imports × 150k nodes
	// = 750M comparisons per cold index). Falls back to a scan only
	// when the indexes aren't populated (ResolveEdge invoked outside
	// of ResolveAll/ResolveFile).
	//
	// Prefer certified Go ownership, then a same-language same-repo folder
	// matching the import path. With a package-manager workspace lookup,
	// collect candidates
	// of the same match quality to break ties in the importer's workspace.
	collectAll := r.workspaceMembers != nil
	// A JS/TS bare specifier names a node_modules package or a workspace
	// member. Node and tsc load such a directory through its entry point, so
	// only an `index.*` candidate is evidence — without this the cascade
	// binds `import … from 'graphql'` to an arbitrary file under any
	// same-named local directory (issue #450). See isJSTSDirEntryPoint.
	bareJSTS := isJSTSBareSpecifier(callerFile, importPath)
	// Stronger evidence when the manifest is readable: a bare specifier the
	// importer declares as a registry / git / tarball dependency comes from
	// node_modules by definition, so NO in-repo directory is a candidate —
	// not even one holding an entry point. This is what closes the residual
	// case the entry-point rule alone cannot: a repo that both depends on
	// npm `graphql` and contains `src/feature/graphql/index.ts`.
	externalNpmDep := bareJSTS && (declaresExternalNpmDep(r.npmDep, callerFile, origImportPath) || declaresExternalNpmDep(r.npmDep, callerFile, importPath))
	bareMod, bareSym := importPath, ""
	if bareJSTS {
		bareMod, bareSym = splitImportSpecSymbol(importPath)
	}
	source := r.nodeByID[e.From]
	if source == nil && r.nodeByID == nil {
		source = r.graph.GetNode(e.From)
	}
	callerLanguage := ""
	if source != nil {
		callerLanguage = source.Language
	}
	var goImport *goForeignImport
	if strings.HasSuffix(e.FilePath, ".go") {
		goImport = newGoForeignImport(importPath, callerRepo, r.goModules, r.goModulePaths, r.goModuleReplacements)
	}
	// A dotted Python module (`from pkg.consts import X`): the cascade below
	// looks the dotted string up as a folder key and never finds it, so
	// attribution would record its top-level package as a pypi module.
	if callerLanguage == "python" && strings.Contains(importPath, ".") {
		if to, firstParty := r.resolvePythonDottedImport(importPath, callerRepo); to != "" {
			e.To = to
			stats.Resolved++
			return
		} else if firstParty {
			// External, not unresolved: a save skips every statement-level
			// import of a file once one of them was unresolved before it
			// (edgeShape gives them all one shape).
			e.To = "external::" + importPath
			if e.Meta == nil {
				e.Meta = make(map[string]any)
			}
			e.Meta[pythonFirstPartyImportMeta] = true
			stats.External++
			return
		}
	}
	const (
		fallback = iota
		folderMatch
		exactOwnership
	)
	var sameRepo, crossRepoFile graph.FileNodeIdentity
	var sameRepoFound, crossRepoFound bool
	var sameRepoQuality int
	var sameRepoAll []graph.FileNodeIdentity
	consider := func(file graph.FileNodeIdentity) {
		ownership := goOwnership.ownership(file.ID, file.RepoPrefix, file.FilePath, nil)
		if ownership == GoPackageOwnershipDifferent {
			return
		}
		if bareJSTS && !isJSTSDirEntryPoint(file.FilePath) {
			return
		}
		if callerRepo == "" || file.RepoPrefix == callerRepo {
			dir := filePathDir(file.FilePath)
			if file.RepoPrefix != "" {
				if dir == file.RepoPrefix {
					dir = ""
				} else {
					dir = strings.TrimPrefix(dir, file.RepoPrefix+"/")
				}
			}
			quality := fallback
			// The directory index carries each file's language, so a folder
			// match costs no store read.
			if callerLanguage != "" && dir != "" && file.Language == callerLanguage &&
				(dir == bareMod || strings.HasSuffix(bareMod, "/"+dir)) {
				quality = folderMatch
			}
			if ownership == GoPackageOwnershipExact {
				quality = exactOwnership
			}
			if quality < sameRepoQuality {
				return
			}
			if quality > sameRepoQuality {
				sameRepoFound = false
				sameRepoAll = nil
				sameRepoQuality = quality
			}
			if !sameRepoFound {
				sameRepo, sameRepoFound = file, true
			}
			if collectAll {
				sameRepoAll = append(sameRepoAll, file)
			}
			return
		}
		// Cross-repo file candidate: require a precise import-path
		// suffix match. The lastDirIndex / full-scan fallbacks key on
		// the last path component only, so without this gate an import
		// of `.../tree-sitter-c/bindings/go` would resolve to whichever
		// `*/bindings/go` directory sorts first.
		if goImport != nil && !goImport.admits(file) {
			return
		}
		if !crossRepoFound && dirMatchesImport(filePathDir(file.FilePath), bareMod) {
			crossRepoFile, crossRepoFound = file, true
		}
	}
	// A folder match cannot stop a scan that may still find certified ownership.
	stop := func() bool {
		return !collectAll && (sameRepoQuality == exactOwnership ||
			(sameRepoQuality == folderMatch && goOwnership.lookup == nil))
	}
	if externalNpmDep {
		// Declared node_modules package — skip the cascade outright.
	} else if r.ensurePendingDirIndex() {
		for _, file := range r.dirIndex[bareMod] {
			consider(file)
			if stop() {
				break
			}
		}
		if !stop() {
			for _, file := range r.lastDirIndex[lastPathComponent(bareMod)] {
				consider(file)
				if stop() {
					break
				}
			}
		}
	} else {
		for file := range graph.FileNodeIdentitiesSeq(r.graph, nil) {
			dir := filePathDir(file.FilePath)
			if strings.HasSuffix(dir, lastPathComponent(bareMod)) || dir == bareMod {
				consider(file)
				if stop() {
					break
				}
			}
		}
	}

	if sameRepoFound {
		// Name-collision tie-break: when several same-repo files match
		// a bare import name, prefer the one in the importing file's
		// own package-manager workspace.
		if workspaceFile, ok := r.preferSameWorkspaceFile(callerFile, sameRepoAll); ok {
			sameRepo = workspaceFile
		}
		to := sameRepo.ID
		if bareJSTS && bareSym != "" {
			if symID := to + "::" + bareSym; r.cachedGetNode(symID) != nil {
				to = symID
			}
		}
		e.To = to
		stats.Resolved++
		return
	}
	// Scoped directory indexes omit foreign repositories. This probe only
	// covers a crate at a tracked repo root whose prefix equals the import
	// name. Other layouts continue through the usual import resolution.
	if callerRepo != "" && callerRepo != importPath && (e.Meta["extern_crate"] == true || e.Meta["rust_source_use_path"] == importPath) {
		manifest := r.requireGetNode(importPath + "/Cargo.toml")
		if manifest != nil && manifest.RepoPrefix == importPath && manifest.Meta["cargo_library_name"] != nil {
			if !r.externWorkspaceEligible(e, manifest, importPath) {
				e.To = "external::" + importPath
				stats.External++
				return
			}
			e.To, e.CrossRepo = manifest.ID, true
			stats.Resolved++
			return
		}
	}
	if goImport != nil {
		// The module path finds a package the folder name cannot: one in the
		// root folder, or in a repository tracked under another name.
		if file, ok := goImport.file(r.dirIndex, callerWorkspace, r.crossWorkspaceLookup); ok {
			crossRepoFile, crossRepoFound = file, true
		}
	}
	if crossRepoFound {
		to := crossRepoFile.ID
		if bareJSTS && bareSym != "" {
			if symID := to + "::" + bareSym; r.cachedGetNode(symID) != nil {
				to = symID
			}
		}
		e.To = to
		if callerRepo != "" && crossRepoFile.RepoPrefix != "" && crossRepoFile.RepoPrefix != callerRepo {
			e.CrossRepo = true
		}
		stats.Resolved++
		return
	}

	// No same- or cross-repo file matched. Before falling back to an
	// `external::` stub, try the dep::<module> contract nodes from the
	// caller's go.mod — that bridge is what gives third-party imports
	// like "github.com/foo/bar/sub/pkg" an incoming edge on the
	// dep::github.com/foo/bar node.
	if depNodeID := r.lookupDepModule(callerRepo, importPath); depNodeID != "" {
		e.To = depNodeID
		stats.Resolved++
		return
	}

	// npm-alias sub-path: a rewritten import like `@acme/shared-lib/util`
	// addresses a path inside the real package. Nothing matched the
	// full path, so fall back to the package node itself — the
	// cross-package edge belongs on the package regardless of which
	// sub-module the importer reached for.
	if npmAliased {
		if pkg := npmPackagePrefix(importPath); pkg != "" {
			if candidates := goOwnership.filterNodes(r.cachedFindNodesByQualName(pkg)); len(candidates) > 0 {
				node, ambiguous := pickResolverQualNameCandidate(candidates, callerRepo, callerWorkspace)
				if node != nil {
					e.To = node.ID
					if callerRepo != "" && node.RepoPrefix != "" && node.RepoPrefix != callerRepo {
						e.CrossRepo = true
					}
					stats.Resolved++
					return
				}
				ambiguousQualName = ambiguousQualName || ambiguous
			}
		}
	}

	// Several policy-equivalent qualified-name candidates are not evidence for
	// an arbitrary edge. Leave the import pending for the cross-repository pass.
	if ambiguousQualName {
		stats.Unresolved++
		return
	}

	// External/unresolvable import — create a stub target ID.
	fallbackSpec := importPath
	if npmAliased {
		if _, origSym := splitImportSpecSymbol(origImportPath); origSym != "" {
			fallbackSpec = origImportPath
		}
	}
	e.To = "external::" + fallbackSpec
	stats.External++
}

// stampLocalFunctionPick assigns provenance for a bare-name local pick. A
// unique direct call is structurally grounded; a unique non-call (for example
// a function value read) stays unstamped so indeterminate evidence is not
// promoted by name uniqueness.
//
// A pick among several functions stays unstamped too. A C declaration and its
// definition, overloads, files for different builds, and a package and its
// external tests all repeat a name, so the link is open about which one is
// meant, but it is no chance match that an answer may hide.
func stampLocalFunctionPick(e *graph.Edge, count int) {
	if e == nil || e.Origin != "" {
		return
	}
	if count == 1 && e.Kind == graph.EdgeCalls {
		e.Origin = graph.OriginASTResolved
		e.Confidence = 0.9
	}
}

func (r *Resolver) resolveFunctionCall(e *graph.Edge, funcName string, stats *ResolveStats) {
	// A restubbed C# using-static bind keeps its tag through the restub;
	// the tier re-stamps it on a rebind, and nothing else may inherit it.
	csharpDropStaleUsingStaticTag(e)
	// A C# or Go simple name the caller's own declaration space binds (local
	// function, parameter, local) is that binding, which no tier
	// below can point at — the stub stays, honestly unresolved.
	if localShadowed(e) {
		stats.Unresolved++
		return
	}
	isJSTSCall := e.Kind == graph.EdgeCalls && isJSTSPath(e.FilePath)
	var jsLexical, jsAmbient string
	if isJSTSCall && e.Meta != nil {
		jsLexical, _ = e.Meta[graph.JSLexicalBindingMeta].(string)
		jsAmbient, _ = e.Meta[graph.JSAmbientShadowMeta].(string)
	}
	if isJSTSCall {
		switch jsLexical {
		case graph.JSPendingParameter:
			parkJSBinding(e, graph.JSPendingParameter, stats)
			return
		case graph.JSLexicalRequire:
			r.handleJSLexicalRequire(e, funcName, r.callerRepoPrefix(e), stats)
			return
		case "":
			if !strings.Contains(funcName, ".") {
				if jsAmbient != graph.JSShadowModule && r.tryResolveExplicitImport(e, funcName, stats) {
					return
				}
				if jsAmbient == "" && r.tryResolveNuxtAutoImport(e, funcName, stats) {
					return
				}
			}
		}
	}
	callerRepo := r.callerRepoPrefix(e)
	candidates := withoutReExportForwarders(r.cachedFindNodesByNameInRepoForEdge(funcName, callerRepo, e))
	isGoCaller := strings.HasSuffix(e.FilePath, ".go")
	var callerGoPkg string
	if isGoCaller {
		callerGoPkg = r.goPackageForEdge(e)
	}
	onValue := rustCallOnValue(e)
	foreign := func(n *graph.Node) bool {
		return !r.bareGoNameMeans(e, funcName, callerGoPkg, n) || onValue && n.Kind == graph.KindFunction
	}
	if slices.ContainsFunc(candidates, foreign) {
		candidates = slices.DeleteFunc(slices.Clone(candidates), foreign)
	}
	rustBare := e.Kind == graph.EdgeCalls && e.Meta["rust_bare_call"] == true
	if rustBare {
		// Rust associated items need a receiver or a qualified path.
		// A parsed bare name never proves a same-named impl method.
		var functions []*graph.Node
		for _, n := range candidates {
			if n.Kind == graph.KindFunction && n.Language == "rust" && nodeReceiverType(n) == "" {
				functions = append(functions, n)
			}
		}
		candidates = functions
	}
	// An example target is its own crate: its declarations are candidates
	// only for calls from the same target, never by name from the library,
	// another example or test, or an external crate.
	candidates = r.dropRustExampleCandidates(callerRepo, e.FilePath, candidates)
	if isJSTSCall {
		switch jsLexical {
		case graph.JSLexicalLocal:
			if !hasSameFileValue(e.FilePath, candidates) {
				parkJSBinding(e, graph.JSPendingParameter, stats)
				return
			}
		case "":
			if !strings.Contains(funcName, ".") && jsAmbient == graph.JSShadowModule && r.nuxtAutoImport != nil && !hasSameFileValue(e.FilePath, candidates) {
				if stem, _ := r.nuxtAutoImport(e.FilePath, funcName); stem != "" {
					parkJSBinding(e, graph.JSPendingParameter, stats)
					return
				}
			}
		}
	}
	if len(candidates) == 0 {
		// No same-repo candidate. A genuine cross-repo callee is left
		// unresolved here for CrossRepoResolver — which alone carries the
		// import-reachability + workspace-boundary evidence — to lift.
		// Guessing "first function named X anywhere in the graph" is the
		// exact name-collision bug this gate removes.
		stats.Unresolved++
		return
	}

	if pick := r.rustParentGlobFunction(e, candidates); pick != nil {
		e.To = pick.ID
		e.Origin = graph.OriginASTResolved
		e.Confidence = 0.9
		e.Meta["resolution"] = "rust_parent_glob"
		stats.Resolved++
		return
	}

	if qualifier := scopeMetaString(e.Meta, MetaScopeQualifier); qualifier != "" {
		r.resolveCppQualifiedCall(e, candidates, stats)
		return
	}

	if pick, open, blocked := r.rustUsedFunction(e, funcName, candidates); pick != nil {
		e.To = pick.ID
		if !open {
			e.Origin = graph.OriginASTResolved
			e.Confidence = 0.9
		} else if graph.OriginRank(graph.LastLink(e).Origin) <= graph.OriginRank(graph.OriginASTResolved) {
			// Without an origin, as in stampLocalFunctionPick. It may have had one
			// while there was a single version.
			graph.RegainTarget(e, graph.FormerTarget{ID: pick.ID})
		}
		if e.Meta == nil {
			e.Meta = map[string]any{}
		}
		e.Meta["resolution"] = "rust_use"
		stats.Resolved++
		return
	} else if blocked {
		// An import in scope takes the name from another crate but reaches no
		// candidate: a same-named function elsewhere must not take its place.
		stats.Unresolved++
		return
	}

	own := r.cppOwnClassMethods(e, candidates)
	if len(own) > 0 {
		candidates = own
	}
	args := scopePositionalArgHints(e.Meta)
	if candidates = cppTakingArgs(args, candidates); len(candidates) == 0 {
		stats.Unresolved++
		return
	}
	own = cppTakingArgs(args, own)

	// Per-language scope-based static resolver. Consulted before the
	// generic locality cascade so C file-static / C++ namespace +
	// ADL / Java enclosing-class / PHP namespace + parent::/self::
	// rules can land a precise binding when their evidence is strong.
	// Returns nil when no language-specific rule applies; the cascade
	// below then runs unchanged.
	pick := r.preferScopeCandidate(e, funcName, candidates)
	if pick == nil && len(own) == 1 {
		// The arguments need not match: a definition outside the class doesn't
		// repeat the default ones.
		pick = own[0]
	}
	if pick != nil {
		e.To = pick.ID
		e.Origin = graph.OriginASTResolved
		e.Confidence = 0.92
		if e.Meta == nil {
			e.Meta = map[string]any{}
		}
		e.Meta["resolution"] = "scope"
		stats.Resolved++
		return
	}

	// A restubbed C# member call (`x.Pack()` evicted to `unresolved::Pack`)
	// loses its member shape but keeps its evidence in Meta: the receiver
	// stamps, the member_call marker, or the extension tag of the bind it
	// lost. Route it back through the type-directed extension rule — and
	// once the edge is known to be a member call, never let a locality
	// tier below pick an extension: that would bypass the eligibility
	// veto, and the restub provenance restore re-applies the original
	// confidence verbatim, freezing a stale bind nothing re-validates.
	csharpMember := false
	if e.Meta != nil {
		recvEvidence, _ := e.Meta["receiver_type"].(string)
		if recvEvidence == "" {
			recvEvidence, _ = e.Meta["receiver_builtin"].(string)
		}
		mc, _ := e.Meta["member_call"].(bool)
		res, _ := e.Meta["resolution"].(string)
		if recvEvidence != "" || mc || res == "extension_method" {
			csharpMember = true
			if r.tryBindCSharpExtension(e, funcName, recvEvidence, candidates, stats) {
				return
			}
			if res == "extension_method" {
				// The rule refused what the tag says it once bound — a
				// stale tag must not exempt whatever binds next from
				// the receiver gate.
				delete(e.Meta, "resolution")
			}
		}
	}

	// #559: receiverless C# calls carry arg_count too — narrow the
	// ordinary-overload set before the same-file pick and the locality
	// cascade below. Runs after the extension routing above on purpose:
	// extension candidates are adjudicated by their own binder and are
	// exempt from the ordinary window.
	candidates = csharpNarrowMethodByApplicability(e, candidates)

	// File-local candidates outrank everything below: a symbol defined in
	// the caller's own file is strictly more local than a same-directory
	// neighbour in every language (in Go both are package scope, so the
	// same-file pick is equally valid; in module-scoped languages only the
	// same-file symbol is in scope at all). Without this tier a same-named
	// nested helper in a NEIGHBOURING test file captures the calls the
	// caller's own helper should receive — zustand's persistSync tests
	// bound to persistAsync's `createStore` helper purely by candidate
	// iteration order.
	var sameFile *graph.Node
	sameFileCount := 0
	for _, c := range candidates {
		if csharpMember && isCSharpExtension(c) {
			continue
		}
		if (c.Kind == graph.KindFunction || c.Kind == graph.KindMethod) &&
			c.FilePath != "" && c.FilePath == e.FilePath {
			// A function and a method may share a name in one file. Where a
			// bare name never reaches a method, the function is the callee.
			if sameFile == nil || (sameFile.Kind == graph.KindMethod &&
				c.Kind == graph.KindFunction && bareCallSkipsMethods(c.Language)) {
				sameFile = c
			}
			sameFileCount++
		}
	}
	// Sibling Rust files are distinct modules. A named import also
	// outranks a single unrelated function in a neighbouring file. Several
	// functions in the caller's own file, for example one per #[cfg], are an
	// open pick like in any other language.
	if rustBare && sameFileCount == 0 && (len(candidates) > 1 || r.rustImportedName(e.FilePath, funcName)) {
		stats.Unresolved++
		return
	}
	if sameFile != nil {
		e.To = sameFile.ID
		// A unique direct call to the sole same-file definition is
		// grammar-grounded and structurally unambiguous, so stamp
		// ast_resolved to keep a fresh local call visible. Ambiguous picks
		// stay unstamped, which keeps them visible as open. A unique bare
		// function value stays unstamped: the extractor saw a value read,
		// not a direct call, so uniqueness alone must not promote it to
		// confirmed or inferred provenance.
		stampLocalFunctionPick(e, sameFileCount)
		stats.Resolved++
		return
	}

	// C# `using static Ns.Cls;` puts Cls's static members in scope by
	// simple name — an explicit directive naming the owner, which
	// outranks every locality tier below (directory means nothing in
	// C#). Behind the same-file pick on purpose: the graph records no
	// outer-type chain, and a nested type's call to an enclosing type's
	// static member is exactly what the same-file tier already binds
	// right. Member calls never take it — they carry a receiver.
	if !csharpMember && r.csharpBindUsingStaticCall(e, funcName, candidates, stats) {
		return
	}

	// Only file-level evidence remains after the explicit and generated binding tiers.
	if pick := r.pickImportEvidenceCallee(e.FilePath, funcName, candidates); pick != nil {
		bindImportCall(e, pick, resolutionImportClosure, stats)
		return
	}

	// Prefer same-package (same directory) match. A unique direct call to the
	// sole same-package definition is structurally unambiguous and gets
	// ast_resolved (same rationale as the same-file pick above). A pick
	// among several same-package candidates and a unique bare function value
	// stay unstamped, as in the same file. Method-name fan-out (x.Get())
	// never reaches here — it resolves in resolveMethodCall and stays
	// text_matched, preserving that precision guard.
	callerDir := r.dirFor(e.FilePath)
	var samePkg *graph.Node
	samePkgCount := 0
	for _, c := range candidates {
		if csharpMember && isCSharpExtension(c) {
			continue
		}
		if (c.Kind == graph.KindFunction || c.Kind == graph.KindMethod) &&
			r.dirFor(c.FilePath) == callerDir &&
			(!isGoCaller || !goPackagesConflict(callerGoPkg, r.goPackageForNode(c))) {
			if samePkg == nil {
				samePkg = c
			}
			samePkgCount++
		}
	}
	if samePkg != nil {
		e.To = samePkg.ID
		stampLocalFunctionPick(e, samePkgCount)
		stats.Resolved++
		return
	}

	// Fall back to the first same-repo function/method match. This is a
	// name-only guess (no directory/import evidence), so tag it text_matched
	// — the weakest tier — so the redundant-text suppression drops it when a
	// language server later confirms the real target, and the cross-package
	// guard can revert it when unreachable. Same-file / same-directory picks
	// above use stampLocalFunctionPick: unique calls are ast_resolved,
	// ambiguous picks and unique bare function values remain unstamped
	// indeterminate evidence.
	for _, c := range candidates {
		if csharpMember && isCSharpExtension(c) {
			continue
		}
		if c.Kind == graph.KindFunction || c.Kind == graph.KindMethod {
			e.To = c.ID
			if e.Origin == "" {
				e.Origin = graph.OriginTextMatched
			}
			stats.Resolved++
			return
		}
	}

	// JS/TS last resort: an exported const initialised with a callable the
	// extractor could not classify as a function (alias-cast exports like
	// `export const persist = persistImpl as unknown as Persist`) lands as
	// a KindVariable/KindConstant node, which the function/method loops
	// above can never bind. Accept a TOP-LEVEL variable/constant callee —
	// same-directory first, then a unique same-repo match; any ambiguity
	// refuses so a local binding cannot capture an unrelated call.
	if isJSTSPath(e.FilePath) {
		if pick := pickTopLevelValueCallee(candidates, funcName, callerDir, r.dirFor); pick != nil {
			e.To = pick.ID
			e.Origin = graph.OriginASTInferred
			e.Confidence = 0.7
			if e.Meta == nil {
				e.Meta = map[string]any{}
			}
			e.Meta["resolution"] = "value_callee"
			stats.Resolved++
			return
		}
	}

	stats.Unresolved++
}

// withoutReExportForwarders drops barrel re-export binding nodes from a
// call-resolution candidate set. A re-export node (`export { X } from './mod'`)
// is a transparent forwarder, never a callee — the call binds to the
// declaration it forwards, which is a separate same-named candidate. Leaving
// the forwarder in only adds a phantom candidate that turns an otherwise-clean
// import-evidence / value-callee pick into a refused ambiguity. Returns the
// input unchanged when it holds no forwarders (the common case), so non-JS/TS
// and non-barrel resolution pays nothing.
func withoutReExportForwarders(candidates []*graph.Node) []*graph.Node {
	has := false
	for _, c := range candidates {
		if graph.IsReExportNode(c) {
			has = true
			break
		}
	}
	if !has {
		return candidates
	}
	out := make([]*graph.Node, 0, len(candidates))
	for _, c := range candidates {
		if !graph.IsReExportNode(c) {
			out = append(out, c)
		}
	}
	return out
}

// nodeGoPackage returns the declaring Go package clause recorded on n, or "".
func nodeGoPackage(n *graph.Node) string {
	if n == nil || n.Meta == nil {
		return ""
	}
	pkg, _ := n.Meta[graph.MetaGoPackage].(string)
	return pkg
}

func goExternalTestPackage(filePath, pkg string) bool {
	return strings.HasSuffix(filePath, "_test.go") && strings.HasSuffix(pkg, "_test")
}

// goPackagesConflict reports whether two Go package clauses are both known and
// belong to different packages (such as foo and foo_test in the same folder).
func goPackagesConflict(callerPkg, targetPkg string) bool {
	return callerPkg != "" && targetPkg != "" && callerPkg != targetPkg
}

func (r *Resolver) goPackageForNode(n *graph.Node) string {
	if pkg := nodeGoPackage(n); pkg != "" {
		return pkg
	}
	if n != nil && n.FilePath != "" && n.FilePath != n.ID {
		return nodeGoPackage(r.cachedGetNode(n.FilePath))
	}
	return ""
}

func (r *Resolver) goPackageForEdge(e *graph.Edge) string {
	if e == nil {
		return ""
	}
	if pkg := nodeGoPackage(r.cachedGetNode(e.From)); pkg != "" {
		return pkg
	}
	if e.FilePath != "" && e.FilePath != e.From {
		return nodeGoPackage(r.cachedGetNode(e.FilePath))
	}
	return ""
}

// goImportPathMatchesDir reports whether a Go importPath declared in a file
// belonging to callerRepo targets targetDir.
func (r *Resolver) goImportPathMatchesDir(callerRepo, importPath, targetDir string) bool {
	if importPath == "" || targetDir == "" {
		return false
	}
	ownModule := r.goModules[callerRepo]
	if ownModule != "" {
		if importPath == ownModule || strings.HasPrefix(importPath, ownModule+"/") {
			rel := strings.TrimPrefix(importPath, ownModule)
			ownDir := callerRepo + rel
			if callerRepo == "" {
				ownDir = strings.TrimPrefix(rel, "/")
			}
			return ownDir == targetDir
		}
		return false
	}
	return dirMatchesImport(targetDir, importPath)
}

type goFileImports struct {
	repo        string
	paths, dirs map[string]bool // value is true for a dot import
}

// Read the file and its import nodes in one batch, never the functions,
// types or variables the same file contains. Keep negative answers too.
func (r *Resolver) readGoFileImports(file string) goFileImports {
	edges := r.callerOutEdges(file)
	ids := []string{file}
	for _, e := range edges {
		if e != nil && e.Kind == graph.EdgeContains && strings.HasPrefix(e.To, file+"::import::") {
			ids = append(ids, e.To)
		}
	}
	nodes := r.graph.GetNodesByIDs(ids)
	imports := goFileImports{paths: map[string]bool{}, dirs: map[string]bool{}}
	if n := nodes[file]; n != nil {
		imports.repo = n.RepoPrefix
	}
	dotLines := map[int]bool{}
	for _, e := range edges {
		if e == nil || e.Kind != graph.EdgeContains {
			continue
		}
		n := nodes[e.To]
		if n == nil || n.Kind != graph.KindImport {
			continue
		}
		dot := n.Meta["alias"] == "."
		if dot {
			dotLines[e.Line] = true
		}
		if path, _ := n.Meta["path"].(string); path != "" {
			imports.paths[path] = imports.paths[path] || dot
		}
	}
	for _, e := range edges {
		if e != nil && e.Kind == graph.EdgeImports && !graph.IsUnresolvedTarget(e.To) {
			dir := filePathDir(e.To)
			imports.dirs[dir] = imports.dirs[dir] || dotLines[e.Line]
		}
	}
	return imports
}

func (r *Resolver) goFileImportsDir(file, targetDir string, dotOnly bool) bool {
	if file == "" || targetDir == "" {
		return false
	}
	get, ok := r.goImportsByFile.Load(file)
	if !ok {
		get, _ = r.goImportsByFile.LoadOrStore(file, sync.OnceValue(func() goFileImports { return r.readGoFileImports(file) }))
	}
	imports := get.(func() goFileImports)()
	if dot, ok := imports.dirs[targetDir]; ok && (!dotOnly || dot) {
		return true
	}
	for path, dot := range imports.paths {
		if (!dotOnly || dot) && r.goImportPathMatchesDir(imports.repo, path, targetDir) {
			return true
		}
	}
	return false
}

func (r *Resolver) goFileDotImportsDir(filePath, targetDir string) bool {
	return r.goFileImportsDir(filePath, targetDir, true)
}

func (r *Resolver) goFileExplicitlyImportsDir(filePath, targetDir string) bool {
	return r.goFileImportsDir(filePath, targetDir, false)
}

// bareGoNameMeansInPackage reports whether e's target, if it is a bare name in a Go
// file, can mean the function or method n. A method needs a receiver:
// `append(ids, id)` is the builtin, whatever methods named append there are,
// and `wait` passed to a call is the caller's own variable. A function of
// another package (including a different Go package clause in the same folder,
// such as foo vs foo_test) needs that package's name or a dot import, which
// reaches exported ones. An external test package is never importable.
// Cross-folder exported candidates stay for links a save parks (`pkg.Load()`
// waits as `Load` while the file of Load is replaced), and the cross-package
// guard checks them. It does not see data flow, whose links never wait:
// bindDataflowCalleeEdge gives an argument the function its call reached.
func bareGoNameMeansInPackage(
	e *graph.Edge, name string, n *graph.Node,
	callerPkg, targetPkg string,
	dotImportsSameDir func(filePath, targetDir string) bool,
) bool {
	if n.Kind != graph.KindFunction && n.Kind != graph.KindMethod || !strings.HasSuffix(e.FilePath, ".go") || !isGoIdentifier(name) {
		return true
	}
	if n.Kind != graph.KindFunction {
		return false
	}
	sameDir := filePathDir(n.FilePath) == filePathDir(e.FilePath)
	conflict := goPackagesConflict(callerPkg, targetPkg)
	if sameDir && !conflict {
		return true
	}
	// An external *_test package cannot be imported by any other Go package.
	if conflict && goExternalTestPackage(n.FilePath, targetPkg) {
		return false
	}
	if !isExportedGoName(name) || !graph.IsResolvableRefEdge(e.Kind) {
		return false
	}
	if sameDir {
		return graph.HasRestubProvenance(e) || (dotImportsSameDir != nil && dotImportsSameDir(e.FilePath, filePathDir(n.FilePath)))
	}
	return true
}

func (r *Resolver) bareGoNameMeans(e *graph.Edge, name, callerGoPkg string, n *graph.Node) bool {
	if n.Kind != graph.KindFunction && n.Kind != graph.KindMethod || !strings.HasSuffix(e.FilePath, ".go") || !isGoIdentifier(name) {
		return true
	}
	return bareGoNameMeansInPackage(e, name, n, callerGoPkg, r.goPackageForNode(n), r.goFileDotImportsDir)
}

// pickTopLevelValueCallee returns the variable/constant candidate a JS/TS
// call edge may bind to when no function/method candidate matched: only a
// top-level symbol (ID == <file>::<name>, i.e. not a local or an object
// member) is eligible, same-directory candidates win, and ambiguity at
// either tier returns nil so no false edge lands.
func pickTopLevelValueCallee(candidates []*graph.Node, funcName, callerDir string, dirFor func(string) string) *graph.Node {
	var sameDir, repoWide *graph.Node
	sameDirAmbiguous, repoAmbiguous := false, false
	for _, c := range candidates {
		if c.Kind != graph.KindVariable && c.Kind != graph.KindConstant {
			continue
		}
		if c.ID != c.FilePath+"::"+funcName {
			continue // nested/local binding — not a top-level value
		}
		if dirFor(c.FilePath) == callerDir {
			if sameDir != nil {
				sameDirAmbiguous = true
			} else {
				sameDir = c
			}
		}
		if repoWide != nil {
			repoAmbiguous = true
		} else {
			repoWide = c
		}
	}
	if sameDir != nil && !sameDirAmbiguous {
		return sameDir
	}
	if repoWide != nil && !repoAmbiguous {
		return repoWide
	}
	return nil
}

// resolveTypeOrFunc resolves unresolved edges that could be either a type
// reference (composite literal, type assertion) or a function reference.
// It first tries to match a type/interface node, then falls back to functions.
// Candidates are restricted to the caller's own repo — a cross-repo
// match here would be a name-only guess; CrossRepoResolver handles the
// genuine cross-repo case with import-reachability evidence.
func (r *Resolver) resolveTypeOrFunc(e *graph.Edge, name string, stats *ResolveStats) {
	if raw, ok := e.Meta["rust_value_path"].(string); ok {
		if raw == "" {
			raw = graph.UnresolvedName(e.To)
		}
		if target, proven := r.rustValueTarget(e, raw); target != nil {
			bindRustValue(e, raw, target)
			e.Origin, e.Confidence = graph.OriginASTResolved, 0.9
			if !proven {
				e.Origin, e.Confidence = graph.OriginASTInferred, 0.7
			}
			e.ConfidenceLabel = graph.ConfidenceLabelFor(e.Kind, e.Confidence)
			stats.Resolved++
		} else {
			stats.Unresolved++
		}
		return // no basename or function fallback for a value path
	}
	callerRepo := r.callerRepoPrefix(e)
	if e.Kind == graph.EdgeInstantiates {
		if target := r.imbaImportedType(e.FilePath, name); target != nil && target.RepoPrefix == callerRepo {
			e.To = target.ID
			stats.Resolved++
			return
		}
	}
	candidates, aliased := r.phpAliasTypeCandidates(e, name, callerRepo)
	if !aliased {
		candidates = r.cachedFindNodesByNameInRepoForEdge(name, callerRepo, e)
	}
	candidates = r.dropRustExampleCandidates(callerRepo, e.FilePath, candidates)
	if len(candidates) == 0 {
		stats.Unresolved++
		return
	}

	callerDir := r.dirFor(e.FilePath)

	// PHP: narrow to the namespace the source actually names before ranking.
	// `new User()` in a file that imports App\Models\User must not land on
	// App\Entities\User just because it sorts better. See
	// phpNarrowByTargetFQN — narrowing only, never a loss.
	if narrowed := phpNarrowByTargetFQN(e, candidates); len(narrowed) > 0 {
		candidates = narrowed
	}

	// C#: narrow to the namespaces the file imports or encloses — same
	// narrowing-only contract as the PHP pass above. See csharp_ns_narrow.go.
	if narrowed := r.csharpNarrowByNamespace(e, candidates); len(narrowed) > 0 {
		candidates = narrowed
	}

	// Java: an import of exactly this name decides. The type it names may be
	// outside the repository, and then no candidate is left.
	if candidates = r.javaKeepImportedType(e, name, candidates); len(candidates) == 0 {
		stats.Unresolved++
		return
	}

	// Land the edge on the canonical type/interface definition (real,
	// exported, top-level, non-test), preferring same-package only as a
	// tiebreak. See bestTypeCandidate / resolveTypeRef for the rationale:
	// without this an instantiate / reference edge for a widely-imported
	// or builder-pattern type lands on whichever same-named rival sorts
	// first, hiding all usage from the canonical definition node.
	if best := bestTypeCandidate(candidates, callerDir); best != nil {
		e.To = best.ID
		stats.Resolved++
		return
	}

	// If no type found, try as function (e.g., bare function name passed as value).
	isGoCaller := strings.HasSuffix(e.FilePath, ".go")
	var callerGoPkg string
	if isGoCaller {
		callerGoPkg = r.goPackageForEdge(e)
	}
	for _, c := range candidates {
		if (c.Kind == graph.KindFunction || c.Kind == graph.KindMethod) && r.bareGoNameMeans(e, name, callerGoPkg, c) {
			if r.dirFor(c.FilePath) == callerDir && (!isGoCaller || !goPackagesConflict(callerGoPkg, r.goPackageForNode(c))) {
				e.To = c.ID
				stats.Resolved++
				return
			}
		}
	}
	for _, c := range candidates {
		if (c.Kind == graph.KindFunction || c.Kind == graph.KindMethod) && r.bareGoNameMeans(e, name, callerGoPkg, c) {
			e.To = c.ID
			stats.Resolved++
			return
		}
	}

	stats.Unresolved++
}

// resolveTypeRef resolves an extends / implements / composes edge to a
// type or interface node. It never accepts a function or method
// candidate — a type-hierarchy edge whose target is a function is
// always a misresolution (the bug that let `type EdgeKind string`
// "extend" a method named `string`). Candidates are restricted to the
// caller's own repo; a genuine cross-repo supertype is left unresolved
// for CrossRepoResolver.
func (r *Resolver) resolveTypeRef(e *graph.Edge, name string, stats *ResolveStats) {
	// A selector-shaped target (`*.Base`, from an embedded `pkg.Base`)
	// carries no usable package qualifier once it reaches here — strip
	// the `*.` and resolve on the bare type name.
	name = strings.TrimPrefix(name, "*.")
	callerRepo := r.callerRepoPrefix(e)
	candidates, aliased := r.phpAliasTypeCandidates(e, name, callerRepo)
	if !aliased {
		candidates = r.cachedFindNodesByNameInRepoForEdge(name, callerRepo, e)
	}
	candidates = r.dropRustExampleCandidates(callerRepo, e.FilePath, candidates)
	if len(candidates) == 0 {
		stats.Unresolved++
		return
	}
	callerDir := r.dirFor(e.FilePath)

	// PHP: the extractor recorded the fully-qualified name the source names,
	// resolved through the file's `use` imports. Narrowing to the candidates
	// declared under that namespace is the difference between `App\Models\User`
	// and `App\Entities\User`, which the bare name cannot tell apart. Narrowing
	// only — when no candidate matches, the full set is ranked as before, so
	// this can sharpen a binding but never lose one.
	if narrowed := phpNarrowByTargetFQN(e, candidates); len(narrowed) > 0 {
		candidates = narrowed
	}

	// C#: narrow to the namespaces the file imports or encloses — same
	// narrowing-only contract as the PHP pass above. See csharp_ns_narrow.go.
	if narrowed := r.csharpNarrowByNamespace(e, candidates); len(narrowed) > 0 {
		candidates = narrowed
	}

	// Java: an import of exactly this name decides. The type it names may be
	// outside the repository, and then no candidate is left.
	if candidates = r.javaKeepImportedType(e, name, candidates); len(candidates) == 0 {
		stats.Unresolved++
		return
	}

	if spec, _ := e.Meta[graph.ParentImportMeta].(string); spec != "" && len(candidates) > 1 {
		if narrowed := r.importedParentTypes(e.FilePath, callerRepo, spec, candidates); len(narrowed) > 0 {
			candidates = narrowed
		}
	}

	if parent := r.sameFileParent(e, name, candidates); parent != nil {
		e.To = parent.ID
		stats.Resolved++
		return
	}

	// A bare Go parent can only name a type of the caller's package (or one
	// exported by a dot-imported package). In particular, p and p_test may
	// share a directory, but the latter cannot refer to p's type without a
	// qualifier; leave the edge open when that declaration is absent.
	if e.Meta[graph.GoBareParentMeta] == true && strings.HasSuffix(e.FilePath, ".go") {
		if callerPkg := r.goPackageForEdge(e); callerPkg != "" {
			var visible []*graph.Node
			for _, c := range candidates {
				if c.Kind != graph.KindType && c.Kind != graph.KindInterface {
					continue
				}
				targetDir, targetPkg := r.dirFor(c.FilePath), r.goPackageForNode(c)
				if targetDir == callerDir && !goPackagesConflict(callerPkg, targetPkg) {
					visible = append(visible, c)
					continue
				}
				if isExportedGoName(name) && !goExternalTestPackage(c.FilePath, targetPkg) &&
					r.goFileDotImportsDir(e.FilePath, targetDir) {
					visible = append(visible, c)
				}
			}
			if len(visible) == 0 {
				stats.Unresolved++
				return
			}
			candidates = visible
		}
	}

	// Land the edge on the canonical type/interface definition. The
	// ranker prefers a real, exported, top-level, non-test definition
	// over same-named rivals (external stubs, test/mock defs, private or
	// nested member types), with same-package proximity folded in only as
	// a tiebreak — so a same-directory test/stub no longer steals the
	// edge from a cross-directory canonical def (the bug that made
	// widely-imported and builder-pattern types look unused).
	if best := r.possibleParent(e, name, callerRepo, bestTypeCandidate(candidates, callerDir)); best != nil {
		e.To = best.ID
		stats.Resolved++
		return
	}
	stats.Unresolved++
}

// Rank only types in the explicitly imported module when possible. An
// external, missing or moved module must not discard the ordinary fallback.
func (r *Resolver) importedParentTypes(file, repo, spec string, candidates []*graph.Node) []*graph.Node {
	var matches func(string) bool
	switch {
	case isJSTSPath(file):
		target := resolveJSTSImportTarget(r.requireGetNode, r.pathAlias, file, spec)
		if target == "" {
			return nil
		}
		matches = func(path string) bool { return path == target }
	case isPythonSourcePath(file):
		if spec == graph.ParentInOwnFile {
			matches = func(path string) bool { return path == file }
			break
		}
		if stem, relative := strings.CutPrefix(spec, graph.PyRelativeReexportSource); relative {
			if repo != "" {
				stem = repo + "/" + stem
			}
			matches = func(path string) bool {
				return path == stem+".py" || path == stem+".pyi" || path == stem+"/__init__.py" || path == stem+"/__init__.pyi"
			}
			break
		}
		matches = func(path string) bool { return pythonModuleFileMatches(path, spec) }
	case strings.HasSuffix(file, ".go"):
		matches = func(path string) bool {
			return r.goImportPathMatchesDir(repo, spec, filePathDir(path))
		}
	default:
		return nil
	}
	var narrowed []*graph.Node
	for _, c := range candidates {
		if (c.Kind == graph.KindType || c.Kind == graph.KindInterface) && matches(c.FilePath) {
			narrowed = append(narrowed, c)
		}
	}
	return narrowed
}

// resolveFieldRef lands an EdgeWrites/EdgeReads edge on a KindField
// node when the receiver type is known. Returns true when a field
// candidate was picked, or when the edge is left unresolved on purpose
// because the same-directory fallback is ambiguous — caller falls back
// to method resolution otherwise (handles cases where the extractor
// labelled the edge as a write but the runtime target is actually a
// method/property).
func (r *Resolver) resolveFieldRef(e *graph.Edge, fieldName string, stats *ResolveStats) bool {
	receiverType := edgeReceiverType(e)
	candidates := r.cachedFindNodesByNameInRepoForEdge(fieldName, r.callerRepoPrefix(e), e)
	if len(candidates) == 0 {
		return false
	}
	callerDir := r.dirFor(e.FilePath)

	// Pass 1: same-directory + exact-receiver-type field.
	if receiverType != "" {
		for _, c := range candidates {
			if c.Kind == graph.KindField &&
				r.dirFor(c.FilePath) == callerDir &&
				nodeReceiverType(c) == receiverType {
				e.To = c.ID
				e.Confidence = 0.95
				stats.Resolved++
				return true
			}
		}
		// Pass 2: exact-receiver-type field, any directory.
		for _, c := range candidates {
			if c.Kind == graph.KindField && nodeReceiverType(c) == receiverType {
				e.To = c.ID
				e.Confidence = 0.85
				stats.Resolved++
				return true
			}
		}
	}

	// Pass 3: caller is a method on type T, prefer a same-T field.
	if callerNode := r.cachedGetNode(e.From); callerNode != nil && callerNode.Kind == graph.KindMethod {
		callerRecv := nodeReceiverType(callerNode)
		packageScope := func(n *graph.Node) string {
			if scope := scopePkgOf(n); scope != "" {
				return scope
			}
			if n.Language == "go" && n.FilePath != "" {
				return r.dirFor(n.FilePath)
			}
			return ""
		}
		callerScope := packageScope(callerNode)
		if callerRecv != "" && (callerNode.Language != "go" || callerNode.FilePath != "") {
			for _, c := range candidates {
				if c.Kind == graph.KindField && nodeReceiverType(c) == callerRecv &&
					c.Language == callerNode.Language && packageScope(c) == callerScope &&
					(c.Language != "go" || c.FilePath != "") {
					e.To = c.ID
					e.Confidence = 0.85
					stats.Resolved++
					return true
				}
			}
		}
	}

	// Pass 4: same-directory field of any owner type — last resort
	// before falling through to method resolution. A directory match alone
	// cannot choose between two Go fields of this name: the edge stays
	// unresolved rather than landing on whichever was found first, and
	// does not fall through to a same-named method either, unless the
	// receiver type is known.
	var local *graph.Node
	goFields := 0
	localGoFieldID := ""
	for _, c := range candidates {
		if c.Kind != graph.KindField || r.dirFor(c.FilePath) != callerDir {
			continue
		}
		if local == nil {
			local = c
		}
		if c.Language == "go" {
			goFields++
			localGoFieldID = c.ID
		}
	}
	// A sparse layer carries only its change set and context, so a second
	// same-folder field may live only in the layer below. Count it before
	// accepting the one candidate this pass read; the same declaration seen
	// in both layers counts once. Only Go fields use this fallback: when the
	// pass has no Go field candidate (goFields == 0), the folder's only field
	// belongs to another language and binds as before. When the batched lookup
	// did not cover this pass (name cap, read failure, or no prefetch), treat
	// the Go candidate as ambiguous so an unknown-receiver read stays
	// unresolved instead of binding the one candidate the pass happened to
	// carry.
	if local != nil && goFields == 1 && r.lowerLayerFields != nil {
		below, available := r.lowerLayerGoFields(r.callerRepoPrefix(e), fieldName)
		if !available {
			goFields = 2
		} else {
			for _, c := range below {
				if r.dirFor(c.FilePath) != callerDir || c.ID == localGoFieldID {
					continue
				}
				goFields++
				if goFields > 1 {
					break
				}
			}
		}
	}
	if goFields > 1 {
		if receiverType != "" {
			// A known receiver may name a method of that type: let method
			// resolution decide instead of refusing here.
			return false
		}
		stats.Unresolved++
		return true
	}
	if local != nil {
		e.To = local.ID
		e.Confidence = 0.6
		stats.Resolved++
		return true
	}
	return false
}

func (r *Resolver) resolveMethodCall(e *graph.Edge, methodName string, stats *ResolveStats) {
	if r.resolveLuaModuleCall(e, methodName, stats) {
		return
	}
	if pythonBuiltinReceiverCall(e) {
		if !r.applyBuiltinIfKnown(e, methodName, stats) {
			stats.Unresolved++
		}
		return
	}
	if e.Kind == graph.EdgeCalls && strings.HasSuffix(e.FilePath, ".rs") {
		// Only a unique local owner is conclusive here. Leave aliases,
		// trait bounds and chains to Rust scope, never to locality guesses.
		if target := r.rustLocalReceiverMethod(e, methodName); target != nil {
			e.To, e.Origin, e.Confidence = target.ID, graph.OriginASTResolved, 0.95
			stats.Resolved++
		} else if target := r.rustOnlyMethodNamed(e, methodName); target != nil {
			e.To, e.Origin, e.Confidence = target.ID, graph.OriginASTInferred, 0.6
			stats.Resolved++
		} else {
			stats.Unresolved++
		}
		return
	}
	if _, ok := rustAsyncReceiverExpr(e); ok {
		// Rust scope resolution proves the awaited chain hop by hop. A
		// name match here could credit a same-named decoy method.
		stats.Unresolved++
		return
	}
	if phpEdgeMetaString(e, "php_property_path") != "" && phpTypedReceiverCaller(r.cachedGetNode(e.From)) {
		target, known := r.phpPropertyCallTarget(e, methodName)
		if target != nil {
			e.To, e.Origin, e.Confidence = target.ID, graph.OriginASTResolved, 0.95
			stats.Resolved++
			return
		}
		if known {
			stats.Unresolved++
			return
		}
	}
	if phpEdgeMetaString(e, "receiver_fqn") != "" && phpTypedReceiverCaller(r.cachedGetNode(e.From)) {
		if target := r.phpReceiverMethod(e, methodName); target != nil {
			e.To = target.ID
			e.Origin = graph.OriginASTResolved
			e.Confidence = 0.95
			stats.Resolved++
		} else {
			stats.Unresolved++
		}
		return
	}
	if target := r.rubyRequiredReceiver(e, methodName); target != nil {
		e.To, e.Origin, e.Confidence = target.ID, graph.OriginASTInferred, 0.8
		stats.Resolved++
		return
	}
	if r.rubyCoreReceiverWithoutOwner(e) {
		stats.Unresolved++
		return
	}
	// Same-repo gate first: the per-repo Resolver never resolves a
	// method call across a repo boundary by name. A cross-repo method
	// call is left unresolved for CrossRepoResolver, which carries the
	// import-reachability + workspace-boundary evidence.
	rawCandidates := r.cachedFindNodesByNameInRepoForEdge(methodName, r.callerRepoPrefix(e), e)
	if len(rawCandidates) == 0 {
		if r.applyBuiltinIfKnown(e, methodName, stats) {
			return
		}
		stats.Unresolved++
		return
	}
	rawCandidates = r.dropRustExampleCandidates(r.callerRepoPrefix(e), e.FilePath, rawCandidates)
	if len(rawCandidates) == 0 {
		stats.Unresolved++
		return
	}
	if r.resolveKotlinImport(e, rawCandidates, stats) {
		return
	}

	if r.resolveCppTemporaryCall(e, rawCandidates, stats) {
		return
	}

	rawCandidates = r.withMethodsBelow(e, methodName, rawCandidates)
	if rawCandidates = cppTakingArgs(scopePositionalArgHints(e.Meta), rawCandidates); len(rawCandidates) == 0 {
		stats.Unresolved++
		return
	}

	// Pass 0: import-reachability filter. Drop candidates whose package
	// the caller's file does not import (or sit in). This collapses
	// most cross-package name collisions before any later pass has to
	// guess. The filter is conservative — when the index is missing or
	// would empty the list, the original candidates pass through.
	candidates := r.filterByReachability(e.FilePath, rawCandidates)

	// #559: consult applicability before any pick. C# call edges carry
	// arg_count / type_arg_count and candidates carry parameter stamps,
	// so narrowing here lets every tier below — the exact-type passes
	// and the fallbacks alike — see only overloads the call site could
	// invoke. Edges without the stamps (every other language) pass
	// through untouched, and a filter that would empty a set keeps it.
	rawCandidates = csharpNarrowMethodByApplicability(e, rawCandidates)
	candidates = csharpNarrowMethodByApplicability(e, candidates)

	// Per-language scope rule lands binding when its evidence is
	// strong (C static / C++ namespace + ADL / Java enclosing class /
	// PHP parent::/self::/namespace). Empty return falls through to
	// the existing receiver-type cascade unchanged.
	if pick := r.preferScopeCandidate(e, methodName, candidates); pick != nil {
		e.To = pick.ID
		e.Origin = graph.OriginASTResolved
		e.Confidence = 0.92
		if e.Meta == nil {
			e.Meta = map[string]any{}
		}
		e.Meta["resolution"] = "scope"
		stats.Resolved++
		return
	}

	// PHP parent:: calls must bind through the ancestor chain, never through
	// the caller's receiver or a same-directory guess. If the scope rule could
	// not bind (including when reachability hid the parent), leave the call for
	// resolvePHPOverrideDispatch; an external parent must stay unresolved.
	if scopeMetaString(e.Meta, MetaScopeKind) == ScopeKindParent {
		if caller := r.cachedGetNode(e.From); phpTypedReceiverCaller(caller) {
			stats.Unresolved++
			return
		}
	}

	callerDir := r.dirFor(e.FilePath)
	receiverType := edgeReceiverType(e)
	typeHasMethod := false
	if constructed := r.goConstructedType(e); constructed != "" {
		receiverType = constructed
	} else if goStdlibReceiver(e) {
		if !r.applyBuiltinIfKnown(e, methodName, stats) {
			stats.Unresolved++
		}
		return
	}

	// If we have a type hint, try exact type match first. These passes scan
	// the UNFILTERED candidate set: a receiver typed as T binds to T's method
	// regardless of whether the caller's file imports T's package. Import-
	// reachability filtering can drop the receiver's own type when it lives in
	// a sibling Maven directory (src/main vs src/test) the caller never
	// imports, leaving a same-named method in the caller's own class as the
	// only survivor — so the exact-type match must see every candidate, not
	// just the reachable ones.
	if receiverType != "" {
		// An exact receiver-type match is structural evidence — the
		// receiver's type is known and the method belongs to it — so it
		// resolves at ast_resolved (not the name-only ast_inferred tier the
		// cross-package guard reverts) and does not need import-reachability
		// corroboration, which Rust re-exports and unsplit `use a::{b, c}`
		// import groups routinely leave unresolved.
		// Pass 1: same-directory + exact type match (highest confidence).
		// When the extractor marked the receiver as the caller's own class
		// (receiver_self: Python `self.helper()` / `cls.helper()`), the
		// method in the caller's own file wins. Otherwise, for a Python
		// caller, same-named classes in sibling modules are different
		// classes: when two or more modules of the directory declare the
		// method on that type name, the match is ambiguous and the call
		// stays unresolved rather than binding to whichever came first. A
		// stub and its implementation (state.pyi, state.py) are one module.
		// The caller's own module
		// counts as one of them here, because the type name may have been
		// written qualified (`beta.State`) and stamped bare. Other languages
		// keep the first match: Go and C-family types legitimately spread
		// one type's methods across the files of a directory (build-tag
		// variants, header and source), and Rust impl blocks may sit in
		// sibling files.
		ownClass, _ := e.Meta["receiver_self"].(bool)
		var dirMatch *graph.Node
		dirModules := map[string]bool{}
		for _, c := range rawCandidates {
			if c.Kind != graph.KindMethod ||
				r.dirFor(c.FilePath) != callerDir ||
				nodeReceiverType(c) != receiverType {
				continue
			}
			if ownClass && c.FilePath == e.FilePath {
				dirMatch = c
				dirModules = map[string]bool{c.FilePath: true}
				break
			}
			if dirMatch == nil {
				dirMatch = c
			}
			dirModules[pythonModuleKey(c.FilePath)] = true
		}
		if dirMatch != nil {
			if len(dirModules) > 1 && isPythonSourcePath(e.FilePath) {
				stats.Unresolved++
				return
			}
			e.To = dirMatch.ID
			e.Confidence = 0.95
			e.Origin = graph.OriginASTResolved
			stats.Resolved++
			return
		}
		// Pass 2: exact type match, any directory, over the UNFILTERED
		// candidate set. Overloads are one method. Of several types with this
		// name, the caller's file must see exactly one (so a same-named type
		// in another package is never mis-picked).
		var named []*graph.Node
		for _, c := range rawCandidates {
			if c.Kind == graph.KindMethod && nodeReceiverType(c) == receiverType {
				named = append(named, c)
			}
		}
		typeHasMethod = len(named) > 0
		if exact := r.methodOfVisibleType(e, named); exact != nil {
			e.To = exact.ID
			e.Confidence = 0.85
			e.Origin = graph.OriginASTResolved
			if len(named) > 1 {
				e.Meta["resolution"] = graph.ResolutionFirstOverload
			}
			stats.Resolved++
			return
		}
		// Pass 2b: DI useClass binding. When receiver_type is an
		// abstract/base class that has no method of this name (Passes
		// 1 and 2 found nothing), look for a `provides_for: <type>`
		// edge in the graph — that tells us which concrete class a
		// @Module has bound this abstract to. Prefer candidate methods
		// on that concrete. Without this, the final name-only fallback
		// picks the first implementer alphabetically, which produced
		// SmsNotifier.notify instead of the module-bound EmailNotifier
		// on the NestJS DI fixture.
		if bound := r.boundImplsFor(receiverType); len(bound) > 0 {
			for _, c := range candidates {
				if c.Kind != graph.KindMethod {
					continue
				}
				recv := nodeReceiverType(c)
				if _, ok := bound[recv]; !ok {
					continue
				}
				e.To = c.ID
				e.Confidence = 0.9
				if e.Meta == nil {
					e.Meta = map[string]any{}
				}
				e.Meta["resolution"] = "useClass_binding"
				stats.Resolved++
				return
			}
		}
	}

	// PHP: a receiver typed as a class this repo DEFINES, whose type declares
	// no method of this name, is calling something it INHERITS. Neither
	// fallback below can express that, and both actively mis-bind it.
	//
	// The caller-receiver fallback would answer `$this->handler->setFormatter()`
	// inside BufferHandler::setFormatter with BufferHandler::setFormatter — the
	// caller itself — because it only asks whether the CALLER's class has a
	// method of that name, and the stated receiver (HandlerInterface) is a
	// different type entirely. The locality fallback then picks by directory
	// adjacency, and a PHP package is one directory holding every sibling
	// implementation of an interface, so `$this->getFormatter()` inside
	// AmqpHandler lands on whichever sibling handler sorts first.
	//
	// Leave the edge for resolvePHPOverrideDispatch, which walks the class
	// hierarchy from the stated receiver and binds the nearest declaration.
	// Gated on the receiver being in-repo: when it names a vendor class the
	// hierarchy is not in the graph either, so withholding the fallbacks would
	// only lose the edge without anywhere better to put it.
	if receiverType != "" &&
		r.hasInRepoType(phpBaseTypeName(receiverType), r.callerRepoPrefix(e)) {
		if caller := r.cachedGetNode(e.From); phpTypedReceiverCaller(caller) {
			stats.Unresolved++
			return
		}
	}

	// The receiver type is known but doesn't declare the method, so look for the
	// nearest parent that does. Like the exact-type passes, this needs no import
	// evidence: the caller's file rarely imports the parent.
	if receiverType != "" && !typeHasMethod {
		if inherited := r.inheritedMethod(e, receiverType, rawCandidates); inherited != nil {
			e.To = inherited.ID
			e.Confidence = 0.85
			e.Origin = graph.OriginASTResolved
			stats.Resolved++
			return
		}
	}

	// Fallback: infer receiver type from the caller node.
	// If the caller is a method on type X and there's a candidate method on
	// type X with the same name, prefer it.  This handles e.extractFunctions()
	// where the type env doesn't have a hint for parameter-bound receivers.
	//
	// C# member calls are exempt: a member_call edge still untyped here has
	// an explicit receiver that is NOT this/base (those carry receiver_type
	// from extraction) — a field, parameter, or an expression the tenv
	// couldn't type. Whether the CALLER's class declares a same-named method
	// says nothing about such a receiver, and on facade classes that wrap a
	// same-named repository method this fallback bound the call to the
	// calling method ITSELF (the PHP shield above exists for the identical
	// failure). Leave the site for the extension/locality tiers and
	// semantic enrichment.
	//
	// A Go call split off beside a same-line call of its name
	// (graph.CoReceiverSplitMeta) may take a method of the caller's type, but
	// not the calling method itself: the call's receiver is another value on
	// the line (#3591).
	memberCall, _ := e.Meta["member_call"].(bool)
	notSelf := func(c *graph.Node) bool { return c.ID != e.From || !graph.CoReceiverSplit(e) }
	callerNode := r.cachedGetNode(e.From)
	if callerNode != nil && callerNode.Kind == graph.KindMethod && !memberCall {
		callerRecv := nodeReceiverType(callerNode)
		if callerRecv != "" {
			// Same receiver type + same directory = very high confidence.
			for _, c := range candidates {
				if c.Kind == graph.KindMethod && notSelf(c) &&
					r.dirFor(c.FilePath) == callerDir &&
					nodeReceiverType(c) == callerRecv {
					e.To = c.ID
					e.Confidence = 0.9
					stats.Resolved++
					return
				}
			}
			// Same receiver type, any directory.
			for _, c := range candidates {
				if c.Kind == graph.KindMethod && notSelf(c) && nodeReceiverType(c) == callerRecv {
					e.To = c.ID
					e.Confidence = 0.8
					stats.Resolved++
					return
				}
			}
		}
	}

	// C# extension methods: an `x.Foo()` with no matching instance or
	// interface member Foo may be a call to a `static Foo(this X x)`
	// extension. Bind precisely (typed match, else unambiguous name);
	// ambiguous stays unresolved rather than misattributing to a same-name
	// method on an unrelated type.
	if r.tryBindCSharpExtension(e, methodName, receiverType, rawCandidates, stats) {
		return
	}

	// Locality fallback (replaces the previous alphabetical name-only
	// pick). At this point candidates have survived Pass 0 — they all
	// live in packages reachable from the caller. Prefer in this order:
	//
	//   1. Method, same directory  — same package, definitely reachable.
	//   2. Method, any reachable directory  — exactly one survivor: take it.
	//   3. Method, any reachable directory  — multiple survivors: see below.
	//   4. Function, same directory  — pkg.Func() calls land here too.
	//   5. Function, any reachable directory  — same logic as methods.
	//
	// When step 3 finds multiple methods, we prefer the same-package one
	// (locality bias is stronger than any cross-package signal we have
	// without LSP). If no candidate is same-package, we still take the
	// first reachable one — Pass 0 already guaranteed reachability, so
	// this is no longer an arbitrary alphabetical choice across the
	// whole graph but a choice within the caller's import closure.
	var sameDirMethod, sameDirFunc, anyMethod, anyFunc *graph.Node
	methodCount := 0
	// A Python attribute call on an object never lands on a free function
	// (see pythonObjectReceiverCall); only a module-qualified call may. Nor does a
	// Rust call that a save has parked and that led to a method (rustCallOnValue),
	// nor a Go call beside a same-line call of its name that bound through
	// its receiver type (graph.CoReceiverSplitMeta).
	onObject := pythonObjectReceiverCall(e) || rustCallOnValue(e) || graph.CoReceiverSplit(e)
	for _, c := range candidates {
		// Extension methods are bound only by the type-directed extension
		// rule above; a locality guess must never pick one, which would
		// misattribute `x.Foo()` to an unrelated extension named Foo.
		if isCSharpExtension(c) {
			continue
		}
		// A member call never locality-binds to the calling method itself:
		// `x.Foo()` inside Foo is the facade shape wrapping a same-named
		// member on x, not recursion — self-recursion through `this`
		// carries receiver_type and resolves in the typed passes above. Nor
		// does a Go call split off beside a call of its name (see above).
		if memberCall && c.ID == e.From || !notSelf(c) {
			continue
		}
		switch c.Kind {
		case graph.KindMethod:
			methodCount++
			if r.dirFor(c.FilePath) == callerDir && sameDirMethod == nil {
				sameDirMethod = c
			}
			if anyMethod == nil {
				anyMethod = c
			}
		case graph.KindFunction:
			if onObject {
				continue
			}
			if r.dirFor(c.FilePath) == callerDir && sameDirFunc == nil {
				sameDirFunc = c
			}
			if anyFunc == nil {
				anyFunc = c
			}
		}
	}

	receiverIsInterface := methodCount > 1 && r.receiverIsInterface(e, receiverType)

	// Without receiver evidence, more than one reachable method is ambiguous.
	// Preserve the unresolved placeholder instead of inventing a caller for an
	// arbitrary same-named method. A receiver type is only evidence when it
	// declares a method of this name or is an interface the candidates may
	// implement. A library type is neither.
	if methodCount > 1 && !typeHasMethod && !receiverIsInterface {
		stats.Unresolved++
		return
	}

	// Interface-dispatch annotation: when the receiver type names a
	// graph interface and multiple reachable methods of this name
	// exist, every candidate is a legal runtime target. Mark the edge
	// so downstream consumers don't treat the picked target as
	// definitive. Done before the locality picks so it applies whether
	// the chosen target lands in the same-dir or any-dir bucket.
	if receiverIsInterface {
		if e.Meta == nil {
			e.Meta = map[string]any{}
		}
		e.Meta["dispatch"] = "interface"
		// The pick below is a locality heuristic over legal runtime
		// targets — no language server verified it. Stamping the LSP
		// dispatch tier here let a guessed winner masquerade as
		// semantic-provider evidence and poisoned min_tier filtering;
		// ast_inferred is what this actually is. The LSP hierarchy
		// pass upgrades (or fans out) the truly verified sites.
		e.Origin = graph.OriginASTInferred
	}

	// A member call with exactly one method candidate for the name is a
	// grounded inference, not a text-grade guess: there is nowhere else it
	// could bind. Lift it to the ast_inferred tier so min_tier filtering and
	// the cross-package guard treat it as the resolved target it is (the guard's
	// lone-definition exception keeps it from being reverted). Limited to the
	// class-dispatch languages — see loneMemberLang.
	if methodCount == 1 && anyMethod != nil && loneMemberLang(anyMethod.Language) && e.Origin == "" {
		e.Origin = graph.OriginASTInferred
		if e.Confidence == 0 {
			e.Confidence = 0.7
		}
	}

	// Every locality-fallback pick is a name-only guess: no receiver-type
	// evidence tied the call to this method/function, only same-name +
	// reachability. Tag it text_matched (unless the interface-dispatch or
	// Java lone-definition branch above already stamped a tier) so
	// redundant-text suppression drops it once a language server confirms the
	// real target — a common method name like `Get` otherwise fans a call to
	// every same-named method in the package. (Free-function calls resolve in
	// resolveFunctionCall, whose same-directory pick stays untagged.)
	if sameDirMethod != nil {
		e.To = sameDirMethod.ID
		if e.Origin == "" {
			e.Origin = graph.OriginTextMatched
		}
		stats.Resolved++
		return
	}
	if anyMethod != nil {
		e.To = anyMethod.ID
		if e.Origin == "" {
			e.Origin = graph.OriginTextMatched
		}
		stats.Resolved++
		return
	}
	if sameDirFunc != nil {
		e.To = sameDirFunc.ID
		if e.Origin == "" {
			e.Origin = graph.OriginTextMatched
		}
		stats.Resolved++
		return
	}
	if anyFunc != nil {
		e.To = anyFunc.ID
		if e.Origin == "" {
			e.Origin = graph.OriginTextMatched
		}
		stats.Resolved++
		return
	}

	// Name matched something, but not in a way we accepted. Give the
	// built-in classifier a chance before declaring the edge dead —
	// `arr.push` on an Array may also match an unrelated `push` method
	// elsewhere in the graph, in which case we'd rather label it as a
	// built-in than silently misresolve.
	if r.applyBuiltinIfKnown(e, methodName, stats) {
		return
	}
	stats.Unresolved++
}

// receiverIsInterface returns true when the named receiver type
// resolves to a graph node of kind interface. Used by the locality
// fallback to recognise interface-dispatch ambiguity rather than
// treat it as a single-target resolution. Empty receiver type returns
// false.
func (r *Resolver) receiverIsInterface(edge *graph.Edge, receiverType string) bool {
	if receiverType == "" {
		return false
	}
	for _, n := range r.cachedFindNodesByNameInRepoForEdge(receiverType, r.callerRepoPrefix(edge), edge) {
		if n.Kind == graph.KindInterface {
			return true
		}
	}
	return false
}

// applyBuiltinIfKnown routes an unresolvable method call to the
// built-in stub (`builtin::<lang>::<category>::<method>`) when the
// caller's language and the method name are both in our lookup tables.
// Constructor-bound JS/TS statics (`.static` categories) consult
// named-import / unshadowed-global evidence so Buffer.from is not
// labelled as Array.from, and shadowed or ambiguous receivers stay
// unresolved. Returns true when the edge was rewritten; caller should
// skip its Unresolved increment in that case.
func (r *Resolver) applyBuiltinIfKnown(e *graph.Edge, methodName string, stats *ResolveStats) bool {
	lang := langFromFilePath(e.FilePath)
	if lang == "" {
		return false
	}
	category, ok := classifyBuiltin(methodName, lang)
	if !ok {
		return false
	}
	if lang == "js" || lang == "ts" {
		category, ok = refineStaticBuiltin(category, methodName, edgeStaticReceiverEvidence(e))
		if !ok {
			return false
		}
	}
	e.To = graph.StubID(r.stubRepoPrefix(e), graph.StubKindBuiltin, lang, category, methodName)
	stats.External++
	return true
}

// resolveTokenRef resolves the target of an EdgeProvides / EdgeConsumes
// edge that refers to a DI injection token. Tokens are typically
// declared as `export const MY_TOKEN = '...'` (KindVariable) — the
// method/function passes skip them. We name-lookup and accept any kind,
// preferring same-directory matches so token names that happen to
// collide across unrelated files don't pull spurious edges.
func (r *Resolver) resolveTokenRef(e *graph.Edge, name string, stats *ResolveStats) {
	// Same-repo gate: DI token names collide readily across unrelated
	// repos ("TOKEN", "CONFIG", …); a cross-repo first-candidate pick
	// is a name-only guess. CrossRepoResolver handles genuine cross-repo
	// token references.
	candidates := r.cachedFindNodesByNameInRepoForEdge(name, r.callerRepoPrefix(e), e)
	if len(candidates) == 0 {
		stats.Unresolved++
		return
	}
	callerDir := r.dirFor(e.FilePath)
	for _, c := range candidates {
		if r.dirFor(c.FilePath) == callerDir {
			e.To = c.ID
			e.Confidence = 0.9
			stats.Resolved++
			return
		}
	}
	// No same-dir hit: take the first same-repo candidate so find_usages
	// can still surface the relationship. Confidence drops to reflect
	// uncertainty.
	e.To = candidates[0].ID
	e.Confidence = 0.7
	stats.Resolved++
}

// buildProvidesForIndex walks AllEdges once and materialises a map of
// abstract type → concrete class names declared via `@Module({ providers:
// [{ provide: X, useClass: Y }] })`. boundImplsFor then consults this
// index in O(1) per call edge instead of the O(E) scan that made this
// path the dominant serial cost on large repos — e.g. a vscode index
// had ~10k call edges triggering a full 30k-edge scan each, for 300M
// comparisons that found nothing (vscode has zero NestJS modules).
func (r *Resolver) buildProvidesForIndex() {
	idx := make(map[string]map[string]struct{})
	for ed := range r.graph.EdgesByKind(graph.EdgeProvides) {
		if ed.Meta == nil {
			continue
		}
		pf, _ := ed.Meta[graph.MetaDIProvidesFor].(string)
		if pf == "" {
			continue
		}
		if b, _ := ed.Meta[graph.MetaDIBinding].(string); b != graph.DIBindingUseClass {
			continue
		}
		to := ed.To
		var name string
		if graph.IsUnresolvedTarget(to) {
			name = graph.UnresolvedName(to)
		} else if cut := strings.LastIndex(to, "::"); cut >= 0 {
			name = to[cut+2:]
		} else {
			name = to
		}
		set, ok := idx[pf]
		if !ok {
			set = make(map[string]struct{})
			idx[pf] = set
		}
		set[name] = struct{}{}
	}
	r.providesForIdx = idx
}

func (r *Resolver) clearProvidesForIndex() { r.providesForIdx = nil }

// SetCppIncludeDirs installs the per-source-file C/C++ include search path
// (repo-relative `-I` dirs from compile_commands.json) the relative-import
// resolver uses to bind quoted/angle includes against the real compiler dir
// set. The indexer calls this before ResolveAll; a nil/empty map leaves the
// resolver on its suffix-unique heuristic.
func (r *Resolver) SetCppIncludeDirs(perFile map[string][]string) {
	r.cppIncludeDirs = perFile
}

// SetCppFallbackIncludeDirs installs the heuristic include-root search path
// used for repos with no compile_commands.json (conventional dirs plus
// top-level header dirs, in priority order). Consulted by the ordered probe
// only when no per-file / compile-DB dirs exist. The indexer calls this before
// ResolveAll; a nil/empty slice leaves the resolver on its suffix-unique net.
func (r *Resolver) SetCppFallbackIncludeDirs(dirs []string) {
	r.cppFallbackDirs = dirs
}

// buildReachabilityIndex walks all EdgeImports edges once and records,
// for each caller file, the set of directories of imported (indexed)
// packages. Resolved import edges point at a file node directly;
// unresolved ones still carry `unresolved::import::<importPath>`,
// which we look up via the same dirIndex resolveImport uses, so the
// reachability index is correct even before import resolution races
// to completion in the parallel pass.
//
// Files always include their own directory in the reachable set so
// same-package calls survive the filter.
func (r *Resolver) buildReachabilityIndex() {
	idx := make(map[string]map[string]struct{})

	addDir := func(callerFileID, dir string) {
		if callerFileID == "" || dir == "" {
			return
		}
		set, ok := idx[callerFileID]
		if !ok {
			set = make(map[string]struct{})
			idx[callerFileID] = set
		}
		set[dir] = struct{}{}
	}

	// Seed with each indexed file's own directory, and memoise the per-file
	// dir so filterByReachability never recomputes filePathDir per edge.
	dirByPath := make(map[string]string)
	var rubyFiles []string
	seedFile := func(file graph.FileNodeIdentity) {
		if file.Language == "ruby" {
			rubyFiles = append(rubyFiles, file.FilePath)
		}
		dir := filePathDir(file.FilePath)
		dirByPath[file.FilePath] = dir
		addDir(file.ID, dir)
	}
	if r.dirIndex != nil {
		for _, files := range r.dirIndex {
			for _, file := range files {
				seedFile(file)
			}
		}
	} else {
		for file := range graph.FileNodeIdentitiesSeq(r.graph, nil) {
			seedFile(file)
		}
	}

	// Materialise the import edges and batch-load the endpoints of the
	// resolved ones (e.To naming a concrete node) in one placement projection.
	// A per-edge GetNode here is a query round-trip per import on a disk
	// backend — the same batching buildImportClosure already applies.
	// Unresolved / external targets never name an in-repo file node, so
	// they're skipped from the batch (their directory comes from dirIndex
	// or not at all).
	var imports []*graph.Edge
	ids := make(map[string]struct{})
	for e := range graph.EdgesLightSeq(r.graph, graph.EdgeImports) {
		imports = append(imports, e)
		if e.To == "" || graph.IsUnresolvedTarget(e.To) || strings.HasPrefix(e.To, "external::") {
			continue
		}
		ids[e.To] = struct{}{}
	}
	var placements map[string]graph.NodePlacement
	if len(ids) > 0 {
		idList := make([]string, 0, len(ids))
		for id := range ids {
			idList = append(idList, id)
		}
		placements = graph.NodePlacementsByIDs(r.graph, idList)
	}

	fileLinks, ordinaryFiles := r.fileLinkOnlyTargets(rubyFiles)
	for file, hints := range ordinaryFiles {
		for _, hint := range hints {
			addDir(file, hint)
		}
	}
	for _, e := range imports {
		if exact := fileLinks[e.FilePath][e.To]; exact != "" {
			if exact != exactFileReachabilityPrefix {
				addDir(e.From, exact)
			}
			continue
		}
		var importedDir string
		switch {
		case graph.IsUnresolvedTarget(e.To) && strings.HasPrefix(graph.UnresolvedName(e.To), "import::"):
			path := strings.TrimPrefix(graph.UnresolvedName(e.To), "import::")
			importedDir = r.importedDirForSpec(jsTSImportCallerFile(e), path)
		case strings.HasPrefix(e.To, "external::"):
			// External / unindexed package — nothing to add.
		default:
			if placement, ok := placements[e.To]; ok && placement.Kind == graph.KindFile {
				importedDir = filePathDir(placement.FilePath)
			}
		}
		if importedDir != "" {
			addDir(e.From, importedDir)
		}
	}

	r.reachableDirsByFile = idx
	r.dirByFilePath = dirByPath
}

// buildReachabilityIndexForPending materialises reachability only for caller
// files in the interactive frontier. Missing edge FilePath metadata must never
// promote an interactive edit to a whole-graph scan: recover the path from the
// concrete From node when possible, otherwise leave that edge unfiltered. The
// reachability filter is explicitly fail-open for an unknown caller path.
func (r *Resolver) buildReachabilityIndexForPending(pending []*graph.Edge, sources map[string]*graph.Node) bool {
	ok, _ := r.buildReachabilityIndexForPendingCached(pending, sources, nil, nil)
	return ok
}

// buildReachabilityIndexForPendingCached materialises direct-import
// reachability only for caller files in the current page. stableByFile is a
// pass-local cache: entries containing only resolved/external imports can be
// reused by overlapping pages, while unresolved imports are rebuilt because
// resolving such an edge may change its target during the pass.

// reachabilityStableFileCap bounds both pass-scoped retentions. Stable-
// reachability entries are one file path plus a handful of directory
// strings; adjacency-retention entries carry the file's raw imported node
// IDs and are the heavier of the two — roughly 5 MB on a production-sized
// workspace and tens of MB at the cap. The cap guards pathological inputs,
// not a working-set target.
const reachabilityStableFileCap = 1 << 16

// reachabilityPageStats reports how much of one page's reachability build was
// served from the pass-scoped stable retention and where the recompute time
// went. Purely observational — prepare logs it so a cold run can show whether
// unstable caller files dominate the per-page rebuild cost.
type reachabilityPageStats struct {
	files     int
	cached    int
	missing   int
	unstable  int
	adjCached int
	fallback  bool
	occupancy int
	project   time.Duration
	place     time.Duration
	match     time.Duration
}

func (r *Resolver) buildReachabilityIndexForPendingCached(
	pending []*graph.Edge,
	sources map[string]*graph.Node,
	stableByFile map[string]map[string]struct{},
	adjacency map[string][]string,
) (bool, reachabilityPageStats) {
	var stats reachabilityPageStats
	if len(adjacency) > reachabilityStableFileCap {
		// Same overflow contract as the stable retention below: a wholesale
		// clear beats piecemeal eviction, which would recreate per-page churn.
		clear(adjacency)
	}
	callerPaths := make(map[string]struct{})
	missingCallerSet := make(map[string]struct{})
	for _, edge := range pending {
		if edge != nil && edge.FilePath == "" && edge.From != "" {
			missingCallerSet[edge.From] = struct{}{}
		}
	}
	missingCallerIDs := make([]string, 0, len(missingCallerSet))
	for id := range missingCallerSet {
		missingCallerIDs = append(missingCallerIDs, id)
	}
	missingCallerPaths := make(map[string]string, len(missingCallerIDs))
	if sources != nil {
		for _, id := range missingCallerIDs {
			if source := sources[id]; source != nil {
				missingCallerPaths[id] = source.FilePath
			}
		}
	} else {
		for id, placement := range graph.NodePlacementsByIDs(r.graph, missingCallerIDs) {
			missingCallerPaths[id] = placement.FilePath
		}
	}
	for _, edge := range pending {
		if edge == nil {
			continue
		}
		callerPath := edge.FilePath
		if callerPath == "" {
			callerPath = missingCallerPaths[edge.From]
		}
		if callerPath != "" {
			callerPaths[callerPath] = struct{}{}
		}
	}

	filePaths := make([]string, 0, len(callerPaths))
	for filePath := range callerPaths {
		filePaths = append(filePaths, filePath)
	}
	sort.Strings(filePaths)
	if stableByFile == nil {
		stableByFile = make(map[string]map[string]struct{}, len(filePaths))
	} else if len(stableByFile) > reachabilityStableFileCap {
		// Entry-capped pass-scoped retention. A stable entry (only resolved /
		// external imports) cannot change while the pass holds the resolve
		// mutex, and caller files recur across pages — re-projecting one on
		// every reappearance is a store read that decays badly once the store
		// no longer fits the page cache. The cap only guards a pathological
		// workspace with more caller files than any real one; overflow clears
		// wholesale rather than evicting piecemeal, which would just recreate
		// the per-page churn this retention exists to avoid.
		clear(stableByFile)
	}

	reachable := make(map[string]map[string]struct{}, len(filePaths))
	dirs := make(map[string]string, len(filePaths))
	missingFiles := make([]string, 0, len(filePaths))
	for _, filePath := range filePaths {
		dir := filePathDir(filePath)
		dirs[filePath] = dir
		if cached, ok := stableByFile[filePath]; ok {
			reachable[filePath] = cached
			stats.cached++
			continue
		}
		reachable[filePath] = map[string]struct{}{dir: {}}
		missingFiles = append(missingFiles, filePath)
	}

	stats.files = len(filePaths)
	stats.missing = len(missingFiles)

	importsByFile := make(map[string][]string, len(missingFiles))
	projectFiles := missingFiles
	if adjacency != nil {
		projectFiles = make([]string, 0, len(missingFiles))
		for _, filePath := range missingFiles {
			if cached, ok := adjacency[filePath]; ok {
				importsByFile[filePath] = cached
				stats.adjCached++
				continue
			}
			projectFiles = append(projectFiles, filePath)
		}
	}
	projectStart := time.Now()
	var uncacheable map[string]struct{}
	if len(projectFiles) > 0 {
		var projected map[string][]string
		complete := false
		switch store := r.graph.(type) {
		case *graph.Graph:
			projected, uncacheable = store.ImportTargetsBySourceFile(projectFiles)
			complete = true
		case graph.ImportAdjacencyProjector:
			projected, complete = store.ProjectImportAdjacency(projectFiles)
		}
		if !complete {
			// complete=false is a canonicality signal, not a cacheable
			// answer — fallback results are never retained.
			stats.fallback = true
			projected = r.legacyImportTargetsByFile(projectFiles)
		} else {
			r.filterFileLinkReachability(projected, sources)
		}
		if complete && adjacency != nil {
			// Retain filtered reachability projections for every projected file, including
			// ones absent from the result map — known-empty is knowledge
			// too, else importless files re-project forever.
			for _, filePath := range projectFiles {
				if _, mismatched := uncacheable[filePath]; !mismatched {
					adjacency[filePath] = projected[filePath]
				}
			}
		}
		for filePath, targets := range projected {
			importsByFile[filePath] = targets
		}
	}
	stats.project = time.Since(projectStart)

	targetSet := make(map[string]struct{})
	for _, filePath := range missingFiles {
		for _, targetID := range importsByFile[filePath] {
			if !strings.HasPrefix(targetID, exactFileReachabilityPrefix) && !graph.IsUnresolvedTarget(targetID) &&
				!strings.HasPrefix(targetID, "external::") &&
				!graph.IsStdlibStub(targetID) &&
				!strings.HasPrefix(targetID, "dep::") {
				targetSet[targetID] = struct{}{}
			}
		}
	}
	targetIDs := make([]string, 0, len(targetSet))
	for id := range targetSet {
		targetIDs = append(targetIDs, id)
	}
	placeStart := time.Now()
	targets := graph.NodePlacementsByIDs(r.graph, targetIDs)
	stats.place = time.Since(placeStart)

	matchStart := time.Now()
	for _, filePath := range missingFiles {
		_, mismatched := uncacheable[filePath]
		stable := !mismatched
		for _, targetID := range importsByFile[filePath] {
			var importedDir string
			switch {
			case strings.HasPrefix(targetID, exactFileReachabilityPrefix):
				importedDir = targetID
			case graph.IsUnresolvedTarget(targetID) && strings.HasPrefix(graph.UnresolvedName(targetID), "import::"):
				stable = false
				if !r.ensurePendingDirIndex() {
					r.buildDirIndexes()
				}
				path := strings.TrimPrefix(graph.UnresolvedName(targetID), "import::")
				importedDir = r.importedDirForSpec(filePath, path)
			case graph.IsUnresolvedTarget(targetID):
				stable = false
			case strings.HasPrefix(targetID, "external::") || graph.IsStdlibStub(targetID) || strings.HasPrefix(targetID, "dep::"):
			default:
				// Accept non-file symbol/module targets (e.g. PHP `use` class
				// bindings, JS/TS symbol imports, package/module qualname hits)
				// so their declaring file's directory enters reachableDirsByFile
				// and the pass-scoped stableByFile cache, while skipping
				// KindContract nodes (dep:: is already skipped above; this also
				// guards non-dep contract/manifest nodes whose FilePath sits at
				// a manifest or route file).
				if target, ok := targets[targetID]; ok && target.FilePath != "" && target.Kind != graph.KindContract {
					importedDir = filePathDir(target.FilePath)
					dirs[target.FilePath] = importedDir
				}
			}
			if importedDir != "" {
				reachable[filePath][importedDir] = struct{}{}
			}
		}
		if stable {
			stableByFile[filePath] = reachable[filePath]
		} else {
			stats.unstable++
		}
	}
	stats.match = time.Since(matchStart)
	stats.occupancy = len(adjacency)
	r.reachableDirsByFile = reachable
	r.dirByFilePath = dirs
	return true, stats
}

// legacyImportTargetsByFile preserves ordinary Store semantics for readers
// without a projection and projections that cannot prove a complete answer.
func (r *Resolver) legacyImportTargetsByFile(filePaths []string) map[string][]string {
	nodesByFile := r.graph.GetFileNodesByPaths(filePaths)
	idsByFile := make(map[string][]string, len(filePaths))
	var allNodeIDs []string
	for _, filePath := range filePaths {
		for _, node := range nodesByFile[filePath] {
			if node == nil || node.ID == "" {
				continue
			}
			idsByFile[filePath] = append(idsByFile[filePath], node.ID)
			allNodeIDs = append(allNodeIDs, node.ID)
		}
	}
	byNode := r.graph.GetOutEdgesByNodeIDs(allNodeIDs)
	out := make(map[string][]string, len(filePaths))
	for _, filePath := range filePaths {
		exactTargets := map[string]string{}
		ordinary := map[string]bool{}
		for _, id := range idsByFile[filePath] {
			for _, edge := range byNode[id] {
				if edge != nil && edge.Kind == graph.EdgeImports {
					if exact := r.exactFileReachability(edge, filePath); exact != "" {
						exactTargets[edge.To] = exact
					} else {
						ordinary[edge.To] = true
						out[filePath] = append(out[filePath], edge.To)
						if hint := r.ordinaryRubyFileReachability(edge, filePath); hint != "" {
							out[filePath] = append(out[filePath], hint)
						}
					}
				}
			}
		}
		for target, exact := range exactTargets {
			if !ordinary[target] && exact != exactFileReachabilityPrefix {
				out[filePath] = append(out[filePath], exact)
			}
		}
	}
	return out
}

func (r *Resolver) clearReachabilityIndex() {
	r.reachableDirsByFile = nil
	r.dirByFilePath = nil
}

// noteImportEdgeWrite records an imports-kind edge write with no file
// provenance. The pass-scoped import-adjacency retention compares generations
// at page start and clears wholesale on drift — the conservative fallback
// behind the per-file invalidation in noteImportEdgeReindexes, which covers
// the common provenance-carrying writes.
//
// Write-site audit (every ReindexEdges / ReindexUnresolvedEdgeTargets /
// AddBatch / RemoveEdge call in this package):
//   - precise invalidation via noteImportEdgeReindexes/noteImportTargetReindexes/
//     noteImportEdgeRemovals: main page commit + incremental commit
//     (resolver.go), deferred-LSP terminal clears and page reindexes
//     (resolver.go, lsp_resolve.go), attribution batches
//     (attribution_reindex_batch.go, go_builtins_attribution.go,
//     incremental_attribution_cache.go), import-flavored retargets
//     (relative_imports.go, lua_imports.go, godot_res_paths.go), razor
//     @using marker removals (razor_using.go — its reference retargets
//     never touch an imports row), module attribution reindexes
//     (module_attribution.go).
//   - no bump, kind-bounded: generic_param_bind.go (EdgesByKind over
//     non-import kinds), cross_pkg_guard.go (call-edge guard reverts),
//     csharp_partial_merge.go (implements/extends moves between type
//     nodes — imports edges never originate at a type).
//   - no bump, outside any live pass retention: exported framework/registry
//     synthesis passes (celery/mediatr/express/fastapi/django/rails/vapor/
//     grpc/rtk/redux/vuex/ngrx/react/swiftui/uikit/sidekiq/spring/sql/
//     store_factory/temporal/goframe/mybatis/laravel/gdscript/godot-scene/
//     rust/kmp/iface-dispatch/fn-pointer/fn-value/chain-factory/
//     speculative/external_calls/object_registry/value_refs and peers),
//     cross-repo resolver (own lifecycle), framework store wrappers
//     (their callers decide), node-only AddBatch sites, and indexer-side
//     writers (interleave refresh already clears retention wholesale).
func (r *Resolver) noteImportEdgeWrite() {
	r.importEdgeGen++
}

func (r *Resolver) markImportDirty(filePath string) {
	if r.importDirtyFiles == nil {
		r.importDirtyFiles = make(map[string]struct{})
	}
	r.importDirtyFiles[filePath] = struct{}{}
}

// noteImportEdgeReindexes records which caller files' stored import adjacency
// an edge-reindex batch rewrites. Kind migrations count in both directions:
// either the new or the persisted pre-mutation kind being imports rewrites an
// imports row. Known files invalidate precisely — import edges resolve in a
// steady stream throughout a cold pass, so clearing wholesale here would
// evict the retention before it ever serves. Entries without file provenance
// fall back to the wholesale generation.
func (r *Resolver) noteImportEdgeReindexes(batch []graph.EdgeReindex) {
	for _, reindex := range batch {
		importsRow := reindex.OldKind == graph.EdgeImports ||
			(reindex.Edge != nil && reindex.Edge.Kind == graph.EdgeImports)
		if !importsRow {
			continue
		}
		// An identity-preserving rewrite cannot change stored adjacency, so
		// it must not evict the unstable files the retention serves. The one
		// writer producing this shape is the deferred-LSP terminal clears
		// (terminality is meta-only, so OldTo equals the target); they run
		// after the pass's final prepare, making this a guard on the
		// invariant rather than a hot path.
		if reindex.Edge != nil && reindex.OldTo == reindex.Edge.To &&
			reindex.OldKind == "" && reindex.OldFilePath == "" {
			continue
		}
		marked := false
		if reindex.Edge != nil && reindex.Edge.FilePath != "" {
			r.markImportDirty(reindex.Edge.FilePath)
			marked = true
		}
		if reindex.OldFilePath != "" {
			r.markImportDirty(reindex.OldFilePath)
			marked = true
		}
		if !marked {
			r.noteImportEdgeWrite()
		}
	}
}

// noteImportEdgeRemovals is the removal-side sibling of
// noteImportEdgeReindexes: deleting an imports-kind edge rewrites the caller
// file's stored adjacency exactly like a retarget. Provenance-less removals
// fall back to the wholesale generation.
func (r *Resolver) noteImportEdgeRemovals(edges []*graph.Edge) {
	for _, e := range edges {
		if e == nil || e.Kind != graph.EdgeImports {
			continue
		}
		if e.FilePath == "" {
			r.noteImportEdgeWrite()
			continue
		}
		r.markImportDirty(e.FilePath)
	}
}

func (r *Resolver) noteImportTargetReindexes(batch []graph.UnresolvedEdgeTargetReindex) {
	for _, reindex := range batch {
		if reindex.Old.Kind != graph.EdgeImports {
			continue
		}
		if reindex.Old.FilePath == "" {
			r.noteImportEdgeWrite()
			continue
		}
		r.markImportDirty(reindex.Old.FilePath)
	}
}

// importedDirForSpec returns the directory that an unresolved
// `import::<spec>` target makes reachable from callerFile, or "" when no
// credible candidate matches.
//
// The dirIndex / lastDirIndex probe here has the same last-path-component
// looseness as the cascade in resolveImport: for a JS/TS BARE specifier,
// lastDirIndex[spec] is every indexed file under any same-named directory,
// and taking files[0] admits an arbitrary one. Unlike resolveImport this
// mints no edge, so it cannot produce the false `imports` edges of issue
// #450 — but reachableDirsByFile feeds filterByReachability, and a bogus
// reachable directory lets a same-named call candidate defined there
// survive the narrowing and win a call edge. So the same gate applies:
// only a directory entry point counts for a bare specifier, and a declared
// external npm dependency contributes no in-repo directory at all.
func (r *Resolver) importedDirForSpec(callerFile, spec string) string {
	bare := isJSTSBareSpecifier(callerFile, spec)
	if bare && declaresExternalNpmDep(r.npmDep, callerFile, spec) {
		return ""
	}
	pick := func(files []graph.FileNodeIdentity) string {
		for _, f := range files {
			if bare && !isJSTSDirEntryPoint(f.FilePath) {
				continue
			}
			return filePathDir(f.FilePath)
		}
		return ""
	}
	if d := pick(r.dirIndex[spec]); d != "" {
		return d
	}
	if last := lastPathComponent(spec); last != "" {
		return pick(r.lastDirIndex[last])
	}
	return ""
}

// dirFor returns filePathDir(path), served from the per-file memo built in
// buildReachabilityIndex (every indexed file is keyed) and falling back to a
// live computation for paths not in the index. The memo turns the per-edge
// filePathDir in filterByReachability — ~20% of resolution CPU on a large
// monorepo — into a map lookup.
func (r *Resolver) dirFor(path string) string {
	if d, ok := r.dirByFilePath[path]; ok {
		return d
	}
	return filePathDir(path)
}

// filterByReachability narrows candidates to those whose defining file
// sits in a package reachable from the caller file. "Reachable" means:
// (a) same directory as the caller (same package), or (b) directory of
// a file imported via EdgeImports. Returns the original list when the
// reachability index is unavailable (e.g. resolveEdge invoked outside
// a Resolve* pass) or when no candidate is reachable — better to keep
// candidates and let downstream passes handle them than to drop the
// edge in cases where the index is incomplete.
func (r *Resolver) filterByReachability(callerFileID string, candidates []*graph.Node) []*graph.Node {
	if r.reachableDirsByFile == nil || callerFileID == "" {
		return candidates
	}
	reachable, ok := r.reachableDirsByFile[callerFileID]
	if !ok || len(reachable) == 0 {
		return candidates
	}
	out := candidates[:0:0]
	for _, c := range candidates {
		if _, ok := reachable[r.dirFor(c.FilePath)]; ok || exactFileReachable(reachable, c.FilePath) {
			out = append(out, c)
		}
	}
	if len(out) == 0 {
		return candidates
	}
	return out
}

// boundImplsFor returns the set of concrete class names bound to the
// abstract type `abstractName` via @Module({ providers: [{ provide: X,
// useClass: Y }] })` entries. Keys are class names (e.g. "EmailNotifier")
// so the caller can match against nodeReceiverType of method candidates.
// Empty when no binding exists.
func (r *Resolver) boundImplsFor(abstractName string) map[string]struct{} {
	if abstractName == "" {
		return nil
	}
	if r.providesForIdx == nil {
		r.buildProvidesForIndex()
	}
	return r.providesForIdx[abstractName]
}

// edgeReceiverType extracts the receiver_type from Edge.Meta, if present.
func edgeReceiverType(e *graph.Edge) string {
	if e.Meta == nil {
		return ""
	}
	if rt, ok := e.Meta["receiver_type"].(string); ok {
		return rt
	}
	return ""
}

// nodeReceiverType extracts the receiver type from a method Node.Meta.
func nodeReceiverType(n *graph.Node) string {
	if n.Meta == nil {
		return ""
	}
	if rt, ok := n.Meta["receiver"].(string); ok {
		return rt
	}
	return ""
}

// resolverTestPathRe-equivalent: a path-shaped test detector that the
// candidate ranker uses to demote definitions that live in test sources.
// It covers the file-suffix conventions (Go `_test.`, JS/TS `.test.` /
// `.spec.`, Python `test_` prefix) and the directory conventions that the
// JVM ecosystems use heavily and that a base-name check alone would miss
// (`src/test/`, `src/jvmTest/`, `src/androidTest/`, `__tests__/`, …).
// Kept resolver-local so the resolver does not import internal/analysis
// (which depends on graph + resolver and would form an import cycle).
func isTestSourcePath(path string) bool {
	if path == "" {
		return false
	}
	lower := strings.ToLower(path)
	base := strings.ToLower(filepath.Base(path))
	switch {
	case strings.Contains(base, "_test."),
		strings.Contains(base, ".test."),
		strings.Contains(base, ".spec."),
		strings.HasPrefix(base, "test_"):
		return true
	}
	// Directory conventions. The slashes are normalised to "/" already on
	// the relative paths the indexer stores; guard the leading-segment
	// case too so a top-level "test/" or "tests/" dir is caught.
	for _, seg := range []string{
		"/test/", "/tests/", "/__tests__/", "/testing/",
		"/jvmtest/", "/androidtest/", "/commontest/", "/androidhosttest/",
		"/src/test/", "/test-utils/",
	} {
		if strings.Contains(lower, seg) {
			return true
		}
	}
	if strings.HasPrefix(lower, "test/") || strings.HasPrefix(lower, "tests/") {
		return true
	}
	return false
}

// nodeIsExportedType reports whether a type/interface candidate is part
// of the module's public surface. Two signals, in order: an explicit
// `Meta["visibility"]` stamped by the extractor (Kotlin/TS/Swift/Java/…
// emit "public" | "private" | "internal" | "protected"), and the
// Go/Rust capitalisation convention as a fallback for languages that do
// not stamp visibility. Unknown → treated as exported, so a candidate
// that simply lacks the metadata is never demoted below an explicitly
// private one.
func nodeIsExportedType(n *graph.Node) bool {
	if n.Meta != nil {
		if vis, ok := n.Meta["visibility"].(string); ok && vis != "" {
			switch strings.ToLower(vis) {
			case "private", "internal", "fileprivate":
				return false
			default:
				return true
			}
		}
	}
	// Capitalisation fallback (Go exported, Rust `pub` types are PascalCase
	// by convention but not enforced — capitalisation is a weak signal,
	// only used to break ties when no visibility metadata exists).
	if n.Name == "" {
		return true
	}
	r := rune(n.Name[0])
	return r < 'a' || r > 'z'
}

// nodeIsNestedType reports whether a type candidate is a member /
// nested type rather than a top-level definition — e.g. the inner
// `Foo.Builder` rather than the top-level `Foo`. Detected from the
// dotted qualified name (`Foo.Builder`) the extractor emits for nested
// types in languages that keep the enclosing-type prefix. Languages
// that flatten nested names to the bare leaf (so `Foo.Builder` is just
// `Builder`) carry no nesting signal here — those candidates tie and
// fall through to the deterministic id-order tiebreak.
func nodeIsNestedType(n *graph.Node) bool {
	return strings.Contains(n.Name, ".")
}

// typeCandidateRank scores a type/interface candidate for an
// `unresolved::Name` type-position / reference / instantiate edge so
// the resolver lands the edge on the *canonical* definition — the same
// node search_symbols returns — rather than whichever same-named rival
// (an external/stub node, a test-file or mock definition, a private /
// nested member type) happens to sort first. Higher rank wins. The
// fields are weighted most-significant-first; same-package proximity is
// folded in by the caller as a final tiebreak so a genuinely local type
// still wins among otherwise-equal candidates without letting a
// same-directory test/stub beat a cross-directory canonical def.
func typeCandidateRank(n *graph.Node) int {
	rank := 0
	// (1) A real, in-repo definition beats a synthetic stub / external
	// placeholder by the widest margin.
	if !graph.IsStub(n.ID) && !nodeIsSyntheticOrExternal(n) {
		rank += 1000
	}
	// (2) A non-test definition beats a test/mock definition.
	if !isTestSourcePath(n.FilePath) {
		rank += 100
	}
	// (3) A top-level type beats a nested / member type.
	if !nodeIsNestedType(n) {
		rank += 10
	}
	// (4) An exported / public type beats a private / internal one.
	if nodeIsExportedType(n) {
		rank += 1
	}
	return rank
}

// nodeIsSyntheticOrExternal reports whether a node is a synthetic
// placeholder (external-call terminal, import alias, re-export shell)
// rather than a real source definition. These carry explicit Meta flags
// stamped by the synthesis passes.
func nodeIsSyntheticOrExternal(n *graph.Node) bool {
	if n.Meta == nil {
		return false
	}
	for _, k := range []string{"external", "external_call", "synthetic", "is_stub", "reexport"} {
		if b, ok := n.Meta[k].(bool); ok && b {
			return true
		}
	}
	return false
}

// bestTypeCandidate picks the canonical type/interface definition from a
// candidate slice for a type-position / reference / instantiate edge.
// Candidates are ranked by typeCandidateRank (real-def > non-test >
// top-level > exported); ties are broken by same-package proximity to
// the caller's directory, then by lexicographically-smallest id for a
// stable, deterministic result across runs and backends. Returns nil
// when no KindType / KindInterface candidate exists.
func bestTypeCandidate(candidates []*graph.Node, callerDir string) *graph.Node {
	var best *graph.Node
	bestRank := -1
	bestSameDir := false
	for _, c := range candidates {
		if c.Kind != graph.KindType && c.Kind != graph.KindInterface {
			continue
		}
		rank := typeCandidateRank(c)
		sameDir := filePathDir(c.FilePath) == callerDir
		if best == nil || candidateBeats(rank, sameDir, c.ID, bestRank, bestSameDir, best.ID) {
			best, bestRank, bestSameDir = c, rank, sameDir
		}
	}
	return best
}

// candidateBeats reports whether a candidate (rank/sameDir/id) should
// replace the current best, applying the tiebreak order: higher rank,
// then same-package proximity, then lexicographically-smallest id (for a
// stable, deterministic result independent of candidate-iteration order
// across in-memory and disk backends).
func candidateBeats(rank int, sameDir bool, id string, bestRank int, bestSameDir bool, bestID string) bool {
	if rank != bestRank {
		return rank > bestRank
	}
	if sameDir != bestSameDir {
		return sameDir
	}
	return id < bestID
}

// memberMethodInfosByType returns the storage layer's per-type member
// method projection verbatim. Routed through MemberMethodsByType when
// the backend implements it; falls back to an EdgesByKind +
// per-edge GetNode walk that synthesises matching info rows.
func memberMethodInfosByType(g graph.Store) map[string][]graph.MemberMethodInfo {
	if cap, ok := g.(graph.MemberMethodsByType); ok {
		return cap.MemberMethodsByType()
	}
	out := map[string][]graph.MemberMethodInfo{}
	for e := range g.EdgesByKind(graph.EdgeMemberOf) {
		method := g.GetNode(e.From)
		if method == nil || method.Kind != graph.KindMethod {
			continue
		}
		isStatic, _ := method.Meta["is_static"].(bool)
		out[e.To] = append(out[e.To], graph.MemberMethodInfo{
			MethodID:   method.ID,
			Name:       method.Name,
			FilePath:   method.FilePath,
			StartLine:  method.StartLine,
			RepoPrefix: method.RepoPrefix,
			Language:   method.Language,
			IsStatic:   isStatic,
		})
	}
	return out
}

// edgesByKinds yields every edge whose Kind is in the given set,
// using the EdgesByKindsScanner capability when the backend
// implements it (one query — an IN-list scan) and falling back to a
// chain of per-kind EdgesByKind iterators otherwise.
func edgesByKinds(g graph.Store, kinds []graph.EdgeKind) iter.Seq[*graph.Edge] {
	if scan, ok := g.(graph.EdgesByKindsScanner); ok {
		return scan.EdgesByKinds(kinds)
	}
	return func(yield func(*graph.Edge) bool) {
		for _, k := range kinds {
			for e := range g.EdgesByKind(k) {
				if !yield(e) {
					return
				}
			}
		}
	}
}

// nodesByKindsInLanguage reads one language's nodes without decoding the others when the backend can select by language.
func nodesByKindsInLanguage(g graph.Store, language string, kinds ...graph.NodeKind) []*graph.Node {
	if reader, ok := g.(graph.LanguageKindNodesReader); ok {
		return reader.NodesByKindsInLanguage(language, kinds)
	}
	var out []*graph.Node
	for _, n := range nodesByKindsOrAll(g, kinds...) {
		if n != nil && n.Language == language {
			out = append(out, n)
		}
	}
	return out
}

// nodesByKindsOrAll returns every node whose Kind is in the given
// set, using the NodesByKindsScanner capability when the backend
// implements it (a single kind-IN scan). Adapter stores fall back to the
// required predicate iterator once per requested kind; they never materialise
// the graph-wide node corpus.
func nodesByKindsOrAll(g graph.Store, kinds ...graph.NodeKind) []*graph.Node {
	if scan, ok := g.(graph.NodesByKindsScanner); ok {
		return scan.NodesByKinds(kinds)
	}
	seenKinds := make(map[graph.NodeKind]struct{}, len(kinds))
	seenNodes := make(map[string]struct{})
	var out []*graph.Node
	for _, k := range kinds {
		if _, duplicate := seenKinds[k]; duplicate {
			continue
		}
		seenKinds[k] = struct{}{}
		for n := range g.NodesByKind(k) {
			if n == nil {
				continue
			}
			if _, duplicate := seenNodes[n.ID]; duplicate {
				continue
			}
			seenNodes[n.ID] = struct{}{}
			out = append(out, n)
		}
	}
	return out
}

// structuralParentEdges returns every EdgeExtends / EdgeImplements /
// EdgeComposes edge whose endpoints are both KindType / KindInterface,
// projected as the (FromID, ToID, Origin) tuples InferOverrides
// consumes. Routed through the storage layer's StructuralParentEdges
// capability when the backend implements it (one query — a join with
// kind filters on both sides — no per-edge GetNode). Adapter stores use
// three predicate edge iterators followed by one batched endpoint lookup.
func structuralParentEdges(g graph.Store) []graph.StructuralParentEdgeRow {
	if cap, ok := g.(graph.StructuralParentEdges); ok {
		return cap.StructuralParentEdges()
	}
	parentKinds := []graph.EdgeKind{
		graph.EdgeExtends,
		graph.EdgeImplements,
		graph.EdgeComposes,
	}
	var edges []*graph.Edge
	var endpointIDs []string
	for _, kind := range parentKinds {
		for e := range g.EdgesByKind(kind) {
			if e == nil {
				continue
			}
			edges = append(edges, e)
			endpointIDs = append(endpointIDs, e.From, e.To)
		}
	}
	endpoints := g.GetNodesByIDs(endpointIDs)
	var out []graph.StructuralParentEdgeRow
	for _, e := range edges {
		from := endpoints[e.From]
		to := endpoints[e.To]
		if from == nil || to == nil {
			continue
		}
		if from.Kind != graph.KindType && from.Kind != graph.KindInterface {
			continue
		}
		if to.Kind != graph.KindType && to.Kind != graph.KindInterface {
			continue
		}
		out = append(out, graph.StructuralParentEdgeRow{
			FromID:   from.ID,
			ToID:     to.ID,
			FromKind: from.Kind,
			ToKind:   to.Kind,
			Origin:   e.Origin,
		})
	}
	return out
}

// InferImplements detects structural interface satisfaction by comparing
// method sets and adds EdgeImplements edges from types to interfaces.
// Returns the number of edges added.
func (r *Resolver) InferImplements() int { return r.inferImplements(nil, nil) }

// InferImplementsScoped re-derives EdgeImplements only for (type, interface)
// pairs where the type or the interface is in the affected set — used by
// incremental reindex to avoid the whole-graph type×interface cross product.
// It is add-parity with the full pass: an inferred edge is only ever dropped
// when one of its endpoints' file is evicted, so re-checking every pair with an
// affected endpoint re-lands exactly the dropped edges while the survivors are
// left untouched. Empty scope maps mean "nothing affected" → zero work.
func (r *Resolver) InferImplementsScoped(scopeTypes, scopeIfaces map[string]bool) int {
	return r.inferImplements(scopeTypes, scopeIfaces)
}

// InferOverrides materialises EdgeOverrides edges from method-name
// matches between a type and its supertype. Walks every type that has
// at least one EdgeExtends/EdgeImplements/EdgeComposes outgoing edge,
// then for every member of the type emits an EdgeOverrides edge to a
// matching member on the supertype (matched by name). Returns the
// number of new edges added.
//
// Origin tier is ast_resolved when the supertype edge itself was
// ast_resolved (extractor confirmed parent in the same compilation
// unit); ast_inferred when the supertype edge was inferred from name
// (e.g. InferImplements above); preserved when the parent edge was
// already lsp_resolved/lsp_dispatch (the LSP enrichment path stamps
// EdgeOverrides directly with that origin).
//
// This is the AST half of override inference — works without an LSP available.
func (r *Resolver) InferOverrides() int { return r.inferOverrides(nil) }

// InferOverridesScoped re-derives EdgeOverrides only for parent-edge rows whose
// child or parent type is in the affected set (add-parity with the full pass,
// same reasoning as InferImplementsScoped). Empty scope → zero work.
func (r *Resolver) InferOverridesScoped(scope map[string]bool) int { return r.inferOverrides(scope) }

func lastPathComponent(path string) string {
	parts := strings.Split(path, "/")
	if len(parts) == 0 {
		return path
	}
	return parts[len(parts)-1]
}

// dirMatchesImport reports whether the (repo-relative) directory dir
// genuinely corresponds to importPath. Unlike a bare last-path-component
// match, dir must be a real *suffix* of the import path — so
// `tree-sitter-c/bindings/go` matches `github.com/x/tree-sitter-c/bindings/go`
// but `tree-sitter-dockerfile/bindings/go` does not. This is the
// precision gate that stops a loose `*/go` match from resolving every
// tree-sitter binding to whichever repo happens to sort first.
//
// Used only to authorise *cross-repo* candidates: a precise import-path
// match is real evidence the caller depends on that repo. Same-repo
// candidates don't need it — a same-repo match can't be the cross-repo
// false positive this guards against.
func dirMatchesImport(dir, importPath string) bool {
	if dir == "" || importPath == "" {
		return false
	}
	return dir == importPath || strings.HasSuffix(importPath, "/"+dir)
}

// callerRepoPrefix returns the RepoPrefix of the node that owns the edge's From field.
func (r *Resolver) callerRepoPrefix(e *graph.Edge) string {
	// cachedGetNode: the pre-warm batch-loads every pending edge's From
	// id, so this is a map hit during ResolveAll instead of one GetNode
	// query per edge.
	fromNode := r.cachedGetNode(e.From)
	if fromNode != nil {
		return fromNode.RepoPrefix
	}
	return ""
}

// withoutAttributedTerminals drops, from a name lookup's candidates, the nodes
// the post-resolution attribution passes mint for external terminals: the
// stdlib / dependency symbol stubs (`repo::stdlib::C::bool`,
// `dep::…::New`), the Go builtin stubs (`repo::builtin::go::type::bool`) and
// the external-call nodes. A whole index resolves every reference before any
// of them exists, so none is ever a candidate there; a per-save resolve runs
// over a graph that holds them, and a bare `bool` / `New` / `Load` reference
// could bind to one — a row a whole index never has. Dependency contract
// nodes (`dep::<module>`, from go.mod) exist before resolution and stay.
func withoutAttributedTerminals(nodes []*graph.Node) []*graph.Node {
	drop := func(n *graph.Node) bool {
		if n == nil {
			return false
		}
		if n.Kind == graph.KindContract {
			return false
		}
		id := n.ID
		return graph.IsStub(id) || strings.HasPrefix(id, "dep::") || strings.HasPrefix(id, externalCallPrefix)
	}
	for i, n := range nodes {
		if drop(n) {
			kept := append([]*graph.Node(nil), nodes[:i]...)
			for _, m := range nodes[i+1:] {
				if !drop(m) {
					kept = append(kept, m)
				}
			}
			return kept
		}
	}
	return nodes
}

// withoutSynthesizedExternalCalls drops the external-call bookkeeping nodes
// (`external-call::<ecosystem>:<import path>`, QualName = the import path) from
// an import's qualified-name candidates. The external-call pass mints them
// after resolution from the calls into an un-indexed package; a whole index
// resolves every import before any exists, so its import edge keeps the
// external terminal (`dep::…`, with the import node's depends_on_module). A
// per-save resolve runs over a graph that already holds them, and binding the
// import to one gave the per-save path a row a whole index never has.
func withoutSynthesizedExternalCalls(nodes []*graph.Node) []*graph.Node {
	for i, n := range nodes {
		if n != nil && strings.HasPrefix(n.ID, externalCallPrefix) {
			kept := append([]*graph.Node(nil), nodes[:i]...)
			for _, m := range nodes[i+1:] {
				if m != nil && !strings.HasPrefix(m.ID, externalCallPrefix) {
					kept = append(kept, m)
				}
			}
			return kept
		}
	}
	return nodes
}

// detachedPendingAt reads the unresolved edges recorded at paths whose source
// is not a node — a placeholder (`…unresolved::…`) or a stub — and the dataflow
// edges that start at a symbol of another file, when no by-node read in
// outByNode already returned them. A whole index resolves them in the same
// pass as the call edges; a store that cannot serve rows by recording file
// returns none.
func detachedPendingAt(g graph.Store, paths []string, outByNode map[string][]*graph.Edge) []*graph.Edge {
	if len(paths) == 0 {
		return nil
	}
	recorded, _ := graph.EdgesRecordedAt(g, paths)
	var out []*graph.Edge
	for _, edge := range recorded {
		if edge == nil || !graph.IsUnresolvedTarget(edge.To) || (!graph.DetachedEdgeSource(edge.From) && !graph.IsDataflowKind(edge.Kind)) {
			continue
		}
		if _, byNode := outByNode[edge.From]; byNode {
			continue
		}
		out = append(out, edge)
	}
	return out
}

// stubRepoPrefix is the repository prefix a stub target minted for e carries:
// the caller's repository. When the source is not a node — a dataflow edge
// keyed from a call's placeholder (`repo/unresolved::…`) or from the stub it
// was already moved to (`repo::stdlib::…`) — the repository is the one that
// spelling names. Without that fallback such an edge minted the unprefixed
// `stdlib::…` stub while the call at the same site minted `repo::stdlib::…`,
// so one symbol had two stub spellings, and which one a dataflow edge showed
// depended on the order the whole index and the per-save path resolved the
// site's edges in. A save can move the source to a function of another module
// first (`dep::…`, `ext::go:…`), which names no repository: the file does.
func (r *Resolver) stubRepoPrefix(e *graph.Edge) string {
	if repo := r.callerRepoPrefix(e); repo != "" || e == nil {
		return repo
	}
	if r.cachedGetNode(e.From) == nil {
		if repo := sourceSpellingRepoPrefix(e.From); repo != "" {
			return repo
		}
	}
	return r.recordingRepo(e)
}

// sourceSpellingRepoPrefix is the repository prefix a non-node source id
// spells: a repository-prefixed stub (`repo::stdlib::…`) or a
// repository-prefixed placeholder (`repo/unresolved::…`). Anything else has
// none.
func sourceSpellingRepoPrefix(from string) string {
	if repo := graph.StubRepoPrefix(from); repo != "" {
		return repo
	}
	if i := strings.Index(from, "/"+graph.UnresolvedMarker); i > 0 && !strings.Contains(from[:i], "::") {
		return from[:i]
	}
	return ""
}

// callerWorkspaceID returns the source workspace, falling back to its exact
// repository prefix just like candidateWorkspaceID.
func (r *Resolver) callerWorkspaceID(e *graph.Edge) string {
	fromNode := r.cachedGetNode(e.From)
	if fromNode == nil {
		return ""
	}
	if fromNode.WorkspaceID != "" {
		return fromNode.WorkspaceID
	}
	return fromNode.RepoPrefix
}
