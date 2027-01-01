package indexer

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"sync"
	"sync/atomic"
	"time"
	"weak"

	"go.uber.org/zap"

	"github.com/zzet/gortex/internal/config"
	"github.com/zzet/gortex/internal/graph/store_sqlite"
	"github.com/zzet/gortex/internal/pathkey"
)

var errWatcherAbsent = errors.New("no watcher for repo")

// defaultWatcherPromoteConcurrency bounds how many per-repo watchers run
// background live-watcher promotion attempts concurrently after a fleet-wide
// fallback, preventing a retry herd without throttling initial Start.
const defaultWatcherPromoteConcurrency = 2

type multiWatchStatusEntry struct {
	watcher *Watcher
	failed  bool
	reason  string
}

type topologyDispatchEpoch struct {
	number        uint64
	owner         string
	watcher       *GitWatcher
	accepting     bool
	inFlight      int
	drained       chan struct{}
	drainedClosed bool
}

type topologyDispatchContextKey struct{}

type topologyDispatchToken struct {
	mw     *MultiWatcher
	epoch  *topologyDispatchEpoch
	active bool
}

// WorktreeChangeCallback receives a private dispatch context. Teardown reached
// synchronously from the callback must propagate this context so MultiWatcher
// can defer only that callback's exact lease without weakening ordinary Stop
// and RemoveRepo completion boundaries.
type WorktreeChangeCallback func(ctx context.Context, repoPrefix, rootPath string)

type admittedTopologyDispatch struct {
	mw       *MultiWatcher
	epoch    *topologyDispatchEpoch
	token    *topologyDispatchToken
	callback WorktreeChangeCallback
	prefix   string
	rootPath string
}

func (dispatch admittedTopologyDispatch) invoke() {
	ctx := context.WithValue(context.Background(), topologyDispatchContextKey{}, dispatch.token)
	defer dispatch.mw.releaseTopologyDispatch(dispatch.epoch, dispatch.token)
	dispatch.callback(ctx, dispatch.prefix, dispatch.rootPath)
}

type watcherForwarder struct {
	cancel chan struct{}
	done   chan struct{}
}

type watcherRetirement struct {
	prefix        string
	watcher       *Watcher
	gitWatcher    *GitWatcher
	forwarder     *watcherForwarder
	started       bool
	topologyDrain <-chan struct{}
	done          chan struct{}
	err           error
}

type pendingWatcherAdd struct {
	cfg config.WatchConfig
}

type watcherStopTarget struct {
	prefix  string
	watcher *Watcher
}

type multiWatcherStopPlan struct {
	topologyDrains []<-chan struct{}
	forwarders     []*watcherForwarder
	watchers       []watcherStopTarget
	gitWatchers    []*GitWatcher
	retirements    []*watcherRetirement
}

type topologyWatchFamily struct {
	commonDir string
	owner     string
	members   map[string]*GitWatcher
	nextEpoch uint64
	dispatch  *topologyDispatchEpoch
}

// MultiWatcher manages file watchers across multiple repositories.
type MultiWatcher struct {
	watchers    map[string]*Watcher    // repoPrefix → file watcher
	gitWatchers map[string]*GitWatcher // repoPrefix → .git ref watcher
	started     map[string]bool        // tracks which watchers have been started
	// startFailures records why a per-repo watcher never came up. A watcher
	// that failed to start has no degraded reason of its own — it has no
	// running state at all — so without this the repo is simply absent from
	// every health surface and the daemon reports it watched. This is the
	// only record that it is not.
	startFailures        map[string]string
	topologyFamilies     map[string]*topologyWatchFamily     // canonical common dir → family
	topologyFamilyByRepo map[string]string                   // repo prefix → canonical common dir
	topologyDispatches   map[*topologyDispatchEpoch]struct{} // accepting or draining epochs
	forwarders           map[string]*watcherForwarder        // repo prefix → joined event forwarder
	retiringWatchers     map[string]*watcherRetirement       // repo prefix → removal tombstone
	pendingWatcherAdds   map[string]*pendingWatcherAdd       // coalesced reentrant replacement intent
	multi                *MultiIndexer
	logger               *zap.Logger
	events               chan GraphChangeEvent
	done                 chan struct{}
	// stopCtx is canceled at StopContext entry, before any wait, so
	// whole-graph passes claimed by watcher callbacks abort instead of
	// holding the stop waits unbounded.
	stopCtx    context.Context
	stopCancel context.CancelFunc
	mu         sync.Mutex
	stopped    bool
	stopDone   chan struct{}
	stopErr    error

	// Immutable after construction; inherited by later AddRepo watchers.
	configManagedExcludes bool

	// symbolChangeCb is the OnSymbolChange callback registered by the
	// MCP server (or any other consumer). It's fanned out to every
	// per-repo Watcher and re-applied at AddRepo time so newly-tracked
	// repos pick it up without a second registration call. Guarded by
	// callbackMu so registration and per-repo apply don't race. The
	// topology callback is instead guarded by mu because it is captured
	// atomically with an ownership-epoch dispatch admission.
	callbackMu     sync.Mutex
	symbolChangeCb SymbolChangeCallback
	sourceEventCb  func(string)
	// degradedCb is fanned out to every per-repo Watcher (and re-applied at
	// AddRepo) so a watcher entering a degraded state — inotify / FD
	// exhaustion — pushes a single health notice through the daemon.
	// degradedNotifyMu serializes aggregate degraded/recovery pushes so a
	// stale recovery callback from one repo can never overwrite a newer
	// degradation from another repo.
	degradedCb       func(reason string)
	degradedNotifyMu sync.Mutex
	worktreeChangeCb WorktreeChangeCallback

	// Lock-free per-repo watch status snapshot for health and status probes.
	// watchStatusMu guards only watchStatusEntries and atomic publication of
	// watchStatusesSnap (never held across I/O, Start, Stop, or mw.mu wait).
	// Readers (RepoWatchStatuses) take zero locks.
	watchStatusMu      sync.Mutex
	watchStatusEntries map[string]multiWatchStatusEntry
	watchStatusesSnap  atomic.Pointer[map[string]RepoWatchStatus]

	// promoteSem limits concurrent background live-watcher promotion attempts
	// across repositories so a fleet-wide fallback does not retry as a herd.
	promoteSem chan struct{}

	// readingAhead is the read of the resolver inputs Start launches.
	readingAhead sync.WaitGroup

	// catchingUp is the pass CatchUpStartedWatchers launches.
	catchingUp sync.WaitGroup

	// onWatcherCreated is an optional test hook invoked in createWatcher before
	// Start runs. Nil in production.
	onWatcherCreated func(prefix string, w *Watcher)
}

// NewMultiWatcher creates a MultiWatcher that watches all configured repos.
// Each repo gets its own Watcher with repo-specific exclude patterns.
func NewMultiWatcher(
	mi *MultiIndexer,
	configs map[string]config.WatchConfig,
	logger *zap.Logger,
) (*MultiWatcher, error) {
	stopCtx, stopCancel := context.WithCancel(context.Background())
	if mi != nil {
		mi.setStopContext(stopCtx)
	}
	mw := &MultiWatcher{
		watchers:             make(map[string]*Watcher),
		gitWatchers:          make(map[string]*GitWatcher),
		started:              make(map[string]bool),
		startFailures:        make(map[string]string),
		topologyFamilies:     make(map[string]*topologyWatchFamily),
		topologyFamilyByRepo: make(map[string]string),
		topologyDispatches:   make(map[*topologyDispatchEpoch]struct{}),
		forwarders:           make(map[string]*watcherForwarder),
		retiringWatchers:     make(map[string]*watcherRetirement),
		pendingWatcherAdds:   make(map[string]*pendingWatcherAdd),
		multi:                mi,
		logger:               logger,
		events:               make(chan GraphChangeEvent, 128),
		done:                 make(chan struct{}),
		stopCtx:              stopCtx,
		stopCancel:           stopCancel,
		watchStatusEntries:   make(map[string]multiWatchStatusEntry),
		promoteSem:           make(chan struct{}, defaultWatcherPromoteConcurrency),
	}

	for prefix, cfg := range configs {
		if err := mw.createWatcher(prefix, cfg); err != nil {
			// Log warning and continue if a repo root is inaccessible.
			logger.Warn("failed to create watcher for repo",
				zap.String("prefix", prefix),
				zap.Error(err),
			)
			continue
		}
	}

	return mw, nil
}

// NewConfigManagedMultiWatcher opts the daemon's MultiIndexer into live
// ConfigManager exclusion policy for that MultiIndexer's lifetime. Stopping a
// watcher does not revert producer policy. NewMultiWatcher retains its existing
// caller-supplied exclusion semantics and does not enable this behavior.
func NewConfigManagedMultiWatcher(mi *MultiIndexer, configs map[string]config.WatchConfig, logger *zap.Logger) (*MultiWatcher, error) {
	if mi == nil || mi.configMgr == nil {
		return nil, fmt.Errorf("config-managed watcher requires a ConfigManager")
	}
	mw, err := NewMultiWatcher(mi, configs, logger)
	if err != nil {
		return nil, err
	}
	mw.configManagedExcludes = true
	for prefix, w := range mw.watchers {
		mw.configureManagedExcludes(prefix, w)
	}
	mi.configManagedExcludes.Store(true)
	return mw, nil
}

// configureManagedExcludes runs only before a watcher is published or started.
func (mw *MultiWatcher) configureManagedExcludes(prefix string, w *Watcher) {
	w.currentExcludePatterns = func() []string {
		return mw.multi.configMgr.EffectiveExclude(prefix)
	}
	w.currentIncludePatterns = func() []string {
		return mw.multi.configMgr.EffectiveInclude(prefix)
	}
	w.excludePolicyIncludes = w.config.Include
	w.excludePolicyPatterns = w.config.Exclude
	w.excludePolicyMatcher = w.excludes
}

// createWatcher creates a per-repo Watcher for the given prefix.
func (mw *MultiWatcher) createWatcher(prefix string, cfg config.WatchConfig) error {
	meta := mw.multi.GetMetadata(prefix)
	if meta == nil {
		return fmt.Errorf("repository not found: %s", prefix)
	}

	// Verify the repo root is accessible.
	if _, err := os.Stat(meta.RootPath); err != nil {
		return fmt.Errorf("repo root inaccessible: %s: %w", meta.RootPath, err)
	}

	idx := mw.multi.GetIndexer(prefix)
	if idx == nil {
		return fmt.Errorf("no indexer for repo: %s", prefix)
	}
	idx.attachRepositoryMutationCoordinator(mw.multi.repositoryMutationCoordinator(prefix))

	w, err := NewWatcher(idx, cfg, mw.logger.With(zap.String("repo", prefix)))
	if err != nil {
		return fmt.Errorf("creating watcher for %s: %w", prefix, err)
	}
	if mw.promoteSem != nil {
		w.nativePromoteSem = mw.promoteSem
	}
	w.setStatusChangeCallback(mw.refreshWatchStatuses)
	// Resolve the current callback at delivery time: replacements and future
	// watchers share registration without a stale fanout snapshot.
	w.OnSourceEvent(mw.notifySourceEvent)
	if mw.configManagedExcludes {
		mw.configureManagedExcludes(prefix, w)
	}
	// The watcher outlives an IndexRepo replacement. Its construction-time
	// Indexer remains the stable lane carrier; graph work selects the current
	// registry entry only after that lane admits it.
	w.currentIndexer = func() *Indexer {
		return mw.multi.GetIndexer(prefix)
	}
	w.batchReindex = func(paths []string) (*IndexResult, error) {
		return mw.multi.IncrementalReindexRepo(prefix, paths)
	}
	w.treeReindex = func(stop context.Context) (*IndexResult, error) {
		return mw.multi.reconcileRepo(prefix, nil, nil, stop)
	}
	w.discoverReindex = func(paths []string) (*IndexResult, error) {
		return mw.multi.incrementalDiscoverRepo(prefix, paths)
	}
	if mw.onWatcherCreated != nil {
		mw.onWatcherCreated(prefix, w)
	}

	mw.watchers[prefix] = w
	return nil
}

func (mw *MultiWatcher) configureGitWatcher(prefix string, gw *GitWatcher) {
	gw.currentIndexer = func() *Indexer {
		return mw.multi.GetIndexer(prefix)
	}
	var stop context.Context
	if w := mw.watchers[prefix]; w != nil {
		stop = w.stopCtx
	}
	gw.stop = stop
	gw.batchReindex = func(paths []string) (*IndexResult, error) {
		return mw.multi.reconcileRepo(prefix, paths, nil, stop)
	}
}

// dispatchWorktreeTopologyChange revalidates ownership after GitWatcher's
// debounce/refresh window. A callback already queued by a removed owner is
// therefore dropped instead of racing the newly promoted owner and delivering
// the same family event twice.
func (mw *MultiWatcher) beginTopologyDispatchEpochLocked(family *topologyWatchFamily, prefix string, gw *GitWatcher) *topologyDispatchEpoch {
	if family == nil || gw == nil || mw.stopped {
		return nil
	}
	family.nextEpoch++
	epoch := &topologyDispatchEpoch{
		number:    family.nextEpoch,
		owner:     prefix,
		watcher:   gw,
		accepting: true,
		drained:   make(chan struct{}),
	}
	family.dispatch = epoch
	if mw.topologyDispatches == nil {
		mw.topologyDispatches = make(map[*topologyDispatchEpoch]struct{})
	}
	mw.topologyDispatches[epoch] = struct{}{}
	gw.OnWorktreeChange(func(rootPath string) {
		mw.dispatchWorktreeTopologyChange(prefix, gw, epoch, rootPath)
	})
	return epoch
}

func (mw *MultiWatcher) finishTopologyDispatchEpochLocked(epoch *topologyDispatchEpoch) {
	if epoch == nil || epoch.drainedClosed {
		return
	}
	epoch.drainedClosed = true
	close(epoch.drained)
	delete(mw.topologyDispatches, epoch)
}

func (mw *MultiWatcher) invalidateTopologyDispatchEpochLocked(family *topologyWatchFamily) <-chan struct{} {
	if family == nil || family.dispatch == nil {
		return nil
	}
	epoch := family.dispatch
	family.dispatch = nil
	epoch.accepting = false
	if epoch.inFlight == 0 {
		mw.finishTopologyDispatchEpochLocked(epoch)
	}
	return epoch.drained
}

func (mw *MultiWatcher) admitWorktreeTopologyChange(prefix string, gw *GitWatcher, epoch *topologyDispatchEpoch, rootPath string) (admittedTopologyDispatch, bool) {
	mw.mu.Lock()
	defer mw.mu.Unlock()

	key, exists := mw.topologyFamilyByRepo[prefix]
	family := mw.topologyFamilies[key]
	current := !mw.stopped && exists && family != nil && family.owner == prefix &&
		family.members[prefix] == gw && family.dispatch == epoch && epoch != nil &&
		epoch.accepting && epoch.owner == prefix && epoch.watcher == gw
	callback := mw.worktreeChangeCb
	if !current || callback == nil {
		return admittedTopologyDispatch{}, false
	}
	token := &topologyDispatchToken{mw: mw, epoch: epoch, active: true}
	epoch.inFlight++
	return admittedTopologyDispatch{
		mw:       mw,
		epoch:    epoch,
		token:    token,
		callback: callback,
		prefix:   prefix,
		rootPath: rootPath,
	}, true
}

func (mw *MultiWatcher) releaseTopologyDispatch(epoch *topologyDispatchEpoch, token *topologyDispatchToken) {
	if epoch == nil {
		return
	}
	mw.mu.Lock()
	if token != nil {
		if !token.active {
			mw.mu.Unlock()
			return
		}
		token.active = false
	}
	if epoch.inFlight > 0 {
		epoch.inFlight--
	}
	if !epoch.accepting && epoch.inFlight == 0 {
		mw.finishTopologyDispatchEpochLocked(epoch)
	}
	mw.mu.Unlock()
}

// RetainTopologyDispatch transfers one exact admitted callback lease to
// asynchronous reconciliation. The returned release is idempotent and must be
// called after that reconciliation is run, rejected, or superseded.
func (mw *MultiWatcher) RetainTopologyDispatch(ctx context.Context) (context.Context, func()) {
	if ctx == nil {
		ctx = context.Background()
	}
	retainedContext := context.WithoutCancel(ctx)

	mw.mu.Lock()
	token := mw.activeTopologyDispatchTokenLocked(ctx)
	if token == nil {
		mw.mu.Unlock()
		return retainedContext, func() {}
	}
	retained := &topologyDispatchToken{mw: mw, epoch: token.epoch, active: true}
	retained.epoch.inFlight++
	mw.mu.Unlock()

	retainedContext = context.WithValue(retainedContext, topologyDispatchContextKey{}, retained)
	var once sync.Once
	return retainedContext, func() {
		once.Do(func() { mw.releaseTopologyDispatch(retained.epoch, retained) })
	}
}

func (mw *MultiWatcher) activeTopologyDispatchTokenLocked(ctx context.Context) *topologyDispatchToken {
	if ctx == nil {
		return nil
	}
	token, _ := ctx.Value(topologyDispatchContextKey{}).(*topologyDispatchToken)
	if token == nil || token.mw != mw || token.epoch == nil || !token.active {
		return nil
	}
	if _, exists := mw.topologyDispatches[token.epoch]; !exists {
		return nil
	}
	return token
}

func (mw *MultiWatcher) topologyDispatchDrainsLocked() []<-chan struct{} {
	drains := make([]<-chan struct{}, 0, len(mw.topologyDispatches))
	for epoch := range mw.topologyDispatches {
		drains = append(drains, epoch.drained)
	}
	return drains
}

func waitTopologyDispatchDrains(drains ...<-chan struct{}) {
	var seen map[<-chan struct{}]struct{}
	for _, drain := range drains {
		if drain == nil {
			continue
		}
		if seen == nil {
			seen = make(map[<-chan struct{}]struct{}, len(drains))
		}
		if _, exists := seen[drain]; exists {
			continue
		}
		seen[drain] = struct{}{}
		<-drain
	}
}

func (mw *MultiWatcher) dispatchWorktreeTopologyChange(prefix string, gw *GitWatcher, epoch *topologyDispatchEpoch, rootPath string) {
	dispatch, admitted := mw.admitWorktreeTopologyChange(prefix, gw, epoch, rootPath)
	if !admitted {
		return
	}
	// The lease remains active through the external callback. Removal and Stop
	// invalidate its epoch under mw.mu, then wait without mw.mu, so callbacks
	// can safely re-enter ordinary MultiWatcher methods without lock inversion.
	dispatch.invoke()
}

func canonicalGitCommonDir(path string) string {
	path = filepath.Clean(path)
	if resolved, err := filepath.EvalSymlinks(path); err == nil {
		path = filepath.Clean(resolved)
	}
	return path
}

// topologyFamilyKeyLocked returns the already-established spelling for a Git
// common directory. SamePathIdentity handles case-folding and filesystem
// identity at this cold add/remove boundary without weakening distinct paths
// on case-sensitive volumes.
func (mw *MultiWatcher) topologyFamilyKeyLocked(commonDir string) string {
	canonical := canonicalGitCommonDir(commonDir)
	for key := range mw.topologyFamilies {
		if pathkey.SamePathIdentity(key, canonical) {
			return key
		}
	}
	return canonical
}

func (mw *MultiWatcher) electTopologyOwnerLocked(family *topologyWatchFamily) {
	if family == nil || len(family.members) == 0 {
		return
	}
	if gw, exists := family.members[family.owner]; exists {
		if family.dispatch == nil {
			mw.beginTopologyDispatchEpochLocked(family, family.owner, gw)
			gw.setTopologyOwner(true)
		}
		return
	}
	prefixes := make([]string, 0, len(family.members))
	for prefix := range family.members {
		prefixes = append(prefixes, prefix)
	}
	sort.Strings(prefixes)
	family.owner = prefixes[0]
	gw := family.members[family.owner]
	mw.beginTopologyDispatchEpochLocked(family, family.owner, gw)
	gw.setTopologyOwner(true)
}

func (mw *MultiWatcher) registerTopologyWatcherLocked(prefix string, gw *GitWatcher) <-chan struct{} {
	if gw == nil || mw.stopped {
		return nil
	}
	commonDir := gw.commonDirectory()
	if commonDir == "" {
		return nil
	}
	var drain <-chan struct{}
	if prior, exists := mw.topologyFamilyByRepo[prefix]; exists {
		if family := mw.topologyFamilies[prior]; family != nil && family.members[prefix] == gw {
			return nil
		}
		drain = mw.unregisterTopologyWatcherLocked(prefix)
	}

	key := mw.topologyFamilyKeyLocked(commonDir)
	family := mw.topologyFamilies[key]
	if family == nil {
		family = &topologyWatchFamily{
			commonDir: key,
			members:   make(map[string]*GitWatcher),
		}
		mw.topologyFamilies[key] = family
	}
	gw.OnWorktreeChange(nil)
	gw.setTopologyOwner(false)
	family.members[prefix] = gw
	mw.topologyFamilyByRepo[prefix] = key
	mw.electTopologyOwnerLocked(family)
	return drain
}

func (mw *MultiWatcher) installStartedGitWatcherLocked(prefix string, gw *GitWatcher) <-chan struct{} {
	if gw == nil {
		return nil
	}
	mw.gitWatchers[prefix] = gw
	return mw.registerTopologyWatcherLocked(prefix, gw)
}

func (mw *MultiWatcher) unregisterTopologyWatcherLocked(prefix string) <-chan struct{} {
	key, exists := mw.topologyFamilyByRepo[prefix]
	if !exists {
		return nil
	}
	delete(mw.topologyFamilyByRepo, prefix)
	family := mw.topologyFamilies[key]
	if family == nil {
		return nil
	}
	gw := family.members[prefix]
	wasOwner := family.owner == prefix
	var drain <-chan struct{}
	if wasOwner {
		drain = mw.invalidateTopologyDispatchEpochLocked(family)
		family.owner = ""
	}
	delete(family.members, prefix)
	if gw != nil {
		gw.OnWorktreeChange(nil)
		gw.setTopologyOwner(false)
	}
	if len(family.members) == 0 {
		delete(mw.topologyFamilies, key)
		return drain
	}
	if wasOwner {
		mw.electTopologyOwnerLocked(family)
		if promoted := family.members[family.owner]; promoted != nil {
			// Demotion cancels the retired owner's debounce timer. Always queue
			// one coalesced new-epoch nudge so a pending topology mutation is not
			// lost merely because ownership moved during its debounce window.
			promoted.scheduleTopologyChange("owner-transfer")
		}
	}
	return drain
}

// Start begins watching all configured repos. Events from per-repo watchers
// are merged into the single Events() channel.
func (mw *MultiWatcher) Start() error {
	mw.mu.Lock()
	var topologyDrains []<-chan struct{}
	defer func() {
		mw.mu.Unlock()
		waitTopologyDispatchDrains(topologyDrains...)
	}()
	if mw.stopped {
		return fmt.Errorf("multi-watcher is stopped")
	}

	// Per-repo watcher startup is independent, and each w.Start blocks
	// ~150ms on macOS draining the FSEvents initial-replay storm (plus
	// OS stream setup and a .git/HEAD watcher). Run them concurrently
	// so an N-repo daemon pays one drain window instead of N serialised
	// ones — on a 20-repo install this cuts ~3.4s of warmup to ~0.4s.
	//
	// Each goroutine writes only its own slot in results[] (no shared
	// write), and mw's started/gitWatchers maps plus the forwardEvents
	// goroutines are folded in serially after the wait. mw.mu stays
	// held for the whole call so Start/Stop can't interleave; the
	// concurrency here is purely within one Start.
	type startResult struct {
		prefix  string
		w       *Watcher
		gw      *GitWatcher
		ok      bool
		failure string
	}
	prefixes := make([]string, 0, len(mw.watchers))
	for prefix := range mw.watchers {
		if !mw.started[prefix] {
			prefixes = append(prefixes, prefix)
		}
	}
	sort.Strings(prefixes)
	type launchEntry struct {
		slot     int
		prefix   string
		w        *Watcher
		rootPath string
	}
	results := make([]startResult, len(prefixes))
	launchable := make([]launchEntry, 0, len(prefixes))
	for i, prefix := range prefixes {
		w := mw.watchers[prefix]
		meta := mw.multi.GetMetadata(prefix)
		// A repo skipped here is as unwatched as one whose Start failed, so
		// it is recorded the same way. Logging alone left the daemon
		// reporting it watched.
		if meta == nil {
			mw.logger.Warn("skipping watcher start: repo metadata not found",
				zap.String("prefix", prefix))
			results[i] = startResult{prefix: prefix, failure: "repository metadata not found"}
			continue
		}

		// Verify root is still accessible before starting.
		if _, err := os.Stat(meta.RootPath); err != nil {
			mw.logger.Warn("repo root inaccessible, skipping watcher",
				zap.String("prefix", prefix),
				zap.String("root", meta.RootPath),
				zap.Error(err),
			)
			results[i] = startResult{prefix: prefix, failure: "repository root is inaccessible: " + err.Error()}
			continue
		}

		launchable = append(launchable, launchEntry{
			slot:     i,
			prefix:   prefix,
			w:        w,
			rootPath: meta.RootPath,
		})
	}

	mw.readResolverInputsAhead(prefixes)

	var wg sync.WaitGroup
	for _, entry := range launchable {
		wg.Add(1)
		go func(item launchEntry) {
			defer wg.Done()
			if err := item.w.Start([]string{item.rootPath}); err != nil {
				mw.logger.Warn("failed to start watcher for repo",
					zap.String("prefix", item.prefix),
					zap.String("root", item.rootPath),
					zap.Error(err),
				)
				results[item.slot] = startResult{prefix: item.prefix, failure: err.Error()}
				return
			}
			res := startResult{prefix: item.prefix, w: item.w, ok: true}

			// Start the .git/HEAD watcher alongside the file watcher.
			// It's best-effort — repos without a .git dir (uninitialised
			// worktrees, tarball checkouts) simply skip it.
			if idx := mw.multi.GetIndexer(item.prefix); idx != nil {
				gw, err := NewGitWatcher(item.rootPath, idx, mw.logger.With(zap.String("repo", item.prefix)))
				if err == nil {
					gw.setTopologyOwner(false)
					mw.configureGitWatcher(item.prefix, gw)
				}
				if err != nil {
					mw.logger.Debug("git-watcher: init failed",
						zap.String("prefix", item.prefix), zap.Error(err))
				} else if err := gw.Start(); err != nil {
					mw.logger.Debug("git-watcher: start failed",
						zap.String("prefix", item.prefix), zap.Error(err))
					_ = gw.Stop()
				} else {
					res.gw = gw
				}
			}
			results[item.slot] = res
		}(entry)
	}
	wg.Wait()

	for _, res := range results {
		if !res.ok {
			if res.failure != "" {
				mw.startFailures[res.prefix] = res.failure
			}
			continue
		}
		delete(mw.startFailures, res.prefix)
		mw.started[res.prefix] = true
		if drain := mw.installStartedGitWatcherLocked(res.prefix, res.gw); drain != nil {
			topologyDrains = append(topologyDrains, drain)
		}
		// Forward events from this watcher and trigger cross-repo resolution.
		mw.startForwarderLocked(res.prefix, res.w)
	}
	mw.watchStatusMu.Lock()
	if mw.watchStatusEntries == nil {
		mw.watchStatusEntries = make(map[string]multiWatchStatusEntry)
	}
	for _, res := range results {
		if !res.ok {
			if res.failure != "" {
				mw.watchStatusEntries[res.prefix] = multiWatchStatusEntry{failed: true, reason: res.failure}
			}
			continue
		}
		mw.watchStatusEntries[res.prefix] = multiWatchStatusEntry{watcher: res.w}
	}
	mw.rebuildWatchStatusesLocked()
	mw.watchStatusMu.Unlock()

	return nil
}

// CatchUpStartedWatchers compares every started repository with the disk once
// more. The daemon compares its repositories long before it starts their
// watchers, so a file saved in between reached neither (#2933). Like a watcher
// promoted from the poller, this runs once live events are flowing. It returns
// at once and takes one repository at a time, as the hourly reconcile does, so
// many repositories do not all compare while the first requests come in.
func (mw *MultiWatcher) CatchUpStartedWatchers(reason string) {
	mw.mu.Lock()
	defer mw.mu.Unlock()
	if mw.stopped {
		return
	}
	prefixes := make([]string, 0, len(mw.watchers))
	for prefix := range mw.watchers {
		if mw.started[prefix] {
			prefixes = append(prefixes, prefix)
		}
	}
	sort.Strings(prefixes)
	mw.catchingUp.Add(1)
	go func() {
		defer mw.catchingUp.Done()
		for _, prefix := range prefixes {
			// A repository added again while it waited has a new watcher.
			mw.mu.Lock()
			w, watched := mw.watchers[prefix], mw.started[prefix] && !mw.stopped
			mw.mu.Unlock()
			if !watched {
				continue
			}
			select {
			case <-w.triggerFullTreeReconcile(reason, true):
			case <-mw.done:
				return
			}
		}
	}()
}

func (mw *MultiWatcher) startForwarderLocked(prefix string, w *Watcher) *watcherForwarder {
	if w == nil || mw.stopped {
		return nil
	}
	forwarder := &watcherForwarder{cancel: make(chan struct{}), done: make(chan struct{})}
	if mw.forwarders == nil {
		mw.forwarders = make(map[string]*watcherForwarder)
	}
	mw.forwarders[prefix] = forwarder
	go mw.forwardEvents(prefix, w, forwarder)
	return forwarder
}

func (mw *MultiWatcher) cancelForwarderLocked(prefix string) *watcherForwarder {
	forwarder := mw.forwarders[prefix]
	if forwarder == nil {
		return nil
	}
	delete(mw.forwarders, prefix)
	close(forwarder.cancel)
	return forwarder
}

func waitWatcherForwarders(forwarders ...*watcherForwarder) {
	for _, forwarder := range forwarders {
		if forwarder != nil {
			<-forwarder.done
		}
	}
}

func (mw *MultiWatcher) finishWatcherRetirement(retirement *watcherRetirement, err error) {
	mw.mu.Lock()
	retirement.err = err
	if current := mw.retiringWatchers[retirement.prefix]; current == retirement {
		delete(mw.retiringWatchers, retirement.prefix)
	}
	close(retirement.done)
	mw.mu.Unlock()
}

func (mw *MultiWatcher) completeWatcherRetirement(retirement *watcherRetirement) error {
	if retirement == nil {
		return nil
	}
	waitTopologyDispatchDrains(retirement.topologyDrain)
	waitWatcherForwarders(retirement.forwarder)

	var firstErr error
	if retirement.started && retirement.watcher != nil {
		if err := retirement.watcher.Stop(); err != nil {
			firstErr = err
			if mw.logger != nil {
				mw.logger.Warn("error stopping retired watcher",
					zap.String("prefix", retirement.prefix),
					zap.Error(err),
				)
			}
		}
	}
	if retirement.gitWatcher != nil {
		if err := retirement.gitWatcher.Stop(); err != nil && firstErr == nil {
			firstErr = err
		}
	}
	mw.finishWatcherRetirement(retirement, firstErr)
	return firstErr
}

func waitWatcherRetirements(retirements ...*watcherRetirement) {
	for _, retirement := range retirements {
		if retirement != nil {
			<-retirement.done
		}
	}
}

func (mw *MultiWatcher) queuePendingWatcherAddLocked(repoPrefix string, cfg config.WatchConfig) {
	if pending := mw.pendingWatcherAdds[repoPrefix]; pending != nil {
		pending.cfg = cfg
		return
	}
	pending := &pendingWatcherAdd{cfg: cfg}
	mw.pendingWatcherAdds[repoPrefix] = pending
	go mw.runPendingWatcherAdd(repoPrefix, pending)
}

func (mw *MultiWatcher) runPendingWatcherAdd(repoPrefix string, pending *pendingWatcherAdd) {
	backoff := 25 * time.Millisecond
	for {
		mw.mu.Lock()
		if mw.stopped || mw.pendingWatcherAdds[repoPrefix] != pending {
			mw.mu.Unlock()
			return
		}
		if retirement := mw.retiringWatchers[repoPrefix]; retirement != nil {
			done := retirement.done
			mw.mu.Unlock()
			select {
			case <-done:
				continue
			case <-mw.done:
				return
			}
		}
		if _, exists := mw.watchers[repoPrefix]; exists {
			delete(mw.pendingWatcherAdds, repoPrefix)
			mw.mu.Unlock()
			return
		}
		cfg := pending.cfg
		mw.mu.Unlock()

		if err := mw.AddRepoContext(context.Background(), repoPrefix, cfg); err == nil {
			mw.mu.Lock()
			if mw.pendingWatcherAdds[repoPrefix] == pending {
				delete(mw.pendingWatcherAdds, repoPrefix)
			}
			mw.mu.Unlock()
			return
		}

		timer := time.NewTimer(backoff)
		select {
		case <-timer.C:
			if backoff < time.Second {
				backoff *= 2
				if backoff > time.Second {
					backoff = time.Second
				}
			}
		case <-mw.done:
			if !timer.Stop() {
				select {
				case <-timer.C:
				default:
				}
			}
			return
		}
	}
}

// forwardEvents reads events from a per-repo watcher and forwards them to the
// merged events channel. Each registration has an explicit cancel/join pair;
// Watcher.Stop does not close its events channel, so relying on that channel
// retained removed watchers and their indexers until global Stop.
func (mw *MultiWatcher) forwardEvents(_ string, w *Watcher, forwarder *watcherForwarder) {
	defer close(forwarder.done)
	for {
		select {
		case <-mw.done:
			return
		case <-forwarder.cancel:
			return
		case <-w.done:
			return
		case ev, ok := <-w.Events():
			if !ok {
				return
			}
			select {
			case mw.events <- ev:
			case <-mw.done:
				return
			case <-forwarder.cancel:
				return
			case <-w.done:
				return
			default:
			}
		}
	}
}

// readResolverInputsAhead reads, off the repository lanes, the store rows a
// save's resolve lists. After a restart they are on disk only, and the first
// save would read them while holding its lane. One repository at a time: a
// save that comes earlier reads its own.
func (mw *MultiWatcher) readResolverInputsAhead(prefixes []string) {
	mw.readingAhead.Add(1)
	go func() {
		defer mw.readingAhead.Done()
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		go func() {
			select {
			case <-mw.done:
				cancel()
			case <-ctx.Done():
			}
		}()
		for _, prefix := range prefixes {
			idx := mw.multi.GetIndexer(prefix)
			if idx == nil || idx.resolver == nil {
				continue
			}
			if _, stored := idx.graph.(*store_sqlite.Store); !stored {
				continue
			}
			started := time.Now()
			if err := idx.resolver.ReadPassInputs(ctx, idx.repoPrefix); err != nil {
				if ctx.Err() != nil {
					return
				}
				mw.logger.Debug("multi-watcher: resolver inputs not read ahead", zap.String("repo", prefix), zap.Error(err))
				continue
			}
			mw.logger.Info("multi-watcher: resolver inputs read ahead", zap.String("repo", prefix), zap.Duration("elapsed", time.Since(started)))
		}
	}()
}

// Stop halts all per-repo watchers and cleans up resources.
func (mw *MultiWatcher) Stop() error {
	return mw.StopContext(context.Background())
}

// StopContext preserves the synchronous Stop boundary for ordinary callers.
// A topology callback carrying this MultiWatcher's exact private dispatch token
// cannot wait on its own lease; it hands completion to one joinable worker and
// returns only for that reentrant path. Every external and concurrent caller
// still waits for callback drain plus all physical watcher stops.
func (mw *MultiWatcher) StopContext(ctx context.Context) error {
	mw.mu.Lock()
	token := mw.activeTopologyDispatchTokenLocked(ctx)
	if mw.stopped {
		completed := mw.stopDone
		if token != nil {
			err := mw.stopErr
			mw.mu.Unlock()
			return err
		}
		mw.mu.Unlock()
		if completed != nil {
			<-completed
		}
		mw.mu.Lock()
		err := mw.stopErr
		mw.mu.Unlock()
		return err
	}
	mw.stopped = true
	mw.stopDone = make(chan struct{})
	close(mw.done)
	if mw.stopCancel != nil {
		mw.stopCancel()
	}

	for _, family := range mw.topologyFamilies {
		mw.invalidateTopologyDispatchEpochLocked(family)
	}
	plan := multiWatcherStopPlan{
		topologyDrains: mw.topologyDispatchDrainsLocked(),
		watchers:       make([]watcherStopTarget, 0, len(mw.watchers)),
		gitWatchers:    make([]*GitWatcher, 0, len(mw.gitWatchers)),
		forwarders:     make([]*watcherForwarder, 0, len(mw.forwarders)),
		retirements:    make([]*watcherRetirement, 0, len(mw.retiringWatchers)),
	}
	for prefix, w := range mw.watchers {
		if mw.started[prefix] {
			plan.watchers = append(plan.watchers, watcherStopTarget{prefix: prefix, watcher: w})
		}
	}
	for _, gw := range mw.gitWatchers {
		if gw == nil {
			continue
		}
		gw.OnWorktreeChange(nil)
		gw.setTopologyOwner(false)
		plan.gitWatchers = append(plan.gitWatchers, gw)
	}
	for prefix, forwarder := range mw.forwarders {
		delete(mw.forwarders, prefix)
		close(forwarder.cancel)
		plan.forwarders = append(plan.forwarders, forwarder)
	}
	for _, retirement := range mw.retiringWatchers {
		plan.retirements = append(plan.retirements, retirement)
	}
	mw.pendingWatcherAdds = make(map[string]*pendingWatcherAdd)
	mw.topologyFamilies = make(map[string]*topologyWatchFamily)
	mw.topologyFamilyByRepo = make(map[string]string)
	reentrant := token != nil
	mw.mu.Unlock()

	if reentrant {
		go func() {
			if err := mw.completeStop(plan); err != nil {
				mw.logger.Warn("multi-watcher: deferred stop completion failed", zap.Error(err))
			}
		}()
		return nil
	}
	return mw.completeStop(plan)
}

func (mw *MultiWatcher) completeStop(plan multiWatcherStopPlan) error {
	// Callback drain precedes every physical stop so an already-admitted
	// reconciliation cannot touch a stopped watcher or stale controller state.
	waitTopologyDispatchDrains(plan.topologyDrains...)
	waitWatcherForwarders(plan.forwarders...)
	mw.readingAhead.Wait()
	mw.catchingUp.Wait()

	var firstErr error
	for _, entry := range plan.watchers {
		if err := entry.watcher.Stop(); err != nil && firstErr == nil {
			firstErr = err
			if mw.logger != nil {
				mw.logger.Warn("error stopping watcher",
					zap.String("prefix", entry.prefix),
					zap.Error(err),
				)
			}
		}
	}
	for _, gw := range plan.gitWatchers {
		if err := gw.Stop(); err != nil && firstErr == nil {
			firstErr = err
		}
	}

	// Removals that won the mutex before Stop own their physical watchers.
	// Their tombstones remain registered until both Watcher.Stop and
	// GitWatcher.Stop finish, making them part of the global Stop boundary.
	waitWatcherRetirements(plan.retirements...)
	if firstErr == nil {
		for _, retirement := range plan.retirements {
			if retirement != nil && retirement.err != nil {
				firstErr = retirement.err
				break
			}
		}
	}

	mw.mu.Lock()
	mw.stopErr = firstErr
	close(mw.stopDone)
	mw.mu.Unlock()
	return firstErr
}

// Events returns a read-only channel of merged graph change events from all repos.
func (mw *MultiWatcher) Events() <-chan GraphChangeEvent {
	return mw.events
}

// History returns the union of per-repo histories, sorted newest-first.
// Implements the same surface as Watcher.History so the MCP server can
// consume either a single Watcher or a MultiWatcher through the same
// interface and `get_recent_changes` lights up under the daemon.
func (mw *MultiWatcher) History() []GraphChangeEvent {
	mw.mu.Lock()
	watchers := make([]*Watcher, 0, len(mw.watchers))
	for _, w := range mw.watchers {
		watchers = append(watchers, w)
	}
	mw.mu.Unlock()

	var out []GraphChangeEvent
	for _, w := range watchers {
		out = append(out, w.History()...)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Timestamp.After(out[j].Timestamp) })
	return out
}

// HistorySince returns the union of per-repo events strictly after the
// given timestamp, sorted newest-first.
func (mw *MultiWatcher) HistorySince(since time.Time) []GraphChangeEvent {
	mw.mu.Lock()
	watchers := make([]*Watcher, 0, len(mw.watchers))
	for _, w := range mw.watchers {
		watchers = append(watchers, w)
	}
	mw.mu.Unlock()

	var out []GraphChangeEvent
	for _, w := range watchers {
		out = append(out, w.HistorySince(since)...)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Timestamp.After(out[j].Timestamp) })
	return out
}

// OnSourceEvent replaces the synchronous source-path callback for every
// current and future per-repo watcher. The callback must return promptly.
func (mw *MultiWatcher) OnSourceEvent(cb func(string)) {
	mw.callbackMu.Lock()
	mw.sourceEventCb = cb
	mw.callbackMu.Unlock()
}

func (mw *MultiWatcher) notifySourceEvent(path string) {
	mw.callbackMu.Lock()
	cb := mw.sourceEventCb
	mw.callbackMu.Unlock()
	if cb != nil {
		cb(path)
	}
}

// OnSymbolChange registers the callback against every current per-repo
// Watcher and stores it so AddRepo applies it to future watchers too.
// Replaces any previously registered callback (matches Watcher.OnSymbolChange
// semantics).
func (mw *MultiWatcher) OnSymbolChange(cb SymbolChangeCallback) {
	mw.callbackMu.Lock()
	mw.symbolChangeCb = cb
	mw.callbackMu.Unlock()

	mw.mu.Lock()
	watchers := make([]*Watcher, 0, len(mw.watchers))
	for _, w := range mw.watchers {
		watchers = append(watchers, w)
	}
	mw.mu.Unlock()

	for _, w := range watchers {
		w.OnSymbolChange(cb)
	}
}

// OnDegraded registers a callback fired (once per repo) when a per-repo watcher
// first degrades — inotify / FD exhaustion — and with an empty string once
// every repository's watcher has recovered back to live watching. Fanned out to
// current watchers and re-applied at AddRepo, mirroring OnSymbolChange.
func (mw *MultiWatcher) OnDegraded(cb func(reason string)) {
	mw.callbackMu.Lock()
	mw.degradedCb = cb
	mw.callbackMu.Unlock()

	type repoWatcher struct {
		prefix string
		w      *Watcher
	}
	mw.mu.Lock()
	entries := make([]repoWatcher, 0, len(mw.watchers))
	for prefix, w := range mw.watchers {
		entries = append(entries, repoWatcher{prefix: prefix, w: w})
	}
	mw.mu.Unlock()

	for _, e := range entries {
		if cb == nil {
			e.w.OnDegraded(nil)
		} else {
			e.w.OnDegraded(mw.repoDegradedCallback(e.prefix))
		}
	}
}

func (mw *MultiWatcher) repoDegradedCallback(prefix string) func(reason string) {
	return func(reason string) {
		mw.degradedNotifyMu.Lock()
		defer mw.degradedNotifyMu.Unlock()

		mw.callbackMu.Lock()
		cb := mw.degradedCb
		mw.callbackMu.Unlock()
		if cb == nil {
			return
		}
		// Always derive the pushed state from the latest aggregate snapshot
		// while holding degradedNotifyMu. Every watcher publishes its status
		// snapshot before invoking OnDegraded, so serializing the read+push
		// guarantees that a stale recovery callback from one repo can never
		// clear readiness after another repo degraded.
		if snap := mw.watchStatusesSnap.Load(); snap != nil {
			cb(degradedReasonFromSnap(*snap))
			return
		}
		if reason != "" {
			cb(qualifyRepoReason(prefix, reason))
			return
		}
		cb("")
	}
}

// OnWorktreeChange registers a legacy callback for changes to a Git family's
// checkout topology. Callbacks that can reach teardown must instead use
// OnWorktreeChangeContext and propagate its context.
func (mw *MultiWatcher) OnWorktreeChange(cb func(repoPrefix, rootPath string)) {
	if cb == nil {
		mw.OnWorktreeChangeContext(nil)
		return
	}
	mw.OnWorktreeChangeContext(func(_ context.Context, repoPrefix, rootPath string) {
		cb(repoPrefix, rootPath)
	})
}

// OnWorktreeChangeContext registers a context-aware topology callback. The
// context carries a private exact-dispatch token used only to break teardown
// cycles caused by that callback; ordinary callers retain synchronous drains.
func (mw *MultiWatcher) OnWorktreeChangeContext(cb WorktreeChangeCallback) {
	type registered struct {
		prefix string
		gw     *GitWatcher
		epoch  *topologyDispatchEpoch
	}
	mw.mu.Lock()
	mw.worktreeChangeCb = cb
	owners := make([]registered, 0, len(mw.topologyFamilies))
	for _, family := range mw.topologyFamilies {
		if gw := family.members[family.owner]; gw != nil && family.dispatch != nil {
			owners = append(owners, registered{prefix: family.owner, gw: gw, epoch: family.dispatch})
		}
	}
	mw.mu.Unlock()

	if cb != nil {
		for _, owner := range owners {
			go mw.dispatchWorktreeTopologyChange(owner.prefix, owner.gw, owner.epoch, owner.gw.repoPath)
		}
	}
}

// EnqueueFileMutation routes a committed file mutation to the active watcher
// that owns the path. Routing is path-scoped: an unrelated degraded watcher
// cannot force a synchronous fallback, and a watcher that failed to start is
// never reported as accepting work.
func (mw *MultiWatcher) EnqueueFileMutation(ctx context.Context, filePath string) (*MutationTicket, error) {
	return mw.enqueueFileMutation(ctx, filePath, false)
}

// EnqueueToolMutation routes committed tool writes through the same owner and
// startup checks, without native debounce once the owner accepts them.
func (mw *MultiWatcher) EnqueueToolMutation(ctx context.Context, filePath string) (*MutationTicket, error) {
	return mw.enqueueFileMutation(ctx, filePath, true)
}

func (mw *MultiWatcher) enqueueFileMutation(ctx context.Context, filePath string, tool bool) (*MutationTicket, error) {
	ctx, _ = canonicalSchedulingEntry(ctx)
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	prefix := mw.multi.RepoForFile(filePath)
	mw.mu.Lock()
	w := mw.watchers[prefix]
	started := mw.started[prefix]
	// A single-repo MultiIndexer may intentionally use the empty prefix;
	// when RepoForFile cannot distinguish it from "not covered", let the
	// per-repo watcher perform the authoritative containment check.
	if w == nil && prefix == "" && len(mw.watchers) == 1 {
		for candidatePrefix, candidate := range mw.watchers {
			w = candidate
			started = mw.started[candidatePrefix]
		}
	}
	mw.mu.Unlock()
	if w == nil || !started {
		return nil, nil
	}
	if tool {
		return w.EnqueueToolMutation(ctx, filePath)
	}
	return w.EnqueueFileMutation(ctx, filePath)
}

// EnqueueFileMutations keeps a single owner's complete frontier together.
// Mixed owners retain the existing point admission path in the caller.
func (mw *MultiWatcher) EnqueueFileMutations(ctx context.Context, paths []string) (map[string]*MutationTicket, error) {
	originalEntry := time.Now()
	ctx, _ = canonicalSchedulingEntry(ctx)
	if len(paths) == 1 {
		ticket, err := mw.EnqueueToolMutation(ctx, paths[0])
		if ticket == nil {
			return nil, err
		}
		return map[string]*MutationTicket{ticket.Path: ticket}, err
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	var owner *Watcher
	prefixes := make([]string, len(paths))
	for i, path := range paths {
		prefixes[i] = mw.multi.RepoForFile(path)
	}
	mw.mu.Lock()
	for _, prefix := range prefixes {
		candidate := mw.watchers[prefix]
		started := mw.started[prefix]
		if candidate == nil && prefix == "" && len(mw.watchers) == 1 {
			for key, value := range mw.watchers {
				candidate = value
				started = mw.started[key]
			}
		}
		if candidate == nil || !started || (owner != nil && owner != candidate) {
			mw.mu.Unlock()
			return nil, nil
		}
		owner = candidate
	}
	mw.mu.Unlock()
	if owner == nil {
		return nil, nil
	}
	call := newSharedSetInvocation(originalEntry, len(paths))
	call.forward = weak.Make(owner)
	ctx = context.WithValue(ctx, sharedSetInvocationKey{}, call)
	return owner.EnqueueFileMutations(ctx, paths)
}

// DegradedReason returns the first non-empty per-repo degraded reason, prefixed
// with the repo it came from, or "" when every watcher is healthy. Lets the
// daemon-mode freshness rider surface a whole-index "frozen" banner the same
// way the single-repo embedded watcher does.
func (mw *MultiWatcher) DegradedReason() string {
	mw.mu.Lock()
	defer mw.mu.Unlock()
	prefixes := make([]string, 0, len(mw.watchers))
	for prefix := range mw.watchers {
		prefixes = append(prefixes, prefix)
	}
	sort.Strings(prefixes)
	// A watcher that never started outranks a degraded one: it is not
	// watching at all, and it has no DegradedReason of its own to report.
	for _, prefix := range prefixes {
		if failure, dead := mw.startFailures[prefix]; dead {
			return qualifyRepoReason(prefix,
				"the file watcher failed to start — edits are not reaching the graph until the daemon restarts ("+failure+")")
		}
	}
	for _, prefix := range prefixes {
		if r := mw.watchers[prefix].DegradedReason(); r != "" {
			return qualifyRepoReason(prefix, r)
		}
	}
	return ""
}

func qualifyRepoReason(prefix, reason string) string {
	if prefix == "" {
		return reason
	}
	return prefix + ": " + reason
}

// WatchedRepos reports how many per-repo watchers are live out of how many
// were configured. The daemon announces readiness with these counts, and
// reporting the configured total as if it were the live one is what let an
// install where every watcher had failed still look fully watched.
func (mw *MultiWatcher) WatchedRepos() (live, configured int) {
	mw.mu.Lock()
	defer mw.mu.Unlock()
	for _, started := range mw.started {
		if started {
			live++
		}
	}
	return live, len(mw.watchers)
}

func (mw *MultiWatcher) setWatchStatusEntry(prefix string, entry multiWatchStatusEntry) {
	mw.watchStatusMu.Lock()
	if mw.watchStatusEntries == nil {
		mw.watchStatusEntries = make(map[string]multiWatchStatusEntry)
	}
	mw.watchStatusEntries[prefix] = entry
	mw.rebuildWatchStatusesLocked()
	mw.watchStatusMu.Unlock()
}

func (mw *MultiWatcher) deleteWatchStatusEntry(prefix string) {
	mw.watchStatusMu.Lock()
	if mw.watchStatusEntries != nil {
		delete(mw.watchStatusEntries, prefix)
		mw.rebuildWatchStatusesLocked()
	}
	mw.watchStatusMu.Unlock()
}

func (mw *MultiWatcher) refreshWatchStatuses() {
	mw.watchStatusMu.Lock()
	if len(mw.watchStatusEntries) == 0 {
		mw.watchStatusMu.Unlock()
		return
	}
	mw.rebuildWatchStatusesLocked()
	mw.watchStatusMu.Unlock()
}

func (mw *MultiWatcher) rebuildWatchStatusesLocked() {
	out := make(map[string]RepoWatchStatus, len(mw.watchStatusEntries))
	for prefix, entry := range mw.watchStatusEntries {
		if entry.failed {
			out[prefix] = RepoWatchStatus{
				Prefix: prefix,
				Mode:   WatchModeFailed,
				Reason: entry.reason,
			}
			continue
		}
		if entry.watcher == nil {
			continue
		}
		st := entry.watcher.WatchStatus()
		st.Prefix = prefix
		out[prefix] = st
	}
	mw.watchStatusesSnap.Store(&out)
}

func degradedReasonFromSnap(snap map[string]RepoWatchStatus) string {
	if len(snap) == 0 {
		return ""
	}
	prefixes := make([]string, 0, len(snap))
	for prefix := range snap {
		prefixes = append(prefixes, prefix)
	}
	sort.Strings(prefixes)
	for _, prefix := range prefixes {
		st := snap[prefix]
		if st.Mode == WatchModeFailed {
			return qualifyRepoReason(prefix,
				"the file watcher failed to start — edits are not reaching the graph until the daemon restarts ("+st.Reason+")")
		}
	}
	for _, prefix := range prefixes {
		st := snap[prefix]
		if st.Mode == WatchModePollerPermanent {
			continue
		}
		if st.Reason != "" {
			return qualifyRepoReason(prefix, st.Reason)
		}
	}
	return ""
}

// RepoWatchStatuses returns a lock-free per-repository snapshot of live vs
// adaptive-poller fallback vs permanent-poller vs failed watcher status for
// daemon status and health reporting. It reads an atomic copy-on-write
// snapshot without acquiring mw.mu or any per-watcher lock, so health and
// status probes never block behind an in-flight Start or AddRepo.
func (mw *MultiWatcher) RepoWatchStatuses() map[string]RepoWatchStatus {
	if mw == nil {
		return nil
	}
	snap := mw.watchStatusesSnap.Load()
	if snap == nil || len(*snap) == 0 {
		return make(map[string]RepoWatchStatus)
	}
	out := make(map[string]RepoWatchStatus, len(*snap))
	for prefix, st := range *snap {
		out[prefix] = st
	}
	return out
}

// AddRepo creates and starts a watcher for a newly tracked repo.
func (mw *MultiWatcher) AddRepo(repoPrefix string, cfg config.WatchConfig) error {
	return mw.AddRepoContext(context.Background(), repoPrefix, cfg)
}

// AddRepoContext serializes replacement with authoritative removal. Ordinary
// callers join the retiring prefix and retry. An exact topology callback cannot
// join a retirement that is waiting for that callback's lease, so it records a
// coalesced replacement intent that is completed immediately after retirement.
func (mw *MultiWatcher) AddRepoContext(ctx context.Context, repoPrefix string, cfg config.WatchConfig) error {
	waitedForRetirement := false
	for {
		mw.mu.Lock()
		if mw.multi.bareOwnerWriterFenced(repoPrefix) {
			mw.mu.Unlock()
			return fmt.Errorf("watcher for %s is waiting for bare owner transfer", repoPrefix)
		}
		if mw.stopped {
			mw.mu.Unlock()
			return fmt.Errorf("multi-watcher is stopped")
		}
		token := mw.activeTopologyDispatchTokenLocked(ctx)
		if retirement := mw.retiringWatchers[repoPrefix]; retirement != nil {
			if token != nil && retirement.topologyDrain == token.epoch.drained {
				mw.queuePendingWatcherAddLocked(repoPrefix, cfg)
				mw.mu.Unlock()
				return nil
			}
			done := retirement.done
			mw.mu.Unlock()
			// Replacement intent is a state transition, not a best-effort
			// request. Once accepted it survives caller cancellation.
			<-done
			waitedForRetirement = true
			continue
		}
		if _, exists := mw.watchers[repoPrefix]; exists {
			mw.mu.Unlock()
			if waitedForRetirement {
				// A coalesced callback replacement or another waiter won the race.
				// The requested post-retirement state already exists.
				return nil
			}
			return fmt.Errorf("watcher already exists for repo: %s", repoPrefix)
		}

		var topologyDrain <-chan struct{}
		if err := mw.createWatcher(repoPrefix, cfg); err != nil {
			if mw.logger != nil {
				mw.logger.Warn("failed to add watcher for repo",
					zap.String("prefix", repoPrefix),
					zap.Error(err),
				)
			}
			mw.mu.Unlock()
			return err
		}

		w := mw.watchers[repoPrefix]
		meta := mw.multi.GetMetadata(repoPrefix)
		if meta == nil {
			w.setStatusChangeCallback(nil)
			delete(mw.watchers, repoPrefix)
			mw.mu.Unlock()
			return fmt.Errorf("repository metadata not found: %s", repoPrefix)
		}

		if err := w.Start([]string{meta.RootPath}); err != nil {
			w.setStatusChangeCallback(nil)
			delete(mw.watchers, repoPrefix)
			mw.mu.Unlock()
			return fmt.Errorf("starting watcher for %s: %w", repoPrefix, err)
		}

		mw.started[repoPrefix] = true
		delete(mw.startFailures, repoPrefix)
		mw.setWatchStatusEntry(repoPrefix, multiWatchStatusEntry{watcher: w})
		if idx := mw.multi.GetIndexer(repoPrefix); idx != nil {
			logger := mw.logger
			if logger == nil {
				logger = zap.NewNop()
			}
			if gw, err := NewGitWatcher(meta.RootPath, idx, logger.With(zap.String("repo", repoPrefix))); err == nil {
				gw.setTopologyOwner(false)
				mw.configureGitWatcher(repoPrefix, gw)
				if err := gw.Start(); err == nil {
					topologyDrain = mw.installStartedGitWatcherLocked(repoPrefix, gw)
				} else {
					_ = gw.Stop()
				}
			}
		}

		// Apply any previously-registered callbacks so a runtime replacement
		// contributes exactly like a watcher created at construction time.
		mw.callbackMu.Lock()
		cb := mw.symbolChangeCb
		degradedCb := mw.degradedCb
		mw.callbackMu.Unlock()
		if cb != nil {
			w.OnSymbolChange(cb)
		}
		if degradedCb != nil {
			w.OnDegraded(mw.repoDegradedCallback(repoPrefix))
		}
		mw.startForwarderLocked(repoPrefix, w)
		mw.mu.Unlock()
		waitTopologyDispatchDrains(topologyDrain)
		return nil
	}
}

// RemoveRepo stops and removes the watcher for a repo.
func (mw *MultiWatcher) RemoveRepo(repoPrefix string) error {
	return mw.RemoveRepoContext(context.Background(), repoPrefix)
}

// RemoveRepoContext publishes a per-prefix tombstone before removing active
// map entries. That tombstone spans callback drain, forwarder join, and both
// physical watcher stops, preventing a replacement from overlapping teardown.
func (mw *MultiWatcher) RemoveRepoContext(ctx context.Context, repoPrefix string) error {
	mw.mu.Lock()
	token := mw.activeTopologyDispatchTokenLocked(ctx)
	_, canceledPendingAdd := mw.pendingWatcherAdds[repoPrefix]
	if canceledPendingAdd {
		// A later remove supersedes an accepted but not-yet-installed
		// replacement. The worker checks pointer identity under this mutex, so
		// deleting the intent prevents resurrection after this call returns.
		delete(mw.pendingWatcherAdds, repoPrefix)
	}
	w, exists := mw.watchers[repoPrefix]
	if !exists {
		retirement := mw.retiringWatchers[repoPrefix]
		stopping := mw.stopped
		stopDone := mw.stopDone
		if retirement != nil {
			if token != nil && retirement.topologyDrain == token.epoch.drained {
				mw.mu.Unlock()
				return nil
			}
			done := retirement.done
			mw.mu.Unlock()
			<-done
			return retirement.err
		}
		if stopping {
			if token != nil {
				mw.mu.Unlock()
				return nil
			}
			mw.mu.Unlock()
			if stopDone != nil {
				<-stopDone
			}
			return nil
		}
		mw.mu.Unlock()
		if canceledPendingAdd {
			return nil
		}
		return fmt.Errorf("%w: %s", errWatcherAbsent, repoPrefix)
	}

	if mw.stopped {
		stopDone := mw.stopDone
		w.setStatusChangeCallback(nil)
		delete(mw.gitWatchers, repoPrefix)
		delete(mw.watchers, repoPrefix)
		delete(mw.started, repoPrefix)
		delete(mw.startFailures, repoPrefix)
		mw.deleteWatchStatusEntry(repoPrefix)
		if token != nil {
			mw.mu.Unlock()
			return nil
		}
		mw.mu.Unlock()
		if stopDone != nil {
			<-stopDone
		}
		return nil
	}

	started := mw.started[repoPrefix]
	gw := mw.gitWatchers[repoPrefix]
	var drain <-chan struct{}
	if gw != nil {
		drain = mw.unregisterTopologyWatcherLocked(repoPrefix)
	}
	forwarder := mw.cancelForwarderLocked(repoPrefix)
	retirement := &watcherRetirement{
		prefix:        repoPrefix,
		watcher:       w,
		gitWatcher:    gw,
		forwarder:     forwarder,
		started:       started,
		topologyDrain: drain,
		done:          make(chan struct{}),
	}
	if mw.retiringWatchers == nil {
		mw.retiringWatchers = make(map[string]*watcherRetirement)
	}
	mw.retiringWatchers[repoPrefix] = retirement
	w.setStatusChangeCallback(nil)
	delete(mw.gitWatchers, repoPrefix)
	delete(mw.watchers, repoPrefix)
	delete(mw.started, repoPrefix)
	delete(mw.startFailures, repoPrefix)
	mw.deleteWatchStatusEntry(repoPrefix)
	reentrant := token != nil && drain == token.epoch.drained
	mw.mu.Unlock()

	if reentrant {
		go func() {
			if err := mw.completeWatcherRetirement(retirement); err != nil {
				mw.logger.Warn("multi-watcher: deferred watcher retirement failed", zap.Error(err))
			}
		}()
		return nil
	}
	return mw.completeWatcherRetirement(retirement)
}
