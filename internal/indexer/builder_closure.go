package indexer

import (
	"context"
	"errors"
	"fmt"
	"io"
	"path"
	"slices"
	"sort"
	"strings"

	"go.uber.org/zap"
	"golang.org/x/mod/modfile"

	"github.com/zzet/gortex/internal/graph"
	"github.com/zzet/gortex/internal/indexer/source"
	"github.com/zzet/gortex/internal/modules"
	"github.com/zzet/gortex/internal/parser"
	"github.com/zzet/gortex/internal/resolver"
)

// The affected closure of a change.
//
// A derived handle reads only what its own generation carries, with no fall
// through to the layer below. Anything the pass must see has to be in the
// generation, and "what must it see" is answered in both directions around the
// changed files:
//
//   - Backwards, the dependents: a file whose resolved references point INTO a
//     changed file holds edges and reference facts derived against the shape
//     the change is about to alter. It is the same frontier the incremental
//     pipeline re-resolves after a signature change
//     (semanticDependencyFrontierForDeletedFiles walks it for deletions), read
//     here from the base layer before anything is written.
//   - Forwards, the dependencies: a file a file in the closure resolves INTO
//     holds the definitions its own references bind to. Without them the pass
//     would re-derive that file against an empty world and park every
//     cross-file reference on an unresolved stub — a difference from a whole
//     index of the same tree, not a saving.
//
// Both directions are asked twice, of two different sources, because neither
// alone can answer them:
//
//   - Of the BASE layer, for a file whose content the change does not touch.
//     Its resolved edges and its durable reference facts already say what it
//     binds to and what binds to it, and they cannot have gone stale, because
//     the file is the same file. Both are read and unioned: the sidecar
//     survives evictions the live edges do not, and the live edges cover what
//     the sidecar has not been asked to record.
//   - Of the TARGET content, for a file the change writes. The base layer
//     describes the state the change replaces, so what the change INTRODUCES
//     has no base edge to walk — and an added file has no base nodes at all.
//     The changed and added files are therefore extracted from the target state
//     and read for both vocabularies. Their unresolved references are placed on
//     the base corpus by name and by import path, which is what carries a new
//     call's callee, a new parameter's type and the package behind a new import
//     into the generation. Their DEFINITIONS are placed the mirrored way: a
//     name the change defines is looked up as the placeholder identity that
//     unbound references park on, and the files holding those references join
//     the closure, because a whole index of the target binds them to the new
//     definition and a generation that never re-derives them would not.
//
// The walk is ONE hop in each direction, and it keeps two sets apart
// (BuildReport.ClosureDependentPaths and ClosureDeclaredPaths):
//
//   - DEPENDENTS are the files whose own payload the change can move: the
//     reverse dependents of a declaration whose shape changed (the reverse
//     read is shape-gated, builderSemanticSeedNodeIDs), the files whose unbound
//     references park on a name the change now defines, and a changed body's
//     clone counterparts. They are re-derived and compared with the layer
//     below; a disagreement keeps them claimed.
//   - DECLARED context is what the changed files and the dependents bind INTO,
//     plus the manifests. It is read so their references resolve the way a
//     whole index resolves them, and withheld from the generation without
//     comparison: its bytes are unchanged and every declaration it reads that
//     the change altered has already made it a dependent, so the layer below
//     serves exactly its whole-index payload. Because its own payload is never
//     output, nothing IT resolves into is read — which is what stops the walk
//     at one hop instead of iterating the dependency graph to a fixed point
//     (the whole repository in the limit; measured, a one-line body edit on
//     this repository filled the 200-file cap).
//
// A body or comment edit — no declaration shape, import or defined name
// changes — therefore reads the edited file, what it binds into and the
// manifests, and writes the edited file alone. A signature or import change
// widens only through the named frontier: the reverse dependents of the
// changed declarations and the files the new imports name.
//
// The size of the result stays bounded by two independent class caps — the
// dependent cap (ClosureCap) and the read-only declared cap
// (ClosureDeclaredCap), with no shared total ceiling. Hitting either class cap
// cuts that class and sets ClosureTruncated on the report, narrowing the
// resolution and incoming-edge producer states. A truncated closure is a
// knowingly incomplete generation, published as one, rather than a silent
// divergence.
//
// Module manifests are not discovered — they join unconditionally when the
// target holds them. A manifest states the repository's own module identity and
// its dependency set, and a pass that cannot read one cannot tell a
// module-local import from an external module: it classifies the package
// stdlib or external and mints repo-scoped stubs, whose ids carry no path and
// which therefore no file mask can ever replace. Reading a handful of root
// files is cheaper than any rule that would have to undo that.

// Committed-base closure sizing. A dedicated delta's closure is the corpus it
// READS to resolve its change; since the generation carries payload for the
// change set alone (see withholdContextPayload), the size of that corpus is a
// bound on parse and resolve work, not on what is written. Sizing it off the
// change the build exists for is therefore the right shape: a one-file commit
// has no business dragging a two-hundred-file re-resolve behind it, and a
// hundred-file commit needs more room than one.
const (
	// builderCommittedBaseClosurePerChange is how many context files one
	// changed file may pull into a committed-base delta's resolution corpus.
	builderCommittedBaseClosurePerChange = 32
	// builderCommittedBaseClosureFloor is the smallest corpus any committed
	// base gets, so a single-file commit still reaches its dependents and its
	// manifests. It is the historical default this path used to inherit.
	builderCommittedBaseClosureFloor = defaultAffectedByMax
	// builderCommittedBaseClosureCeiling keeps the walk bounded whatever the
	// change set's size. Past it the build is a reseed, not a delta.
	builderCommittedBaseClosureCeiling = 4096
)

// Which bound produced a build's ClosureCap. It rides on the BuildReport
// beside ClosureTruncated, because "the generation is knowingly incomplete" is
// only half a completeness fact: an operator who lowered a cap and an operator
// who never touched one need different answers to "why", and a truncation
// attributed to the wrong bound sends the second one looking for a knob that
// was not in force.
const (
	// ClosureCapFromOperator says index.affected_by_reresolve_max is the
	// bound in force. On a committed base it is named whenever the configured
	// value is at or below the change-sized cap — it is then the constraint
	// the operator can move.
	ClosureCapFromOperator = "operator"
	// ClosureCapFromChangeSized says the committed-base cap computed from the
	// change set is the bound in force (see builderCommittedBaseClosureCap).
	ClosureCapFromChangeSized = "change_sized"
	// ClosureCapFromDefault says no knob was configured and the built-in
	// defaultAffectedByMax applied.
	ClosureCapFromDefault = "default"
)

// builderClosureCap bounds the dependent half of the closure fan-out, and
// names the bound it used. The read-only declared half is the independent
// class cap computed by closureBudgets.
//
// A committed-base delta gets its OWN computed cap, sized off its change set,
// because index.affected_by_reresolve_max was chosen against a different
// question: it tunes the incremental pipeline's re-resolve frontier over the
// live working copy — a different pass, over a different corpus, with a
// different failure mode — and the two only ever shared a number. Inheriting
// it meant a repository that raised the incremental frontier silently widened
// the resolution corpus of every committed-base build.
//
// The knob is still HONOURED, in the one direction an operator sets it for.
// index.affected_by_reresolve_max is a ceiling on resolve fan-out, so a
// committed base takes the MINIMUM of the configured value and its own
// change-sized cap: a repository that lowered the knob to bound resolve cost
// keeps that bound on this path, and no committed base is ever walked wider
// than the operator allowed. When the knob is unset the computed cap applies
// alone. The cap is never RAISED by this path above what the operator asked
// for, and which of the two fired is recorded on the report.
//
// Other sparse builds read an explicitly configured value directly. With no
// configured value, commit layers over a published base (automatic checkouts
// and ref views) and large dirty batches also use the change-sized bound:
// truncating them prevents their safe reuse as a parent, and leaves a ref view
// incomplete. Legacy commit layers retain the flat default.
func (b *SparseGenerationBuilder) builderClosureCap(req BuildRequest) (int, string) {
	operator := b.Config.AffectedByReresolveMax
	if req.Identity.GenerationKind == DedicatedBaseGenerationKind && req.Identity.BaseGenerationID > 0 {
		sized := builderCommittedBaseClosureCap(len(req.Changes))
		// At a tie the operator bound is named: it is the value explicitly
		// set, and lowering it moves the cap.
		if operator > 0 && operator <= sized {
			return operator, ClosureCapFromOperator
		}
		return sized, ClosureCapFromChangeSized
	}
	if operator > 0 {
		return operator, ClosureCapFromOperator
	}
	// The flat default can truncate a committed delta or a large working-tree
	// batch. Neither can then be safely used as a chain parent, and a ref view
	// is left incomplete. The explicit identity checks keep legacy builds on
	// their existing default. A one-file edit's cap is unchanged.
	checkoutCommit := req.Identity.GenerationKind == CommitLayerGenerationKind &&
		req.Identity.OwnerKind == checkoutLayerOwnerKind &&
		req.Identity.CheckoutID != "" && req.Identity.BaseGenerationID > 0
	refCommit := req.Identity.GenerationKind == CommitLayerGenerationKind &&
		req.Identity.OwnerKind == refViewOwnerKind && req.Identity.BaseGenerationID > 0
	if req.Identity.GenerationKind == DirtyLayerGenerationKind || checkoutCommit || refCommit {
		changed := len(req.Changes)
		if checkoutCommit && req.rejectTruncatedClosure {
			changed = req.closureBudgetChanges
		}
		if sized := builderCommittedBaseClosureCap(changed); sized > defaultAffectedByMax {
			return sized, ClosureCapFromChangeSized
		}
	}
	return defaultAffectedByMax, ClosureCapFromDefault
}

// builderClosureCapSourceLabel spells a ClosureCap source for a reader of the
// published completeness fact. An unrecorded source is said to be unrecorded
// rather than guessed at.
func builderClosureCapSourceLabel(source string) string {
	switch source {
	case ClosureCapFromOperator:
		return "index.affected_by_reresolve_max"
	case ClosureCapFromChangeSized:
		return "the change-sized committed-base cap"
	case ClosureCapFromDefault:
		return "the built-in default cap"
	default:
		return "an unrecorded bound"
	}
}

// closureCapLogFields returns the cap and truncation attribution fields for a
// build that walked an affected closure (ClosureCap > 0). Kept separate from
// closure/dependents/declared so logWorkingTreeBuild can preserve those three
// size fields unconditionally on zero-cap edit-delta builds.
func closureCapLogFields(report BuildReport) []zap.Field {
	return []zap.Field{
		zap.Int("cap", report.ClosureCap),
		zap.String("cap_source", report.ClosureCapSource),
		zap.Int("declared_cap", report.ClosureDeclaredCap),
		zap.String("declared_cap_source", report.ClosureDeclaredCapSource),
		zap.Bool("dependents_truncated", report.ClosureDependentsTruncated),
		zap.Bool("declared_truncated", report.ClosureDeclaredTruncated),
	}
}

// closureTruncationLogFields is the field set every lane logs when a build
// cuts its closure. The builder's own warning, the checkout coordinator, and
// the ref-view manager all describe the same report; one helper keeps them
// from disagreeing about names or about which cap was hit.
func closureTruncationLogFields(report BuildReport) []zap.Field {
	return append([]zap.Field{
		zap.Int("closure", report.ClosureFiles),
		zap.Int("dependents", len(report.ClosureDependentPaths)),
		zap.Int("declared", len(report.ClosureDeclaredPaths)),
	}, closureCapLogFields(report)...)
}

// builderCommittedBaseClosureCap sizes one committed-base delta's resolution
// corpus off the change it is built for, clamped to a floor and a ceiling so
// the walk stays bounded at both ends.
func builderCommittedBaseClosureCap(changed int) int {
	sized := changed * builderCommittedBaseClosurePerChange
	if sized < builderCommittedBaseClosureFloor {
		sized = builderCommittedBaseClosureFloor
	}
	if sized > builderCommittedBaseClosureCeiling {
		sized = builderCommittedBaseClosureCeiling
	}
	return sized
}

const (
	// defaultDeclaredContextMax bounds the read-only declared half when
	// index.declared_context_max is unset. It sits below the hard ceiling so a
	// 1-file sparse build (commit layer, dedicated delta, ref view, or
	// dirty-layer fallback) cannot parse thousands of context files by default.
	defaultDeclaredContextMax = 1024
	// hardDeclaredContextCeiling clamps the declared_context_max INPUT; the
	// effective cap can exceed it through the dependent floor. Keep it independent of
	// builderCommittedBaseClosureCeiling so retuning the dependent ceiling
	// cannot silently move the declared ceiling.
	hardDeclaredContextCeiling = 4096
)

const (
	declaredCapSourceDefault           = "default"
	declaredCapSourceConfigured        = "configured"
	declaredCapSourceOperatorInherited = "operator_inherited"
	declaredCapSourceDependentFloor    = "dependent_floor"
	declaredCapSourceManifestFloor     = "manifest_floor"
)

// closureBudgets is one walk's admission arithmetic: two independent class
// caps, no total.
type closureBudgets struct {
	dependents     int
	declared       int
	declaredSource string
}

// closureBudgets computes the two class caps. The split is ALWAYS on whenever
// affectedClosureContext runs.
//
// Precedence: an explicit declared_context_max wins; otherwise an explicitly
// set affected_by_reresolve_max <= 1024 acts as an inherited ceiling (mirroring
// builderClosureCap's min(operator, sized) ceiling semantics so a lowered cap
// stays bounded while a raised incremental knob > 1024 never crushes a
// committed-base delta below 1024 to 200); otherwise the built-in 1024 default
// applies. The declared cap is then floored at the dependent cap itself (never
// min(limit, hard)) so no build gets a smaller declared budget than the
// baseline, and at the existing non-seed root-manifest count so module identity
// is never cut. The source always names the bound that set or raised the cap.
//
// The dependent cap keeps its identity-specific sizing in builderClosureCap;
// do NOT gate the declared cap on BaseGenerationID > 0 or checkout-commit
// identity. The declared half is identity-independent except for the floors
// and the explicit-knob inheritance.
func (b *SparseGenerationBuilder) closureBudgets(limit int, admittableManifestCount int) closureBudgets {
	out := closureBudgets{dependents: limit}
	ceiling := defaultDeclaredContextMax
	out.declaredSource = declaredCapSourceDefault
	// Treat an explicit index.affected_by_reresolve_max as a ceiling relative to
	// the 1024 default (matching builderClosureCap's ceiling rule). Lowered or
	// pinned caps (<= 1024) stay bounded at n; raised incremental caps (> 1024,
	// e.g. per edit_serialization.go:867-869) stay at max(1024, limit) instead
	// of downgrading committed-base deltas to their 200 change-sized cap.
	if n := b.Config.AffectedByReresolveMax; n > 0 && n <= ceiling {
		ceiling = n
		out.declaredSource = declaredCapSourceOperatorInherited
	}
	// An explicit declared knob overrides both the default and the inherited old bound.
	if n := b.Config.DeclaredContextMax; n > 0 {
		ceiling = min(n, hardDeclaredContextCeiling)
		out.declaredSource = declaredCapSourceConfigured
	}
	// Never tighten below the class this build used to share with the
	// dependent half (M1). The floor is limit itself, not min(limit, hard):
	// a 40-file commit sized 1280 keeps 1280, and an explicit >4096 dependent
	// knob on checkout/dirty/ref keeps its declared capacity too.
	if limit > ceiling {
		ceiling = limit
		out.declaredSource = declaredCapSourceDependentFloor
		if b.Config.DeclaredContextMax <= 0 && b.Config.AffectedByReresolveMax == limit {
			out.declaredSource = declaredCapSourceOperatorInherited
		}
	}
	// Manifests carry the repository's module identity; the declared knob must
	// never cut an admittable root manifest (M2). This is applied after the
	// dependent floor so the larger of the two floors wins and the source
	// names it.
	if admittableManifestCount > ceiling {
		ceiling = admittableManifestCount
		out.declaredSource = declaredCapSourceManifestFloor
	}
	out.declared = ceiling
	return out
}

func (b *SparseGenerationBuilder) affectedClosureContext(
	ctx context.Context,
	req BuildRequest,
	present, deleted map[string]struct{},
	report *BuildReport,
) ([]string, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	limit, capSource := b.builderClosureCap(req)
	provisional := b.closureBudgets(limit, 0)
	report.ClosureCap = limit
	report.ClosureCapSource = capSource
	report.ClosureDeclaredCap = provisional.declared
	report.ClosureDeclaredCapSource = provisional.declaredSource

	seeds := make([]string, 0, len(present)+len(deleted))
	for p := range present {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		seeds = append(seeds, builderGraphPath(req.RepoPrefix, p))
	}
	for p := range deleted {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		seeds = append(seeds, builderGraphPath(req.RepoPrefix, p))
	}
	if len(seeds) == 0 {
		return nil, nil
	}
	sort.Strings(seeds)
	if err := ctx.Err(); err != nil {
		return nil, err
	}

	walk := &closureWalk{
		b:       b,
		ctx:     ctx,
		req:     req,
		deleted: deleted,
		seeds:   make(map[string]struct{}, len(seeds)),
		chosen:  make(map[string]struct{}),
	}
	for _, graphPath := range seeds {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		walk.seeds[graphPath] = struct{}{}
	}

	// The manifests are offered on their own and first. They are the one part
	// of the closure that is not a discovery, and losing one to the cap would
	// cost the whole generation its module identity for the sake of whichever
	// source file happened to sort earlier.
	clock := newPhaseClock(&report.PlanSteps)
	// Cargo lock deltas rebind unchanged manifests: the workspace
	// manifests a lock delta touches are dependents from the start,
	// so the manifest admission below classifies them dependent
	// (payload claimed) instead of declared context (withheld).
	dependents := make(map[string]struct{})
	walk.knownDependents = dependents
	walk.collectCargoLockDependents(dependents)
	manifests := make(map[string]struct{})
	walk.collectManifests(manifests)
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	admittableManifests := 0
	for graphPath := range manifests {
		if _, seed := walk.seeds[graphPath]; !seed {
			admittableManifests++
		}
	}
	budgets := b.closureBudgets(limit, admittableManifests)
	walk.limit, walk.declaredLimit = budgets.dependents, budgets.declared
	report.ClosureCap = limit
	report.ClosureDeclaredCap = budgets.declared
	report.ClosureDeclaredCapSource = budgets.declaredSource
	report.ClosureCapSource = capSource
	walk.markDeclared(walk.admitAll(manifests, closureDeclared))
	if err := ctx.Err(); err != nil {
		return nil, err
	}

	// Two sets, kept apart because they answer different questions.
	//
	// dependents are the files whose OWN payload the change can move: the
	// reverse dependents of a declaration whose shape changed, the files whose
	// unbound references park on a name the change now defines, and the clone
	// counterparts of a changed body. They are re-derived and compared with
	// the layer below, and a disagreement keeps them claimed.
	//
	// declared is the context the pass reads so that a file it re-derives
	// binds the way a whole index binds it: the files the changed files and
	// the dependents resolve into, and the manifests. Nothing in the change
	// reaches their payload — their bytes are unchanged, and every declaration
	// they read that the change altered has already made them a dependent —
	// so they are withheld without comparison (withholdContextPayload), and
	// nothing about them has to bind the way it does in a whole index. That is
	// what bounds the walk at ONE hop in each direction: a declared file's own
	// references are never output, so the files IT resolves into are never
	// read.
	declared := make(map[string]struct{})
	clock.lap("closure_manifests")
	targetEvidence := walk.collectIntroduced(present, dependents, declared)
	if walk.err != nil {
		return nil, walk.err
	}
	clock.lap("closure_introduced")
	seedNodeIDs, err := builderSemanticSeedNodeIDs(ctx, req, seeds, deleted, targetEvidence)
	if err != nil {
		return nil, err
	}
	clock.lap("closure_seed_ids")
	if err := b.collectDependents(ctx, req, seedNodeIDs.reverse, dependents); err != nil {
		return nil, err
	}
	if err := b.collectGoModDependents(ctx, req, seedNodeIDs.goMod, dependents); err != nil {
		return nil, err
	}
	clock.lap("closure_dependents")
	// A changed file's clone counterparts are dependents: a body edit can make
	// or break a near-duplicate pair whose other half is recorded in the
	// counterpart's own file.
	if err := b.collectDependenciesSplit(ctx, req, seeds, seedNodeIDs.all, declared, dependents, true); err != nil {
		return nil, err
	}
	clock.lap("closure_dependencies")
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	walk.knownDependents = dependents
	admittedDependents := walk.admitAll(dependents, closureDependent)
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	// One forward hop from the dependents, so their re-derivation binds against
	// the same definitions the layer below bound them to. A dependent's clone
	// counterpart is read for the same reason: its content did not change, so
	// the pair re-derives only if both halves are in the corpus.
	if len(admittedDependents) > 0 {
		nodeIDs, err := builderSeedNodeIDsContext(ctx, req.Base, admittedDependents)
		if err != nil {
			return nil, err
		}
		if err := b.collectDependencies(ctx, req, admittedDependents, nodeIDs, declared); err != nil {
			return nil, err
		}
	}
	walk.markDeclared(walk.admitAll(declared, closureDeclared))
	clock.lap("closure_forward_hop")

	closure := append([]string(nil), walk.order...)
	sort.Strings(closure)
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	report.ClosureDeclaredPaths = walk.declaredPaths()
	report.ClosureDependentPaths = walk.dependentPaths()
	report.ClosureFiles = len(closure)
	report.ClosurePaths = closure
	if walk.truncated() {
		report.ClosureTruncated = true
		report.ClosureDependentsTruncated = walk.dependentsTruncated
		report.ClosureDeclaredTruncated = walk.declaredTruncated
		fields := append([]zap.Field{
			zap.String("repo", req.RepoPrefix),
		}, closureTruncationLogFields(*report)...)
		if req.rejectTruncatedClosure {
			b.Logger.Debug("indexer: sparse generation closure truncated (declined before write)", fields...)
		} else {
			b.Logger.Warn("indexer: sparse generation closure truncated", fields...)
		}
	}
	return closure, nil
}

// closureClass names which of a closure's two budgets an admission draws on.
type closureClass uint8

const (
	// closureDependent is a file whose own payload the change can move.
	closureDependent closureClass = iota
	// closureDeclared is read-only context: read for resolution, withheld from
	// the generation.
	closureDeclared
)

// closureWalk is one build's closure in progress: what it has admitted, whether
// a class cap cut it short, and the per-build index the walk answers its import
// lookups from.
type closureWalk struct {
	b   *SparseGenerationBuilder
	ctx context.Context
	err error
	req BuildRequest
	// limit bounds the dependent class; declaredLimit bounds the declared
	// class. Both are positive whenever affectedClosureContext constructs the walk.
	limit         int
	declaredLimit int

	// seeds are the graph paths of the change set. They are never admitted —
	// the caller already carries them — but they are also never re-offered.
	seeds map[string]struct{}
	// deleted is the repo-relative set the change removed. A file the change
	// deleted cannot be re-derived, whatever still points at it.
	deleted map[string]struct{}

	chosen map[string]struct{}
	order  []string
	// chosenDependents and chosenDeclared are per-class admission counts.
	chosenDependents int
	chosenDeclared   int
	// dependentsTruncated and declaredTruncated name which class was cut.
	dependentsTruncated bool
	declaredTruncated   bool
	// knownDependents is the complete dependent map collected before the
	// admission rounds. Classification is sticky: a path in it is never
	// admitted or marked as declared, even when the declared round runs after
	// the dependent cap cut.
	knownDependents map[string]struct{}
	// declared is the repo-relative subset of order admitted as declared
	// context: read by the pass, withheld from the generation unconditionally.
	declared map[string]struct{}

	// dirIndex and lastDirIndex place an import path on the base corpus's own
	// files, by the same two-step rule the resolver's import cascade uses:
	// exact directory first, last path component second. Built once, on the
	// first import a changed file names, and only then — a change that
	// introduces no import never pays for it.
	dirIndex     map[string][]string
	lastDirIndex map[string][]string
	// fileIndex is the same scan's membership set: what a joined relative
	// specifier's stem is probed against.
	fileIndex map[string]struct{}
	// fileLanguage is the language the same scan records per file.
	fileLanguage map[string]string

	// qualNameFiles is the qualified-name arm's per-specifier placement,
	// filled by prepareQualNames in ONE batched lookup per build. A present
	// key with a nil value is an ANSWERED specifier that no node carries —
	// distinguishing it from an unasked one is what keeps the lazy path from
	// re-issuing a lookup per call.
	qualNameFiles map[string][]string
	// qualNamesBatched is the multi-valued lookup the base could offer, and
	// qualNamesComplete records whether it offered one at all. See
	// closureBatchedQualNames.
	qualNamesBatched  closureQualNameLookup
	qualNamesComplete bool

	// memberIn is the layer below's incoming member_of rows read so far, by
	// type id (see baseMemberInEdges).
	memberIn map[string][]*graph.Edge
}

func (w *closureWalk) truncated() bool {
	return w.dependentsTruncated || w.declaredTruncated
}

// admit offers one graph path to the closure. It reports whether the path
// joined, which is what makes the caller's frontier the NEWLY admitted set
// rather than everything seen.
func (w *closureWalk) admit(graphPath string, class closureClass) bool {
	if class == closureDeclared {
		if _, dep := w.knownDependents[graphPath]; dep {
			class = closureDependent
		}
	}
	if graphPath == "" {
		return false
	}
	if class == closureDeclared && w.declaredTruncated {
		return false
	}
	if class != closureDeclared && w.dependentsTruncated {
		return false
	}
	if _, seed := w.seeds[graphPath]; seed {
		return false
	}
	if _, already := w.chosen[graphPath]; already {
		return false
	}
	rel, owned := builderRelPath(w.req.RepoPrefix, graphPath)
	if !owned {
		return false
	}
	if _, gone := w.deleted[rel]; gone {
		return false
	}
	_, statErr := w.req.Target.Stat(rel)
	if proof := w.req.contentProof; proof.active() {
		proof.probe(proof.abs(rel), statErr == nil, false)
	}
	if statErr != nil {
		// The base layer knows a file the target state does not hold. The
		// caller's change set did not call it deleted, so this is a diff that
		// does not describe the content — skip it rather than plan a read that
		// would fail.
		return false
	}
	switch class {
	case closureDeclared:
		if w.chosenDeclared >= w.declaredLimit {
			w.declaredTruncated = true
			return false
		}
	default:
		if w.chosenDependents >= w.limit {
			w.dependentsTruncated = true
			return false
		}
	}
	w.chosen[graphPath] = struct{}{}
	w.order = append(w.order, rel)
	if class == closureDeclared {
		w.chosenDeclared++
	} else {
		w.chosenDependents++
	}
	return true
}

// admitAll offers a whole round's candidates in sorted order and returns the
// graph paths that joined. Sorting is what makes a truncated closure the same
// closure on every build of the same inputs.
func (w *closureWalk) admitAll(candidates map[string]struct{}, class closureClass) []string {
	if len(candidates) == 0 {
		return nil
	}
	offered := make([]string, 0, len(candidates))
	for graphPath := range candidates {
		offered = append(offered, graphPath)
	}
	sort.Strings(offered)
	var taken []string
	for _, graphPath := range offered {
		if w.admit(graphPath, class) {
			taken = append(taken, graphPath)
		}
	}
	return taken
}

// markDeclared records graph paths the walk just admitted as declared context.
func (w *closureWalk) markDeclared(graphPaths []string) {
	for _, graphPath := range graphPaths {
		if _, dep := w.knownDependents[graphPath]; dep {
			continue
		}
		rel, owned := builderRelPath(w.req.RepoPrefix, graphPath)
		if !owned {
			continue
		}
		if w.declared == nil {
			w.declared = make(map[string]struct{})
		}
		w.declared[rel] = struct{}{}
	}
}

// declaredPaths is the declared context, sorted and repo-relative.
func (w *closureWalk) declaredPaths() []string {
	if len(w.declared) == 0 {
		return nil
	}
	out := make([]string, 0, len(w.declared))
	for rel := range w.declared {
		out = append(out, rel)
	}
	sort.Strings(out)
	return out
}

// dependentPaths is the rest of the closure: the files the change can move,
// sorted and repo-relative.
func (w *closureWalk) dependentPaths() []string {
	var out []string
	for _, rel := range w.order {
		if _, isDeclared := w.declared[rel]; !isDeclared {
			out = append(out, rel)
		}
	}
	sort.Strings(out)
	return out
}

// collectManifests offers every root manifest the target holds.
func (w *closureWalk) collectManifests(out map[string]struct{}) {
	for _, manifest := range rootManifests() {
		_, statErr := w.req.Target.Stat(manifest.path)
		if proof := w.req.contentProof; proof.active() {
			proof.probe(proof.abs(manifest.path), statErr == nil, false)
		}
		if statErr != nil {
			continue
		}
		out[builderGraphPath(w.req.RepoPrefix, manifest.path)] = struct{}{}
	}
}

// A lock change can move a manifest link even when that manifest has
// never had a lock. Keep the affected manifests as payload, not just
// read-only context. Only workspace locks require looking for members.
func (w *closureWalk) collectCargoLockDependents(dependents map[string]struct{}) {
	var workspaces map[string]modules.CargoWorkspaceInfo
	for graphPath := range w.seeds {
		rel, owned := builderRelPath(w.req.RepoPrefix, graphPath)
		if !owned || path.Base(rel) != "Cargo.lock" {
			continue
		}
		dir := path.Dir(rel)
		manifest := cargoJoin(dir, "Cargo.toml")
		dependents[builderGraphPath(w.req.RepoPrefix, manifest)] = struct{}{}
		if info := modules.ParseCargoWorkspaceInfo(w.readTargetManifest(manifest)); info.HasWorkspace {
			if workspaces == nil {
				workspaces = make(map[string]modules.CargoWorkspaceInfo)
			}
			workspaces[dir] = info
		}
	}
	if len(workspaces) == 0 {
		return
	}
	// New/edited manifests are already change seeds. Of the unchanged
	// ones, admit candidates under a changed lock. The linker resolves
	// ownership from the nearest claiming workspace, including exclusions.
	w.buildDirIndexes()
	examined := make(map[string]modules.CargoWorkspaceInfo)
	for graphPath := range w.fileIndex {
		if path.Base(graphPath) != "Cargo.toml" {
			continue
		}
		rel, owned := builderRelPath(w.req.RepoPrefix, graphPath)
		if !owned {
			continue
		}
		dir := path.Dir(rel)
		if _, root := workspaces[dir]; root {
			continue
		}
		for parent := path.Dir(dir); ; parent = path.Dir(parent) {
			if info, ok := workspaces[parent]; ok && modules.CargoWorkspaceClaims(info, cargoRelDir(parent, dir)) {
				if !w.insideNestedCargoWorkspace(dir, parent, examined) {
					dependents[graphPath] = struct{}{}
				}
				break
			}
			if parent == "." {
				break
			}
		}
	}
}

func (w *closureWalk) insideNestedCargoWorkspace(dir, root string, seen map[string]modules.CargoWorkspaceInfo) bool {
	for at := dir; at != root; at = path.Dir(at) {
		manifest := cargoJoin(at, "Cargo.toml")
		if _, indexed := w.fileIndex[builderGraphPath(w.req.RepoPrefix, manifest)]; !indexed {
			continue
		}
		info, ok := seen[at]
		if !ok {
			info = modules.ParseCargoWorkspaceInfo(w.readTargetManifest(manifest))
			seen[at] = info
		}
		if info.HasWorkspace && (at == dir || modules.CargoWorkspaceClaims(info, cargoRelDir(at, dir))) {
			return true
		}
	}
	return false
}

// readTargetManifest reads one manifest from the target state,
// recording the read in the content proof like extractInto does.
func (w *closureWalk) readTargetManifest(rel string) []byte {
	reader, _, err := w.req.Target.Open(rel)
	if err != nil {
		if proof := w.req.contentProof; proof.active() {
			proof.recordRead(proof.abs(rel), nil, err)
		}
		return nil
	}
	src, err := io.ReadAll(reader)
	_ = reader.Close()
	if proof := w.req.contentProof; proof.active() {
		proof.recordRead(proof.abs(rel), src, err)
	}
	if err != nil {
		return nil
	}
	return src
}

// collectIntroduced extracts the changed and added files from the target state
// and offers the base files the change newly binds to, in both directions.
//
// It is the half of the walk the base layer cannot answer on its own, because
// the base layer describes the state the change is replacing. An added file has
// no base nodes, and a modified file's base edges describe the references it
// USED to make, so a reference the change introduces — and a definition it
// introduces — is a link nothing in the base layer draws to the change.
//
// What a changed file now binds INTO is declared context (declared): the pass
// reads it so the changed file resolves the way a whole index resolves it.
// What now binds into a definition the change introduces is a dependent
// (dependents): its own payload moves.
//
// An import specifier the changed file already named in the layer below is not
// placed again. Its binding is one of the file's resolved base edges, which
// collectDependencies already carries, so re-running the directory cascade for
// it could only add every same-named directory in the repository. The rule is
// held to a change set that adds and deletes nothing: an added or removed file
// can change which candidate the cascade reaches first, and then every
// specifier is placed again: whole directories for most languages, and for
// Go the files placeGoImports names.
func (w *closureWalk) collectIntroduced(
	present map[string]struct{},
	dependents map[string]struct{},
	declared map[string]struct{},
) builderSemanticTarget {
	out := declared
	semantic := newBuilderSemanticTarget(present)
	if len(present) == 0 {
		w.collectDeletedSiblingMethodOwners(dependents)
		return semantic
	}
	rels := make([]string, 0, len(present))
	graphPaths := make([]string, 0, len(present))
	for rel := range present {
		rels = append(rels, rel)
	}
	sort.Strings(rels)
	for _, rel := range rels {
		graphPaths = append(graphPaths, builderGraphPath(w.req.RepoPrefix, rel))
	}
	accounted := w.baseAccountedNames(graphPaths)

	refs := closureRefs{
		names:         map[string]closureNameUse{},
		imports:       map[string]map[string]struct{}{},
		defines:       map[string]struct{}{},
		semantic:      &semantic,
		markdownLinks: map[string]struct{}{},
	}
	if w.err != nil {
		return semantic
	}
	for _, rel := range rels {
		// One parse per changed file: a large dirty set is tens of seconds of
		// parsing, so a preempting interactive build is noticed per file.
		if w.ctx != nil {
			if err := w.ctx.Err(); err != nil {
				w.err = err
				return semantic
			}
		}
		w.extractInto(rel, &refs)
	}
	w.collectPlaceholderReferrers(refs.defines, dependents)
	if w.err != nil {
		return semantic
	}
	w.collectImplementsSatisfiers(refs.declarations, refs.siblingMethods, dependents, declared)
	if w.err != nil {
		return semantic
	}

	names := make([]string, 0, len(refs.names))
	for name := range refs.names {
		if _, known := accounted[name]; known {
			continue
		}
		names = append(names, name)
	}
	sort.Strings(names)
	for _, name := range names {
		nodes := w.findNodesByName(name)
		if w.err != nil {
			return semantic
		}
		for _, node := range nodes {
			if node == nil || node.FilePath == "" || !graph.IsReferenceableSymbol(node.Kind) ||
				!refs.names[name].admits(node.Kind) {
				continue
			}
			if node.RepoPrefix != "" && node.RepoPrefix != w.req.RepoPrefix {
				continue
			}
			out[node.FilePath] = struct{}{}
		}
	}

	w.placeQualified(refs.qualified, accounted, out)
	if w.err != nil {
		return semantic
	}

	named := w.baseNamedImports(graphPaths)
	// An added or deleted file can change which candidate the resolver's import
	// cascade reaches, so then no specifier may be skipped.
	settled := w.modifiesOnly()
	var imports, goImports []string
	for importPath, callers := range refs.imports {
		if settled && closureImportAlreadyNamed(importPath, callers, named) {
			continue
		}
		imports = append(imports, importPath)
	}
	sort.Strings(imports)
	// ONE batched qualified-name lookup for the whole specifier set, before any
	// placement runs. Every specifier goes in, relative ones included: the cost
	// of a name the placement never reads is a few bytes of one statement's
	// bind payload, while asking per specifier is a round trip each. One call
	// per build is the invariant TestClosureQualNameLookupIsBatchedOncePerBuild
	// holds the walk to.
	w.prepareQualNames(imports)
	for _, importPath := range imports {
		callers := refs.importCallers(importPath)
		if goImportsOnly(callers) {
			goImports = append(goImports, importPath)
			continue
		}
		for _, graphPath := range w.importedFiles(importPath, callers) {
			out[graphPath] = struct{}{}
		}
	}
	w.placeGoImports(goImports, &refs, named, out)
	w.placeGoReceivers(refs.goReceivers, out)
	if w.err != nil {
		return semantic
	}
	if len(refs.markdownLinks) > 0 {
		// resolveImport binds a Markdown path link by joining it with its file's folder, not by the cascade.
		w.buildDirIndexes()
		for rel := range refs.markdownLinks {
			graphPath := builderGraphPath(w.req.RepoPrefix, rel)
			if _, ok := w.fileIndex[graphPath]; ok {
				out[graphPath] = struct{}{}
			}
		}
	}
	for _, graphPath := range w.pythonStemFiles(refs.pythonStems) {
		out[graphPath] = struct{}{}
	}
	return semantic
}

// pythonStemFiles places relative Python imports, which the resolver binds to
// the file of their stem (resolvePythonRelativeImport), not by the cascade.
func (w *closureWalk) pythonStemFiles(stems map[string]struct{}) []string {
	if len(stems) == 0 {
		return nil
	}
	w.buildDirIndexes()
	var out []string
	for stem := range stems {
		for _, suffix := range []string{".py", "/__init__.py"} {
			if _, ok := w.fileIndex[stem+suffix]; ok {
				out = append(out, stem+suffix)
			}
		}
	}
	return out
}

// placeQualified offers the files that define a symbol the change reaches
// through an import specifier, restricted to the directories the resolver's
// own extern arm accepts for a same-repository candidate
// (resolver.resolveExtern): the directory is the specifier, ends with it, or
// ends with its last path segment. The lookup is by the symbol's name, so it
// places only files DEFINING it, never a whole directory. A name the layer
// below already binds from these files is skipped, as the bare-name set skips
// it; a specifier no directory of the repository matches is an external module
// and places nothing. When the specifier is new to its importer,
// importedFiles places its whole candidate set as well.
func (w *closureWalk) placeQualified(
	qualified map[string]map[string]struct{},
	accounted map[string]struct{},
	out map[string]struct{},
) {
	var module string
	if len(qualified) > 0 && w.req.Target != nil {
		data, _, err := readSourceFile(w.req.Target, "go.mod")
		if err != nil && !errors.Is(err, source.ErrNotInSource) {
			w.err = err
			return
		}
		module = modfile.ModulePath(data)
	}
	specs := make([]string, 0, len(qualified))
	for spec := range qualified {
		specs = append(specs, spec)
	}
	sort.Strings(specs)
	for _, spec := range specs {
		names := make([]string, 0, len(qualified[spec]))
		for name := range qualified[spec] {
			if _, known := accounted[name]; known {
				continue
			}
			names = append(names, name)
		}
		sort.Strings(names)
		for _, name := range names {
			nodes := w.findNodesByName(name)
			if w.err != nil {
				return
			}
			for _, node := range nodes {
				if node == nil || node.FilePath == "" || !graph.IsReferenceableSymbol(node.Kind) {
					continue
				}
				if _, owned := builderRelPath(w.req.RepoPrefix, node.FilePath); !owned ||
					!closureDirNamedBySpec(path.Dir(node.FilePath), spec, w.req.RepoPrefix, module) {
					continue
				}
				out[node.FilePath] = struct{}{}
			}
		}
	}
}

// closureDirNamedBySpec mirrors resolveExtern's same-repository directory
// test on a graph-path directory: the directory ends with the specifier's last
// path segment, is the specifier, ends with it, or names the own-module root.
func closureDirNamedBySpec(dir, spec, repo, module string) bool {
	if module != "" && (spec == module || strings.HasPrefix(spec, module+"/")) && dir == repo+strings.TrimPrefix(spec, module) {
		return true
	}
	if dir == "" || dir == "." || spec == "" {
		return false
	}
	return strings.HasSuffix(dir, "/"+path.Base(spec)) || dir == spec || strings.HasSuffix(dir, spec)
}

// baseNamedImports is, per changed file, every import specifier the layer
// below already records the file importing — its import nodes' paths. An added
// file has none.
func (w *closureWalk) baseNamedImports(graphPaths []string) map[string]map[string]struct{} {
	byFile := w.req.Base.GetFileNodesByPaths(graphPaths)
	named := make(map[string]map[string]struct{}, len(byFile))
	for graphPath, nodes := range byFile {
		rel, owned := builderRelPath(w.req.RepoPrefix, graphPath)
		if !owned {
			continue
		}
		for _, node := range nodes {
			if node == nil || node.Kind != graph.KindImport {
				continue
			}
			spec, _ := node.Meta["path"].(string)
			if spec == "" {
				continue
			}
			if named[rel] == nil {
				named[rel] = make(map[string]struct{})
			}
			named[rel][spec] = struct{}{}
		}
	}
	return named
}

// modifiesOnly reports whether the change set is known and neither adds nor
// deletes a file.
func (w *closureWalk) modifiesOnly() bool {
	for _, change := range w.req.Changes {
		if change.Kind != LayerPathModified {
			return false
		}
	}
	return len(w.req.Changes) > 0
}

// closureImportAlreadyNamed reports whether every file that names spec in the
// target already named it in the layer below.
func closureImportAlreadyNamed(spec string, callers map[string]struct{}, named map[string]map[string]struct{}) bool {
	if len(callers) == 0 {
		return false
	}
	for caller := range callers {
		if _, ok := named[caller][spec]; !ok {
			return false
		}
	}
	return true
}

// collectPlaceholderReferrers offers the base files whose references park on a
// name the change now DEFINES.
//
// It is the other half of the reverse direction. collectDependents walks the
// in-edges of the seeds' BASE nodes, which finds every file already pointing AT
// the change — but a definition the change introduces has no base node for
// anything to point at, and an added file has no base nodes at all. What the
// referring files point at instead is the resolver's placeholder for the bare
// name, so the placeholder identity is the key the reverse lookup has to use.
// Without it a whole index of the target binds the reference while the
// generation keeps the stale placeholder edge showing through from below.
//
// Only a name the base defines NOWHERE is asked. A name the base corpus already
// carries a definition for was already the resolver's to bind or to leave
// parked, by the package proximity and import reachability the closure cannot
// replay; re-offering it would hand the closure every file in the repository
// holding an unbound call to a common method name.
func (w *closureWalk) collectPlaceholderReferrers(defines map[string]struct{}, out map[string]struct{}) {
	ctx := w.ctx
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		w.err = err
		return
	}
	names := make([]string, 0, len(defines))
	for name := range defines {
		if name == "" {
			continue
		}
		names = append(names, name)
	}
	if len(names) == 0 {
		return
	}
	sort.Strings(names)
	// Stage matches before adjacency: a failed page cannot turn a partial
	// definition lookup into a set of newly introduced names.
	if len(names) <= 8 {
		// Small edits retain per-name early stops for common symbol names.
		introduced := names[:0]
		for _, name := range names {
			defined := w.baseDefinesName(name)
			if w.err != nil {
				return
			}
			if !defined {
				introduced = append(introduced, name)
			}
		}
		names = introduced
		if len(names) == 0 {
			return
		}
	} else {
		defined := make(map[string]struct{}, len(names))
		err := graph.VisitNodesByNamesContext(ctx, w.req.Base, names, func(node *graph.Node) bool {
			if w.isBaseDefinition(node) {
				defined[node.Name] = struct{}{}
			}
			return len(defined) < len(names)
		})
		if err != nil {
			w.err = err
			return
		}
		introduced := names[:0]
		for _, name := range names {
			if _, exists := defined[name]; !exists {
				introduced = append(introduced, name)
			}
		}
		names = introduced
		if len(names) == 0 {
			return
		}
	}

	keys := make(map[string]struct{})
	for _, name := range names {
		for _, id := range closurePlaceholderIDs(w.req.RepoPrefix, name) {
			keys[id] = struct{}{}
		}
	}
	placeholders := make([]string, 0, len(keys))
	for id := range keys {
		placeholders = append(placeholders, id)
	}
	sort.Strings(placeholders)

	// Both directions of the placeholder's adjacency are read, because the
	// resolver writes it on both sides: a call parks on it as its TARGET, while
	// the value flow out of an unbound callee runs FROM it. Either way the edge
	// was recorded in the referring file, which is the file the closure wants,
	// so the recorded path answers directly and the far endpoint is only the
	// fallback for an edge base wrote without one.
	//
	// No edge kind is filtered out. A placeholder identity exists only because
	// a reference failed to bind, so every edge touching one IS that reference
	// or a flow derived from it — the identity is the evidence, and a kind test
	// could only lose a file the pass has to re-derive.
	endpoints := make(map[string]struct{})
	claim := func(edge *graph.Edge, far string) {
		if edge.FilePath != "" {
			out[edge.FilePath] = struct{}{}
			return
		}
		if far == "" || graph.IsUnresolvedTarget(far) {
			return
		}
		// IsUnresolvedTarget does not recognise the path-prefixed spelling, so
		// the ids this lookup was keyed on are excluded by name as well.
		if _, placeholder := keys[far]; placeholder {
			return
		}
		endpoints[far] = struct{}{}
	}
	for _, edges := range w.req.Base.GetInEdgesByNodeIDs(placeholders) {
		for _, edge := range edges {
			if edge != nil {
				claim(edge, edge.From)
			}
		}
	}
	for _, edges := range w.req.Base.GetOutEdgesByNodeIDs(placeholders) {
		for _, edge := range edges {
			if edge != nil {
				claim(edge, edge.To)
			}
		}
	}
	builderAddNodeFiles(w.req.Base, endpoints, out)

	if reader, ok := w.req.Base.(graph.RefFactsReader); ok {
		byFile, err := loadRefFactsByTargetsContext(ctx, reader, w.req.RepoPrefix, placeholders)
		if ctxErr := ctx.Err(); ctxErr != nil {
			w.err = ctxErr
			return
		}
		if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
			w.err = err
			return
		}
		if err != nil {
			w.b.Logger.Debug("indexer: closure placeholder fact lookup failed", zap.Error(err))
		}
		for graphPath := range byFile {
			if graphPath != "" {
				out[graphPath] = struct{}{}
			}
		}
	}
}

// baseDefinesName reports whether the base layer carries a definition of this
// name in a file of this repository.
func (w *closureWalk) baseDefinesName(name string) bool {
	ctx := w.ctx
	if ctx == nil {
		ctx = context.Background()
	}
	found := false
	err := graph.VisitNodesByNameContext(ctx, w.req.Base, name, func(node *graph.Node) bool {
		if !w.isBaseDefinition(node) {
			return true
		}
		found = true
		return false
	})
	if err != nil {
		w.err = err
		return false
	}
	return found
}

func (w *closureWalk) isBaseDefinition(node *graph.Node) bool {
	return node != nil && node.FilePath != "" && graph.IsReferenceableSymbol(node.Kind) &&
		(node.RepoPrefix == "" || node.RepoPrefix == w.req.RepoPrefix)
}

// findNodesByName carries the build request context through every closure name
// lookup. Any lookup error is authoritative: callers stop the closure and let
// affectedClosureContext return it rather than consuming a partial result.
func (w *closureWalk) findNodesByName(name string) []*graph.Node {
	nodes, err := graph.FindNodesByNameContext(w.buildContext(), w.req.Base, name)
	if err != nil {
		w.err = err
		return nil
	}
	return nodes
}

// collectImplementsSatisfiers offers the base files whose payload can gain or
// lose an "implements" link because the change adds or alters the other end of
// the pair.
//
// Neither direction of the walk finds such a pair on its own. The resolver's
// method-set inference links a type to an interface when the type owns every
// method the interface names, and the link it writes lives in the TYPE's file.
// A pair about to be linked has no edge in the layer below to follow and no
// name both ends share, so nothing leads from the interface to the type or
// from the type to the interface — the file the link belongs to is never read,
// and the inferred edge a whole index of the same tree has is simply absent.
//
// The two sides the change carries are therefore asked directly, of the layer
// below, by method name:
//
//   - An interface the change adds or alters decides the link of every type
//     that owns its methods. Types that own all of them GAIN the link and types
//     that pointed at it while owning too few LOSE it, and in both cases the
//     link lives in the type's own file — so those files join the DEPENDENTS,
//     are re-derived, and keep their payload when the link actually moved.
//   - A type the change adds or alters decides the link to every interface
//     whose methods it owns. The link lives in this changed file, so those
//     interfaces only have to be READ for the pass to see them: DECLARED
//     context, withheld afterwards like every other read-only file.
//
// Both roots are the method names the declaration carries, never its own name.
// A common name like Close or String answers with every owner in the
// repository, so a type counts only when it owns ALL of an interface's
// methods: the question is an intersection of the owners of each, not a union.
//
// A declaration whose POST-CHANGE method set is the one the layer below already
// holds is skipped whole. Its links are the ones the layer below already holds,
// and re-deriving the files that point at it could only reproduce them — which
// is what keeps a body edit in a file that happens to declare an interface from
// dragging its whole implementer set into the build. The post-change set is
// computed across the declaring file's sibling files (baseMethodsMinusChanged
// plus baseMethodSiblings), because Go spreads a type's methods over every file
// of its package: a file holding `type Disk` and the file holding
// `func (d *Disk) Read` each see only half the set, and the half each one sees
// alone is always different from the base.
func (w *closureWalk) collectImplementsSatisfiers(
	decls []closureDeclaration,
	siblingMethods []closureSiblingMethod,
	dependents map[string]struct{},
	declared map[string]struct{},
) {
	w.collectDeletedSiblingMethodOwners(dependents)
	if w.err != nil {
		return
	}
	if len(decls) == 0 && len(siblingMethods) == 0 {
		return
	}
	w.collectChangedSiblingMethodOwners(decls, siblingMethods, dependents)
	if w.err != nil {
		return
	}
	// Resolve sibling-file methods (`func (d *Disk) Read` in disk_read.go) to
	// their owner type — either another file in this same commit (split add)
	// or an unchanged base file (whose payload must be re-derived).
	if len(siblingMethods) > 0 {
		decls = w.mergeSiblingMethods(decls, siblingMethods)
		if w.err != nil {
			return
		}
	}
	if len(decls) == 0 {
		return
	}
	ifaces := make([]closureDeclaration, 0, len(decls))
	impls := make([]closureDeclaration, 0, len(decls))
	for _, decl := range decls {
		if decl.node == nil {
			continue
		}
		if decl.node.Kind == graph.KindInterface &&
			len(resolver.InterfaceMethodNames(decl.node.Meta)) > 0 {
			ifaces = append(ifaces, decl)
		}
		if len(decl.methods) > 0 &&
			(decl.node.Kind == graph.KindType || decl.node.Kind == graph.KindInterface) {
			impls = append(impls, decl)
		}
	}
	if len(ifaces) == 0 && len(impls) == 0 {
		return
	}
	baseByID := w.baseNodesAtChangedFiles(decls)
	if w.err != nil {
		return
	}
	// The post-change method set of each type declaration, computed across its
	// sibling files. A single file alone sees a partial set — `type Disk` in
	// disk.go and `func (d *Disk) Read` in disk_read.go each declare half of
	// Disk's method set, and either half alone is always different from the
	// base's whole set — which is what made every body edit in such a file
	// look like a moved method set and triggered the scan below. The pooled
	// set only moves when a method really moved, and it is also what makes a
	// commit that adds the type in one file and its method in another (or adds
	// or removes a method in a sibling file) see the complete set.
	methodSets := w.postChangeMethodSets(impls, baseByID)
	if w.err != nil {
		return
	}
	if len(ifaces) > 0 {
		w.collectMovedInterfaceImplementers(ifaces, baseByID, dependents, declared)
		if w.err != nil {
			return
		}
	}
	if len(impls) > 0 {
		w.collectBaseInterfaceSatisfiers(impls, methodSets, baseByID, declared)
	}
}

// postChangeMethodSets computes, for each type or interface declaration in the
// change, the method set the pass derives for the whole type across its
// package's files: the base's member_of methods (baseTypeMethodSets) minus the
// methods the changed files used to contribute (baseOldMethodContributions),
// plus the methods they contribute now (each decl's own methods). A
// declaration the layer below does not hold keeps exactly the changed files'
// contributions, which is what makes a newly added type a moved one, and a
// type whose file the change does not touch at all is absent — its set lives
// entirely in the layer below.
//
// For interface declarations the result is the interface's own declared
// method set: an interface's methods are stated in its own declaration, never
// spread over sibling files.
func (w *closureWalk) postChangeMethodSets(
	impls []closureDeclaration,
	baseByID map[string]*graph.Node,
) map[string]map[string]struct{} {
	out := make(map[string]map[string]struct{}, len(impls))
	if len(impls) == 0 {
		return out
	}
	var typeDecls []closureDeclaration
	for _, decl := range impls {
		if decl.node.Kind == graph.KindType {
			typeDecls = append(typeDecls, decl)
		} else {
			// An interface names its methods in its own declaration, never
			// spread over sibling files.
			out[decl.node.ID] = decl.methods
		}
	}
	if len(typeDecls) == 0 {
		return out
	}
	// The base's whole method set per type id, one batched read of the layer
	// below's member_of rows for every declaration it holds.
	baseSets := w.baseTypeMethodSets(typeDecls, baseByID)
	if w.err != nil {
		return out
	}
	// What each changed file used to contribute to each declaration, from the
	// same rows — the part of the base set that comes out. The changed files
	// are the files the change carries, so the old contribution is read from
	// the changed files' own member_of rows, not from every file in the
	// package.
	old := w.baseOldMethodContributions(typeDecls, baseByID)
	if w.err != nil {
		return out
	}
	for _, decl := range typeDecls {
		post := make(map[string]struct{}, len(decl.methods))
		for name := range baseSets[decl.node.ID] {
			post[name] = struct{}{}
		}
		for name := range old[decl.node.ID] {
			delete(post, name)
		}
		for name := range decl.methods {
			post[name] = struct{}{}
		}
		out[decl.node.ID] = post
	}
	return out
}

// baseOldMethodContributions reads, for each of the change's declarations the
// layer below holds, the method names the changed files' own member_of rows
// contributed to it. These are the rows a re-extraction of the changed files
// replaces wholesale: whatever they carried comes out of the base set before
// the files' new contribution goes in. It is one batched read of the changed
// files' nodes, then one of the method rows those member_of edges name.
func (w *closureWalk) baseOldMethodContributions(
	impls []closureDeclaration,
	baseByID map[string]*graph.Node,
) map[string]map[string]struct{} {
	// The changed files are the files the change carries: the walk's seeds
	// plus the deleted files. A declaration merged from a sibling method file
	// carries the owner type's node (and so the owner's file path), not the
	// path of the file that actually changed, so deriving the set from the
	// declarations would subtract the owner file's old methods instead of the
	// sibling file's. The filter is by file, not by declaration, so one
	// declaration's old contribution is read from every changed file.
	changedFiles := make(map[string]struct{}, len(w.seeds)+len(w.deleted))
	for graphPath := range w.seeds {
		changedFiles[graphPath] = struct{}{}
	}
	for rel := range w.deleted {
		changedFiles[builderGraphPath(w.req.RepoPrefix, rel)] = struct{}{}
	}
	ownerByMethodID := make(map[string]string)
	ids := make([]string, 0, len(impls))
	for _, decl := range impls {
		if baseByID[decl.node.ID] == nil {
			continue
		}
		ids = append(ids, decl.node.ID)
	}
	if len(ids) == 0 {
		return nil
	}
	sort.Strings(ids)
	for _, edges := range w.baseMemberInEdges(ids) {
		for _, edge := range edges {
			if edge == nil || edge.Kind != graph.EdgeMemberOf || edge.From == "" {
				continue
			}
			if edge.FilePath != "" {
				if _, changed := changedFiles[edge.FilePath]; !changed {
					continue
				}
			}
			ownerByMethodID[edge.From] = edge.To
		}
	}
	if len(ownerByMethodID) == 0 {
		return nil
	}
	methodIDs := make([]string, 0, len(ownerByMethodID))
	for id := range ownerByMethodID {
		methodIDs = append(methodIDs, id)
	}
	sort.Strings(methodIDs)
	nodes := w.req.Base.GetNodesByIDs(methodIDs)
	out := make(map[string]map[string]struct{})
	for _, id := range methodIDs {
		node := nodes[id]
		if node == nil || node.Kind != graph.KindMethod || node.Name == "" {
			continue
		}
		owner := ownerByMethodID[id]
		set := out[owner]
		if set == nil {
			set = make(map[string]struct{})
			out[owner] = set
		}
		set[node.Name] = struct{}{}
	}
	return out
}

// collectDeletedSiblingMethodOwners pulls the owner type's file into
// dependents whenever a deleted file previously contributed member_of methods
// to a type defined in another file (e.g. deleting store/disk_read.go while
// store/disk.go stays unchanged). Modified files go through
// collectChangedSiblingMethodOwners instead, which only fires when their
// method names for the owner type really moved.
func (w *closureWalk) collectDeletedSiblingMethodOwners(dependents map[string]struct{}) {
	if len(w.deleted) == 0 {
		return
	}
	seen := make(map[string]struct{}, len(w.deleted))
	paths := make([]string, 0, len(w.deleted))
	for rel := range w.deleted {
		p := builderGraphPath(w.req.RepoPrefix, rel)
		if _, dup := seen[p]; !dup {
			seen[p] = struct{}{}
			paths = append(paths, p)
		}
	}
	sort.Strings(paths)
	methodIDs := make([]string, 0)
	for _, nodes := range w.req.Base.GetFileNodesByPaths(paths) {
		for _, n := range nodes {
			if n != nil && n.Kind == graph.KindMethod && n.ID != "" {
				methodIDs = append(methodIDs, n.ID)
			}
		}
	}
	if len(methodIDs) == 0 {
		return
	}
	sort.Strings(methodIDs)
	owners := make(map[string]struct{})
	for _, edges := range w.baseMemberOutEdges(methodIDs) {
		for _, edge := range edges {
			if edge == nil || edge.Kind != graph.EdgeMemberOf || edge.To == "" {
				continue
			}
			owners[edge.To] = struct{}{}
		}
	}
	if len(owners) == 0 {
		return
	}
	if err := builderAddNodeFilesContext(w.buildContext(), w.req.Base, owners, dependents); err != nil {
		w.err = err
	}
}

// collectChangedSiblingMethodOwners adds the owner type's file to dependents
// when a modified seed file's method names for that type really changed, and
// only for languages where ImplementsByMethodSet is true. A body-only edit in
// a method-only sibling file leaves its method names untouched, so the type's
// method set did not move and its file must not be pulled into the build.
func (w *closureWalk) collectChangedSiblingMethodOwners(
	decls []closureDeclaration,
	siblingMethods []closureSiblingMethod,
	dependents map[string]struct{},
) {
	type fileReceiver struct {
		file     string
		receiver string
	}
	current := make(map[fileReceiver]map[string]struct{})
	addCurrent := func(file, receiver, method string) {
		if file == "" || receiver == "" || method == "" {
			return
		}
		key := fileReceiver{file: builderGraphPath(w.req.RepoPrefix, file), receiver: receiver}
		set := current[key]
		if set == nil {
			set = make(map[string]struct{})
			current[key] = set
		}
		set[method] = struct{}{}
	}
	for _, decl := range decls {
		if decl.node == nil || decl.node.Name == "" {
			continue
		}
		for name := range decl.methods {
			addCurrent(decl.file, decl.node.Name, name)
		}
	}
	for _, sm := range siblingMethods {
		addCurrent(sm.file, sm.receiver, sm.method)
	}

	deletedGraph := make(map[string]struct{}, len(w.deleted))
	for rel := range w.deleted {
		deletedGraph[builderGraphPath(w.req.RepoPrefix, rel)] = struct{}{}
	}
	paths := make([]string, 0, len(w.seeds))
	for graphPath := range w.seeds {
		if _, gone := deletedGraph[graphPath]; gone {
			continue
		}
		paths = append(paths, graphPath)
	}
	sort.Strings(paths)

	base := make(map[fileReceiver]map[string]struct{})
	baseOwner := make(map[fileReceiver]*graph.Node)
	byFile := w.req.Base.GetFileNodesByPaths(paths)
	methodName := make(map[string]string)
	methodPath := make(map[string]string)
	for graphPath, nodes := range byFile {
		for _, node := range nodes {
			if node == nil || node.Kind != graph.KindMethod || node.ID == "" || node.Name == "" {
				continue
			}
			methodName[node.ID] = node.Name
			methodPath[node.ID] = graphPath
		}
	}
	if len(methodName) > 0 {
		methodIDs := make([]string, 0, len(methodName))
		for id := range methodName {
			methodIDs = append(methodIDs, id)
		}
		sort.Strings(methodIDs)
		ownerByMethod := make(map[string]string)
		for _, edges := range w.baseMemberOutEdges(methodIDs) {
			for _, edge := range edges {
				if edge == nil || edge.Kind != graph.EdgeMemberOf || edge.From == "" || edge.To == "" {
					continue
				}
				ownerByMethod[edge.From] = edge.To
			}
		}
		ownerIDs := make(map[string]struct{})
		for _, ownerID := range ownerByMethod {
			ownerIDs[ownerID] = struct{}{}
		}
		ownerList := make([]string, 0, len(ownerIDs))
		for id := range ownerIDs {
			ownerList = append(ownerList, id)
		}
		sort.Strings(ownerList)
		ownerNodes := w.req.Base.GetNodesByIDs(ownerList)
		for methodID, ownerID := range ownerByMethod {
			name := methodName[methodID]
			graphPath := methodPath[methodID]
			ownerNode := ownerNodes[ownerID]
			if name == "" || graphPath == "" || ownerNode == nil || ownerNode.Name == "" {
				continue
			}
			key := fileReceiver{file: graphPath, receiver: ownerNode.Name}
			set := base[key]
			if set == nil {
				set = make(map[string]struct{})
				base[key] = set
			}
			set[name] = struct{}{}
			baseOwner[key] = ownerNode
		}
	}

	keys := make(map[fileReceiver]struct{}, len(current)+len(base))
	for key := range current {
		keys[key] = struct{}{}
	}
	for key := range base {
		keys[key] = struct{}{}
	}
	changed := make([]fileReceiver, 0)
	for key := range keys {
		if !closureSameMethodSets(current[key], base[key]) {
			changed = append(changed, key)
		}
	}
	if len(changed) == 0 {
		return
	}
	sort.Slice(changed, func(i, j int) bool {
		if changed[i].file != changed[j].file {
			return changed[i].file < changed[j].file
		}
		return changed[i].receiver < changed[j].receiver
	})
	resolved := make(map[string]*graph.Node)
	for _, key := range changed {
		owner := baseOwner[key]
		if owner == nil {
			if node, cached := resolved[key.receiver]; cached {
				owner = node
			} else {
				rel, _ := builderRelPath(w.req.RepoPrefix, key.file)
				for _, node := range w.findNodesByName(key.receiver) {
					if w.err != nil {
						return
					}
					if node == nil || node.ID == "" || node.FilePath == "" {
						continue
					}
					if node.Kind != graph.KindType && node.Kind != graph.KindInterface {
						continue
					}
					if node.RepoPrefix != "" && w.req.RepoPrefix != "" && node.RepoPrefix != w.req.RepoPrefix {
						continue
					}
					if path.Dir(node.FilePath) != path.Dir(key.file) && path.Dir(rel) != path.Dir(node.FilePath) {
						continue
					}
					owner = node
					break
				}
				resolved[key.receiver] = owner
			}
		}
		if owner == nil || owner.FilePath == "" {
			continue
		}
		if !resolver.ImplementsByMethodSet(owner) {
			continue
		}
		dependents[owner.FilePath] = struct{}{}
	}
}

// mergeSiblingMethods pools methods declared in sibling files (files holding
// `func (r *T) M` without `type T`) into T's declaration when T is in the same
// commit, or appends a synthetic declaration for T's base node so its
// post-change method set and matching interfaces update. The owner file is
// added as a dependent by collectChangedSiblingMethodOwners, which only does
// so when the sibling file's method names for T really moved.
func (w *closureWalk) mergeSiblingMethods(
	decls []closureDeclaration,
	siblingMethods []closureSiblingMethod,
) []closureDeclaration {
	type pkgTypeKey struct {
		dir  string
		name string
	}
	idxByKey := make(map[pkgTypeKey]int, len(decls))
	for i, d := range decls {
		if d.node == nil || (d.node.Kind != graph.KindType && d.node.Kind != graph.KindInterface) || d.node.Name == "" {
			continue
		}
		idxByKey[pkgTypeKey{dir: path.Dir(d.file), name: d.node.Name}] = i
	}
	out := make([]closureDeclaration, len(decls))
	copy(out, decls)
	for _, sm := range siblingMethods {
		key := pkgTypeKey{dir: sm.dir, name: sm.receiver}
		if idx, ok := idxByKey[key]; ok {
			if out[idx].methods == nil {
				out[idx].methods = make(map[string]struct{})
			}
			out[idx].methods[sm.method] = struct{}{}
			continue
		}
		// Owner type is not in this commit: look it up in the same package in base.
		for _, node := range w.findNodesByName(sm.receiver) {
			if w.err != nil {
				return nil
			}
			if node == nil || node.ID == "" || node.FilePath == "" {
				continue
			}
			if node.Kind != graph.KindType && node.Kind != graph.KindInterface {
				continue
			}
			if node.RepoPrefix != "" && w.req.RepoPrefix != "" && node.RepoPrefix != w.req.RepoPrefix {
				continue
			}
			rel, owned := builderRelPath(w.req.RepoPrefix, node.FilePath)
			if !owned || path.Dir(rel) != sm.dir {
				continue
			}
			idxByKey[key] = len(out)
			out = append(out, closureDeclaration{
				node:    node,
				file:    rel,
				methods: map[string]struct{}{sm.method: {}},
			})
			break
		}
	}
	return out
}

// baseNodesAtChangedFiles reads the layer below's own nodes for the files the
// change touches, keyed by node id. It is what tells a declaration the change
// moved from one it only re-states, and it costs one batched read of the
// change set.
func (w *closureWalk) baseNodesAtChangedFiles(decls []closureDeclaration) map[string]*graph.Node {
	seen := make(map[string]struct{}, len(decls))
	paths := make([]string, 0, len(decls))
	for _, decl := range decls {
		if decl.node == nil || decl.node.FilePath == "" {
			continue
		}
		if _, dup := seen[decl.node.FilePath]; dup {
			continue
		}
		seen[decl.node.FilePath] = struct{}{}
		paths = append(paths, decl.node.FilePath)
	}
	if len(paths) == 0 {
		return nil
	}
	sort.Strings(paths)
	byID := make(map[string]*graph.Node)
	for _, nodes := range w.req.Base.GetFileNodesByPaths(paths) {
		for _, node := range nodes {
			if node != nil && node.ID != "" {
				byID[node.ID] = node
			}
		}
	}
	return byID
}

// collectMovedInterfaceImplementers re-derives the files of the types whose
// "implements" link an interface the change adds or alters decides.
func (w *closureWalk) collectMovedInterfaceImplementers(
	ifaces []closureDeclaration,
	baseByID map[string]*graph.Node,
	dependents map[string]struct{},
	declared map[string]struct{},
) {
	// Which interfaces the change really moved. A file declares its interfaces
	// under stable identities, so a declaration the layer below holds with the
	// same method set is one whose links already exist there.
	moved := make([]closureDeclaration, 0, len(ifaces))
	movedFiles := make(map[string]struct{}, len(ifaces))
	movedIDs := make(map[string]struct{}, len(ifaces))
	currentIDs := make(map[string]struct{}, len(ifaces))
	for _, decl := range ifaces {
		currentIDs[decl.node.ID] = struct{}{}
		base := baseByID[decl.node.ID]
		if base != nil && base.Kind == graph.KindInterface &&
			closureSameMethodNames(resolver.InterfaceMethodNames(base.Meta),
				resolver.InterfaceMethodNames(decl.node.Meta)) {
			continue
		}
		moved = append(moved, decl)
		movedFiles[decl.file] = struct{}{}
		movedIDs[decl.node.ID] = struct{}{}
	}
	if len(moved) == 0 {
		return
	}

	// Only implementers of the changed interfaces (plus any that disappeared
	// from those files): untouched sibling interfaces keep their existing links.
	var existing []string
	for id, node := range baseByID {
		if node == nil || node.Kind != graph.KindInterface {
			continue
		}
		rel, owned := builderRelPath(w.req.RepoPrefix, node.FilePath)
		if !owned {
			continue
		}
		if _, inMovedFile := movedFiles[rel]; !inMovedFile {
			continue
		}
		_, isMoved := movedIDs[id]
		_, stillPresent := currentIDs[id]
		if isMoved || !stillPresent {
			existing = append(existing, id)
		}
	}
	if len(existing) > 0 {
		sort.Strings(existing)
		from := make(map[string]struct{})
		for _, edges := range w.req.Base.GetInEdgesByNodeIDs(existing) {
			for _, edge := range edges {
				if edge == nil || edge.Kind != graph.EdgeImplements || edge.From == "" {
					continue
				}
				from[edge.From] = struct{}{}
			}
		}
		if err := builderAddNodeFilesContext(w.buildContext(), w.req.Base, from, dependents); err != nil {
			w.err = err
			return
		}
	}

	// The other half: the types below that own every method the interface now
	// names. They hold no link at all — that is the pair the closure has to
	// discover — so they come from a lookup by method name, anchored on the
	// rarest method name of each interface: every satisfying type owns that
	// method, so the anchor's owners are the only candidates, and a common
	// name like Close or String never brings in every owner in the repository.
	// Each candidate's full method set is then checked against the interface,
	// the way visitImplementationMatches does it.
	type ifaceAnchor struct {
		decl   closureDeclaration
		anchor string
	}
	var anchors []ifaceAnchor
	for _, decl := range moved {
		methods := resolver.InterfaceMethodNames(decl.node.Meta)
		if len(methods) == 0 {
			continue
		}
		set := make(map[string]struct{}, len(methods))
		for _, name := range methods {
			set[name] = struct{}{}
		}
		anchor := closureRarestMethodName(w, set)
		if w.err != nil {
			return
		}
		if anchor != "" {
			anchors = append(anchors, ifaceAnchor{decl: decl, anchor: anchor})
		}
	}
	if len(anchors) == 0 {
		return
	}
	// One owner read per distinct anchor, shared by every interface that
	// anchors on it.
	anchorOwners := make(map[string]map[string]struct{}, len(anchors))
	for _, a := range anchors {
		if _, done := anchorOwners[a.anchor]; done {
			continue
		}
		owners := w.baseMethodOwners([]string{a.anchor})
		if w.err != nil {
			return
		}
		anchorOwners[a.anchor] = owners[a.anchor]
	}
	candidateIDs := make(map[string]struct{})
	for _, a := range anchors {
		for id := range anchorOwners[a.anchor] {
			candidateIDs[id] = struct{}{}
		}
	}
	if len(candidateIDs) == 0 {
		return
	}
	list := make([]string, 0, len(candidateIDs))
	for id := range candidateIDs {
		list = append(list, id)
	}
	sort.Strings(list)
	nodes := w.req.Base.GetNodesByIDs(list)
	fullSets := w.baseMethodSetsByIDs(list)
	if w.err != nil {
		return
	}
	for _, a := range anchors {
		methods := resolver.InterfaceMethodNames(a.decl.node.Meta)
		for id := range anchorOwners[a.anchor] {
			node := nodes[id]
			if node == nil || node.ID == a.decl.node.ID || node.FilePath == "" {
				continue
			}
			if node.Kind != graph.KindType && node.Kind != graph.KindInterface {
				continue
			}
			if !resolver.MethodSetGuessPairAllowed(node, a.decl.node) {
				continue
			}
			if !closureMethodsContained(fullSets[id], methods) {
				continue
			}
			dependents[node.FilePath] = struct{}{}
			// The type's sibling method files are context too: its
			// re-derivation reads the whole method set, and a method in a
			// sibling file is only visible if that file is read as well.
			w.collectSiblingMethodFiles(closureDeclaration{node: node}, declared)
		}
	}
}

// collectBaseInterfaceSatisfiers offers the layer below's interfaces that a
// type the change adds or alters now satisfies, as declared context.
//
// The link belongs to the changed file, so the interface only has to be in the
// pass for the inference to see the pair: it is read and withheld, exactly like
// the other context a changed file resolves into.
//
// The interfaces are looked up through a method-name posting kept per base
// layer and read only when at least one type actually moved, scoped to this
// repository. For each moved type we take the union of posting[m] across its
// post-change method set (a satisfied interface can be a strict subset of the
// type's methods, so anchoring on one method would miss smaller interfaces),
// deduplicate candidates, and verify the full subset relation.
//
// Closure cap: if a tiny new interface like `interface{ String() string }`
// matches more files than the closure cap allows, closureWalk marks the report
// truncated and falls back to the builder's existing bounded/full handling so
// correctness is never silently traded away.
func (w *closureWalk) collectBaseInterfaceSatisfiers(
	impls []closureDeclaration,
	methodSets map[string]map[string]struct{},
	baseByID map[string]*graph.Node,
	declared map[string]struct{},
) {
	// A type whose post-change method set is the one the layer below already
	// holds links the interfaces it linked before. Only the moved ones can
	// reach a new interface, and asking the layer below first is what keeps a
	// body edit from building the posting at all.
	baseSets := w.baseTypeMethodSets(impls, baseByID)
	if w.err != nil {
		return
	}
	moved := make([]closureDeclaration, 0, len(impls))
	for _, decl := range impls {
		if decl.node == nil {
			continue
		}
		if !resolver.ImplementsByMethodSet(decl.node) {
			continue
		}
		if base := baseSets[decl.node.ID]; base != nil && closureSameMethodSets(base, methodSets[decl.node.ID]) {
			continue
		}
		moved = append(moved, decl)
	}
	if len(moved) == 0 {
		return
	}

	names := make(map[string]struct{})
	for _, decl := range moved {
		for name := range methodSets[decl.node.ID] {
			names[name] = struct{}{}
		}
	}
	posting := w.baseInterfacePosting(names)
	if w.err != nil || len(posting) == 0 {
		return
	}
	for _, decl := range moved {
		methods := methodSets[decl.node.ID]
		if len(methods) == 0 {
			continue
		}
		seen := make(map[string]struct{})
		matched := false
		for name := range methods {
			for _, node := range posting[name] {
				if node == nil || node.ID == "" || node.FilePath == "" {
					continue
				}
				if _, dup := seen[node.ID]; dup {
					continue
				}
				seen[node.ID] = struct{}{}
				if !resolver.MethodSetGuessPairAllowed(decl.node, node) {
					continue
				}
				if closureMethodsContained(methods, resolver.InterfaceMethodNames(node.Meta)) {
					declared[node.FilePath] = struct{}{}
					matched = true
				}
			}
		}
		if matched {
			// The type's sibling method files are context too: the inference
			// reads the type's whole method set, and a method declared in a
			// sibling file is only visible if that file is read as well.
			w.collectSiblingMethodFiles(decl, declared)
		}
	}
}

// closureRarestMethodName returns the method name in set that the layer below
// owns the fewest methods for, or "" when the set is empty. It is the anchor
// the interface posting is built from: every interface a type satisfies names
// the anchor, so the posting is complete, and the rarest name keeps it small.
func closureRarestMethodName(w *closureWalk, set map[string]struct{}) string {
	if len(set) == 0 {
		return ""
	}
	names := make([]string, 0, len(set))
	for name := range set {
		names = append(names, name)
	}
	sort.Strings(names)
	if len(names) == 1 {
		return names[0]
	}
	rarest := ""
	rarestCount := 0
	for _, name := range names {
		count := len(w.findNodesByName(name))
		if w.err != nil {
			return ""
		}
		if rarest == "" || count < rarestCount {
			rarest, rarestCount = name, count
		}
	}
	return rarest
}

// collectSiblingMethodFiles offers the layer below's files that declare methods
// of decl's type, as declared context. The inference reads a type's whole
// method set, so a method declared in a sibling file is only visible if that
// file is read as well; without it the pass sees a partial set and the link
// is missed. The sibling files are the files of the member_of edges into the
// type, not every file in the directory: only a file that actually declares
// one of the type's methods can move its set.
func (w *closureWalk) collectSiblingMethodFiles(
	decl closureDeclaration,
	declared map[string]struct{},
) {
	if decl.node == nil || decl.node.FilePath == "" {
		return
	}
	for _, edges := range w.baseMemberInEdges([]string{decl.node.ID}) {
		for _, edge := range edges {
			if edge == nil || edge.Kind != graph.EdgeMemberOf || edge.From == "" {
				continue
			}
			if edge.FilePath == "" || edge.FilePath == decl.node.FilePath {
				continue
			}
			if _, ok := declared[edge.FilePath]; ok {
				continue
			}
			declared[edge.FilePath] = struct{}{}
		}
	}
}

// buildContext is the build context, or a live one when the walk was built
// without it.
func (w *closureWalk) buildContext() context.Context {
	if w.ctx != nil {
		return w.ctx
	}
	return context.Background()
}

// baseMethodOwners maps each method name to the ids of the base nodes that own
// a method of that name. Methods live with their owner through the member_of
// relation, so their owners are one batched edge read away.
func (w *closureWalk) baseMethodOwners(names []string) map[string]map[string]struct{} {
	owners := make(map[string]map[string]struct{}, len(names))
	if len(names) == 0 {
		return owners
	}
	methodNames := make(map[string]string)
	for _, name := range names {
		for _, node := range w.findNodesByName(name) {
			if w.err != nil {
				return nil
			}
			if node == nil || node.ID == "" || node.Name != name || node.Kind != graph.KindMethod {
				continue
			}
			if node.RepoPrefix != "" && node.RepoPrefix != w.req.RepoPrefix {
				continue
			}
			methodNames[node.ID] = name
		}
	}
	if len(methodNames) == 0 {
		return owners
	}
	ids := make([]string, 0, len(methodNames))
	for id := range methodNames {
		ids = append(ids, id)
	}
	sort.Strings(ids)
	for _, edges := range w.baseMemberOutEdges(ids) {
		for _, edge := range edges {
			if edge == nil || edge.Kind != graph.EdgeMemberOf || edge.To == "" {
				continue
			}
			name := methodNames[edge.From]
			if name == "" {
				continue
			}
			set := owners[name]
			if set == nil {
				set = make(map[string]struct{})
				owners[name] = set
			}
			set[edge.To] = struct{}{}
		}
	}
	return owners
}

// baseTypeMethodSets reads the method set the layer below gives each of these
// declarations — the same member_of relation the method-set inference reads for
// its type side. Declarations the layer below does not hold are absent from the
// result, which is what makes a newly added type a moved one.
func (w *closureWalk) baseTypeMethodSets(
	impls []closureDeclaration,
	baseByID map[string]*graph.Node,
) map[string]map[string]struct{} {
	ids := make([]string, 0, len(impls))
	for _, decl := range impls {
		if base := baseByID[decl.node.ID]; base != nil {
			ids = append(ids, decl.node.ID)
		}
	}
	out := make(map[string]map[string]struct{}, len(ids))
	if len(ids) == 0 {
		return out
	}
	sort.Strings(ids)
	byOwner := make(map[string]string)
	for owner, edges := range w.baseMemberInEdges(ids) {
		for _, edge := range edges {
			if edge == nil || edge.Kind != graph.EdgeMemberOf || edge.From == "" {
				continue
			}
			byOwner[edge.From] = owner
		}
	}
	if len(byOwner) == 0 {
		return out
	}
	methodIDs := make([]string, 0, len(byOwner))
	for id := range byOwner {
		methodIDs = append(methodIDs, id)
	}
	sort.Strings(methodIDs)
	nodes := w.req.Base.GetNodesByIDs(methodIDs)
	for _, id := range methodIDs {
		node := nodes[id]
		if node == nil || node.Kind != graph.KindMethod || node.Name == "" {
			continue
		}
		owner := byOwner[id]
		set := out[owner]
		if set == nil {
			set = make(map[string]struct{})
			out[owner] = set
		}
		set[node.Name] = struct{}{}
	}
	return out
}

// baseMethodSetsByIDs reads the full method set of each owner id in the layer
// below, through the same member_of relation the method-set inference reads.
// It is the candidate check behind the rarest-anchor search: an anchor
// proposes owners, and only a candidate whose whole set covers the interface
// counts.
func (w *closureWalk) baseMethodSetsByIDs(ids []string) map[string]map[string]struct{} {
	out := make(map[string]map[string]struct{}, len(ids))
	if len(ids) == 0 {
		return out
	}
	sort.Strings(ids)
	byOwner := make(map[string]string)
	for owner, edges := range w.baseMemberInEdges(ids) {
		for _, edge := range edges {
			if edge == nil || edge.Kind != graph.EdgeMemberOf || edge.From == "" {
				continue
			}
			byOwner[edge.From] = owner
		}
	}
	if len(byOwner) == 0 {
		return out
	}
	methodIDs := make([]string, 0, len(byOwner))
	for id := range byOwner {
		methodIDs = append(methodIDs, id)
	}
	sort.Strings(methodIDs)
	nodes := w.req.Base.GetNodesByIDs(methodIDs)
	for _, id := range methodIDs {
		node := nodes[id]
		if node == nil || node.Kind != graph.KindMethod || node.Name == "" {
			continue
		}
		owner := byOwner[id]
		set := out[owner]
		if set == nil {
			set = make(map[string]struct{})
			out[owner] = set
		}
		set[node.Name] = struct{}{}
	}
	return out
}

// closureMethodsContained reports whether a declaration owning every name in
// have also satisfies an interface naming methods.
func closureMethodsContained(have map[string]struct{}, methods []string) bool {
	if len(methods) == 0 {
		return false
	}
	for _, name := range methods {
		if _, ok := have[name]; !ok {
			return false
		}
	}
	return true
}

// closureSameMethodNames compares two method-name lists as sets.
func closureSameMethodNames(a, b []string) bool {
	set := make(map[string]struct{}, len(a))
	for _, name := range a {
		set[name] = struct{}{}
	}
	return len(set) == len(b) && closureMethodsContained(set, b)
}

// closureSameMethodSets compares two method-name sets.
func closureSameMethodSets(a, b map[string]struct{}) bool {
	if len(a) != len(b) {
		return false
	}
	for name := range a {
		if _, ok := b[name]; !ok {
			return false
		}
	}
	return true
}

// closurePlaceholderIDs spells every id an unbound reference to name parks on.
//
// Two axes. A reference is either a free-standing call (`unresolved::Foo`) or a
// member call (`unresolved::*.foo`), and the repo-prefix stamp leaves an edge's
// TARGET bare while prefixing its SOURCE — so the same placeholder appears bare
// where it is pointed at and path-prefixed where it points. The multi-repo COPY
// rewrite spells a third form, which UnresolvedNameCandidateIDs supplies.
//
// Every id is a point query against the edge index, so offering a shape this
// store does not use costs a miss rather than a scan.
func closurePlaceholderIDs(repoPrefix, name string) []string {
	ids := graph.UnresolvedNameCandidateIDs(&graph.Node{Name: name, RepoPrefix: repoPrefix})
	if repoPrefix == "" {
		return ids
	}
	return append(ids,
		repoPrefix+"/"+graph.UnresolvedMarker+name,
		repoPrefix+"/"+graph.UnresolvedMarker+"*."+name,
	)
}

// baseAccountedNames is every symbol name the base layer already has an answer
// for from these files — the target of a resolved reference, and the name a
// reference it could NOT resolve parked on.
//
// It is what keeps the name lookup to what the change actually INTRODUCED, and
// that is not an optimisation. A bare name is not evidence on its own: the
// resolver picks one definition out of everything sharing it, by package
// proximity and import reachability the closure cannot replay, while a lookup
// by name alone offers every one of them. For a name the base already answers
// there is nothing to offer — a resolved one already had its file placed by
// collectDependencies, and an unresolved one is a reference a whole index of
// the same corpus does not bind either. Re-offering both is how a comment-only
// change to a file in a large package ends up dragging a third of the package
// in behind the word "Close".
//
// It reads in bounded chunks and checks the build context between them: a
// background build over a large dirty set spends tens of seconds here, and an
// interactive build waiting for the lane cancels that context to preempt it.
func (w *closureWalk) baseAccountedNames(graphPaths []string) map[string]struct{} {
	ctx := w.ctx
	if ctx == nil {
		ctx = context.Background()
	}
	var ids []string
	for _, chunk := range closureChunks(graphPaths, closureReadChunk) {
		chunkIDs, err := builderSeedNodeIDsContext(ctx, w.req.Base, chunk)
		if err != nil {
			w.err = err
			return nil
		}
		ids = append(ids, chunkIDs...)
	}
	if len(ids) == 0 {
		return nil
	}
	names := make(map[string]struct{})
	targets := make(map[string]struct{})
	account := func(id string) {
		if id == "" {
			return
		}
		if graph.IsUnresolvedTarget(id) {
			// An import placeholder spells a module path, not a symbol
			// name; there is nothing about it for a name lookup to skip.
			parked := graph.UnresolvedName(id)
			if name := closureBareName(parked); name != "" && !strings.HasPrefix(parked, "import::") {
				names[name] = struct{}{}
			}
			return
		}
		targets[id] = struct{}{}
	}
	// Every edge the layer below recorded in these files is read, whatever
	// its kind and whichever side of it the file's symbol stands on. The
	// extraction's vocabulary is read from both endpoints of every edge
	// (closureRefs.collect) — a value flowing out of a callee is recorded in
	// the caller with the CALLEE as its source — so a name is accounted from
	// the same place, or every callee a value flows out of looks newly
	// introduced and the name lookup offers every file defining that name.
	recorded := make(map[string]struct{}, len(graphPaths))
	for _, graphPath := range graphPaths {
		recorded[graphPath] = struct{}{}
	}
	// Endpoint-only projections, when the base serves them: the same rows
	// without decoding every edge's Meta (the full-row read below was most of
	// the plan phase on a real repository).
	if proj, ok := graph.EdgeEndpointsOf(w.req.Base); ok {
		seeds := make(map[string]struct{}, len(ids))
		for _, id := range ids {
			seeds[id] = struct{}{}
		}
		// Every edge recorded in these files, whichever side stands on a
		// seed: the out-edge "recorded here" arm and the whole in-edge arm.
		for _, chunk := range closureChunks(graphPaths, closureReadChunk) {
			if err := ctx.Err(); err != nil {
				w.err = err
				return nil
			}
			for _, e := range proj.EdgeEndpointsRecordedAt(chunk) {
				if _, out := seeds[e.From]; out {
					account(e.To)
				}
				if _, in := seeds[e.To]; in {
					account(e.From)
				}
			}
		}
		// Carried-kind out-edges recorded anywhere; overlaps the above
		// idempotently.
		for _, chunk := range closureChunks(ids, closureReadChunk*64) {
			if err := ctx.Err(); err != nil {
				w.err = err
				return nil
			}
			for _, e := range proj.EdgeEndpointsFrom(chunk, closureCarriedEdgeKinds) {
				account(e.To)
			}
		}
		if err := ctx.Err(); err != nil {
			w.err = err
			return nil
		}
		if len(targets) == 0 {
			return names
		}
		list := make([]string, 0, len(targets))
		for id := range targets {
			list = append(list, id)
		}
		sort.Strings(list)
		for _, name := range proj.NodeNamesByIDs(list) {
			if name != "" {
				names[name] = struct{}{}
			}
		}
		return names
	}
	for _, edges := range w.req.Base.GetOutEdgesByNodeIDs(ids) {
		for _, edge := range edges {
			if edge == nil {
				continue
			}
			if _, here := recorded[edge.FilePath]; !here && !closureCarriesEdge(edge.Kind) {
				continue
			}
			account(edge.To)
		}
	}
	for _, edges := range w.req.Base.GetInEdgesByNodeIDs(ids) {
		for _, edge := range edges {
			if edge == nil {
				continue
			}
			if _, here := recorded[edge.FilePath]; !here {
				continue
			}
			account(edge.From)
		}
	}
	if len(targets) == 0 {
		return names
	}
	list := make([]string, 0, len(targets))
	for id := range targets {
		list = append(list, id)
	}
	sort.Strings(list)
	for _, node := range w.req.Base.GetNodesByIDs(list) {
		if node != nil && node.Name != "" {
			names[node.Name] = struct{}{}
		}
	}
	return names
}

// extractInto parses one file of the target state and records the vocabulary
// its references and its definitions hand the closure.
//
// The extraction is thrown away as soon as that vocabulary has been read, which
// means the changed and added set — and only that set — is parsed twice per
// build: once here, once by the pass. The closure's other files are parsed once,
// by the pass alone. That second parse is paid deliberately, for two reasons:
//
//   - The two extractions are not the same extraction. This one runs the bare
//     dispatcher on the file's raw bytes under zero options, because all it
//     needs is a list of names. The pass runs the repository's configured
//     options over coordinate-stable prepared source, under parse admission and
//     crash isolation. Handing this result to the pass would write a payload
//     derived from unprepared bytes and the wrong options — a different graph,
//     not a saved parse.
//   - Retaining a result means retaining what produced it. The nodes and edges
//     are plain Go values, but they are cut from a live tree-sitter tree whose
//     memory sits behind CGo where the collector cannot reclaim it, so holding
//     one per changed file until the pass runs is an unbounded live set.
//
// A file the pass cannot extract — unknown language, over the size cap, a
// parser that fails — contributes nothing and is not an error here: the same
// file will be admitted, walked and reported by the pass itself, which is where
// an extraction failure belongs.
func (w *closureWalk) extractInto(rel string, refs *closureRefs) {
	meta, err := w.req.Target.Stat(rel)
	if err != nil {
		return
	}
	if max := w.b.Config.MaxFileSize; max > 0 && meta.Size > max {
		return
	}
	reader, _, err := w.req.Target.Open(rel)
	if err != nil {
		return
	}
	src, err := io.ReadAll(reader)
	_ = reader.Close()
	if proof := w.req.contentProof; proof.active() {
		// A delta that proves its reads records this one too: the dependents
		// it plans are decided by these bytes.
		proof.recordRead(proof.abs(rel), src, err)
	}
	if err != nil {
		return
	}
	lang, ok := w.b.Registry.DetectLanguageContent(rel, src)
	if !ok {
		return
	}
	extractor, ok := w.b.Registry.GetByLanguage(lang)
	if !ok || extractor == nil {
		return
	}
	result, err := safeExtractWithOptions(
		extractor, builderGraphPath(w.req.RepoPrefix, rel), src, parser.ExtractionOptions{})
	if result != nil && result.Tree != nil {
		defer result.Tree.Close()
	}
	if err != nil {
		w.b.Logger.Debug("indexer: closure extraction failed",
			zap.String("file", rel), zap.Error(err))
		return
	}
	if result == nil {
		return
	}
	refs.current = rel
	refs.collect(result)
	refs.current = ""
	refs.semantic.record(rel, result)
}

// closureRefs is the vocabulary one file's extraction hands the closure: the
// bare symbol names its unresolved references park on, the import paths it
// names, and the symbol names it DEFINES. The first two are what the resolver
// binds from and the third is what it binds to, so a file placed by any of them
// is a file the pass would have had to see.
//
// Every import path is recorded with the files that named it. The resolver's
// import cascade is not a function of the specifier alone — a relative
// specifier is joined against the importing file's own directory, and the
// entry-point rule that keeps a bare JS/TS specifier off an arbitrary in-repo
// file only applies when the importer is JS/TS (resolver/jsts_imports.go:253,
// :294). Placing an import without knowing who wrote it is what made the
// closure's last-component arm wider than the cascade it claims parity with.
type closureRefs struct {
	names   map[string]closureNameUse
	imports map[string]map[string]struct{}
	defines map[string]struct{}
	// qualified is, per import specifier, the symbol names reached through it
	// (`extern::<specifier>::<name>` placeholders).
	qualified map[string]map[string]struct{}
	// current is the repo-relative path of the file being collected. It is
	// what attributes each import path to its importer.
	current  string
	semantic *builderSemanticTarget
	// markdownLinks holds the repo-relative files that Markdown path links name.
	markdownLinks map[string]struct{}
	// pythonStems holds the stems of relative Python imports. They are graph
	// paths: extractInto parses under the prefixed path.
	pythonStems map[string]struct{}
	// goNames holds, per Go file, every name its references carry and how they
	// spell it, the receiver types of its method calls included.
	goNames map[string]map[string]closureNameUse
	// goReceivers holds, per directory (a graph path), the types that Go files
	// there declare methods on without declaring the type themselves.
	goReceivers map[string]map[string]struct{}
	// declarations holds the type and interface declarations the changed and
	// added files make, with the method sets the method-set interface
	// inference compares (see collectImplementsSatisfiers).
	declarations []closureDeclaration
	// siblingMethods holds methods attached via member_of to a receiver type
	// not declared in the same file (Go sibling method files).
	siblingMethods []closureSiblingMethod
}

// addGoReceiver records the type a member_of edge names. The extraction parses
// under the prefixed path, so the directory is a graph path.
func (r *closureRefs) addGoReceiver(typeID string) {
	file, name, ok := strings.Cut(typeID, "::")
	if !ok || name == "" || !strings.HasSuffix(file, ".go") {
		return
	}
	dir := path.Dir(file)
	if r.goReceivers == nil {
		r.goReceivers = map[string]map[string]struct{}{}
	}
	if r.goReceivers[dir] == nil {
		r.goReceivers[dir] = map[string]struct{}{}
	}
	r.goReceivers[dir][name] = struct{}{}
}

// addGoName records a name the current file uses, if it is a Go file.
func (r *closureRefs) addGoName(name string, use closureNameUse) {
	if name == "" || !strings.HasSuffix(r.current, ".go") {
		return
	}
	if r.goNames == nil {
		r.goNames = map[string]map[string]closureNameUse{}
	}
	if r.goNames[r.current] == nil {
		r.goNames[r.current] = map[string]closureNameUse{}
	}
	r.goNames[r.current][name] |= use
}

type closureSiblingMethod struct {
	file     string
	dir      string
	receiver string
	method   string
}

// closureDeclaration is one type or interface declaration a changed or added
// file makes.
type closureDeclaration struct {
	// node is the declaration as the target extraction produced it: the
	// inference keys on its ID, kind and language.
	node *graph.Node
	// file is the repo-relative path of the declaring file.
	file string
	// methods is the declaration's own method set: the name of every method
	// node the declaration owns, which is the type-side input of the
	// method-set inference.
	methods map[string]struct{}
}

// addImport records one import specifier against the file currently being
// collected.
func (r *closureRefs) addImport(spec string) {
	if spec == "" {
		return
	}
	callers := r.imports[spec]
	if callers == nil {
		callers = map[string]struct{}{}
		r.imports[spec] = callers
	}
	if r.current != "" {
		callers[r.current] = struct{}{}
	}
}

// importCallers returns the sorted repo-relative importers of one specifier.
func (r *closureRefs) importCallers(spec string) []string {
	set := r.imports[spec]
	if len(set) == 0 {
		return nil
	}
	callers := make([]string, 0, len(set))
	for caller := range set {
		callers = append(callers, caller)
	}
	sort.Strings(callers)
	return callers
}

// collect reads one extraction's unresolved references and its definitions.
//
// Both endpoints of every edge are read, not only the target: a return value's
// value_flow edge runs FROM the callee, so an unresolved callee appears on the
// source side there and nowhere else.
func (r *closureRefs) collect(result *parser.ExtractionResult) {
	nodes := make(map[string]*graph.Node, len(result.Nodes))
	for _, node := range result.Nodes {
		if node == nil {
			continue
		}
		nodes[node.ID] = node
		if node.Name != "" && graph.IsReferenceableSymbol(node.Kind) {
			r.defines[node.Name] = struct{}{}
		}
		if node.Kind != graph.KindImport {
			continue
		}
		if importPath, _ := node.Meta["path"].(string); importPath != "" {
			r.addImport(importPath)
		}
	}
	for _, edge := range result.Edges {
		if edge == nil {
			continue
		}
		use := closureNameAny
		if resolver.GoBareNameSource(edge) {
			use = closureNameBare
		}
		r.addEndpoint(edge.From, use)
		use = closureNameAny
		if resolver.GoBareNameReference(edge, nodes[edge.From]) || goFunctionValue(edge) {
			use = closureNameBare
		}
		r.addEndpoint(edge.To, use)
		if edge.Kind == graph.EdgeMemberOf && nodes[edge.To] == nil {
			r.addGoReceiver(edge.To)
		}
		if receiver, _ := edge.Meta["receiver_type"].(string); receiver != "" {
			r.addGoName(closureBareName(receiver), closureNameAny)
		}
		if target, _ := edge.Meta[graph.MarkdownPathLinkMeta].(string); target != "" && !strings.HasPrefix(target, "/") && r.markdownLinks != nil {
			if rel := closureJoinRelative(path.Dir(r.current), target); rel != "" {
				r.markdownLinks[rel] = struct{}{}
			}
		}
	}
	r.collectDeclarations(result)
}

// collectDeclarations records the type and interface declarations of the file
// being collected together with their method sets.
//
// Only these two kinds can sit either side of an "implements" link, and only
// their method sets decide one, so nothing else is read out of the extraction.
func (r *closureRefs) collectDeclarations(result *parser.ExtractionResult) {
	if result == nil || r.current == "" {
		return
	}
	byID := make(map[string]int)
	methodNames := make(map[string]string)
	for _, node := range result.Nodes {
		if node == nil || node.ID == "" {
			continue
		}
		if node.Kind == graph.KindMethod && node.Name != "" {
			methodNames[node.ID] = node.Name
			continue
		}
		if node.Kind != graph.KindType && node.Kind != graph.KindInterface {
			continue
		}
		byID[node.ID] = len(r.declarations)
		r.declarations = append(r.declarations, closureDeclaration{
			node:    node,
			file:    r.current,
			methods: make(map[string]struct{}),
		})
	}
	for _, edge := range result.Edges {
		if edge == nil || edge.Kind != graph.EdgeMemberOf {
			continue
		}
		name := methodNames[edge.From]
		if name == "" {
			continue
		}
		if idx, owned := byID[edge.To]; owned {
			r.declarations[idx].methods[name] = struct{}{}
			continue
		}
		if sep := strings.LastIndex(edge.To, "::"); sep >= 0 {
			receiver := edge.To[sep+2:]
			if receiver != "" {
				r.siblingMethods = append(r.siblingMethods, closureSiblingMethod{
					file:     r.current,
					dir:      path.Dir(r.current),
					receiver: receiver,
					method:   name,
				})
			}
		}
	}
}

// addEndpoint records one edge endpoint, if it is an unresolved placeholder.
//
// The placeholder namespace is the resolver's own, so the shapes are read the
// way the resolver reads them: `import::<path>` names a module, `extern::
// <path>::<symbol>` names a symbol reached THROUGH one, and anything else is a
// name — bare, member-qualified (`*.foo`), or scope-qualified.
func (r *closureRefs) addEndpoint(id string, use closureNameUse) {
	if !graph.IsUnresolvedTarget(id) {
		return
	}
	name := graph.UnresolvedName(id)
	switch {
	case name == "":
	case strings.HasPrefix(name, "import::"):
		r.addImportSpecifier(strings.TrimPrefix(name, "import::"))
	case strings.HasPrefix(name, "pyrel::"):
		if r.pythonStems == nil {
			r.pythonStems = map[string]struct{}{}
		}
		r.pythonStems[strings.TrimPrefix(name, "pyrel::")] = struct{}{}
	case strings.HasPrefix(name, "extern::"):
		rest := strings.TrimPrefix(name, "extern::")
		if i := strings.LastIndex(rest, "::"); i > 0 {
			r.addImport(rest[:i])
			r.addQualified(rest[:i], rest[i+len("::"):])
			return
		}
		r.addImport(rest)
	default:
		r.addName(name, use)
	}
}

// addImportSpecifier records an import placeholder's module path. A re-export
// spells the re-exported binding after the path (`import::<path>::<original>`),
// so the leading segment is recorded too rather than only the whole string.
func (r *closureRefs) addImportSpecifier(specifier string) {
	if specifier == "" {
		return
	}
	r.addImport(specifier)
	if i := strings.Index(specifier, "::"); i > 0 {
		r.addImport(specifier[:i])
	}
}

// addQualified records a symbol reached THROUGH an import specifier. The
// resolver binds it inside the package the specifier names, never by the bare
// name across the repository, so it is placed that way too (see
// closureWalk.qualifiedFiles) rather than joining the bare-name set, where a
// `viper.New()` offers every file in the repository that defines a New.
func (r *closureRefs) addQualified(spec, raw string) {
	name := closureBareName(raw)
	if spec == "" || name == "" {
		return
	}
	r.addGoName(name, closureNameAny)
	if r.qualified == nil {
		r.qualified = map[string]map[string]struct{}{}
	}
	if r.qualified[spec] == nil {
		r.qualified[spec] = map[string]struct{}{}
	}
	r.qualified[spec][name] = struct{}{}
}

// addName records the bare symbol name a placeholder carries.
func (r *closureRefs) addName(raw string, use closureNameUse) {
	if name := closureBareName(raw); name != "" {
		r.names[name] |= use
		r.addGoName(name, use)
	}
}

// closureBareName strips the scope and receiver qualifications a placeholder
// carries, the way the resolver strips them: `*.foo`, `Pkg::foo` and `obj.foo`
// all bind by the name `foo`.
func closureBareName(raw string) string {
	name := raw
	if i := strings.LastIndex(name, "::"); i >= 0 {
		name = name[i+len("::"):]
	}
	if i := strings.LastIndex(name, "."); i >= 0 {
		name = name[i+1:]
	}
	return name
}

// importedFiles places an import path on the base corpus's files, by the same
// cascade the resolver's import binding uses. The generation has to carry
// every file the resolver could have bound this import to; a file it could
// not is payload the generation pays for nothing.
//
// The two arms mirror resolveImport's candidate scan:
//
//   - `dirIndex[importPath]`, the directory the raw path names outright.
//   - `lastDirIndex[lastPathComponent(importPath)]`, directories sharing its
//     last component, reached when the first arm found no matching folder or
//     when workspace disambiguation collects all matching candidates.
//
// The resolver prefers certified Go ownership, then a same-language same-repo
// directory whose repo-relative path equals the import path or is its
// slash-delimited suffix. If neither evidence is available, it keeps
// the first candidate, with workspace locality breaking ties at equal match
// quality. The closure carries the candidate set rather than guessing the
// winner, since ownership gates and the post-change graph can change it.
//
// A raw-directory hit may be in another language, lose to certified ownership,
// or lose the workspace tie-break to a candidate in the fallback arm. The
// closure has none of that ranking evidence, so it places both arms.
// `dirMatchesImport` remains a cross-repo gate, not a same-repo rejection rule:
// narrowing placement to suffix matches would drop the no-match fallback.
//
// What the resolver DOES rule out, and this mirrors, is:
//
//   - A RELATIVE specifier that the join ANSWERS is never placed by last
//     component. For a JS/TS importer the resolver joins `./auth` onto the
//     importing file's own directory and probes the joined stem
//     (resolver/jsts_imports.go:132-148, probed at :156-200); when that probe
//     finds a file it binds it and returns (resolver.go:3906-3914), never
//     reaching the cascade. The old arm both admitted every `*/auth/`
//     directory in the repository AND missed `web/auth.ts`, the one file the
//     resolver actually binds.
//
//     Only that arm suppresses the cascade. The relative joins for the other
//     languages — a C include (relative_imports.go:95-110), a PHP include
//     (:258-286), a Python/Dart relative import (:24-33) — live in
//     `resolveRelativeImports`, a serial pass that runs AFTER the whole
//     resolve loop and therefore after `resolveImport` has already run its
//     cascade for that edge. So a non-JS/TS importer's join is placement
//     evidence only, never suppression evidence; conflating the two DROPPED
//     every cascade candidate behind a `.py`/`.rb`/`.h` sibling.
//
//     The join is a FIRST TRY, though, not a terminal arm: `resolveImport`
//     takes the relative answer only `if to != ""` (resolver.go:3906), so on
//     a MISS it carries on with the RAW specifier, where
//     `lastPathComponent("./auth") == "auth"` (resolver.go:5960-5966) and
//     `bareJSTS` is false (isJSTSBareSpecifier rejects a `./` prefix,
//     jsts_imports.go:253-264) — so `consider` applies no gate and binds the
//     first same-repo candidate out of `lastDirIndex` (resolver.go:4043-4049).
//     A relative miss therefore falls through here too. Refusing to fall
//     through was measured to DROP `misc/auth/index.ts` for a
//     `deep/app.ts: import { auth } from './auth'` with no `deep/auth.*`.
//
//   - A BARE JS/TS specifier only ever binds a directory ENTRY POINT.
//     `consider` skips every candidate that is not `index.<ext>`
//     (resolver.go:4008-4010, the rule stated at jsts_imports.go:277-293),
//     because Node and tsc load a directory-shaped module through its entry
//     point and never through an arbitrary file inside it. This is the one
//     gate `consider` applies to a SAME-repo candidate, so it is the one gate
//     the closure can apply too. Without it an `import … from 'graphql'`
//     dragged every file under any `*/graphql/` directory into the generation.
//
// Two resolver gates have no counterpart here, both superset-only. The npm
// manifest gate (declaresExternalNpmDep, read at resolver.go:4000 and applied
// at :4033-4034) skips the cascade outright for a specifier the importer's
// package.json declares a dependency of; the closure carries no manifest
// lookup. The Go package-ownership gate (goImportCandidateGate.ownership,
// called first in resolveImport's `consider`, which rejects Different and
// ranks Exact first) is installed by the live indexer, not by this walk.
// Both residuals admit more than the resolver binds; neither can drop, and each
// has a differential fixture.
//
// The qualified-name arm (resolver.go:3961-3972) runs BEFORE this cascade and
// returns when it hits, so it IS mirrored — by qualNameImportedFiles, unioned
// in below. Mirroring it is not optional: the arm binds a NODE by its qualified
// name with no directory involved at all, ACROSS language families (measured on
// the parity fixture: a TypeScript `import … from 'Service/logger'` binds the
// Kubernetes resource node in `k8s/svc.yaml`, whose directory neither cascade
// key names), so a cascade-only placement DROPS what it binds rather than
// merely narrowing it. The mirror is PLACEMENT only and never suppresses the
// cascade: whether the arm hits is a question about the POST-change graph the
// resolver will run on, which this walk cannot answer.
//
// A relative Python import (`unresolved::pyrel::<stem>`) is not an import path
// and does not come here: the resolver binds it to the file of its stem, and
// pythonStemFiles places that file.
//
// resolveRelativeImports' own arms (relative_imports.go) are deliberately NOT
// mirrored, and the reason is measured rather than assumed. That pass runs after
// the resolve loop has already put every `unresolved::import::…` edge through
// resolveImport, which ends by stamping `e.To = "external::" + importPath`. The
// C-family and PHP arms both test for the `unresolved::import::` prefix the
// rewrite has already destroyed, so on the whole-index path they bind nothing at
// all. Measured on the parity fixture, indexed by the real indexer and resolved
// by the real resolver:
//
//	csame/main.cpp   #include "sibling.h"          -> external::sibling.h
//	native/main.cpp  #include "helper.h"           -> external::helper.h
//	phpdir/app.php   require __DIR__ . '/lib.php'  -> external::/lib.php
//
// Mirroring an arm that binds nothing is cost with no no-drop benefit, so the
// closure places nothing for those shapes — and the differential is the alarm
// rather than a comment: TestClosureLeavesTheRelativeImportPassShapesUnplaced
// runs the real build over those shapes and requires the composed reader to
// equal a whole index WITHOUT them. The day that pass reaches those edges, it
// goes red and names the mirror that then has to be written.
func (w *closureWalk) importedFiles(importPath string, callers []string) []string {
	if importPath == "" {
		return nil
	}
	w.buildDirIndexes()
	if closureRelativeSpecifier(importPath) {
		joined, answered := w.relativeImportedFiles(importPath, callers)
		if answered {
			// resolveImport returned at :3906-3914, ahead of the qualified-name
			// arm and ahead of the cascade. Nothing further is reachable, so
			// the qualified-name answer for this specifier is never read — the
			// per-build batch carries it, but no round trip is spent on it.
			return joined
		}
		// The join answered for no importer (or not for every one of them),
		// so the resolver reached the qualified-name arm and the cascade for
		// at least one edge with this specifier. Union rather than replace:
		// the callers whose join DID hit keep their placement.
		return closureUnionPlacements(joined,
			closureUnionPlacements(w.qualNameImportedFiles(importPath),
				w.cascadeImportedFiles(importPath, false)))
	}
	// The entry-point gate is the one narrowing the cascade authorises, and it
	// is NOT conditioned on the qualified-name mirror. The gate filters the
	// candidates the CASCADE reaches; the arm's own candidates are placed
	// beside them by the union below. Widening the gate could never stand in
	// for a qualified-name candidate the mirror failed to see — that candidate
	// is a node in a file neither cascade key names, which is the whole reason
	// the arm is mirrored — so switching the gate off on some base shape would
	// buy no coverage and would disable the issue-#450 cost control for every
	// bare specifier of every build on that shape.
	return closureUnionPlacements(w.qualNameImportedFiles(importPath),
		w.cascadeImportedFiles(importPath, closureBareJSTSImport(importPath, callers)))
}

// closureQualNameLookup is the multi-valued qualified-name lookup the resolver's
// own arm reads (cachedFindNodesByQualName, resolver.go:2444, which fans out to
// graph.Store.GetNodesByQualNames, store.go:193-198). It lives on graph.Store,
// not on graph.Reader — reader.go:24 offers only the single-valued
// GetNodeByQualName — so a LayerBase carries it only by luck of its concrete
// type. Reaching it through an assertion rather than by widening LayerBase is
// what keeps every base implementation from having to carry it.
type closureQualNameLookup interface {
	GetNodesByQualNames(qualNames []string) map[string][]*graph.Node
}

// closureBatchedQualNames finds the batched lookup a base can answer from,
// unwrapping one composition layer on the way.
//
// Every base the coordinator hands a build is one of two shapes: the store
// itself (checkout_coordinator.go:1773, a *store_sqlite.Store, taken only when the
// base generation is zero) or the commitLayerBase ancestryLayerBase mints
// (:2143-2145), which is what the commit-layer build (:1788) and the
// dirty-layer reader (:2128) both take — EVERY incremental build.
// commitLayerBase embeds the graph.Reader INTERFACE (:3240-3251), so the batched method is not in its
// method set even though the reader inside it always carries it: graphview
// composes a *graph.OverlaidView (materialize.go:770-802), and OverlaidView
// implements GetNodesByQualNames by merging every overlay and surviving base
// candidate (overlay.go:457-505). Unwrapping that one layer is what keeps the
// mirror's candidate set COMPLETE on the incremental path; without it the
// mirror degrades to the single-valued lookup exactly where it matters most.
func closureBatchedQualNames(base LayerBase) closureQualNameLookup {
	if batch, ok := base.(closureQualNameLookup); ok {
		return batch
	}
	if composed, ok := base.(commitLayerBase); ok {
		if batch, ok := composed.Reader.(closureQualNameLookup); ok {
			return batch
		}
	}
	return nil
}

// prepareQualNames resolves the qualified-name arm for a whole specifier set in
// ONE batched lookup, and is the only place that lookup is issued.
//
// Batching is the point. The store serves GetNodesByQualNames with a single
// statement whatever the payload (store_lookups.go:164-177), while
// closureRefs.addImportSpecifier records BOTH a re-export's module half and its
// `<path>::<export>` half (:770-780) — so a per-specifier call would cost
// roughly two round trips per distinct import the walk reaches, most of them
// for a qualified name nothing in the corpus carries.
//
// Specifiers already answered are skipped, so a second call adds only what is
// new, and a specifier asked for outside any prepared batch — a direct
// importedFiles caller, which is every test that places one specifier — falls
// back to preparing itself.
//
// The relative specifiers go into the batch too, even though a relative
// specifier whose join ANSWERS never reads the result: importedFiles returns on
// the relative arm before the qualified-name one is reachable, exactly as
// resolveImport does. Leaving them out would trade a few bytes of one
// statement's bind payload for a round trip per relative MISS.
func (w *closureWalk) prepareQualNames(importPaths []string) {
	if w.qualNameFiles == nil {
		w.qualNameFiles = make(map[string][]string, len(importPaths))
		w.qualNamesBatched = closureBatchedQualNames(w.req.Base)
		w.qualNamesComplete = w.qualNamesBatched != nil
		if !w.qualNamesComplete && w.b != nil && w.b.Logger != nil {
			// Not silent. Every base the coordinator builds answers the batched
			// lookup (closureBatchedQualNames' own doc enumerates them, and
			// TestClosureQualNameArmIsEnumerableThroughEveryProductionBaseShape
			// pins it), so reaching this is a new base shape, and the mirror
			// sees only ONE of the arm's candidates on it. The conservative
			// superset for an arm whose candidate set cannot be enumerated is
			// the whole corpus, which is not a generation — so the closure
			// reports the shape instead of pretending to cover it.
			w.b.Logger.Warn("indexer: closure base cannot enumerate qualified-name candidates",
				zap.String("repo", w.req.RepoPrefix),
				zap.String("base", fmt.Sprintf("%T", w.req.Base)))
		}
	}
	var want []string
	for _, spec := range importPaths {
		if spec == "" {
			continue
		}
		if _, answered := w.qualNameFiles[spec]; answered {
			continue
		}
		w.qualNameFiles[spec] = nil
		want = append(want, spec)
	}
	if len(want) == 0 {
		return
	}
	if w.qualNamesBatched != nil {
		hits := w.qualNamesBatched.GetNodesByQualNames(want)
		for _, spec := range want {
			w.qualNameFiles[spec] = w.ownedCandidateFiles(hits[spec])
		}
		return
	}
	for _, spec := range want {
		if node := w.req.Base.GetNodeByQualName(spec); node != nil {
			w.qualNameFiles[spec] = w.ownedCandidateFiles([]*graph.Node{node})
		}
	}
}

// qualNameImportedFiles mirrors resolveImport's qualified-name arm
// (resolver.go:3961-3972): every node whose QualName IS this specifier is a
// candidate the resolver may bind before the directory cascade is ever reached,
// so the file holding it has to be in the generation.
//
// Keyed on the RAW specifier, exactly as the resolver keys it — the per-binding
// `<path>::<export>` payload is looked up verbatim there too, and the module
// half travels as its own specifier (closureRefs.addImportSpecifier records
// both), so splitting here would place the module half twice and look the
// per-binding half up under the wrong key.
//
// The placement is the candidate's FILE, not its directory. The arm binds a
// NODE, and the generation needs that node to exist for the import edge to bind
// the way a whole index binds it; there is no barrel/entry-point indirection to
// cover, which is the only reason closureJSTSEntryPoints places whole
// directories.
func (w *closureWalk) qualNameImportedFiles(importPath string) []string {
	if importPath == "" {
		return nil
	}
	if _, answered := w.qualNameFiles[importPath]; !answered {
		w.prepareQualNames([]string{importPath})
	}
	return w.qualNameFiles[importPath]
}

// qualNamesEnumerable reports whether the base offered the multi-valued lookup
// — whether the mirror above saw the arm's WHOLE candidate set or only the one
// row graph.Reader's single-valued lookup returns. Nothing narrows on it; it is
// the fact the warning and the production-shape test are about.
func (w *closureWalk) qualNamesEnumerable() bool {
	w.prepareQualNames(nil)
	return w.qualNamesComplete
}

// ownedCandidateFiles reduces a qualified-name candidate set to the sorted,
// deduplicated files THIS build could carry.
//
// Two filters, both the resolver's own. A candidate with no FilePath, or one
// belonging to another repository, names nothing this generation can hold — the
// synthetic external nodes the resolver mints (external_call::<eco>::<path>)
// carry exactly that shape together with a QualName equal to the import path,
// so without the ownership filter every external import would place a phantom
// path. And it is the candidate's FILE that is placed, never its directory.
func (w *closureWalk) ownedCandidateFiles(candidates []*graph.Node) []string {
	if len(candidates) == 0 {
		return nil
	}
	seen := make(map[string]struct{}, len(candidates))
	var out []string
	for _, node := range candidates {
		if node == nil || node.FilePath == "" {
			continue
		}
		if _, owned := builderRelPath(w.req.RepoPrefix, node.FilePath); !owned {
			continue
		}
		if _, dup := seen[node.FilePath]; dup {
			continue
		}
		seen[node.FilePath] = struct{}{}
		out = append(out, node.FilePath)
	}
	sort.Strings(out)
	return out
}

// cascadeImportedFiles is the dirIndex/lastDirIndex candidate scan itself,
// keyed exactly as resolveImport keys it (resolver.go:4036-4049): the raw
// specifier for the exact-directory arm, its last path component for the
// fallback arm. Keep both: ownership, language, and workspace ranking can
// select a fallback-arm candidate even when the raw directory exists.
func (w *closureWalk) cascadeImportedFiles(importPath string, bare bool) []string {
	return closureUnionPlacements(
		closureJSTSEntryPoints(w.dirIndex[importPath], bare),
		closureJSTSEntryPoints(w.lastDirIndex[path.Base(importPath)], bare))
}

// closureUnionPlacements merges two placements into one sorted, deduplicated
// list.
func closureUnionPlacements(a, b []string) []string {
	if len(a) == 0 {
		return b
	}
	if len(b) == 0 {
		return a
	}
	seen := make(map[string]struct{}, len(a)+len(b))
	out := make([]string, 0, len(a)+len(b))
	for _, list := range [][]string{a, b} {
		for _, f := range list {
			if _, dup := seen[f]; dup {
				continue
			}
			seen[f] = struct{}{}
			out = append(out, f)
		}
	}
	sort.Strings(out)
	return out
}

// relativeImportedFiles places a relative specifier the way the resolver does:
// joined onto each importing file's own directory, then probed against the
// base corpus's files. A directory-shaped join contributes that directory,
// which is the specifier naming a package rather than a module file.
//
// The second return value is whether the join ANSWERED — whether, for EVERY
// importer, resolveImport's relative arm terminated at :3679. That is the
// resolver's own predicate and nothing wider: the importer must be a JS/TS
// source (jsts_imports.go:99-101) and the joined stem must hit probeJSTSFile's
// own candidate set (jsts_imports.go:156-200, mirrored by relativeArmProbeHits
// below). Only then does the resolver skip the dirIndex/lastDirIndex cascade;
// an importer that misses either half reaches that cascade with the raw `./…`
// specifier, so the caller must fall through for it. Reporting this separately
// from the placement is what keeps a miss from being a DROP.
//
// Placement is deliberately WIDER than the verdict, in both directions: the
// join contributes `w.dirIndex[stem]` (the specifier naming a package
// directory) and every closureModuleProbes hit (including the non-JS/TS
// module shapes resolveRelativeImports binds in a later pass), none of which
// is evidence that resolveImport returned early. Over-placing costs a file in
// the generation; over-answering loses an edge.
//
// With no importer to join against there is nothing to join, and the answer
// is "not answered": the caller then applies the cascade, which is the
// conservative superset.
func (w *closureWalk) relativeImportedFiles(spec string, callers []string) ([]string, bool) {
	spec, _ = closureSplitImportSpec(spec)
	if spec == "" || len(callers) == 0 {
		return nil, false
	}
	seen := make(map[string]struct{})
	var out []string
	add := func(graphPath string) {
		if graphPath == "" {
			return
		}
		if _, dup := seen[graphPath]; dup {
			return
		}
		seen[graphPath] = struct{}{}
		out = append(out, graphPath)
	}
	answered := true
	for _, caller := range callers {
		stem := closureJoinRelative(path.Dir(builderGraphPath(w.req.RepoPrefix, caller)), spec)
		if stem == "" {
			answered = false
			continue
		}
		for _, file := range w.dirIndex[stem] {
			add(file)
		}
		for _, cand := range closureModuleProbes(stem) {
			if _, ok := w.fileIndex[cand]; ok {
				add(cand)
			}
		}
		// PLACEMENT is the wide probe list above; the VERDICT is the
		// resolver's own relative arm and nothing else. resolveImport
		// returns at :3679 only when resolveJSTSImportTarget answers, and
		// that requires BOTH halves of its own precondition:
		//
		//   - the importer is a JS/TS source (jsts_imports.go:99-101,
		//     `if !isJSTSPath(callerFile) { return "" }`). For every other
		//     importer language the relative arm can never terminate
		//     resolveImport, so the cascade is ALWAYS reached and the
		//     closure may never suppress it.
		//   - the joined stem hits probeJSTSFile's OWN candidate set
		//     (jsts_imports.go:156-200), which is narrower than
		//     closureModuleProbes: the extra `.py/.php/.rb/.dart/.h…`
		//     probes exist to place what resolveRelativeImports
		//     (relative_imports.go:24-33) binds in a LATER pass, and a hit
		//     on one of them says nothing about whether resolveImport's
		//     relative arm terminated.
		//
		// Answering on anything wider suppresses a cascade the resolver
		// demonstrably runs, which is a DROP — the one failure mode the
		// closure exists to prevent.
		if !closureJSTSPath(caller) || !w.relativeArmProbeHits(stem) {
			answered = false
		}
	}
	sort.Strings(out)
	return out, answered
}

// relativeArmProbeHits mirrors resolver.probeJSTSFile (jsts_imports.go:156-200)
// against the base corpus's file set: whether the joined stem names an indexed
// file by the resolver's own probe order — an author-written module extension
// verbatim, the TypeScript sources an emitted-JavaScript extension compiles
// from, the stem plus each module extension, then the stem's directory barrel.
//
// It is deliberately NOT closureModuleProbes. This function answers "did
// resolveImport's relative arm TERMINATE", which is a question about
// probeJSTSFile alone, including its single-file-component early return: a
// `.vue` / `.svelte` / `.astro` stem is probed verbatim and never extended
// (jsts_imports.go:165-172), and a stem carrying no JS/TS extension at all is
// never probed verbatim, because probeJSTSFile only tries the bare stem inside
// that switch. Every widening here would suppress a cascade the resolver runs.
//
// The probe set is the base corpus's file index MINUS what this change
// deletes. The two halves of that are not the same corpus and the difference
// is a correctness one: fileIndex is built from req.Base (buildDirIndexes), so
// it still carries a file the change removes, while resolveImport runs against
// the POST-change tree, where the join misses and the cascade runs. Answering
// on a deleted file therefore suppresses a cascade the resolver demonstrably
// reaches — a DROP. A file the change ADDS needs no such correction: it is
// absent from fileIndex, so the verdict is "not answered" and the caller takes
// the cascade, which is the conservative superset.
func (w *closureWalk) relativeArmProbeHits(stem string) bool {
	if stem == "" {
		return false
	}
	isFile := func(id string) bool {
		if _, ok := w.fileIndex[id]; !ok {
			return false
		}
		if rel, owned := builderRelPath(w.req.RepoPrefix, id); owned {
			if _, gone := w.deleted[rel]; gone {
				return false
			}
		}
		return true
	}
	switch ext := strings.ToLower(path.Ext(stem)); ext {
	case ".vue", ".svelte", ".astro":
		return isFile(stem)
	case ".ts", ".tsx", ".js", ".jsx", ".mts", ".cts", ".mjs", ".cjs", ".imba", ".imba2":
		if isFile(stem) {
			return true
		}
		base := strings.TrimSuffix(stem, ext)
		for _, srcExt := range resolver.EmittedJSSourceExts(ext) {
			if isFile(base + srcExt) {
				return true
			}
		}
	}
	for _, ext := range closureModuleExts {
		if isFile(stem + ext) {
			return true
		}
	}
	for _, ext := range closureModuleExts {
		if isFile(stem + "/index" + ext) {
			return true
		}
	}
	return false
}

// closureSplitImportSpec splits an `import::` payload into the module
// specifier and the per-binding export name, the way
// resolver.splitImportSpecSymbol does.
func closureSplitImportSpec(importPath string) (spec, symbol string) {
	if i := strings.LastIndex(importPath, "::"); i >= 0 {
		return importPath[:i], importPath[i+len("::"):]
	}
	return importPath, ""
}

// closureRelativeSpecifier reports whether a specifier addresses the file
// system relative to its importer rather than naming a package.
func closureRelativeSpecifier(importPath string) bool {
	spec, _ := closureSplitImportSpec(importPath)
	return strings.HasPrefix(spec, "./") || strings.HasPrefix(spec, "../")
}

// closureBareJSTSImport mirrors resolver.isJSTSBareSpecifier over a whole
// importer set: the entry-point gate is the JS/TS module loader's rule, so it
// applies only when every file that named this specifier is JS/TS. A specifier
// shared with a non-JS/TS importer keeps the wider set.
func closureBareJSTSImport(importPath string, callers []string) bool {
	if len(callers) == 0 {
		return false
	}
	spec, _ := closureSplitImportSpec(importPath)
	switch {
	case spec == "", spec == ".", spec == "..":
		return false
	case strings.HasPrefix(spec, "./"), strings.HasPrefix(spec, "../"), strings.HasPrefix(spec, "/"):
		return false
	}
	for _, caller := range callers {
		if !closureJSTSPath(caller) {
			return false
		}
	}
	return true
}

// closureJSTSPath mirrors resolver.isJSTSPath (internal/resolver/jsts_imports.go)
// and the SQL language filter in store_sqlite.(*Store).MayHaveTSAliasCallers
// (internal/graph/store_sqlite/store_ts_alias_state.go) — the importer
// languages whose specifiers the JS/TS module loader's rules describe.
// Keep all three in sync (guarded by
// TestTSAliasDiscovery_MayHaveCallersMatchesClosureJSTSPath).
func closureJSTSPath(p string) bool {
	switch strings.ToLower(path.Ext(p)) {
	case ".ts", ".tsx", ".js", ".jsx", ".mts", ".cts", ".mjs", ".cjs", ".imba", ".imba2",
		".vue", ".svelte", ".astro":
		return true
	}
	return false
}

// closureJSTSEntryPoints keeps the candidate DIRECTORIES that hold a JS/TS
// module entry point when the specifier is a bare JS/TS one, and is the
// identity otherwise.
//
// The gate is per directory, not per file, because the two questions differ:
// the resolver binds the import EDGE to the entry point alone, but what the
// specifier makes reachable is the whole directory behind it
// (resolver.importedDirForSpec, resolver.go:5528-5546, which returns
// filePathDir of the first candidate that clears the same gate). A generation
// that carried only `index.ts` would leave a call into a sibling the barrel
// re-exports parked on a stub — a divergence from a whole index, which is the
// thing the closure exists to avoid. So the entry point is the EVIDENCE the
// directory is the module, and the directory is what joins.
func closureJSTSEntryPoints(files []string, bare bool) []string {
	if !bare || len(files) == 0 {
		return files
	}
	entry := make(map[string]struct{})
	for _, file := range files {
		if closureJSTSDirEntryPoint(file) {
			entry[path.Dir(file)] = struct{}{}
		}
	}
	if len(entry) == 0 {
		return nil
	}
	var kept []string
	for _, file := range files {
		if _, ok := entry[path.Dir(file)]; ok {
			kept = append(kept, file)
		}
	}
	return kept
}

// closureJSTSDirEntryPoint mirrors resolver.isJSTSDirEntryPoint: a file is its
// directory's module entry point when it is `index.<ext>` for a JS/TS module
// extension.
func closureJSTSDirEntryPoint(filePath string) bool {
	base := strings.ToLower(path.Base(filePath))
	for _, ext := range closureModuleExts {
		if base == "index"+ext {
			return true
		}
	}
	return false
}

// closureModuleExts mirrors resolver.jsTSImportExts (jsts_imports.go:36-38),
// the extensions a resolved JS/TS module specifier may carry on disk.
var closureModuleExts = []string{
	".ts", ".tsx", ".d.ts", ".js", ".jsx", ".mts", ".cts", ".mjs", ".cjs", ".imba", ".imba2",
}

// closureModuleProbes spells the file candidates one joined relative stem may
// name, for PLACEMENT only: the stem verbatim, the TypeScript sources an
// emitted-JavaScript extension compiles from (resolver.EmittedJSSourceExts),
// each module extension, the directory barrels a package-shaped stem resolves
// through, and the non-JS/TS module shapes resolveRelativeImports
// (relative_imports.go:24-33) binds in its own later pass.
//
// It is a superset of probeJSTSFile and must never be used to decide whether
// resolveImport's relative arm terminated — relativeArmProbeHits owns that
// question. A hit here places a file (cost); a hit there SUPPRESSES the
// dirIndex/lastDirIndex cascade (correctness).
func closureModuleProbes(stem string) []string {
	probes := []string{stem}
	if ext := strings.ToLower(path.Ext(stem)); ext != "" {
		base := strings.TrimSuffix(stem, path.Ext(stem))
		for _, srcExt := range resolver.EmittedJSSourceExts(ext) {
			probes = append(probes, base+srcExt)
		}
	}
	for _, ext := range closureModuleExts {
		probes = append(probes, stem+ext)
	}
	for _, ext := range closureModuleExts {
		probes = append(probes, stem+"/index"+ext)
	}
	// The non-JS/TS languages whose relative imports name a module file or a
	// package directory: Python (`__init__.py`), PHP, Ruby, Dart and the
	// C-family headers a quoted include reaches.
	for _, ext := range []string{".py", ".php", ".rb", ".dart", ".h", ".hpp", ".hh", ".hxx"} {
		probes = append(probes, stem+ext)
	}
	probes = append(probes, stem+"/__init__.py")
	return probes
}

// closureJoinRelative joins a relative specifier onto a directory and
// collapses `.`/`..`, the way resolver.joinRelativePath does. It returns ""
// when the specifier walks above the root, which under a repo prefix means
// above the repository.
func closureJoinRelative(dir, rel string) string {
	var parts []string
	if dir != "" && dir != "." {
		parts = strings.Split(dir, "/")
	}
	for _, seg := range strings.Split(rel, "/") {
		switch seg {
		case "", ".":
		case "..":
			if len(parts) == 0 {
				return ""
			}
			parts = parts[:len(parts)-1]
		default:
			parts = append(parts, seg)
		}
	}
	return strings.Join(parts, "/")
}

// buildDirIndexes buckets the base corpus's own file nodes by directory. It is
// one bounded scan of the file nodes — not of the graph — taken at most once
// per build and only when an import has to be placed. fileIndex is the same
// scan's membership set, which is what a joined relative stem is probed
// against.
func (w *closureWalk) buildDirIndexes() {
	if w.dirIndex != nil {
		return
	}
	w.dirIndex = make(map[string][]string)
	w.lastDirIndex = make(map[string][]string)
	w.fileIndex = make(map[string]struct{})
	w.fileLanguage = make(map[string]string)
	for node := range w.req.Base.NodesByKind(graph.KindFile) {
		if node == nil || node.FilePath == "" {
			continue
		}
		if _, owned := builderRelPath(w.req.RepoPrefix, node.FilePath); !owned {
			continue
		}
		w.fileIndex[node.FilePath] = struct{}{}
		w.fileLanguage[node.FilePath] = node.Language
		dir := path.Dir(node.FilePath)
		w.dirIndex[dir] = append(w.dirIndex[dir], node.FilePath)
		if last := path.Base(dir); last != "" && last != dir {
			w.lastDirIndex[last] = append(w.lastDirIndex[last], node.FilePath)
		}
	}
}

// builderSeedNodeIDsContext reads every node the base layer carries at the
// given paths, in one batched read, stopping when ctx is done.
func builderSeedNodeIDsContext(ctx context.Context, base LayerBase, paths []string) ([]string, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	nodesByFile := base.GetFileNodesByPaths(paths)
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	seen := make(map[string]struct{})
	var ids []string
	for _, graphPath := range paths {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		for _, node := range nodesByFile[graphPath] {
			if err := ctx.Err(); err != nil {
				return nil, err
			}
			if node == nil || node.ID == "" {
				continue
			}
			if _, duplicate := seen[node.ID]; duplicate {
				continue
			}
			seen[node.ID] = struct{}{}
			ids = append(ids, node.ID)
		}
	}
	return ids, nil
}

// collectDependents adds the files whose resolved references point at a seed
// node: one batched reverse-edge read plus the durable reverse lookup.
func (b *SparseGenerationBuilder) collectDependents(
	ctx context.Context,
	req BuildRequest,
	seedNodeIDs []string,
	out map[string]struct{},
) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if len(seedNodeIDs) == 0 {
		return nil
	}
	return b.collectReferencingFiles(ctx, req, seedNodeIDs, req.Base.GetInEdgesByNodeIDs(seedNodeIDs), out)
}

// collectReferencingFiles is collectDependents over the seeds' incoming edges
// a caller has read.
func (b *SparseGenerationBuilder) collectReferencingFiles(
	ctx context.Context,
	req BuildRequest,
	seedNodeIDs []string,
	edgesByNode map[string][]*graph.Edge,
	out map[string]struct{},
) error {
	sourceIDs := make(map[string]struct{})
	if err := ctx.Err(); err != nil {
		return err
	}
	for _, edges := range edgesByNode {
		for _, edge := range edges {
			if err := ctx.Err(); err != nil {
				return err
			}
			if edge == nil || !closureCarriesEdge(edge.Kind) || graph.IsUnresolvedTarget(edge.From) {
				continue
			}
			sourceIDs[edge.From] = struct{}{}
		}
	}
	if err := builderAddNodeFilesContext(ctx, req.Base, sourceIDs, out); err != nil {
		return err
	}

	if reader, ok := req.Base.(graph.RefFactsReader); ok {
		byFile, err := loadRefFactsByTargetsContext(ctx, reader, req.RepoPrefix, seedNodeIDs)
		if ctxErr := ctx.Err(); ctxErr != nil {
			return ctxErr
		}
		if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
			return err
		}
		if err != nil {
			b.Logger.Debug("indexer: closure reverse fact lookup failed", zap.Error(err))
		}
		for graphPath := range byFile {
			if err := ctx.Err(); err != nil {
				return err
			}
			if graphPath != "" {
				out[graphPath] = struct{}{}
			}
		}
	}
	return nil
}

// collectDependencies adds the files the given files' resolved references
// point at: one batched forward-edge read plus the durable per-file facts.
func (b *SparseGenerationBuilder) collectDependencies(
	ctx context.Context,
	req BuildRequest,
	files []string,
	nodeIDs []string,
	out map[string]struct{},
) error {
	return b.collectDependenciesSplit(ctx, req, files, nodeIDs, out, out, false)
}

// collectDependenciesSplit is collectDependencies with the similarity relation
// routed to its own set: the files a changed body's clone pairs live in are
// dependents of the change, not context it merely reads.
//
// allKinds widens the forward read from the reference kinds closureCarriesEdge
// names to every resolved edge the files' symbols have. It is what the changed
// files get: baseAccountedNames treats every name the layer below already
// bound from these files as not introduced, whatever the edge kind that bound
// it, so the file behind each such binding has to be in the pass or the name
// would bind differently there.
func (b *SparseGenerationBuilder) collectDependenciesSplit(
	ctx context.Context,
	req BuildRequest,
	files []string,
	nodeIDs []string,
	out map[string]struct{},
	similar map[string]struct{},
	allKinds bool,
) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	targetIDs := make(map[string]struct{})
	similarIDs := make(map[string]struct{})
	recordedHere := func(edge *graph.Edge) bool {
		return allKinds && slices.Contains(files, edge.FilePath)
	}
	if len(nodeIDs) > 0 {
		edgesByNode := req.Base.GetOutEdgesByNodeIDs(nodeIDs)
		if err := ctx.Err(); err != nil {
			return err
		}
		for _, edges := range edgesByNode {
			for _, edge := range edges {
				if err := ctx.Err(); err != nil {
					return err
				}
				if edge == nil || graph.IsUnresolvedTarget(edge.To) {
					continue
				}
				// A Go method's type may be declared in another file of the
				// package; without it the method stays with a type of its own file.
				if !closureCarriesEdge(edge.Kind) && edge.Kind != graph.EdgeMemberOf && !recordedHere(edge) {
					continue
				}
				if closureSimilarityEdge(edge.Kind) {
					similarIDs[edge.To] = struct{}{}
					continue
				}
				targetIDs[edge.To] = struct{}{}
			}
		}
		// The inbound half of the files' OWN recorded adjacency: an edge
		// recorded in a changed file whose source lives elsewhere (a value
		// flowing out of a callee into the caller) names a definition the
		// changed file binds to exactly as a call does.
		if allKinds {
			inByNode := req.Base.GetInEdgesByNodeIDs(nodeIDs)
			if err := ctx.Err(); err != nil {
				return err
			}
			for _, edges := range inByNode {
				for _, edge := range edges {
					if edge == nil || edge.From == "" || graph.IsUnresolvedTarget(edge.From) || !recordedHere(edge) {
						continue
					}
					if closureSimilarityEdge(edge.Kind) {
						similarIDs[edge.From] = struct{}{}
						continue
					}
					targetIDs[edge.From] = struct{}{}
				}
			}
		}
	}
	if reader, ok := req.Base.(graph.RefFactsReader); ok {
		facts, err := reader.LoadRefFactsByFiles(req.RepoPrefix, files)
		if ctxErr := ctx.Err(); ctxErr != nil {
			return ctxErr
		}
		if err != nil {
			b.Logger.Debug("indexer: closure forward fact lookup failed", zap.Error(err))
		}
		for _, fact := range facts {
			if err := ctx.Err(); err != nil {
				return err
			}
			if fact.ToID != "" && !graph.IsUnresolvedTarget(fact.ToID) {
				targetIDs[fact.ToID] = struct{}{}
			}
		}
	}
	if err := builderAddNodeFilesContext(ctx, req.Base, similarIDs, similar); err != nil {
		return err
	}
	return builderAddNodeFilesContext(ctx, req.Base, targetIDs, out)
}

// closureSimilarityEdge reports whether an edge kind is the similarity relation
// rather than a reference.
func closureSimilarityEdge(kind graph.EdgeKind) bool {
	return kind == graph.EdgeSimilarTo || kind == graph.EdgeSemanticallyRelated
}

// closureCarriedEdgeKinds is closureCarriesEdge as a list, for the
// endpoint projections' kind filter. TestClosureCarriedEdgeKindsMatchThePredicate
// pins the two together.
var closureCarriedEdgeKinds = []graph.EdgeKind{
	graph.EdgeImports, graph.EdgeReExports, graph.EdgeSimilarTo, graph.EdgeSemanticallyRelated,
	graph.EdgeCalls, graph.EdgeReferences, graph.EdgeReads, graph.EdgeWrites, graph.EdgeTypedAs,
	graph.EdgeReturns, graph.EdgeInstantiates, graph.EdgeImplements, graph.EdgeExtends, graph.EdgeComposes,
}

// closureCarriesEdge reports whether an edge of this kind names content in
// another file that the closure has to carry.
//
// Three families, and each one is here because a file the generation claims
// cannot be re-derived correctly without the file on the other end:
//
//   - The resolver's name-bound reference set — calls, type positions, the
//     hierarchy — which is what IsResolvableRefEdge already answers.
//   - The import relation. It is not name-bound (no `unresolved::<Name>` stub
//     is ever rewritten into one) but it is exactly as cross-file as a call:
//     the imported file supplies the names the importer's own references bind
//     through.
//   - The similarity relation. A clone edge is not a reference at all — it is a
//     whole-corpus product — but it is RECORDED in the file, in both
//     directions, so a generation that claims one end and not the other
//     replaces a symmetric pair with half of one. The counterpart file joins
//     the closure for the same reason a callee does: the pass has to see it to
//     re-derive the row the mask is about to replace.
func closureCarriesEdge(kind graph.EdgeKind) bool {
	switch kind {
	case graph.EdgeImports, graph.EdgeReExports,
		graph.EdgeSimilarTo, graph.EdgeSemanticallyRelated:
		return true
	}
	return graph.IsResolvableRefEdge(kind)
}

// builderAddNodeFiles resolves node identities to the files they live at, in
// one batched read, and adds those files to out.
//
// The identity's own file component is used as a fallback when the base layer
// has no node under it: an edge may point at a symbol whose definition row was
// evicted, and the ID still names the file the reference was resolved into.
func builderAddNodeFiles(base LayerBase, ids map[string]struct{}, out map[string]struct{}) {
	_ = builderAddNodeFilesContext(context.Background(), base, ids, out)
}

func builderAddNodeFilesContext(
	ctx context.Context,
	base LayerBase,
	ids map[string]struct{},
	out map[string]struct{},
) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if len(ids) == 0 {
		return nil
	}
	list := make([]string, 0, len(ids))
	for id := range ids {
		if err := ctx.Err(); err != nil {
			return err
		}
		list = append(list, id)
	}
	sort.Strings(list)
	if err := ctx.Err(); err != nil {
		return err
	}
	nodes := base.GetNodesByIDs(list)
	if err := ctx.Err(); err != nil {
		return err
	}
	for _, id := range list {
		if err := ctx.Err(); err != nil {
			return err
		}
		if node := nodes[id]; node != nil && node.FilePath != "" {
			out[node.FilePath] = struct{}{}
			continue
		}
		if graph.IsStub(id) {
			continue
		}
		if file := graph.IDFile(id); file != "" {
			out[file] = struct{}{}
		}
	}
	return nil
}

// closureReadChunk is how many paths one closure read covers between context
// checks.
const closureReadChunk = 32

// closureChunks splits values into consecutive chunks of at most n.
func closureChunks(values []string, n int) [][]string {
	if len(values) <= n {
		return [][]string{values}
	}
	out := make([][]string, 0, (len(values)+n-1)/n)
	for start := 0; start < len(values); start += n {
		end := min(start+n, len(values))
		out = append(out, values[start:end])
	}
	return out
}
