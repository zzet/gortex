package mcp

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"path/filepath"
	"sync"
	"time"

	"github.com/zeebo/blake3"

	"github.com/zzet/gortex/internal/graph"
	"github.com/zzet/gortex/internal/indexer"
	"github.com/zzet/gortex/internal/indexer/source"
	"github.com/zzet/gortex/internal/pathguard"
	"github.com/zzet/gortex/internal/pathkey"
)

const projectedReadBudget = 150 * time.Millisecond

// projectedReadBudgetKey carries a package-internal test override for the
// per-pass 150ms projection allowance. Only package tests set it. A positive
// value replaces projectedReadBudget for that pass; an earlier installed
// deadline still wins.
type projectedReadBudgetKey struct{}

func projectedReadDeadline(ctx context.Context, now time.Time) time.Time {
	budget := projectedReadBudget
	if override, ok := ctx.Value(projectedReadBudgetKey{}).(time.Duration); ok && override > 0 {
		budget = override
	}
	return now.Add(budget)
}

// checkedProjectionReadObserver observes an already physically verified reuse
// before its live-owner check. It supplies no projection or publication authority.
// Only request-scoped lifecycle tests install this optional scheduling observer.
type checkedProjectionReadObserverKey struct{}
type checkedProjectionReadObserver func(context.Context, *projectionEntry)

var errProjectionStorm = errors.New("file projection deferred by queued source storm")

func (s *Server) projectionStormActive(abs string) bool {
	watcher, ok := s.currentWatcher().(interface{ StormActiveForFile(string) bool })
	return ok && watcher.StormActiveForFile(abs)
}

func auditedSourceProjectionMismatch(ctx context.Context, err error) bool {
	if ctx.Err() != nil || projectionBudgetUnavailable(ctx, err) || errors.Is(err, context.Canceled) {
		return false
	}
	allowance, audited := ctx.Value(projectedSourceAllowanceKey{}).(*projectedSourceAllowance)
	if !audited {
		return false
	}
	if allowance.afterFreshness {
		// This policy grants only a complete rebound after a checked canonical
		// retirement of retained facts, not an early unknown-owner retry.
		return false
	}
	// A competing read can replace the same suspect ACK owner with a checked
	// same-byte COW entry before this request borrows it. All audited file
	// reads must restart the whole attempt instead of losing their file layer
	// and serving old base rows. No old facts or reader are rebound in place.
	if errors.Is(err, projectionSuperseded) {
		return true
	}
	return (allowance.tool == "" || allowance.tool == "get_symbol_source" || allowance.tool == "batch_symbols") && errors.Is(err, errProjectionExternalWrite)
}

// Each request retains only the immutable file layers it actually checked in
// its selected checkout. Editor buffers compose above these disk projections.
type requestProjectionKey struct{}

func requestProjectionLayers(ctx context.Context) []graph.OverlayLayerReader {
	layers, _ := ctx.Value(requestProjectionKey{}).([]graph.OverlayLayerReader)
	return layers
}

// ensureProjected reads current admitted bytes without publishing graph/store
// state. Failure is explicit: an old graph must never masquerade as a current
// answer after the checked file could not be projected.
func (s *Server) ensureProjected(ctx context.Context, paths []string) (context.Context, error) {
	if requestReadsCommittedTree(ctx) || !requestViewFromContext(ctx).acceptsBufferOverlay() {
		return ctx, nil
	}
	ctx = withRequestProjectionFacts(ctx)
	if err := validateRequestProjectionStage(ctx, projectionReadInherited); err != nil {
		return ctx, err
	}
	deadline := projectedReadDeadline(ctx, time.Now())
	if original, ok := ctx.Value(projectedSourceDeadlineKey{}).(time.Time); ok && original.Before(deadline) {
		deadline = original
	}
	buildCtx, cancel := context.WithDeadline(ctx, deadline)
	defer cancel()
	layers := append([]graph.OverlayLayerReader(nil), requestProjectionLayers(ctx)...)
	sourceID, _ := ctx.Value(indexedSymbolSourceTargetKey{}).(string)
	for _, graphPath := range paths {
		if err := buildCtx.Err(); err != nil {
			if ctx.Err() != nil {
				return ctx, ctx.Err()
			}
			markRequestProjectionDeferred(ctx, graphPath, "external_write")
			continue
		}
		if editor := OverlayViewFromContext(ctx); editor != nil && editor.LayerReader() != nil && editor.LayerReader().HasFile(graphPath) {
			// This pinned buffer completely owns the file. Disk contributes
			// neither nodes nor edges, so do not read or parse it underneath.
			continue
		}
		borrowed := false
		for _, layer := range layers {
			if layer.HasFile(graphPath) {
				borrowed = true
				break
			}
		}
		if borrowed {
			if !s.hasRequestProjectionFact(ctx, graphPath) {
				return ctx, annotateProjectionReadRefusal(projectionReadBorrowed, projectionOwnerFactUnavailable, projectionSuperseded)
			}
			// Candidate enumeration and hydration must keep one immutable
			// selection. Supersession was refused above; never append a newer
			// same-file layer beneath already selected older candidates.
			continue
		}
		idx, rel := s.indexerForRelCtx(ctx, graphPath)
		if idx == nil {
			continue
		}
		abs, err := s.resolveGraphPath(ctx, graphPath)
		if err != nil {
			return ctx, err
		}
		entry, err := s.projectCurrentTrackedFile(buildCtx, ctx, abs, graphPath, rel)
		if err != nil {
			retainPredicateError(ctx, err)
			if errors.Is(err, errProjectionStorm) {
				markRequestProjectionStorm(ctx, graphPath)
				continue
			}
			if allowance, _ := ctx.Value(projectedSourceAllowanceKey{}).(*projectedSourceAllowance); allowance != nil && allowance.afterFreshness && errors.Is(err, projectionSuperseded) {
				return ctx, err // Unknown/physical replacement is not fresh evidence.
			}
			if auditedSourceProjectionMismatch(ctx, err) {
				return ctx, errProjectedSourceMoved
			}
			if projectionBudgetUnavailable(ctx, err) || ctx.Err() == nil && (errors.Is(err, errProjectionExternalWrite) || errors.Is(err, projectionSuperseded)) {
				markRequestProjectionDeferred(ctx, graphPath, "external_write")
				continue
			}
			return ctx, fmt.Errorf("file graph pending for %s: %w", graphPath, err)
		}
		if entry != nil {
			if s.retireSelectedProjection(buildCtx, ctx, entry) {
				continue
			}
			// The optional catch-up retirement can spend the allowance on a
			// busy store (#1699). A physical edit's checked layer still owns
			// the file, so serve it without the optional carry; retention
			// rechecks that ownership.
			allowanceSpent := false
			if err := buildCtx.Err(); err != nil {
				if ctx.Err() != nil {
					return ctx, ctx.Err()
				}
				if err != context.DeadlineExceeded || entry.commitSeq == 0 {
					markRequestProjectionDeferred(ctx, graphPath, "external_write")
					continue
				}
				allowanceSpent = true
			}
			var layer graph.OverlayLayerReader = entry.layer
			var carryErr error
			// Source hydration needs the checked file's exact symbol and bytes.
			// Avoid spending its allowance on optional relation carry once the
			// source handler's target is present in that immutable layer.
			if !allowanceSpent && (sourceID == "" || entry.layer.NodeByID(sourceID) == nil) {
				var carried graph.OverlayLayerReader
				carried, carryErr = projectedFileVisibility(buildCtx, s.requestSelectedBaseReader(ctx), entry)
				if carryErr == nil {
					layer = carried
				}
			}
			if err := buildCtx.Err(); err != nil && !allowanceSpent {
				if ctx.Err() != nil {
					return ctx, ctx.Err()
				}
				// A physical edit's checked layer still owns the file when its
				// optional carry times out. Retention rechecks that ownership.
				if err != context.DeadlineExceeded || entry.commitSeq == 0 || !errors.Is(carryErr, context.DeadlineExceeded) {
					markRequestProjectionDeferred(ctx, graphPath, "external_write")
					continue
				}
			}
			ctx, err = retainRequestProjection(ctx, entry)
			if err != nil {
				if auditedSourceProjectionMismatch(ctx, err) {
					return ctx, errProjectedSourceMoved
				}
				// A new owner forbids serving the selected entry's old facts or
				// falling back.
				return ctx, err
			}
			layers = append(layers, layer)
		}
	}
	if guard, err := requestProjectionStageRefusal(ctx, projectionReadSelection); err != nil {
		allowance, _ := ctx.Value(projectedSourceAllowanceKey{}).(*projectedSourceAllowance)
		if allowance != nil && allowance.afterFreshness && (allowance.tool == "get_callers" || allowance.tool == "get_call_chain") &&
			(guard == projectionOwnerAbsentBefore || guard == projectionOwnerAbsentAfter) && retryAfterCheckedProjectionChange(ctx) {
			return ctx, errProjectedSourceMoved
		}
		// A file retained earlier in this loop can be superseded while later
		// files are projected. Nothing has been served yet, so restart the
		// whole attempt exactly as for the file being projected above.
		if auditedSourceProjectionMismatch(ctx, err) {
			return ctx, errProjectedSourceMoved
		}
		return ctx, err
	}
	if len(layers) == 0 {
		return ctx, nil
	}
	ctx = context.WithValue(ctx, requestProjectionKey{}, layers)
	if editor := OverlayViewFromContext(ctx); editor != nil {
		// Reuse the request's pinned buffer layer; do not parse it again or
		// change its session/snapshot authority.
		ctx = WithOverlayView(ctx, graph.NewOverlaidViewWithLayer(s.requestBaseReader(ctx), editor.LayerReader()))
	}
	return ctx, nil
}

// Only the private projection budget may degrade into a qualified graph
// answer. Caller cancellation, identity/parse failures and unsupported sources
// retain their refusals; no old graph gains exactness or completed-work credit.
func projectionBudgetUnavailable(caller context.Context, err error) bool {
	return caller.Err() == nil && (errors.Is(err, context.DeadlineExceeded) || errors.Is(err, indexer.ErrProjectionDeadline) || errors.Is(err, indexer.ErrProjectionNoSlot))
}

// Both projection and source slicing use this same selected-root boundary.
func selectedProjectionReadPath(ctx context.Context, root, prefix, abs string) (string, string, string, error) {
	if selected := requestViewPathRoot(ctx); selected.serves(prefix) {
		root = selected.root
	}
	rel, ok := relativeWithinRoot(root, abs)
	if !ok {
		return "", "", "", errors.New("file is outside the selected checkout")
	}
	key, realRoot := pathkey.MutationKeyAndRoot(abs, root)
	if realRoot == "" {
		realRoot = pathguard.ResolveRoot(root)
	}
	if !pathguard.WithinRoot(key, pathkey.IdentityKey(realRoot)) {
		return "", "", "", errors.New("file parent is outside the selected checkout")
	}
	return root, rel, key, nil
}

func (s *Server) projectCurrentTrackedFile(buildCtx, requestCtx context.Context, abs, graphPath, rel string) (*projectionEntry, error) {
	return s.projectCurrentTrackedFileVersion(buildCtx, requestCtx, abs, graphPath, rel, nil)
}

// sameVersion confines a late proof to the already selected immutable bytes.
// Ordinary selection retains the existing changed-source projection path.
func (s *Server) projectCurrentTrackedFileVersion(buildCtx, requestCtx context.Context, abs, graphPath, rel string, sameVersion *projectionEntry) (*projectionEntry, error) {
	idx, _ := s.indexerForRelCtx(requestCtx, graphPath)
	tracked := idx.IsTracked(rel)
	root, readPath, key, err := selectedProjectionReadPath(requestCtx, idx.RootPath(), idx.RepoPrefix(), abs)
	if err != nil {
		return nil, err
	}
	summary, _ := requestCtx.Value(canonicalSummarySourceKey{}).(*canonicalSummarySource)
	var registry *projectionSnapshot
	if summary != nil && sameVersion == nil && tracked && pendingFileProjections.enabled {
		registry = pendingFileProjections.snap.Load()
	}
	observed := pendingFileProjections.captureReadExpectation(key)
	expected := observed.entry
	if sameVersion != nil && expected != sameVersion {
		return nil, projectionSuperseded
	}
	// A current cached payload is reusable during queued work. Without an
	// existing owner, a storm must not start disk projection work at all.
	if expected == nil && s.projectionStormActive(abs) {
		return nil, errProjectionStorm
	}
	before, err := statDiskStamp(abs)
	if err != nil {
		return nil, err
	}
	if sameVersion != nil && (before.info == nil || !sameVersion.disk.matches(before)) {
		return nil, projectionSuperseded
	}
	if before.info == nil {
		if expected != nil && !expected.tombstone {
			pendingFileProjections.noteExternalWrite(expected)
		}
		if expected != nil && expected.tombstone && liveProjectionForAcknowledgement(expected) {
			if sameVersion == nil && s.retireCaughtUpProjection(buildCtx, requestCtx, root, idx, expected) {
				return nil, nil // the graph has published this deletion
			}
			return expected, nil
		}
		if !tracked && expected == nil {
			return nil, nil
		}
		if s.projectionStormActive(abs) {
			return nil, errProjectionStorm
		}
		entry := newProjectionTombstone(abs, graphPath, idx.RepoPrefix(), 0)
		latest, err := statDiskStamp(abs)
		if err != nil || latest.info != nil || pathkey.MutationKey(abs) != key {
			return nil, errors.Join(err, errProjectionExternalWrite)
		}
		entry.readDelete = rememberCanonicalReadDelete(requestCtx, root, idx, tracked, entry, expected)
		if err := pendingFileProjections.publishReadExpected(entry, observed); err != nil {
			return nil, err
		}
		s.admitReadBuiltProjection(requestCtx, root, idx, tracked, entry)
		return entry, nil
	}
	// Reuse the confined, bounded, nonblocking regular-file reader. A FIFO,
	// symlink or unsupported platform is a refusal, never an unsafe Open.
	files, err := source.NewFilesystemSource(root)
	if err != nil {
		return nil, err
	}
	defer files.Close()
	raw, _, err := files.ReadRegularFile(buildCtx, filepath.ToSlash(readPath), 1<<20)
	if err != nil {
		return nil, err
	}
	// The existing buffer admission applies the owning indexer's exclusions,
	// selected checkout's ignore files, language and content gates to these
	// already-confined bytes. A new file need not have a watcher inventory row.
	if !tracked && !idx.AdmitSourceSearchBuffer(buildCtx, root, abs, raw, nil) {
		return nil, errors.New("file is not admitted source")
	}
	after, err := statDiskStamp(abs)
	if err != nil || !before.matches(after) {
		return nil, errors.Join(err, errProjectionExternalWrite)
	}
	if err := buildCtx.Err(); err != nil {
		return nil, err
	}
	// This path already read the bounded, confined current bytes: hash those,
	// never read the file again to check a suspect entry.
	var rawHash [32]byte
	if expected != nil {
		rawHash = blake3.Sum256(raw)
		if !expected.tombstone && expected.rawHash == rawHash && expected.disk.matches(after) &&
			pathkey.MutationKey(abs) == key {
			if err := buildCtx.Err(); err != nil {
				return nil, err
			}
			if observe, ok := buildCtx.Value(checkedProjectionReadObserverKey{}).(checkedProjectionReadObserver); ok {
				observe(buildCtx, expected)
				if err := buildCtx.Err(); err != nil {
					return nil, err
				}
			}
			// Ownership can move while bounded current bytes are read even
			// though their content did not change. Refuse this selection without
			// inventing source invalidation on a checked historical owner.
			if currentOwner := pendingFileProjections.snap.Load().entries[key]; currentOwner != expected {
				// No file layer or facts have been retained at this boundary.
				// A competing checked read may already own these exact immutable
				// bytes. Use search binding's same-version authority proof instead
				// of spending a whole-response attempt on pointer contention.
				// Physical executions, events and expired contexts still refuse.
				if current := checkedPendingSearchCOWSuccessor(buildCtx, expected); current != nil {
					return current, nil
				}
				refusal := predicateError("selection.owner_before_retain", expected, currentOwner, func(r *projectionPredicateSample) { r.currentSeen = true; r.decision = "owner_changed_before_retain" })
				if currentOwner == nil && retryAfterCheckedProjectionBindRetirement(buildCtx, expected, &observed.sourceEvents) {
					retainPredicateError(buildCtx, refusal)
					return nil, errProjectedSourceMoved
				}
				return nil, refusal
			}
			if err := buildCtx.Err(); err != nil {
				return nil, err
			}
			if !expected.suspect.Load() {
				if sameVersion == nil && s.retireCaughtUpProjection(buildCtx, requestCtx, root, idx, expected) {
					// The graph holds exactly these bytes now: answer as for a
					// file without a projection whose bytes match the index.
					if summary != nil && tracked {
						if current := pendingFileProjections.snap.Load(); current.entries[key] == nil && buildCtx.Err() == nil {
							*summary = canonicalSummarySource{
								indexer: idx, root: root, abs: abs, readPath: readPath, key: key,
								graphPath: graphPath, stamp: after, bytes: raw, registry: current,
							}
						}
					}
					return nil, nil
				}
				return expected, nil
			}
			// Reuse the immutable parse only after bounded current-byte checks.
			// This unpublished copy has no physical sequence or old invalidation;
			// the old pointer stays suspect and the revision is checked at publish.
			entry := expected.committedCopy(0, after)
			entry.suspect.Store(false)
			if err := buildCtx.Err(); err != nil {
				return nil, err
			}
			if err := pendingFileProjections.publishReadExpected(entry, observed); err != nil {
				return nil, err
			}
			s.admitReadBuiltProjection(requestCtx, root, idx, tracked, entry)
			if err := buildCtx.Err(); err != nil {
				return nil, err
			}
			return entry, nil
		}
	}
	if sameVersion == nil && expected != nil && (expected.tombstone || expected.rawHash != rawHash) {
		pendingFileProjections.noteExternalWrite(expected)
	}
	if sameVersion != nil {
		return nil, projectionSuperseded // no new bytes, SQL admission or parse may prove this old selection
	}
	// Exact immutable reuse above needs no canonical SQL admission. Existing
	// hash-based publication callbacks still retire its current COW owner.
	// Changed or uncached bytes retain the bounded canonical-match path.
	if !requestViewFromContext(requestCtx).routed() {
		matches, err := idx.IndexedContentMatchesContext(buildCtx, rel, raw)
		if err != nil {
			if registry != nil && expected == nil && errors.Is(err, context.DeadlineExceeded) && requestCtx.Err() == nil {
				allowance, _ := requestCtx.Value(projectedSourceAllowanceKey{}).(*projectedSourceAllowance)
				if allowance != nil && allowance.tool == "get_file_summary" {
					*summary = canonicalSummarySource{
						indexer: idx, root: root, abs: abs, readPath: readPath, key: key,
						graphPath: graphPath, stamp: after, bytes: raw, metadataTimeoutRegistry: registry,
					}
				}
			}
			return nil, err
		}
		if matches {
			if registry != nil && expected == nil && pendingFileProjections.ownerAbsentSince(registry, key) && buildCtx.Err() == nil {
				*summary = canonicalSummarySource{
					indexer: idx, root: root, abs: abs, readPath: readPath, key: key,
					graphPath: graphPath, stamp: after, bytes: raw, registry: registry,
				}
			}
			return nil, nil
		}
	} else if expected == nil {
		if allowance, ok := requestCtx.Value(projectedSourceAllowanceKey{}).(*projectedSourceAllowance); ok && allowance.tool == "get_symbol_source" {
			// Bind the normalized target to the SAME selected file identity,
			// gen0/layer revisions and pending owner. Unknown proof
			// keeps the ordinary bounded physical projection path below.
			if id, _ := requestCtx.Value(indexedSymbolSourceTargetKey{}).(string); id != "" {
				if _, matched := s.readIndexedSymbolSource(buildCtx, abs, graphPath, raw, id, nil); matched {
					return nil, nil
				}
			} else if _, matched := s.readFileCompressionSymbols(buildCtx, abs, graphPath, raw); matched {
				// Preserve the existing path for internal callers without a
				// normalized source-handler target.
				return nil, nil
			}
		}
	}
	if err := buildCtx.Err(); err != nil {
		return nil, err
	}
	if expected != nil {
		// Invalidate the old bytes on every exit, including cache refusal.
		// Do it after admission so this read's own old-version invalidation
		// cannot be inherited as an event against the newly verified bytes.
		// Actual concurrent watcher events advance its captured revision;
		// read publication refuses them rather than clearing their evidence.
		defer expected.suspect.Store(true)
	} else {
		rawHash = blake3.Sum256(raw)
	}
	// No fresh extraction during a queued storm. The matching-cache branch
	// above reused only bounded, identity-checked bytes and immutable nodes.
	if s.projectionStormActive(abs) {
		return nil, errProjectionStorm
	}
	// Use the registered parser identity while retaining the physical
	// checkout path as the registry key and disk identity.
	projection, err := idx.ProjectSource(buildCtx, s.overlayOwnerAbsPath(requestCtx, abs), raw)
	if errors.Is(err, indexer.ErrProjectionLanguage) && expected == nil && requestViewFromContext(requestCtx).routed() {
		// Nothing can be projected for this language, but a linked checkout's
		// selected view may hold these very bytes already. Read it then, as the
		// canonical match above does for the main checkout. Bytes it does not
		// hold keep the refusal.
		held, heldErr := s.selectedViewHoldsSource(buildCtx, requestCtx, idx.RepoPrefix(), abs, graphPath, idx.IndexedSource(rel, raw))
		if heldErr != nil {
			return nil, heldErr
		}
		if held {
			return nil, nil
		}
	}
	if err != nil {
		return nil, err
	}
	if !tracked && !projection.ParseChecked {
		return nil, errors.New("untracked source parse health is unavailable")
	}
	entry := newProjectionEntry(abs, idx.RepoPrefix(), projection, raw, 0, after)
	latest, err := statDiskStamp(abs)
	if err != nil || !after.matches(latest) {
		return nil, errors.Join(err, errProjectionExternalWrite)
	}
	// Stat identity alone misses equal-size in-place edits with restored mtime,
	// including a newer version that retired while this extraction was running.
	current, _, readErr := files.ReadRegularFile(buildCtx, filepath.ToSlash(readPath), 1<<20)
	finalStamp, statErr := statDiskStamp(abs)
	if readErr != nil || statErr != nil || !latest.matches(finalStamp) || blake3.Sum256(current) != rawHash || pathkey.MutationKey(abs) != key {
		return nil, errors.Join(readErr, statErr, errProjectionExternalWrite)
	}
	// A linked checkout's selected view can already hold these verified bytes.
	// An owner published for them would only be retired by this request, and
	// a concurrent reader that selected it would then refuse as if the
	// unchanged file had moved. Read the selected view instead. A proof that
	// spends the read's budget first publishes nothing either: this request
	// could neither retire nor serve that owner. Bytes the selected view does
	// not hold keep the publication path, and an owner that appeared since the
	// observation still refuses there.
	if expected == nil {
		held, err := s.selectedViewHoldsProjection(buildCtx, requestCtx, entry)
		if err != nil {
			return nil, err
		}
		if held {
			// The selected view is the index of a routed read. Keep its proof
			// as the canonical match above does, so a busy store can still
			// answer with the file's own definitions.
			if registry != nil && pendingFileProjections.ownerAbsentSince(registry, key) && buildCtx.Err() == nil {
				*summary = canonicalSummarySource{
					indexer: idx, root: root, abs: abs, readPath: readPath, key: key,
					graphPath: graphPath, stamp: after, bytes: raw, registry: registry,
				}
				if entry.parseChecked && entry.parseErrors == 0 {
					summary.nodes = entry.layer.FileNodes(graphPath)
				}
			}
			return nil, nil
		}
	}
	if err := pendingFileProjections.publishReadExpected(entry, observed); err != nil {
		return nil, err
	}
	s.admitReadBuiltProjection(requestCtx, root, idx, tracked, entry)
	return entry, nil
}

// Projection facts are request-owned observations consumed by the existing
// tier producer. They are shared with the outer response decorator, while the
// graph layers retained by each derived context remain immutable snapshots.
type requestProjectionFactsKey struct{}
type requestProjectionFacts struct {
	mu                sync.RWMutex
	entries           map[string]*projectionEntry
	deferredFiles     map[string]string   // projection deferral observations, not publication authority
	storeBusyFiles    map[string]struct{} // selected store sections were unavailable
	callChainBoundary callChainFreshnessBoundary
}

func withRequestProjectionFacts(ctx context.Context) context.Context {
	if _, ok := ctx.Value(requestProjectionFactsKey{}).(*requestProjectionFacts); ok {
		return ctx
	}
	facts := &requestProjectionFacts{entries: make(map[string]*projectionEntry)}
	notePendingSearchBindingFacts(ctx, facts)
	return context.WithValue(ctx, requestProjectionFactsKey{}, facts)
}

// A queued storm defers disk projection for this request. Keep its observed
// pending file in the same request-local facts consumed by the tier producer;
// detached background work has no storm witness and retains generic labels.
func markRequestProjectionStorm(ctx context.Context, path string) {
	markRequestProjectionDeferred(ctx, path, "storm")
}

func markRequestProjectionDeferred(ctx context.Context, path, reason string) {
	facts := ctx.Value(requestProjectionFactsKey{}).(*requestProjectionFacts)
	facts.mu.Lock()
	defer facts.mu.Unlock()
	if facts.deferredFiles == nil {
		facts.deferredFiles = make(map[string]string)
	}
	facts.deferredFiles[path] = reason
}

// markRequestStoreBusy records a failed selected-store section in the same
// request facts consumed by freshnessFor. It does not authorize fallback to a
// canonical reader or certify any omitted rows. Callers pass a graph-keyed path.
func markRequestStoreBusy(ctx context.Context, path string) context.Context {
	ctx = withRequestProjectionFacts(ctx)
	facts := ctx.Value(requestProjectionFactsKey{}).(*requestProjectionFacts)
	facts.mu.Lock()
	defer facts.mu.Unlock()
	if facts.storeBusyFiles == nil {
		facts.storeBusyFiles = make(map[string]struct{})
	}
	facts.storeBusyFiles[path] = struct{}{}
	return ctx
}

func requestDeferredProjectionFiles(ctx context.Context) map[string]string {
	facts, ok := ctx.Value(requestProjectionFactsKey{}).(*requestProjectionFacts)
	if !ok {
		return nil
	}
	facts.mu.RLock()
	defer facts.mu.RUnlock()
	return maps.Clone(facts.deferredFiles)
}

func requestStoreBusyFiles(ctx context.Context) []string {
	facts, ok := ctx.Value(requestProjectionFactsKey{}).(*requestProjectionFacts)
	if !ok {
		return nil
	}
	facts.mu.RLock()
	defer facts.mu.RUnlock()
	var paths []string
	for path := range facts.storeBusyFiles {
		paths = append(paths, path)
	}
	return paths
}

// retainRequestProjection shares the existing request-owned freshness facts
// with candidate and row selection. It adds no registry or publication owner.
func retainRequestProjection(ctx context.Context, entry *projectionEntry) (context.Context, error) {
	ctx = withRequestProjectionFacts(ctx)
	if guard, _ := predicateRefusal(ctx, projectionReadRetain, entry); guard != projectionOwnerLive {
		absent := guard == projectionOwnerAbsentBefore || guard == projectionOwnerAbsentAfter
		if absent && retryAfterCheckedProjectionBindRetirement(ctx, entry, nil) {
			return ctx, errProjectedSourceMoved
		}
		return ctx, annotateProjectionReadRefusal(projectionReadRetain, guard, projectionSuperseded)
	}
	facts := ctx.Value(requestProjectionFactsKey{}).(*requestProjectionFacts)
	facts.mu.Lock()
	defer facts.mu.Unlock()
	if prior := facts.entries[entry.key]; prior != nil && prior != entry {
		return ctx, annotateProjectionReadRefusal(projectionReadRetain, projectionOwnerFactsConflict, projectionSuperseded)
	}
	facts.entries[entry.key] = entry
	return ctx, nil
}

// Re-entry must reject the entire old selection, including unchanged bytes
// owned by a newer physical execution. Only borrowed entries are examined;
// there is no global rebuild, candidate scan, raw read or parser invocation.
func validateRequestProjections(ctx context.Context) error {
	return validateRequestProjectionStage(ctx, projectionReadValidation)
}

func validateRequestProjectionStage(ctx context.Context, stage projectionReadStage) error {
	_, err := requestProjectionStageRefusal(ctx, stage)
	return err
}

func requestProjectionStageRefusal(ctx context.Context, stage projectionReadStage) (projectionLivenessGuard, error) {
	facts, ok := ctx.Value(requestProjectionFactsKey{}).(*requestProjectionFacts)
	if !ok {
		return projectionOwnerLive, nil
	}
	facts.mu.RLock()
	defer facts.mu.RUnlock()
	if len(facts.entries) == 0 {
		return projectionOwnerLive, nil
	}
	if err := ctx.Err(); err != nil {
		return projectionOwnerLive, err
	}
	for _, entry := range facts.entries {
		if guard, _ := predicateRefusal(ctx, stage, entry); guard != projectionOwnerLive {
			return guard, annotateProjectionReadRefusal(stage, guard, projectionSuperseded)
		}
	}
	return projectionOwnerLive, nil
}

// Disk content belongs to this read only. Projection facts can be shared by
// multiple tools, including repeated reads of the same path in one request.
type diskReadFileKey struct{}

func withProjectedReadToolFacts(ctx context.Context, name string) context.Context {
	switch name {
	case "read_file":
		return context.WithValue(withRequestProjectionFacts(ctx), diskReadFileKey{}, new(string))
	case "get_symbol", "get_symbol_source", "batch_symbols", "get_file_summary", "get_editing_context", "get_cfg", "search_symbols", "get_callers", "get_call_chain":
		return withRequestProjectionFacts(ctx)
	default:
		return ctx
	}
}

func (s *Server) hasRequestProjectionFact(ctx context.Context, path string) bool {
	facts, ok := ctx.Value(requestProjectionFactsKey{}).(*requestProjectionFacts)
	if !ok {
		return false
	}
	facts.mu.RLock()
	empty := len(facts.entries) == 0
	facts.mu.RUnlock()
	if empty {
		return false
	} // idle producer does no path resolution or stat
	abs, err := s.resolveGraphPath(ctx, path)
	if err != nil {
		return false
	}
	key := pathkey.MutationKey(abs)
	facts.mu.RLock()
	entry := facts.entries[key]
	facts.mu.RUnlock()
	return liveProjectionForAcknowledgement(entry)
}

// Carry is a request-local visibility fact, never a mutation of a published
// projection or credit for background relations. This base excludes both the
// request's disk projections and editor buffers.
func (s *Server) requestSelectedBaseReader(ctx context.Context) graph.Reader {
	var base graph.Reader = s.graph
	if view := requestViewFromContext(ctx); view.routed() {
		base = view.reader
	}
	if allowed := s.requestAllowedWithdrawnPrefixes(ctx); len(allowed) > 0 {
		base = graph.AllowingWithdrawnReader(base, allowed...)
	}
	return base
}

// The existing matching algorithm reads only this bounded, checked snapshot of
// the same selected base. No contextless store lookup escapes the read budget.
type projectedCarryBase struct {
	graph.Reader
	nodes    []*graph.Node
	outgoing map[string][]*graph.Edge
	targets  map[string]*graph.Node
}

func (p *projectedCarryBase) GetFileNodes(string) []*graph.Node { return p.nodes }
func (p *projectedCarryBase) GetOutEdgesByNodeIDs([]string) map[string][]*graph.Edge {
	return p.outgoing
}
func (p *projectedCarryBase) GetNodesByIDs([]string) map[string]*graph.Node { return p.targets }

func projectedFileVisibility(ctx context.Context, base graph.Reader, entry *projectionEntry) (graph.OverlayLayerReader, error) {
	var unresolved []*graph.Edge
	for edge := range entry.layer.Edges() {
		if edge != nil && edge.Kind == graph.EdgeCalls && graph.IsUnresolvedTarget(edge.To) && !graph.IsFnValuePlaceholder(edge.To) && edge.FilePath == entry.graphPath && graph.IDFile(edge.From) == entry.graphPath {
			unresolved = append(unresolved, edge)
		}
	}
	if entry.tombstone || len(unresolved) == 0 {
		return entry.layer, nil
	}
	files, err := graph.ContractFileNodesContext(ctx, base, entry.repoPrefix, []string{entry.graphPath})
	if err != nil {
		return nil, err
	}
	nodes := files[entry.graphPath]
	if len(nodes) == 0 {
		return entry.layer, ctx.Err()
	}
	ids := make([]string, 0, len(nodes))
	for _, node := range nodes {
		ids = append(ids, node.ID)
	}
	outgoing, truncated, err := graph.GetOutEdgesByNodeIDsWithMetadataContext(ctx, base, ids, graph.ContractProjectionRowLimit)
	if err != nil {
		return nil, err
	}
	if truncated {
		return nil, graph.ErrContractProjectionLimit
	}
	var targetIDs []string
	for _, edges := range outgoing {
		for _, edge := range edges {
			if edge != nil && edge.Kind == graph.EdgeCalls && edge.FilePath == entry.graphPath && !graph.IsUnresolvedTarget(edge.To) {
				targetIDs = append(targetIDs, edge.To)
			}
		}
	}
	if len(targetIDs) == 0 {
		return entry.layer, ctx.Err()
	}
	targets, err := graph.ContractSourceNodesContext(ctx, base, targetIDs)
	if err != nil {
		return nil, err
	}
	carried := graph.CarryBaseEdges(&projectedCarryBase{Reader: base, nodes: nodes, outgoing: outgoing, targets: targets}, entry.graphPath, unresolved)
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if len(carried) == 0 {
		return entry.layer, nil
	}
	layer := graph.NewOverlayLayer()
	layer.MarkFile(entry.graphPath, false)
	if meta, ok := entry.layer.FileMeta(entry.repoPrefix, entry.graphPath); ok {
		layer.SetFileMeta(entry.repoPrefix, entry.graphPath, meta)
	}
	for _, node := range entry.layer.FileNodes(entry.graphPath) {
		layer.AddNode(entry.graphPath, node)
	}
	for edge := range entry.layer.Edges() {
		layer.AddEdge(edge)
	}
	for _, edge := range carried {
		layer.AddEdge(edge)
	}
	return layer, nil
}
