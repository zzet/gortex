package indexer

import (
	"context"
	"fmt"
	"os"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"go.uber.org/zap"

	"github.com/zzet/gortex/internal/graph/store_sqlite"
	"github.com/zzet/gortex/internal/graphview"
	"github.com/zzet/gortex/internal/viewmetrics"
)

const (
	defaultRetainedLayerTTL  = 15 * time.Minute
	defaultMaxRetainedLayers = 8
	// GORTEX_RETAINED_LAYERS_MAX_BYTES targets unrouted indexed bytes, not
	// source bytes. 0/off disables it. Recently displaced layers may share
	// up to 25% extra for one minute; neither count nor TTL gets a waiver.
	defaultMaxRetainedLayerBytes = int64(256 << 20) // 256 MiB
	retainedLayerSweepEvery      = 15 * time.Second
	retainedLayerGrace           = time.Minute
)

// retainedLayerMutationSeq increments on coordinator-side retained cache
// membership or unrouted-eligibility transitions so evictRetainedCoordinatorLayers
// reacts promptly without bypassing its throttle on idle polls or self-evictions.
var retainedLayerMutationSeq atomic.Int64

type retainedLayerMeta struct {
	lastUsedAt      time.Time
	graceUntil      time.Time
	seq             uint64
	commitID        int64 // root commit generation ID for retainedDirty entries; 0 otherwise
	baseCommitID    int64 // BaseGenerationID parsed from key for retained commit entries (>= 0 when baseCommitKnown)
	baseCommitKnown bool  // true when baseCommitID was parsed from a CommitLayerGenerationKind identity key
}

type retainedLayerSweepState struct {
	mu                             sync.Mutex
	lastSweep                      time.Time
	lastMutationSeq                int64
	lastTTL                        time.Duration
	lastMaxCount                   int
	lastMaxBytes                   int64
	lastDeferredByteBudgetNotReady bool
	nextGraceExpiry                time.Time
	beforeApply                    func() // test-only hook invoked right before Phase 6 outside all locks; nil in production
}

func retainedLayerTTL() time.Duration {
	raw := strings.TrimSpace(os.Getenv("GORTEX_RETAINED_LAYER_TTL"))
	if raw == "" {
		return defaultRetainedLayerTTL
	}
	if raw == "0" || strings.EqualFold(raw, "off") {
		return 0
	}
	d, err := time.ParseDuration(raw)
	if err != nil || d < 0 {
		return defaultRetainedLayerTTL
	}
	return d
}

func maxRetainedLayers() int {
	raw := strings.TrimSpace(os.Getenv("GORTEX_RETAINED_LAYERS_MAX"))
	if raw == "" {
		return defaultMaxRetainedLayers
	}
	if strings.EqualFold(raw, "off") {
		return 0
	}
	n, err := strconv.Atoi(raw)
	if err != nil || n < 0 {
		return defaultMaxRetainedLayers
	}
	return n
}

func maxRetainedLayerBytes() int64 {
	raw := strings.TrimSpace(os.Getenv("GORTEX_RETAINED_LAYERS_MAX_BYTES"))
	if raw == "" {
		return defaultMaxRetainedLayerBytes
	}
	if strings.EqualFold(raw, "off") {
		return 0
	}
	n, err := strconv.ParseInt(raw, 10, 64)
	if err != nil || n < 0 {
		return defaultMaxRetainedLayerBytes
	}
	return n
}

func (c *CheckoutCoordinator) clock() time.Time {
	if c != nil && c.now != nil {
		return c.now()
	}
	return time.Now()
}

func (c *CheckoutCoordinator) catalogHandle() *store_sqlite.Catalog {
	if c == nil {
		return nil
	}
	if c.catalog != nil {
		return c.catalog
	}
	if c.store != nil {
		return c.store.Catalog()
	}
	return nil
}

func (l *CheckoutLifecycle) catalogHandle() *store_sqlite.Catalog {
	if l == nil {
		return nil
	}
	if l.catalog != nil {
		return l.catalog
	}
	if l.store != nil {
		return l.store.Catalog()
	}
	return nil
}

func (c *CheckoutCoordinator) touchRetainedMetaLocked(id, commitID, baseCommitID int64, baseCommitKnown bool, at time.Time) {
	if id <= 0 {
		return
	}
	if c.retainedMeta == nil {
		c.retainedMeta = make(map[int64]retainedLayerMeta)
	}
	c.retainedTouchSeq++
	meta := c.retainedMeta[id]
	meta.lastUsedAt = at
	meta.seq = c.retainedTouchSeq
	if commitID > 0 {
		meta.commitID = commitID
	}
	if baseCommitKnown {
		meta.baseCommitID = baseCommitID
		meta.baseCommitKnown = true
	}
	c.retainedMeta[id] = meta
}

// Only a displaced route earns grace. Publishing or repeatedly touching a
// cold entry must never extend its lifetime. When the sweep itself observes
// the move, update its snapshot as well as future ones under the same lock.
func (c *CheckoutCoordinator) noteDisplacedLocked(prev, next int64, now time.Time, snapshot []retainedSnapEntry) {
	if prev == 0 || prev == next {
		return
	}
	meta, held := c.retainedMeta[prev]
	if !held {
		return
	}
	meta.graceUntil = now.Add(retainedLayerGrace)
	c.retainedMeta[prev] = meta
	for i := range snapshot {
		if snapshot[i].generationID == prev {
			snapshot[i].graceUntil = meta.graceUntil
			break
		}
	}
}

func (c *CheckoutCoordinator) syncRoutedHintsIfUnchanged(snap *coordinatorRetainedSnapshot, commitID, dirtyID int64, now time.Time) (prevCommit, prevDirty int64, synced bool) {
	if c == nil {
		return 0, 0, false
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.routedHintSeq != snap.routedHintSeq {
		return 0, 0, false
	}
	prevCommit, prevDirty = c.routedCommit, c.routedDirty
	if c.routedCommit != commitID || c.routedDirty != dirtyID {
		c.noteDisplacedLocked(prevCommit, commitID, now, snap.retained)
		c.noteDisplacedLocked(prevDirty, dirtyID, now, snap.retainedDirty)
		c.routedCommit = commitID
		c.routedDirty = dirtyID
		c.routedHintSeq++
	}
	return prevCommit, prevDirty, true
}

func (c *CheckoutCoordinator) syncSingleRoutedSlotIfUnchanged(snapHintSeq uint64, isDirty bool, generationID int64) {
	if c == nil {
		return
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.routedHintSeq != snapHintSeq {
		return
	}
	if isDirty {
		if c.routedDirty != generationID {
			c.noteDisplacedLocked(c.routedDirty, generationID, c.clock(), nil)
			c.routedDirty = generationID
			c.routedHintSeq++
		}
		return
	}
	if c.routedCommit != generationID {
		c.noteDisplacedLocked(c.routedCommit, generationID, c.clock(), nil)
		c.routedCommit = generationID
		c.routedHintSeq++
	}
}

func (c *CheckoutCoordinator) preferredDirtyParent() int64 {
	if c == nil {
		return 0
	}
	c.compaction.mu.Lock()
	preferred := c.compaction.preferred
	c.compaction.mu.Unlock()
	return preferred
}

func (c *CheckoutCoordinator) clearPreferredDirtyParentIf(generationID int64) bool {
	if c == nil || generationID <= 0 {
		return false
	}
	c.compaction.mu.Lock()
	defer c.compaction.mu.Unlock()
	if c.compaction.preferred == generationID {
		c.compaction.preferred = 0
		return true
	}
	return false
}

// identityKeyKindAndBase scans the \x00-delimited fields of generationIdentityKey
// without allocating and extracts field index 4 (GenerationKind) and field index 5
// (BaseGenerationID).
func identityKeyKindAndBase(key string) (kind, base string, ok bool) {
	start := 0
	for fieldIdx := 0; fieldIdx <= 5; fieldIdx++ {
		idx := strings.IndexByte(key[start:], 0)
		if idx < 0 {
			return "", "", false
		}
		part := key[start : start+idx]
		switch fieldIdx {
		case 4:
			kind = part
		case 5:
			return kind, part, true
		}
		start += idx + 1
	}
	return "", "", false
}

func dirtyKeyRootCommitID(key string) int64 {
	kind, base, ok := identityKeyKindAndBase(key)
	if !ok || kind != DirtyLayerGenerationKind {
		return 0
	}
	id, err := strconv.ParseInt(base, 10, 64)
	if err != nil || id <= 0 {
		return 0
	}
	return id
}

func commitKeyBaseID(key string) (int64, bool) {
	kind, base, ok := identityKeyKindAndBase(key)
	if !ok || kind != CommitLayerGenerationKind {
		return 0, false
	}
	id, err := strconv.ParseInt(base, 10, 64)
	if err != nil || id < 0 {
		return 0, false
	}
	return id, true
}

// cascadeDirtyForCommitsLocked removes retainedDirty entries rooted on any
// commit in droppedCommits while preserving routedDirty, preferred, and any
// sibling dirty entries sharing a root commit with routedDirty or preferred.
// Caller must read preferred before acquiring c.mu and hold c.mu.
func (c *CheckoutCoordinator) cascadeDirtyForCommitsLocked(
	droppedCommits map[int64]struct{}, preferred int64,
) (evictedDirty []int64, hasDirtyForCommit map[int64]bool) {
	if len(droppedCommits) == 0 || len(c.retainedDirty) == 0 {
		return nil, nil
	}
	dirtyRoot := func(entry retainedDirtyLayer) int64 {
		if meta, ok := c.retainedMeta[entry.generationID]; ok && meta.commitID > 0 {
			return meta.commitID
		}
		return dirtyKeyRootCommitID(entry.key)
	}
	protectedDirtyCommits := make(map[int64]bool)
	for _, entry := range c.retainedDirty {
		if entry.generationID == preferred || entry.generationID == c.routedDirty {
			if root := dirtyRoot(entry); root > 0 {
				protectedDirtyCommits[root] = true
			}
		}
	}
	if preferred > 0 {
		if meta, ok := c.retainedMeta[preferred]; ok && meta.commitID > 0 {
			protectedDirtyCommits[meta.commitID] = true
		}
	}
	hasDirtyForCommit = make(map[int64]bool)
	keptDirty := c.retainedDirty[:0]
	for _, entry := range c.retainedDirty {
		rootCommit := dirtyRoot(entry)
		if _, dropped := droppedCommits[rootCommit]; !dropped {
			keptDirty = append(keptDirty, entry)
			continue
		}
		hasDirtyForCommit[rootCommit] = true
		if protectedDirtyCommits[rootCommit] || entry.generationID == c.routedDirty || entry.generationID == preferred {
			keptDirty = append(keptDirty, entry)
			continue
		}
		delete(c.retainedMeta, entry.generationID)
		evictedDirty = append(evictedDirty, entry.generationID)
	}
	c.retainedDirty = keptDirty
	return evictedDirty, hasDirtyForCommit
}

// evictRetainedEntry removes id from c.retained or c.retainedDirty only if it
// is still unrouted, unpinned, not preferred, and its touch sequence matches
// snapSeq. Does not bump retainedLayerMutationSeq so sweep self-eviction does
// not invalidate the sweep throttle.
func (c *CheckoutCoordinator) evictRetainedEntry(id int64, isDirty bool, snapSeq uint64) bool {
	if c == nil || id <= 0 {
		return false
	}
	// Read preferred under c.compaction.mu strictly before acquiring c.mu.
	preferred := c.preferredDirtyParent()
	c.mu.Lock()
	defer c.mu.Unlock()
	if id == c.routedCommit || id == c.routedDirty || id == preferred || id == c.basePinned {
		return false
	}
	meta, ok := c.retainedMeta[id]
	if !ok || meta.seq != snapSeq {
		return false
	}
	removed := false
	if isDirty {
		kept := c.retainedDirty[:0]
		for _, entry := range c.retainedDirty {
			if entry.generationID == id {
				removed = true
				continue
			}
			kept = append(kept, entry)
		}
		c.retainedDirty = kept
	} else {
		kept := c.retained[:0]
		for _, entry := range c.retained {
			if entry.generationID == id {
				removed = true
				continue
			}
			kept = append(kept, entry)
		}
		c.retained = kept
	}
	if removed {
		delete(c.retainedMeta, id)
	}
	return removed
}

func (l *CheckoutLifecycle) retainedEvictionBusy(coordinators []*CheckoutCoordinator) bool {
	if l == nil {
		return false
	}
	if l.editCycleHoldsBuildLane() || l.chainFoldInFlight() || l.interactiveWriteWanted(coordinators) {
		return true
	}
	busy, _ := l.retirementForegroundWork()
	return busy != ""
}

// dirtyChainMembersWith walks a working-tree generation and any same-checkout
// working-tree ancestors beneath it (top first, bounded by maxChainWalkDepth),
// returning the member IDs and the terminal CommitLayerGenerationKind root
// commit ID (0 if BaseGenerationID == 0 or row is missing). Returns an error
// on any catalog read error, detected cycle, or depth overflow beyond
// maxChainWalkDepth so callers fail closed instead of evicting under
// truncated ancestry.
func dirtyChainMembersWith(
	ctx context.Context, cat *store_sqlite.Catalog, top int64,
) (members []int64, rootCommitID int64, err error) {
	if cat == nil {
		return nil, 0, nil
	}
	return walkDirtyChain(ctx, cat.GetViewGeneration, top)
}

func walkDirtyChain(ctx context.Context, get func(context.Context, int64) (store_sqlite.ViewGeneration, bool, error), top int64) (members []int64, rootCommitID int64, err error) {
	if top <= 0 {
		return nil, 0, nil
	}
	row, found, err := get(ctx, top)
	if err != nil {
		return nil, 0, err
	}
	if !found || row.GenerationKind != DirtyLayerGenerationKind {
		return nil, 0, nil
	}
	members = []int64{row.GenerationID}
	seen := map[int64]struct{}{row.GenerationID: {}}
	checkoutID, layerID := row.CheckoutID, row.LayerID
	for row.BaseGenerationID > 0 {
		next, found, err := get(ctx, row.BaseGenerationID)
		if err != nil {
			return nil, 0, err
		}
		if !found {
			return members, 0, nil
		}
		if next.GenerationKind == CommitLayerGenerationKind {
			return members, next.GenerationID, nil
		}
		if next.GenerationKind != DirtyLayerGenerationKind ||
			next.CheckoutID != checkoutID ||
			next.LayerID != layerID {
			return members, 0, nil
		}
		if _, dup := seen[next.GenerationID]; dup {
			return nil, 0, fmt.Errorf("dirty chain cycle at generation %d", next.GenerationID)
		}
		if len(members) >= maxChainWalkDepth {
			return nil, 0, fmt.Errorf("dirty chain depth exceeds %d at generation %d", maxChainWalkDepth, next.GenerationID)
		}
		seen[next.GenerationID] = struct{}{}
		members = append(members, next.GenerationID)
		row = next
	}
	return members, 0, nil
}

type retainedSnapEntry struct {
	generationID    int64
	lastUsedAt      time.Time
	graceUntil      time.Time
	seq             uint64
	commitID        int64
	baseCommitID    int64
	baseCommitKnown bool
}

type coordinatorRetainedSnapshot struct {
	coordinator   *CheckoutCoordinator
	checkoutID    string
	retained      []retainedSnapEntry
	retainedDirty []retainedSnapEntry
	routedCommit  int64
	routedDirty   int64
	routedHintSeq uint64
	basePinned    int64
	preferred     int64
}

type retainedEvictItem struct {
	coordIdx int
	id       int64
	isDirty  bool
	snapSeq  uint64
	commitID int64
}

type coordGenKey struct {
	coordIdx int
	genID    int64
}

type retainedHolder struct {
	coordIdx int
	entry    retainedSnapEntry
}

type globalRetainedCandidate struct {
	generationID int64
	lastUsedAt   time.Time
	graceUntil   time.Time
	isDirty      bool
	commitID     int64
	baseCommitID int64
	holders      []retainedHolder
	evicted      bool
}

func candidateBefore(a, b *globalRetainedCandidate, bytePressure bool, now time.Time) bool {
	// Count keeps its existing LRU order. Byte pressure sheds cold leaves
	// first, then the earliest expiring displaced route.
	if bytePressure && !a.graceUntil.Equal(b.graceUntil) && (now.Before(a.graceUntil) || now.Before(b.graceUntil)) {
		return a.graceUntil.Before(b.graceUntil)
	}
	if !a.lastUsedAt.Equal(b.lastUsedAt) {
		return a.lastUsedAt.Before(b.lastUsedAt)
	}
	if a.isDirty != b.isDirty {
		return a.isDirty
	}
	return a.generationID < b.generationID
}

// The count DAG collapses gaps, but indexed bytes also belong to uncached
// layers in those gaps. Each physical child has one base, so a child count
// suffices to tell when the last consumer of an uncached layer leaves.
type retainedLayerCharge struct {
	parent   int64
	indexed  int64
	known    bool
	children int // remaining consumers, for uncached parents only
}

type retainedLayerByteBudget struct {
	charges    map[int64]retainedLayerCharge
	remaining  int64
	accounting store_sqlite.PayloadCostState
}

func (b *retainedLayerByteBudget) tally() {
	s := RetainedCostSummary{Accounting: store_sqlite.PayloadCostKnown}
	for _, charge := range b.charges {
		s.add(0, charge.indexed, charge.known)
	}
	b.remaining, b.accounting = s.IndexedBytesEstimate, s.Accounting
}

func (b *retainedLayerByteBudget) release(id int64) {
	for {
		charge := b.charges[id]
		b.remaining -= min(b.remaining, charge.indexed)
		id = charge.parent
		parent := b.charges[id]
		if parent.children == 0 {
			return
		} // boundary, protected or separately cached
		parent.children--
		b.charges[id] = parent
		if parent.children != 0 {
			return
		}
	}
}

func (l *CheckoutLifecycle) retainedLayerCosts(
	ctx context.Context, rows *generationRowCache, candidates map[int64]*globalRetainedCandidate,
	routed map[int64]bool, snaps []coordinatorRetainedSnapshot, now time.Time, maxBytes int64,
) (retainedLayerByteBudget, error) {
	scope := RetainedCostScope{OwnerKind: checkoutLayerOwnerKind}
	b := retainedLayerByteBudget{charges: make(map[int64]retainedLayerCharge, len(candidates))}
	for id := range candidates {
		if shape := rows.layers[id]; independentCommit(shape) {
			b.charges[id] = retainedLayerCharge{indexed: shape.Cost.IndexedBytesEstimate, known: shape.Cost.Accounting == store_sqlite.PayloadCostKnown}
			continue
		}
		err := rows.walk(ctx, scope, id, false, func(row store_sqlite.ViewGeneration) bool {
			cost := rows.layers[row.GenerationID].Cost
			b.charges[row.GenerationID] = retainedLayerCharge{parent: row.BaseGenerationID, indexed: cost.IndexedBytesEstimate, known: cost.Accounting == store_sqlite.PayloadCostKnown}
			return !routed[row.BaseGenerationID]
		})
		if err != nil {
			return retainedLayerByteBudget{}, err
		}
	}
	exclude := func(row store_sqlite.ViewGeneration) bool {
		delete(b.charges, row.GenerationID)
		return true
	}
	if len(b.charges) > len(candidates) {
		// Phase 4 only had to protect cached ancestors of active routes.
		for id := range routed {
			if err := rows.walk(ctx, scope, id, false, exclude); err != nil {
				return retainedLayerByteBudget{}, err
			}
		}
		var missing []int64
		for id := range b.charges {
			if _, priced := rows.layers[id]; !priced {
				missing = append(missing, id)
			}
		}
		if len(missing) > 0 {
			batch, err := retainedCostCatalog(l.store, l.catalogHandle(), ctx).GenerationPayloadCosts(ctx, missing)
			if err != nil {
				return retainedLayerByteBudget{}, err
			}
			for id, cost := range batch.Costs {
				charge := b.charges[id]
				charge.indexed, charge.known = cost.IndexedBytesEstimate, cost.Accounting == store_sqlite.PayloadCostKnown
				b.charges[id] = charge
			}
		}
	}
	b.tally()
	if b.remaining <= maxBytes {
		return b, nil
	}
	// A leaf cannot be held via a routed descendant. Its indexed route
	// probe already covers dormant siblings; only parked reuse caches
	// can still pin it. Chains need the full sibling ancestry check.
	charged := len(b.charges)
	needRoutes := false
	for id := range b.charges {
		shape, found := rows.layers[id]
		if !found || shape.HasChildren {
			needRoutes = true
		} else if shape.HasCommitRoute {
			delete(b.charges, id)
		}
	}
	var pins map[int64]struct{}
	if needRoutes {
		var err error
		pins, err = l.retainedSiblingPins(ctx, snaps, candidates, now)
		if err != nil {
			return retainedLayerByteBudget{}, err
		}
	} else {
		pins = l.addParkedRetained(nil, now)
	}
	for id := range pins {
		if err := rows.walk(ctx, scope, id, false, exclude); err != nil {
			return retainedLayerByteBudget{}, err
		}
	}
	if len(b.charges) != charged {
		b.tally()
	}
	if b.remaining > maxBytes {
		// Count each physical edge once, including every child of a shared base.
		for _, charge := range b.charges {
			if parent, ok := b.charges[charge.parent]; ok && candidates[charge.parent] == nil {
				parent.children++
				b.charges[charge.parent] = parent
			}
		}
	}
	return b, nil
}

// Only projected excess warrants consulting parked caches and durable routes
// of siblings without a live coordinator (including dormant checkouts).
func (l *CheckoutLifecycle) retainedSiblingPins(
	ctx context.Context, snaps []coordinatorRetainedSnapshot, candidates map[int64]*globalRetainedCandidate, now time.Time,
) (map[int64]struct{}, error) {
	cat := retainedCostCatalog(l.store, l.catalogHandle(), ctx)
	holders := make([]bool, len(snaps))
	for _, cand := range candidates {
		for _, h := range cand.holders {
			holders[h.coordIdx] = true
		}
	}
	families, live := make(map[string]bool), make(map[string]bool, len(snaps))
	for i := range snaps {
		snap := &snaps[i]
		live[snap.checkoutID] = true
		if !holders[i] {
			continue
		}
		family := snap.coordinator.familyID
		if family == "" && snap.checkoutID != "" {
			checkout, _, err := cat.GetCheckout(ctx, snap.checkoutID)
			if err != nil {
				return nil, err
			}
			family = checkout.FamilyID
		}
		if family != "" {
			families[family] = true
		}
	}
	pins := l.addParkedRetained(nil, now)
	for family := range families {
		routes, err := cat.FamilyCommitRoutes(ctx, family)
		if err != nil {
			return nil, err
		}
		for checkoutID, id := range routes {
			if live[checkoutID] {
				continue
			}
			if pins == nil {
				pins = make(map[int64]struct{})
			}
			pins[id] = struct{}{}
		}
	}
	return pins, nil
}

// evictRetainedCoordinatorLayers reconciles all registered coordinators'
// reuse caches against catalog servability, idle TTL, and global unrouted
// count/byte budgets, handing evicted generations to l.oweRetirement.
// Returns true when catalog queries ran (so callers refresh coordinator/owed
// snapshots), and false when skipped, empty, throttled, or aborted before any
// mutation.
func (l *CheckoutLifecycle) evictRetainedCoordinatorLayers(
	ctx context.Context, coordinators []*CheckoutCoordinator,
) (ran bool) {
	if l == nil || len(coordinators) == 0 {
		return false
	}
	cat := l.catalogHandle()
	if cat == nil {
		return false
	}

	ttl := retainedLayerTTL()
	maxCount := maxRetainedLayers()
	maxBytes := maxRetainedLayerBytes()
	interval := retainedLayerSweepEvery
	if ttl > 0 && ttl < interval {
		interval = ttl
	}
	mutSeq := retainedLayerMutationSeq.Load()
	now := l.clock()
	rowCountersReady := l.store != nil && l.store.RowCountersReady()

	l.retainedSweep.mu.Lock()
	due := l.retainedSweep.lastSweep.IsZero() ||
		now.Before(l.retainedSweep.lastSweep) ||
		now.Sub(l.retainedSweep.lastSweep) >= interval ||
		mutSeq != l.retainedSweep.lastMutationSeq ||
		ttl != l.retainedSweep.lastTTL ||
		maxCount != l.retainedSweep.lastMaxCount ||
		maxBytes != l.retainedSweep.lastMaxBytes ||
		(rowCountersReady && l.retainedSweep.lastDeferredByteBudgetNotReady) ||
		(!l.retainedSweep.nextGraceExpiry.IsZero() && !now.Before(l.retainedSweep.nextGraceExpiry))
	l.retainedSweep.mu.Unlock()
	if !due {
		return false
	}

	var deferredByteBudget bool
	var graceBytes int64
	var graceExpiry time.Time
	recordSweep := func() {
		l.retainedSweep.mu.Lock()
		l.retainedSweep.lastSweep = now
		l.retainedSweep.lastMutationSeq = mutSeq
		l.retainedSweep.lastTTL = ttl
		l.retainedSweep.lastMaxCount = maxCount
		l.retainedSweep.lastMaxBytes = maxBytes
		l.retainedSweep.lastDeferredByteBudgetNotReady = deferredByteBudget
		l.retainedSweep.nextGraceExpiry = graceExpiry
		l.retainedSweep.mu.Unlock()
		viewmetrics.SetGauge(viewmetrics.RetainedLayerGraceBytes, graceBytes)
	}

	// Phase 1 — Snapshot under per-coordinator locks (no l.coordMu held;
	// c.compaction.mu strictly before c.mu).
	snaps := make([]coordinatorRetainedSnapshot, 0, len(coordinators))
	hasAnyID := false
	for _, c := range coordinators {
		if c == nil {
			continue
		}
		preferred := c.preferredDirtyParent()
		c.mu.Lock()
		snap := coordinatorRetainedSnapshot{
			coordinator:   c,
			checkoutID:    c.checkoutID,
			routedCommit:  c.routedCommit,
			routedDirty:   c.routedDirty,
			routedHintSeq: c.routedHintSeq,
			basePinned:    c.basePinned,
			preferred:     preferred,
		}
		seenCommit := make(map[int64]struct{}, len(c.retained))
		for _, entry := range c.retained {
			if entry.generationID <= 0 {
				continue
			}
			meta, ok := c.retainedMeta[entry.generationID]
			if !ok {
				baseID, baseKnown := commitKeyBaseID(entry.key)
				c.touchRetainedMetaLocked(entry.generationID, 0, baseID, baseKnown, now)
				meta = c.retainedMeta[entry.generationID]
			} else if !meta.baseCommitKnown {
				if baseID, baseKnown := commitKeyBaseID(entry.key); baseKnown {
					meta.baseCommitID = baseID
					meta.baseCommitKnown = true
					c.retainedMeta[entry.generationID] = meta
				}
			}
			if _, dup := seenCommit[entry.generationID]; dup {
				continue
			}
			seenCommit[entry.generationID] = struct{}{}
			snap.retained = append(snap.retained, retainedSnapEntry{
				generationID:    entry.generationID,
				lastUsedAt:      meta.lastUsedAt,
				graceUntil:      meta.graceUntil,
				seq:             meta.seq,
				baseCommitID:    meta.baseCommitID,
				baseCommitKnown: meta.baseCommitKnown,
			})
		}
		seenDirty := make(map[int64]struct{}, len(c.retainedDirty))
		for _, entry := range c.retainedDirty {
			if entry.generationID <= 0 {
				continue
			}
			meta, ok := c.retainedMeta[entry.generationID]
			if !ok {
				c.touchRetainedMetaLocked(entry.generationID, dirtyKeyRootCommitID(entry.key), 0, false, now)
				meta = c.retainedMeta[entry.generationID]
			} else if meta.commitID == 0 {
				if root := dirtyKeyRootCommitID(entry.key); root > 0 {
					meta.commitID = root
					c.retainedMeta[entry.generationID] = meta
				}
			}
			if _, dup := seenDirty[entry.generationID]; dup {
				continue
			}
			seenDirty[entry.generationID] = struct{}{}
			snap.retainedDirty = append(snap.retainedDirty, retainedSnapEntry{
				generationID: entry.generationID,
				lastUsedAt:   meta.lastUsedAt,
				graceUntil:   meta.graceUntil,
				seq:          meta.seq,
				commitID:     meta.commitID,
			})
		}
		c.mu.Unlock()

		if len(snap.retained) > 0 || len(snap.retainedDirty) > 0 ||
			snap.routedDirty > 0 || snap.routedCommit > 0 ||
			snap.basePinned > 0 || snap.preferred > 0 {
			hasAnyID = true
		}
		snaps = append(snaps, snap)
	}
	if !hasAnyID {
		recordSweep()
		return false
	}

	// Phase 2 — Read the live slots and all retained generations together.
	// The catalog follows both slots even if our in-memory hints are stale.
	sweepCtx, cancel := context.WithTimeout(ctx, deferredRetirementDiscoveryTimeout)
	defer cancel()
	checkoutIDs := make([]string, 0, len(snaps))
	uniqueIDs := make([]int64, 0, 2*len(snaps))
	uniqueIDSet := make(map[int64]struct{})
	phase1IDs := make([][]int64, len(snaps))
	var hasRetained bool
	for i := range snaps {
		snap := &snaps[i]
		if snap.checkoutID != "" {
			checkoutIDs = append(checkoutIDs, snap.checkoutID)
		}
		hasRetained = hasRetained || len(snap.retained) > 0 || len(snap.retainedDirty) > 0
		localSet := make(map[int64]struct{})
		addLocal := func(id int64) {
			if id <= 0 {
				return
			}
			if _, dup := localSet[id]; dup {
				return
			}
			localSet[id] = struct{}{}
			phase1IDs[i] = append(phase1IDs[i], id)
			if _, dup := uniqueIDSet[id]; !dup {
				uniqueIDSet[id] = struct{}{}
				uniqueIDs = append(uniqueIDs, id)
			}
		}
		addLocal(snap.routedCommit)
		addLocal(snap.routedDirty)
		addLocal(snap.basePinned)
		addLocal(snap.preferred)
		for _, e := range snap.retained {
			addLocal(e.generationID)
		}
		for _, e := range snap.retainedDirty {
			addLocal(e.generationID)
		}
	}
	price := maxBytes > 0 && hasRetained && (rowCountersReady || l.store == nil)
	reader := retainedCostCatalog(l.store, cat, sweepCtx)
	snapshot, err := reader.RetainedLayerSnapshot(sweepCtx, checkoutIDs, uniqueIDs, price)
	if err != nil && price && sweepCtx.Err() == nil {
		// Retry the entire snapshot without pricing, never combine a newer
		// set of generation states with older routes.
		if l.logger != nil {
			l.logger.Debug("indexer: skipping retained layer pricing", zap.Error(err))
		}
		price = false
		snapshot, err = reader.RetainedLayerSnapshot(sweepCtx, checkoutIDs, uniqueIDs, false)
	}
	if err != nil {
		return false
	}
	shapes := snapshot.Layers

	// Phase 3 — Sync servable DB route hints & prune non-servable entries across
	// all 6 coordinator fields.
	isServable := func(id int64) bool {
		if id <= 0 {
			return false
		}
		row, ok := shapes[id]
		return ok && servableGeneration(row.State)
	}
	prunedNonServableIDs := make(map[int64]struct{})
	for i := range snaps {
		snap := &snaps[i]
		if snap.checkoutID != "" {
			var servableCommit, servableDirty int64
			if route, ok := snapshot.Routes[snap.checkoutID]; ok {
				if isServable(route.CommitGenerationID) {
					servableCommit = route.CommitGenerationID
				}
				if isServable(route.DirtyGenerationID) {
					servableDirty = route.DirtyGenerationID
				}
			}
			prevCommit, prevDirty, synced := snap.coordinator.syncRoutedHintsIfUnchanged(
				snap, servableCommit, servableDirty, now,
			)
			snap.routedCommit = servableCommit
			snap.routedDirty = servableDirty
			if synced {
				if prevCommit > 0 && prevCommit != servableCommit && !isServable(prevCommit) {
					prunedNonServableIDs[prevCommit] = struct{}{}
				}
				if prevDirty > 0 && prevDirty != servableDirty && !isServable(prevDirty) {
					prunedNonServableIDs[prevDirty] = struct{}{}
				}
			}
		}
		for _, id := range phase1IDs[i] {
			if isServable(id) {
				continue
			}
			if snap.coordinator.pruneNonServableGenerationOpt(id, false) {
				prunedNonServableIDs[id] = struct{}{}
			}
			if snap.basePinned == id {
				snap.basePinned = 0
			}
			if snap.routedDirty == id {
				snap.routedDirty = 0
			}
			if snap.routedCommit == id {
				snap.routedCommit = 0
			}
			if snap.preferred == id {
				snap.preferred = 0
			}
			keptRetained := snap.retained[:0]
			for _, e := range snap.retained {
				if e.generationID != id {
					keptRetained = append(keptRetained, e)
				}
			}
			snap.retained = keptRetained
			keptDirty := snap.retainedDirty[:0]
			for _, e := range snap.retainedDirty {
				if e.generationID != id {
					keptDirty = append(keptDirty, e)
				}
			}
			snap.retainedDirty = keptDirty
		}
	}
	prunedNonServable := len(prunedNonServableIDs)
	if prunedNonServable > 0 {
		notifyDeferredRetirementWork()
	}

	// Phase 4 — Prove that the set fits before allocating graph indexes.
	routedGlobal := make(map[int64]bool)
	for i := range snaps {
		snap := &snaps[i]
		for _, id := range [...]int64{snap.routedCommit, snap.routedDirty, snap.preferred, snap.basePinned} {
			if id > 0 {
				routedGlobal[id] = true
			}
		}
	}
	var flat bool
	if price {
		var fits bool
		flat, fits = flatRetainedBudget(snaps, shapes, routedGlobal, now, ttl, maxCount, maxBytes)
		if fits && prunedNonServable == 0 {
			recordSweep()
			return true
		}
	}
	var deps retainedLayerGraph
	var costRows *generationRowCache
	if price {
		costRows = &generationRowCache{cat: cat, layers: shapes}
	}
	if !flat {
		getLayer := cat.GetViewGeneration
		if price {
			getLayer = costRows.get
		}
		if !deps.build(sweepCtx, snaps, shapes, getLayer, routedGlobal, now, ttl) {
			return true
		}
	}
	evictOrder := deps.evictOrder
	// Phase 5 — Global cross-checkout count + byte budget (unified leaf-first DAG
	// over remaining globally unrouted entries).
	globalCandidates := make(map[int64]*globalRetainedCandidate)
	for idx := range snaps {
		snap := &snaps[idx]
		for _, cm := range snap.retained {
			if routedGlobal[cm.generationID] || (!flat && deps.markedCommit[idx][cm.generationID]) {
				continue
			}
			cand, ok := globalCandidates[cm.generationID]
			if !ok {
				cand = &globalRetainedCandidate{
					generationID: cm.generationID,
					lastUsedAt:   cm.lastUsedAt,
					isDirty:      false,
					baseCommitID: deps.commitBase[cm.generationID],
				}
				globalCandidates[cm.generationID] = cand
			} else {
				if cm.lastUsedAt.After(cand.lastUsedAt) {
					cand.lastUsedAt = cm.lastUsedAt
				}
				if cand.baseCommitID == 0 && deps.commitBase[cm.generationID] > 0 {
					cand.baseCommitID = deps.commitBase[cm.generationID]
				}
			}
			if cm.graceUntil.After(cand.graceUntil) {
				cand.graceUntil = cm.graceUntil
			}
			cand.holders = append(cand.holders, retainedHolder{coordIdx: idx, entry: cm})
		}
		for _, d := range snap.retainedDirty {
			if routedGlobal[d.generationID] || deps.markedDirty[idx][d.generationID] {
				continue
			}
			ancCommit := deps.dirtyCommitAncestor[coordGenKey{coordIdx: idx, genID: d.generationID}]
			if ancCommit == 0 {
				ancCommit = d.commitID
			}
			cand, ok := globalCandidates[d.generationID]
			if !ok {
				cand = &globalRetainedCandidate{
					generationID: d.generationID,
					lastUsedAt:   d.lastUsedAt,
					isDirty:      true,
					commitID:     ancCommit,
				}
				globalCandidates[d.generationID] = cand
			} else {
				if d.lastUsedAt.After(cand.lastUsedAt) {
					cand.lastUsedAt = d.lastUsedAt
				}
				cand.isDirty = true
				if cand.commitID == 0 && ancCommit > 0 {
					cand.commitID = ancCommit
				}
			}
			if d.graceUntil.After(cand.graceUntil) {
				cand.graceUntil = d.graceUntil
			}
			cand.holders = append(cand.holders, retainedHolder{coordIdx: idx, entry: d})
		}
	}

	budget := retainedLayerByteBudget{accounting: store_sqlite.PayloadCostUnknown}
	if (maxCount > 0 || maxBytes > 0) && len(globalCandidates) > 0 {
		globalChildren := make(map[int64]map[int64]struct{})
		globalParents := make(map[int64][]int64)
		addGlobalEdge := func(parent, child int64) {
			if parent <= 0 || child <= 0 || parent == child {
				return
			}
			if _, ok := globalCandidates[parent]; !ok {
				return
			}
			if _, ok := globalCandidates[child]; !ok {
				return
			}
			if globalChildren[parent] == nil {
				globalChildren[parent] = make(map[int64]struct{})
			}
			if _, exists := globalChildren[parent][child]; !exists {
				globalChildren[parent][child] = struct{}{}
				globalParents[child] = append(globalParents[child], parent)
			}
		}
		for _, group := range deps.retainedChildren {
			for parent, children := range group {
				for child := range children {
					addGlobalEdge(parent, child)
				}
			}
		}
		for _, cand := range globalCandidates {
			if cand.isDirty && cand.commitID > 0 {
				addGlobalEdge(cand.commitID, cand.generationID)
			}
			if !cand.isDirty && cand.baseCommitID > 0 {
				addGlobalEdge(cand.baseCommitID, cand.generationID)
			}
		}

		deferredByteBudget = maxBytes > 0 && !rowCountersReady
		if price {
			costs, err := l.retainedLayerCosts(sweepCtx, costRows, globalCandidates, routedGlobal, snaps, now, maxBytes)
			if sweepCtx.Err() != nil {
				return true
			}
			if err == nil {
				budget = costs
			} else if l.logger != nil {
				l.logger.Debug("indexer: skipping retained layer byte budget", zap.Error(err))
			}
		}
		hardLimit := addSaturatingInt64(maxBytes, maxBytes/4)
		for totalCount := len(globalCandidates); ; totalCount-- {
			overCount := maxCount > 0 && totalCount > maxCount
			if !overCount && budget.remaining <= maxBytes {
				break
			}
			var best *globalRetainedCandidate
			for _, cand := range globalCandidates {
				if cand.evicted || len(globalChildren[cand.generationID]) > 0 {
					continue
				}
				// Neither an external pin nor an unpriced row can pay down a byte excess.
				if !overCount && !budget.charges[cand.generationID].known {
					continue
				}
				if best == nil || candidateBefore(cand, best, !overCount, now) {
					best = cand
				}
			}
			if best == nil {
				break
			}
			// Never grant slack on incomplete evidence. Hard pressure can
			// evict a hot leaf, but cannot override any retirement guard.
			if !overCount && now.Before(best.graceUntil) && budget.accounting == store_sqlite.PayloadCostKnown && budget.remaining <= hardLimit {
				graceBytes, graceExpiry = budget.remaining-maxBytes, best.graceUntil
				break
			}
			best.evicted = true
			if budget.remaining > maxBytes {
				budget.release(best.generationID)
			}
			for _, h := range best.holders {
				evictOrder = append(evictOrder, retainedEvictItem{
					coordIdx: h.coordIdx,
					id:       best.generationID,
					isDirty:  best.isDirty,
					snapSeq:  h.entry.seq,
					commitID: best.commitID,
				})
			}
			for _, parent := range globalParents[best.generationID] {
				delete(globalChildren[parent], best.generationID)
			}
		}
	}

	// Phase 6 — Apply global evictions leaf-first with resurrection propagation
	// and deterministic sequence TOCTOU guard, then hand off truly unretained
	// IDs to l.oweRetirement.
	l.retainedSweep.mu.Lock()
	hook := l.retainedSweep.beforeApply
	l.retainedSweep.mu.Unlock()
	if hook != nil {
		hook()
	}

	resurrectedLocal := make([]map[int64]bool, len(snaps))
	resurrectedGlobal := make(map[int64]bool)
	markCommitResurrected := func(cid int64) {
		visited := make(map[int64]bool)
		for cur := cid; cur > 0 && !visited[cur]; cur = deps.commitBase[cur] {
			visited[cur] = true
			resurrectedGlobal[cur] = true
		}
	}
	markResurrected := func(coordIdx int, id int64, isDirty bool, commitID int64) {
		if isDirty {
			if resurrectedLocal[coordIdx] == nil {
				resurrectedLocal[coordIdx] = make(map[int64]bool)
			}
			visited := make(map[int64]bool)
			for cur := id; cur > 0 && !visited[cur]; cur = deps.retainedParent[coordIdx][cur] {
				visited[cur] = true
				resurrectedLocal[coordIdx][cur] = true
			}
			if commitID > 0 {
				markCommitResurrected(commitID)
			}
			return
		}
		markCommitResurrected(id)
	}

	actuallyEvicted := make(map[int64]struct{})
	for _, item := range evictOrder {
		if (item.isDirty && resurrectedLocal[item.coordIdx][item.id]) ||
			(!item.isDirty && resurrectedGlobal[item.id]) {
			markResurrected(item.coordIdx, item.id, item.isDirty, item.commitID)
			continue
		}
		if snaps[item.coordIdx].coordinator.evictRetainedEntry(item.id, item.isDirty, item.snapSeq) {
			actuallyEvicted[item.id] = struct{}{}
		} else {
			markResurrected(item.coordIdx, item.id, item.isDirty, item.commitID)
		}
	}

	var toOwe []int64
	for id := range actuallyEvicted {
		if routedGlobal[id] {
			continue
		}
		if l.anyRegisteredCoordinatorRetains(id) || l.anyRegisteredCoordinatorRoutedHint(id) {
			continue
		}
		toOwe = append(toOwe, id)
	}
	if len(toOwe) > 0 {
		l.oweRetirement(toOwe...)
	}
	recordSweep()
	if (len(toOwe) > 0 || prunedNonServable > 0) && l.logger != nil {
		l.logger.Info("indexer: reconciled retained coordinator layer budget",
			zap.Int("evicted", len(toOwe)),
			zap.Int("pruned_non_servable", prunedNonServable),
			zap.Duration("ttl", ttl),
			zap.Int("max_layers", maxCount),
			zap.String("accounting", string(budget.accounting)),
			zap.Int64("max_bytes", maxBytes))
	}
	return true
}

func independentCommit(s store_sqlite.RetainedLayerShape) bool {
	return !s.HasChildren && s.OwnerKind == checkoutLayerOwnerKind && s.GenerationKind == CommitLayerGenerationKind &&
		(s.BaseGenerationID == 0 || s.BaseGenerationKind == DedicatedBaseGenerationKind)
}

// A flat set has no hidden parent costs and needs no dependency ordering.
// A TTL expiry is per holder, so check it before deduplicating physical IDs.
// Parked reuse pins can only reduce the byte charge; resolve them on excess.
func flatRetainedBudget(snaps []coordinatorRetainedSnapshot, shapes map[int64]store_sqlite.RetainedLayerShape, routed map[int64]bool,
	now time.Time, ttl time.Duration, maxCount int, maxBytes int64) (flat, fits bool) {
	var count int
	var total int64
	seen := make(map[int64]struct{})
	for i := range snaps {
		snap := &snaps[i]
		if len(snap.retainedDirty) > 0 || snap.preferred > 0 {
			return false, false
		}
		for _, cm := range snap.retained {
			id := cm.generationID
			if routed[id] {
				continue
			}
			if ttl > 0 && now.Sub(cm.lastUsedAt) >= ttl {
				return false, false
			}
			if _, dup := seen[id]; dup {
				continue
			}
			s := shapes[id]
			if !independentCommit(s) || s.Cost.Accounting != store_sqlite.PayloadCostKnown {
				return false, false
			}
			seen[id] = struct{}{}
			count++
			if !s.HasCommitRoute {
				total = addSaturatingInt64(total, s.Cost.IndexedBytesEstimate)
			}
		}
	}
	return true, (maxCount <= 0 || count <= maxCount) && total <= maxBytes
}

// Only chains and per-holder TTL expiry need these intermediate indexes.
// The zero value describes independent commits with no pending evictions.
type retainedLayerGraph struct {
	commitBase                map[int64]int64
	retainedChildren          []map[int64]map[int64]struct{}
	retainedParent            []map[int64]int64
	dirtyCommitAncestor       map[coordGenKey]int64
	markedCommit, markedDirty []map[int64]bool
	evictOrder                []retainedEvictItem
}

func (g *retainedLayerGraph) build(sweepCtx context.Context, snaps []coordinatorRetainedSnapshot, shapes map[int64]store_sqlite.RetainedLayerShape,
	getLayer func(context.Context, int64) (store_sqlite.ViewGeneration, bool, error), routedGlobal map[int64]bool, now time.Time, ttl time.Duration) bool {
	aliveCommits := make([]map[int64]bool, len(snaps))
	routedCommits := make(map[int64]bool)
	for idx := range snaps {
		snap := &snaps[idx]
		aliveCommits[idx] = make(map[int64]bool)
		if snap.routedCommit > 0 {
			aliveCommits[idx][snap.routedCommit] = true
			routedCommits[snap.routedCommit] = true
		}
		if snap.basePinned > 0 {
			aliveCommits[idx][snap.basePinned] = true
		}
		for _, cm := range snap.retained {
			aliveCommits[idx][cm.generationID] = true
		}
	}

	// Active dirty-chain & preferred-chain protection.
	walkedRoutedDirty := make([]bool, len(snaps))
	for idx := range snaps {
		snap := &snaps[idx]
		needActiveWalk := snap.preferred > 0
		if !needActiveWalk {
			for _, d := range snap.retainedDirty {
				if shapes[d.generationID].HasChildren {
					needActiveWalk = true
					break
				}
			}
		}
		if !needActiveWalk {
			continue
		}
		if snap.routedDirty > 0 {
			walkedRoutedDirty[idx] = true
			members, rootCommit, err := walkDirtyChain(sweepCtx, getLayer, snap.routedDirty)
			if err != nil {
				return false
			}
			for _, m := range members {
				routedGlobal[m] = true
			}
			if rootCommit > 0 {
				routedGlobal[rootCommit] = true
				aliveCommits[idx][rootCommit] = true
				routedCommits[rootCommit] = true
			}
		}
		if snap.preferred > 0 {
			members, rootCommit, err := walkDirtyChain(sweepCtx, getLayer, snap.preferred)
			if err != nil {
				return false
			}
			for _, m := range members {
				routedGlobal[m] = true
			}
			if rootCommit > 0 {
				routedGlobal[rootCommit] = true
				aliveCommits[idx][rootCommit] = true
				routedCommits[rootCommit] = true
			}
		}
	}

	// Borrowed commit-over-commit ancestry protection and unrouted commit DAG.
	survivingCommits := make(map[int64]bool)
	survivingUnprotectedCommits := make(map[int64]bool)
	for idx := range snaps {
		for _, cm := range snaps[idx].retained {
			survivingCommits[cm.generationID] = true
			if !routedGlobal[cm.generationID] {
				survivingUnprotectedCommits[cm.generationID] = true
			}
		}
	}
	hasAnyUnprotectedCommitWithChildren := false
	for id := range survivingUnprotectedCommits {
		if shapes[id].HasChildren {
			hasAnyUnprotectedCommitWithChildren = true
			break
		}
	}

	commitBase := make(map[int64]int64)
	globalCommitChildren := make(map[int64]map[int64]struct{})
	remainingCommitHolders := make(map[int64]int)
	var resolveCommitBase func(id int64) (int64, error)
	if hasAnyUnprotectedCommitWithChildren {
		for idx := range snaps {
			snap := &snaps[idx]
			if snap.routedDirty <= 0 || walkedRoutedDirty[idx] {
				continue
			}
			walkedRoutedDirty[idx] = true
			_, rootCommit, err := walkDirtyChain(sweepCtx, getLayer, snap.routedDirty)
			if err != nil {
				return false
			}
			if rootCommit > 0 {
				routedCommits[rootCommit] = true
				if survivingCommits[rootCommit] {
					routedGlobal[rootCommit] = true
					for j := range snaps {
						for _, cm := range snaps[j].retained {
							if cm.generationID == rootCommit {
								aliveCommits[j][rootCommit] = true
								break
							}
						}
					}
				}
			}
		}
		knownCommitBase := make(map[int64]int64)
		for idx := range snaps {
			for _, cm := range snaps[idx].retained {
				if cm.baseCommitKnown {
					knownCommitBase[cm.generationID] = cm.baseCommitID
					if shape := shapes[cm.generationID]; shape.BaseGenerationKind == DedicatedBaseGenerationKind {
						knownCommitBase[shape.BaseGenerationID] = 0
					}
				}
			}
		}
		resolveCommitBase = func(id int64) (int64, error) {
			if b, ok := knownCommitBase[id]; ok {
				return b, nil
			}
			row, found, err := getLayer(sweepCtx, id)
			if err != nil {
				return 0, err
			}
			var b int64
			if found && row.GenerationKind == CommitLayerGenerationKind {
				b = row.BaseGenerationID
			}
			knownCommitBase[id] = b
			return b, nil
		}
		// Transitive active borrowed-parent protection via BFS from routedCommits.
		// Continue walking through uncached intermediate parents so older retained
		// ancestors remain protected, while marking only cached entries.
		queue := make([]int64, 0, len(routedCommits))
		depth := make(map[int64]int, len(routedCommits))
		for id := range routedCommits {
			queue = append(queue, id)
			depth[id] = 0
		}
		for len(queue) > 0 {
			id := queue[0]
			queue = queue[1:]
			d := depth[id]
			if d >= graphview.MaxGenerationAncestryDepth {
				return false
			}
			base, err := resolveCommitBase(id)
			if err != nil {
				return false
			}
			if base <= 0 {
				continue
			}
			if survivingCommits[base] {
				routedGlobal[base] = true
				for idx := range snaps {
					for _, cm := range snaps[idx].retained {
						if cm.generationID == base {
							aliveCommits[idx][base] = true
							break
						}
					}
				}
			}
			if _, seen := depth[base]; !seen {
				depth[base] = d + 1
				queue = append(queue, base)
			}
		}
	}

	// Recompute unprotected commits after borrowed-parent BFS may have promoted
	// commits into protected/routedGlobal.
	allUnprotectedCommits := make(map[int64]bool)
	for idx := range snaps {
		for _, cm := range snaps[idx].retained {
			if !routedGlobal[cm.generationID] {
				allUnprotectedCommits[cm.generationID] = true
			}
		}
	}

	var nearestUnprotectedCommitAncestor func(start int64) (int64, bool)
	if hasAnyUnprotectedCommitWithChildren {
		nearestUnprotectedCommitAncestor = func(start int64) (int64, bool) {
			walkSeen := map[int64]bool{start: true}
			cur := start
			for steps := 0; steps < graphview.MaxGenerationAncestryDepth; steps++ {
				base, err := resolveCommitBase(cur)
				if err != nil {
					return 0, false
				}
				if base <= 0 {
					return 0, true
				}
				if walkSeen[base] {
					return 0, false
				}
				walkSeen[base] = true
				if routedGlobal[base] {
					return 0, true
				}
				if allUnprotectedCommits[base] {
					return base, true
				}
				cur = base
			}
			return 0, false
		}
		// Unrouted commit-to-commit DAG edges, collapsing across uncached
		// intermediate parents so leaf-first eviction and Phase 6 resurrection
		// preserve transitive commit ancestry.
		resolvedUnrouted := make(map[int64]bool)
		for idx := range snaps {
			for _, cm := range snaps[idx].retained {
				if !allUnprotectedCommits[cm.generationID] {
					continue
				}
				remainingCommitHolders[cm.generationID]++
				if resolvedUnrouted[cm.generationID] {
					continue
				}
				resolvedUnrouted[cm.generationID] = true
				base, ok := nearestUnprotectedCommitAncestor(cm.generationID)
				if !ok {
					return false
				}
				if base > 0 {
					commitBase[cm.generationID] = base
					if globalCommitChildren[base] == nil {
						globalCommitChildren[base] = make(map[int64]struct{})
					}
					globalCommitChildren[base][cm.generationID] = struct{}{}
				}
			}
		}
	}

	// Gap-collapsing unrouted dirty-chain DAG & root-commit resolution.
	retainedChildren := make([]map[int64]map[int64]struct{}, len(snaps))
	retainedParent := make([]map[int64]int64, len(snaps))
	for idx := range snaps {
		snap := &snaps[idx]
		retainedChildren[idx] = make(map[int64]map[int64]struct{})
		retainedParent[idx] = make(map[int64]int64)
		unprotectedDirtySet := make(map[int64]bool, len(snap.retainedDirty))
		hasAnyChainedDirty := false
		for i := range snap.retainedDirty {
			id := snap.retainedDirty[i].generationID
			if routedGlobal[id] {
				continue
			}
			unprotectedDirtySet[id] = true
			if shapes[id].HasChildren {
				hasAnyChainedDirty = true
			}
		}
		for i := range snap.retainedDirty {
			e := &snap.retainedDirty[i]
			if !unprotectedDirtySet[e.generationID] {
				continue
			}
			if !hasAnyChainedDirty && e.commitID > 0 && aliveCommits[idx][e.commitID] {
				continue
			}
			members, rootCommit, err := walkDirtyChain(sweepCtx, getLayer, e.generationID)
			if err != nil {
				return false
			}
			if rootCommit > 0 {
				e.commitID = rootCommit
			}
			if len(members) > 1 {
				lastRetained := members[0]
				for _, m := range members[1:] {
					if unprotectedDirtySet[m] {
						if retainedChildren[idx][m] == nil {
							retainedChildren[idx][m] = make(map[int64]struct{})
						}
						retainedChildren[idx][m][lastRetained] = struct{}{}
						retainedParent[idx][lastRetained] = m
						lastRetained = m
					}
				}
			}
		}
	}

	// Global commit-to-dirty edges across all coordinators.
	globalCommitDirtyChildren := make(map[int64]map[coordGenKey]struct{})
	dirtyCommitAncestor := make(map[coordGenKey]int64)
	totalSurvivingEntries := 0
	for idx := range snaps {
		totalSurvivingEntries += len(snaps[idx].retained) + len(snaps[idx].retainedDirty)
		for _, e := range snaps[idx].retainedDirty {
			if routedGlobal[e.generationID] {
				continue
			}
			if e.commitID <= 0 {
				continue
			}
			anc := e.commitID
			if !allUnprotectedCommits[anc] {
				if nearestUnprotectedCommitAncestor == nil || routedGlobal[anc] {
					continue
				}
				var ok bool
				anc, ok = nearestUnprotectedCommitAncestor(anc)
				if !ok {
					return false
				}
				if anc <= 0 {
					continue
				}
			}
			key := coordGenKey{coordIdx: idx, genID: e.generationID}
			dirtyCommitAncestor[key] = anc
			if globalCommitDirtyChildren[anc] == nil {
				globalCommitDirtyChildren[anc] = make(map[coordGenKey]struct{})
			}
			globalCommitDirtyChildren[anc][key] = struct{}{}
		}
	}

	// Unified cross-coordinator orphan-root & leaf-first TTL eviction.
	markedDirty := make([]map[int64]bool, len(snaps))
	markedCommit := make([]map[int64]bool, len(snaps))
	for idx := range snaps {
		markedDirty[idx] = make(map[int64]bool)
		markedCommit[idx] = make(map[int64]bool)
	}
	var evictOrder []retainedEvictItem
	for round := 0; round < totalSurvivingEntries; round++ {
		progressed := false
		for idx := range snaps {
			snap := &snaps[idx]
			for _, e := range snap.retainedDirty {
				if routedGlobal[e.generationID] || markedDirty[idx][e.generationID] {
					continue
				}
				if len(retainedChildren[idx][e.generationID]) > 0 {
					continue
				}
				orphaned := e.commitID > 0 && !aliveCommits[idx][e.commitID]
				expired := ttl > 0 && now.Sub(e.lastUsedAt) >= ttl
				if !orphaned && !expired {
					continue
				}
				key := coordGenKey{coordIdx: idx, genID: e.generationID}
				ancCommit := dirtyCommitAncestor[key]
				if ancCommit == 0 {
					ancCommit = e.commitID
				}
				markedDirty[idx][e.generationID] = true
				evictOrder = append(evictOrder, retainedEvictItem{
					coordIdx: idx,
					id:       e.generationID,
					isDirty:  true,
					snapSeq:  e.seq,
					commitID: ancCommit,
				})
				if parent := retainedParent[idx][e.generationID]; parent > 0 {
					delete(retainedChildren[idx][parent], e.generationID)
				}
				if anc := dirtyCommitAncestor[key]; anc > 0 {
					delete(globalCommitDirtyChildren[anc], key)
				}
				progressed = true
			}
			for _, cm := range snap.retained {
				if routedGlobal[cm.generationID] || markedCommit[idx][cm.generationID] {
					continue
				}
				if len(globalCommitDirtyChildren[cm.generationID]) > 0 || len(globalCommitChildren[cm.generationID]) > 0 {
					continue
				}
				if ttl <= 0 || now.Sub(cm.lastUsedAt) < ttl {
					continue
				}
				markedCommit[idx][cm.generationID] = true
				evictOrder = append(evictOrder, retainedEvictItem{
					coordIdx: idx,
					id:       cm.generationID,
					isDirty:  false,
					snapSeq:  cm.seq,
				})
				if snap.routedCommit != cm.generationID {
					delete(aliveCommits[idx], cm.generationID)
				}
				if remainingCommitHolders[cm.generationID] > 0 {
					remainingCommitHolders[cm.generationID]--
					if remainingCommitHolders[cm.generationID] == 0 {
						if base := commitBase[cm.generationID]; base > 0 {
							delete(globalCommitChildren[base], cm.generationID)
						}
					}
				}
				progressed = true
			}
		}
		if !progressed {
			break
		}
	}

	g.commitBase, g.retainedChildren, g.retainedParent = commitBase, retainedChildren, retainedParent
	g.dirtyCommitAncestor = dirtyCommitAncestor
	g.markedCommit, g.markedDirty, g.evictOrder = markedCommit, markedDirty, evictOrder
	return true
}

// coordinatorRetainedSet collects every positive generation ID held in live
// coordinators' reuse caches or routed slot hints. basePinned and
// compaction.preferred are deliberately excluded so standalone pins or
// preferred hints never suppress orphan discovery or basePinRelease.
func (l *CheckoutLifecycle) coordinatorRetainedSet(coordinators []*CheckoutCoordinator) map[int64]struct{} {
	if len(coordinators) == 0 {
		return nil
	}
	out := make(map[int64]struct{})
	for _, c := range coordinators {
		if c == nil {
			continue
		}
		c.mu.Lock()
		for _, entry := range c.retained {
			if entry.generationID > 0 {
				out[entry.generationID] = struct{}{}
			}
		}
		for _, entry := range c.retainedDirty {
			if entry.generationID > 0 {
				out[entry.generationID] = struct{}{}
			}
		}
		if c.routedDirty > 0 {
			out[c.routedDirty] = struct{}{}
		}
		if c.routedCommit > 0 {
			out[c.routedCommit] = struct{}{}
		}
		c.mu.Unlock()
	}
	if len(out) == 0 {
		return nil
	}
	return out
}

func (l *CheckoutLifecycle) anyRegisteredCoordinatorRetains(generationID int64) bool {
	if l == nil || generationID <= 0 {
		return false
	}
	for _, c := range l.registeredCoordinators() {
		c.mu.Lock()
		held := c.routedDirty == generationID
		if !held {
			for _, entry := range c.retained {
				if entry.generationID == generationID {
					held = true
					break
				}
			}
		}
		if !held {
			for _, entry := range c.retainedDirty {
				if entry.generationID == generationID {
					held = true
					break
				}
			}
		}
		c.mu.Unlock()
		if held {
			return true
		}
	}
	return false
}

func (l *CheckoutLifecycle) anyRegisteredCoordinatorRoutedHint(generationID int64) bool {
	if l == nil || generationID <= 0 {
		return false
	}
	for _, c := range l.registeredCoordinators() {
		c.mu.Lock()
		hit := c.routedCommit == generationID || c.routedDirty == generationID
		c.mu.Unlock()
		if hit {
			return true
		}
	}
	return false
}

// anyRegisteredCoordinatorRoutesInCatalog checks whether any live registered
// coordinator's catalog route actively references generationID (covering cold
// restarts where a coordinator has not yet reconciled and c.routedCommit == 0).
// Every matching coordinator in the batch has its corresponding route hint
// synced via syncSingleRoutedSlotIfUnchanged so subsequent sweeps exclude the
// generation in memory with zero SQL.
func (l *CheckoutLifecycle) anyRegisteredCoordinatorRoutesInCatalog(ctx context.Context, generationID int64) bool {
	if l == nil || generationID <= 0 {
		return false
	}
	cat := l.catalogHandle()
	if cat == nil {
		return false
	}
	type coordHintSnap struct {
		coordinator *CheckoutCoordinator
		checkoutID  string
		hintSeq     uint64
	}
	coordinators := l.registeredCoordinators()
	snaps := make([]coordHintSnap, 0, len(coordinators))
	checkoutIDs := make([]string, 0, len(coordinators))
	for _, c := range coordinators {
		if c == nil || c.checkoutID == "" {
			continue
		}
		c.mu.Lock()
		hintSeq := c.routedHintSeq
		c.mu.Unlock()
		snaps = append(snaps, coordHintSnap{
			coordinator: c,
			checkoutID:  c.checkoutID,
			hintSeq:     hintSeq,
		})
		checkoutIDs = append(checkoutIDs, c.checkoutID)
	}
	if len(checkoutIDs) == 0 {
		return false
	}
	routes, err := cat.GetCheckoutRoutes(ctx, checkoutIDs)
	if err != nil {
		return false
	}
	matched := false
	for _, s := range snaps {
		route, ok := routes[s.checkoutID]
		if !ok {
			continue
		}
		if route.CommitGenerationID == generationID {
			s.coordinator.syncSingleRoutedSlotIfUnchanged(s.hintSeq, false, generationID)
			matched = true
		}
		if route.DirtyGenerationID == generationID {
			s.coordinator.syncSingleRoutedSlotIfUnchanged(s.hintSeq, true, generationID)
			matched = true
		}
	}
	return matched
}
