package indexer

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io/fs"
	"path"
	"slices"
	"sort"
	"strings"
	"time"

	"go.uber.org/zap"

	"github.com/zzet/gortex/internal/gitstate"
	"github.com/zzet/gortex/internal/graph"
	"github.com/zzet/gortex/internal/graph/store_sqlite"
	"github.com/zzet/gortex/internal/indexer/source"
)

// DirtyLayerGenerationKind is the generation kind a working-tree layer
// carries. It matches graphview.LayerDirty.
const DirtyLayerGenerationKind = "dirty"

// ErrDirtySnapshotChanged reports that the checkout moved while its layer was
// being built. The generation that was in flight describes a state that no
// longer exists, so it is superseded rather than published, and the build is
// worth running again against the state the checkout has now.
//
// Re-running is the CALLER's decision, and deliberately so: a checkout under a
// stream of edits can invalidate every build, and a builder that retried on its
// own would spin. The caller knows whether one more attempt is worth it.
var ErrDirtySnapshotChanged = errors.New("indexer: the checkout changed while its layer was building")

// DirtySnapshotChangedError carries the two fingerprints that disagreed, so a
// caller can log what moved without re-sampling.
type DirtySnapshotChangedError struct {
	CheckoutRoot string
	GenerationID int64
	Before       string
	After        string
}

func (e *DirtySnapshotChangedError) Error() string {
	return fmt.Sprintf(
		"indexer: checkout %s changed while generation %d was building (%s -> %s): %v",
		e.CheckoutRoot, e.GenerationID, e.Before, e.After, ErrDirtySnapshotChanged)
}

// Unwrap exposes the sentinel so errors.Is reaches it.
func (e *DirtySnapshotChangedError) Unwrap() error { return ErrDirtySnapshotChanged }

// Retryable reports that one more build against the current state may succeed.
func (e *DirtySnapshotChangedError) Retryable() bool { return true }

// DirtyLayerRequest is one working-tree-layer build.
type DirtyLayerRequest struct {
	// RecomputeDerivedPaths: see BuildRequest.RecomputeDerivedPaths.
	RecomputeDerivedPaths []string
	// deferEnrichment: see BuildRequest.deferEnrichment.
	deferEnrichment bool
	// followupPaths makes the build the enrichment follow-up
	// (enrichment_followup.go): these repository-relative paths join the
	// change set as modified even when their input equals the parent's, and
	// the build re-derives them with enrichment on.
	followupPaths []string
	// Identity names the generation. GenerationKind, TreeOID,
	// ProvenanceCommitOID and LowerViewFingerprint are stamped by the builder
	// from the dirty sample, so two builds of the same working-tree state
	// coalesce onto one generation instead of racing.
	Identity GenerationIdentity

	// Base is the reader for the layer beneath — the checkout's commit
	// generation composed over the corpus. The affected closure is computed
	// against it, so a dependent of a dirty file is found in the committed
	// state the working tree diverged from.
	Base LayerBase

	// CheckoutRoot is the working tree the layer describes.
	CheckoutRoot string

	RepoPrefix  string
	WorkspaceID string
	ProjectID   string

	// buildBarrier is a test seam: it runs after the payload is written and
	// before the checkout is re-sampled, which is exactly the window the
	// fingerprint check exists to close. nil in production.
	buildBarrier func()

	// stamped, when non-nil, receives the identity this build actually
	// stamped from its OWN sample, on every attempt.
	//
	// It is not a seam: the coordinator files the built generation in its
	// working-tree reuse cache under the key this renders, and it has to be
	// the build's key rather than the one the coordinator's earlier sample
	// would render. The two samples are taken at different instants, and a
	// tree that moves between them would otherwise file the generation under
	// a key its own row does not render — an entry no lookup can ever hit,
	// occupying a slot that would have held a real one. The retry loop
	// overwrites it per attempt, so the value after a successful return is
	// the identity of the generation that was published.
	stamped *GenerationIdentity

	// Sampler, when set, is the checkout's own working-copy sampler. The build
	// samples through it instead of discovering the worktree and hashing every
	// dirty file afresh: it carries the resolved HEAD tree and the digest memo
	// of quiet files, so a sample costs its git status and the young files
	// only. nil samples with gitstate.SampleDirty.
	Sampler *gitstate.DirtySampler

	// before, when set, is the sample the build's change set and identity come
	// from: the caller's own sample of the same cycle, taken after every
	// ticket the build serves arrived. The pre-publish fence still takes a
	// fresh sample. nil samples first.
	before *gitstate.DirtySnapshot

	// parent, when > 0, is the published working-tree generation this build is
	// a delta over: Base reads its composed view and Identity.BaseGenerationID
	// names it. parentManifest is its chain's resolved input manifest and
	// parentDepth its chain depth. The build plans only the paths whose
	// manifest entry differs from the parent's, writes the delta manifest, and
	// refuses with a *DirtyChainFallbackError when the delta must not be used.
	parent         int64
	parentManifest resolvedManifest
	parentDepth    int

	// chainFallbackReason is the reason a chained attempt for this state was
	// refused, carried into the direct build that replaces it so the report
	// says why the build went direct.
	chainFallbackReason string

	// baseCensus, when non-nil, is the language census of the committed state
	// beneath the working tree; the semantic admission floor is then judged
	// against the checkout's whole language surface (EnrichmentStage.
	// BaseCensus) rather than this build's own files.
	baseCensus map[string]int
	// baseCensusFunc supplies baseCensus lazily (EnrichmentStage.
	// BaseCensusFunc): the floor check calls it only when the build's own
	// files and the parent chain leave an enrichable language below the
	// floor. A coordinator with chaining on sets it.
	baseCensusFunc func(context.Context) (map[string]int, error)
	// baseOpen is how long the caller took to open the layer below (Base),
	// reported as the plan's first preparation stage.
	baseOpen time.Duration

	// importLarge imports a change set past importInteractivePaths file by
	// file (checkout_import.go): this build carries importBatchFiles of it
	// over its parent, and the next cycle carries the next file. It is the
	// coordinator's choice, never the builder's default: a caller that asks
	// for one generation of the whole state (a direct build a test composes a
	// chain over) gets exactly that, as one delta. The import is judged on
	// the change set this build actually carries, so a delta over a parent
	// that already covers the working tree's dirty set stays one delta
	// however large the dirty set is.
	importLarge bool
	// priorPartialFingerprint identifies the previous import batch even if the planner refused its parent.
	priorPartialFingerprint string
	// narrowMotion, when set, is told the paths a batched build actually
	// builds, so the caller's movement abort watches those rather than the
	// whole dirty set: a change elsewhere does not touch what this
	// generation claims.
	narrowMotion func(paths []string)

	// semanticMotion arms verified movement cancellation only while the
	// unbounded working-copy enrichment call runs, against this exact sample.
	semanticMotion func(gitstate.DirtySnapshot) func(error)
}

// DirtyChainFallbackError reports that a working-tree build over a
// working-tree parent refused to use the delta: the state has to be built
// direct over the commit generation instead. Nothing was written. Reason is
// one of the fallback reason codes (dirty_chain_manifest.go).
type DirtyChainFallbackError struct {
	Parent int64
	Reason string
}

func (e *DirtyChainFallbackError) Error() string {
	return fmt.Sprintf("indexer: working-tree build over generation %d falls back direct: %s", e.Parent, e.Reason)
}

// StampDirtyLayerIdentity fills in the four fields of a working-tree layer's
// identity that are a function of the sample it is built from, and nothing
// else.
//
// It exists because two callers have to agree on them exactly. BuildDirtyLayer
// stamps them from its OWN sample, so a caller cannot name one working-tree
// state and build another; the coordinator's reuse cache has to render the
// same identity from the sample it took to decide whether to build at all. Two
// separate copies of "which fields the builder stamps" would drift, and the
// drift would show up as a reuse cache that silently never hits — or, worse,
// as a key that claims two different working trees are the same build. There
// is one definition, and it is here, beside the builder that owns it.
//
// The content fingerprint is the lower view: a dirty layer's lower view IS the
// working tree it was read from, and the fingerprint is what identifies it.
func StampDirtyLayerIdentity(identity GenerationIdentity, snap gitstate.DirtySnapshot) GenerationIdentity {
	identity.GenerationKind = DirtyLayerGenerationKind
	identity.TreeOID = snap.HeadTree
	identity.ProvenanceCommitOID = snap.HeadCommit
	identity.LowerViewFingerprint = snap.Fingerprint
	return identity
}

// BuildDirtyLayer builds the sparse generation that turns a checkout's
// committed content into what is on disk right now.
//
// The checkout is sampled twice. The first sample supplies the change set, the
// content fingerprint that identifies the layer, and the commit the working
// tree diverged from. The second runs after the payload is complete and before
// it is published: if the fingerprints disagree, some part of the payload was
// read from a state the rest of it does not describe, and publishing it would
// make a torn read look like a coherent view of the checkout. Such a
// generation is superseded and the build reports a retryable error — unless
// the bytes the delta parsed prove the payload is the first sample's
// (buildContentProof): then it is published under that sample, which the
// checkout really was in, and the report says the working copy has moved on.
func (b *SparseGenerationBuilder) BuildDirtyLayer(
	ctx context.Context,
	req DirtyLayerRequest,
) (int64, BuildReport, error) {
	if req.CheckoutRoot == "" {
		return 0, BuildReport{}, errors.New("indexer: dirty layer build needs a checkout root")
	}
	if req.parent > 0 && req.Identity.BaseGenerationID != req.parent {
		return 0, BuildReport{}, fmt.Errorf(
			"indexer: working-tree build over parent %d names base generation %d", req.parent, req.Identity.BaseGenerationID)
	}
	walMark := b.Store.WALWriteMark()
	var prepare []GenerationPhase
	if req.baseOpen > 0 {
		prepare = append(prepare, GenerationPhase{Name: "prepare_base_view", Duration: req.baseOpen})
	}
	clock := newPhaseClock(&prepare)
	var before gitstate.DirtySnapshot
	var err error
	switch {
	case req.before != nil:
		before = *req.before
	case req.Sampler != nil:
		before, err = req.Sampler.Sample(ctx)
	default:
		before, err = gitstate.SampleDirty(ctx, req.CheckoutRoot)
	}
	if err != nil {
		return 0, BuildReport{}, fmt.Errorf("indexer: sample %s: %w", req.CheckoutRoot, err)
	}
	target, err := source.NewFilesystemSource(req.CheckoutRoot)
	if err != nil {
		return 0, BuildReport{}, fmt.Errorf("indexer: open checkout %s: %w", req.CheckoutRoot, err)
	}
	defer target.Close() //nolint:errcheck // the source is read-only; a close failure cannot lose work
	clock.lap("prepare_sample")

	identity := StampDirtyLayerIdentity(req.Identity, before)

	policy := b.dirtyManifestPolicyDigest(identity)
	var (
		changes  []LayerPathChange
		manifest *generationInputManifest
		reused   int
		// next is the full resolved state the sample describes.
		next resolvedManifest
	)
	if req.parent > 0 {
		// A delta over the parent: plan only the paths whose admitted input
		// differs from the parent chain's resolved manifest, and record exactly
		// that difference as this generation's manifest.
		admit := chainManifestAdmitter(req.parentManifest, before, b.manifestAdmitter(req.CheckoutRoot, target))
		nextMeta, nextEntries := admittedManifest(before, admit, policy)
		next = resolvedFromFull(nextMeta, nextEntries)
		headHolds, err := dirtyChainHeadHolds(ctx, req.CheckoutRoot, before, req.parentManifest, next)
		if errors.Is(err, errHeadInsideSubmodule) {
			return 0, BuildReport{}, &DirtyChainFallbackError{Parent: req.parent, Reason: dirtyChainFallbackSymlinkOrSubmoduleChanged}
		}
		if err != nil {
			return 0, BuildReport{}, err
		}
		delta, reason := planDelta(req.parentManifest, next, headHolds)
		if reason != "" {
			return 0, BuildReport{}, &DirtyChainFallbackError{Parent: req.parent, Reason: reason}
		}
		changes = delta
		entries := manifestDeltaEntries(req.parentManifest, next)
		manifest = &generationInputManifest{
			meta: store_sqlite.InputManifestMeta{
				ManifestVersion: store_sqlite.InputManifestVersion,
				IsFull:          false,
				EntryCount:      len(entries),
				PolicyDigest:    policy,
			},
			entries: entries,
		}
		reused = reusedParentPaths(req.parentManifest, delta)
	} else {
		changes, err = dirtyLayerChangesContext(ctx, before)
		if err != nil {
			return 0, BuildReport{}, err
		}
		// The generation records the full admitted-input manifest of the same
		// sample its change set and fingerprint come from, so a later build
		// can diff against it. It changes nothing this build plans or
		// publishes.
		meta, entries := admittedManifest(before, b.manifestAdmitter(req.CheckoutRoot, target), policy)
		manifest = &generationInputManifest{meta: meta, entries: entries}
		next = resolvedFromFull(meta, entries)
	}
	clock.lap("prepare_manifest")
	if len(req.followupPaths) > 0 {
		changes = withFollowupPaths(changes, req.followupPaths, target)
	}
	presentClaims := make(map[string]struct{}, len(changes))
	for _, change := range changes {
		if change.Kind != LayerPathDeleted {
			presentClaims[change.Path] = struct{}{}
		}
	}
	changes, err = dirtyLayerDiskTruthContext(ctx, changes, target)
	if err != nil {
		return 0, BuildReport{}, err
	}
	// A present claim the working copy no longer held when it was checked
	// above is published as a deletion: a read of the working copy after the
	// sample, recorded in the proof below.
	var demoted []string
	for _, change := range changes {
		if _, claimed := presentClaims[change.Path]; claimed && change.Kind == LayerPathDeleted {
			demoted = append(demoted, change.Path)
		}
	}
	// A submodule that is gone takes every file under it along, and git names
	// only the gitlink. A delta over a parent never gets here with a newly
	// gone one (admittedManifest makes it opaque, so the build goes direct),
	// and one the parent already covers is masked by the parent.
	gone := goneSubmodules(before)
	if len(gone) > 0 && req.parent == 0 {
		masked, err := goneSubmoduleFiles(ctx, req.Base, req.RepoPrefix, gone, changes, target)
		if err != nil {
			return 0, BuildReport{}, err
		}
		for _, p := range masked {
			changes = append(changes, LayerPathChange{Path: p, Kind: LayerPathDeleted})
		}
		sort.Slice(changes, func(i, j int) bool { return changes[i].Path < changes[j].Path })
		demoted = append(demoted, masked...)
	}
	clock.lap("prepare_disk_truth")
	// A change set past the interactive bound is imported: this generation
	// carries the first file of the change set over its parent and says so
	// (a partial identity, a manifest describing exactly commit + what it
	// built), and the next cycle carries the next file over it as an ordinary
	// chained delta. Each link is short, preemptible between links, and never
	// lost to a yield or a movement abort of a later one.
	remaining := 0
	continueImport := req.priorPartialFingerprint != "" && (req.parent > 0 || req.chainFallbackReason == dirtyChainFallbackDependencyManifestChanged)
	// The files of a gone submodule are in the change set but not in the
	// manifest an import tracks its progress by, so such a state is built whole.
	importBatch := req.importLarge && len(gone) == 0 && (len(changes) > importInteractivePaths || continueImport)
	if importBatch && req.parent == 0 {
		// Git still reports staged paths whose working bytes match HEAD.
		changes = slices.DeleteFunc(changes, func(change LayerPathChange) bool {
			_, dirty := next.entry(change.Path)
			return !dirty
		})
	}
	proof := newBuildContentProof(req.CheckoutRoot, before)
	var resolution *resolutionInputs
	var importPrefix string
	partialParent := req.parent > 0 && strings.HasPrefix(req.parentManifest.fingerprint, "partial:")
	if partialParent || (importBatch && len(changes) > importBatchFiles) {
		resolution, err = importResolutionInputs(ctx, req, changes, before, proof)
		if err != nil {
			return 0, BuildReport{}, err
		}
		resolutionDigest := "none"
		if resolution != nil {
			resolutionDigest = resolution.digest
		}
		importPrefix = next.importDependencyPrefix() + resolutionDigest + ":"
		if partialParent && !strings.HasPrefix(req.parentManifest.fingerprint, importPrefix) {
			return 0, BuildReport{}, &DirtyChainFallbackError{Parent: req.parent, Reason: dirtyChainFallbackDependencyManifestChanged}
		}
	}
	if importBatch {
		if batch := selectWorkingTreeBatch(changes, importBatchFiles); len(batch) < len(changes) {
			remaining = len(changes) - len(batch)
			changes = batch
			// A direct restart on the same sample and policy would replay the import from its first file.
			target := sha256.Sum256([]byte(before.Fingerprint + ":" + policy))
			targetPrefix := importPrefix + hex.EncodeToString(target[:]) + ":"
			if req.parent == 0 && req.chainFallbackReason != "" && strings.HasPrefix(req.priorPartialFingerprint, targetPrefix) {
				return 0, BuildReport{}, fmt.Errorf("indexer: working-tree import cannot advance on unchanged inputs: %s", req.chainFallbackReason)
			}
			manifest, identity.LowerViewFingerprint = partialWorkingTreeManifest(req.parent > 0, req.parentManifest, next, batch, policy, targetPrefix)
			if req.narrowMotion != nil {
				paths := make([]string, 0, len(batch))
				for _, change := range batch {
					paths = append(paths, change.Path)
				}
				req.narrowMotion(paths)
			}
		}
	}
	if req.stamped != nil {
		*req.stamped = identity
	}
	// A delta over a parent is judged for semantic enrichment by the census of
	// the whole working-tree state, as a direct build of it would be; only
	// read when a semantic manager could use it.
	var chainCensus map[string]map[string]int
	var baseCensus map[string]int
	var baseCensusFunc func(context.Context) (map[string]int, error)
	if b.Semantic != nil {
		if req.parent > 0 {
			chainCensus = dirtyChainLanguageCensus(ctx, b.Store, req.parent, req.RepoPrefix)
		}
		baseCensus, baseCensusFunc = req.baseCensus, req.baseCensusFunc
	}
	clock.lap("prepare_chain_census")

	var enrich *EnrichmentStage
	if !req.deferEnrichment {
		// The working-tree layer is the one generation whose root is a
		// directory a language server can be rooted at, and the one whose
		// content nothing else on disk holds. Whether the stage actually
		// runs is the enrichment manager's call — the build only says it has
		// a working copy to offer. A deferred build offers none: its
		// follow-up does (enrichment_followup.go).
		enrich = &EnrichmentStage{
			CheckoutID:     identity.CheckoutID,
			Fingerprint:    identity.LowerViewFingerprint,
			ChainCensus:    chainCensus,
			BaseCensus:     baseCensus,
			BaseCensusFunc: baseCensusFunc,
		}
	}
	// The bytes the delta parses, which the fence confirms the payload by
	// (buildContentProof); outpaced is set when it published the sample
	// although the working copy had moved past it.
	for _, rel := range demoted {
		proof.recordRead(proof.abs(rel), nil, fs.ErrNotExist)
	}
	outpaced := false
	generationID, report, err := b.buildWorkingTreeLayer(ctx, BuildRequest{
		Identity:        identity,
		importBatch:     importBatch,
		deltaResolution: resolution,
		samplePinned:    true,
		contentProof:    proof,
		semanticMotion: func() func(error) {
			if req.semanticMotion != nil {
				return req.semanticMotion(before)
			}
			return func(error) {}
		},
		prePublishBarrier: req.buildBarrier,
		importReadSetReady: func(ctx context.Context) bool {
			if req.Sampler == nil {
				return false
			}
			verdict, err := req.Sampler.ConfirmReadSet(ctx, before, nil, nil)
			return err == nil && verdict.Confirmed
		},
		prePublishRecheck: func(ctx context.Context) (bool, error) {
			if prepublishSampleWanted(ctx) {
				return false, nil
			}
			set, ok := buildReadSetFrom(ctx)
			if !ok || req.Sampler == nil {
				return false, nil
			}
			verdict, err := req.Sampler.ConfirmReadSet(ctx, before, set.files, set.dirs)
			return verdict.Confirmed && !prepublishSampleWanted(ctx), err
		},
		RecomputeDerivedPaths: req.RecomputeDerivedPaths,
		deferEnrichment:       req.deferEnrichment,
		followup:              len(req.followupPaths) > 0,
		// A delta over a parent stands on the parent's dirty chain: its
		// per-stack caches are the commit stack's, with the chain composed
		// per read (edit_delta_contract_cache.go).
		Base:        withChainDepth(req.Base, req.parent, req.parentDepth),
		Target:      target,
		Changes:     changes,
		RootPath:    req.CheckoutRoot,
		RepoPrefix:  req.RepoPrefix,
		WorkspaceID: req.WorkspaceID,
		ProjectID:   req.ProjectID,
		Enrich:      enrich,
		PrePublish: func(ctx context.Context, generationID int64) error {
			var err error
			outpaced, err = b.confirmDirtyBuildInputs(ctx, req.Sampler, req.CheckoutRoot, generationID, before, proof)
			return err
		},
		inputManifest: manifest,
		// The sample this build describes answers HEAD and the dirty bit
		// the pass stamps; asking git again would be a second sample.
		headProvenance: dirtyHeadProvenance(before),
	})
	report.PlanSteps = append(prepare, report.PlanSteps...)
	report.BatchRemaining = remaining
	report.outpacedSample = outpaced && err == nil && generationID > 0
	report.dirtySample = before
	report.WAL = store_sqlite.WALWrittenBetween(walMark, b.Store.WALWriteMark())
	b.logWorkingTreeBuild(req, generationID, report, err)
	report.ChainFallbackReason = req.chainFallbackReason
	report.ChainDepth = 1
	if req.parent > 0 {
		report.ParentGenerationID = req.parent
		report.ChainDepth = req.parentDepth + 1
	}
	if report.Work != nil {
		report.Work.ParentGenerationID = report.ParentGenerationID
		report.Work.ChainDepth = report.ChainDepth
		report.Work.ManifestEntriesWritten = report.ManifestEntriesWritten
		report.Work.ReusedPriorPayloadFiles = reused
		report.Work.noteChainFallback(req.chainFallbackReason)
	}
	return generationID, report, err
}

// dirtyChainLanguageCensus is the per-file language census of a working-tree
// chain, top first: each generation's own node counts (a generation-scoped
// grouped projection, no node decoding), the newest generation winning per
// file. It walks at most maxChainWalkDepth working-tree generations and stops
// at the first row that is not one.
func dirtyChainLanguageCensus(ctx context.Context, store *store_sqlite.Store, top int64, repoPrefix string) map[string]map[string]int {
	census := map[string]map[string]int{}
	if store == nil {
		return census
	}
	catalog := store.Catalog()
	id := top
	for depth := 0; id > 0 && depth < maxChainWalkDepth; depth++ {
		row, found, err := catalog.GetViewGeneration(ctx, id)
		if err != nil || !found || row.GenerationKind != DirtyLayerGenerationKind {
			break
		}
		generation := map[string]map[string]int{}
		for _, count := range graph.ReadRepoLanguageFileCounts(store.AtGeneration(id), []string{repoPrefix}) {
			if count.Language == "" || count.Count <= 0 {
				continue
			}
			if generation[count.FilePath] == nil {
				generation[count.FilePath] = map[string]int{}
			}
			generation[count.FilePath][count.Language] += count.Count
		}
		for file, languages := range generation {
			if _, newer := census[file]; !newer {
				census[file] = languages
			}
		}
		id = row.BaseGenerationID
	}
	return census
}

// reusedParentPaths counts the parent chain's working-tree paths a delta
// leaves alone: their payload is the parent's, read through the composed view
// and never parsed or written again.
func reusedParentPaths(parent resolvedManifest, delta []LayerPathChange) int {
	touched := 0
	for _, change := range delta {
		if _, dirty := parent.entry(change.Path); dirty {
			touched++
		}
	}
	return parent.dirtyCount() - touched
}

// chainManifestAdmitter reuses the parent's recorded admission for a path whose
// bytes and mode are unchanged — same bytes under the same policy digest get
// the same verdict — and asks the builder's own admission for anything else.
// It keeps the admission work of a delta build proportional to what changed.
func chainManifestAdmitter(parent resolvedManifest, snap gitstate.DirtySnapshot, admit manifestAdmitFunc) manifestAdmitFunc {
	contents := make(map[string]gitstate.DirtyContent, len(snap.Contents))
	for _, content := range snap.Contents {
		contents[path.Clean(content.Path)] = content
	}
	return func(p string) store_sqlite.InputManifestAdmission {
		if prior, ok := parent.entry(p); ok && prior.State == store_sqlite.InputManifestPresent {
			if content, sampled := contents[p]; sampled && prior.Mode == content.Mode && prior.ContentSHA256 == content.SHA256 {
				return prior.Admission
			}
		}
		if admit == nil {
			return store_sqlite.InputManifestAdmitted
		}
		return admit(p)
	}
}

// dirtyChainHeadHolds answers planDelta's HEAD-membership question for the
// paths whose entry differs between the parent's resolved manifest and next.
//
// Most answers come from the sample itself: a path sampled absent differs from
// HEAD, so HEAD holds it; a path sampled equal to HEAD holds it exactly when
// it has bytes; a path git reports only as modified is in HEAD, and one it
// reports only as added or untracked is not. The rest — a path that left the
// sample (it is back at its committed state, whether or not HEAD holds it)
// and a path with conflicting status records — are asked of the HEAD tree in
// one git call. Nothing is inferred: a wrong answer here would turn an undo
// into a stale payload or a missing file.
func dirtyChainHeadHolds(
	ctx context.Context, root string, snap gitstate.DirtySnapshot, parent, next resolvedManifest,
) (func(string) bool, error) {
	known := make(map[string]bool)
	kinds := make(map[string][]gitstate.DirtyKind)
	for _, entry := range snap.Entries {
		clean := path.Clean(entry.Path)
		kinds[clean] = append(kinds[clean], entry.Kind)
	}
	for _, content := range snap.Contents {
		clean := path.Clean(content.Path)
		switch {
		case content.State == gitstate.DirtyContentAbsent && !content.HeadEqual:
			known[clean] = true
		case content.HeadEqual:
			known[clean] = content.State == gitstate.DirtyContentPresent
		case content.State == gitstate.DirtyContentPresent:
			if held, ok := headHoldsFromKinds(kinds[clean]); ok {
				known[clean] = held
			}
		}
	}
	var ask []string
	consider := func(p string) {
		if _, ok := known[p]; ok {
			return
		}
		pe, pDirty := parent.entry(p)
		ne, nDirty := next.entry(p)
		if pDirty && nDirty && manifestEntriesEqual(pe, ne) {
			return
		}
		known[p] = false
		ask = append(ask, p)
	}
	for p := range parent.entries {
		consider(p)
	}
	for p := range next.entries {
		consider(p)
	}
	if len(ask) > 0 {
		sort.Strings(ask)
		held, err := gitstate.TreeHoldsPaths(ctx, root, snap.HeadTree, ask)
		if err != nil {
			return nil, fmt.Errorf("indexer: read HEAD membership for a working-tree delta: %w", err)
		}
		for _, p := range ask {
			if !held[p] && underDirtySubmodule(p, snap) {
				return nil, fmt.Errorf("%w: %s", errHeadInsideSubmodule, p)
			}
			known[p] = held[p]
		}
	}
	return func(p string) bool { return known[p] }, nil
}

// errHeadInsideSubmodule means HEAD membership was asked of a path inside a
// submodule. The superproject's tree holds only the gitlink, so its "no" is not
// an answer: reading it as one would keep a submodule file hidden that was
// deleted and put back while another of its files is still dirty.
var errHeadInsideSubmodule = errors.New("indexer: HEAD membership of a submodule path is not in the superproject tree")

// underDirtySubmodule reports whether p lies in a submodule the sample reports.
func underDirtySubmodule(p string, snap gitstate.DirtySnapshot) bool {
	for _, entry := range snap.Entries {
		if entry.Submodule && strings.HasPrefix(p, path.Clean(entry.Path)+"/") {
			return true
		}
	}
	return false
}

// goneSubmodules lists the submodules of HEAD the sample reports as deleted
// or as replaced by a file: `git rm` (staged, not committed yet), a directory
// removed by hand, or the source side of a move.
func goneSubmodules(snap gitstate.DirtySnapshot) []string {
	var gone []string
	present := make(map[string]bool)
	for _, content := range snap.Contents {
		present[content.Path] = content.State == gitstate.DirtyContentPresent
	}
	for _, entry := range snap.Entries {
		if entry.Submodule && (entry.Kind == gitstate.DirtyDeleted || present[entry.Path]) {
			gone = append(gone, path.Clean(entry.Path))
		}
	}
	return gone
}

// goneSubmoduleFiles lists the files the layer below holds under the gone
// submodules, that changes does not name and the checkout really lacks. The
// submodule cannot be listed anymore, so its files come from the admitted
// inventory of the layer below; the checkout confirms each one, so content that
// stayed (`git rm --cached`) or took the submodule's place keeps its rows.
func goneSubmoduleFiles(ctx context.Context, base graph.Reader, repoPrefix string, gone []string, changes []LayerPathChange, target source.ContentSource) ([]string, error) {
	var files []string
	for _, change := range appendUnresolvedBaseDeletions(slices.Clone(changes), base, repoPrefix, gone)[len(changes):] {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		if _, err := target.Stat(change.Path); errors.Is(err, source.ErrNotInSource) {
			files = append(files, change.Path)
		}
	}
	return files, nil
}

// headHoldsFromKinds reads HEAD membership off git's status records for one
// present path when they agree: modified-family records mean HEAD holds it,
// added or untracked records mean it does not. Mixed records (a staged delete
// beside an untracked copy, say) are not answered.
func headHoldsFromKinds(kinds []gitstate.DirtyKind) (bool, bool) {
	if len(kinds) == 0 {
		return false, false
	}
	held, lacks := 0, 0
	for _, kind := range kinds {
		switch kind {
		case gitstate.DirtyModified, gitstate.DirtyModeChanged, gitstate.DirtySymlinkChanged:
			held++
		case gitstate.DirtyAdded, gitstate.DirtyUntracked:
			lacks++
		default:
			return false, false
		}
	}
	switch {
	case held > 0 && lacks == 0:
		return true, true
	case lacks > 0 && held == 0:
		return false, true
	default:
		return false, false
	}
}

// confirmDirtySnapshotWith re-samples the checkout — through the checkout's
// own sampler when one is given — and refuses the publish when the state
// moved. The sample is always a new one: it is the fence that proves the
// payload describes a state that still exists after it was written. A sample
// that cannot be taken at all is refused too: an unavailable snapshot carries
// no information, and reading its empty entry list as "nothing changed" would
// publish exactly the torn generation the check exists to stop.
func (b *SparseGenerationBuilder) confirmDirtySnapshotWith(
	ctx context.Context,
	sampler *gitstate.DirtySampler,
	root string,
	generationID int64,
	before string,
) error {
	after, err := b.sampleDirtyAfterBuild(ctx, sampler, root, generationID, before)
	if err != nil || after.Fingerprint == before {
		return err
	}
	return b.tearDirtySnapshot(ctx, root, generationID, before, after.Fingerprint)
}

// sampleDirtyAfterBuild is confirmDirtySnapshotWith's new sample. A sample
// that cannot be taken tears the generation and is the error. A sample the
// working tree moved under (gitstate's sampling fences refused it) is proof
// that the tree has left before: it tears the generation with the retryable
// DirtySnapshotChangedError, as a sample that differs would, not as a failure.
func (b *SparseGenerationBuilder) sampleDirtyAfterBuild(
	ctx context.Context,
	sampler *gitstate.DirtySampler,
	root string,
	generationID int64,
	before string,
) (gitstate.DirtySnapshot, error) {
	var after gitstate.DirtySnapshot
	var err error
	if sampler != nil {
		after, err = sampler.Sample(ctx)
	} else {
		after, err = gitstate.SampleDirty(ctx, root)
	}
	if err != nil {
		if workingTreeMovedWhileSampling(err) && ctx.Err() == nil {
			return after, b.tearDirtySnapshot(ctx, root, generationID, before, heldBySample)
		}
		cause := fmt.Errorf("indexer: re-sample %s: %w", root, err)
		if torn := b.tear(ctx, generationID, generationFailureReason(ctx, cause, cause.Error())); torn != nil {
			return after, fmt.Errorf("%w (tear: %v)", cause, torn)
		}
		return after, cause
	}
	return after, nil
}

// tearDirtySnapshot refuses the publish of a generation whose sample before
// the working copy has left for after: it tears the generation and returns
// the retryable DirtySnapshotChangedError.
func (b *SparseGenerationBuilder) tearDirtySnapshot(ctx context.Context, root string, generationID int64, before, after string) error {
	changed := &DirtySnapshotChangedError{
		CheckoutRoot: root,
		GenerationID: generationID,
		Before:       before,
		After:        after,
	}
	if torn := b.tear(ctx, generationID, changed.Error()); torn != nil {
		return fmt.Errorf("%w (tear: %v)", changed, torn)
	}
	return changed
}

// dirtyLayerChanges maps a dirty sample onto the layer's change vocabulary.
//
// An untracked path is an add: the layer's job is to describe what a reader
// sees on disk, and git's distinction between "staged but new" and "not staged
// at all" is about the index, not about the content. A rename destination is an
// add for the same reason, and its vanished source arrives as its own delete
// entry, so nothing has to read OldPath. Mode and symlink flips are content
// changes to a path present on both sides — modified. Submodule entries are
// skipped: a content source serves files and symlinks only, and a submodule
// pointer is neither. The files of a submodule that is gone are added from the
// layer below instead (goneSubmoduleFiles).
//
// The mapping reads git's vocabulary alone and can therefore call a path
// present that the working tree no longer holds — dirtyLayerDiskTruth settles
// those against the checkout afterwards.
func dirtyLayerChanges(snap gitstate.DirtySnapshot) []LayerPathChange {
	changes, _ := dirtyLayerChangesContext(context.Background(), snap)
	return changes
}

func dirtyLayerChangesContext(ctx context.Context, snap gitstate.DirtySnapshot) ([]LayerPathChange, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	byPath := make(map[string]LayerChangeKind, len(snap.Entries))
	for _, entry := range snap.Entries {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		if entry.Submodule || entry.Path == "" {
			continue
		}
		clean := path.Clean(entry.Path)
		var kind LayerChangeKind
		switch entry.Kind {
		case gitstate.DirtyAdded, gitstate.DirtyUntracked, gitstate.DirtyRenamedFrom:
			kind = LayerPathAdded
		case gitstate.DirtyDeleted:
			kind = LayerPathDeleted
		case gitstate.DirtyModified, gitstate.DirtyModeChanged, gitstate.DirtySymlinkChanged:
			kind = LayerPathModified
		default:
			continue
		}
		// One path can carry more than one entry — staged and unstaged halves
		// of the same change, or a delete followed by a rename onto the same
		// name. A present claim wins over a deletion, because the target
		// source is the working tree and it is what the reader will see.
		if existing, seen := byPath[clean]; seen && existing != LayerPathDeleted {
			continue
		}
		byPath[clean] = kind
	}
	changes := make([]LayerPathChange, 0, len(byPath))
	for p, kind := range byPath {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		changes = append(changes, LayerPathChange{Path: p, Kind: kind})
	}
	sort.Slice(changes, func(i, j int) bool { return changes[i].Path < changes[j].Path })
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	return changes, nil
}

// dirtyLayerDiskTruth rewrites a present claim into a deletion when the
// checkout does not hold the path.
//
// git's two status columns can call one path present and gone at the same
// time. `git add f` followed by `rm f` reports "AD"; a staged modification
// whose file was then removed reports "MD"; a staged rename whose destination
// was removed reports the destination as a rename. gitstate emits one entry
// per record and lets the staged column decide, so all three arrive here as a
// present claim for a path that is not on disk.
//
// The disk wins, because the layer describes what a reader sees there and what
// a reader sees at such a path is nothing. Passing the claim through instead
// would refuse the whole build — planFileSet reads a present claim the target
// cannot serve as a caller whose diff contradicts its own content — and the
// refusal would repeat on every retry until the user staged the deletion.
// `git add f && rm f` is a legal state an agent reaches routinely; it is not
// a contradiction for the builder to report.
//
// Only "the target does not hold it" demotes. Any other stat failure is left
// for planFileSet to refuse: an unreadable path is a broken read rather than
// an absent file, and turning one into a delete mask would hide the layer
// below behind a permissions error.
func dirtyLayerDiskTruth(changes []LayerPathChange, target source.ContentSource) []LayerPathChange {
	changes, _ = dirtyLayerDiskTruthContext(context.Background(), changes, target)
	return changes
}

func dirtyLayerDiskTruthContext(
	ctx context.Context,
	changes []LayerPathChange,
	target source.ContentSource,
) ([]LayerPathChange, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	for i := range changes {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		if changes[i].Kind == LayerPathDeleted {
			continue
		}
		_, statErr := target.Stat(changes[i].Path)
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		if errors.Is(statErr, source.ErrNotInSource) {
			changes[i].Kind = LayerPathDeleted
		}
	}
	return changes, nil
}

// logWorkingTreeBuild records one line per working-tree build with where its
// wall time went: the preparation and closure stages of the plan, the
// physical phases, and the sizes that drive them (closure, dependents,
// declared context, parser inputs, pass payload). It is the attribution a
// live daemon gives without a profiler attached.
func (b *SparseGenerationBuilder) logWorkingTreeBuild(req DirtyLayerRequest, generationID int64, report BuildReport, err error) {
	if b == nil || b.Logger == nil {
		return
	}
	fields := []zap.Field{
		zap.Any("prepublish_store_io", report.PrepublishIO),
		zap.String("checkout", req.Identity.CheckoutID),
		zap.Int64("generation", generationID),
		zap.Int64("parent", req.parent),
		zap.String("chain_fallback", req.chainFallbackReason),
		zap.Int("batch_remaining", report.BatchRemaining),
		zap.Bool("coalesced", report.Coalesced),
		zap.Float64("plan_ms", float64(report.PlanningDuration.Microseconds())/1000),
		zap.Float64("duration_ms", float64(report.Duration.Microseconds())/1000),
		zap.Int("changed", report.ChangedFiles+report.AddedFiles+report.DeletedFiles),
		zap.Int("closure", report.ClosureFiles),
		zap.Int("dependents", len(report.ClosureDependentPaths)),
		zap.Int("declared", len(report.ClosureDeclaredPaths)),
		zap.Strings("dependent_paths", firstPaths(report.ClosureDependentPaths, 12)),
		zap.Bool("wal_valid", report.WAL.Valid),
		zap.Int64("wal_frames", report.WAL.Frames),
		zap.Int64("wal_bytes", report.WAL.Bytes),
		zap.Bool("wal_reset", report.WAL.Reset),
	}
	if report.ClosureCap > 0 {
		fields = append(fields, closureCapLogFields(report)...)
	}
	fields = append(fields, phaseFields("plan_", report.PlanSteps)...)
	fields = append(fields, phaseFields("pass_", report.PassSteps)...)
	if w := report.Work; w != nil {
		fields = append(fields,
			zap.Int("parser_inputs", w.ParserInputs),
			zap.Int("pass_nodes", w.PassNodes),
			zap.Int("pass_edges", w.PassEdges),
			zap.Int("withheld", w.ContextWithheldFiles),
			zap.Int("retained", w.ContextRetainedFiles))
		fields = append(fields, phaseFields("phase_", w.Phases)...)
	}
	if err != nil {
		fields = append(fields, zap.Error(err))
	}
	b.Logger.Info("indexer: working-tree build phases", fields...)
}

// firstPaths is at most n of paths, for a log line.
func firstPaths(paths []string, n int) []string {
	if len(paths) <= n {
		return paths
	}
	return paths[:n]
}

// dirtyHeadProvenance is the HEAD commit and dirty bit a working-tree sample
// establishes, nil when HEAD is unborn (the pass then asks git as before).
func dirtyHeadProvenance(snap gitstate.DirtySnapshot) *repoHeadProvenance {
	if snap.HeadCommit == "" {
		return nil
	}
	return &repoHeadProvenance{sha: snap.HeadCommit, dirty: len(snap.Entries) > 0}
}

// selectWorkingTreeBatch is the first size changes to import: dependency and
// root manifests first (a module's identity decides how everything else in it
// resolves), then by path, so successive batches of one state are the same.
func selectWorkingTreeBatch(changes []LayerPathChange, size int) []LayerPathChange {
	if len(changes) <= size {
		return changes
	}
	ordered := append([]LayerPathChange(nil), changes...)
	sort.SliceStable(ordered, func(i, j int) bool {
		mi, mj := dependencyManifestPath(ordered[i].Path), dependencyManifestPath(ordered[j].Path)
		if mi != mj {
			return mi
		}
		return ordered[i].Path < ordered[j].Path
	})
	return ordered[:size]
}

// A pending inherited TypeScript config can change how an already imported caller resolves.
func importResolutionInputs(ctx context.Context, req DirtyLayerRequest, changes []LayerPathChange, sample gitstate.DirtySnapshot, proof *buildContentProof) (*resolutionInputs, error) {
	// Eligibility belongs to the checkout; importing a JS path cannot remove it from this sample.
	effective := make([]LayerPathChange, 0, len(sample.Contents))
	for _, content := range sample.Contents {
		if !content.HeadEqual {
			effective = append(effective, LayerPathChange{Path: content.Path})
		}
	}
	possible, err := deltaMayUseAliases(ctx, &BuildRequest{Base: req.Base, RepoPrefix: req.RepoPrefix, Changes: effective})
	if !possible || err != nil {
		return nil, err
	}
	if len(changes) == 0 {
		changes = effective
	}
	paths := make([]string, len(changes))
	for i, change := range changes {
		paths[i] = change.Path
	}
	return checkoutResolutionInputs(req.CheckoutRoot, proof, paths)
}

// partialWorkingTreeManifest is the manifest and identity fingerprint of an
// import link: the state it describes is its parent's (the commit for a
// direct build) with exactly the batch's paths moved to the sample's entries.
// The fingerprint names that state, never the sample's: every freshness and
// reuse check compares it with a whole-checkout fingerprint, so a batch is
// never taken for the working tree it is on its way to.
func partialWorkingTreeManifest(
	chained bool,
	parent, next resolvedManifest,
	batch []LayerPathChange,
	policy, importPrefix string,
) (*generationInputManifest, string) {
	state := resolvedManifest{policy: policy, entries: map[string]store_sqlite.InputManifestEntry{}}
	if chained {
		for p, e := range parent.entries {
			state.entries[p] = e
		}
	}
	for _, change := range batch {
		if e, ok := next.entries[change.Path]; ok {
			state.entries[change.Path] = e
		} else {
			delete(state.entries, change.Path)
		}
	}
	var entries []store_sqlite.InputManifestEntry
	if chained {
		entries = manifestDeltaEntries(parent, state)
	} else {
		entries = make([]store_sqlite.InputManifestEntry, 0, len(state.entries))
		for _, e := range state.entries {
			entries = append(entries, e)
		}
		sort.Slice(entries, func(i, j int) bool { return entries[i].FilePath < entries[j].FilePath })
	}
	paths := make([]string, 0, len(state.entries))
	for p := range state.entries {
		paths = append(paths, p)
	}
	sort.Strings(paths)
	h := sha256.New()
	h.Write([]byte(policy))
	for _, p := range paths {
		e := state.entries[p]
		fmt.Fprintf(h, "\x00%s\x00%s\x00%s\x00%s\x00%s", p, e.State, e.Mode, e.ContentSHA256, e.Admission)
	}
	return &generationInputManifest{
		meta: store_sqlite.InputManifestMeta{
			ManifestVersion: store_sqlite.InputManifestVersion,
			IsFull:          !chained,
			EntryCount:      len(entries),
			PolicyDigest:    policy,
		},
		entries: entries,
	}, importPrefix + hex.EncodeToString(h.Sum(nil))
}

// withFollowupPaths adds the follow-up's owed paths to a change set as
// modified: the tree has not moved, so the plan found nothing to change there,
// but the follow-up re-derives them to enrich them. A path already in the
// change set keeps its own change; one gone from the working copy is left to
// the change set (its deletion is already published).
func withFollowupPaths(changes []LayerPathChange, followup []string, target source.ContentSource) []LayerPathChange {
	have := make(map[string]struct{}, len(changes))
	for _, change := range changes {
		have[change.Path] = struct{}{}
	}
	for _, p := range followup {
		if _, dup := have[p]; dup {
			continue
		}
		if _, err := target.Stat(p); err != nil {
			continue
		}
		have[p] = struct{}{}
		changes = append(changes, LayerPathChange{Path: p, Kind: LayerPathModified})
	}
	sort.Slice(changes, func(i, j int) bool { return changes[i].Path < changes[j].Path })
	return changes
}
