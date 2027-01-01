package indexer

import (
	"context"
	"errors"
	"fmt"
	"io"
	"maps"
	"path"
	"reflect"
	"slices"
	"sort"
	"strings"
	"time"

	"go.uber.org/zap"

	"github.com/zzet/gortex/internal/config"
	"github.com/zzet/gortex/internal/embedding"
	"github.com/zzet/gortex/internal/gitstate"
	"github.com/zzet/gortex/internal/graph"
	"github.com/zzet/gortex/internal/graph/store_sqlite"
	"github.com/zzet/gortex/internal/graphview"
	"github.com/zzet/gortex/internal/indexer/source"
	"github.com/zzet/gortex/internal/parser"
	"github.com/zzet/gortex/internal/parser/tsalias"
	"github.com/zzet/gortex/internal/platform"
	"github.com/zzet/gortex/internal/runtimeactivity"
	"github.com/zzet/gortex/internal/semantic"
)

const sparseGenerationBuildActivity = "sparse_generation_build"

var errClosureTruncated = errors.New("indexer: sparse generation closure truncated")

// The sparse generation builder.
//
// A sparse generation is a payload generation that carries only the part of a
// repository one change touched. It is produced by the ordinary index
// pipeline, not by a second one: BeginPayloadGeneration hands back a store
// handle pinned to the new generation, a private Indexer is constructed over
// that handle, and IndexCtx runs against a content source narrowed to the
// files the generation must carry. Every node, edge and sidecar row the pass
// writes is generation-scoped by the handle, so the build needs no special
// write path and cannot leak into the base corpus.
//
// # Why the file set is wider than the change
//
// Reads through a derived handle are strictly generation-scoped: they do not
// fall through to the layer below. A file the generation does not carry is
// therefore invisible to the pass — the resolver cannot bind a call to a
// definition it cannot see, and the incremental prior-view reads come back
// empty. Rather than teach the pipeline to read through two generations, the
// build widens the generation's file set to the affected closure of the change
// (see builder_closure.go) and re-derives every file in it. The pass then runs
// exactly as a whole index of that file set does, and the result composes over
// the base because the file masks the build writes claim exactly the paths the
// payload lands at.
//
// # What the generation claims, and what it deliberately does not
//
//   - A replace mask for every path the generation's payload lands at, and a
//     delete mask for every path the change removed. The mask set is derived
//     from the payload after the pass, not from the plan, so the "every
//     identity a generation carries is one its own masks speak for"
//     precondition graphview's composition relies on holds by construction.
//   - A node tombstone for every identity the payload carries that lives in NO
//     file — the resolver's repo-scoped stubs for builtins, stdlib symbols and
//     external modules. Their ids have no path component, so no file mask can
//     reach them, and without the tombstone the generation's copy would
//     surface BESIDE the one still showing through from below instead of
//     replacing it. Nothing else is tombstoned: an identity that DOES live in
//     a claimed file is already replaced by that file's mask, and an identity
//     in an unclaimed file cannot have changed — a file whose resolution the
//     change could alter is, by the definition of the closure, inside the
//     closure and therefore claimed.
//   - An edge-source marker for the same class of identity on the adjacency
//     side, for the same reason: an edge whose source has no path is invisible
//     to the bounded out-edge readers unless the layer claims that source's
//     edge set, while the whole-graph readers return it either way. No marker
//     is written for a source that lives in a claimed file — the file mask
//     already replaces its whole outgoing set, so a marker would restate it,
//     which is why re-deriving every closure file in full is what removes the
//     need for the thin "retarget without re-deriving" marker entirely.
//
// The one case that escapes the argument above is a truncated closure: a
// dependent past the cap keeps reading the layer below and is stale. That is
// reported as a completeness fact and narrows the generation's local-resolution
// producer state, rather than being papered over with a tombstone that would be
// exactly as incomplete as the closure it came from.
//
// # Reading the closure without writing it
//
// The file set being wider than the change is what the pass needs; it is not
// what the generation should carry. The default route therefore holds the
// whole pass corpus in memory — parse, resolve and every subpass run there, so
// the closure is as visible to the resolver as it would be on disk — and hands
// that corpus to withholdContextPayload before the drain moves it into the
// store. A closure file whose re-derivation matches the layer below is emptied
// there, so no node, edge, symbol-FTS, files, clone or constant-value row is
// ever written for it. See runPass (the installation) and BuildReport
// .ContextHeldInMemory (what actually happened).
//
// The route is an optimisation, never a precondition. When the pass cannot
// take it — an oversized closure, a shadow budget that will not grant a slot
// inside the latency bound, a backend without the bulk path — the pass writes
// its whole file set and separateContextPayload withdraws the same set
// afterwards. The published generation is identical either way; only the
// writes differ.

// LayerChangeKind is what a change did to one path between the two states a
// layer spans.
type LayerChangeKind string

const (
	// LayerPathModified is a path present on both sides with different content.
	LayerPathModified LayerChangeKind = "modified"
	// LayerPathAdded is a path the target state holds and the base does not.
	LayerPathAdded LayerChangeKind = "added"
	// LayerPathDeleted is a path the base state holds and the target does not.
	LayerPathDeleted LayerChangeKind = "deleted"
)

// Valid reports whether k is a defined change kind.
func (k LayerChangeKind) Valid() bool {
	switch k {
	case LayerPathModified, LayerPathAdded, LayerPathDeleted:
		return true
	default:
		return false
	}
}

// LayerPathChange is one path's difference between the base state and the
// target state a generation is built for. Path is repo-relative and
// slash-separated — the namespace a content source is addressed by. A rename
// is not a kind of its own: it decomposes into a delete of the source path and
// an add of the destination, because that is what the two states differ by.
type LayerPathChange struct {
	Path string
	Kind LayerChangeKind
}

// GenerationIdentity is the catalog identity of the generation to build. It is
// passed through to BeginPayloadGeneration unchanged, where the fingerprint
// fields decide whether a second build of the same inputs adopts the
// generation already in flight instead of minting a second one.
type GenerationIdentity struct {
	OwnerKind      string
	GraphID        string
	LayerID        string
	CheckoutID     string
	GenerationKind string

	// BaseGenerationID is the layer beneath this one, 0 for the base corpus.
	BaseGenerationID int64

	LowerViewFingerprint string
	TreeOID              string
	ProvenanceCommitOID  string
	ConfigHash           string
	ExtractorVersions    string
	ResolverVersion      string
	DependencyRevision   string

	CreatedAt int64 // unix seconds; 0 stamps the wall clock
}

// LayerBase is the reader a build computes its affected closure against: the
// layer the generation will sit on.
//
// It is an interface rather than the store itself because the layer beneath is
// not always a store. A commit layer sits on the base corpus, which is a store
// handle; a working-tree layer sits on that corpus with the checkout's commit
// generation composed over it, which is a reader. Both answer the identity
// reads the closure walks and the batched file read it seeds from, and that is
// the whole of what a base has to do.
type LayerBase interface {
	graph.Reader
	GetFileNodesByPaths(filePaths []string) map[string][]*graph.Node
}

// BuildRequest is one sparse generation build.
type BuildRequest struct {
	// checkNeeded avoids expensive work for obsolete checkout demand. It is
	// an optimization, not a replacement for the publication/route fences.
	// Immutable ref builds leave it nil.
	checkNeeded func(context.Context) error
	// closureBudgetChanges carries the canonical change count against the
	// dedicated anchor when building over a borrowed committed parent.
	closureBudgetChanges int
	// rejectTruncatedClosure aborts before generation allocation and durable
	// writes with errClosureTruncated when the planned closure truncates.
	rejectTruncatedClosure bool
	// checkResumedReady revalidates a resumed commit flight immediately before
	// reaching the publication commit point.
	checkResumedReady func(context.Context) error
	// resumeSlot carries an in-process suspended commitBuildFlight across
	// cooperative background lane yields. Non-coordinator builds leave it nil.
	resumeSlot **commitBuildFlight
	// offLane is set for a build that has left the build lane. It is back in
	// it before it writes the first row of its graph.
	offLane *offLanePass
	// allowAdoptGen names a pre-pass WAL-refused reservation retained by the
	// same coordinator in this process (#2135), distinguishing it from a
	// crashed post-pass orphan reservation.
	allowAdoptGen int64

	// contractFullCensus is set only by the claimed complete-snapshot producer.
	contractFullCensus bool
	// importBatch marks the one-file quantum of a large working-tree import.
	importBatch bool
	// prePublishBarrier runs before lane reentry and the final freshness fence.
	prePublishBarrier func()
	// captureControlAbsences snapshots named absence proofs before the fence.
	captureControlAbsences func(context.Context)
	// importReadSetReady excludes filesystems without a short reentry proof.
	importReadSetReady func(context.Context) bool
	prePublishRecheck  func(context.Context) (bool, error)
	// samplePinned marks a working-tree build of one checkout sample
	// (BuildDirtyLayer): a file that moves after the delta read it tears the
	// build (ErrDirtySnapshotChanged) instead of being re-read in it.
	samplePinned bool
	// contentProof, on a sample-pinned build, records the bytes the delta
	// parsed (buildContentProof); its PrePublish confirms by them. A build
	// that leaves the delta path disables it.
	contentProof *buildContentProof
	// deltaResolution pins the working-copy resolution inputs for the whole
	// delta. Nil when neither the base nor the change set has a JS/TS caller.
	deltaResolution *resolutionInputs
	// generatedConfigs pins the gitignored generated configs read when
	// computing Identity.ConfigHash so identity and resolution share one
	// snapshot for this build.
	generatedConfigs *tsalias.GeneratedInputs
	// semanticMotion brackets only the actual unbounded enrichment call.
	semanticMotion func() func(error)

	// Identity names the generation in the catalog.
	Identity GenerationIdentity

	// RecomputeDerivedPaths are repository-relative paths whose derived data
	// a previous generation left behind (a follow-up names them): their
	// clone rows are recomputed, never carried (clone_carry.go).
	RecomputeDerivedPaths []string

	// deferEnrichment publishes the generation without the semantic
	// enrichment stage (enrichment after publication): Enrich is left nil
	// and graph.semantic is declared incomplete with
	// graphview.ReasonDeferredToFollowup, so the follow-up
	// (enrichment_followup.go) owes the generation's paths.
	deferEnrichment bool
	// followup re-derives the owed paths with enrichment on. Similarity
	// completes only after a composed-corpus projection.
	followup bool

	// Base is the reader the affected closure is computed against: the layer
	// the generation will sit on. It is read, never written.
	Base LayerBase

	// Target serves the content of the state being built. The builder narrows
	// it to the generation's file set and does not close it — the caller owns
	// its lifetime.
	Target source.ContentSource

	// Changes is the per-path difference between the base state and the target.
	Changes []LayerPathChange

	// readBaseFile reads a file as the base state of Changes holds it. nil
	// when that state is not a committed tree; a build then does without what
	// it could learn from the old content.
	readBaseFile func(ctx context.Context, rel string) ([]byte, error)

	// RootPath is the repository root every source path is relative to. It is
	// the currency the parse pipeline works in; under a content source no read
	// reaches it, but paths are still spelled against it.
	RootPath string

	// RepoPrefix, WorkspaceID and ProjectID are stamped onto every node the
	// generation carries, exactly as the live indexer stamps them.
	RepoPrefix  string
	WorkspaceID string
	ProjectID   string

	// Enrich, when set, asks the build to run the semantic enrichment stage
	// over its own payload before the masks are written. Only a routed
	// checkout's working-tree build sets it — that is the only generation
	// whose RootPath is a working copy a language server can be rooted at.
	Enrich *EnrichmentStage

	// PrePublish runs after the payload, the masks and the producer states are
	// written and before the generation is published. Returning an error aborts
	// the publish and supersedes the generation, so a build whose inputs moved
	// underneath it never becomes readable. nil skips the step.
	PrePublish func(ctx context.Context, generationID int64) error

	// inputManifest, when set, is the admitted-input manifest the generation
	// records for the sample it was built from. It is written through the
	// generation handle after the producer states and before PrePublish, so it
	// is sealed with the payload and never outlives a build that did not
	// publish. Only a working-tree build sets it.
	inputManifest *generationInputManifest

	// committedTypecheck, when set, asks a build over a committed tree (a
	// dedicated base on the re-parse route, its advance, a commit layer) for
	// the type checker's stage, read through an overlay of the checkout root
	// (committed_typecheck.go).
	committedTypecheck *committedTypecheckStage
	// committedTypes reports what a build that ran no stage of its own carries
	// of the type checker's rows: a dedicated base on the copy route copied
	// the corpus's, complete when the corpus had finished its enrichment at
	// the base's commit. Ignored when committedTypecheck is set.
	committedTypes committedTypesCarried
	// headProvenance is the HEAD commit and dirty bit the build's sample
	// already established (a working-tree build); the pass stamps its
	// provenance from it instead of asking git.
	headProvenance *repoHeadProvenance
}

// generationInputManifest is one build's manifest write: its meta row and the
// entry rows (see dirty_chain_manifest.go).
type generationInputManifest struct {
	meta    store_sqlite.InputManifestMeta
	entries []store_sqlite.InputManifestEntry
}

// EnrichmentStage names the checkout a build's enrichment pass describes.
type EnrichmentStage struct {
	// CheckoutID is the checkout whose working copy the pass reads, and the
	// dimension its completion marker is scoped by so one worktree's
	// enrichment never speaks for the primary's.
	CheckoutID string
	// Fingerprint identifies the working-tree state the pass ran over. It is
	// what the marker records in place of a commit sha, because a tree with
	// uncommitted edits in it is a state no commit names.
	Fingerprint string
	// ChainCensus, set for a working-tree build over a working-tree parent,
	// is the per-file language census of the parent chain (file -> language
	// -> enrichable nodes, newest generation wins per file). The admission
	// floor is then judged against the whole working-tree state — the chain
	// plus this generation's own files, the census a direct build of the same
	// state counts — rather than against the delta alone, which is a handful
	// of nodes and would never clear it. nil (a direct build) judges the
	// generation's own census, as always.
	ChainCensus map[string]map[string]int
	// BaseCensus, when set, adds the language totals of the committed state
	// beneath the working tree (the base corpus the checkout composes over),
	// so the floor asks whether a language is a real language of the
	// CHECKOUT, not of its dirty set: a one-file edit to a Go repository runs
	// the Go pass like an edit to twenty files does. Set by a coordinator
	// with working-tree chaining on, for every working-tree build it makes.
	BaseCensus map[string]int
	// BaseCensusFunc, used when BaseCensus is nil, supplies complete counts or
	// an error on demand. A failed read cannot admit enrichment. The
	// floor check calls it only when the generation's own files and the parent
	// chain leave a language a provider serves below the floor: the base
	// totals can only raise a total, so a language that clears without them
	// clears with them, and counting the committed ancestry is a grouped scan
	// of every full generation beneath the chain (tens of seconds on a cold
	// store — the whole plan of the first edit after a restart).
	BaseCensusFunc func(context.Context) (map[string]int, error)
}

// EnrichmentOutcome is what a build's enrichment stage did. It is the evidence
// behind the generation's lsp.* capability states, so every field is something
// the generation has to be able to say about itself rather than a metric.
type EnrichmentOutcome struct {
	// Requested reports that the build asked for the stage at all. A commit
	// layer and a ref view never do.
	Requested bool
	// Ran lists the languages a provider enriched, sorted.
	Ran []string
	// Starved lists the languages the global workspace cap could not admit,
	// sorted. They are not failures: the next build over this checkout asks
	// again, and by then a slot may have come free.
	Starved []string
	// Partial reports that a provider that ran was cut short at its deadline,
	// or ran against a language server that answered nothing
	// (UnresponsiveReason).
	Partial bool
	// UnresponsiveReason names each language server that answered nothing,
	// with why. Empty when every server answered.
	UnresponsiveReason string
	// Disabled reports that enrichment is switched off rather than unable to
	// run — the difference between waiting being pointless and waiting being
	// the fix.
	Disabled bool
	// Reason says why the stage did not enrich everything it could have.
	Reason string
	// FloorFromChain reports that the admission floor was judged against the
	// working-tree state the parent chain and this generation describe
	// together (EnrichmentStage.ChainCensus) and cleared there, so the pass
	// ran over this generation's languages without a floor of its own.
	FloorFromChain bool
	// Compiler is the compiler-context work the stage's providers reported:
	// loads, type-checked packages, compiled files and the load scope. nil
	// when no provider that ran reports counts.
	Compiler *semantic.CompilerLoadStats
	// CompilerWarmup is, per provider, what asking it to warm the checkout's
	// compiler state after the pass returned (started, running, warm, or
	// why not); nil when the build did not ask.
	CompilerWarmup map[string]string
	// GoPass is how the selected Go provider's pass ended: the evidence behind
	// graph.semantic, which Ran cannot give (semantic.GoPassState).
	GoPass semantic.GoPassState
	// readWorkingCopy reports that a provider was handed the working copy:
	// it may have read the changed files from disk after the parse
	// (buildContentProof.noteUnscopedReader).
	readWorkingCopy bool
	// leftToFollowup reports that a mutation waited for this build when the
	// stage was due: it was skipped, and is owed to the follow-up as if the
	// build had deferred it (BuildRequest.deferEnrichment).
	leftToFollowup bool
}

// BuildReport is what one build did — and, as importantly, what it could not
// do. Every field a caller has to act on is a completeness fact, not a metric:
// ClosureTruncated says the generation may be missing a dependent it should
// have re-derived or a read-only declared file it needed for resolution, and
// UnmaskedPayloadNodes says the payload carries a node at a path no mask
// claims.
type BuildReport struct {
	GenerationID int64

	// ChangedBodyFiles are the graph paths of the files holding a function
	// whose body the build re-derived changed (or new): their clone rows
	// were not carried and are owed to the follow-up (clone_carry.go).
	ChangedBodyFiles []string
	// cloneFollowupComplete is set only after the composed-corpus clone
	// projection was written successfully by a working-tree follow-up.
	cloneFollowupComplete bool

	// PrepublishIO is the pre-publish check's CPU, major faults and store
	// reads and writes (storeWaitMillis), for the build's log line.
	PrepublishIO map[string]float64

	// Coalesced reports that this call reused another caller's physical build
	// or a generation that became ready before it joined. Only reports with
	// Coalesced false represent physical payload work for metrics accounting.
	Coalesced bool

	// ChangedFiles, AddedFiles and DeletedFiles partition the request's change
	// set after validation.
	ChangedFiles int
	AddedFiles   int
	DeletedFiles int

	// ClosureFiles is how many files the affected-closure walk added on top of
	// the change set, and ClosurePaths lists them in sorted order.
	ClosureFiles int
	ClosurePaths []string
	// ClosureDeclaredPaths is the part of ClosurePaths read only so the change
	// set and its dependents resolve (the manifests and the files they bind
	// into); the generation withholds it without comparison.
	// ClosureDependentPaths is the rest: the files whose own payload the change
	// can move, re-derived and compared with the layer below. A delta, which
	// walks no closure, lists the ones it derived again (editDeltaDependents).
	ClosureDeclaredPaths  []string
	ClosureDependentPaths []string

	// ClosureTruncated reports that the closure hit one of its budgets and was
	// cut. The generation is then knowingly incomplete: a dependent that fell
	// past the cap still reads the base layer's stale payload, and a declared
	// file past its cap was never read, so references into it may not resolve.
	ClosureTruncated bool
	// ClosureCap bounds the payload-moving dependent class.
	ClosureCap int
	// ClosureDeclaredCap bounds the read-only declared class. It is positive
	// whenever the affected-closure walk ran (affectedClosureContext); zero on
	// builds that do not walk an affected closure (buildEditDelta,
	// planDedicatedSnapshot) and hand-built legacy reports.
	ClosureDeclaredCap int
	// ClosureDeclaredCapSource names where ClosureDeclaredCap came from:
	// "default", "configured", "operator_inherited", "dependent_floor", or
	// "manifest_floor".
	ClosureDeclaredCapSource string
	// ClosureDependentsTruncated and ClosureDeclaredTruncated name which class
	// was cut.
	ClosureDependentsTruncated bool
	ClosureDeclaredTruncated   bool
	// ClosureCapSource names where ClosureCap came from. It is the dependent
	// cap's source; on a declared-only cut the bound that cut the closure is
	// ClosureDeclaredCapSource, not this field.
	ClosureCapSource string

	// LayerFieldLookupCapHit reports that the sparse pass needed more distinct
	// Go field read/write names than its layer-below lookup cap allowed. The
	// lookup was skipped, so single-candidate same-directory field fallbacks
	// stayed unresolved where a clean index would bind them.
	LayerFieldLookupCapHit bool

	// DependentsCut reports that a delta left out, for its cap, files that are
	// known to use what the change moved. Local resolution and incoming edges
	// are then declared incomplete (graphview.ReasonDependentsCut).
	DependentsCut bool
	// MissingExtendedConfigs are the configs the build's tree lacks although
	// the tsconfig or jsconfig its JS/TS files use extends them. Aliases they
	// declare did not resolve, so local resolution and incoming edges are
	// declared incomplete (graphview.ReasonExtendedConfigMissing).
	MissingExtendedConfigs []tsalias.MissingParent

	// IndexedPaths is the repo-relative file set the pass actually walked, and
	// SourceBytes their total size in the target snapshot.
	IndexedPaths []string
	SourceBytes  int64

	// PlannedNotCovered lists planned paths the generation carries no payload
	// for — a path the walk admission rejected (unknown language, excluded,
	// oversized). They are left unmasked, so the base layer keeps showing
	// through at those paths.
	PlannedNotCovered []string

	// NodeCount and EdgeCount are the rows the generation finally owns.
	NodeCount int
	EdgeCount int
	// PassNodeCount and PassEdgeCount measure the indexer's output before
	// filtering or enrichment. Work.Store.BulkNodeRows and BulkEdgeRows
	// count actual batch writes, including rows later withdrawn on disk.
	PassNodeCount int
	PassEdgeCount int

	// ContextPaths lists, in sorted order, the closure paths the generation
	// declared read-only context: files the pass read to resolve the change
	// set, whose re-derivation matched the layer below exactly, and which the
	// generation therefore carries nothing for. ContextMasks is their count,
	// and ContextWithdrawnNodes / ContextWithdrawnEdges how many payload rows
	// left the corpus with them, including declared-only clone relations
	// omitted before the direct store write.
	// ContextHeldInMemory says which of the two happened.
	ContextPaths          []string
	ContextMasks          int
	ContextWithdrawnNodes int
	ContextWithdrawnEdges int

	// ContextRetainedPaths lists the closure paths the generation kept a
	// replace claim over because its own re-derivation did NOT match the layer
	// below — the file's resolution genuinely moved, so serving it from below
	// would serve a stale answer. They are read-only in intent and output in
	// fact, which is exactly why they are named rather than counted.
	ContextRetainedPaths []string

	// ContextHeldInMemory says WHERE the separation happened, which is the
	// difference between the two costs of reading a closure.
	//
	// True: the pass held its whole corpus in memory, the separation ran
	// against that corpus before anything was persisted, and the store
	// therefore received payload for the change set alone — no transient
	// rows, no withdrawal. False: the pass could not take that route, so it
	// wrote its whole file set into the generation and the separation
	// withdrew the read-only half afterwards. Both leave the same durable
	// generation; only the first removes the write.
	ContextHeldInMemory bool

	// ReplaceMasks and DeleteMasks are the file-level claims written;
	// NodeTombstones, NodeIdentityClaims and EdgeSourceMarkers the identity-
	// and adjacency-level ones. These cover exactly the payload that lives in
	// no file; NodeIdentityClaims are the builtins, claimed without their edges.
	ReplaceMasks       int
	DeleteMasks        int
	NodeTombstones     int
	NodeIdentityClaims int
	EdgeSourceMarkers  int

	// UnmaskedPayloadNodes counts the nodes the generation carries at no path —
	// the resolver's repo-scoped stubs. Each one is claimed by identity, so the
	// count is how much of the payload the file masks could not reach on their own.
	UnmaskedPayloadNodes int
	// OrphanStubTombstones counts the pathless stubs the generation withdraws
	// because the files it replaces or deletes held their last references
	// (graph.OrphanedPathlessStubs); they are tombstoned with no row.
	OrphanStubTombstones int

	// ContestedEdgeSources counts the pathless edge sources whose adjacency the
	// generation replaced while the layer below still carried edges from them
	// in files the generation does not claim. Those base edges are hidden by
	// the replacement — the one place a sparse generation knowingly drops a row
	// the layer below holds.
	ContestedEdgeSources int

	// Producers is exactly what was declared for the generation.
	Producers []store_sqlite.ProducerCompleteness

	// Enrichment is what the semantic enrichment stage did, zero when the
	// build did not ask for it.
	Enrichment EnrichmentOutcome

	// CommittedTypecheck is what the type checker's stage over a committed
	// tree did, zero when the build did not ask for it.
	CommittedTypecheck CommittedTypecheckOutcome

	// PlanningDuration is the wall time spent selecting the sparse file set.
	PlanningDuration time.Duration
	// PlanSteps are the wall times of the planning stages in execution order
	// (the working-tree preparation before the plan, then the closure walk's
	// arms), so a slow plan says which read it waited on.
	PlanSteps []GenerationPhase
	// BatchRemaining is how many changed paths a batched working-tree build
	// left for the next batch (0: the build describes the whole sample).
	BatchRemaining int
	// outpacedSample reports a working-tree build published under its sample
	// although the working copy had moved past it: the fence confirmed the
	// payload by the bytes it parsed (buildContentProof), so the newer state
	// is the next build's.
	outpacedSample bool
	// dirtySample is the sample a working-tree build described (its before),
	// held for the build's lifetime: refresh tickets the publication answers
	// are completed against it (completeCheckoutRefreshTickets).
	dirtySample gitstate.DirtySnapshot
	// PassSteps split the head of the physical pass: opening the generation's
	// bulk window and the declared-context seed decision (its layer-below
	// node read), before the extraction itself.
	PassSteps []GenerationPhase
	// Duration is the wall time of the whole build.
	Duration time.Duration

	// Work is the build's physical work accounting (generation_work_counters.go).
	Work *GenerationWorkCounters

	// ParentGenerationID is the working-tree generation a working-tree build
	// was a delta over, 0 for a build direct over its commit generation.
	// ChainDepth is the published generation's working-tree chain depth (1 =
	// direct), 0 for a build that is not a working-tree layer.
	// ChainFallbackReason is why a chained attempt for the same state was
	// refused and this build went direct instead, empty when none was.
	ParentGenerationID  int64
	ChainDepth          int
	ChainFallbackReason string
	// ManifestEntriesWritten is how many admitted-input manifest rows the
	// generation stored: every sampled path for a full manifest, only the
	// paths that differ from the parent's for a delta.
	ManifestEntriesWritten int
	// WAL is the write-ahead log the store appended while the build ran
	// (store_sqlite.WALWrittenBetween over marks taken at its start and
	// end): the per-edit log cost a reader pinned across the edit holds.
	// Filled by the working-tree entry points; zero-valued otherwise.
	WAL store_sqlite.WALWriteDelta
}

// SparseGenerationBuilder builds sparse payload generations over one store.
// It holds no per-build state and is safe to reuse.
type SparseGenerationBuilder struct {
	// Installed before this builder is handed to a build or an owner. The
	// hooks are immutable; copies retain their own installed configuration.
	contractCoreRuntime *ContractCoreRuntimeHooks
	// The installing MI owns the existing bounded, fingerprint-keyed source cache.
	contractSources *contractAcceptedSourceCache
	// Store is any handle on the database. Generations are begun and published
	// through it and the pass writes through the handle it hands back, so which
	// generation this handle is pinned to does not matter.
	Store *store_sqlite.Store
	// Registry is the parser registry the pass extracts with.
	Registry *parser.Registry
	// Config is the index configuration the pass runs under. It must be the
	// configuration the base corpus was indexed with, or the generation's
	// payload will not compose with it.
	Config config.IndexConfig
	// Logger receives the pass's own logging. nil is refused rather than
	// silently swapped for a no-op: a build that logs nowhere is undiagnosable.
	Logger *zap.Logger
	// Admissions is the live Indexer for this repository, whose process-wide
	// parse-admission gates the build shares so a background build cannot
	// double the daemon's bytes-in-flight budget. nil leaves the build on the
	// process defaults.
	Admissions *Indexer
	// Embedder is the optional embedding provider. nil declares the vector
	// capability disabled for the generation rather than leaving it unstated.
	Embedder embedding.Provider
	// Semantic runs the language-server enrichment stage for the builds that
	// ask for one. nil declares the lsp.* capabilities disabled for the
	// generation rather than leaving them unstated.
	Semantic *semantic.Manager

	// wholeModuleCompilerLoad is a test seam: the go/types pass loads every
	// package of the module, with no retained state, instead of the
	// handle-rooted scope — the reference the handle-rooted load's facts are
	// checked against. Production never sets it.
	wholeModuleCompilerLoad bool
	// copyRetryBackoff is a test seam: the waits before each retry of a
	// claimed base copy that yielded, in place of claimedBaseCopyRetryBackoff.
	// Production never sets it.
	copyRetryBackoff []time.Duration
	// copyRetryQuiet and copyRetryWaitLimit are test seams for
	// claimedBaseCopyRetryQuiet and claimedBaseCopyRetryWaitLimit. Production
	// leaves them zero.
	copyRetryQuiet     time.Duration
	copyRetryWaitLimit time.Duration
	// copyLayerWaitLimit is a test seam for claimedBaseCopyLayerWaitLimit.
	// Production leaves it zero.
	copyLayerWaitLimit time.Duration
	// copyInputsWaitLimit is a test seam for claimedBaseCopyInputsWaitLimit.
	// Production leaves it zero.
	copyInputsWaitLimit time.Duration
	// Tests may observe a committed withdrawal with the writer released.
	withdrawalCommitted func(*store_sqlite.Store) error
	// Tests may observe commit-layer post-pass stage boundaries.
	commitStageReached func(context.Context, commitBuildStage)

	// EditCycleActive, when set, reports that an edit cycle holds the build
	// lane: the stack pre-warm stands down while it does
	// (edit_delta_stack_prewarm.go).
	EditCycleActive func() bool
	// PrewarmDeferred, when set, reports that the pre-warm of a stack with
	// these generations is held back for a re-warm (a pending correction
	// will change it).
	PrewarmDeferred func(stack []int64) bool
}

const generationAbandonTimeout = 5 * time.Second

// Build produces one sparse payload generation and publishes it.
//
// It does not route the generation: publishing says the payload is whole and
// immutable, while pointing a checkout at it is a decision about the checkout
// and belongs to the caller. A published-but-unrouted generation is a legal
// resting state.
//
// Two builds naming the same layer and the same input fingerprints share one
// physical writer. The catalog aligns them on one generation ID; the store
// core's process-local flight gives exactly one caller runPass and publish
// ownership while followers wait with independently cancelable contexts.
func (b *SparseGenerationBuilder) Build(ctx context.Context, req BuildRequest) (int64, BuildReport, error) {
	started := time.Now()
	if err := b.validate(ctx, &req); err != nil {
		return 0, BuildReport{}, err
	}
	work := newGenerationWorkCounters(req)
	req.Target = work.admissionSource(req.Target)

	planningStarted := time.Now()
	plan, report, err := b.planFileSetContext(ctx, req)
	report.PlanningDuration = time.Since(planningStarted)
	if err != nil {
		return 0, report, err
	}
	report.Work = work
	work.recordPlan(plan, report, report.PlanningDuration)
	if req.rejectTruncatedClosure && report.ClosureTruncated {
		return 0, report, errClosureTruncated
	}
	markPublicationPhase(ctx, PublicationPlanned)

	return b.buildPlannedGeneration(ctx, req, plan, report, started)
}

// buildPlannedGeneration is the existing sparse builder's physical lifecycle,
// shared by sparse and initial full plans. Claimed full builds join an already
// reserved candidate through the preparation-aware runner below.
func (b *SparseGenerationBuilder) buildPlannedGeneration(ctx context.Context, req BuildRequest, plan buildPlan, report BuildReport, started time.Time) (int64, BuildReport, error) {
	reservation := store_sqlite.PayloadGenerationRequest{
		OwnerKind: req.Identity.OwnerKind, GraphID: req.Identity.GraphID,
		LayerID: req.Identity.LayerID, CheckoutID: req.Identity.CheckoutID,
		GenerationKind: req.Identity.GenerationKind, BaseGenerationID: req.Identity.BaseGenerationID,
		LowerViewFingerprint: req.Identity.LowerViewFingerprint, TreeOID: req.Identity.TreeOID,
		ProvenanceCommitOID: req.Identity.ProvenanceCommitOID, ConfigHash: req.Identity.ConfigHash,
		ExtractorVersions: req.Identity.ExtractorVersions, ResolverVersion: req.Identity.ResolverVersion,
		DependencyRevision: req.Identity.DependencyRevision,
		CreatedAt:          req.Identity.CreatedAt,
	}
	for attempt := 0; ; attempt++ {
		generationID, handle, adopted, err := b.Store.BeginPayloadGenerationWithStatus(ctx, reservation)
		if err != nil {
			return 0, BuildReport{}, fmt.Errorf("indexer: begin payload generation: %w", err)
		}
		id, result, err := b.buildReservedGeneration(ctx, req, plan, report, started, generationID, handle, adopted)
		// The old reservation is failed and cannot be selected again. Retry
		// once, through normal identity and leader admission, not in place.
		if attempt != 0 || (!errors.Is(err, store_sqlite.ErrInterruptedWithdrawal) && !errors.Is(err, errOrphanedCommitReservation)) {
			return id, result, err
		}
	}
}

// buildReservedGeneration runs one already-allocated candidate. The dedicated
// catalog path will supply its transactionally associated reservation here;
// ordinary sparse callers continue to allocate through their existing API.
// This helper is private and assumes its caller validated reservation identity.
func (b *SparseGenerationBuilder) buildReservedGeneration(ctx context.Context, req BuildRequest, plan buildPlan, report BuildReport, started time.Time, generationID int64, handle *store_sqlite.Store, adopted bool) (int64, BuildReport, error) {
	return b.buildReservedGenerationWithPreparation(ctx, req, plan, report, started, generationID, handle, adopted, nil)
}

// A preparation callback transfers ownership of its returned source to the
// physical leader. Followers never construct a source or enumerate its tree.
type generationPayloadPreparation func(context.Context) (source.ContentSource, buildPlan, BuildReport, error)

// A failure callback belongs to the physical leader only. It runs after payload
// abandonment, within the same bounded cleanup context, before flight completion.
// Ordinary builders have no dedicated publication association and pass nil.
type generationPayloadFailure func(context.Context, error) error

func (b *SparseGenerationBuilder) buildReservedGenerationWithPreparation(ctx context.Context, req BuildRequest, plan buildPlan, report BuildReport, started time.Time, generationID int64, handle *store_sqlite.Store, adopted bool, prepare generationPayloadPreparation) (int64, BuildReport, error) {
	return b.buildReservedGenerationWithCallbacks(ctx, req, plan, report, started, generationID, handle, adopted, prepare, nil)
}

func (b *SparseGenerationBuilder) buildReservedGenerationWithCallbacks(ctx context.Context, req BuildRequest, plan buildPlan, report BuildReport, started time.Time, generationID int64, handle *store_sqlite.Store, adopted bool, prepare generationPayloadPreparation, failed generationPayloadFailure) (int64, BuildReport, error) {
	report.GenerationID = generationID
	attemptFrom(ctx).payload(req.Identity, generationID, adopted)
	flight, leader, ready, err := b.Store.JoinPayloadBuildFlight(ctx, generationID, adopted)
	if err != nil {
		if failed != nil && errors.Is(err, store_sqlite.ErrInterruptedWithdrawal) {
			cleanupCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), generationAbandonTimeout)
			defer cancel()
			err = errors.Join(err, failed(cleanupCtx, err))
		}
		report.Coalesced = adopted
		report.Duration = time.Since(started)
		return generationID, report, fmt.Errorf("indexer: join payload build flight %d: %w", generationID, err)
	}
	if ready {
		report.Coalesced = true
		report.Duration = time.Since(started)
		return generationID, report, nil
	}
	if !leader {
		report.Coalesced = true
		err = flight.Wait(ctx)
		report.Duration = time.Since(started)
		return generationID, report, err
	}
	// Only the physical flight leader owns process activity. Ready reuse and
	// followers do no payload work; counting them would unnecessarily suppress
	// runtime maintenance. Ordinary sparse planning precedes this guard; claimed
	// full-build preparation and planning run inside it, for the leader only.
	// The guard spans store writes, publication/abandonment and terminal flight
	// completion. Its defer balances success, ordinary error, converted storage
	// panic and re-panicked programmer faults alike.
	runtimeactivity.Begin(sparseGenerationBuildActivity)
	defer runtimeactivity.End(sparseGenerationBuildActivity)
	defer prewarmRepoBuildBegin(req.RepoPrefix)()
	report.Coalesced = false
	report.Work.startPhases()
	var buildErr error
	var suspended bool
	defer func() {
		if recovered := recover(); recovered != nil {
			flight.Complete(fmt.Errorf("indexer: payload generation %d build panicked: %v", generationID, recovered))
			panic(recovered)
		}
		if !suspended {
			flight.Complete(buildErr)
		}
	}()
	buildErr = func() (physicalErr error) {
		// A physical build that dies part way must not leave a generation in the
		// only mutable state forever. Cleanup completes before followers wake, so
		// a retry cannot re-adopt payload the failed writer left behind.
		published := false
		postPassReached := false
		defer func() {
			// A WAL-refused pre-pass drain leaves a Building reservation for
			// the same input to adopt and re-derive (#2135). Claimed shutdown
			// keeps its reservation for the next start
			// (builder_dedicated_claimed_resume.go).
			retryReservation := req.Identity.LayerID != "" && !postPassReached && errors.Is(physicalErr, store_sqlite.ErrWarmupWALPressure)
			if !published && !suspended && !keepsReservationOnCancel(ctx) && !retryReservation {
				cleanupCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), generationAbandonTimeout)
				defer cancel()
				cause := physicalErr
				if cause == nil {
					// Panic unwinding has no named return error. The outer defer
					// still completes the flight and re-panics the original value.
					cause = fmt.Errorf("indexer: payload generation %d exited before publication", generationID)
				}
				attemptFrom(ctx).failed(generationID, generationFailureCause(ctx, cause))
				b.abandon(cleanupCtx, generationID, generationFailureReason(ctx, cause, "build abandoned before publication"))
				if failed != nil {
					if err := failed(cleanupCtx, cause); err != nil && physicalErr != nil {
						// Retain errors.Is for the physical failure. A refused/lost
						// notification must not make the failed build successful.
						physicalErr = fmt.Errorf("%w; recording claimed payload failure: %v", physicalErr, err)
					}
				}
			}
		}()
		// Crash-recovery guard for coordinator commit builds: an adopted
		// building generation whose former process-local flight vanished may
		// hold partial pre-withdrawal payload or sidecar rows. Abandon it and
		// let buildPlannedGeneration retry once on a clean generation, except
		// when adopting this coordinator's own pre-pass WAL retry reservation.
		if adopted && req.resumeSlot != nil && generationID != req.allowAdoptGen {
			return errOrphanedCommitReservation
		}
		window := &generationBulkWindow{
			loader: handle, generationID: generationID, logger: b.Logger,
		}
		defer func() {
			closeErr := window.close()
			if closeErr == nil {
				return
			}
			if errors.Is(physicalErr, store_sqlite.ErrWarmupWALPressure) {
				// Do not retry next to a bulk window that could not close.
				physicalErr = fmt.Errorf("drain stopped (%v), but bulk close failed: %w", physicalErr, closeErr)
				return
			}
			if physicalErr != nil {
				b.Logger.Warn("close generation bulk load after a failed sparse build",
					zap.Int64("generation", generationID), zap.Error(closeErr))
				return
			}
			physicalErr = closeErr
		}()
		passClock := newPhaseClock(&report.PassSteps)
		// A layer with no file to index, no file to delete, and no recovered
		// payload writes no node, edge, mask, or tombstone rows — only layer
		// metadata — so it has no use for the bulk window's cache shape.
		// Opening one would still take the store's pinned writer and
		// checkpoint lease, and wait out (or fail on) another build's open or
		// a running checkpoint. Deletion-only layers still write delete masks
		// and orphaned pathless-stub tombstones proportional to the deletion,
		// and a prepared build learns its plan inside prepare, so both keep
		// the window.
		openWindow := func(ctx context.Context) error {
			if prepare != nil || adopted || len(plan.indexed) > 0 || len(plan.deleted) > 0 {
				return window.openSettling(ctx)
			}
			return nil
		}
		// Outside the lane the pass opens the window itself, once it is back.
		var openErr error
		if off := req.offLane; off == nil {
			openErr = openWindow(ctx)
		} else if off.openWindow = openWindow; adopted || len(plan.indexed) == 0 {
			openErr = off.enter(ctx)
		}
		if openErr != nil {
			return openErr
		}
		passClock.lap("window_open")
		if prepare != nil {
			target, preparedPlan, preparedReport, err := prepare(ctx)
			if target != nil {
				defer target.Close()
			}
			if err != nil {
				return err
			}
			if target == nil {
				return fmt.Errorf("indexer: generation preparation returned no content source")
			}
			req.Target, plan, report = target, preparedPlan, preparedReport
			report.GenerationID, report.Coalesced = generationID, false
		}
		// A newly allocated generation cannot carry payload yet. When the plan
		// has no files to index, the masks below completely describe a no-op or
		// deletion-only layer. A recovered adopted generation may carry partial
		// payload from a vanished writer, so it remains on the established
		// recovery path and is re-derived in full.
		var emptyInputs *contractCoreInputJournal
		emptyWritten := false
		defer func() {
			if emptyInputs == nil {
				return
			}
			if emptyWritten {
				emptyInputs.settle()
			} else {
				emptyInputs.orphan()
			}
		}()
		var separation contextSeparation
		// An empty delta has no expensive pass/enrichment to avoid. Its
		// coordinator's existing post-build HEAD guard is enough; avoid adding
		// Git probes to the common equal-HEAD startup path.
		if req.checkNeeded != nil && len(plan.indexed) > 0 {
			if err := req.checkNeeded(ctx); err != nil {
				return err
			}
		}
		if adopted || len(plan.indexed) > 0 {
			var err error
			if separation, err = b.runPass(ctx, req, plan, handle, &report); err != nil {
				return err
			}
			if err := req.offLane.enter(ctx); err != nil {
				return err
			}
		} else if b.contractCoreRuntime != nil && !req.contractFullCensus {
			var err error
			emptyInputs, err = b.prepareEmptyContractCoreInputs(ctx, handle, req, plan)
			if err != nil {
				return err
			}
		}
		// Direct clone finalization can return err == nil after cancellation;
		// fail closed before checkpointing commitStagePassDone.
		if err := ctx.Err(); err != nil {
			return err
		}
		postPassReached = true
		report.Work.mark("pass")
		markPayloadPhase(ctx, generationID, PublicationExtracted)
		state := commitBuildState{
			stage:          commitStagePassDone,
			plan:           plan,
			report:         report,
			separation:     separation,
			enrichmentOwed: !report.CommittedTypecheck.Requested || report.CommittedTypecheck.Preempted,
			goRederived:    report.CommittedTypecheck.Preempted,
		}
		if req.resumeSlot != nil && req.Identity.BaseGenerationID > 0 && (adopted || len(plan.indexed) > 0) {
			// The pass starts over after a stop, what follows does not.
			if _, state.resumable = captureCommitAncestry(b.Store, req.Base); state.resumable {
				endLaneHold(ctx)
			}
		}
		isPublished, err := b.runPostPassStages(ctx, req, generationID, handle, window, emptyInputs, &emptyWritten, nil, &state)
		report = state.report
		if err != nil {
			if req.resumeSlot != nil && (adopted || len(plan.indexed) > 0) {
				if ancestry, ok := b.canSuspendCommitFlight(ctx, err, req, state.stage, nil); ok {
					if closeErr := window.close(); closeErr == nil {
						*req.resumeSlot = &commitBuildFlight{
							generationID: generationID,
							handle:       handle,
							flight:       flight,
							ancestry:     ancestry,
							state:        state,
						}
						suspended = true
					}
				}
			}
			return err
		}
		published = isPublished
		return nil
	}()
	if !suspended {
		report.Work.finish(b.Store, generationID, &report)
	}
	// No planner-statistics check here on purpose. runPass builds a full
	// Indexer on the generation handle, and that pass ends with the same check
	// every other index pass does — at a point where the payload is already on
	// disk and the generation's own repo_index_state row has been written. A
	// second call at this tail would re-ask a question answered microseconds
	// earlier, and a build that indexes nothing adds no payload to notice.
	report.Duration = time.Since(started)
	return generationID, report, buildErr
}

// validate refuses a request that cannot produce a composable generation, and
// fills the defaults a caller may leave unset.
func (b *SparseGenerationBuilder) validate(ctx context.Context, req *BuildRequest) error {
	switch {
	case b == nil || b.Store == nil:
		return errors.New("indexer: sparse generation builder needs a store")
	case b.Registry == nil:
		return errors.New("indexer: sparse generation builder needs a parser registry")
	case b.Logger == nil:
		return errors.New("indexer: sparse generation builder needs a logger")
	case ctx == nil:
		return errors.New("indexer: sparse generation build needs a context")
	case ctx.Err() != nil:
		return ctx.Err()
	case req.Base == nil:
		return errors.New("indexer: sparse generation build needs a base reader")
	case req.Target == nil:
		return errors.New("indexer: sparse generation build needs a target content source")
	case req.RootPath == "":
		return errors.New("indexer: sparse generation build needs a repository root")
	case req.Identity.OwnerKind == "":
		return errors.New("indexer: sparse generation build needs an owner kind")
	case req.Identity.GenerationKind == "":
		return errors.New("indexer: sparse generation build needs a generation kind")
	}
	for _, change := range req.Changes {
		if !change.Kind.Valid() {
			return fmt.Errorf("indexer: change on %q has unknown kind %q", change.Path, change.Kind)
		}
		if change.Path == "" || path.IsAbs(change.Path) {
			return fmt.Errorf("indexer: change path %q is not repo-relative", change.Path)
		}
	}
	if req.Identity.CreatedAt == 0 {
		req.Identity.CreatedAt = time.Now().Unix()
	}
	return nil
}

// buildPlan is the file set one build walks, plus the paths it claims deleted.
//
// indexed is deliberately kept BESIDE the context set rather than derived from
// it at every use: it is the set the pass walks, and the pass walks the whole
// closure because resolution through a generation-scoped handle can only bind
// what the same generation carries. The split is what the generation CLAIMS,
// and the two answer different questions — "what did this build read" and
// "what does this generation speak for".
//
// Only the read-only half is recorded. The change set is `indexed` minus
// `context` by definition, and deriving it that way rather than storing it is
// what keeps a planner that fills `indexed` alone — a full dedicated snapshot,
// which has no layer below to read context from — correct without knowing this
// field exists: an empty context set means every walked file is output.
type buildPlan struct {
	// indexed is the repo-relative file set the pass walks, sorted. It is the
	// union of the change set and context, minus the deleted paths.
	indexed []string
	// context is the repo-relative closure the pass reads to resolve the
	// change set, sorted, disjoint from the change set. A context path is
	// read-only by intent: the generation claims nothing about it unless its
	// own re-derivation disagrees with the layer below.
	context []string
	// deleted is the repo-relative set the generation claims removed, sorted.
	deleted []string
	// withdrawn is the graph-path set the separation emptied, filled AFTER
	// the pass rather than by a planner — a planner cannot know it, because
	// it is decided by comparing what the pass actually produced against the
	// layer below. Whether the emptying happened in the pass's in-memory
	// corpus or in the generation afterwards makes no difference here: both
	// modes fill this through contextSeparation.record. It rides on the plan
	// so the mask derivation needs no extra parameter; a plan that never
	// reached the separation leaves it nil and the derivation is unchanged.
	withdrawn map[string]struct{}
	// declared is the repo-relative subset of context read only for
	// resolution (BuildReport.ClosureDeclaredPaths). Its re-derivation runs
	// against a corpus that deliberately omits what IT resolves into, so it is
	// never compared with the layer below: it is withheld whole.
	declared map[string]struct{}
}

// Declared Go context is withdrawn without comparison, so reading it alone
// must not start a compiler. A docs-only edit can carry such resolution context.
func (p buildPlan) hasGoOutputCandidates() bool {
	for _, rel := range p.indexed {
		if _, readOnly := p.declared[rel]; !readOnly && strings.HasSuffix(rel, ".go") {
			return true
		}
	}
	return false
}

func (b *SparseGenerationBuilder) planFileSetContext(
	ctx context.Context,
	req BuildRequest,
) (buildPlan, BuildReport, error) {
	var report BuildReport
	if err := ctx.Err(); err != nil {
		return buildPlan{}, report, err
	}
	deleted := make(map[string]struct{})
	present := make(map[string]struct{})
	for _, change := range req.Changes {
		if err := ctx.Err(); err != nil {
			return buildPlan{}, report, err
		}
		clean := path.Clean(change.Path)
		switch change.Kind {
		case LayerPathDeleted:
			report.DeletedFiles++
			deleted[clean] = struct{}{}
		case LayerPathAdded:
			report.AddedFiles++
			present[clean] = struct{}{}
		case LayerPathModified:
			report.ChangedFiles++
			present[clean] = struct{}{}
		}
	}
	// A path that is both added and deleted in one change set is the target's
	// path: a rename destination whose source happened to share the name, or a
	// caller that reported both halves of a replace. The target holds it, so
	// the surviving claim is the add.
	for p := range present {
		if err := ctx.Err(); err != nil {
			return buildPlan{}, report, err
		}
		delete(deleted, p)
	}
	for p := range present {
		if err := ctx.Err(); err != nil {
			return buildPlan{}, report, err
		}
		if _, err := req.Target.Stat(p); err != nil {
			return buildPlan{}, report, fmt.Errorf(
				"indexer: change set names %q as present but the target source does not hold it: %w", p, err)
		}
		if err := ctx.Err(); err != nil {
			return buildPlan{}, report, err
		}
	}

	closure, err := b.affectedClosureContext(ctx, req, present, deleted, &report)
	if err != nil {
		return buildPlan{}, report, err
	}
	indexedSet := make(map[string]struct{}, len(present)+len(closure))
	for p := range present {
		if err := ctx.Err(); err != nil {
			return buildPlan{}, report, err
		}
		indexedSet[p] = struct{}{}
	}
	for _, p := range closure {
		if err := ctx.Err(); err != nil {
			return buildPlan{}, report, err
		}
		if _, gone := deleted[p]; gone {
			continue
		}
		indexedSet[p] = struct{}{}
	}

	var plan buildPlan
	for p := range indexedSet {
		if err := ctx.Err(); err != nil {
			return buildPlan{}, report, err
		}
		plan.indexed = append(plan.indexed, p)
		if _, isChange := present[p]; isChange {
			// The change set is the generation's OUTPUT and is exactly
			// indexed minus context, so it is not stored a second time.
			continue
		}
		plan.context = append(plan.context, p)
	}
	for _, p := range report.ClosureDeclaredPaths {
		if _, gone := deleted[p]; gone {
			continue
		}
		if _, isChange := present[p]; isChange {
			continue
		}
		if plan.declared == nil {
			plan.declared = make(map[string]struct{}, len(report.ClosureDeclaredPaths))
		}
		plan.declared[p] = struct{}{}
	}
	for p := range deleted {
		if err := ctx.Err(); err != nil {
			return buildPlan{}, report, err
		}
		plan.deleted = append(plan.deleted, p)
	}
	sort.Strings(plan.indexed)
	sort.Strings(plan.context)
	sort.Strings(plan.deleted)
	if err := ctx.Err(); err != nil {
		return buildPlan{}, report, err
	}
	// A path reported deleted that the target still holds was folded into the
	// present set above; the surviving list is what the generation claims.
	report.DeletedFiles = len(plan.deleted)

	for _, p := range plan.indexed {
		if err := ctx.Err(); err != nil {
			return buildPlan{}, report, err
		}
		meta, statErr := req.Target.Stat(p)
		if err := ctx.Err(); err != nil {
			return buildPlan{}, report, err
		}
		if statErr == nil && meta.Size > 0 {
			report.SourceBytes += meta.Size
		}
	}
	report.IndexedPaths = plan.indexed
	return plan, report, nil
}

// runPass constructs the private Indexer over the generation handle and runs
// one whole-tree index against the narrowed source.
//
// The Indexer is deliberately built the ordinary way. New binds the resolver
// and the search backend to the handle it is given, so nothing has to be
// redirected afterwards — the shadow-swap's SetGraph hazard exists only for a
// handle swapped in after construction. What is shared with the live indexer
// is the process-wide admission budget and nothing else: the mutation-owner
// link is left unset so the build never registers with a MultiIndexer, and
// every per-instance cache (mtimes, contracts, trigram, prepared parses) is
// this build's alone and dies with it.
func (b *SparseGenerationBuilder) runPass(
	ctx context.Context,
	req BuildRequest,
	plan buildPlan,
	handle *store_sqlite.Store,
	report *BuildReport,
) (contextSeparation, error) {
	idx := New(handle, b.Registry, b.Config, b.Logger)
	if err := b.installSelectedContractCoreInputs(ctx, idx, handle, req); err != nil {
		idx.Close()
		return contextSeparation{}, err
	}
	defer idx.Close()
	idx.headProvenance = req.headProvenance
	idx.passCheckNeeded = req.checkNeeded
	idx.offLane = req.offLane
	// An enrichment provider can inspect even the incoming adjacency of
	// read-only files. Keep the whole graph whenever such a pass is possible.
	if len(plan.declared) > 0 && (b.Semantic == nil || !enrichesWorkingCopy(req.Identity) || (req.Enrich == nil && req.committedTypecheck == nil)) {
		idx.passCloneFilter = &declaredCloneFilter{handle: handle, declared: plan.declared}
	}

	// The read-only-context mode. Installing the filter is what lets a pass
	// writing through a derived generation handle hold its corpus in memory at
	// all, and it is also the bound on what that corpus may persist: the hook
	// runs once, after resolution and every subpass, immediately before the
	// drain, and empties the closure files the pass only read. Whatever it
	// removes is never written — the drain is the only route from the corpus
	// to the store, and the node, edge, symbol-FTS, files, clone and
	// constant-value projections all come out of it.
	//
	// When the pass cannot take that route (an oversized closure, a refused
	// admission, a backend without the bulk path) the hook is simply never
	// called, separation.applied stays false, and the caller falls back to
	// withdrawing the same set from the generation after the fact.
	var separation contextSeparation
	var compiled *committedBindingCorpus
	idx.setPassCorpusFilter(func(corpus *graph.Graph) error {
		var payload contextCorpus = corpus
		if req.checkNeeded != nil {
			if err := req.checkNeeded(ctx); err != nil {
				return err
			}
		}
		// Compare the binding sidecar even on refusal: an empty projection
		// cannot stand in for nonempty bindings in the base.
		if req.Identity.GenerationKind == CommitLayerGenerationKind && req.committedTypecheck != nil && req.Enrich == nil && b.Semantic != nil && plan.hasGoOutputCandidates() {
			compiled = &committedBindingCorpus{Graph: corpus}
			b.runCommittedTypecheck(ctx, req, compiled, report)
			if err := ctx.Err(); err != nil {
				return err
			}
			payload = compiled
		}
		// A preempted compiler gets one retry on disk. Keep all its inputs
		// until then, including any bindings already staged in compiled.
		if !report.CommittedTypecheck.Preempted {
			var err error
			separation, err = b.separateAndPrune(ctx, req, plan, payload, providerRederivedLanguages(report))
			if err != nil {
				return err
			}
		}
		// Recheck immediately before the drain, including after preemption.
		if req.checkNeeded != nil {
			if err := req.checkNeeded(ctx); err != nil {
				return err
			}
		}
		return req.offLane.enter(ctx)
	})

	idx.SetRepoPrefix(req.RepoPrefix)
	idx.SetWorkspaceID(req.WorkspaceID)
	idx.SetProjectID(req.ProjectID)
	if lookup, superseded := layerFieldLookupBelow(req, plan); lookup != nil {
		idx.resolver.SetLowerLayerFieldLookup(req.RepoPrefix, lookup, superseded)
	}
	methodsBelow := layerMethodLookupBelow(ctx, req, plan)
	if methodsBelow != nil {
		idx.resolver.SetLowerLayerMethodLookup(methodsBelow.find)
	}
	if b.Embedder != nil {
		idx.SetEmbedder(b.Embedder)
	}
	if b.Admissions != nil {
		idx.shadowAdmission = b.Admissions.shadowAdmission
		idx.indexMemoryAdmission = b.Admissions.indexMemoryAdmission
		idx.parseAdmission.Store(b.Admissions.parseAdmission.Load())
		idx.nativeParseAdmission.Store(b.Admissions.nativeParseAdmission.Load())
	}
	idx.setContentSourceWithGenerated(report.Work.extractionSource(newFileSetSource(req.Target, plan.indexed)), req.Target, req.generatedConfigs)

	result, err := idx.IndexCtx(ctx, req.RootPath)
	if err != nil {
		return contextSeparation{}, fmt.Errorf("indexer: index generation payload: %w", err)
	}
	if err := methodsBelow.err(); err != nil {
		return contextSeparation{}, fmt.Errorf("indexer: read the methods below the layer: %w", err)
	}
	if idx.resolver != nil {
		report.LayerFieldLookupCapHit = idx.resolver.LayerFieldLookupCapHit()
	}
	report.MissingExtendedConfigs = idx.missingParentsOf(plan)
	if missing := report.MissingExtendedConfigs; len(missing) > 0 && b.Logger != nil {
		b.Logger.Info("indexer: an extended config is not in the tree being built; path aliases it declares do not resolve",
			zap.String("repo", req.RepoPrefix),
			zap.Int64("generation", handle.ViewGeneration()),
			zap.String("config", missing[0].Config),
			zap.String("missing", missing[0].Parent),
			zap.Int("missing_configs", len(missing)))
	}
	if compiled != nil {
		if err := ctx.Err(); err != nil {
			return contextSeparation{}, err
		}
		if err := compiled.persist(req.RepoPrefix, handle); err != nil {
			return contextSeparation{}, fmt.Errorf("indexer: persist committed compiler bindings: %w", err)
		}
	}
	if result != nil {
		report.PassNodeCount, report.PassEdgeCount = result.NodeCount, result.EdgeCount
		if filter := idx.passCloneFilter; filter != nil {
			// Pass counts include logical output. Store counters measure the
			// writes that actually reached SQLite.
			report.PassEdgeCount += filter.withheld
			report.ContextWithdrawnEdges = filter.withheld
		}
	}
	report.ContextHeldInMemory = separation.applied
	return separation, nil
}

// runEnrichment runs the semantic enrichment stage over the generation's own
// payload, against the checkout root the build read its bytes from.
//
// It records what happened and never fails the build. The payload is whole
// with or without it: enrichment adds facts on top of a generation that is
// already complete as a description of the tree, so a language server that
// could not be started, a workspace the global cap refused and a pass that
// broke all cost the generation the same thing — a capability it must not
// claim. Losing the whole build over that would be a worse answer than a
// published generation that says its lsp.* facts are not there yet.
//
// The graph it enriches is the generation handle, not the corpus. Reads
// through it are generation-scoped, so the census that picks languages sees
// only what this build carries and the edges the providers land are written
// into the generation rather than into the tree everyone else reads.
func (b *SparseGenerationBuilder) runEnrichment(
	ctx context.Context,
	req BuildRequest,
	handle *store_sqlite.Store,
	report *BuildReport,
) {
	if req.committedTypecheck != nil && req.Enrich == nil && enrichesWorkingCopy(req.Identity) {
		b.runCommittedTypecheck(ctx, req, handle, report)
		return
	}
	if req.Enrich == nil || !enrichesWorkingCopy(req.Identity) {
		return
	}
	out := &report.Enrichment
	if b.Semantic != nil {
		waiting, resume := openToByteMutation(ctx)
		if waiting {
			out.leftToFollowup = true
			return
		}
		defer resume()
	}
	out.Requested = true
	if b.Semantic == nil {
		out.Disabled = true
		out.Reason = "no semantic enrichment manager is installed"
		return
	}
	floor := semantic.EnrichmentAdmissionFloor()
	if stage := req.Enrich; (stage.ChainCensus != nil || stage.BaseCensus != nil || stage.BaseCensusFunc != nil) && floor > 0 {
		checkedBase := enrichmentBaseCensus(ctx, stage)
		var censusErr error
		var base func() map[string]int
		if checkedBase != nil {
			base = func() map[string]int {
				counts, err := checkedBase()
				censusErr = err
				return counts
			}
		}
		enrichable := func(language string) bool { return b.Semantic.ProviderForLanguage(language) != nil }
		censusStarted := time.Now()
		clears, baseRead := chainClearsEnrichmentFloor(handle, req.RepoPrefix, stage.ChainCensus, base, floor, enrichable)
		if censusErr != nil {
			out.Reason = "the committed language census could not be read: " + censusErr.Error()
			return
		}
		if baseRead {
			b.Logger.Info("indexer: admission floor read the committed state's language census",
				zap.String("checkout", stage.CheckoutID),
				zap.Bool("clears", clears),
				zap.Duration("elapsed", time.Since(censusStarted)))
		}
		if clears {
			floor = 0
			out.FloorFromChain = true
		}
	}
	scope := withCheckoutDeclarations(b.checkoutCompilerScope(req.Changes), req.Base)
	out.readWorkingCopy = true
	var finishMotion func(error)
	if req.semanticMotion != nil {
		finishMotion = req.semanticMotion()
	}
	pass, err := func() (pass semantic.CheckoutEnrichReport, err error) {
		if finishMotion != nil {
			defer func() { finishMotion(errors.Join(err, pass.ProviderTerminalError())) }()
		}
		return b.Semantic.EnrichCheckoutContext(ctx, handle, semantic.CheckoutEnrichRequest{
			RepoPrefix:       req.RepoPrefix,
			CheckoutID:       req.Enrich.CheckoutID,
			Root:             req.RootPath,
			Fingerprint:      req.Enrich.Fingerprint,
			MinLanguageNodes: floor,
			Compiler:         scope,
		})
	}()
	followLinkedCalls(ctx, handle, req.Base, pass.LinkedCalls)
	out.Compiler, out.GoPass = pass.Compiler, pass.GoPass
	// After the pass, never before it: the warm-up yields to compiler loads,
	// so starting it ahead of this build's own load would only be preempted.
	if ctx.Err() == nil {
		out.CompilerWarmup = b.warmCheckoutCompiler(req.RootPath, scope)
	}
	if err != nil {
		out.Reason = err.Error()
		b.Logger.Warn("indexer: the generation's enrichment stage failed",
			zap.String("checkout", req.Enrich.CheckoutID),
			zap.String("root", req.RootPath),
			zap.Error(err))
		return
	}
	out.Ran, out.Starved = pass.Ran, pass.Starved
	out.Partial, out.Disabled, out.Reason = pass.Partial, pass.Disabled, pass.Reason
	out.UnresponsiveReason = pass.UnresponsiveReason
}

// checkoutCompilerScope is the compiler scope a working-tree build asks of the
// go/types provider: rooted at the packages the build carries, sibling bodies
// stripped, the checkout's type-check state retained, with a whole-module load
// forced when the build's changes touch a Go module manifest.
func (b *SparseGenerationBuilder) checkoutCompilerScope(changes []LayerPathChange) semantic.CheckoutCompilerScope {
	scope := semantic.CheckoutCompilerScope{
		HandleRoots:         !b.wholeModuleCompilerLoad,
		StripSiblingBodies:  !b.wholeModuleCompilerLoad,
		TypecheckCache:      !b.wholeModuleCompilerLoad,
		TypecheckCacheBytes: b.Config.SemanticTypecheckCacheBytes(),
	}
	for _, change := range changes {
		if goModuleManifestPath(change.Path) {
			scope.ManifestChanged = true
			break
		}
	}
	return scope
}

// WarmCheckoutCompiler asks the enrichment manager to warm the compiler
// state of the checkout rooted at root in the background (a whole-module
// listing that later working-tree builds' go/types passes reuse). It returns
// at once with each provider's outcome. A coordinator calls it when its checkout becomes
// ready; every build's enrichment stage also calls it after its pass, which
// is a no-op while the checkout is warm for its module manifests.
func (b *SparseGenerationBuilder) WarmCheckoutCompiler(root string) map[string]string {
	return b.warmCheckoutCompiler(root, b.checkoutCompilerScope(nil))
}

func (b *SparseGenerationBuilder) warmCheckoutCompiler(root string, scope semantic.CheckoutCompilerScope) map[string]string {
	if b == nil || b.Semantic == nil || root == "" || !scope.HandleRoots {
		return nil
	}
	return b.Semantic.WarmCheckoutCompiler(root, scope)
}

// goModuleManifestPath reports whether a repository-relative path names a file
// that decides a Go module's build list.
func goModuleManifestPath(p string) bool {
	p = strings.ReplaceAll(p, "\\", "/")
	switch path.Base(p) {
	case "go.mod", "go.sum", "go.work", "go.work.sum":
		return true
	}
	return p == "vendor/modules.txt" || strings.HasSuffix(p, "/vendor/modules.txt")
}

// chainClearsEnrichmentFloor reports whether every language this generation
// carries clears the admission floor in the census of the whole working-tree
// state: the parent chain's files (chain) with this generation's own files in
// place of theirs, plus the committed state's language totals (base) when the
// caller supplied them. The census applies the same exclusions the manager's does
// (low-value and fixture paths; user exclusion globs are not known here, so
// the census can only be larger than the manager's, never admit a language
// the generation does not carry). A generation that carries no language does
// not clear it: there is nothing to enrich.
//
// Only languages a provider serves are judged (enrichable; nil judges every
// language): the floor exists to decide whether a provider runs, and a
// language no provider serves (contract nodes, say) cannot be enriched
// whatever its count, so it must not veto the languages that can. base is
// called at most once, and only when the generation's own files and the
// chain leave a judged language below the floor; baseRead reports whether it
// was.
func chainClearsEnrichmentFloor(handle graph.Store, repoPrefix string, chain map[string]map[string]int, base func() map[string]int, floor int, enrichable func(string) bool) (clears, baseRead bool) {
	own := map[string]map[string]int{}
	for _, row := range graph.ReadRepoLanguageFileCounts(handle, []string{repoPrefix}) {
		if row.Language == "" || row.Count <= 0 {
			continue
		}
		if own[row.FilePath] == nil {
			own[row.FilePath] = map[string]int{}
		}
		own[row.FilePath][row.Language] += row.Count
	}
	totals := map[string]int{}
	present := map[string]bool{}
	add := func(file string, languages map[string]int, mine bool) {
		if semantic.IsLowValueForEnrichment(file, nil) || semantic.IsFixtureCensusPath(file) {
			return
		}
		for language, count := range languages {
			totals[language] += count
			if mine {
				present[language] = true
			}
		}
	}
	for file, languages := range own {
		add(file, languages, true)
	}
	for file, languages := range chain {
		if _, replaced := own[file]; !replaced {
			add(file, languages, false)
		}
	}
	for language := range present {
		if enrichable != nil && !enrichable(language) {
			delete(present, language)
		}
	}
	if len(present) == 0 {
		return false, false
	}
	below := func() bool {
		for language := range present {
			if totals[language] < floor {
				return true
			}
		}
		return false
	}
	if !below() {
		return true, false
	}
	if base == nil {
		return false, false
	}
	for language, count := range base() {
		totals[language] += count
	}
	return !below(), true
}

// enrichmentBaseCensus is the stage's committed-state census as a deferred
// read: the eager map when the caller supplied one, else the lazy reader,
// else nil (no base totals).
func enrichmentBaseCensus(ctx context.Context, stage *EnrichmentStage) func() (map[string]int, error) {
	switch {
	case stage.BaseCensus != nil:
		counts := stage.BaseCensus
		return func() (map[string]int, error) { return counts, nil }
	case stage.BaseCensusFunc != nil:
		read := stage.BaseCensusFunc
		return func() (map[string]int, error) { return read(ctx) }
	default:
		return nil
	}
}

// contextSeparation is what one run of the read-only-context separation did.
// It is the same answer whichever corpus the separation ran against, which is
// what lets the two modes share one policy: the in-memory mode empties the
// pass corpus before anything is written, the fallback empties the generation
// after the pass wrote it, and both produce this.
type contextSeparation struct {
	// applied is true once the separation has RUN, including when it decided
	// to withdraw nothing. It is what distinguishes "the in-memory mode
	// handled this build" from "no filter ever executed".
	applied bool
	// withheld is the graph-path set the generation carries nothing for.
	withheld map[string]struct{}
	// withheldPaths is withheld, sorted, for the report.
	withheldPaths []string
	// retainedPaths are the candidates whose re-derivation disagreed with the
	// layer below and therefore keep their payload and their claim.
	retainedPaths []string
	// nodes and edges count what left the corpus, edges net of the edges INTO
	// a withheld identity that were restored.
	nodes, edges int
}

// contextCorpus is what the separation needs from the corpus it empties. Both
// the in-memory pass corpus (*graph.Graph) and a generation handle
// (*store_sqlite.Store) satisfy it, which is the point: the policy below is
// written once and cannot drift between the two modes.
//
// The identity-keyed sidecars are optional capabilities rather than methods
// here, because the two corpora keep different ones. The in-memory corpus has
// no symbol FTS at all (the drain derives it from what survives), while the
// generation handle has one that must be cleaned explicitly.
type contextCorpus interface {
	AllNodes() []*graph.Node
	AllEdges() []*graph.Edge
	EvictFiles(filePaths []string) (nodesRemoved, edgesRemoved int)
	AddBatch(nodes []*graph.Node, edges []*graph.Edge)
	DeleteFileMetasByFiles(repoPrefix string, files []string) error
}

// withholdContextPayload empties the read-only half of one corpus: the closure
// files the pass only READ, whose re-derivation agrees with the layer below.
//
// # What may be withheld, and why that is sound
//
// A context file is withheld only when the generation's own re-derivation of
// it AGREES WITH THE LAYER BELOW, field for field, node for node and edge for
// edge. Under that precondition the composed view is unchanged: what the
// generation would have served at the path is exactly what the layer below
// serves once the path is unclaimed. Everything else keeps today's behaviour —
// a context file whose resolution genuinely moved stays claimed, payload and
// all, and is named in ContextRetainedPaths rather than quietly narrowed.
//
// The comparison is a conservative optimiser, never a correctness argument of
// its own: any disagreement it cannot rule out — a node only one side holds, an
// edge recorded at the path whose source does not live there, a content
// section whose body lives in a separate index — keeps the file. A build in
// which nothing compares equal reduces to the behaviour that shipped before
// this step existed.
//
// # The two corpora it runs against
//
// Against the in-memory pass corpus (the read-only-context mode, installed by
// runPass) nothing has been written yet, so the withheld half never reaches
// the store: no node rows, no edge rows, no files inventory, no symbol FTS, no
// clone or constant-value projection, no vectors. Against the generation
// handle (the fallback, when the pass could not take the in-memory route) the
// rows already written are withdrawn here. Clone links between proven
// read-only files can be omitted earlier, at materialization.
type contextSeparationPlan struct {
	empty             bool
	carriedNodes      []*graph.Node
	carried           *builderPathPayload
	contractPaths     map[string]struct{}
	withheld          map[string]struct{}
	withheldPaths     []string
	retainedPaths     []string
	withheldContracts []string
	declaredWithheld  bool
	// declaredDropped are the edges the pass derived for retained declared
	// paths. They leave before the unanchored identities are pruned, so what
	// they alone reached goes too; the layer below's are in carryAddEdges.
	declaredDropped []*graph.Edge
	carryReplaced   []*graph.Edge
	carryAddNodes   []*graph.Node
	carryAddEdges   []*graph.Edge
}

// prunesPathless reports whether declared context left identities behind that
// only its re-derivation reached.
func (sp *contextSeparationPlan) prunesPathless() bool {
	return sp.declaredWithheld || len(sp.declaredDropped) > 0
}

func (b *SparseGenerationBuilder) planContextSeparation(
	ctx context.Context,
	req BuildRequest,
	plan buildPlan,
	corpus contextCorpus,
	rederived map[string]struct{},
) (contextSeparationPlan, error) {
	if err := requireContextCorpus(corpus); err != nil {
		return contextSeparationPlan{}, err
	}
	if len(plan.context) == 0 {
		return contextSeparationPlan{empty: true}, nil
	}
	if err := ctx.Err(); err != nil {
		return contextSeparationPlan{}, err
	}
	contextPaths := make([]string, 0, len(plan.context))
	candidates := make(map[string]struct{}, len(plan.context))
	declaredPaths := make(map[string]struct{}, len(plan.declared))
	for _, rel := range plan.context {
		graphPath := builderGraphPath(req.RepoPrefix, rel)
		contextPaths = append(contextPaths, graphPath)
		candidates[graphPath] = struct{}{}
		if _, isDeclared := plan.declared[rel]; isDeclared {
			declaredPaths[graphPath] = struct{}{}
		}
	}
	// The change set, in graph-path spelling: indexed minus context, plus the
	// paths the change removed. The comparison needs it to tell a difference
	// the change caused from one the bounded corpus caused.
	changedPaths := make(map[string]struct{}, len(plan.indexed)-len(plan.context)+len(plan.deleted))
	for _, rel := range plan.indexed {
		graphPath := builderGraphPath(req.RepoPrefix, rel)
		if _, isContext := candidates[graphPath]; isContext {
			continue
		}
		changedPaths[graphPath] = struct{}{}
	}
	for _, rel := range plan.deleted {
		changedPaths[builderGraphPath(req.RepoPrefix, rel)] = struct{}{}
	}

	carriedNodes := corpus.AllNodes()
	carried := newBuilderPathPayload(carriedNodes, corpus.AllEdges(), candidates)
	carried.survivors = builderChangeSurvivors(carriedNodes, changedPaths)
	carried.rederived = rederived
	// Withhold a canonical only when declared context has a lower-layer
	// copy that survives the new masks. Otherwise keep its entire file.
	contractPaths := make(map[string]struct{})
	contractIDsAt := make(map[string][]string)
	for _, node := range carriedNodes {
		if node != nil && node.Kind == graph.KindContract {
			contractPaths[node.FilePath] = struct{}{}
			contractIDsAt[node.FilePath] = append(contractIDsAt[node.FilePath], node.ID)
		}
	}
	if len(carried.nodesByPath) == 0 && len(carried.edgesByPath) == 0 {
		return contextSeparationPlan{empty: true}, nil
	}
	if err := ctx.Err(); err != nil {
		return contextSeparationPlan{}, err
	}
	// Declared context is never compared, so neither its base nodes nor its
	// adjacency are read.
	comparedPaths := contextPaths
	if len(declaredPaths) > 0 {
		comparedPaths = make([]string, 0, len(contextPaths))
		for _, graphPath := range contextPaths {
			if _, isDeclared := declaredPaths[graphPath]; !isDeclared {
				comparedPaths = append(comparedPaths, graphPath)
			}
		}
	}
	var baseNodes map[string][]*graph.Node
	if len(comparedPaths) > 0 {
		baseNodes = req.Base.GetFileNodesByPaths(comparedPaths)
	}
	if err := ctx.Err(); err != nil {
		return contextSeparationPlan{}, err
	}
	adjacencyIDs := carried.sourceIDs(comparedPaths, baseNodes)
	baseEdges := req.Base.GetOutEdgesByNodeIDs(adjacencyIDs)
	if err := ctx.Err(); err != nil {
		return contextSeparationPlan{}, err
	}
	// The inbound half of the same question. A path's recorded adjacency is
	// not only what its symbols point at: an extractor that records incoming
	// data flow at the destination file puts the edge at THIS path with a
	// source that lives elsewhere. Reading only the outbound half left every
	// such path comparing a non-empty carried set against an empty base set,
	// so nothing was ever withdrawn on a corpus with cross-file value flow.
	baseInEdges := req.Base.GetInEdgesByNodeIDs(adjacencyIDs)
	if err := ctx.Err(); err != nil {
		return contextSeparationPlan{}, err
	}

	// The layer below's copy of every contract identity the pass placed at a
	// declared path: a canonical contract lands on whichever owner the pass
	// saw first, which on a bounded corpus need not be the owner a whole index
	// saw first.
	var baseContracts map[string]*graph.Node
	if len(declaredPaths) > 0 {
		var ids []string
		for graphPath := range declaredPaths {
			ids = append(ids, contractIDsAt[graphPath]...)
		}
		if len(ids) > 0 {
			sort.Strings(ids)
			baseContracts = req.Base.GetNodesByIDs(ids)
			if err := ctx.Err(); err != nil {
				return contextSeparationPlan{}, err
			}
		}
	}
	withheld := make(map[string]struct{}, len(contextPaths))
	var withheldPaths []string
	var retainedPaths []string
	var withheldContracts []string
	var declaredRetained []string
	declaredWithheld := false
	bindingMatches, err := b.matchingContextBindings(req, plan, corpus)
	if err != nil {
		return contextSeparationPlan{}, err
	}
	for _, graphPath := range contextPaths {
		if err := ctx.Err(); err != nil {
			return contextSeparationPlan{}, err
		}
		if !carried.holdsPath(graphPath) {
			// The pass produced nothing for the path at all — an admission the
			// walk refused (unsupported language, excluded, oversized). There is
			// no payload to withhold and no re-derivation to compare, so the
			// generation stays silent about it and PlannedNotCovered keeps
			// reporting the absence for what it is.
			continue
		}
		if _, isDeclared := declaredPaths[graphPath]; isDeclared && !carried.holdsContentBody(graphPath) &&
			builderBaseServesContracts(baseContracts, graphPath, contractIDsAt[graphPath], candidates, changedPaths) {
			// Declared context: read so the change set resolves, never
			// output. Its bytes are unchanged and no declaration it reads
			// changed shape (that would have made it a dependent), so the
			// layer below already serves its payload; its re-derivation here
			// ran against a corpus that omits what it resolves into and is
			// not evidence of anything.
			//
			// Its contract nodes go with it, explicitly: file eviction keeps
			// a canonical contract while another owner survives, and the
			// layer below holds each one at this same path (checked above),
			// so the unclaimed path keeps serving it.
			withheld[graphPath] = struct{}{}
			withheldPaths = append(withheldPaths, graphPath)
			withheldContracts = append(withheldContracts, contractIDsAt[graphPath]...)
			declaredWithheld = true
			continue
		} else if isDeclared {
			retainedPaths = append(retainedPaths, graphPath)
			declaredRetained = append(declaredRetained, graphPath)
			continue
		}
		if equal, compared := bindingMatches[graphPath]; compared && !equal {
			retainedPaths = append(retainedPaths, graphPath)
			continue
		}
		if _, hasContract := contractPaths[graphPath]; hasContract {
			retainedPaths = append(retainedPaths, graphPath)
			continue
		}
		if carried.matchesBase(graphPath, baseNodes[graphPath], baseEdges, baseInEdges, changedPaths) {
			withheld[graphPath] = struct{}{}
			withheldPaths = append(withheldPaths, graphPath)
			continue
		}
		retainedPaths = append(retainedPaths, graphPath)
	}
	sort.Strings(withheldPaths)
	sort.Strings(retainedPaths)
	carryReplaced, carryAddNodes, carryAddEdges := computeSemanticCarryOver(
		carried, retainedPaths, baseNodes, baseEdges, baseInEdges, changedPaths,
	)
	declaredDropped, declaredNodes, declaredEdges := carried.declaredRowsBelow(req.Base, declaredRetained)
	if err := ctx.Err(); err != nil {
		return contextSeparationPlan{}, err
	}
	carryAddNodes = append(carryAddNodes, declaredNodes...)
	carryAddEdges = append(carryAddEdges, declaredEdges...)
	return contextSeparationPlan{
		carriedNodes:      carriedNodes,
		carried:           carried,
		contractPaths:     contractPaths,
		withheld:          withheld,
		withheldPaths:     withheldPaths,
		retainedPaths:     retainedPaths,
		withheldContracts: withheldContracts,
		declaredWithheld:  declaredWithheld,
		declaredDropped:   declaredDropped,
		carryReplaced:     carryReplaced,
		carryAddNodes:     carryAddNodes,
		carryAddEdges:     carryAddEdges,
	}, nil
}

func (b *SparseGenerationBuilder) withholdContextPayload(
	ctx context.Context,
	req BuildRequest,
	plan buildPlan,
	corpus contextCorpus,
	rederived map[string]struct{},
) (contextSeparation, error) {
	sp, err := b.planContextSeparation(ctx, req, plan, corpus, rederived)
	if err != nil {
		return contextSeparation{}, err
	}
	out := contextSeparation{applied: true, retainedPaths: sp.retainedPaths}
	if sp.empty {
		return out, nil
	}
	// Apply provider changes after the pass's own incoming edges have survived
	// separation (in place on disk, restored in the in-memory graph).
	carry := func() error {
		return applySemanticCarryOver(ctx, corpus, sp.carryReplaced, sp.carryAddNodes, sp.carryAddEdges)
	}
	if len(sp.withheldPaths) == 0 && len(sp.declaredDropped) == 0 {
		if err := carry(); err != nil {
			return contextSeparation{}, err
		}
		return out, nil
	}

	var nodes, edges, kept int
	handle, onDisk := corpus.(*store_sqlite.WithdrawalSession)
	if onDisk {
		ids, remove, surviving, err := sp.carried.withdrawalKeys(ctx, sp.carriedNodes, sp.withheld, len(sp.contractPaths) > 0)
		if err != nil {
			return contextSeparation{}, err
		}
		remove = append(remove, sp.declaredDropped...)
		w := store_sqlite.PayloadWithdrawal{RepoPrefix: req.RepoPrefix, Files: sp.withheldPaths, NodeIDs: ids, Edges: remove}
		if err := handle.WithdrawPayload(ctx, &w); err != nil {
			return contextSeparation{}, err
		}
		nodes, edges, kept = len(ids), len(remove), surviving
	} else {
		// The eviction removes every edge touching a withheld node, including the
		// re-derived calls the CHANGED files make into one. Those belong to the
		// change set's own payload — the generation claims their file — so they are
		// captured first and restored after. Edges LEAVING a withheld node are not:
		// they are the context file's own adjacency, which the layer below serves
		// again the moment the path is unclaimed.
		restore := sp.carried.edgesIntoWithdrawn(sp.withheld)
		nodes, edges = corpus.EvictFiles(sp.withheldPaths)
		if len(sp.withheldContracts) > 0 {
			evicter := corpus.(graph.ContractNodeBatchEvicter) // required: requireContextCorpus
			sort.Strings(sp.withheldContracts)
			contractNodes, contractEdges := evicter.EvictContractNodesByIDs(sp.withheldContracts)
			nodes += contractNodes
			edges += contractEdges
		}
		// The eviction reaches the edges touching a withheld path's symbols. An
		// edge RECORDED at a withheld path between two identities that live
		// elsewhere (a synthesised stub pair, say) survives it; the layer below
		// holds its own copy at the unclaimed path, so the generation's is
		// dropped too. Compared paths never reach here with such an edge — the
		// comparison refuses them — so only declared context is affected.
		if stray := sp.carried.edgesRecordedAt(sp.withheld); len(stray) > 0 {
			remover := corpus.(interface{ RemoveEdgesExact([]*graph.Edge) int }) // required
			edges += remover.RemoveEdgesExact(stray)
		}
		if len(restore) > 0 {
			corpus.AddBatch(nil, restore)
			kept = len(restore)
			edges -= kept
		}
		if len(sp.declaredDropped) > 0 {
			remover := corpus.(interface{ RemoveEdgesExact([]*graph.Edge) int }) // required
			edges += remover.RemoveEdgesExact(sp.declaredDropped)
		}
	}
	var phantomIDs []string
	if sp.prunesPathless() {
		prunedNodes, prunedEdges, ids, err := pruneUnanchoredPathless(ctx, req.RepoPrefix, corpus, sp.withheld)
		if err != nil {
			return contextSeparation{}, err
		}
		nodes += prunedNodes
		edges += prunedEdges
		phantomIDs = ids
	}
	if !onDisk {
		if err := corpus.DeleteFileMetasByFiles(req.RepoPrefix, sp.withheldPaths); err != nil {
			return contextSeparation{}, fmt.Errorf("indexer: withhold generation file inventory: %w", err)
		}
		// Constant values are keyed by file and survive a node eviction, so they
		// are removed by path.
		constants := corpus.(interface {
			DeleteConstantValuesByFiles(repoPrefix string, files []string) error
		}) // required: requireContextCorpus
		if err := constants.DeleteConstantValuesByFiles(req.RepoPrefix, sp.withheldPaths); err != nil {
			return contextSeparation{}, fmt.Errorf("indexer: withhold generation constant values: %w", err)
		}
		if bindings, ok := corpus.(graph.SemanticBindingTypeWriter); ok {
			if err := bindings.DeleteSemanticBindingTypesByFiles(req.RepoPrefix, sp.withheldPaths); err != nil {
				return contextSeparation{}, fmt.Errorf("indexer: withhold generation semantic bindings: %w", err)
			}
		}
		if err := purgeIdentitySidecars(corpus, append(sp.carried.nodeIDsAt(sp.withheld), phantomIDs...)); err != nil {
			return contextSeparation{}, err
		}
	}
	if err := carry(); err != nil {
		return contextSeparation{}, err
	}
	out.withheld = sp.withheld
	out.withheldPaths = sp.withheldPaths
	out.nodes = nodes
	out.edges = edges
	b.Logger.Debug("indexer: withheld read-only context payload",
		zap.String("repo", req.RepoPrefix),
		zap.Int("context_files", len(plan.context)),
		zap.Int("withheld_files", len(sp.withheldPaths)),
		zap.Int("retained_files", len(out.retainedPaths)),
		zap.Int("withheld_nodes", nodes),
		zap.Int("preserved_edges", kept))
	return out, nil
}

// declaredRowsBelow is what the declared paths the generation keeps take over
// from the layer below: everything but their contracts.
//
// Such a path is kept for a contract the layer below does not serve at it. The
// rest of its payload is no more evidence than a withheld path's is: the pass
// read the file without the files it resolves into, so its imports of them
// came out external or unresolved. Its bytes are unchanged, so the edges the
// layer below records at it replace the pass's. A path the layer below does
// not hold keeps the pass's.
func (p *builderPathPayload) declaredRowsBelow(
	base LayerBase, retained []string,
) (dropped []*graph.Edge, nodes []*graph.Node, edges []*graph.Edge) {
	if len(retained) == 0 {
		return nil, nil, nil
	}
	baseNodes := base.GetFileNodesByPaths(retained)
	ids := p.sourceIDs(retained, baseNodes)
	baseOutEdges, baseInEdges := base.GetOutEdgesByNodeIDs(ids), base.GetInEdgesByNodeIDs(ids)
	for _, graphPath := range retained {
		if len(baseNodes[graphPath]) == 0 {
			continue
		}
		for _, edge := range p.edgesByPath[graphPath] {
			// baseEdgesAt sees only edges that touch the path's own symbols.
			local := p.nodeIDs[edge.From] == graphPath || p.nodeIDs[edge.To] == graphPath
			if local && !builderContractOwnerEdge(edge) {
				dropped = append(dropped, edge)
			}
		}
		for _, below := range p.baseEdgesAt(graphPath, baseNodes[graphPath], baseOutEdges, baseInEdges) {
			if !builderContractOwnerEdge(below) {
				row := *below
				edges = append(edges, &row)
			}
		}
		below := make(map[string]*graph.Node, len(baseNodes[graphPath]))
		for _, node := range baseNodes[graphPath] {
			if node != nil && node.Kind != graph.KindContract {
				below[node.ID] = node
			}
		}
		nodes = append(nodes, p.withMetaBelow(graphPath, below)...)
	}
	return dropped, nodes, edges
}

// builderContractOwnerEdge reports an edge that ties a symbol to a contract.
func builderContractOwnerEdge(edge *graph.Edge) bool {
	switch edge.Kind {
	case graph.EdgeProvides, graph.EdgeConsumes, graph.EdgeHandlesRoute:
		return true
	}
	return false
}

// withMetaBelow is the path's carried rows that below has too, with the
// metadata there laid over theirs. What only the carried row has stays, the
// clone transport keys the layer below's store strips included.
func (p *builderPathPayload) withMetaBelow(graphPath string, below map[string]*graph.Node) []*graph.Node {
	var rows []*graph.Node
	for _, node := range p.nodesByPath[graphPath] {
		from := below[node.ID]
		if from == nil {
			continue
		}
		row := *node
		row.Meta = make(map[string]any, len(node.Meta)+len(from.Meta))
		maps.Copy(row.Meta, node.Meta)
		maps.Copy(row.Meta, from.Meta)
		rows = append(rows, &row)
	}
	return rows
}

// computeSemanticCarryOver computes provider carry-over replacements,
// annotated nodes, and restored edges for every retained context path.
func computeSemanticCarryOver(
	carried *builderPathPayload, retained []string,
	baseNodes map[string][]*graph.Node, baseOutEdges, baseInEdges map[string][]*graph.Edge,
	changed map[string]struct{},
) (replaced []*graph.Edge, nodes []*graph.Node, edges []*graph.Edge) {
	var added []*graph.Edge
	var annotated []*graph.Node
	for _, graphPath := range retained {
		below, compared := baseNodes[graphPath]
		if !compared {
			continue
		}
		r, a, n := carried.semanticCarryOver(graphPath, below, baseOutEdges, baseInEdges, changed)
		replaced = append(replaced, r...)
		added = append(added, a...)
		annotated = append(annotated, n...)
	}
	if len(replaced) == 0 && len(added) == 0 && len(annotated) == 0 {
		return nil, nil, nil
	}

	// A provider annotates a node in place; the generation's own row keeps its
	// reader-dependent fields (its root) and takes the layer below's metadata.
	nodes = make([]*graph.Node, 0, len(annotated))
	byID := make(map[string]*graph.Node, len(annotated))
	for _, below := range annotated {
		byID[below.ID] = below
	}
	for _, graphPath := range retained {
		nodes = append(nodes, carried.withMetaBelow(graphPath, byID)...)
	}
	edges = make([]*graph.Edge, 0, len(added))
	for _, below := range added {
		row := *below
		edges = append(edges, &row)
	}
	return replaced, nodes, edges
}

func applySemanticCarryOver(
	ctx context.Context,
	corpus contextCorpus,
	replaced []*graph.Edge,
	nodes []*graph.Node,
	edges []*graph.Edge,
) error {
	if len(replaced) == 0 && len(nodes) == 0 && len(edges) == 0 {
		return nil
	}
	if handle, ok := corpus.(*store_sqlite.WithdrawalSession); ok {
		return handle.WithdrawPayload(ctx, &store_sqlite.PayloadWithdrawal{Edges: replaced, AddNodes: nodes, AddEdges: edges})
	}
	if len(replaced) > 0 {
		remover, ok := corpus.(interface{ RemoveEdgesExact([]*graph.Edge) int })
		if !ok {
			return fmt.Errorf("indexer: context corpus %T cannot replace an edge", corpus)
		}
		remover.RemoveEdgesExact(replaced)
	}
	corpus.AddBatch(nodes, edges)
	return nil
}

// carrySemanticIntoRetained applies semanticCarryOver to every retained
// context path the comparison read the layer below for, writing the result
// into the corpus the generation is built from.
func carrySemanticIntoRetained(
	ctx context.Context,
	corpus contextCorpus, carried *builderPathPayload, retained []string,
	baseNodes map[string][]*graph.Node, baseOutEdges, baseInEdges map[string][]*graph.Edge,
	changed map[string]struct{},
) error {
	replaced, nodes, edges := computeSemanticCarryOver(carried, retained, baseNodes, baseOutEdges, baseInEdges, changed)
	return applySemanticCarryOver(ctx, corpus, replaced, nodes, edges)
}

// record folds one separation into the build report and the plan the mask
// derivation reads. Both modes go through it, so the report says the same
// thing whichever ran.
func (s contextSeparation) record(plan *buildPlan, report *BuildReport) {
	if !s.applied {
		return
	}
	plan.withdrawn = s.withheld
	report.ContextPaths = s.withheldPaths
	report.ContextMasks = len(s.withheldPaths)
	report.ContextRetainedPaths = s.retainedPaths
	report.ContextWithdrawnNodes = s.nodes
	report.ContextWithdrawnEdges += s.edges
}

// separateContextPayload is the fallback mode: the pass wrote its whole file
// set into the generation, and this withdraws the read-only half afterwards.
//
// It runs when the pass could not take the in-memory route — an oversized
// closure, a refused shadow admission, a store that does not offer the bulk
// path — so the sparse build never depends on the optimisation being available
// and degrades to exactly the behaviour that shipped before it existed.
func (b *SparseGenerationBuilder) separateContextPayload(
	ctx context.Context,
	req BuildRequest,
	plan buildPlan,
	handle *store_sqlite.Store,
	rederived map[string]struct{},
) (contextSeparation, error) {
	return b.separateAndPrune(ctx, req, plan, handle, rederived)
}

// separateAndPrune is the one post-pass step both routes take: the in-memory
// corpus filter before the drain, and the withdrawal from the generation
// handle after it. Withholding the context and pruning the redundant pathless
// identities are decided here, on the corpus either route holds, so the two
// routes carry the same generation by construction.
func (b *SparseGenerationBuilder) separateAndPrune(
	ctx context.Context,
	req BuildRequest,
	plan buildPlan,
	corpus contextCorpus,
	rederived map[string]struct{},
) (contextSeparation, error) {
	if handle, ok := corpus.(*store_sqlite.Store); ok {
		// A single session covers file, provider and both pathless phases.
		// declareProducers settles the syntax row only after masks succeed.
		run := handle.NewWithdrawalSession(string(graphview.CapSyntaxGraph))
		run.AfterCommit = b.withdrawalCommitted
		corpus = run
	}
	separation, err := b.withholdContextPayload(ctx, req, plan, corpus, rederived)
	if err != nil {
		return contextSeparation{}, err
	}
	_, _, pruned, err := pruneRedundantPathless(ctx, corpus, req.Base)
	if err != nil {
		return contextSeparation{}, err
	}
	if _, onDisk := corpus.(*store_sqlite.WithdrawalSession); !onDisk {
		if err := purgeIdentitySidecars(corpus, pruned); err != nil {
			return contextSeparation{}, err
		}
	}
	return separation, nil
}

// builderPathPayload is the generation's own payload, grouped by the candidate
// context paths and nothing else. It is built from the one whole-generation
// read the mask derivation already performs, so the separation costs no extra
// query against a sparse generation.
type builderPathPayload struct {
	nodesByPath map[string][]*graph.Node
	edgesByPath map[string][]*graph.Edge
	nodeIDs     map[string]string
	// foreignSource marks a candidate path whose recorded adjacency reaches
	// past what a path-keyed comparison can see: an edge recorded at the path
	// with NEITHER endpoint among the path's own symbols (an aggregated
	// resolver stub bound to a synthesised lane), or an edge out of one of the
	// path's symbols recorded in another file. Either way the comparison below
	// cannot see the whole picture, so the path is never withdrawn.
	//
	// An edge recorded at the path that merely ENTERS one of its symbols from
	// somewhere else is NOT foreign: it is the file's own recorded adjacency
	// on the inbound side, which the comparison reads from the layer below
	// with GetInEdgesByNodeIDs exactly as it reads the outbound side with
	// GetOutEdgesByNodeIDs. Treating it as foreign is what made the
	// withdrawal inert on any corpus whose extractor records incoming data
	// flow at the destination file — on the sustained-workload corpus shape
	// that is every file, so a ten-file commit wrote its whole 200-file
	// resolve closure.
	foreignSource map[string]struct{}
	// contentBody marks a candidate path with a content section at it. Content
	// bodies live in a separate index keyed by the file, which this withdrawal
	// does not reach, so such a path keeps its claim.
	contentBody map[string]struct{}
	edges       []*graph.Edge
	// survivors are the identities the generation still holds in a changed
	// path, with the generation's row for each. A provider edge below that
	// reaches one of them is still about a symbol this tree has; see
	// builderSemanticEdgeBelow.
	survivors map[string]*graph.Node
	// rederived are the languages a semantic provider of this build already
	// ran over before the separation (providerRederivedLanguages). See
	// providerBelowApplies.
	rederived map[string]struct{}
}

// providerRederivedLanguages lists the languages a semantic provider of this
// build ran over before the context separation: the working-copy enrichment's
// languages, and Go when the committed tree's type checker loaded anything,
// even if it was cut short.
func providerRederivedLanguages(report *BuildReport) map[string]struct{} {
	out := make(map[string]struct{}, len(report.Enrichment.Ran)+1)
	for _, language := range report.Enrichment.Ran {
		out[language] = struct{}{}
	}
	if typecheck := report.CommittedTypecheck; (typecheck.Ran && !typecheck.NothingToCheck) || typecheck.Preempted || typecheck.Compiler != nil {
		out["go"] = struct{}{}
	}
	return out
}

// providerBelowApplies reports whether what a semantic provider recorded in
// the layer below may stand in for this generation's re-derivation of one
// path: only when no provider of this build ran over the path's language.
//
// When one did, its answer is the current one, including where it bound a
// call differently: an unchanged caller of a function whose return type the
// change edited binds to a method of the new type, and the provider edge
// below still names the old type's method, which survives the change. The
// path then compares and carries exactly as it did before provider edges
// below were considered.
func (p *builderPathPayload) providerBelowApplies(graphPath string, baseNodes []*graph.Node) bool {
	if len(p.rederived) == 0 {
		return true
	}
	for _, node := range p.nodesByPath[graphPath] {
		if _, ran := p.rederived[node.Language]; ran {
			return false
		}
	}
	for _, node := range baseNodes {
		if node == nil {
			continue
		}
		if _, ran := p.rederived[node.Language]; ran {
			return false
		}
	}
	return true
}

func newBuilderPathPayload(
	nodes []*graph.Node, edges []*graph.Edge, candidates map[string]struct{},
) *builderPathPayload {
	p := &builderPathPayload{
		nodesByPath:   make(map[string][]*graph.Node),
		edgesByPath:   make(map[string][]*graph.Edge),
		nodeIDs:       make(map[string]string),
		foreignSource: make(map[string]struct{}),
		contentBody:   make(map[string]struct{}),
		edges:         edges,
	}
	for _, node := range nodes {
		if node == nil || node.ID == "" {
			continue
		}
		if _, candidate := candidates[node.FilePath]; !candidate {
			continue
		}
		p.nodesByPath[node.FilePath] = append(p.nodesByPath[node.FilePath], node)
		p.nodeIDs[node.ID] = node.FilePath
		if graph.IsContentNode(node) {
			p.contentBody[node.FilePath] = struct{}{}
		}
	}
	for _, edge := range edges {
		if edge == nil {
			continue
		}
		// An edge LEAVING a candidate's symbol but recorded somewhere else is
		// adjacency the path-keyed comparison below cannot see, and the
		// withdrawal would drop it without the layer below having a copy that
		// shows through — the file it was recorded in may itself be claimed.
		if sourcePath, known := p.nodeIDs[edge.From]; known && sourcePath != edge.FilePath {
			p.foreignSource[sourcePath] = struct{}{}
		}
		if _, candidate := candidates[edge.FilePath]; !candidate {
			continue
		}
		p.edgesByPath[edge.FilePath] = append(p.edgesByPath[edge.FilePath], edge)
		if p.nodeIDs[edge.From] != edge.FilePath && p.nodeIDs[edge.To] != edge.FilePath {
			p.foreignSource[edge.FilePath] = struct{}{}
		}
	}
	return p
}

// holdsPath reports whether the generation carries any payload at a candidate.
func (p *builderPathPayload) holdsPath(graphPath string) bool {
	return len(p.nodesByPath[graphPath]) > 0 || len(p.edgesByPath[graphPath]) > 0
}

// sourceIDs is the identity set whose base adjacency the comparison needs: the
// symbols the generation re-derived at a candidate path, plus the ones the
// layer below still has there, so a symbol only one side holds is compared
// rather than skipped.
func (p *builderPathPayload) sourceIDs(paths []string, baseNodes map[string][]*graph.Node) []string {
	seen := make(map[string]struct{}, len(p.nodeIDs))
	ids := make([]string, 0, len(p.nodeIDs))
	add := func(id string) {
		if id == "" {
			return
		}
		if _, duplicate := seen[id]; duplicate {
			return
		}
		seen[id] = struct{}{}
		ids = append(ids, id)
	}
	for _, graphPath := range paths {
		for _, node := range p.nodesByPath[graphPath] {
			add(node.ID)
		}
		for _, node := range baseNodes[graphPath] {
			if node != nil {
				add(node.ID)
			}
		}
	}
	sort.Strings(ids)
	return ids
}

// baseEdgesAt is the adjacency the layer below records at one candidate path:
// every edge recorded there that leaves or enters one of the path's symbols,
// on either side.
//
// Both DIRECTIONS are read, because "recorded at this path" is not the same
// question as "leaves one of this path's symbols". An incoming value-flow edge
// — a constant, a variable or a function in another file flowing into a
// function declared here — is recorded at THIS file with a source that lives
// in the other one, and reading only the outbound half made every such path
// compare a full carried set against an empty base set. An edge whose two
// endpoints both live here appears in both reads, so the inbound half skips
// what the outbound half already counted.
func (p *builderPathPayload) baseEdgesAt(
	graphPath string, baseNodes []*graph.Node,
	baseOutEdges, baseInEdges map[string][]*graph.Edge,
) []*graph.Edge {
	carriedNodes := p.nodesByPath[graphPath]
	local := make(map[string]struct{}, len(carriedNodes)+len(baseNodes))
	for _, node := range carriedNodes {
		local[node.ID] = struct{}{}
	}
	for _, node := range baseNodes {
		if node != nil {
			local[node.ID] = struct{}{}
		}
	}
	var out []*graph.Edge
	for id := range local {
		for _, edge := range baseOutEdges[id] {
			if edge != nil && edge.FilePath == graphPath {
				out = append(out, edge)
			}
		}
	}
	for id := range local {
		for _, edge := range baseInEdges[id] {
			if edge == nil || edge.FilePath != graphPath {
				continue
			}
			if _, counted := local[edge.From]; counted {
				continue // already taken by the outbound half
			}
			out = append(out, edge)
		}
	}
	return out
}

// semanticCarryOver is what a RETAINED context path takes over from the layer
// below: the work of a semantic provider there that does not touch the change.
//
// A retained path keeps its claim because its re-derivation disagrees with
// below — typically because it uses a symbol the change reshaped. Its payload
// is then the pass's AST-tier re-derivation alone, and before this every
// provider edge recorded at the path was hidden behind it: the file's calls to
// everything else lost their compiler-grade answer because one call reached
// into the change. Its bytes did not change, so what a provider said there
// about relations wholly outside the change still holds.
//
// For each such base edge the carried AST spelling of the same relation (see
// builderEdgeEquivalentBelow) is replaced by it, and one the pass did not
// derive at all is added unless the current source binds the same site to
// another target (builderReboundSites). Neither endpoint is an identity the change removed
// (builderSemanticEdgeBelow). Provider annotations on the path's nodes are
// copied the same way, onto a node that is otherwise the same row. A path
// whose language a provider of this build already ran over takes nothing
// (providerBelowApplies).
func (p *builderPathPayload) semanticCarryOver(
	graphPath string, baseNodes []*graph.Node,
	baseOutEdges, baseInEdges map[string][]*graph.Edge,
	changed map[string]struct{},
) (replaced, added []*graph.Edge, annotated []*graph.Node) {
	if !p.providerBelowApplies(graphPath, baseNodes) {
		return nil, nil, nil
	}
	carriedEdges := p.edgesByPath[graphPath]
	taken := make([]bool, len(carriedEdges))
	candidates := builderEdgeCandidates{edges: carriedEdges, taken: taken}
	baseAtPath := p.baseEdgesAt(graphPath, baseNodes, baseOutEdges, baseInEdges)
	var rebound *builderReboundSites // built on the first provider edge the pass did not derive
	for _, below := range baseAtPath {
		if !builderSemanticEdgeBelow(below, changed, p.survivors) {
			continue
		}
		found := false
		for i, edge := range candidates.forEdge(below) {
			if builderEdgeEquivalent(edge, below) {
				taken[i], found = true, true
				break
			}
			if builderEdgeEquivalentBelow(edge, below, changed, p.survivors) {
				taken[i], found = true, true
				replaced = append(replaced, edge)
				added = append(added, below)
				break
			}
		}
		if found {
			continue
		}
		if rebound == nil {
			rebound = newBuilderReboundSites(carriedEdges, baseAtPath)
		}
		if !rebound.contradicts(below) {
			added = append(added, below)
			if idx, ok := rebound.singleUnstampedGuess(below, taken); ok {
				taken[idx] = true
				replaced = append(replaced, carriedEdges[idx])
			}
		}
	}
	baseByID := make(map[string]*graph.Node, len(baseNodes))
	for _, node := range baseNodes {
		if node != nil {
			baseByID[node.ID] = node
		}
	}
	for _, node := range p.nodesByPath[graphPath] {
		below := baseByID[node.ID]
		if below == nil || builderNodeEquivalent(node, below) || !builderNodeEquivalentBelow(node, below) {
			continue
		}
		annotated = append(annotated, below)
	}
	return replaced, added, annotated
}

// builderCallSite is what an edge says about the call it records: its source,
// kind, file, line and the bare name it calls. Edges carry no column, so two
// calls of one name on one line share a site.
type builderCallSite struct {
	from, filePath, name string
	kind                 graph.EdgeKind
	line                 int
}

func builderCallSiteOf(edge *graph.Edge) builderCallSite {
	return builderCallSite{from: edge.From, filePath: edge.FilePath, name: builderSymbolName(edge.To), kind: edge.Kind, line: edge.Line}
}

// builderRelation is one edge's relation: its site and the target it binds.
type builderRelation struct {
	site builderCallSite
	to   string
}

// builderReboundSites indexes, per call site, the bindings the pass moved: the
// targets it binds there that the layer below did not (rebound), and the
// targets the layer below bound there that the pass no longer derives
// (displaced).
//
// A provider edge the pass did not derive is otherwise carried, because a
// provider resolves what the AST cannot. But when the change moves a binding
// the AST can see — a barrel re-exporting run from b.ts instead of a.ts, both
// still declared — the pass binds the call to b.ts::run, and the provider's
// edge to a.ts::run describes the layer below. Carrying it would make the call
// reach both.
type builderReboundSites struct {
	rebound           map[builderCallSite]map[string]struct{}
	displaced         map[builderCallSite]map[string]struct{}
	displacedSemantic map[builderCallSite]map[string]struct{}
	unstampedGuess    map[builderCallSite][]int
}

// newBuilderReboundSites indexes carried (the pass's edges at the path) against
// below (the layer below's). A rebinding is a carried edge to a resolved target
// whose relation below does not hold. Name-only matches, speculative edges,
// unstamped Go platform picks and unresolved targets are left out; they are not
// evidence against what a provider said. A binding the layer below already held
// beside a provider's edge is not rebound: the two co-existed there, and the
// provider's edge still holds.
func newBuilderReboundSites(carried, below []*graph.Edge) *builderReboundSites {
	sites := &builderReboundSites{
		rebound:           map[builderCallSite]map[string]struct{}{},
		displaced:         map[builderCallSite]map[string]struct{}{},
		displacedSemantic: map[builderCallSite]map[string]struct{}{},
		unstampedGuess:    map[builderCallSite][]int{},
	}
	held := make(map[builderRelation]bool, len(below))
	for _, edge := range below {
		if edge == nil {
			continue
		}
		rel := builderRelation{builderCallSiteOf(edge), edge.To}
		if edge.Meta != nil {
			if source, _ := edge.Meta["semantic_source"].(string); source != "" {
				held[rel] = true
				continue
			}
		}
		if _, ok := held[rel]; !ok {
			held[rel] = false
		}
	}
	derived := make(map[builderRelation]struct{}, len(carried))
	for i, edge := range carried {
		if edge == nil {
			continue
		}
		site := builderCallSiteOf(edge)
		relation := builderRelation{site, edge.To}
		derived[relation] = struct{}{}
		if graph.IsUnresolvedTarget(edge.To) || edge.Origin == graph.OriginTextMatched || edge.Origin == graph.OriginSpeculative {
			continue
		}
		if edge.Origin == "" && strings.HasSuffix(edge.FilePath, ".go") {
			if _, ok := held[relation]; !ok {
				sites.unstampedGuess[site] = append(sites.unstampedGuess[site], i)
			}
			continue
		}
		if _, ok := held[relation]; !ok {
			builderAddSiteTarget(sites.rebound, relation)
		}
	}
	for relation, isSemantic := range held {
		if _, ok := derived[relation]; !ok {
			builderAddSiteTarget(sites.displaced, relation)
			if isSemantic {
				builderAddSiteTarget(sites.displacedSemantic, relation)
			}
		}
	}
	return sites
}

// singleUnstampedGuess returns the index of a lone unheld unstamped guess
// (e.g. a pick among platform-specific Go functions) at below's call site when
// below is the sole displaced semantic binding there, so restoring the
// provider's edge replaces that guess instead of leaving both targets behind.
func (s *builderReboundSites) singleUnstampedGuess(below *graph.Edge, taken []bool) (int, bool) {
	site := builderCallSiteOf(below)
	if len(s.displacedSemantic[site]) != 1 {
		return 0, false
	}
	guesses := s.unstampedGuess[site]
	if len(guesses) != 1 || taken[guesses[0]] {
		return 0, false
	}
	return guesses[0], true
}

func builderAddSiteTarget(index map[builderCallSite]map[string]struct{}, relation builderRelation) {
	targets := index[relation.site]
	if targets == nil {
		targets = map[string]struct{}{}
		index[relation.site] = targets
	}
	targets[relation.to] = struct{}{}
}

// contradicts reports whether the pass rebound the call a provider's edge
// below records. It does when the pass binds the edge's site to another
// target and every binding below that the pass no longer derives there is
// accounted for by a rebinding. When more bindings were displaced than
// rebound, a same-name call on the line kept its binding, and nothing tells
// which one moved: `factory().run(); current.run()`, with current.run rebound,
// would otherwise drop the provider's binding of factory().run. Such an
// ambiguous edge is kept.
func (s *builderReboundSites) contradicts(below *graph.Edge) bool {
	site := builderCallSiteOf(below)
	rebound := s.rebound[site]
	return len(rebound) > 0 && len(s.displaced[site]) <= len(rebound)
}

// builderSymbolName is the bare name an identity ends in: run for
// "repo/a.ts::run", Run for "repo/types.go::First.Run".
func builderSymbolName(id string) string {
	if _, symbol, found := strings.Cut(id, "::"); found {
		id = symbol
	}
	if dot := strings.LastIndexByte(id, '.'); dot >= 0 {
		id = id[dot+1:]
	}
	return id
}

// matchesBase reports whether the generation's re-derivation of one candidate
// path agrees with the layer below completely enough for the path to be served
// from below instead.
func (p *builderPathPayload) matchesBase(
	graphPath string, baseNodes []*graph.Node,
	baseOutEdges, baseInEdges map[string][]*graph.Edge,
	changed map[string]struct{},
) bool {
	if _, foreign := p.foreignSource[graphPath]; foreign {
		return false
	}
	if _, content := p.contentBody[graphPath]; content {
		return false
	}
	carriedNodes := p.nodesByPath[graphPath]
	if len(carriedNodes) != len(baseNodes) {
		return false
	}
	baseByID := make(map[string]*graph.Node, len(baseNodes))
	for _, node := range baseNodes {
		if node == nil || node.ID == "" {
			return false
		}
		baseByID[node.ID] = node
	}
	// What a provider recorded below counts only where no provider of this
	// build ran over the path's language (providerBelowApplies).
	providerBelow := p.providerBelowApplies(graphPath, baseNodes)
	for _, node := range carriedNodes {
		below := baseByID[node.ID]
		if !builderNodeEquivalent(node, below) && (!providerBelow || !builderNodeEquivalentBelow(node, below)) {
			return false
		}
	}
	// Compare the adjacency the path RECORDS, from both sides, keyed the same
	// way: every edge the generation wrote at the path against every edge the
	// base recorded there that touches one of the path's symbols (baseEdgesAt).
	carriedEdges := p.edgesByPath[graphPath]
	baseAtPath := p.baseEdgesAt(graphPath, baseNodes, baseOutEdges, baseInEdges)
	matched := make([]bool, len(baseAtPath))
	candidates := builderEdgeCandidates{edges: baseAtPath, taken: matched}
	var leftover []*graph.Edge
	for _, edge := range carriedEdges {
		found := false
		for i, candidate := range candidates.forEdge(edge) {
			if !builderEdgeEquivalent(edge, candidate) {
				continue
			}
			matched[i], found = true, true
			break
		}
		if !found {
			leftover = append(leftover, edge)
		}
	}
	// Second pass: an edge a semantic provider confirmed in the layer below.
	// See builderEdgeEquivalentBelow.
	if providerBelow {
		remaining := leftover[:0]
		for _, edge := range leftover {
			found := false
			for i, candidate := range candidates.forEdge(edge) {
				if !builderEdgeEquivalentBelow(edge, candidate, changed, p.survivors) {
					continue
				}
				matched[i], found = true, true
				break
			}
			if !found {
				remaining = append(remaining, edge)
			}
		}
		leftover = remaining
	}
	// Third pass over what is left: one import statement, two spellings of
	// the same fact. The representative may have a different To, so this
	// pass cannot use the exact/provider index.
	for _, edge := range leftover {
		if edge.Kind != graph.EdgeImports {
			return false
		}
		found := false
		for i, candidate := range baseAtPath {
			if matched[i] || !builderSameImportRelation(edge, candidate, changed) {
				continue
			}
			matched[i], found = true, true
			break
		}
		if !found {
			return false
		}
	}
	// Every carried edge is matched. What is left of the layer below may only
	// be edges a semantic provider added there, which a re-derivation cannot
	// produce, and none of them may reach into the change.
	for i, candidate := range baseAtPath {
		if !matched[i] && (!providerBelow || !builderSemanticEdgeBelow(candidate, changed, p.survivors)) {
			return false
		}
	}
	return true
}

// builderSameImportRelation reports whether two import edges from the same
// statement name the same package through different files of it.
//
// An import edge runs from the importing file to ONE file of the imported
// package, and WHICH file is an artefact of the corpus the resolver saw: a
// whole index of the tree and a bounded generation pass over a subset of it
// pick different representatives of the same multi-file package, from the same
// import statement, for a file neither of them changed. The two edges state
// the same relation — "this file imports that package" — so a path whose only
// disagreement with the layer below is of this shape is still served correctly
// from below, and the pass has no better claim to its representative than the
// whole index had to its own.
//
// The equivalence is deliberately narrow. Both edges must be import edges from
// the same source, at the same line, with the same metadata, and both targets
// must be files in the SAME directory — the package the statement names. And
// neither target may be a path the change set touches: a representative that
// moved because the change added or removed a file of that package is a real
// difference, and the layer below may be naming a file the target tree no
// longer holds.
func builderSameImportRelation(carried, base *graph.Edge, changed map[string]struct{}) bool {
	if carried == nil || base == nil {
		return false
	}
	if carried.Kind != graph.EdgeImports || base.Kind != graph.EdgeImports || carried.From != base.From || carried.Line != base.Line {
		return false
	}
	if carried.To == base.To || carried.To == "" || base.To == "" {
		return false
	}
	if _, touched := changed[carried.To]; touched {
		return false
	}
	if _, touched := changed[base.To]; touched {
		return false
	}
	if path.Dir(carried.To) != path.Dir(base.To) {
		return false
	}
	left, right := *carried, *base
	left.To, right.To = "", ""
	return reflect.DeepEqual(left, right)
}

// edgesIntoWithdrawn returns the edges the eviction will remove that the
// generation must keep: the ones RECORDED AT A FILE THE GENERATION STILL
// CLAIMS. The generation's claim over a file is a claim over the whole of
// that file's recorded adjacency, so an edge the eviction happens to reach
// through a withdrawn identity must come back — otherwise the claimed file's
// payload is short an edge the layer below can no longer show through.
//
// The rule is stated on the recording file rather than on the source identity
// because that is what ownership is keyed by. An edge recorded AT a withdrawn
// path is that path's own entry and stays gone: the layer below serves it
// again the moment the path is unclaimed. That includes every edge leaving a
// withdrawn identity — a path whose symbol has an out-edge recorded in
// another file is marked foreignSource and is never withdrawn in the first
// place, so "recorded at a withdrawn path" and "leaves a withdrawn identity"
// name the same edges here.
func (p *builderPathPayload) edgesIntoWithdrawn(withdrawn map[string]struct{}) []*graph.Edge {
	isWithdrawn := func(id string) bool {
		graphPath, known := p.nodeIDs[id]
		if !known {
			return false
		}
		_, gone := withdrawn[graphPath]
		return gone
	}
	var out []*graph.Edge
	for _, edge := range p.edges {
		if edge == nil || (!isWithdrawn(edge.To) && !isWithdrawn(edge.From)) {
			continue // the eviction does not reach it
		}
		if _, gone := withdrawn[edge.FilePath]; gone {
			continue // the withdrawn path's own adjacency
		}
		out = append(out, edge)
	}
	return out
}

// withdrawalKeys reduces file eviction + exact contract eviction + removal
// by recording file + restoration to their net effect. Every node at these
// paths goes (including base-backed declared contracts). Edges recorded
// elsewhere touching those nodes would be restored verbatim; leaving them
// in place also handles arbitrary fan-in without a second write frontier.
// Only off-file orphans lose the rest of their incident adjacency.
func (p *builderPathPayload) withdrawalKeys(ctx context.Context, nodes []*graph.Node, paths map[string]struct{}, hasContracts bool) ([]string, []*graph.Edge, int, error) {
	var orphans map[string]*graph.Node
	if hasContracts {
		orphans = graph.OffFileContractOrphans(nodes, p.edges, paths)
	}
	ids := make([]string, 0, len(p.nodeIDs)+len(orphans))
	for _, node := range nodes {
		if _, gone := paths[node.FilePath]; gone || orphans[node.ID] != nil {
			ids = append(ids, node.ID)
		}
	}
	var remove []*graph.Edge
	kept := 0
	for i, e := range p.edges {
		if i%1024 == 0 {
			if err := ctx.Err(); err != nil {
				return nil, nil, 0, err
			}
		}
		if _, gone := paths[e.FilePath]; gone {
			remove = append(remove, e)
			continue
		}
		_, from := paths[p.nodeIDs[e.From]]
		_, to := paths[p.nodeIDs[e.To]]
		if from || to {
			kept++
			continue
		}
		if orphans[e.From] != nil || orphans[e.To] != nil {
			remove = append(remove, e)
		}
	}
	return ids, remove, kept, nil
}

// pruneUnanchoredPathless removes the identities that live at no source file
// and that only withheld context reached.
//
// A declared context file is re-derived against a corpus that deliberately
// omits what IT resolves into, so its references into those files bind to
// whatever the resolver mints for an absent target: a dependency stub, a
// synthesised external-call module, a module identity. They live at no path,
// so withholding the file does not take them along, and a generation that kept
// them would tombstone and serve identities a whole index of the tree never
// has. What stays is every pathless identity touched by an edge that has an
// endpoint at a path the generation keeps or is recorded at such a path, and
// every pathless identity those reach along outgoing edges across pathless
// identities only. The rest was minted for withheld context alone and leaves
// with it.
func planUnanchoredPathless(
	repoPrefix string,
	corpus contextCorpus,
	withheld map[string]struct{},
	includeEdges bool,
) (pruned []string, remove []*graph.Edge) {
	kept := func(graphPath string) bool {
		if graphPath == "" {
			return false
		}
		if _, owned := builderRelPath(repoPrefix, graphPath); !owned {
			return false
		}
		_, gone := withheld[graphPath]
		return !gone
	}
	isFile := func(graphPath string) bool {
		if graphPath == "" {
			return false
		}
		_, owned := builderRelPath(repoPrefix, graphPath)
		return owned
	}
	pathless := make(map[string]struct{})
	anchored := make(map[string]struct{})
	for _, node := range corpus.AllNodes() {
		if node == nil || node.ID == "" {
			continue
		}
		if isFile(node.FilePath) {
			if kept(node.FilePath) {
				anchored[node.ID] = struct{}{}
			}
			continue
		}
		pathless[node.ID] = struct{}{}
	}
	if len(pathless) == 0 {
		return nil, nil
	}
	adjacent := make(map[string][]string)
	reached := make(map[string]struct{})
	var queue []string
	reach := func(id string) {
		if _, isPathless := pathless[id]; !isPathless {
			return
		}
		if _, done := reached[id]; done {
			return
		}
		reached[id] = struct{}{}
		queue = append(queue, id)
	}
	corpusEdges := corpus.AllEdges()
	for _, edge := range corpusEdges {
		if edge == nil {
			continue
		}
		_, fromPathless := pathless[edge.From]
		_, toPathless := pathless[edge.To]
		if fromPathless && toPathless {
			// Forward only: a reached stub keeps what it points at (its
			// module, say), but a shared target must not pull back every
			// other stub pointing at it. A module identity is the hub of
			// every stub of its package, so the reverse step used to keep
			// the stubs only withheld context reached, and their
			// edge-source markers then hid the base's adjacency of those
			// stubs recorded in files the generation never touched.
			adjacent[edge.From] = append(adjacent[edge.From], edge.To)
		}
		_, fromAnchored := anchored[edge.From]
		_, toAnchored := anchored[edge.To]
		if fromAnchored || toAnchored || kept(edge.FilePath) {
			reach(edge.From)
			reach(edge.To)
		}
	}
	for len(queue) > 0 {
		id := queue[len(queue)-1]
		queue = queue[:len(queue)-1]
		for _, next := range adjacent[id] {
			reach(next)
		}
	}
	for id := range pathless {
		if _, ok := reached[id]; !ok {
			pruned = append(pruned, id)
		}
	}
	if len(pruned) == 0 {
		return nil, nil
	}
	sort.Strings(pruned)
	if !includeEdges {
		return pruned, nil
	}
	for id := range reached {
		delete(pathless, id)
	}
	for _, e := range corpusEdges {
		if e == nil {
			continue
		}
		_, from := pathless[e.From]
		_, to := pathless[e.To]
		if from || to {
			remove = append(remove, e)
		}
	}
	return pruned, remove
}

func pruneUnanchoredPathless(
	ctx context.Context,
	repoPrefix string,
	corpus contextCorpus,
	withheld map[string]struct{},
) (nodesRemoved, edgesRemoved int, pruned []string, err error) {
	handle, onDisk := corpus.(*store_sqlite.WithdrawalSession)
	pruned, remove := planUnanchoredPathless(repoPrefix, corpus, withheld, onDisk)
	if len(pruned) == 0 {
		return 0, 0, nil, nil
	}
	if onDisk {
		removeCount := len(remove)
		err := handle.WithdrawPayload(ctx, &store_sqlite.PayloadWithdrawal{NodeIDs: pruned, Edges: remove})
		return len(pruned), removeCount, pruned, err
	}
	evicter, ok := corpus.(graph.PathlessNodeBatchEvicter)
	if !ok {
		return 0, 0, nil, fmt.Errorf(
			"indexer: withhold generation context: the corpus cannot evict %d pathless identities minted for withheld context",
			len(pruned))
	}
	nodesRemoved, edgesRemoved = evicter.EvictPathlessNodesByIDs(pruned)
	return nodesRemoved, edgesRemoved, pruned, nil
}

// builderBaseServesContracts reports whether withholding a declared path
// leaves every contract identity the pass placed there served by the layer
// below exactly as a whole index serves it: the layer below holds the identity
// either at this same path or at a path the generation neither claims nor
// reads, so no mask of this generation can hide it.
func builderBaseServesContracts(
	base map[string]*graph.Node,
	graphPath string,
	contractIDs []string,
	candidates, changedPaths map[string]struct{},
) bool {
	for _, id := range contractIDs {
		node := base[id]
		if node == nil || node.Kind != graph.KindContract {
			return false
		}
		if node.FilePath == graphPath {
			continue
		}
		if _, claimed := changedPaths[node.FilePath]; claimed {
			return false
		}
		if _, read := candidates[node.FilePath]; read {
			return false
		}
	}
	return true
}

// holdsContentBody reports whether a candidate path carries a content
// section, whose body lives in an index the withdrawal does not reach.
func (p *builderPathPayload) holdsContentBody(graphPath string) bool {
	_, ok := p.contentBody[graphPath]
	return ok
}

// edgesRecordedAt lists the carried edges recorded at the withdrawn paths.
func (p *builderPathPayload) edgesRecordedAt(withdrawn map[string]struct{}) []*graph.Edge {
	var out []*graph.Edge
	for graphPath := range withdrawn {
		out = append(out, p.edgesByPath[graphPath]...)
	}
	return out
}

// nodeIDsAt lists the identities the generation carried at the withdrawn
// paths, sorted, so the sidecars keyed by identity can be withdrawn with them.
func (p *builderPathPayload) nodeIDsAt(withdrawn map[string]struct{}) []string {
	ids := make([]string, 0, len(p.nodeIDs))
	for id, graphPath := range p.nodeIDs {
		if _, gone := withdrawn[graphPath]; gone {
			ids = append(ids, id)
		}
	}
	sort.Strings(ids)
	return ids
}

// builderNodeEquivalent compares two rows for the same identity across the two
// layers. The two volatile fields are cleared rather than compared: the
// absolute path is the reader's root, which a content source and a checkout
// spell differently for the same file, and the fetch timestamp is when a row
// was read. Everything else — location, language, signature, promoted metadata
// — must agree, because everything else is something the composed view serves.
func builderNodeEquivalent(carried, base *graph.Node) bool {
	if carried == nil || base == nil {
		return carried == base
	}
	left, right := *carried, *base
	left.AbsoluteFilePath, right.AbsoluteFilePath = "", ""
	left.FetchedAt, right.FetchedAt = time.Time{}, time.Time{}
	left.Meta = store_sqlite.WithoutCloneTransportMeta(left.Meta)
	right.Meta = store_sqlite.WithoutCloneTransportMeta(right.Meta)
	return reflect.DeepEqual(left, right)
}

// builderNodeEquivalentBelow reports whether a carried node is the same row
// as a node of the layer below that a semantic provider has since annotated
// (EnrichNodeMeta: a resolved type, a return type, its provenance). A provider
// only adds or overwrites metadata, so the carried node's metadata must be a
// subset of the base's, value for value, and every other field must agree.
func builderNodeEquivalentBelow(carried, base *graph.Node) bool {
	if carried == nil || base == nil || base.Meta == nil {
		return false
	}
	if source, _ := base.Meta["semantic_source"].(string); source == "" {
		return false
	}
	// The clone transport keys are compared as builderNodeEquivalent compares
	// them: not at all, because the store the layer below reads from strips
	// them from node metadata.
	for key, value := range store_sqlite.WithoutCloneTransportMeta(carried.Meta) {
		if below, ok := base.Meta[key]; !ok || !reflect.DeepEqual(value, below) {
			return false
		}
	}
	left, right := *carried, *base
	left.AbsoluteFilePath, right.AbsoluteFilePath = "", ""
	left.FetchedAt, right.FetchedAt = time.Time{}, time.Time{}
	left.Meta, right.Meta = nil, nil
	return reflect.DeepEqual(left, right)
}

// builderEdgeEquivalent is builderNodeEquivalent for adjacency. An edge
// carries no reader-dependent field, so every one of them is compared.
func builderEdgeEquivalent(carried, base *graph.Edge) bool {
	if carried == nil || base == nil {
		return carried == base
	}
	// A provider-confirmed row often shares its key with an AST edge
	// but has a different origin. Leave it for the provider pass.
	return carried.Origin == base.Origin && reflect.DeepEqual(*carried, *base)
}

// builderSemanticEdgeBelow reports whether an edge of the layer below was
// written or confirmed by a semantic provider (a compiler, a type checker, a
// language server, an imported SCIP index), and reaches into nothing the
// change touches.
//
// A generation's pass re-derives a context file with the AST tier only: a
// whole-repository provider does not run on a bounded file set, and a
// committed generation runs only providers that read a committed tree. So a
// file the layer below holds with a provider's edges never compared equal to
// its re-derivation, stayed claimed, and its AST-only payload shadowed the
// provider's: a worktree differing from its base in one file answered
// who-calls for the files around it from guesses. The provider's edges are
// the more accurate statement of the same unchanged bytes, so a context file
// whose only disagreement with below is theirs is served from below.
//
// An edge whose source or target lies in a changed or deleted path is excused
// only while that identity survives the change (survivors): a call from an
// unchanged file to a method the change edited but kept is the same call. An
// identity the change removed or renamed is not excused, because what the
// provider said about it describes the layer below, not this generation's
// tree. A changed signature that makes the compiler bind the call elsewhere —
// a new overload, a new return type — is detected only where a provider of
// this build re-checked the file (providerBelowApplies); in any other language
// that edge stays the base's until the change is indexed as a base. The one
// exception is a call whose receiver the provider typed through the result of
// a callable it named (builderReceiverResultsHold).
func builderSemanticEdgeBelow(base *graph.Edge, changed map[string]struct{}, survivors map[string]*graph.Node) bool {
	if base == nil || base.Meta == nil {
		return false
	}
	if source, _ := base.Meta["semantic_source"].(string); source == "" {
		return false
	}
	return !builderIDGoneFromChange(base.From, changed, survivors) && !builderIDGoneFromChange(base.To, changed, survivors) &&
		builderReceiverResultsHold(base, changed, survivors)
}

// builderReceiverResultsHold reports whether every callable whose declared
// result typed a provider call's receiver (graph.MetaReceiverResults) still
// declares that result in this generation.
//
// `s.next().start()` binds start on whatever next returns. Neither end of the
// edge moves when the change gives next another result type, so the endpoint
// check alone carried the old target into a file that calls next and did not
// change. A callable outside the change, or one the change kept with the same
// result (an edited body or parameter), leaves the call where it was; one the
// change removed or re-typed leaves it to a provider that runs again.
//
// A surviving callable with no return_type says nothing about its result: the
// layer re-reads a changed file without the type analysis, and a result only
// that analysis stamps (a PHP `@return Engine` doc comment) is absent there
// although it did not change. Only a different declared result counts.
func builderReceiverResultsHold(base *graph.Edge, changed map[string]struct{}, survivors map[string]*graph.Node) bool {
	through, _ := base.Meta[graph.MetaReceiverResults].(map[string]any)
	for id, declared := range through {
		if builderIDGoneFromChange(id, changed, survivors) {
			return false
		}
		node := survivors[id]
		if node == nil {
			continue
		}
		current, _ := node.Meta["return_type"].(string)
		if was, _ := declared.(string); current != "" && current != was {
			return false
		}
	}
	return true
}

// builderEdgeEquivalentBelow reports whether a carried edge is the AST-tier
// spelling of an edge a semantic provider confirmed in the layer below: the
// same relation at the same place, differing only in what confirmation
// rewrites — origin, confidence, its label, the tier, and the provenance keys
// confirmation adds to the metadata (semantic_source, confirmed_from_origin,
// receiver_results).
func builderEdgeEquivalentBelow(carried, base *graph.Edge, changed map[string]struct{}, survivors map[string]*graph.Node) bool {
	if carried == nil || !builderSemanticEdgeBelow(base, changed, survivors) {
		return false
	}
	left, right := *carried, *base
	left.Origin, right.Origin = "", ""
	left.Confidence, right.Confidence = 0, 0
	left.ConfidenceLabel, right.ConfidenceLabel = "", ""
	left.Tier, right.Tier = "", ""
	left.Meta, right.Meta = nil, nil
	return reflect.DeepEqual(left, right) && builderSameNonSemanticMeta(carried.Meta, base.Meta)
}

// Only the provider pass normalizes empty and nil metadata. Compare the
// remaining entries without copying either map or treating a missing key as nil.
func builderSameNonSemanticMeta(left, right map[string]any) bool {
	provenance := func(key string) bool {
		return key == "semantic_source" || key == "confirmed_from_origin" || key == graph.MetaReceiverResults
	}
	for key, value := range left {
		if provenance(key) {
			continue
		}
		if other, ok := right[key]; !ok || !reflect.DeepEqual(value, other) {
			return false
		}
	}
	for key := range right {
		if _, ok := left[key]; !ok && !provenance(key) {
			return false
		}
	}
	return true
}

// builderIDGoneFromChange reports whether a node identity lives in a path of
// the change set and the generation no longer holds it. An identity is spelled
// "<graph path>::<symbol>".
func builderIDGoneFromChange(id string, changed map[string]struct{}, survivors map[string]*graph.Node) bool {
	if len(changed) == 0 {
		return false
	}
	filePath, _, found := strings.Cut(id, "::")
	if !found {
		return false
	}
	if _, touched := changed[filePath]; !touched {
		return false
	}
	_, survives := survivors[id]
	return !survives
}

// builderChangeSurvivors collects the identities a corpus holds in the
// changed paths, each with the corpus's row for it.
func builderChangeSurvivors(nodes []*graph.Node, changed map[string]struct{}) map[string]*graph.Node {
	survivors := make(map[string]*graph.Node)
	for _, node := range nodes {
		if node == nil || node.ID == "" {
			continue
		}
		if _, touched := changed[node.FilePath]; touched {
			survivors[node.ID] = node
		}
	}
	return survivors
}

// writeMasks derives the generation's ownership claims from the payload it
// actually carries, then writes them.
//
// Deriving from the payload rather than from the plan is what makes the
// composition's precondition — every identity a generation carries is one its
// own masks speak for — hold by construction instead of by agreement between
// two lists. Three claims come out of it, and the third and fourth exist for
// exactly one reason each.
//
//   - File masks: replace for every path the payload lands at, delete for
//     every path the change removed. This covers everything that lives in a
//     file, which is every symbol, parameter and file node.
//   - Node tombstones for the identities that live in NO file: the resolver's
//     repo-scoped stubs for builtins, stdlib symbols and external modules.
//     A file mask cannot reach them — their id has no path component to key on
//     — so without a tombstone the generation's copy would surface BESIDE the
//     copy still showing through from the layer below rather than replacing
//     it. The tombstone is what makes the layer speak for the identity; the
//     generation carries a node under it, so the composition answers with the
//     generation's copy instead of hiding it. A builtin gets an identity
//     replacement instead: a tombstone also takes over the node's outgoing
//     edges, and every file that uses append or len records its own.
//   - Edge-source markers for the same class of identity on the adjacency
//     side: an edge whose source has no path is invisible to the bounded
//     out-edge readers unless the layer claims that source's edge set, even
//     though the whole-graph readers already return it. The marker is what
//     keeps those two answers the same.
//
// No claim is made for an identity that DOES live in a file the generation
// claims — its file mask already replaces both the node and its whole outgoing
// edge set, so a tombstone or a marker would only restate it. And no claim is
// made about a file outside the generation's set: such a file's payload is
// unchanged by construction, unless the closure was truncated, which is
// reported as a completeness fact rather than guessed at here.
//
// Nor is a file mask written for the synthetic path of an external symbol
// (`external::go:strings`): it is no file, and a mask would hide the module
// edges of every other symbol of that package.
//
// The fourth claim is the one that says nothing. plan.withdrawn names the
// closure paths separateContextPayload emptied, and each gets a context mask:
// an explicit "this generation read the path and claims nothing about it". The
// derivation is unchanged by it — the replace set still comes from the payload
// and nothing else, which is exactly why the context masks can be trusted:
// a path whose payload survived the withdrawal turns up in covered and is
// claimed, so the two sets cannot both name it.
func (b *SparseGenerationBuilder) writeMasks(
	req BuildRequest,
	plan buildPlan,
	handle *store_sqlite.Store,
	report *BuildReport,
) error {
	withdrawn := plan.withdrawn
	covered := make(map[string]struct{})
	rows, err := handle.FileMetasForRepo(req.RepoPrefix)
	if err != nil {
		return fmt.Errorf("indexer: read generation file inventory: %w", err)
	}
	for _, row := range rows {
		if row.FilePath != "" {
			covered[row.FilePath] = struct{}{}
		}
	}
	// Mask derivation and the orphan keep set need only node IDs and file paths.
	nodes := handle.AllNodesLight()
	for _, node := range nodes {
		if node != nil && graph.IsAuditableRepoSourcePath(node.FilePath) {
			covered[node.FilePath] = struct{}{}
		}
	}

	masks := make([]store_sqlite.FileMask, 0, len(covered)+len(plan.deleted)+len(withdrawn))
	for graphPath := range covered {
		masks = append(masks, store_sqlite.FileMask{
			RepoPrefix: req.RepoPrefix, FilePath: graphPath, Mode: store_sqlite.OwnershipReplace,
		})
		report.ReplaceMasks++
	}
	// A composed clone pass can still write a partner identity or outgoing
	// set at a context path. It records the remaining read-only paths last.
	delayContext := b.needsCloneFollowup(req, report)
	for graphPath := range withdrawn {
		if _, carried := covered[graphPath]; carried {
			return fmt.Errorf(
				"indexer: generation carries payload at %q while declaring it read-only context", graphPath)
		}
		if !delayContext {
			masks = append(masks, store_sqlite.FileMask{
				RepoPrefix: req.RepoPrefix, FilePath: graphPath, Mode: store_sqlite.OwnershipContext,
			})
		}
	}
	for _, rel := range plan.deleted {
		graphPath := builderGraphPath(req.RepoPrefix, rel)
		if _, carried := covered[graphPath]; carried {
			return fmt.Errorf(
				"indexer: generation carries payload at %q while claiming it deleted", graphPath)
		}
		masks = append(masks, store_sqlite.FileMask{
			RepoPrefix: req.RepoPrefix, FilePath: graphPath, Mode: store_sqlite.OwnershipDelete,
		})
		report.DeleteMasks++
	}
	sort.Slice(masks, func(i, j int) bool { return masks[i].FilePath < masks[j].FilePath })
	if err := handle.SetFileMasks(masks); err != nil {
		return fmt.Errorf("indexer: write generation file masks: %w", err)
	}

	var tombstones, identityClaims []string
	for _, node := range nodes {
		if node == nil || node.ID == "" {
			continue
		}
		if _, claimed := covered[builderMaskKey(node.ID)]; claimed {
			continue
		}
		if node.Kind == graph.KindBuiltin {
			identityClaims = append(identityClaims, node.ID)
		} else {
			tombstones = append(tombstones, node.ID)
		}
		report.UnmaskedPayloadNodes++
	}
	// Count the final payload from the same rows the masks describe. On
	// the direct path the indexer's counts still include withdrawn context.
	unclaimed := make(map[string]struct{})
	noteSource := func(id string) {
		if id != "" {
			if _, claimed := covered[builderMaskKey(id)]; !claimed {
				unclaimed[id] = struct{}{}
			}
		}
	}
	report.NodeCount = len(nodes)
	// Initial bases use graph.New() as their lower layer. Without nodes
	// there can be no inherited pathless stubs. Don't count a store or
	// composed reader just to choose this fast path.
	base, inMemory := req.Base.(*graph.Graph)
	if req.Base == nil || inMemory && base.NodeCount() == 0 {
		report.EdgeCount, err = handle.VisitVisibleEdgeSources(noteSource)
		if err != nil {
			return fmt.Errorf("indexer: read generation edge sources: %w", err)
		}
	} else {
		edges := handle.AllEdges()
		report.EdgeCount = len(edges)
		for _, edge := range edges {
			if edge != nil {
				noteSource(edge.From)
			}
		}

		// A layer can hide the last references to a pathless stub. Both
		// endpoints of the remaining payload determine which stubs survive.
		claimed := make(map[string]struct{}, len(covered)+len(plan.deleted))
		for graphPath := range covered {
			claimed[graphPath] = struct{}{}
		}
		for _, rel := range plan.deleted {
			claimed[builderGraphPath(req.RepoPrefix, rel)] = struct{}{}
		}
		orphans := graph.OrphanedPathlessStubs(req.Base, claimed, nodes, edges)
		tombstones = append(tombstones, orphans...)
		report.OrphanStubTombstones = len(orphans)
	}
	sort.Strings(tombstones)
	if err := handle.SetNodeTombstones(tombstones); err != nil {
		return fmt.Errorf("indexer: write generation node tombstones: %w", err)
	}
	report.NodeTombstones = len(tombstones)
	sort.Strings(identityClaims)
	if err := handle.SetNodeIdentityReplacements(identityClaims); err != nil {
		return fmt.Errorf("indexer: write generation node identity claims: %w", err)
	}
	report.NodeIdentityClaims = len(identityClaims)

	markers, contested := b.unclaimedEdgeSources(req, unclaimed, covered)
	markers = withoutSettledContextSources(handle, markers, withdrawn, covered)
	for _, marker := range markers {
		// A marker over a context path would claim an outgoing set the layer
		// no longer carries, so the composition would serve it empty. The
		// withdrawal is built to make this unreachable; reaching it means the
		// two halves disagree, which is a build failure rather than a mask to
		// write and let publish validation catch.
		if _, isContext := withdrawn[builderMaskKey(marker.SourceID)]; isContext {
			return fmt.Errorf(
				"indexer: generation replaces the adjacency of %q at a path it declared read-only context",
				marker.SourceID)
		}
	}
	if err := handle.SetEdgeSourceMasks(markers); err != nil {
		return fmt.Errorf("indexer: write generation edge-source masks: %w", err)
	}
	report.EdgeSourceMarkers = len(markers)
	for _, marker := range markers {
		if _, ok := contested[marker.SourceID]; ok {
			report.ContestedEdgeSources++
		}
	}

	for _, rel := range plan.indexed {
		graphPath := builderGraphPath(req.RepoPrefix, rel)
		if _, isContext := withdrawn[graphPath]; isContext {
			// The generation carries nothing at the path on purpose. That is a
			// declared claim, not the "the walk would not admit this file"
			// absence PlannedNotCovered reports.
			continue
		}
		if _, ok := covered[graphPath]; !ok {
			report.PlannedNotCovered = append(report.PlannedNotCovered, rel)
		}
	}
	sort.Strings(report.PlannedNotCovered)
	return nil
}

// unclaimedEdgeSources returns the replacement markers for every edge source
// the generation carries that lives at no path its file masks claim, and the
// set of those the layer below also carries edges from in files the
// generation does not claim.
//
// That second set is a completeness fact and not a warning about nothing.
// A pathless source's adjacency is aggregated across every file that
// contributed to it, and the marker replaces the whole set — so a base edge
// from such a source that originated in an untouched file is hidden by the
// generation's claim. withoutSettledContextSources therefore drops the marker
// wherever the file masks settle the source's edges one by one. For the rest,
// marking anyway is the lesser wrong: without the marker,
// the bounded out-edge readers and the whole-graph readers give different
// answers for the same node, and an inconsistent view is worse to reason about
// than one that names what it dropped.
func (b *SparseGenerationBuilder) unclaimedEdgeSources(
	req BuildRequest,
	unclaimed, covered map[string]struct{},
) ([]store_sqlite.EdgeSourceMask, map[string]struct{}) {
	if len(unclaimed) == 0 {
		return nil, nil
	}
	sources := make([]string, 0, len(unclaimed))
	for id := range unclaimed {
		sources = append(sources, id)
	}
	sort.Strings(sources)

	contested := make(map[string]struct{})
	// Only the files each source's base out-edges are recorded in matter
	// here; the endpoint projection answers that without the full rows.
	var basePaths map[string][]string
	var baseEdges map[string][]*graph.Edge
	if proj, ok := graph.EdgeEndpointsOf(req.Base); ok {
		basePaths = proj.OutEdgePathsFrom(sources)
	} else {
		baseEdges = req.Base.GetOutEdgesByNodeIDs(sources)
	}
	masks := make([]store_sqlite.EdgeSourceMask, 0, len(sources))
	for _, id := range sources {
		if basePaths != nil {
			for _, p := range basePaths[id] {
				if _, claimed := covered[p]; !claimed {
					contested[id] = struct{}{}
					break
				}
			}
		} else {
			for _, edge := range baseEdges[id] {
				if edge == nil {
					continue
				}
				if _, claimed := covered[edge.FilePath]; !claimed {
					contested[id] = struct{}{}
					break
				}
			}
		}
		masks = append(masks, store_sqlite.EdgeSourceMask{
			SourceID: id, Mode: store_sqlite.OwnershipReplace,
		})
	}
	return masks, contested
}

// withoutSettledContextSources drops the edge-source markers a withheld context
// file's symbols would otherwise need.
//
// A changed file records edges whose SOURCE is a symbol of a file it only read
// — a value flowing out of a callee into the caller is recorded at the caller.
// Those edges are the changed file's own payload, and the composition settles
// them edge by edge against the file masks (graph.OverlaidView.baseEdgeVisible):
// the generation's copy is served because it is recorded at a claimed path,
// base's copy recorded at the same path is hidden, and the symbol's other edges,
// recorded in its own unclaimed file, keep showing through from below. A
// replace marker would instead hide ALL of the symbol's base adjacency, which
// the generation does not carry. So a marker is dropped exactly when its source
// lives at a withheld context path, is not a node the generation carries (a
// dataflow placeholder, a pathless identity the layer below serves) or is a
// builtin, which the generation claims by identity only, and every
// edge the generation carries out of it is recorded at a claimed, non-empty path;
// anything else keeps the marker and meets the build-failure guard below.
func withoutSettledContextSources(
	handle *store_sqlite.Store,
	markers []store_sqlite.EdgeSourceMask,
	withdrawn map[string]struct{},
	covered map[string]struct{},
) []store_sqlite.EdgeSourceMask {
	if len(markers) == 0 {
		return markers
	}
	// A candidate is a source the generation carries no node for: a symbol
	// at a withheld context path, a dataflow placeholder source
	// (`<repo>/unresolved::<name>`, no node and no file: every file that
	// flows a value out of the unresolved name records its own edge from
	// it), or a pathless identity the layer below already serves
	// (pruneRedundantPathless). Its adjacency is settled edge by edge, and a
	// replace marker would hide every other file's edge from it — a whole
	// index keeps them. The same goes for a builtin, whose identity claim
	// leaves its adjacency alone. Any other source the generation carries
	// keeps its marker: its tombstone speaks for its adjacency anyway.
	ids := make([]string, 0, len(markers))
	for _, marker := range markers {
		ids = append(ids, marker.SourceID)
	}
	carriedSources := handle.GetNodesByIDs(ids)
	var candidates []string
	for _, marker := range markers {
		if _, isContext := withdrawn[builderMaskKey(marker.SourceID)]; isContext {
			candidates = append(candidates, marker.SourceID)
			continue
		}
		if carried := carriedSources[marker.SourceID]; carried == nil || carried.Kind == graph.KindBuiltin {
			candidates = append(candidates, marker.SourceID)
		}
	}
	if len(candidates) == 0 {
		return markers
	}
	settled := make(map[string]struct{}, len(candidates))
	edges := handle.GetOutEdgesByNodeIDs(candidates)
	for _, id := range candidates {
		ok := true
		for _, edge := range edges[id] {
			if edge == nil {
				continue
			}
			if _, claimed := covered[edge.FilePath]; edge.FilePath == "" || !claimed {
				ok = false
				break
			}
		}
		if ok {
			settled[id] = struct{}{}
		}
	}
	kept := markers[:0:0]
	for _, marker := range markers {
		if _, drop := settled[marker.SourceID]; drop {
			continue
		}
		kept = append(kept, marker)
	}
	return kept
}

// builderMaskKey is the path a file mask must claim for the composition to
// speak for an identity. It mirrors the layer's own rule: a symbol id carries
// its file before the "::" separator, a file node's id IS its path, and an id
// with a separator but no path component — a repo-scoped resolver stub —
// yields a key no file mask can hold, which is what the tombstone and marker
// claims exist for.
func builderMaskKey(id string) string {
	if file := graph.IDFile(id); file != "" {
		return file
	}
	return id
}

// sourceConfigNarrowingReason is what CapSourceConfig says about the
// build-configuration inputs that do not come from the state the pass
// describes. Every such input is named here rather than left as a coverage
// the generation never had.
//
// Both are ADMISSION rules, and both are inert under a content source — what
// they leave behind is an absence, never a wrong fact. The hierarchical ignore
// matcher reads per-directory ignore files off disk, and a source serves a
// revision whose ignore files may differ from the checkout's — or not be on
// disk at all. The untracked-asset gate asks `git ls-files` of the checkout,
// which describes a different tree.
//
// The compile database, the include-root heuristic, the npm / workspace
// manifests and the tsconfig / jsconfig path-alias scopes are read through the
// installed content source and are deliberately absent from this list. A
// gitignored generated config that a committed config names by a relative path
// (SvelteKit's `.svelte-kit/tsconfig.json`, Nuxt's `.nuxt/tsconfig*.json` and
// its `.nuxt/imports.d.ts`) is the one exception: it is read once from the
// main checkout, and only when git ignores it. It describes that checkout as
// it is now, not the commit being built, so an old commit may receive an
// alias it never had; the edge still needs a target file in that commit. Its
// path and content, absence included, are part of the base and layer
// identity, so a change rebuilds rather than reusing stale edges. They
// belong on a different axis anyway: each of them decides where an import or
// an include BINDS, so a reader off the wrong tree lands a present, wrong edge
// — a resolution defect, not a configuration absence — and naming that risk
// here, under a capability whose payload is admission, would have pointed a
// consumer at the wrong claim. A config the tree does not hold is such a
// resolution defect: a tsconfig may extend a generated file that git ignores,
// which a committed tree never has. declareProducers names it on resolution
// (graphview.ReasonExtendedConfigMissing).
const sourceConfigNarrowingReason = "per-directory ignore files and the untracked-asset gate " +
	"are not applied under a content source"

// declaredCapSourceLabel spells where the declared class cap came from, so a
// cut is attributable to the knob the operator can actually move.
func declaredCapSourceLabel(source string) string {
	switch source {
	case declaredCapSourceDefault:
		return "the built-in declared-context default"
	case declaredCapSourceConfigured:
		return "index.declared_context_max"
	case declaredCapSourceOperatorInherited:
		return "index.affected_by_reresolve_max (inherited as the declared ceiling)"
	case declaredCapSourceDependentFloor:
		return "the dependent class the build used to share"
	case declaredCapSourceManifestFloor:
		return "the root-manifest floor"
	default:
		return "an unrecorded declared bound"
	}
}

func closureTruncationReason(report BuildReport) string {
	historical := fmt.Sprintf(
		"the affected closure was truncated at %d files (cap from %s); "+
			"files past the cap were not re-resolved",
		report.ClosureCap, builderClosureCapSourceLabel(report.ClosureCapSource))
	if report.ClosureDeclaredCap <= 0 {
		return historical
	}
	var parts []string
	if report.ClosureDependentsTruncated {
		parts = append(parts, fmt.Sprintf(
			"its dependent set was truncated at %d files (cap from %s); "+
				"files past the cap were not re-resolved",
			report.ClosureCap, builderClosureCapSourceLabel(report.ClosureCapSource)))
	}
	if report.ClosureDeclaredTruncated {
		parts = append(parts, fmt.Sprintf(
			"its read-only declared context was truncated at %d files (cap from %s); "+
				"files past the cap were not read, so references into them may not resolve",
			report.ClosureDeclaredCap, declaredCapSourceLabel(report.ClosureDeclaredCapSource)))
	}
	if len(parts) == 0 {
		// A hand-built or future report can set ClosureTruncated without either
		// flag. Never publish a dangling prefix; fall back to the historical
		// sentence.
		return historical
	}
	return "the affected closure was cut: " + strings.Join(parts, "; ")
}

// declareProducers records how complete each capability is for this
// generation. A capability nothing is said about is inherited from the layer
// below, so silence is a claim too — every capability this build narrows is
// named here.
func (b *SparseGenerationBuilder) declareProducers(
	req BuildRequest,
	handle *store_sqlite.Store,
	report *BuildReport,
) error {
	// Nothing to declare that the layers below do not say already.
	if req.followup && report.Enrichment.GoPass == semantic.GoPassRefused &&
		len(report.Enrichment.Ran) == 0 && !b.needsCloneFollowup(req, report) {
		return errFollowupRefused
	}
	vector := store_sqlite.ProducerCompleteness{
		Producer: string(graphview.CapSearchVector),
		State:    store_sqlite.ProducerStateDisabledByConfig,
		Reason:   "no embedding provider is configured for the build",
	}
	if b.Embedder != nil {
		vector.State = store_sqlite.ProducerStateComplete
		vector.Reason = ""
	}

	// Near-duplicate detection is a whole-CORPUS statistic: the boilerplate
	// filter is derived from shingle frequencies across every body in the
	// corpus, the LSH bands are populated from that same population, and a
	// diffusion pass runs over the resulting clone graph. A sparse generation
	// carries part of a corpus by construction, so the pass sees a different
	// population and can emit a different relation for the very same bodies.
	// Two things follow, and the closure can only fix one of them: a pair the
	// BASE already records joins the generation whole, because the counterpart
	// file is reachable along the recorded edge — but a pair the change
	// CREATES, between a claimed file and an untouched one, has no base edge
	// to walk, so the generation replaces the claimed file's payload without
	// the counterpart's half of the pair ever being written.
	similarity := store_sqlite.ProducerCompleteness{
		Producer: string(graphview.CapSimilarity),
		State:    store_sqlite.ProducerStateDisabledByConfig,
		Reason:   "near-duplicate detection is switched off for the build",
	}
	if b.Config.Coverage.IsEnabled("clones") {
		similarity.State = store_sqlite.ProducerStateIncomplete
		similarity.Reason = "near-duplicate detection ranks bodies against a corpus; " +
			"a sparse generation ranks them against its file set"
	}
	if req.followup && report.cloneFollowupComplete && similarity.State == store_sqlite.ProducerStateIncomplete {
		// The follow-up recomputed the owed paths' clone rows
		// (RecomputeDerivedPaths): it completes what the layers below it
		// deferred to it (graphview.followupSatisfied).
		similarity.State, similarity.Reason = store_sqlite.ProducerStateComplete, ""
	} else if similarity.State == store_sqlite.ProducerStateIncomplete && len(report.ChangedBodyFiles) > 0 {
		// The generation holds a body whose clone rows were not carried
		// (clone_carry.go): they are owed to the follow-up, which is what the
		// token says; a layer without one keeps the reason above for good.
		similarity.Reason = graphview.ReasonDeferredToFollowup
	}

	// Literal and regex search is answered over a working copy on disk rather
	// than out of the generation, so what a generation may say about it — and
	// whether it may say anything — is decided by textSearchProducer rather
	// than by the build reaching publish.
	text, declaresText := textSearchProducer(req.Identity)

	rows := []store_sqlite.ProducerCompleteness{
		{Producer: string(graphview.CapSourceSnapshot), State: store_sqlite.ProducerStateComplete},
		{Producer: string(graphview.CapSourceConfig), State: store_sqlite.ProducerStateComplete, Reason: sourceConfigNarrowingReason},
		{Producer: string(graphview.CapSyntaxGraph), State: store_sqlite.ProducerStateComplete},
		{Producer: string(graphview.CapResolutionLocal), State: store_sqlite.ProducerStateComplete},
		{Producer: string(graphview.CapIncomingEdges), State: store_sqlite.ProducerStateComplete},
		{Producer: string(graphview.CapSearchSymbols), State: store_sqlite.ProducerStateComplete},
		{Producer: string(graphview.CapSearchContent), State: store_sqlite.ProducerStateComplete},
		vector,
		similarity,
		{
			Producer: string(graphview.CapResolutionCrossRepo),
			State:    store_sqlite.ProducerStateIncomplete,
			Reason:   "a sparse generation is resolved within one repository",
		},
	}
	if b.contractCoreRuntime != nil {
		rows = append(rows, store_sqlite.ProducerCompleteness{Producer: string(graphview.CapContracts), State: store_sqlite.ProducerStateIncomplete, Reason: graphview.ReasonContractsPending})
	}
	if declaresText {
		rows = append(rows, text)
	}
	if semanticRow, ok := b.semanticProducerRow(req, report); ok {
		rows = append(rows, semanticRow)
	}
	lsp := lspProducerRow(req.Identity, report.Enrichment)
	for _, capability := range []graphview.CapabilityID{
		graphview.CapLSPReferences, graphview.CapLSPDiagnostics, graphview.CapLSPHover,
		graphview.CapLSPRename, graphview.CapLSPCodeActions,
	} {
		lsp.Producer = string(capability)
		rows = append(rows, lsp)
	}
	if len(report.MissingExtendedConfigs) > 0 {
		narrowResolution(rows, graphview.ReasonExtendedConfigMissing)
	}
	if report.DependentsCut {
		narrowResolution(rows, graphview.ReasonDependentsCut)
	}
	if report.ClosureTruncated {
		// The syntax and resolution the generation carries are whole only when
		// the build saw its complete affected closure. A dependent past its cap
		// keeps reading a stale resolution from the layer below and misses its
		// updated incoming edges; a read-only declared file past its cap was
		// never read, so references into it may not resolve. Both producers are
		// narrowed; the generation is published either way, and what a
		// knowingly incomplete capability is worth is the reader's call. This
		// reason replaces a missing config's: a new build may complete the
		// closure, so the generation must not count as reusable.
		narrowResolution(rows, closureTruncationReason(*report))
	}
	if err := handle.SetProducerStates(rows); err != nil {
		return fmt.Errorf("indexer: declare producers: %w", err)
	}
	report.Producers = rows
	return nil
}

// narrowResolution declares the resolution and incoming-edge producers in rows
// incomplete for reason.
func narrowResolution(rows []store_sqlite.ProducerCompleteness, reason string) {
	for i := range rows {
		switch rows[i].Producer {
		case string(graphview.CapResolutionLocal), string(graphview.CapIncomingEdges):
			rows[i].State = store_sqlite.ProducerStateIncomplete
			rows[i].Reason = reason
		}
	}
}

// wholeForItsTree reports whether a resolution or incoming-edge row says the
// build derived all its tree allows: complete, or incomplete only because the
// tree lacks a config that one of its configs extends. Building the same tree
// again would give the same result.
func wholeForItsTree(row store_sqlite.ProducerCompleteness) bool {
	return row.State == store_sqlite.ProducerStateComplete ||
		row.State == store_sqlite.ProducerStateIncomplete && row.Reason == graphview.ReasonExtendedConfigMissing
}

// generationFailureReason chooses the diagnostic stored in view_generations.error
// when an unpublished generation leaves building for failed. When a build
// stopped on context.Canceled whose context carries a richer cancel cause (such
// as verified working-tree motion or live contract demand), prefer that cause
// so operators can tell preemption apart from a real build error.
func generationFailureReason(ctx context.Context, cause error, fallback string) string {
	cause = generationFailureCause(ctx, cause)
	if cause != nil {
		if msg := strings.TrimSpace(cause.Error()); msg != "" {
			return msg
		}
	}
	return fallback
}

func generationFailureCause(ctx context.Context, cause error) error {
	if cause != nil && errors.Is(cause, context.Canceled) && ctx != nil {
		if richer := context.Cause(ctx); richer != nil && richer != context.Canceled && strings.TrimSpace(richer.Error()) != "" {
			return richer
		}
	}
	return cause
}

// abandon moves a generation whose build did not reach publish out of the
// building state, so nothing adopts it and a sweep can collect it.
//
// A generation that has already left building is left alone so an earlier
// transition (such as tear recording a working-tree move) keeps its cause.
func (b *SparseGenerationBuilder) abandon(ctx context.Context, generationID int64, reason string) {
	if strings.TrimSpace(reason) == "" {
		reason = "build abandoned before publication"
	}
	err := b.Store.Catalog().FailViewGeneration(
		ctx, generationID, reason, store_sqlite.ViewGenerationBuilding)
	if err != nil && !errors.Is(err, store_sqlite.ErrCatalogStaleGuard) {
		b.Logger.Warn("indexer: could not mark an abandoned generation failed",
			zap.Int64("generation", generationID), zap.Error(err))
	}
}

// tear records that a build the working tree moved under must never be read:
// it leaves building for failed, not superseded.
//
// Superseded means "a ready generation a newer one replaced", and it is both
// servable (servableGeneration) and a valid working-tree chain hop
// (dirtyChainHopMatches): a torn build marked superseded after its input
// manifest was written was therefore an admissible chain parent, kept out
// only by caller discipline. Failed is neither, so a torn build can never be
// routed, served or chained on; the retirement sweeps collect failed
// generations like superseded ones, leases respected.
func (b *SparseGenerationBuilder) tear(ctx context.Context, generationID int64, reason string) error {
	if strings.TrimSpace(reason) == "" {
		reason = "working-tree build torn before publication"
	}
	return b.Store.Catalog().FailViewGeneration(
		ctx, generationID, reason, store_sqlite.ViewGenerationBuilding)
}

// derivedGenerationTarget reports whether a store handle is pinned to a
// derived payload generation rather than to the base corpus.
//
// The bulk index path asks it because it has one step a derived generation
// must never take: the in-memory shadow's drain evicts the repository's
// persisted rows before its INSERT-only bulk load, and that eviction spans
// every generation. That is right for a re-track of the base corpus and a wipe
// of the corpus a sparse generation exists to leave alone.
//
// The question is put to the handle rather than to a flag the builder sets, so
// any store that grows the concept answers it without a second switch.
func derivedGenerationTarget(g graph.Store) bool {
	scoped, ok := g.(interface{ ViewGeneration() int64 })
	return ok && scoped.ViewGeneration() > 0
}

// lspProducerRow is what a generation says about the language-server
// capabilities, from what its enrichment stage actually did.
//
// The one state that is never reachable here is a false complete: every case
// that did not enrich the whole payload lands on incomplete or
// disabled_by_config, and the two are not interchangeable — disabled means
// waiting will not help, incomplete with a reason means the next working-tree
// build over this checkout tries again.
//
// A starved or evicted checkout takes the incomplete arm rather than building.
// A generation with a producer still building cannot be published at all (the
// catalog refuses it, and rightly: nothing would ever settle the row on a
// sealed payload), so building would cost the checkout its whole view instead
// of one capability. What incomplete says is also what is true of the composed
// view: the layers below carry the primary's enrichment, so an lsp query still
// answers for every file this build did not claim and answers thinly for the
// ones it did.
func lspProducerRow(
	identity GenerationIdentity, out EnrichmentOutcome,
) store_sqlite.ProducerCompleteness {
	disabled := func(reason string) store_sqlite.ProducerCompleteness {
		return store_sqlite.ProducerCompleteness{
			State: store_sqlite.ProducerStateDisabledByConfig, Reason: reason,
		}
	}
	incomplete := func(reason string) store_sqlite.ProducerCompleteness {
		return store_sqlite.ProducerCompleteness{
			State:  store_sqlite.ProducerStateIncomplete,
			Reason: reason + "; the next build over this checkout runs it again",
		}
	}
	switch {
	case !enrichesWorkingCopy(identity):
		return disabled("a committed tree has no working copy for a language server to be rooted at")
	case !out.Requested:
		return disabled("language-server enrichment does not run in a sparse generation build")
	case out.Disabled:
		return disabled(out.Reason)
	case len(out.Ran) == 0:
		return incomplete("no language server enriched this checkout: " + enrichmentReason(out))
	case out.Partial && out.UnresponsiveReason != "":
		// A silent server is the more specific cause, so it names the row
		// even when another provider in the same pass was also cut short.
		return incomplete("a language server answered nothing for this checkout: " + out.UnresponsiveReason)
	case out.Partial:
		return incomplete("a language server was cut short before it finished this checkout")
	case len(out.Starved) > 0:
		return incomplete("the language-server workspace cap refused " + strings.Join(out.Starved, ", "))
	default:
		return store_sqlite.ProducerCompleteness{State: store_sqlite.ProducerStateComplete}
	}
}

// enrichmentReason renders why a stage that ran nothing ran nothing, so the
// producer row names a cause rather than only an absence.
func enrichmentReason(out EnrichmentOutcome) string {
	if out.Reason != "" {
		return out.Reason
	}
	return "no provider covered its languages"
}

// enrichesWorkingCopy reports whether a generation describes a working copy a
// language server can be rooted at. A checkout's layers do — the coordinator
// builds them from a directory on disk; a ref view describes a committed tree
// nobody has checked out, so there is no root to enrich from.
func enrichesWorkingCopy(identity GenerationIdentity) bool {
	return identity.OwnerKind != refViewOwnerKind
}

// noWorkingCopyTextSearchReason is why a ref view cannot serve text search at
// all: no checkout holds its tree, so there is no root to index.
const noWorkingCopyTextSearchReason = "a committed tree has no working copy to run a text search over"

// servesTextSearch reports whether a generation's own bytes are the working
// copy a text search reads.
//
// Only a working-tree layer's are. The searcher an answer comes from is built
// over a checkout root (checkout_text_search.go, trigram.Build(c.root, paths)),
// so it describes the bytes on disk and nothing else, and a dirty layer IS
// those bytes by construction — its lower-view fingerprint is sampled from the
// same working copy. Every other identity names a committed tree: a commit
// layer names the checkout's HEAD tree, a dedicated base the tree the graph's
// corpus was built at, a ref view a tree nobody has checked out at all.
func servesTextSearch(identity GenerationIdentity) bool {
	if identity.OwnerKind == refViewOwnerKind {
		return false
	}
	return identity.GenerationKind == DirtyLayerGenerationKind
}

// textSearchProducer is what a generation declares about literal and regex
// search, and whether it declares anything at all.
//
// Three answers, and the third one is silence:
//
//   - A working-tree layer IS the working copy the searcher reads, so it claims
//     the capability whole.
//   - A ref view names a tree no checkout holds. Nothing on disk can answer for
//     it, so it withdraws the capability outright — that withdrawal is what
//     makes a committed-tree view refuse a text search instead of answering out
//     of somebody else's working copy.
//   - Every other identity — a checkout's commit layer, a dedicated base, a
//     kind this build does not recognise — declares NOTHING. It neither serves
//     the capability nor withdraws it, because the capability is a property of
//     the CHECKOUT rather than of any one layer in its stack: the searcher is
//     addressed by checkout id, over a corpus composed from every routed layer
//     (checkout_text_search.go textCorpus), and the layer that describes the
//     working copy sits above these.
//
// The silence is deliberate and it is load-bearing, not a shortcut, and the
// reader is what makes it mean something. For every OTHER capability a view's
// completeness is the WORST state any generation in its stack declares
// (graphview/materialize.go, Materializer.completeness), and a checkout view is
// composed of the commit layer, the working-tree layer and the whole ancestry
// beneath them (MaterializeCheckout -> assemble). A commit layer or dedicated
// base that narrowed the capability under that rule would narrow every live
// routed view stacked on top of it, and refuse a search the checkout can answer
// exactly — a false negative in place of a false positive. Declaring nothing
// says the honest thing instead: this layer is not the one that answers.
//
// For CapSearchText the reader does not worst-case at all: the TOP layer of the
// stack decides, and its silence is read as a denial rather than as an
// inheritance (Materializer.completeness). That is what makes a silent commit
// layer or dedicated base say the one thing silence could not say on its own —
// a view assembled WITHOUT a working-tree layer over it is reading a committed
// tree while the root is free to hold edits that tree does not describe — while
// leaving the same layer harmless underneath a working-tree layer that does
// claim the capability. GrepCheckout (checkout_text_search.go) enforces the
// same rule from the route, for the window in which a coordinator has withdrawn
// the working-tree slot.
func textSearchProducer(identity GenerationIdentity) (store_sqlite.ProducerCompleteness, bool) {
	switch {
	case identity.OwnerKind == refViewOwnerKind:
		return store_sqlite.ProducerCompleteness{
			Producer: string(graphview.CapSearchText),
			State:    store_sqlite.ProducerStateUnavailable,
			Reason:   noWorkingCopyTextSearchReason,
		}, true
	case servesTextSearch(identity):
		return store_sqlite.ProducerCompleteness{
			Producer: string(graphview.CapSearchText),
			State:    store_sqlite.ProducerStateComplete,
		}, true
	default:
		return store_sqlite.ProducerCompleteness{}, false
	}
}

// builderGraphPath prefixes a repo-relative slash path into the graph
// namespace masks and node file paths are keyed by.
func builderGraphPath(repoPrefix, rel string) string {
	if repoPrefix == "" {
		return rel
	}
	return repoPrefix + "/" + rel
}

// builderRelPath is builderGraphPath's inverse. owned is false when the graph
// path belongs to another repository, which is the only safe answer.
func builderRelPath(repoPrefix, graphPath string) (string, bool) {
	if repoPrefix == "" {
		return graphPath, graphPath != ""
	}
	rel, trimmed := strings.CutPrefix(graphPath, repoPrefix+"/")
	return rel, trimmed && rel != ""
}

// fileSetSource narrows a content source to a fixed set of repo-relative
// paths. It is what makes a whole-tree index pass produce a sparse generation:
// the pipeline walks and reads exactly the plan, through the ordinary walk and
// read seams, without knowing it is looking at part of a tree.
//
// A read outside the set is refused rather than served. The plan is what the
// generation's masks are derived against, so content that leaked in past it
// would land in the payload at a path nothing claims.
type fileSetSource struct {
	inner source.ContentSource
	keep  map[string]struct{}
	paths []string
}

var _ source.ContentSource = (*fileSetSource)(nil)

// newFileSetSource returns src narrowed to paths.
func newFileSetSource(src source.ContentSource, paths []string) *fileSetSource {
	keep := make(map[string]struct{}, len(paths))
	canonical := make([]string, 0, len(paths))
	for _, p := range paths {
		p = path.Clean(p)
		if _, exists := keep[p]; exists {
			continue
		}
		keep[p] = struct{}{}
		canonical = append(canonical, p)
	}
	sort.Strings(canonical)
	return &fileSetSource{inner: src, keep: keep, paths: canonical}
}

// Identity distinguishes the narrowed source from the whole one, so two builds
// over the same revision with different plans are not confused for each other.
func (s *fileSetSource) Identity() string {
	return fmt.Sprintf("%s#files:%d", s.inner.Identity(), len(s.keep))
}

// Close releases the underlying source. The builder does not call it — the
// caller owns the target source's lifetime — but the interface requires it and
// leaving it unimplemented would strand a caller that does hold the wrapper.
func (s *fileSetSource) Close() error { return s.inner.Close() }

func (s *fileSetSource) holds(p string) bool {
	_, ok := s.keep[path.Clean(p)]
	return ok
}

func (s *fileSetSource) Stat(p string) (source.FileMeta, error) {
	if !s.holds(p) {
		return source.FileMeta{}, fmt.Errorf("%s: outside the generation's file set: %w", p, source.ErrNotInSource)
	}
	return s.inner.Stat(p)
}

func (s *fileSetSource) Open(p string) (io.ReadCloser, source.FileMeta, error) {
	if !s.holds(p) {
		return nil, source.FileMeta{}, fmt.Errorf("%s: outside the generation's file set: %w", p, source.ErrNotInSource)
	}
	return s.inner.Open(p)
}

func (s *fileSetSource) Walk(ctx context.Context, fn func(source.FileMeta) error) error {
	if fn == nil {
		return errors.New("indexer: file set source needs a walk function")
	}
	for _, p := range s.paths {
		if err := ctx.Err(); err != nil {
			return err
		}
		meta, err := s.inner.Stat(p)
		if err != nil {
			if errors.Is(err, source.ErrNotInSource) {
				continue
			}
			return err
		}
		if err := ctx.Err(); err != nil {
			return err
		}
		if err := fn(meta); err != nil {
			return err
		}
	}
	return nil
}

// semanticProducerRow is the graph.semantic row of a generation. Every
// generation declares it, because a silent one reads as complete: complete
// only when the type checker's rows cover every Go file the generation
// carries, and incomplete with the reason otherwise.
//
// A working-tree build that deferred its enrichment owes it to the follow-up
// (incomplete, with the token); the follow-up, and a build whose enrichment
// ran inline, declare it complete for the paths they cover, unless a Go pass
// they needed did not finish (unfinishedGoPassReason). A committed tree's
// build declares what its own stage did, or, on a dedicated base's copy
// route, what the corpus it copied carried.
func (b *SparseGenerationBuilder) semanticProducerRow(req BuildRequest, report *BuildReport) (store_sqlite.ProducerCompleteness, bool) {
	incomplete := func(reason string) (store_sqlite.ProducerCompleteness, bool) {
		return store_sqlite.ProducerCompleteness{
			Producer: string(graphview.CapSemantic),
			State:    store_sqlite.ProducerStateIncomplete,
			Reason:   reason,
		}, true
	}
	complete := store_sqlite.ProducerCompleteness{
		Producer: string(graphview.CapSemantic),
		State:    store_sqlite.ProducerStateComplete,
	}
	unfinished := unfinishedGoPassReason(report.Enrichment.GoPass, req.followup)
	switch {
	case !enrichesWorkingCopy(req.Identity):
		return incomplete("a committed tree no checkout holds is not type-checked")
	case b.Semantic == nil:
		return incomplete("no semantic enrichment manager is installed")
	case req.committedTypecheck != nil:
		out := report.CommittedTypecheck
		if out.Ran {
			return complete, true
		}
		if out.Reason != "" {
			return incomplete(out.Reason)
		}
		return incomplete("the type checker's stage did not run over this committed tree")
	case req.committedTypes.set:
		if req.committedTypes.complete {
			return complete, true
		}
		return incomplete(req.committedTypes.reason)
	case req.deferEnrichment || report.Enrichment.leftToFollowup:
		return incomplete(graphview.ReasonDeferredToFollowup)
	case unfinished != "":
		return incomplete(unfinished)
	case req.followup || len(report.Enrichment.Ran) > 0:
		return complete, true
	case !report.Enrichment.Requested:
		return incomplete("the build ran no type checker's stage")
	}
	return incomplete("the type checker's stage did not run: " + enrichmentReason(report.Enrichment))
}

// unfinishedGoPassReason is why a working-tree build whose Go pass ended as
// pass has no complete graph.semantic, empty when that pass finished or none
// was needed. Only a pass that a retry can finish is owed to the follow-up.
func unfinishedGoPassReason(pass semantic.GoPassState, followup bool) string {
	switch pass {
	case semantic.GoPassCanceled:
		return graphview.ReasonDeferredToFollowup
	case semantic.GoPassTimedOut:
		// The follow-up is the retry: it runs once the checkout is quiet. If it
		// runs out of time too, another one would, and owing the paths again
		// would defer every later edit behind follow-ups that never pay.
		if followup {
			return graphview.ReasonGoTypecheckFailed
		}
		return graphview.ReasonDeferredToFollowup
	case semantic.GoPassRefused:
		// A follow-up published for another language or for its clone rows
		// still owes the Go pass. An edit's own build asks for a slot again
		// with the next edit.
		if followup {
			return graphview.ReasonDeferredToFollowup
		}
		return "the workspace cap refused the Go type checker's pass"
	case semantic.GoPassFailed:
		return graphview.ReasonGoTypecheckFailed
	}
	return ""
}

// owesSemantic reports whether the build recorded graph.semantic as owed to
// the follow-up.
func (r *BuildReport) owesSemantic() bool {
	return slices.ContainsFunc(r.Producers, func(row store_sqlite.ProducerCompleteness) bool {
		return row.Producer == string(graphview.CapSemantic) &&
			row.State == store_sqlite.ProducerStateIncomplete && row.Reason == graphview.ReasonDeferredToFollowup
	})
}

// measurePrepublish runs a build's pre-publish check and records its CPU,
// major faults and store I/O on the report (the build-phases line's
// prepublish_store_io), for the sparse builder and the edit delta alike.
func (b *SparseGenerationBuilder) measurePrepublish(report *BuildReport, check func() error) error {
	cpu, io, store := platform.MarkProcessCPU(), editDeltaProcessIO(), b.storeWaitMark()
	err := check()
	report.PrepublishIO = storeWaitMillis(b.storeWaitMark().Split(store))
	if used, ok := platform.MarkProcessCPU().Since(cpu); ok {
		report.PrepublishIO["cpu_ms"] = float64(used.Microseconds()) / 1000
	}
	report.PrepublishIO["major_faults"] = float64(editDeltaProcessIO().since(io).majorFaults)
	return err
}

// storeWaitMark is the store's cumulative wait and VFS counters, zero without
// a store.
func (b *SparseGenerationBuilder) storeWaitMark() store_sqlite.ReaderWaitMark {
	if b == nil || b.Store == nil {
		return store_sqlite.ReaderWaitMark{}
	}
	return b.Store.ReaderWaitMark()
}
