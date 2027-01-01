// Package reach precomputes per-depth incoming-reachability sets on
// every impact-seed node so blast-radius queries (AnalyzeImpact,
// explain_change_impact, simulate_chain step-impact, prompt
// SafeToChange / PreCommit, diff_context) answer in O(seeds × reach)
// map lookups instead of a live BFS.
//
// Both the indexer and analysis consume this package. The live walk and
// reach records share the same admission policy and traversal.
package reach

import (
	"cmp"
	"context"
	"crypto/rand"
	"encoding/hex"
	"math"
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/zzet/gortex/internal/graph"
	"github.com/zzet/gortex/internal/progress"
)

// Reachability index keys. Each value is a []string of node IDs that
// can reach the carrier node via incoming edges within the named
// number of hops. Tiers are per-depth (not cumulative) so they map
// 1:1 onto AnalyzeImpact's ByDepth tiers.
//
// Parallel `*_conf` and `*_label` keys carry the representative
// in-edge's Confidence and ConfidenceLabel for each ID, indexed by
// position. They turn the fast path into a pure lookup — no
// GetInEdges calls at query time — so a precomputed AnalyzeImpact
// stays sub-ms even on graphs with high fan-in.
//
// Eager records are stored on Node.Meta. A process epoch deliberately rejects
// records persisted by a prior daemon process: graph topology may have changed
// while the restart-local numeric build counter reused the same value.
const (
	MetaReachD1      = "reach_d1"
	MetaReachD2      = "reach_d2"
	MetaReachD3      = "reach_d3"
	MetaReachD1Conf  = "reach_d1_conf"
	MetaReachD2Conf  = "reach_d2_conf"
	MetaReachD3Conf  = "reach_d3_conf"
	MetaReachD1Label = "reach_d1_label"
	MetaReachD2Label = "reach_d2_label"
	MetaReachD3Label = "reach_d3_label"
	// MetaReachComplete is the publication marker for a reach record.
	// A matching generation is not sufficient on its own: older code
	// stamped MetaReachBuild before it finished writing the tier keys, so
	// a concurrent lookup could observe a matching stamp with empty tiers
	// and return a false-safe zero-impact result. New records are assembled
	// on a copy of the node and published only after this marker is set.
	MetaReachComplete = "reach_complete"
	// MetaReachEpoch identifies the daemon process that published a record.
	// The numeric build counter restarts with each process; without a separate
	// epoch, a warm database can make a new build generation collide with an
	// old persisted record and temporarily expose stale or empty tiers.
	MetaReachEpoch = "reach_epoch"
	// MetaReachTruncated marks a complete-but-bounded record. Its tiers are
	// valid lower-bound evidence, but callers must not interpret their end as
	// proof that no more dependents exist.
	MetaReachTruncated = "reach_truncated"
	// Signature-only owners don't carry edge scores and never form a frontier.
	MetaReachInferredD1     = "reach_inferred_d1"
	MetaReachInferredD2     = "reach_inferred_d2"
	MetaReachInferredD3     = "reach_inferred_d3"
	MetaReachAmbiguousOwner = "reach_ambiguous_owner"
	// Retire the unbounded list when replacing or clearing warm records.
	obsoleteOwnersKey = "reach_unverified_owners"

	// MetaReachBuild is a monotonic build-generation counter stamped
	// on every node the indexer touched in the most recent reach pass.
	// Consumers require both a counter match and MetaReachComplete before
	// trusting the precomputed sets. The Meta value is a uint64.
	MetaReachBuild = "reach_build"

	// reachPublishBatchSize bounds the temporary copy-on-write node set
	// retained by eager builds and clears. A few thousand rows keeps SQLite
	// transaction amortisation while avoiding a full-graph duplicate of every
	// Node and Meta map at peak.
	reachPublishBatchSize = 256

	// Lazy impact lookup is an interactive safety gate. A pathological hub
	// must return a conservative lower bound promptly, not hold the resolver
	// mutex for minutes while expanding an unbounded breadth-first frontier.
	maxLookupEdges      = 5_000
	maxBatchLookupEdges = 50_000
	lookupTimeout       = 3 * time.Second
	lockPoll            = 2 * time.Millisecond
)

var inferredKeys = [...]string{MetaReachInferredD1, MetaReachInferredD2, MetaReachInferredD3}

var reachMetaKeys = [...]string{
	MetaReachD1, MetaReachD2, MetaReachD3,
	MetaReachD1Conf, MetaReachD2Conf, MetaReachD3Conf,
	MetaReachD1Label, MetaReachD2Label, MetaReachD3Label,
	MetaReachBuild, MetaReachComplete, MetaReachEpoch, MetaReachTruncated,
	MetaReachInferredD1, MetaReachInferredD2, MetaReachInferredD3, MetaReachAmbiguousOwner, obsoleteOwnersKey,
}

// IsImpactBinding reports which implementation bindings neither count as
// structural changes nor serve as intermediate dependents.
func IsImpactBinding(k graph.NodeKind) bool { return graph.IsBindingKind(k) }

// TierNode reports whether a node reached through an edge of kind via belongs
// in an impact tier. File and import nodes are wiring and are walked through
// without being listed, with one exception: a file reached by a `calls` edge
// is a module-level caller (code at the top of a script or module), so it is
// listed like any calling function. AnalyzeImpact applies the same rule.
func TierNode(kind graph.NodeKind, via graph.EdgeKind) bool {
	return !IsImpactBinding(kind) && kind != graph.KindImport &&
		(kind != graph.KindFile || via == graph.EdgeCalls)
}

// ReachableEdge admits every symbol use and wiring such as imports. Both
// live and indexed walks reject ownership and value movement before a row
// takes a candidate slot, claims a representative, or extends the frontier.
func ReachableEdge(k graph.EdgeKind) bool {
	return k != graph.EdgeDefines && k != graph.EdgeMemberOf && k != graph.EdgeParamOf && !graph.IsDataflowKind(k)
}

// ImpactSeedKind returns true for node kinds that are sensible impact
// seeds — the symbols a developer actually changes. Files, imports,
// parameters, and similar wiring kinds carry no useful blast radius,
// so we skip them to keep the index lean.
func ImpactSeedKind(k graph.NodeKind) bool {
	switch k {
	case graph.KindFunction, graph.KindMethod,
		graph.KindType, graph.KindInterface,
		graph.KindField, graph.KindEnumMember,
		graph.KindConstant, graph.KindVariable:
		return true
	}
	return false
}

// Stats reports the work BuildIndex did.
type Stats struct {
	NodesIndexed int    // nodes that received reach_d* entries
	EntriesD1    int    // total reach_d1 IDs across all indexed nodes
	EntriesD2    int    // total reach_d2 IDs
	EntriesD3    int    // total reach_d3 IDs
	Build        uint64 // generation the build read the graph at
}

// buildCounter is the process-wide source of reach generations: every
// invalidation, of the whole graph or of some repositories, takes its next
// value, so a generation never repeats within a process. reachProcessEpoch
// prevents a counter value reused by a restarted process from matching a
// record persisted by the previous process.
var (
	buildCounter      uint64
	reachProcessEpoch = newReachProcessEpoch()
)

func newReachProcessEpoch() string {
	var token [16]byte
	if _, err := rand.Read(token[:]); err == nil {
		return hex.EncodeToString(token[:])
	}
	// crypto/rand failure is exceptional. A nanosecond process-start token still
	// keeps the safety marker independent from the restart-local build counter.
	return strconv.FormatInt(time.Now().UnixNano(), 36)
}

// topologyGate is the writer-preferring reader/writer state of one scope: the
// whole graph, or one repository prefix.
type topologyGate struct {
	readers        int
	writers        int
	writersWaiting int
}

// topologyState serialises impact readers and eager reach maintenance with
// watcher topology transactions, per repository. It is separate from
// Store.ResolveMutex: watcher indexing calls resolver methods that acquire
// ResolveMutex internally, so holding that non-reentrant mutex around the
// whole patch would deadlock. Readers always acquire a gate before
// ResolveMutex; a watcher holds the writer side while its nested resolver
// calls take ResolveMutex.
//
// A scope is nil for the whole graph, or a sorted list of repository
// prefixes. One mutex guards every gate, so a mutation takes all of its gates
// in one step and gates need no lock order among themselves. Waiters sleep on
// wake, which is allocated only while callers are waiting and cleared on
// broadcast or when its last waiter leaves. In particular, an idle state must
// not retain a channel owned by a caller's synctest bubble.
//
// The state is process-global, like buildCounter. Repository gates are created
// on first use and dropped once idle, so the map holds only work in flight.
// Production multi-repo indexers share one Store; tests that reuse a prefix
// across stores only over-serialise.
type topologyState struct {
	mu               sync.Mutex
	wake             chan struct{}
	wakeWaitersCount int // Waiters of wake only; broadcast generations retire independently.
	all              topologyGate
	repos            map[string]*topologyGate
	// Readers, writers and waiting writers of repository scopes, so that
	// whole-graph admission need not scan repos.
	repoReaders, repoWriters, repoWritersWaiting int

	// allBuild is the generation of the last whole-graph invalidation, and
	// repoBuild the generation of each repository invalidated since.
	allBuild  uint64
	repoBuild map[string]uint64

	coupling repoCoupling
	// parked holds the repositories whose last mutation gave its gates back
	// before its relations were caught up (ParkRepoTopology).
	parked map[parkedRepo]graph.Store
	// writers names each mutation that holds or waits for gates, for
	// Topology; it does not take part in admission.
	writers map[*topologyWriter]struct{}
}

var topology = &topologyState{
	repos:     make(map[string]*topologyGate),
	repoBuild: make(map[string]uint64),
}

// readable reports whether a reader of scope may enter: no writer holds or
// awaits any gate the reader needs. t.mu is held.
func (t *topologyState) readable(scope []string) bool {
	if t.all.writers > 0 || t.all.writersWaiting > 0 {
		return false
	}
	if scope == nil {
		return t.repoWriters == 0 && t.repoWritersWaiting == 0
	}
	for _, prefix := range scope {
		if gate := t.repos[prefix]; gate != nil && (gate.writers > 0 || gate.writersWaiting > 0) {
			return false
		}
	}
	return true
}

// writable reports whether a writer of scope may enter. A repository writer
// also yields to a waiting whole-graph writer so the latter cannot starve.
// t.mu is held.
func (t *topologyState) writable(scope []string) bool {
	if t.all.writers > 0 || t.all.readers > 0 {
		return false
	}
	if scope == nil {
		return t.repoReaders == 0 && t.repoWriters == 0
	}
	if t.all.writersWaiting > 0 {
		return false
	}
	for _, prefix := range scope {
		if gate := t.repos[prefix]; gate != nil && (gate.writers > 0 || gate.readers > 0) {
			return false
		}
	}
	return true
}

// add moves every gate of scope by the given deltas. t.mu is held.
func (t *topologyState) add(scope []string, readers, writers, waiting int) {
	if scope == nil {
		t.all.readers += readers
		t.all.writers += writers
		t.all.writersWaiting += waiting
		return
	}
	t.repoReaders += readers
	t.repoWriters += writers
	t.repoWritersWaiting += waiting
	for _, prefix := range scope {
		gate := t.repos[prefix]
		if gate == nil {
			gate = &topologyGate{}
			t.repos[prefix] = gate
		}
		gate.readers += readers
		gate.writers += writers
		gate.writersWaiting += waiting
		if *gate == (topologyGate{}) {
			delete(t.repos, prefix)
		}
	}
}

// wait sleeps until a holder leaves and reports false when ctx ends first.
// t.mu is held on entry and on return.
func (t *topologyState) wait(ctx context.Context) bool {
	if t.wake == nil {
		t.wake = make(chan struct{})
	}
	wake := t.wake
	t.wakeWaitersCount++
	t.mu.Unlock()
	defer func() {
		t.mu.Lock()
		if t.wake == wake {
			t.wakeWaitersCount--
			if t.wakeWaitersCount == 0 {
				t.wake = nil
			}
		}
	}()
	select {
	case <-wake:
		return true
	case <-ctx.Done():
		return false
	}
}

// wakeWaiters lets every waiter re-check its admission. t.mu is held. A
// replacement is created by the next actual waiter, never by the releaser.
func (t *topologyState) wakeWaiters() {
	if t.wake != nil {
		close(t.wake)
		t.wake = nil
		t.wakeWaitersCount = 0
	}
}

// retire moves the reach generation of scope past every value issued so far.
// t.mu is held.
func (t *topologyState) retire(scope []string) {
	build := atomic.AddUint64(&buildCounter, 1)
	if scope == nil {
		t.allBuild = build
		clear(t.repoBuild)
		return
	}
	for _, prefix := range scope {
		t.repoBuild[prefix] = build
	}
}

// frontierMark is what a lookup notes about g's frontier reads before it
// reads: whether one is queued or running, and the build of the whole graph.
//
// Until a frontier read lands, the mutation behind it may have joined any
// repository to its own without that repository's records being retired. So
// no published record is served while a read is pending, and a lookup that
// overlapped a pending read of its store checks the whole graph's build
// instead of its own repository's: a mutation of a repository joined to the
// seed's, but not yet known to be, retires only its own.
//
// A frontier read sees only the joins that still exist when it runs. A
// mutation that finished during a lookup, with no read of its store pending,
// has its frontier read at once; a join it made is either still there when
// that read lands, which retires it, or was undone by a later mutation of the
// same repository, which finished while the read was pending, or by a
// mutation of the seed's repository, which retired that repository itself.
// So a lookup that overlapped no pending read needs its repository's
// generation, and the whole graph's build only if some mutation queued its
// frontier behind a pending read meanwhile (learnBehind moved). A read dropped
// by a reset stays pending until it lands and retires every record.
type frontierMark struct {
	pending bool
	behind  uint64
	build   uint64
}

func markFrontierReads(g graph.Store) frontierMark {
	t := topology
	t.mu.Lock()
	defer t.mu.Unlock()
	return frontierMark{pending: t.coupling.frontierPending(g), behind: t.coupling.learnBehind, build: atomic.LoadUint64(&buildCounter)}
}

// crossed reports whether a mutation may have changed what a lookup that took
// m read, unseen by the seed's repository generation.
func (m frontierMark) crossed(g graph.Store) bool {
	t := topology
	t.mu.Lock()
	pending, behind := t.coupling.frontierPending(g), t.coupling.learnBehind
	t.mu.Unlock()
	if !m.pending && !pending && behind == m.behind {
		return false
	}
	return atomic.LoadUint64(&buildCounter) != m.build
}

// Lookup crossing counters, for Topology: walks retried because a mutation
// crossed them, walks returned truncated after a second crossing or a cached
// read that a mutation crossed, and the crossings seen only by the whole
// graph's build beside a pending frontier read.
var lookupRetried, lookupTruncated, lookupCrossedBesideFrontierRead atomic.Uint64

// AwaitFrontierReads waits until no frontier read of the repository coupling
// is queued or running, and reports false when ctx ends first. Tests use it to
// observe what a patch's background read leaves, and to drain the reader
// before the store it reads goes away.
func AwaitFrontierReads(ctx context.Context) bool {
	for {
		topology.mu.Lock()
		busy := topology.coupling.learnBusy
		topology.mu.Unlock()
		if !busy {
			return true
		}
		select {
		case <-ctx.Done():
			return false
		case <-time.After(time.Millisecond):
		}
	}
}

// retireWhole is retire for the whole graph, taking t.mu.
func retireWhole() {
	topology.mu.Lock()
	defer topology.mu.Unlock()
	topology.retire(nil)
}

// generation is the build a current record of a seed in scope carries. A seed
// no repository owns follows every invalidation.
func generation(scope []string) uint64 {
	if scope == nil {
		return atomic.LoadUint64(&buildCounter)
	}
	t := topology
	t.mu.Lock()
	defer t.mu.Unlock()
	build := t.allBuild
	for _, prefix := range scope {
		build = max(build, t.repoBuild[prefix])
	}
	return build
}

// beginTopologyRead waits until no writer holds or awaits a gate of scope, or
// until ctx ends.
func beginTopologyRead(ctx context.Context, scope []string) (func(), bool) {
	t := topology
	t.mu.Lock()
	for !t.readable(scope) {
		if !t.wait(ctx) {
			t.mu.Unlock()
			return nil, false
		}
	}
	t.add(scope, 1, 0, 0)
	t.mu.Unlock()
	return func() {
		t.mu.Lock()
		t.add(scope, -1, 0, 0)
		if t.all.writersWaiting > 0 || t.repoWritersWaiting > 0 {
			t.wakeWaiters()
		}
		t.mu.Unlock()
	}, true
}

func lockContext(ctx context.Context, mu *sync.Mutex) bool {
	for !mu.TryLock() {
		select {
		case <-ctx.Done():
			return false
		case <-time.After(lockPoll):
		}
	}
	return true
}

// detachedNodeReader is a store whose reads stay consistent without its
// ResolveMutex, so a lookup does not wait behind a resolver or enrichment pass
// that holds it.
type detachedNodeReader interface {
	NodeReadsDetached() bool
}

func nodeReadsDetached(g graph.Store) bool {
	detached, ok := g.(detachedNodeReader)
	return ok && detached.NodeReadsDetached()
}

// lockResolve takes g's ResolveMutex for a read, unless g's reads are detached
// from it. A record write always takes the mutex: it rewrites whole node rows
// that a pass holding the mutex may be rewriting too.
func lockResolve(ctx context.Context, g graph.Store) (unlock func(), ok bool) {
	observer := coordinationWaitObserver(ctx)
	if nodeReadsDetached(g) {
		if observer != nil {
			observer(CoordinationWait{Phase: "resolve_mutex_wait", Acquired: true})
		}
		return func() {}, true
	}
	var started time.Time
	if observer != nil {
		started = time.Now()
	}
	mu := g.ResolveMutex()
	waitCtx, cancel := coordinationWaitContext(ctx, 0)
	ok = lockContext(waitCtx, mu)
	cancel()
	if observer != nil {
		observer(CoordinationWait{Phase: "resolve_mutex_wait", Duration: time.Since(started), Attempted: true, Acquired: ok})
	}
	if !ok {
		return nil, false
	}
	return mu.Unlock, true
}

// viewGenerationPinned is implemented by a store handle bound to one payload
// view generation. A handle that does not report one reads and writes the base
// corpus.
type viewGenerationPinned interface {
	ViewGeneration() int64
}

// layerStore is a store whose writes stay in a layer of its own over a base it
// only reads. LayerOverFixedBase says no row of that base can change meanwhile.
type layerStore interface {
	LayerOverFixedBase() bool
}

// readsLiveBase reports whether g is a layer over rows a base mutation may be
// replacing. A pass over it must not overlap one, or it could read a file that
// is evicted but not written again yet.
func readsLiveBase(g graph.Store) bool {
	layer, ok := g.(layerStore)
	return ok && !layer.LayerOverFixedBase()
}

// WritesBaseTopology reports whether writes through g can change what the
// reach index describes.
//
// Records are built over the base corpus and stamped on its nodes, and every
// consumer reads them through the base store itself: a routed view answers
// about a checkout the base index never saw, so its reader is sent to a live
// walk instead. A handle pinned to a derived payload generation therefore
// writes rows no record covers and no reach reader visits, and a pass over it
// needs neither side of the gate — its own reads are generation-scoped, so it
// observes nothing a base mutation can tear either.
//
// A layerStore writes only its own layer, which is no base row either. Whether
// it still has to keep base mutations out depends on what it reads
// (readsLiveBase).
//
// Any other store that reports no generation is treated as the base corpus.
// Taking the gate for a mutation that did not need it costs concurrency;
// skipping it for one that did costs correctness.
func WritesBaseTopology(g graph.Store) bool {
	if g == nil {
		return false
	}
	if _, layer := g.(layerStore); layer {
		return false
	}
	pinned, ok := g.(viewGenerationPinned)
	return !ok || pinned.ViewGeneration() == 0
}

// BeginTopologyMutation prevents reach lookups/builds from observing a
// watcher's parse-then-swap and resolver work half-applied. It holds the whole
// graph: use BeginRepoTopologyMutation when the mutation belongs to one
// repository. The returned function must be called exactly once; changed=true
// invalidates every cached generation, and the repository coupling, before
// waiting readers are released. A separate gate is required because the
// mutation body itself invokes resolver methods that acquire the store's
// non-reentrant ResolveMutex.
//
// A mutation that cannot reach the base corpus invalidates nothing. It takes
// nothing either, except over a live base (readsLiveBase): that one holds the
// whole graph as a reader, so base mutations wait for it and it for them. The
// gates are process-global, so a generation-pinned build that held them would
// serialise every unrelated store and pass in the daemon behind a pass whose
// duration is its payload's, not the corpus's.
func BeginTopologyMutation(g graph.Store) func(changed bool) {
	finish, _ := BeginTopologyMutationContext(context.Background(), g)
	return finish
}

// BeginTopologyMutationContext also lets a caller leave before admission
// without registering a writer that might run after its request ends.
func BeginTopologyMutationContext(ctx context.Context, g graph.Store) (func(changed bool), error) {
	if readsLiveBase(g) {
		release, ok := beginTopologyRead(ctx, nil)
		if !ok {
			return nil, ctx.Err()
		}
		return func(bool) { release() }, nil
	}
	if !WritesBaseTopology(g) {
		return func(bool) {}, ctx.Err()
	}
	finish, err := beginTopologyWriteContext(ctx, g, "")
	if err != nil {
		return nil, err
	}
	return func(changed bool) { finish(changed, nil) }, nil
}

// BeginRepoTopologyMutation is BeginTopologyMutation for a mutation of the
// rows of repository prefix. It waits only for the readers and writers of the
// repositories coupled with prefix. The whole graph is held instead for an
// empty prefix, and while the store's coupling is unknown; the first mutation
// that needs it starts reading it in the background.
//
// The returned function must be called exactly once. frontier lists the files
// the mutation may have added or rebound edges in or at the nodes of. With
// changed=true, the records of every repository coupled with prefix are
// invalidated, and the couplings those edges make are read in the background;
// the repositories they join are invalidated once that read lands. A nil
// frontier says edges anywhere may have moved: every record is invalidated and
// the coupling forgotten.
func BeginRepoTopologyMutation(g graph.Store, prefix string) func(changed bool, frontier []string) {
	finish, _ := BeginRepoTopologyMutationContext(context.Background(), g, prefix)
	return finish
}

// BeginRepoTopologyMutationContext returns ctx.Err() when ctx ends before admission.
func BeginRepoTopologyMutationContext(ctx context.Context, g graph.Store, prefix string) (func(changed bool, frontier []string), error) {
	if readsLiveBase(g) {
		finish, err := BeginTopologyMutationContext(ctx, g)
		if err != nil {
			return nil, err
		}
		return func(changed bool, _ []string) { finish(changed) }, nil
	}
	if !WritesBaseTopology(g) {
		return func(bool, []string) {}, ctx.Err()
	}
	if prefix != "" {
		ensureRepoCoupling(g)
	}
	return beginTopologyWriteContext(ctx, g, prefix)
}

func beginTopologyWriteContext(ctx context.Context, g graph.Store, prefix string) (func(changed bool, frontier []string), error) {
	t := topology
	t.mu.Lock()
	scope, epoch := t.writeScope(g, prefix)
	writer := t.noteWriter(prefix, scope)
	t.add(scope, 0, 0, 1)
	for !t.writable(scope) {
		if !t.wait(ctx) {
			break
		}
		if epoch != t.coupling.epoch {
			// The coupling the scope came from was retired while this writer
			// waited.
			t.add(scope, 0, 0, -1)
			scope, epoch = t.writeScope(g, prefix)
			writer.wholeGraph = scope == nil
			t.add(scope, 0, 0, 1)
		}
	}
	if err := ctx.Err(); err != nil {
		t.add(scope, 0, 0, -1)
		delete(t.writers, writer)
		t.wakeWaiters()
		t.mu.Unlock()
		return nil, err
	}
	t.add(scope, 0, 1, -1)
	writer.admit()
	t.mu.Unlock()

	var once sync.Once
	return func(changed bool, frontier []string) {
		once.Do(func() {
			t.mu.Lock()
			if changed {
				c := &t.coupling
				// What the mutation held and what its repository is coupled
				// with; the whole graph when it held the whole graph, the
				// coupling is not known, or an edge moved outside of these
				// repositories: one that was bound inside another repository
				// joins none, so the read of the frontier would not tell. The
				// couplings the frontier made are read after the mutation
				// returns, and what they join is retired when that read lands.
				var retired []string
				if prefix == "" || frontier == nil {
					// Edges anywhere may have moved.
					c.forget(g)
				} else {
					if scope != nil && c.known(g) {
						if own := mergeScopes(c.component(prefix), scope); filesIn(own, frontier) {
							retired = own
						}
					}
					t.learnRepoCoupling(g, prefix, frontier)
				}
				t.retire(retired)
			}
			t.add(scope, 0, -1, 0)
			delete(t.writers, writer)
			t.wakeWaiters()
			t.mu.Unlock()
		})
	}, nil
}

// writeScope is the gate set a mutation of prefix holds: the repositories
// coupled with it, or the whole graph (nil) for an empty prefix or while the
// coupling of g is not known. The epoch tells a waiting writer when to ask
// again. t.mu is held.
//
// A coupling that a pending frontier read has yet to learn is not held: the
// only readers of a repository's gates are lookups, which serve no published
// record meanwhile and check the whole graph's build after a live walk.
func (t *topologyState) writeScope(g graph.Store, prefix string) ([]string, uint64) {
	c := &t.coupling
	if prefix == "" || !c.known(g) {
		return nil, c.epoch
	}
	return c.component(prefix), c.epoch
}

// mergeScopes is the sorted union of two sorted scopes. It never aliases a.
func mergeScopes(a, b []string) []string {
	out := make([]string, 0, len(a)+len(b))
	i, j := 0, 0
	for i < len(a) || j < len(b) {
		switch {
		case j == len(b) || (i < len(a) && a[i] < b[j]):
			out = append(out, a[i])
			i++
		case i == len(a) || b[j] < a[i]:
			out = append(out, b[j])
			j++
		default:
			out = append(out, a[i])
			i, j = i+1, j+1
		}
	}
	return out
}

// filesIn reports whether every file lies in one of the repositories. A file's
// repository cannot be cut out of its path, since a name may contain a slash.
func filesIn(repos, files []string) bool {
	for _, file := range files {
		if !slices.ContainsFunc(repos, func(repo string) bool {
			rest, ok := strings.CutPrefix(file, repo)
			return ok && strings.HasPrefix(rest, "/")
		}) {
			return false
		}
	}
	return true
}

// repoCoupling groups the repositories of one store whose reach records can
// cross: an edge joins them, directly or through a node no repository owns. A
// mutation of one member can change the records of every member of its group.
//
// It is read from the store in the background once per epoch, grows with what
// each repository mutation learns from its frontier, and is forgotten by any
// mutation that may have moved edges anywhere. After a failed read, the first
// mutation past retryAt reads it again. Only one store is tracked; a mutation
// of another store holds the whole graph until it is read again.
//
// Frontiers are read in the background too, after their mutations return, by
// one worker that reads the frontiers queued meanwhile in batches of at most
// frontierReadBatchFiles files. When such a read fails, the rest of the coupling
// stays, and its files are read again once the delay has passed. While every
// repository of the store is coupled with every other, no frontier is read: a
// new edge could not join any more.
type repoCoupling struct {
	store graph.Store
	epoch uint64
	// resets counts the resets of the coupling. Unlike epoch, it does not move
	// when a component grows, so a frontier read can tell a coupling that was
	// forgotten while it ran from one that grew.
	resets  uint64
	ready   bool
	seeding bool
	// stopRead cancels the store read in flight; a reset calls it, since that
	// read would be dropped when it lands.
	stopRead context.CancelFunc
	// missed says a read of the store failed and none succeeded since; failures
	// counts the failed reads since a frontier read last landed with nothing left
	// unread, and retryAt is when a mutation may start the next read.
	missed   bool
	failures int
	retryAt  time.Time
	// pending holds what mutations learned while the read was in flight.
	pending [][2]string
	// parent leads each repository of the store to the root of its group, which
	// leads to itself.
	parent map[string]string
	// learnFiles are the frontier files queued for reading, oldest first, and
	// learnRepos the repositories whose mutations queued them, for Topology;
	// a reset drops both. learnInflight counts the files the read in flight
	// covers and inflightStore names the store it reads; they outlive a reset
	// until the read lands, so its store counts it as pending. learnBusy says
	// the worker runs.
	learnFiles    []string
	learnRepos    []string
	learnInflight int
	inflightStore graph.Store
	learnBusy     bool
	// unread are the frontier files whose read failed, sorted. The joins made at
	// them are not known, so until they have been read every repository counts as
	// coupled with every other (known). reread says that the worker is to read
	// them again. A reset drops both.
	unread []string
	reread bool
	// learnBehind counts the frontiers queued while a read of their store was
	// already pending; it never resets.
	learnBehind uint64
	// lastRead is the last read of the whole store, or a later read of one
	// mutation's frontier that missed or was repeated, for Topology.
	lastRead couplingRead
}

// couplingReadBudget bounds the first read of a frontier's coupling. A read that
// repeats one that failed may take couplingStoreReadBudget instead: with the same
// bound it could fail every time.
const couplingReadBudget = 2 * time.Second

// couplingStoreReadBudget bounds a read of the whole store's coupling. That
// read visits every edge: on a store of two million, about three seconds, and
// over thirty while its pages are not in memory yet, as after a start. Nothing
// waits for it, and it holds no snapshot longer than one page of edges takes.
// Tests shorten it.
var couplingStoreReadBudget = 2 * time.Minute

// After a failed read, no mutation starts another before couplingRetryDelay
// has passed. The delay doubles with each further failure, up to
// couplingRetryDelayMax. It is guarded by topologyState.mu; tests change it.
var couplingRetryDelay = 5 * time.Second

const couplingRetryDelayMax = 5 * time.Minute

// repoCouplingSource reports the distinct repository pairs the store's edges
// join: all of them, with each repository of the store paired with itself as
// well, or those at the nodes of some files.
type repoCouplingSource interface {
	RepoCouplingPairs(ctx context.Context) ([][2]string, error)
	RepoCouplingPairsForFiles(ctx context.Context, files []string) ([][2]string, error)
}

func (c *repoCoupling) find(prefix string) string {
	for {
		parent, ok := c.parent[prefix]
		if !ok || parent == prefix {
			return prefix
		}
		prefix = parent
	}
}

// add makes prefix a known repository of the store, coupled with none so far.
func (c *repoCoupling) add(prefix string) {
	if _, known := c.parent[prefix]; known {
		return
	}
	if c.parent == nil {
		c.parent = make(map[string]string)
	}
	c.parent[prefix] = prefix
}

func (c *repoCoupling) union(a, b string) {
	c.add(a)
	c.add(b)
	ra, rb := c.find(a), c.find(b)
	if ra == rb {
		return
	}
	c.parent[ra] = rb
	// Queued writers must recompute their gate set when components grow.
	c.epoch++
}

// complete reports whether the coupling was read and joins every repository of
// the store with every other and with the nodes that no repository owns.
func (c *repoCoupling) complete() bool {
	if !c.ready {
		return false
	}
	root := c.find("")
	for member := range c.parent {
		if c.find(member) != root {
			return false
		}
	}
	return true
}

// component lists prefix and every repository coupled with it, sorted.
func (c *repoCoupling) component(prefix string) []string {
	root := c.find(prefix)
	scope := []string{prefix}
	for member := range c.parent {
		if member != prefix && c.find(member) == root {
			scope = append(scope, member)
		}
	}
	sort.Strings(scope)
	return scope
}

// reset starts a new epoch for g with nothing known. A store whose read failed
// stays missed, and keeps its retry delay, until a read succeeds.
func (c *repoCoupling) reset(g graph.Store) {
	if c.stopRead != nil {
		c.stopRead()
		c.stopRead = nil
	}
	if c.store != g {
		c.missed, c.failures, c.retryAt, c.lastRead = false, 0, time.Time{}, couplingRead{}
	}
	c.store, c.epoch, c.resets = g, c.epoch+1, c.resets+1
	c.ready, c.seeding, c.pending, c.parent = false, false, nil, nil
	c.learnFiles, c.learnRepos = nil, nil
	c.unread, c.reread = nil, false
}

// frontierPending reports whether a frontier read of g is queued or running.
func (c *repoCoupling) frontierPending(g graph.Store) bool {
	return (c.store == g && len(c.learnFiles) > 0) || (c.inflightStore == g && c.learnInflight > 0)
}

// takeFrontierBatch removes the oldest queued files, up to
// frontierReadBatchFiles distinct ones, and returns them distinct. Later
// copies of a file stay queued.
func (c *repoCoupling) takeFrontierBatch() []string {
	seen := make(map[string]struct{}, frontierReadBatchFiles)
	batch := make([]string, 0, min(len(c.learnFiles), frontierReadBatchFiles))
	taken := 0
	for _, file := range c.learnFiles {
		if _, dup := seen[file]; !dup {
			if len(batch) == frontierReadBatchFiles {
				break
			}
			seen[file] = struct{}{}
			batch = append(batch, file)
		}
		taken++
	}
	c.learnFiles = slices.Clone(c.learnFiles[taken:])
	return batch
}

// forget drops what is known about g's coupling.
func (c *repoCoupling) forget(g graph.Store) {
	if c.store == g {
		c.reset(g)
	}
}

// known reports whether what a repository of g is coupled with is known: the
// coupling was read, and no frontier is left whose read failed. As long as it is
// not, every repository counts as coupled with every other. That is the careful
// side: mutations wait for each other and retire every record, which is more
// work than needed, but no join is missed.
func (c *repoCoupling) known(g graph.Store) bool {
	return c.ready && c.store == g && len(c.unread) == 0
}

// miss drops the current store's coupling after a failed read of the store and
// delays the next one.
func (c *repoCoupling) miss() {
	c.reset(c.store)
	c.missed = true
	c.delayRead()
}

// delayRead counts a failed read and sets when the next one may start.
func (c *repoCoupling) delayRead() {
	delay := couplingRetryDelay
	for i := 0; i < c.failures && delay < couplingRetryDelayMax; i++ {
		delay *= 2
	}
	c.failures++
	c.retryAt = time.Now().Add(min(delay, couplingRetryDelayMax))
}

// ensureRepoCoupling starts reading g's coupling in the background, once per
// epoch and not before a failed read's retry delay has passed. When only the
// read of a frontier failed, it has that frontier read again instead. Nothing
// waits for the read, and only a mutation that needs the coupling starts one.
func ensureRepoCoupling(g graph.Store) {
	source, ok := g.(repoCouplingSource)
	if !ok {
		return
	}
	t := topology
	t.mu.Lock()
	defer t.mu.Unlock()
	c := &t.coupling
	if c.store != g {
		if len(c.learnFiles) > 0 {
			// Frontiers of the other store, queued but never read: the joins
			// they covered were never learned.
			t.retire(nil)
		}
		c.reset(g)
	}
	if c.seeding || time.Now().Before(c.retryAt) {
		return
	}
	if c.ready {
		if len(c.unread) > 0 {
			c.reread = true
			t.startFrontierReads()
		}
		return
	}
	c.seeding = true
	ctx, cancel := context.WithTimeout(context.Background(), couplingStoreReadBudget)
	c.stopRead = cancel
	go readRepoCoupling(ctx, cancel, g, source, c.resets)
}

// readRepoCoupling reads g's coupling for the reset it started in. It takes no
// gate, so its snapshots can miss edges of a mutation that runs beside it; such
// a mutation learns its own couplings into pending, which the read adds on
// landing.
func readRepoCoupling(ctx context.Context, cancel context.CancelFunc, g graph.Store, source repoCouplingSource, resets uint64) {
	defer cancel()
	started := time.Now()
	pairs, err := source.RepoCouplingPairs(ctx)
	t := topology
	t.mu.Lock()
	defer t.mu.Unlock()
	c := &t.coupling
	if c.store != g {
		return
	}
	if c.resets != resets {
		c.lastRead = endCouplingRead(couplingScopeStore, started, nil, true)
		return
	}
	c.lastRead = endCouplingRead(couplingScopeStore, started, err, false)
	if err != nil {
		c.miss()
		return
	}
	for _, pair := range append(pairs, c.pending...) {
		c.union(pair[0], pair[1])
	}
	c.ready, c.seeding, c.missed, c.pending, c.stopRead = true, false, false, nil, nil
}

// frontierReadBatchFiles bounds the files one frontier read covers, so a
// burst of large frontiers is read in several queries, each within
// couplingReadBudget, rather than in one that may run past it.
const frontierReadBatchFiles = 64

// learnRepoCoupling queues frontier, the files a finished mutation of prefix
// bound edges at, for a background read of the couplings those edges make to
// g's coupling, while it is known or being read, and can still grow. t.mu is
// held.
func (t *topologyState) learnRepoCoupling(g graph.Store, prefix string, frontier []string) {
	c := &t.coupling
	if _, ok := g.(repoCouplingSource); !ok || c.store != g || (!c.ready && !c.seeding) {
		return
	}
	// A repository that had no node when the coupling was read gets its first
	// ones in a mutation of its own. An edge that another mutation bound to them
	// meanwhile is at this one's files too, so it is read with them.
	c.add(prefix)
	if len(frontier) == 0 || c.complete() {
		return
	}
	if c.frontierPending(g) {
		c.learnBehind++
	}
	c.learnFiles = append(c.learnFiles, frontier...)
	c.learnRepos = mergeScopes(c.learnRepos, []string{prefix})
	t.startFrontierReads()
}

// startFrontierReads starts the worker that reads frontiers unless it runs.
// t.mu is held.
func (t *topologyState) startFrontierReads() {
	if !t.coupling.learnBusy {
		t.coupling.learnBusy = true
		go t.readRepoCouplingFrontiers()
	}
}

// readRepoCouplingFrontiers reads the queued frontiers until none is left,
// those to be read again first. The repositories a read joins are retired once
// it lands: the mutations that bound the edges retired only what they knew to be
// coupled when they finished. Every record is retired when that cannot be known:
// the read was dropped because the coupling was reset while it ran, or it
// failed. A failed read leaves its files in unread and the rest of the coupling
// as it is, since reading the whole store again would cost far more than reading
// these files again.
func (t *topologyState) readRepoCouplingFrontiers() {
	t.mu.Lock()
	defer t.mu.Unlock()
	c := &t.coupling
	for c.reread || len(c.learnFiles) > 0 {
		g, resets, reread := c.store, c.resets, c.reread
		var batch []string
		budget := couplingReadBudget
		if reread {
			batch = c.unread[:min(len(c.unread), frontierReadBatchFiles)]
			budget = couplingStoreReadBudget
		} else {
			batch = c.takeFrontierBatch()
		}
		c.learnInflight, c.inflightStore = len(batch), g
		source := g.(repoCouplingSource)
		t.mu.Unlock()
		started := time.Now()
		ctx, cancel := context.WithTimeout(context.Background(), budget)
		pairs, err := source.RepoCouplingPairsForFiles(ctx, batch)
		cancel()
		t.mu.Lock()

		switch {
		case c.store != g || c.resets != resets:
			// Forgotten meanwhile: the next read sees these edges, but what
			// they joined was never retired.
			t.retire(nil)
		case err != nil:
			c.lastRead = endCouplingRead(couplingScopeFrontier, started, err, false)
			if !reread {
				c.unread = mergeScopes(c.unread, slices.Sorted(slices.Values(batch)))
			}
			c.reread = false
			c.delayRead()
			// Waiting writers must ask again: they need the whole graph now.
			c.epoch++
			t.retire(nil)
		case c.seeding:
			c.pending = append(c.pending, pairs...)
		default:
			if reread {
				c.lastRead = endCouplingRead(couplingScopeFrontier, started, nil, false)
				c.unread = c.unread[len(batch):]
				c.reread = len(c.unread) > 0
			}
			if len(c.unread) == 0 {
				c.failures = 0
			}
			epoch := c.epoch
			for _, pair := range pairs {
				c.union(pair[0], pair[1])
			}
			if c.epoch != epoch {
				var joined []string
				for _, pair := range pairs {
					joined = mergeScopes(joined, c.component(pair[0]))
				}
				t.retire(joined)
			}
		}
		// Retired above: the read no longer counts as pending.
		c.learnInflight, c.inflightStore = 0, nil
		if len(c.learnFiles) == 0 {
			c.learnRepos = nil
		}
		// Waiting writers recheck a coupling that grew or was forgotten.
		t.wakeWaiters()
	}
	c.learnBusy = false
}

// BuildIndex precomputes per-depth incoming reachability sets for
// every impact-seed node in g and stores them under Node.Meta as
// []string slices keyed reach_d1 / reach_d2 / reach_d3. Tiers are
// per-depth (a node appears in at most one tier per seed). The build
// generation is stamped under MetaReachBuild so consumers can detect
// stale entries after partial rebuilds.
//
// Cost: O(N · E_avg) where E_avg is the average reach-3 fan-in
// (typically <200 nodes per seed on real call graphs). Empirically
// completes in well under a second on 50k-node graphs. Run after all
// graph-shaping passes settle (resolver, semantic enrichment, cross-
// repo edges, gRPC stub resolution).
//
// Safe to call repeatedly: existing reach_d* entries are overwritten.
// Each record carries its repository's generation as of the build, which
// the build does not advance: the records of an unchanged graph are as
// current as their rebuild, and advancing it would make every concurrent
// lookup recompute.
func BuildIndex(g graph.Store) *Stats {
	return BuildIndexCtx(context.Background(), g)
}

// BuildIndexCtx is BuildIndex with intra-stage progress reporting.
// Pulls a progress.Reporter from ctx (no-op when none is attached) and
// emits per-seed progress every reachProgressEvery seeds — the pass
// otherwise looks hung from the outside, since "reach" is one of the
// longest stages on monorepo-scale graphs (~200 s on k8s with 150 k
// impact seeds). Pure operator-visibility instrumentation: the per-
// report call is cheap (no I/O when the reporter is the default no-op).
func BuildIndexCtx(ctx context.Context, g graph.Store) *Stats {
	if g == nil {
		return &Stats{}
	}
	reporter := progress.FromContext(ctx)
	releaseTopology, ok := beginTopologyRead(ctx, nil)
	if !ok {
		return &Stats{}
	}
	unlock, ok := lockResolve(ctx, g)
	if !ok {
		releaseTopology()
		return &Stats{}
	}
	build := atomic.LoadUint64(&buildCounter)
	unlock()
	releaseTopology()
	stats := &Stats{Build: build}

	// Reachability only needs identity and kind during the graph-wide seed
	// scan. On SQLite, AllNodes decodes every node's opaque metadata — including
	// prior reach payloads — and retains those blobs for the whole build. Use the
	// metadata-free projection and fetch a full node only for each bounded
	// publication batch below.
	nodes := graph.AllNodesLight(g)
	// Sort by ID so the deterministic iteration order produces stable
	// reach slices — important for snapshot determinism and for tests
	// that compare reach payloads across runs.
	sort.Slice(nodes, func(i, j int) bool { return nodes[i].ID < nodes[j].ID })

	// Pre-count impact seeds so the progress denominator is real, not
	// the total node count (the loop skips ~80% of nodes — files,
	// imports, params, vars, …).
	var seedTotal int
	for _, n := range nodes {
		if n != nil && ImpactSeedKind(n.Kind) {
			seedTotal++
		}
	}
	reporter.Report("reachability index", 0, seedTotal)

	const reachProgressEvery = 1000
	seedsDone := 0
	// Persist complete copy-on-write records in bounded batches. Traversal is
	// deliberately outside topology/resolve locks: a full eager build can take
	// minutes, and holding either lock for that duration starves synchronous
	// edits. Each short publication reacquires both locks and checks the build
	// generation; a topology mutation makes the pending batch stale and aborts
	// the build rather than publishing a mixed snapshot.
	type pendingRecord struct {
		id     string
		tiers  [3]tier
		status Status
	}
	batchCap := min(seedTotal, reachPublishBatchSize)
	pending := make([]pendingRecord, 0, batchCap)
	mu := g.ResolveMutex()
	publish := func() bool {
		if len(pending) == 0 {
			return true
		}
		release, acquired := beginTopologyRead(ctx, nil)
		if !acquired {
			return false
		}
		if !lockContext(ctx, mu) {
			release()
			return false
		}
		if build != atomic.LoadUint64(&buildCounter) {
			mu.Unlock()
			release()
			return false
		}
		stamped := make([]*graph.Node, 0, len(pending))
		for _, record := range pending {
			n := g.GetNode(record.id)
			if n == nil || !ImpactSeedKind(n.Kind) {
				continue
			}
			published := cloneNodeWithMeta(n)
			writeRecord(published.Meta, generation(nodeScope(n)), record.tiers, record.status)
			stamped = append(stamped, published)
		}
		if len(stamped) > 0 {
			g.AddBatch(stamped, nil)
		}
		mu.Unlock()
		release()
		pending = pending[:0]
		return true
	}
	for _, n := range nodes {
		if n == nil || !ImpactSeedKind(n.Kind) {
			continue
		}
		if ctx.Err() != nil || build != atomic.LoadUint64(&buildCounter) {
			break
		}
		tiers, status := compute(ctx, g, n.ID)
		pending = append(pending, pendingRecord{id: n.ID, tiers: tiers, status: status})
		if len(pending) == reachPublishBatchSize && !publish() {
			break
		}
		stats.NodesIndexed++
		stats.EntriesD1 += len(tiers[0].IDs)
		stats.EntriesD2 += len(tiers[1].IDs)
		stats.EntriesD3 += len(tiers[2].IDs)

		seedsDone++
		if seedsDone%reachProgressEvery == 0 {
			reporter.Report("reachability index", seedsDone, seedTotal)
		}
	}
	// Flush the final partial batch. AddBatch with no edges only upserts the
	// nodes; a stale generation or cancelled context deliberately drops it.
	_ = publish()
	reporter.Report("reachability index", seedsDone, seedTotal)
	return stats
}

// tier holds the per-depth precomputed payload: a parallel triple of
// (ID, edge-confidence, edge-confidence-label) so the fast path can
// hydrate an ImpactEntry without a single GetInEdges call at query
// time. Sorted by ID for stable snapshot output and test parity.
type tier struct {
	IDs    []string
	Conf   []float64
	Labels []string
}

// setOrDeleteStrings keeps Meta lean — empty tiers are removed rather
// than stored as []string{} so cold-start gob payloads stay small and
// downstream code can rely on "key absent" == "no callers at this tier".
func setOrDeleteStrings(m map[string]any, key string, value []string) {
	if len(value) == 0 {
		delete(m, key)
		return
	}
	m[key] = value
}

// setOrDeleteFloats mirrors setOrDeleteStrings for the parallel
// confidence arrays.
func setOrDeleteFloats(m map[string]any, key string, value []float64) {
	if len(value) == 0 {
		delete(m, key)
		return
	}
	m[key] = value
}

// cloneNodeWithMeta makes a copy-on-write carrier for a reach record.
// Node.Meta is otherwise a regular Go map: editing the canonical map in
// place while Lookup reads it is both a data race and a partial-publication
// hazard. Values are shallow-copied because reach only replaces its own
// immutable slices and never mutates metadata owned by another subsystem.
func cloneNodeWithMeta(n *graph.Node) *graph.Node {
	clone := *n
	clone.Meta = make(map[string]any, len(n.Meta)+11)
	for key, value := range n.Meta {
		clone.Meta[key] = value
	}
	return &clone
}

// writeRecord writes every tier onto a private metadata map and sets the
// completeness marker last. The containing node must not be published to the
// Store until this function returns.
func writeRecord(meta map[string]any, build uint64, tiers [3]tier, status Status) {
	delete(meta, MetaReachComplete)
	delete(meta, obsoleteOwnersKey)
	setOrDeleteStrings(meta, MetaReachD1, tiers[0].IDs)
	setOrDeleteStrings(meta, MetaReachD2, tiers[1].IDs)
	setOrDeleteStrings(meta, MetaReachD3, tiers[2].IDs)
	setOrDeleteFloats(meta, MetaReachD1Conf, tiers[0].Conf)
	setOrDeleteFloats(meta, MetaReachD2Conf, tiers[1].Conf)
	setOrDeleteFloats(meta, MetaReachD3Conf, tiers[2].Conf)
	setOrDeleteStrings(meta, MetaReachD1Label, tiers[0].Labels)
	setOrDeleteStrings(meta, MetaReachD2Label, tiers[1].Labels)
	setOrDeleteStrings(meta, MetaReachD3Label, tiers[2].Labels)
	// A node with no callers deliberately has no tier keys. These two
	// fields distinguish that valid empty record from an interrupted write.
	meta[MetaReachBuild] = build
	meta[MetaReachEpoch] = reachProcessEpoch
	meta[MetaReachTruncated] = status.Truncated
	for i, key := range inferredKeys {
		setOrDeleteStrings(meta, key, status.Inferred[i])
	}
	if status.AmbiguousOwner {
		meta[MetaReachAmbiguousOwner] = true
	} else {
		delete(meta, MetaReachAmbiguousOwner)
	}
	meta[MetaReachComplete] = true
}

// compute builds the parallel arrays only for publication, outside the
// topology lock. Lazy lookups return the admitted entries directly.
func compute(ctx context.Context, g graph.Reader, seedID string) ([3]tier, Status) {
	entries, status := computeEntries(ctx, g, []string{seedID})
	var result [3]tier
	for i, rows := range entries {
		if len(rows) == 0 {
			continue
		}
		t := &result[i]
		t.IDs = make([]string, len(rows))
		t.Conf = make([]float64, len(rows))
		t.Labels = make([]string, len(rows))
		for j, row := range rows {
			t.IDs[j], t.Conf[j], t.Labels[j] = row.ID, row.Conf, row.Label
		}
	}
	return result, status
}

func computeEntries(ctx context.Context, g graph.Reader, seedIDs []string) ([3][]Entry, Status) {
	var result [3][]Entry
	status := walkImpact(ctx, g, seedIDs, walkLimits{lookup: true}, func(depth int, rows []Entry) bool {
		slices.SortFunc(rows, func(a, b Entry) int { return cmp.Compare(a.ID, b.ID) })
		result[depth-1] = rows
		return true
	})
	return result, status
}

// ClearIndex removes reach_d* and reach_build entries from every node
// and bumps the build counter so any cached lookups dated to a prior
// generation are invalidated. Use when the graph topology has shifted
// so far that a full rebuild is cheaper than incremental invalidation.
func ClearIndex(g graph.Store) {
	if g == nil {
		return
	}
	releaseTopology, _ := beginTopologyRead(context.Background(), nil)
	defer releaseTopology()
	mu := g.ResolveMutex()
	mu.Lock()
	defer mu.Unlock()
	retireWhole()
	cleared := make([]*graph.Node, 0, reachPublishBatchSize)
	for _, n := range g.AllNodes() {
		if n == nil || !hasReachMeta(n.Meta) {
			continue
		}
		clone := cloneNodeWithMeta(n)
		for _, k := range reachMetaKeys {
			delete(clone.Meta, k)
		}
		cleared = append(cleared, clone)
		if len(cleared) == reachPublishBatchSize {
			g.AddBatch(cleared, nil)
			cleared = cleared[:0]
		}
	}
	if len(cleared) > 0 {
		g.AddBatch(cleared, nil)
	}
}

func hasReachMeta(meta map[string]any) bool {
	for _, key := range reachMetaKeys {
		if _, ok := meta[key]; ok {
			return true
		}
	}
	return false
}

// Entry is one precomputed reach record: a node ID and the
// representative in-edge's confidence + confidence-label so the
// AnalyzeImpact fast path can hydrate an ImpactEntry with zero
// GetInEdges calls.
type Entry struct {
	ID    string
	Conf  float64
	Label string
}

// Lookup returns the per-depth reach for seedID. A current, complete eager
// record is read in sub-millisecond. On a miss it performs one bounded,
// cancellable BFS and returns that lower-bound-aware result without writing to
// the graph. Read-only lazy traversal is intentional: publishing from an
// interactive safety check can wait behind SQLite writers after the request
// deadline and starve edits. Only exact results count as hits.
//
// The eager BuildIndex pass is no longer part of cold indexing because its
// monorepo breakeven is poor. It remains available for explicit prebuilding;
// normal impact calls pay only for their requested seed and never recurse over
// every symbol in the repository.
func Lookup(g graph.Store, seedID string) (d1, d2, d3 []Entry, hit bool) {
	d1, d2, d3, hit, status := LookupContext(context.Background(), g, seedID)
	// This tier-only API cannot describe a cut or terminal evidence.
	return d1, d2, d3, hit && !status.Incomplete()
}

// LookupCached reads an already-published record without triggering BFS. A miss
// says nothing about how far the seed reaches. The status has the same meaning
// as in LookupContext.
func LookupCached(g graph.Store, seedID string) (d1, d2, d3 []Entry, hit bool, status Status) {
	if g == nil {
		return nil, nil, nil, false, Status{}
	}
	ctx, cancel := context.WithTimeout(context.Background(), lookupTimeout)
	defer cancel()
	scope := seedScope(ctx, g, seedID)
	releaseTopology, ok := beginTopologyRead(ctx, scope)
	if !ok {
		return nil, nil, nil, false, Status{Truncated: true}
	}
	unlock, ok := lockResolve(ctx, g)
	if !ok {
		releaseTopology()
		return nil, nil, nil, false, Status{Truncated: true}
	}
	build := generation(scope)
	mark := markFrontierReads(g)
	parked := topologyParked(g, scope)
	n := g.GetNode(seedID)
	if n != nil && ImpactSeedKind(n.Kind) && !mark.pending {
		d1, d2, d3, status, hit = readCached(n, build)
	}
	status.Pending = parked
	stable := build == generation(scope)
	if stable && mark.crossed(g) {
		stable = false
		lookupCrossedBesideFrontierRead.Add(1)
	}
	unlock()
	releaseTopology()
	if !stable {
		lookupTruncated.Add(1)
		return nil, nil, nil, false, Status{Truncated: true}
	}
	return d1, d2, d3, hit, status
}

type contextNodeGetter interface {
	GetNodeContext(context.Context, string) (*graph.Node, error)
}

func getNodeContext(ctx context.Context, g graph.Reader, id string) (*graph.Node, error) {
	if getter, ok := g.(contextNodeGetter); ok {
		return getter.GetNodeContext(ctx, id)
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	return g.GetNode(id), nil
}

// LookupContext returns observed reach and its completeness status. A hit
// with incomplete evidence is useful and must not trigger a live retry.
func LookupContext(parent context.Context, g graph.Store, seedID string) (d1, d2, d3 []Entry, hit bool, status Status) {
	return LookupBatchContext(parent, g, []string{seedID})
}

// LookupBatchContext answers all seeds under one lookup deadline. A complete
// set of current records avoids traversal; otherwise walk one shared frontier.
func LookupBatchContext(parent context.Context, g graph.Store, seedIDs []string) (d1, d2, d3 []Entry, hit bool, status Status) {
	return lookupContext(parent, g, seedIDs, nil)
}

// LookupSelectedContext coordinates with the store's topology while walking
// a request reader that masks its edges. The selected reader checks visibility
// under the traversal deadline; a base reach record cannot answer this query.
func LookupSelectedContext(parent context.Context, g graph.Store, seedIDs []string, selected graph.Reader) (d1, d2, d3 []Entry, hit bool, status Status) {
	if selected == nil {
		return nil, nil, nil, false, Status{Truncated: true}
	}
	return lookupContext(parent, g, seedIDs, selected)
}

func lookupContext(parent context.Context, g graph.Store, seedIDs []string, selected graph.Reader) (d1, d2, d3 []Entry, hit bool, status Status) {
	if g == nil || len(seedIDs) == 0 {
		return nil, nil, nil, false, Status{}
	}
	if parent == nil {
		parent = context.Background()
	}
	ctx, cancel := context.WithTimeout(parent, lookupTimeout)
	defer cancel()

	reader := selected
	if reader == nil {
		reader = g
	}
	scope := seedsScope(ctx, reader, seedIDs)
	// One repo's save need not erase the other repos' callers. On stores
	// with detached reads, leave the last quarter for one lower-bound walk
	// beside the writer. Non-detached readers must wait for the whole scope.
	if len(scope) > 1 && nodeReadsDetached(g) {
		deadline, _ := ctx.Deadline()
		latest := deadline.Add(-time.Until(deadline) / 4)
		if prior, ok := ctx.Value(coordinationDeadlineKey{}).(time.Time); !ok || latest.Before(prior) {
			ctx = WithCoordinationDeadline(ctx, latest)
		}
	}
	// Beside a mutation the reads of a detached store are still consistent rows,
	// only possibly fewer of them.
	var walkHeld func() bool
	indexed := true
	if _, bounded := ctx.Value(coordinationDeadlineKey{}).(time.Time); bounded && nodeReadsDetached(g) {
		walkHeld = func() bool {
			d1, d2, d3, hit, indexed, status = lookupBesideMutation(ctx, reader, seedIDs)
			return !indexed || len(d1)+len(d2)+len(d3)+status.InferredCount() > 0
		}
	}
	for retried := false; ; retried = true {
		releaseTopology, parked, ok := beginSettledRead(ctx, g, scope, walkHeld)
		if !ok {
			// A seed no record covers is a plain miss, as with the gate free.
			status.Truncated, status.MutationRunning, status.Pending = indexed, true, parked
			return d1, d2, d3, hit, status
		}
		unlock, ok := lockResolve(ctx, g)
		if !ok {
			releaseTopology()
			return nil, nil, nil, false, Status{Truncated: true, Pending: parked}
		}
		currentBuild := generation(scope)
		mark := markFrontierReads(g)
		// Published records describe unfiltered adjacency, and a pending
		// frontier read can still invalidate them.
		useCache := selected == nil && !mark.pending
		if len(seedIDs) == 1 {
			n, err := getNodeContext(ctx, reader, seedIDs[0])
			if err != nil || n == nil || !ImpactSeedKind(n.Kind) {
				unlock()
				releaseTopology()
				return nil, nil, nil, err != nil, Status{Truncated: err != nil, Pending: parked}
			}
			if useCache {
				if d1, d2, d3, cachedStatus, cached := readCached(n, currentBuild); cached && currentBuild == generation(scope) && !mark.crossed(g) {
					unlock()
					releaseTopology()
					cachedStatus.Pending = parked
					return d1, d2, d3, true, cachedStatus
				}
			}
		} else if useCache {
			records, err := cachedBatch(ctx, reader, seedIDs)
			if err != nil {
				unlock()
				releaseTopology()
				return nil, nil, nil, false, Status{Truncated: true, Pending: parked}
			}
			if records != nil && currentBuild == generation(scope) && !mark.crossed(g) {
				unlock()
				releaseTopology()
				tiers, status := mergeRecords(seedIDs, records)
				status.Pending = parked
				return tiers[0], tiers[1], tiers[2], true, status
			}
		}
		unlock()
		releaseTopology()

		// The expensive portion is optimistic and lock-free with respect to
		// indexing. Lazy lookups are deliberately read-only: publishing the
		// result through graph.Store.AddNode turns an interactive safety check
		// into an uncancellable SQLite write. Under concurrent indexing that
		// write can wait on the store write mutex long after ctx expires while
		// also retaining topology/resolve coordination, starving the daemon.
		//
		// BuildIndexCtx is the sole persistent reach-cache writer. A lazy miss
		// returns its bounded lower-bound evidence directly. A traversal that a
		// topology change crossed is retried once; a second crossing returns
		// what it read marked truncated, rather than chasing a repository that
		// keeps changing until the deadline.
		tiers, status := computeEntries(ctx, reader, seedIDs)
		status.Pending = parked
		if ctx.Err() != nil {
			status.Truncated = true
			return tiers[0], tiers[1], tiers[2], true, status
		}
		crossed := currentBuild != generation(scope)
		if !crossed && mark.crossed(g) {
			crossed = true
			lookupCrossedBesideFrontierRead.Add(1)
		}
		if crossed {
			if !retried {
				lookupRetried.Add(1)
				continue
			}
			lookupTruncated.Add(1)
			status.Truncated = true
			if topologyParked(g, scope) {
				status.Pending = true
				MarkParkedRead(ctx)
			}
		}
		return tiers[0], tiers[1], tiers[2], true, status
	}
}

// lookupBesideMutation is lookupContext's walk without the gate. The generation
// moves only when a mutation ends, so it cannot tell that one replaced rows
// under the walk: the caller marks every such answer MutationRunning. indexed
// is false for a seed of a kind that has no reach record.
func lookupBesideMutation(ctx context.Context, reader graph.Reader, seedIDs []string) (d1, d2, d3 []Entry, hit, indexed bool, status Status) {
	if len(seedIDs) == 1 {
		n, err := getNodeContext(ctx, reader, seedIDs[0])
		if err != nil || n == nil {
			return nil, nil, nil, false, true, Status{}
		}
		if !ImpactSeedKind(n.Kind) {
			return nil, nil, nil, false, false, Status{}
		}
	}
	tiers, status := computeEntries(ctx, reader, seedIDs)
	return tiers[0], tiers[1], tiers[2], true, true, status
}

type cachedRecord struct {
	tiers  [3][]Entry
	status Status
}

// A batch spanning repositories can contain several valid build stamps.
// Validate each record against its own repository under the shared gates.
// Eager indexing is optional. On a partial hit, recompute the whole batch
// so one visited set handles overlap between cached and uncached seeds.
func cachedBatch(ctx context.Context, reader graph.Reader, seedIDs []string) ([]cachedRecord, error) {
	nodes, err := graph.GetNodesByIDsContext(ctx, reader, seedIDs)
	if err != nil {
		return nil, err
	}
	// Match walkImpact's sorted frontier: a shared caller's representative
	// edge must not change with input order or cache warmth.
	if !slices.IsSorted(seedIDs) {
		seedIDs = slices.Clone(seedIDs)
		slices.Sort(seedIDs)
	}
	var records []cachedRecord
	for _, id := range seedIDs {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		n := nodes[id]
		if n == nil || !ImpactSeedKind(n.Kind) {
			return nil, nil
		}
		d1, d2, d3, status, ok := readCached(n, generation(nodeScope(n)))
		if !ok {
			return nil, nil
		}
		if records == nil {
			records = make([]cachedRecord, 0, len(seedIDs))
		}
		records = append(records, cachedRecord{[3][]Entry{d1, d2, d3}, status})
	}
	return records, nil
}

// Merge by depth, not seed: a shorter path always wins. Within a depth a
// name-only entry gives way to a stronger one for the same caller, as in
// the walk's outranks rule. Seeds and ordinary dependencies at any depth
// take precedence over terminal signature evidence.
func mergeRecords(seedIDs []string, records []cachedRecord) ([3][]Entry, Status) {
	seen := make(map[string]bool, len(seedIDs))
	for _, id := range seedIDs {
		seen[id] = true
	}
	var tiers [3][]Entry
	var status Status
	for i := range records {
		status.Truncated = status.Truncated || records[i].status.Truncated
		status.AmbiguousOwner = status.AmbiguousOwner || records[i].status.AmbiguousOwner
	}
	for depth := range tiers {
		at := make(map[string]int)
		for i := range records {
			for _, entry := range records[i].tiers[depth] {
				if idx, listed := at[entry.ID]; listed {
					if NameOnly(tiers[depth][idx].Conf, tiers[depth][idx].Label) && !NameOnly(entry.Conf, entry.Label) {
						tiers[depth][idx] = entry
					}
					continue
				}
				if !seen[entry.ID] {
					seen[entry.ID] = true
					at[entry.ID] = len(tiers[depth])
					tiers[depth] = append(tiers[depth], entry)
				}
			}
		}
		slices.SortFunc(tiers[depth], func(a, b Entry) int { return cmp.Compare(a.ID, b.ID) })
	}
	for depth := range status.Inferred {
		for i := range records {
			for _, id := range records[i].status.Inferred[depth] {
				if !seen[id] {
					seen[id] = true
					status.Inferred[depth] = append(status.Inferred[depth], id)
				}
			}
		}
		slices.Sort(status.Inferred[depth])
	}
	return tiers, status
}

// seedScope is seedsScope for one seed.
func seedScope(ctx context.Context, g graph.Reader, seedID string) []string {
	return seedsScope(ctx, g, []string{seedID})
}

// nodeScope is the scope whose generation a record on n follows.
func nodeScope(n *graph.Node) []string {
	if n == nil || n.RepoPrefix == "" {
		return nil
	}
	return []string{n.RepoPrefix}
}

// readCached reads the stamped reach tiers off n.Meta when the stamp
// matches currentBuild and the record carries a completion marker.
// Returns ok=false when either marker is missing (never built, legacy,
// or interrupted), stale (graph has changed since), or has the wrong
// Go type.
func readCached(n *graph.Node, currentBuild uint64) (d1, d2, d3 []Entry, status Status, ok bool) {
	stamped, valid := safeUint64(n.Meta[MetaReachBuild])
	epoch, _ := n.Meta[MetaReachEpoch].(string)
	complete, _ := n.Meta[MetaReachComplete].(bool)
	if !valid || stamped != currentBuild || epoch == "" || epoch != reachProcessEpoch || !complete {
		return nil, nil, nil, Status{}, false
	}
	if raw, present := n.Meta[MetaReachTruncated]; present {
		if status.Truncated, valid = raw.(bool); !valid {
			return nil, nil, nil, Status{}, false
		}
	}
	if raw, present := n.Meta[MetaReachAmbiguousOwner]; present {
		if status.AmbiguousOwner, valid = raw.(bool); !valid {
			return nil, nil, nil, Status{}, false
		}
	}
	for i, key := range inferredKeys {
		if raw, present := n.Meta[key]; present {
			ids, _, ok := safeStringSlice(raw)
			if !ok || len(ids) == 0 || len(ids) > MaxImpactEntriesPerTier {
				return nil, nil, nil, Status{}, false
			}
			status.Inferred[i] = ids
		}
	}
	if d1, valid = readTier(n.Meta, MetaReachD1, MetaReachD1Conf, MetaReachD1Label); !valid {
		return nil, nil, nil, Status{}, false
	}
	if d2, valid = readTier(n.Meta, MetaReachD2, MetaReachD2Conf, MetaReachD2Label); !valid {
		return nil, nil, nil, Status{}, false
	}
	if d3, valid = readTier(n.Meta, MetaReachD3, MetaReachD3Conf, MetaReachD3Label); !valid {
		return nil, nil, nil, Status{}, false
	}
	seen := make(map[string]bool, len(d1)+len(d2)+len(d3)+status.InferredCount())
	for _, entries := range [][]Entry{d1, d2, d3} {
		for _, entry := range entries {
			if entry.ID == "" || entry.ID == n.ID || seen[entry.ID] {
				return nil, nil, nil, Status{}, false
			}
			seen[entry.ID] = true
		}
	}
	for _, ids := range status.Inferred {
		for i, id := range ids {
			if id == "" || id == n.ID || seen[id] || (i > 0 && id <= ids[i-1]) {
				return nil, nil, nil, Status{}, false
			}
			seen[id] = true
		}
	}
	return d1, d2, d3, status, true
}

func safeUint64(v any) (uint64, bool) {
	switch n := v.(type) {
	case uint64:
		return n, true
	case uint:
		return uint64(n), true
	case uint32:
		return uint64(n), true
	case int:
		if n >= 0 {
			return uint64(n), true
		}
	case int64:
		if n >= 0 {
			return uint64(n), true
		}
	case float64:
		// float64(math.MaxUint64) rounds up to 2^64, so the upper bound
		// must be strict or an out-of-range legacy JSON number can wrap.
		if n >= 0 && n < math.Exp2(64) && math.Trunc(n) == n {
			return uint64(n), true
		}
	}
	return 0, false
}

// InvalidateIndex advances the generation of every repository so every
// future Lookup recomputes against the new graph state. Call this whenever
// the graph mutates in a way that could change reach sets — at the
// end of every IndexCtx / IncrementalReindexPaths / global-pass run.
//
// The cached Meta entries on nodes that survived the mutation are
// not deleted; they're simply tagged with a stale build counter, so
// the next Lookup on each falls through to a fresh compute. This is
// strictly cheaper than walking all nodes to clear Meta — the
// invalidation is O(1) and only the seeds actually queried pay the
// recompute cost.
func InvalidateIndex() {
	retireWhole()
}

// readTier reconstructs an []Entry from the parallel arrays. Missing
// confidence / label keys (or shorter slices) zero-fill so older
// snapshots that lack the parallel data degrade gracefully — the
// caller still sees the ID set, just with zero confidence.
func readTier(meta map[string]any, idsKey, confKey, labelKey string) ([]Entry, bool) {
	ids, idsPresent, valid := safeStringSlice(meta[idsKey])
	_, confPresent := meta[confKey]
	_, labelsPresent := meta[labelKey]
	if !idsPresent {
		return nil, !confPresent && !labelsPresent
	}
	if !valid {
		return nil, false
	}
	conf, _, confValid := safeFloatSlice(meta[confKey])
	labels, _, labelsValid := safeStringSlice(meta[labelKey])
	if (confPresent && (!confValid || len(conf) != len(ids))) ||
		(labelsPresent && (!labelsValid || len(labels) != len(ids))) {
		return nil, false
	}
	out := make([]Entry, len(ids))
	for i, id := range ids {
		out[i].ID = id
		if i < len(conf) {
			out[i].Conf = conf[i]
		}
		if i < len(labels) {
			out[i].Label = labels[i]
		}
	}
	return out, true
}

func safeStringSlice(v any) ([]string, bool, bool) {
	if v == nil {
		return nil, false, true
	}
	switch values := v.(type) {
	case []string:
		return values, true, true
	case []any:
		out := make([]string, len(values))
		for i, value := range values {
			text, ok := value.(string)
			if !ok {
				return nil, true, false
			}
			out[i] = text
		}
		return out, true, true
	default:
		return nil, true, false
	}
}

func safeFloatSlice(v any) ([]float64, bool, bool) {
	if v == nil {
		return nil, false, true
	}
	switch values := v.(type) {
	case []float64:
		return values, true, true
	case []any:
		out := make([]float64, len(values))
		for i, value := range values {
			switch number := value.(type) {
			case float64:
				out[i] = number
			case int:
				out[i] = float64(number)
			case int64:
				out[i] = float64(number)
			case uint64:
				out[i] = float64(number)
			default:
				return nil, true, false
			}
		}
		return out, true, true
	default:
		return nil, true, false
	}
}

// BuildCounter returns the current generation tag. Tests use it to
// assert that a rebuild actually bumped the counter.
func BuildCounter() uint64 {
	return atomic.LoadUint64(&buildCounter)
}
