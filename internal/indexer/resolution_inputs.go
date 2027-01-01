package indexer

import (
	"context"
	"encoding/hex"
	"errors"
	"fmt"
	"maps"
	"os"
	"path"
	"path/filepath"
	"slices"
	"sync"
	"sync/atomic"
	"time"

	"github.com/zzet/gortex/internal/gitstate"
	"github.com/zzet/gortex/internal/graph"
	"github.com/zzet/gortex/internal/graph/store_sqlite"
	"github.com/zzet/gortex/internal/indexer/source"
	"github.com/zzet/gortex/internal/parser/nuxtimports"
	"github.com/zzet/gortex/internal/parser/tsalias"
	"github.com/zzet/gortex/internal/resolver"
)

// Shared lookup caches describe the checkout, not what any one graph has applied.
// reads includes malformed configs and absent extends parents: repairing either
// can change resolution without changing a caller or an already effective scope.
type resolutionInputs struct {
	boundary gitstate.CheckoutBoundary // immutable root identity, shared by saves of this snapshot
	aliases  *tsalias.Collection
	// missingParents are the extended configs the tree does not hold.
	missingParents []tsalias.MissingParent
	// generated is the gitignored generated configs a committed build read
	// from the main checkout. Nil for a working-copy build and for a tree
	// that names no such file.
	generated *tsalias.GeneratedInputs
	nuxt           *nuxtimports.Collection
	reads          map[string]string
	digest         string
	// stats lets a save skip rereading an input whose size and mtime have not
	// moved since it was read. Each stat is taken before its read, so a
	// rewrite after the stat only costs a reread. Shared snapshots are
	// rechecked concurrently, hence statsMu.
	statsMu sync.Mutex
	stats   map[string]resolutionInputStat
}

// inertResolutionDigest certifies a pass that consumed no resolution inputs:
// the gate found no JS/TS caller and nothing that could make one. The digest
// stays a durable completion fence for every language (a refused Go binding
// write clears it, so a restart re-resolves) without walking for configs
// nothing reads.
const inertResolutionDigest = "inert"

func inertResolutionInputs() *resolutionInputs {
	return &resolutionInputs{reads: map[string]string{}, digest: inertResolutionDigest}
}

// inert reports the sentinel set: no collections, never a lookup source.
func (in *resolutionInputs) inert() bool { return in != nil && in.digest == inertResolutionDigest }

// resolutionInputStat is an input's identity when it was read; missing marks
// an input that did not exist.
type resolutionInputStat struct {
	size    int64
	mtime   int64
	missing bool
	// racy marks a stat taken within racyStatWindow of its mtime: a later
	// same-size rewrite in the same mtime tick would match it.
	racy bool
}

// racyStatWindow covers file systems whose mtimes are coarser than the clock.
const racyStatWindow = 2 * time.Second

func statResolutionInput(dir *os.Root, rel string) resolutionInputStat {
	return statResolutionInputAt(dir, rel, time.Now())
}

func statResolutionInputAt(dir *os.Root, rel string, now time.Time) resolutionInputStat {
	info, err := dir.Stat(filepath.FromSlash(rel))
	if err != nil {
		return resolutionInputStat{missing: true}
	}
	mtime := info.ModTime()
	return resolutionInputStat{size: info.Size(), mtime: mtime.UnixNano(), racy: !mtime.Before(now.Add(-racyStatWindow))}
}

// statUnchanged reports whether rel still has the stat recorded with its read.
// A racy recorded stat never vouches for the bytes.
func (in *resolutionInputs) statUnchanged(dir *os.Root, rel string) bool {
	in.statsMu.Lock()
	defer in.statsMu.Unlock()
	recorded, ok := in.stats[rel]
	if !ok || recorded.racy {
		return false
	}
	current := statResolutionInput(dir, rel)
	current.racy = false
	return recorded == current
}

func (in *resolutionInputs) noteStat(rel string, stat resolutionInputStat) {
	in.statsMu.Lock()
	defer in.statsMu.Unlock()
	if in.stats == nil {
		in.stats = make(map[string]resolutionInputStat)
	}
	in.stats[rel] = stat
}

// Both loaders consume one discovery walk. Only Exists escapes the load (for
// multi-target alias resolution); it always probes the working tree itself.
type resolutionTree struct {
	tsalias.Tree
	boundary gitstate.CheckoutBoundary
	root     string
	dir      *os.Root
	paths    []string
	reads    map[string]string
	stats    map[string]resolutionInputStat
	proof    *buildContentProof
	clock    func() time.Time
}

func (t *resolutionTree) Files(visit func(string)) {
	for _, rel := range t.paths {
		visit(rel)
	}
}

func (t *resolutionTree) Read(rel string) ([]byte, bool) {
	// Relative extends can name a path the discovery walk pruned.
	if t.boundary.NestedFile(rel) {
		return nil, false
	}
	if t.dir != nil {
		now := time.Now()
		if t.clock != nil {
			now = t.clock()
		}
		t.stats[rel] = statResolutionInputAt(t.dir, rel, now)
	}
	data, sum := readResolutionInput(t.dir, t.root, rel, t.proof)
	t.reads[rel] = sum
	return data, sum != "" && sum != absentContent
}

func readResolutionInput(dir *os.Root, root, rel string, proof *buildContentProof) ([]byte, string) {
	abs := filepath.Join(root, filepath.FromSlash(rel))
	if dir == nil {
		proof.record(abs, "")
		return nil, ""
	}
	data, err := dir.ReadFile(filepath.FromSlash(rel))
	var sum string
	switch {
	case err == nil:
		sum = gitstate.BlobSHA256(data)
	case errors.Is(err, os.ErrNotExist):
		sum = absentContent
	}
	proof.record(abs, sum)
	return data, sum
}

// A save of explicit files is not a discovery pass. Recheck every known input,
// and check each saved file's ancestors for a newly prepared project or alias
// scope. A directory event or explicit reconcile still discovers all roots.
// An input whose size and mtime are unchanged is not reread unless a content
// proof needs its bytes. A deleted or renamed point needs no walk: it changes
// resolution only if it was itself a known input, which the recheck catches,
// and its directory's candidates are checked like any other point's.
//
// Without a content proof, a save of a file no resolution input can name
// (a .go file in a mixed repository) skips the ancestor checks, and a
// repository with no Nuxt bindings or config skips the nuxt.config.*
// candidates. A config created beside such a file is noticed on the next
// JS/TS or config save instead. A newly saved input file always counts as a
// change, so its creation is recorded.
func (in *resolutionInputs) unchangedForPoints(root string, points []string, proof *buildContentProof) bool {
	if in == nil || len(points) == 0 {
		return false
	}
	byContent := proof.active()
	ownership := make(map[string]bool)
	type pointRel struct {
		rel       string
		ancestors bool
	}
	rels := make([]pointRel, 0, len(points))
	anyJSTS, anyRegular := false, false
	for _, point := range points {
		if point == "" {
			return false
		}
		if !filepath.IsAbs(point) {
			point = filepath.Join(root, point)
		}
		rel, err := filepath.Rel(root, point)
		if err != nil || !filepath.IsLocal(rel) {
			return false
		}
		if in.boundary.NestedDir(filepath.Dir(rel), ownership) {
			continue
		}
		info, err := os.Stat(point)
		if err != nil && !errors.Is(err, os.ErrNotExist) || err == nil && !info.Mode().IsRegular() {
			return false
		}
		slashRel := filepath.ToSlash(rel)
		isInput := nuxtimports.WorkingTreeVisits(slashRel)
		jsOrInput := isInput || closureJSTSPath(slashRel)
		if err == nil {
			anyRegular = true
		}
		anyJSTS = anyJSTS || jsOrInput
		if !byContent && err == nil && isInput {
			if _, known := in.reads[slashRel]; !known {
				return false // a new config or generated list
			}
		}
		rels = append(rels, pointRel{rel: rel, ancestors: byContent || jsOrInput})
	}
	if !byContent && len(in.reads) == 0 && !anyJSTS && anyRegular {
		// Nothing to recheck and no point any input could name.
		return true
	}
	confined, err := os.OpenRoot(root)
	if err != nil {
		return false
	}
	defer confined.Close()
	nuxtAware := byContent || in.nuxt != nil
	nuxtNames := nuxtimports.ConfigFileNames()
	for input, prior := range in.reads {
		// A new worktree marker can change ownership without touching the
		// config, so check it before trusting the file's cached stat.
		if in.boundary.NestedDir(filepath.Dir(filepath.FromSlash(input)), ownership) {
			return false
		}
		if !nuxtAware && slices.Contains(nuxtNames[:], path.Base(input)) {
			nuxtAware = true
		}
		if !byContent && prior != "" && in.statUnchanged(confined, input) {
			continue
		}
		stat := statResolutionInput(confined, input)
		if _, sum := readResolutionInput(confined, root, input, proof); sum == "" || prior != sum {
			return false
		}
		in.noteStat(input, stat) // touched, not changed
	}
	tsNames := tsalias.ConfigFileNames()
	names := append(tsNames[:], nuxtimports.GeneratedList)
	if nuxtAware {
		names = append(names, nuxtNames[:]...)
	}
	checked := map[string]bool{}
	for _, pr := range rels {
		if !pr.ancestors {
			continue
		}
		for dir := path.Dir(filepath.ToSlash(pr.rel)); !checked[dir]; dir = path.Dir(dir) {
			checked[dir] = true
			for _, name := range names {
				candidate := path.Join(dir, name)
				if _, known := in.reads[candidate]; known {
					continue
				}
				abs := filepath.Join(root, filepath.FromSlash(candidate))
				_, err := confined.Stat(filepath.FromSlash(candidate))
				if !errors.Is(err, os.ErrNotExist) {
					return false
				}
				proof.record(abs, absentContent)
			}
			if dir == "." {
				break
			}
		}
	}
	return true
}

// The durable digest lives in ts_alias_state. It covers every resolution
// input, Nuxt generated lists included, not only tsconfig aliases.
type aliasStateStore interface {
	TSAliasDigest(repo string) (string, error)
	SetTSAliasDigest(repo, digest string) error
}

// resolutionInputStore persists the inputs behind a certified digest so a
// warm restart can recheck them instead of walking the checkout.
type resolutionInputStore interface {
	TSAliasInputs(repo string) (map[string]string, error)
	SetTSAliasInputs(repo string, inputs map[string]string) error
}

// resolutionCallerInventory answers whether a repository may hold JS/TS callers.
type resolutionCallerInventory interface {
	MayHaveTSAliasCallers(ctx context.Context, repo string) (bool, error)
}

// resolutionDiscoveryWalks counts working-copy discovery walks per root; tests
// use it to prove a pass stayed off the walk.
var resolutionDiscoveryWalks sync.Map // root -> *atomic.Int64

func resolutionDiscoveryWalkCount(root string) int64 {
	if counter, ok := resolutionDiscoveryWalks.Load(root); ok {
		return counter.(*atomic.Int64).Load()
	}
	return 0
}

func discoverResolutionInputs(root string, proof *buildContentProof) (*resolutionInputs, error) {
	return discoverResolutionInputsWithClock(root, proof, nil)
}

func discoverResolutionInputsWithClock(root string, proof *buildContentProof, clock func() time.Time) (*resolutionInputs, error) {
	proof.noteUnboundedReader()
	counter, _ := resolutionDiscoveryWalks.LoadOrStore(root, new(atomic.Int64))
	counter.(*atomic.Int64).Add(1)
	dir, err := os.OpenRoot(root)
	if err != nil {
		return nil, err
	}
	defer dir.Close()
	t := newResolutionTree(root, dir, proof)
	t.clock = clock
	t.Tree.Files(func(rel string) { t.paths = append(t.paths, rel) })
	return t.load(), nil
}

func newResolutionTree(root string, dir *os.Root, proof *buildContentProof) *resolutionTree {
	return &resolutionTree{Tree: nuxtimports.WorkingTree(root), boundary: gitstate.NewCheckoutBoundary(root), root: root, dir: dir,
		reads: make(map[string]string), stats: make(map[string]resolutionInputStat), proof: proof}
}

// load runs both loaders over t.paths and digests every read they made.
func (t *resolutionTree) load() *resolutionInputs {
	aliases, missing := tsalias.LoadTreeMissing(t)
	current := &resolutionInputs{boundary: t.boundary, aliases: aliases, missingParents: missing, nuxt: nuxtimports.LoadTree(t), reads: t.reads, stats: t.stats}
	h := newFingerprintHasher()
	for _, rel := range slices.Sorted(maps.Keys(current.reads)) {
		writeFingerprintString(h, rel)
		writeFingerprintString(h, current.reads[rel])
	}
	current.digest = hex.EncodeToString(h.Sum(nil))
	return current
}

// restoreResolutionInputs rebuilds the inputs recorded beside digest without
// walking the checkout. It replays the walk over the recorded paths the walk
// would visit, and returns nil unless every recorded input still has its
// recorded content and the replay reproduces digest exactly.
func restoreResolutionInputs(root, digest string, recorded map[string]string) *resolutionInputs {
	if digest == "" || len(recorded) == 0 {
		return nil
	}
	dir, err := os.OpenRoot(root)
	if err != nil {
		return nil
	}
	defer dir.Close()
	t := newResolutionTree(root, dir, nil)
	var visits []string
	for rel, want := range recorded {
		if want == "" || t.boundary.NestedFile(rel) {
			return nil // never replay an unreadable input or a different checkout's scope
		}
		if _, got := readResolutionInput(dir, root, rel, nil); got != want {
			return nil
		}
		if nuxtimports.WorkingTreeVisits(rel) {
			visits = append(visits, rel)
		}
	}
	// A clean census cannot see an ignored generator output. The walk visits
	// the generated import list beside every Nuxt config once its directory
	// exists, so one that appeared since the record forces the walk.
	nuxtNames := nuxtimports.ConfigFileNames()
	for rel := range recorded {
		if !slices.Contains(nuxtNames[:], path.Base(rel)) {
			continue
		}
		candidate := path.Join(path.Dir(rel), nuxtimports.GeneratedList)
		if _, known := recorded[candidate]; known {
			continue
		}
		if _, err := dir.Stat(filepath.FromSlash(candidate)); !errors.Is(err, os.ErrNotExist) {
			return nil
		}
	}
	slices.SortFunc(visits, func(a, b string) int {
		switch {
		case tsalias.WalkOrderLess(a, b):
			return -1
		case tsalias.WalkOrderLess(b, a):
			return 1
		}
		return 0
	})
	t.paths = visits
	current := t.load()
	if current.digest != digest {
		return nil
	}
	return current
}

type resolutionCompletion struct {
	inputs                *resolutionInputs
	success               bool
	failed                []string // absolute paths; empty on a failure of unknown extent
	dropped               []string // graph paths from partially applied invalidation reindexes requiring re-extraction
	retryResolveFiles     []string // graph paths from refused binding writes retried by resolution without re-extraction
	retryScoped           bool     // true when pendingResolutionRetry and failed hold all that a refused or stopped pass left
	alwaysSuppressRefusal bool     // true on full index / eviction: suppress post-parse ErrReindexWriteRefused while surfacing DB invalidation errors
	returnRefusal         bool     // true on watcher point/storm retry and forced single-file ReresolveFile
	catchupErr            error    // interrupted whole-pass or refused-write catch-up error
	warm                  bool
	frontier              []string // nil means a deferred full build
	vanished              []string // removed names that the file frontier cannot enumerate
	// The fields below are guarded by resolutionMu. A mutation that overtook
	// this pending warmup holds its certificate until it finishes. claimed
	// records that a shared resolve picked the warmup up and is running;
	// resolved that it completed while the mutation held the certificate,
	// abandoned that it failed.
	overtaken bool
	claimed   bool
	resolved  bool
	abandoned bool
}

type resolutionRetry struct {
	inputs     *resolutionInputs
	files      map[string]bool // relative paths; nil means the pass did not complete discovery
	scopedOnly bool            // true when created solely by a scoped refusal on already-certified inputs
	// parked is true when it only stands for work that a later catch-up does
	// anyway: one that a watcher hold left behind (catchup_carry.go), or the
	// incoming backlog.
	parked bool
}

// persistedInputsStamp identifies an inputs record this indexer wrote or
// restored: the concrete SQLite store, its view generation and the digest.
type persistedInputsStamp struct {
	sqlite  *store_sqlite.Store
	viewGen int64
	digest  string
}

func storeViewGen(s any) int64 {
	if vg, ok := s.(interface{ ViewGeneration() int64 }); ok {
		return vg.ViewGeneration()
	}
	return 0
}

// sqliteStoreIdentity is the SQLite store behind s, or nil for a store with
// none (which is then never trusted to hold an unchanged record).
func sqliteStoreIdentity(s any) *store_sqlite.Store {
	if id, ok := s.(interface{ SQLiteStoreIdentity() *store_sqlite.Store }); ok {
		return id.SQLiteStoreIdentity()
	}
	return nil
}

// hasPersistedInputs reports whether store already holds the inputs record
// of digest, written or restored by this indexer.
func (idx *Indexer) hasPersistedInputs(store any, digest string) bool {
	cur := sqliteStoreIdentity(store)
	if cur == nil || digest == "" {
		return false
	}
	prev := idx.persistedInputs.Load()
	return prev != nil && prev.sqlite == cur && prev.viewGen == storeViewGen(store) && prev.digest == digest
}

func (idx *Indexer) notePersistedInputs(store any, digest string) {
	if cur := sqliteStoreIdentity(store); cur != nil && digest != "" {
		idx.persistedInputs.Store(&persistedInputsStamp{sqlite: cur, viewGen: storeViewGen(store), digest: digest})
	}
}

// resetResolutionStamps forgets what this indexer knows about the stored
// inputs record and the warm inert certificate.
func (idx *Indexer) resetResolutionStamps() {
	idx.persistedInputs.Store(nil)
	idx.warmInertResolution.Store(false)
}

func (idx *Indexer) resolutionStore() aliasStateStore {
	s, _ := idx.graph.(aliasStateStore)
	return s
}

// A clean source census does not cover ignored generator outputs. Recheck the
// inputs recorded beside the digest first, and walk only when that fails.
func (idx *Indexer) censusResolutionCurrent(root string) bool {
	if idx.manifestTree().sourced() {
		return true
	}
	if restored := idx.restoreCertifiedResolution(root); restored != nil {
		idx.appliedResolution.Store(restored)
		idx.warmInertResolution.Store(false)
		cacheResolutionInputs(root, restored)
		return true
	}
	certified := ""
	if store := idx.resolutionStore(); store != nil {
		stored, err := store.TSAliasDigest(idx.repoPrefix)
		if err != nil {
			return false
		}
		certified = stored
	} else if prior := idx.appliedResolution.Load(); prior != nil {
		certified = prior.digest
	}
	switch certified {
	case "":
		return false // a refused write or failed pass cleared the fence
	case inertResolutionDigest:
		// The last pass consumed no inputs. It still holds unless something
		// now consumes them; a walk could never reproduce this digest.
		// appliedResolution stays nil: fileMtimeMatches must not read it.
		needed, err := idx.resolutionPassNeeded(root, false, nil)
		current := err == nil && !needed
		idx.warmInertResolution.Store(current)
		return current
	}
	current, err := discoverResolutionInputs(root, nil)
	if err != nil || current.digest != certified {
		return false
	}
	idx.warmInertResolution.Store(false)
	idx.appliedResolution.Store(current)
	cacheResolutionInputs(root, current)
	return true
}

// restoreCertifiedResolution rebuilds the certified inputs from the record
// beside the digest, or returns nil when the store has none or they moved.
func (idx *Indexer) restoreCertifiedResolution(root string) *resolutionInputs {
	store := idx.resolutionStore()
	inputStore, ok := store.(resolutionInputStore)
	if !ok {
		return nil
	}
	stored, err := store.TSAliasDigest(idx.repoPrefix)
	if err != nil || stored == "" {
		return nil
	}
	recorded, err := inputStore.TSAliasInputs(idx.repoPrefix)
	if err != nil {
		return nil
	}
	restored := restoreResolutionInputs(root, stored, recorded)
	if restored != nil {
		idx.notePersistedInputs(inputStore, restored.digest)
	}
	return restored
}

func (idx *Indexer) refreshResolutionInputs(root string, points ...string) (*resolutionInputs, error) {
	return idx.refreshResolutionInputsFor(root, false, points...)
}

// resolutionPassNeeded reports whether a working-copy mutation can consume or
// change a resolution input. Without a JS/TS caller, a JS/TS or config path in
// scope, a known input, or unfinished resolution work, discovery is skipped; a
// lookup a later parse makes still loads the inputs lazily.
func (idx *Indexer) resolutionPassNeeded(root string, scopeHasJSTS bool, points []string) (bool, error) {
	if applied := idx.appliedResolution.Load(); scopeHasJSTS || applied != nil && !applied.inert() {
		return true, nil
	}
	idx.resolutionMu.Lock()
	pending := idx.warmResolution != nil && !idx.warmResolution.inputs.inert()
	idx.resolutionMu.Unlock()
	if retry := idx.resolutionRetry; pending || retry != nil && !retry.inputs.inert() || idx.resolutionInputsChanged {
		return true, nil
	}
	cached := cachedResolutionInputs(root)
	for _, p := range points {
		if p == "" {
			continue // the full index decides through scopeHasJSTS
		}
		if !filepath.IsAbs(p) {
			p = filepath.Join(root, p)
		}
		if closureJSTSPath(p) || resolutionInputName(filepath.Base(p)) {
			return true, nil
		}
		if rel, err := filepath.Rel(root, p); err == nil && cached != nil {
			if _, known := cached.reads[filepath.ToSlash(rel)]; known {
				return true, nil
			}
		}
	}
	if inv, ok := idx.graph.(resolutionCallerInventory); ok {
		return inv.MayHaveTSAliasCallers(context.Background(), idx.repoPrefix)
	}
	return idx.hasResolutionCallers(), nil
}

// resolutionInputName reports whether a file name can be a resolution input.
func resolutionInputName(name string) bool {
	if tsalias.IsConfigFileName(name) || name == path.Base(nuxtimports.GeneratedList) {
		return true
	}
	names := nuxtimports.ConfigFileNames()
	return slices.Contains(names[:], name)
}

// refreshResolutionInputsFor is refreshResolutionInputs for a pass that
// already knows whether its scope admitted a JS/TS file (the full index).
func (idx *Indexer) refreshResolutionInputsFor(root string, scopeHasJSTS bool, points ...string) (*resolutionInputs, error) {
	if idx.manifestTree().sourced() {
		return nil, nil
	}
	if _, delta := idx.graph.(*graph.DeltaWriter); !delta {
		needed, err := idx.resolutionPassNeeded(root, scopeHasJSTS, points)
		if err != nil {
			return nil, err
		}
		if !needed {
			// Certify the gated pass like any other, so a refused write in it
			// still clears the fence; lookups stay lazy (no active inputs).
			idx.resolutionInputsUncertified = false
			return inertResolutionInputs(), nil
		}
	}
	if _, delta := idx.graph.(*graph.DeltaWriter); delta {
		// The delta planner pinned the inputs and refused a changed policy.
		// It does not certify a rebind for the checkout.
		if idx.deltaResolution != nil {
			idx.activeResolution.Store(idx.deltaResolution)
		}
		return idx.deltaResolution, nil
	}
	idx.resolutionMu.Lock()
	pending := idx.warmResolution
	if pending != nil && pending.abandoned {
		// Warmup's shared resolve failed, so this mutation cannot wait for it
		// to certify; recover exactly as after a restart.
		idx.resolutionRetry = &resolutionRetry{inputs: pending.inputs}
		idx.warmResolution = nil
		pending = nil
	}
	idx.resolutionMu.Unlock()
	prior := idx.appliedResolution.Load()
	retry := idx.resolutionRetry
	if retry != nil {
		prior = retry.inputs
	} else if pending != nil {
		// A new mutation overtook deferred warmup. Its inputs stay the prior,
		// so only a change to them widens this pass.
		prior = pending.inputs
	}
	if prior.inert() {
		prior = nil // nothing was read; compare against the stored digest
	}
	idx.resolutionInputsChanged = retry != nil && retry.files == nil
	idx.resolutionAffected = nil
	current := prior
	if current == nil {
		// A new indexer for a checkout another build already scanned. Recheck
		// those inputs by content rather than scanning the whole tree again.
		current = cachedResolutionInputs(root)
	}
	if !current.unchangedForPoints(root, points, idx.contentProof) {
		var err error
		current, err = discoverResolutionInputs(root, idx.contentProof)
		if err != nil {
			return nil, err
		}
		if prior != nil && prior.digest != current.digest {
			changed := prior.changesTo(current)
			if changed != nil {
				idx.resolutionInputsChanged = true
				// Warmup and interrupted passes may still owe bindings outside
				// the changed scopes. The direct full index also lacks the
				// incremental pass's reverse walk through re-exported values.
				if pending == nil && retry == nil && len(points) > 0 && points[0] != "" {
					idx.resolutionAffected = changed
				}
			}
		}
	}
	if store := idx.resolutionStore(); store != nil && prior == nil {
		stored, err := store.TSAliasDigest(idx.repoPrefix)
		if err != nil {
			return nil, err
		}
		if stored != current.digest {
			// A brand new scoped index has no callers to repair. Only
			// widen the request when this graph already owns JS/TS files.
			idx.resolutionInputsChanged = stored != "" || idx.hasResolutionCallers()
		}
	}
	cacheResolutionInputs(root, current)
	if pending != nil {
		idx.resolutionMu.Lock()
		switch {
		case idx.warmResolution != pending:
			pending = nil // warmup finished meanwhile
		case idx.resolutionInputsChanged:
			// This pass rebinds every JS/TS caller itself; warmup cannot
			// certify the inputs it was started with.
			idx.warmResolution = nil
			pending = nil
		default:
			// Warmup's shared resolve certifies these inputs once this
			// mutation has finished too.
			pending.inputs = current
			pending.overtaken = true
		}
		idx.resolutionMu.Unlock()
	}
	// A pending warmup leaves these inputs uncertified, unless a mutation
	// that overtook it earlier has certified them itself.
	uncertifiedWarmup := pending != nil && !pending.inputs.inert()
	if applied := idx.appliedResolution.Load(); uncertifiedWarmup && applied != nil && applied.digest == current.digest {
		uncertifiedWarmup = false
	}
	idx.resolutionInputsUncertified = idx.resolutionInputsChanged || (retry != nil && !retry.scopedOnly && !retry.inputs.inert()) ||
		uncertifiedWarmup
	if !current.inert() {
		idx.warmInertResolution.Store(false)
	}
	idx.activeResolution.Store(current)
	return current, nil
}

// Invalidate the certificate before binding rows can be replaced. A deferred
// resolver can leave a gap even when the input bytes themselves did not change.
func (idx *Indexer) fenceResolutionWrites(inputs *resolutionInputs, bindingWrites bool) error {
	if inputs == nil || (!idx.resolutionInputsChanged && !bindingWrites) {
		return nil
	}
	return idx.invalidateResolutionDigest()
}

// ensureResolutionFenced fences the batch's resolution inputs once, before
// the first binding write of a mutation whose fence was deferred. Nil-safe; a
// batch without inputs has nothing to certify.
func (idx *Indexer) ensureResolutionFenced(batch *reparsePendingEnrichmentBatch) error {
	if batch == nil || batch.resolutionFenced || batch.resolution.inputs == nil {
		return nil
	}
	if err := idx.fenceResolutionWrites(batch.resolution.inputs, true); err != nil {
		return err
	}
	batch.resolutionFenced = true
	return nil
}

// catchupNeedsFence reports whether a deferred resolution fence must land
// before a watcher's resolver catch-up: whether the catch-up may rebind a
// JS/TS caller (a carried retry or whole-repo pass, a vanished name, a JS/TS
// file in its frontier, or callers the reparse parked). A batch that already
// fenced, or has no inputs to certify, needs none.
func catchupNeedsFence(batch *reparsePendingEnrichmentBatch, carriedRetry, wholeRepo bool, frontier []string, vanished int) bool {
	if batch == nil || batch.resolutionFenced || batch.resolution.inputs == nil {
		return false
	}
	return carriedRetry || wholeRepo || vanished > 0 || slices.ContainsFunc(frontier, closureJSTSPath) ||
		len(batch.npmConsumerFiles) > 0 || len(batch.renamedRequireCallers) > 0 || len(batch.bindingCallers) > 0
}

// certifiesAtRefFacts reports whether a catch-up whose last binding write is
// its ref-facts refresh may certify the batch's inputs in that same
// transaction (store_sqlite ReplaceRefFactsForFilesAndCertify): the batch
// fenced, everything it parsed and resolved succeeded, and nothing is left
// that finishResolutionPass would withhold certification for. Callers add
// what only they know (no later resolver pass, no semantic providers).
func (idx *Indexer) certifiesAtRefFacts(batch *reparsePendingEnrichmentBatch) (*store_sqlite.Store, bool) {
	if batch == nil || !batch.resolutionFenced {
		return nil, false
	}
	work := batch.resolution
	if work.warm || !work.success || len(work.failed) > 0 || len(work.dropped) > 0 || work.catchupErr != nil ||
		work.inputs == nil || work.inputs.digest == "" || batch.resolutionWriteRefused() {
		return nil, false
	}
	if idx.resolutionInputsChanged || idx.resolutionRetry != nil || idx.owesResolution() || idx.warmupPending() {
		return nil, false
	}
	store, ok := idx.graph.(*store_sqlite.Store)
	if !ok || !idx.hasPersistedInputs(store, work.inputs.digest) {
		return nil, false
	}
	return store, true
}

// semanticRunsOnWatch reports whether a watcher catch-up runs semantic
// enrichment after its ref facts, which can still rebind.
func (idx *Indexer) semanticRunsOnWatch() bool {
	return idx.semanticMgr != nil && idx.semanticMgr.Enabled() && idx.semanticMgr.HasProviders()
}

// defersResolutionFence reports whether a mutation may leave its fence to
// the first binding write: a deferred watcher catch-up on a concrete SQLite
// store, with inputs unchanged and no whole-pass retry outstanding. Semantic
// enrichment can rewrite bindings on any save without a catch-up gate of its
// own, so a repository that enriches fences up front.
func (idx *Indexer) defersResolutionFence(batch *reparsePendingEnrichmentBatch, inputs *resolutionInputs) bool {
	if batch == nil || !batch.deferResolverCatchup || inputs == nil || idx.resolutionInputsChanged || idx.resolutionRetry != nil ||
		idx.semanticRunsOnWatch() {
		return false
	}
	_, concrete := idx.graph.(*store_sqlite.Store)
	return concrete
}

// foldsResolutionFence reports whether the next eviction of this batch
// should clear the alias digest in its own transaction instead.
func (idx *Indexer) foldsResolutionFence(batch *reparsePendingEnrichmentBatch) (*store_sqlite.Store, bool) {
	if batch == nil || batch.resolutionFenced || batch.resolution.inputs == nil {
		return nil, false
	}
	store, ok := idx.graph.(*store_sqlite.Store)
	return store, ok
}

// noteFoldedResolutionFence is the in-memory half of a fence folded into
// an eviction (fenceResolutionWrites' invalidateResolutionDigest).
func (idx *Indexer) noteFoldedResolutionFence(batch *reparsePendingEnrichmentBatch) {
	idx.warmInertResolution.Store(false)
	idx.appliedResolution.Store(nil)
	batch.resolutionFenced = true
}

func (idx *Indexer) invalidateResolutionDigest() error {
	idx.warmInertResolution.Store(false)
	if store := idx.resolutionStore(); store != nil {
		if err := store.SetTSAliasDigest(idx.repoPrefix, ""); err != nil {
			return err
		}
	}
	idx.appliedResolution.Store(nil)
	return nil
}

func (idx *Indexer) hasResolutionCallers() bool {
	var repos []string
	if idx.repoPrefix != "" {
		repos = []string{idx.repoPrefix}
	}
	for file := range graph.FileNodeIdentitiesSeq(idx.graph, repos) {
		if file.RepoPrefix == idx.repoPrefix && closureJSTSPath(file.FilePath) {
			return true
		}
	}
	return false
}

var resolutionCache = struct {
	sync.Mutex
	byRoot  map[string]*resolutionInputs
	loading map[string]*resolutionLoad
}{byRoot: make(map[string]*resolutionInputs), loading: make(map[string]*resolutionLoad)}

// resolutionLoad is one in-flight discovery walk; later callers for the same
// root wait for it instead of walking again.
type resolutionLoad struct {
	done   chan struct{}
	inputs *resolutionInputs
}

// workingResolutionInputs walks outside the cache lock, so a cold walk of one
// checkout never stalls lookups or saves in another.
func workingResolutionInputs(root string, proof *buildContentProof) *resolutionInputs {
	resolutionCache.Lock()
	inputs := resolutionCache.byRoot[root]
	if inputs == nil {
		load := resolutionCache.loading[root]
		if load == nil {
			load = &resolutionLoad{done: make(chan struct{})}
			resolutionCache.loading[root] = load
			resolutionCache.Unlock()
			discovered, err := discoverResolutionInputs(root, proof)
			resolutionCache.Lock()
			if err == nil {
				load.inputs = discovered
				if resolutionCache.byRoot[root] == nil {
					resolutionCache.byRoot[root] = discovered
				}
			}
			delete(resolutionCache.loading, root)
			resolutionCache.Unlock()
			close(load.done)
			if err != nil {
				return &resolutionInputs{}
			}
			return discovered
		}
		resolutionCache.Unlock()
		<-load.done
		if inputs = load.inputs; inputs == nil {
			return &resolutionInputs{}
		}
	} else {
		resolutionCache.Unlock()
	}
	if proof.active() {
		for rel, sum := range inputs.reads {
			proof.record(filepath.Join(root, filepath.FromSlash(rel)), sum)
		}
	}
	return inputs
}

// missingParentsOf lists the extended configs the tree of this build lacks and
// a JS/TS file the plan writes would look its aliases up in. It reads the inputs the
// build's resolution loaded and loads none itself: a pass that never asked for
// them resolved nothing through a config.
func (idx *Indexer) missingParentsOf(plan buildPlan) []tsalias.MissingParent {
	inputs := idx.deltaResolution
	if idx.contentSrc.Load() != nil {
		idx.resolutionMu.Lock()
		inputs = idx.sourceResolution
		idx.resolutionMu.Unlock()
	}
	if inputs == nil {
		return nil
	}
	var out []tsalias.MissingParent
	for _, missing := range inputs.missingParents {
		if slices.ContainsFunc(plan.indexed, func(rel string) bool {
			_, readOnly := plan.declared[rel]
			return !readOnly && closureJSTSPath(rel) && inputs.aliases.Misses(missing, rel)
		}) {
			out = append(out, missing)
		}
	}
	return out
}

// treeLacksExtendedConfig reports whether an index of the whole committed tree
// would be marked with graphview.ReasonExtendedConfigMissing: whether one of its
// JS/TS files looks its aliases up in a config whose parent the tree lacks.
// A gitignored generated parent the main checkout holds is not lacking.
func treeLacksExtendedConfig(ctx context.Context, repoDir, treeOID string) (bool, error) {
	src, err := source.NewGitTreeSource(ctx, repoDir, treeOID)
	if err != nil {
		return false, err
	}
	defer src.Close() //nolint:errcheck // the source is read-only; a close failure cannot lose work
	tree := sourceManifestTree{rootPath: repoDir, src: src}
	aliases, missing := tsalias.LoadTreeMissing(committedAliasTree(tree).tree)
	lacks := false
	tree.Files(func(rel string) {
		lacks = lacks || closureJSTSPath(rel) && slices.ContainsFunc(missing, func(parent tsalias.MissingParent) bool {
			return aliases.Misses(parent, rel)
		})
	})
	return lacks, ctx.Err()
}

func resolutionInputsForTree(tree manifestTree) *resolutionInputs {
	if tree.sourced() {
		reading := committedAliasTree(tree)
		aliases, missing := tsalias.LoadTreeMissing(reading.tree)
		inputs := &resolutionInputs{aliases: aliases, missingParents: missing, nuxt: nuxtimports.LoadTree(reading.tree)}
		inputs.generated = reading.generated
		return inputs
	}
	proven, _ := tree.(provenManifestTree)
	return workingResolutionInputs(tree.root(), proven.proof)
}

// checkoutResolutionInputs rechecks the cached inputs against the changed
// paths, and discovers them again only when that cannot prove them unchanged.
func checkoutResolutionInputs(root string, proof *buildContentProof, points []string) (*resolutionInputs, error) {
	if cached := cachedResolutionInputs(root); cached.unchangedForPoints(root, points, proof) {
		return cached, nil
	}
	current, err := discoverResolutionInputs(root, proof)
	if err != nil {
		return nil, err
	}
	cacheResolutionInputs(root, current)
	return current, nil
}

func cachedResolutionInputs(root string) *resolutionInputs {
	resolutionCache.Lock()
	defer resolutionCache.Unlock()
	return resolutionCache.byRoot[root]
}

func invalidateResolutionInputs(root string) {
	resolutionCache.Lock()
	delete(resolutionCache.byRoot, root)
	resolutionCache.Unlock()
}

func cacheResolutionInputs(root string, current *resolutionInputs) {
	resolutionCache.Lock()
	resolutionCache.byRoot[root] = current
	resolutionCache.Unlock()
}

// resolutionCertifiedFor reports whether inputs are the policy the graph was
// last certified against, in memory or durably. Call it before
// fenceResolutionWrites clears the in-memory certificate.
func (idx *Indexer) resolutionCertifiedFor(inputs *resolutionInputs) bool {
	if inputs == nil || idx.resolutionInputsChanged || idx.resolutionRetry != nil {
		return false
	}
	if applied := idx.appliedResolution.Load(); applied != nil {
		return applied.digest == inputs.digest
	}
	store := idx.resolutionStore()
	if store == nil {
		return false
	}
	stored, err := store.TSAliasDigest(idx.repoPrefix)
	return err == nil && stored != "" && stored == inputs.digest
}

// hasUncertifiedInputChange reports whether the current or pending pass has an
// uncertified tsconfig/Nuxt input change (distinct from a scoped binding-write
// refusal on an already-certified checkout or a Go-only inert retry).
func (idx *Indexer) hasUncertifiedInputChange() bool {
	return idx.resolutionInputsChanged || idx.resolutionInputsUncertified ||
		(idx.resolutionRetry != nil && !idx.resolutionRetry.scopedOnly && !idx.resolutionRetry.inputs.inert())
}

func (idx *Indexer) finishResolutionPass(work resolutionCompletion) (passErr error) {
	hadUncertifiedInputs := idx.hasUncertifiedInputChange()
	shouldSuppressRefusal := len(work.dropped) == 0 &&
		isReindexWriteRefused(work.catchupErr) &&
		(work.alwaysSuppressRefusal || (!work.returnRefusal && !hadUncertifiedInputs))
	if dropped := work.dropped; len(dropped) > 0 {
		if work.inputs == nil {
			// A forced re-resolve or non-JS eviction is not an input pass.
			// Merge its drops with any unfinished retry rather than replacing it.
			work.inputs, work.success = idx.appliedResolution.Load(), true
			if retry := idx.resolutionRetry; retry != nil {
				work.inputs, work.success = retry.inputs, retry.files != nil
				for rel := range retry.files {
					work.failed = append(work.failed, filepath.Join(idx.rootPath, filepath.FromSlash(rel)))
				}
			}
		}
		// Preserve a failure of unknown extent. Otherwise retry only callers
		// whose invalidation might have been dropped. Restart sees the fence.
		if work.success || len(work.failed) > 0 {
			for _, file := range dropped {
				if rel, owned := idx.graphPathRelKey(file); owned {
					work.failed = append(work.failed, filepath.Join(idx.rootPath, filepath.FromSlash(rel)))
				}
			}
		}
		work.success, work.warm = false, false
		passErr = fmt.Errorf("%w: binding write did not apply; %d caller edges need retry", resolver.ErrReindexWriteRefused, len(dropped))
		// Non-JS callers can fail outside the input-change preflight.
		passErr = errors.Join(passErr, idx.invalidateResolutionDigest())
	}
	if work.catchupErr != nil {
		work.success, work.warm = false, false
		if !work.retryScoped {
			work.failed = nil
		}
		invErr := idx.invalidateResolutionDigest()
		if shouldSuppressRefusal {
			passErr = errors.Join(passErr, invErr)
		} else {
			passErr = errors.Join(passErr, work.catchupErr, invErr)
		}
	}
	if work.inputs == nil && len(work.dropped) == 0 {
		return passErr
	}
	prior := idx.appliedResolution.Load()
	pendingRetry := idx.owesResolution()
	needsStamp := prior == nil || work.inputs == nil || prior.digest != work.inputs.digest || idx.resolutionRetry != nil || idx.resolutionInputsChanged || pendingRetry
	idx.resolutionInputsChanged = false
	idx.resolutionAffected = nil
	idx.resolutionInputsUncertified = false
	if !work.warm {
		defer idx.unpinResolution()
	}
	if !needsStamp && !work.warm && passErr == nil {
		idx.releaseOvertakenWarmup(work.success)
		return nil
	}
	if !work.success {
		retry := &resolutionRetry{inputs: work.inputs}
		if len(work.failed) != 0 {
			retry.files = make(map[string]bool, len(work.failed))
			for _, file := range work.failed {
				retry.files[idx.relKey(file)] = true
			}
		} else if work.retryScoped && len(work.dropped) == 0 {
			// Scoped binding-write refusal is already captured in pendingResolutionRetry;
			// keep inputs pinned without forcing disk re-extraction of unchanged files,
			// while leaving the durable digest empty for restart recovery.
			if prev := idx.resolutionRetry; prev != nil && prev.files != nil {
				retry.files = prev.files
			} else {
				retry.files = map[string]bool{}
			}
			retry.scopedOnly = !hadUncertifiedInputs
		}
		idx.resolutionRetry = retry
		idx.appliedResolution.Store(nil)
	} else if !work.warm && pendingRetry {
		// Step 3 overflow or refusal left pending resolution retries queued;
		// withhold certification without widening the next save to full-repo scan.
		invErr := idx.invalidateResolutionDigest()
		files := map[string]bool{}
		if prev := idx.resolutionRetry; prev != nil && prev.files != nil {
			files = prev.files
		}
		idx.resolutionRetry = &resolutionRetry{inputs: work.inputs, files: files, scopedOnly: !hadUncertifiedInputs,
			parked: !hadUncertifiedInputs && len(files) == 0 && !idx.hasPendingResolutionRetry()}
		idx.appliedResolution.Store(nil)
		return errors.Join(passErr, invErr)
	} else {
		idx.resolutionRetry = nil
	}
	if work.warm {
		idx.resolutionMu.Lock()
		if prev := idx.warmResolution; prev != nil && !prev.resolved && work.frontier != nil {
			// The shared resolve still owes the warmup this pass overtook.
			if prev.frontier == nil {
				work.frontier = nil
			} else {
				work.frontier = appendUniqueSorted(work.frontier, prev.frontier...)
				work.vanished = appendUniqueSorted(work.vanished, prev.vanished...)
			}
		}
		idx.warmResolution = &work
		idx.resolutionMu.Unlock()
		return nil
	}
	if !work.success {
		return passErr
	}
	if idx.releaseOvertakenWarmup(true) {
		return passErr
	}
	if err := idx.stampResolution(work.inputs); err != nil {
		idx.resolutionRetry = &resolutionRetry{inputs: work.inputs}
		return err
	}
	return nil
}

// releaseOvertakenWarmup ends a mutation's hold on the pending warmup it
// overtook. A mutation that left work to retry keeps the hold, so warmup
// cannot certify past it. It reports whether the certificate stays with
// warmup's shared resolve, so that the mutation must not certify.
func (idx *Indexer) releaseOvertakenWarmup(succeeded bool) bool {
	idx.resolutionMu.Lock()
	defer idx.resolutionMu.Unlock()
	warm := idx.warmResolution
	if warm == nil || !warm.overtaken || !succeeded {
		return false
	}
	warm.overtaken = false
	if warm.resolved {
		idx.warmResolution = nil
		return false
	}
	// This mutation settled the retry warmup may have recorded.
	warm.success = true
	// A shared resolve that claimed warmup certifies once it finishes. One
	// that failed certifies nothing: its retry does, or the next mutation,
	// which rebinds every caller. With neither, no resolve is running for
	// this warmup, so the mutation certifies; warmup stays pending for the
	// resolve that still owes its frontier and certifies again after it.
	return warm.claimed || warm.abandoned
}

// unpinResolution drops the inputs a finished mutation resolved against. A
// warmup that is still pending keeps its own pinned: its shared resolve must
// bind against the inputs it certifies, not against what the checkout holds
// by then.
func (idx *Indexer) unpinResolution() {
	idx.resolutionMu.Lock()
	defer idx.resolutionMu.Unlock()
	var pinned *resolutionInputs
	if warm := idx.warmResolution; warm != nil && !warm.inputs.inert() {
		pinned = warm.inputs
	}
	idx.activeResolution.Store(pinned)
}

// warmupPending reports whether a deferred warmup has yet to certify.
func (idx *Indexer) warmupPending() bool {
	idx.resolutionMu.Lock()
	defer idx.resolutionMu.Unlock()
	return idx.warmResolution != nil
}

// stampResolution certifies inputs. The input record goes first: a crash
// before the digest write leaves the digest cleared, so the record is never
// trusted on its own.
func (idx *Indexer) stampResolution(inputs *resolutionInputs) error {
	if store := idx.resolutionStore(); store != nil {
		// An unchanged record this indexer already wrote is not rewritten.
		if inputStore, ok := store.(resolutionInputStore); ok && !idx.hasPersistedInputs(inputStore, inputs.digest) {
			if err := inputStore.SetTSAliasInputs(idx.repoPrefix, inputs.reads); err != nil {
				return err
			}
			idx.notePersistedInputs(inputStore, inputs.digest)
		}
		if err := store.SetTSAliasDigest(idx.repoPrefix, inputs.digest); err != nil {
			return err
		}
	}
	if !inputs.inert() {
		idx.warmInertResolution.Store(false)
	}
	idx.appliedResolution.Store(inputs)
	return nil
}

// changesTo returns nil for a byte-only edit. Compare the nearest policies on
// both sides so a new shadow or a removed scope exposing its parent counts,
// but an unchanged child never inherits its parent's invalidation.
func (in *resolutionInputs) changesTo(next *resolutionInputs) func(string) bool {
	aliases := in.aliases.Changes(next.aliases)
	nuxt := in.nuxt.Changes(next.nuxt)
	if aliases == nil {
		return nuxt
	}
	return func(rel string) bool {
		return tsalias.ScopeAt(aliases, path.Dir(rel)) || nuxt != nil && nuxt(rel)
	}
}

func (idx *Indexer) inputsStaleForFile(rel string) bool {
	if idx.resolutionRetry != nil && idx.resolutionRetry.files[rel] {
		return true
	}
	return idx.resolutionInputsChanged && closureJSTSPath(rel) && (idx.resolutionAffected == nil || idx.resolutionAffected(rel))
}

// Capture the passes before the warm resolver starts, and claim them: a
// mutation that overtakes a claimed pass leaves the certificate to this
// resolve. A pass published later is not covered by it and stays unclaimed.
func (mi *MultiIndexer) warmResolutionPasses(scope map[string]struct{}) map[*Indexer]*resolutionCompletion {
	mi.mu.RLock()
	defer mi.mu.RUnlock()
	var pending map[*Indexer]*resolutionCompletion
	for prefix, idx := range mi.indexers {
		if _, ok := scope[prefix]; len(scope) > 0 && !ok {
			continue
		}
		idx.resolutionMu.Lock()
		work := idx.warmResolution
		if work != nil {
			work.claimed = true
		}
		idx.resolutionMu.Unlock()
		if work != nil {
			if pending == nil {
				pending = make(map[*Indexer]*resolutionCompletion)
			}
			pending[idx] = work
		}
	}
	return pending
}

func finishWarmResolutions(pending map[*Indexer]*resolutionCompletion) error {
	for idx, work := range pending {
		idx.resolutionMu.Lock()
		var err error
		if idx.warmResolution == work {
			if work.overtaken {
				// The mutation that overtook warmup certifies once it finishes.
				work.resolved = true
				work.abandoned = false
			} else {
				if work.success {
					err = idx.stampResolution(work.inputs)
				}
				if err == nil {
					idx.warmResolution = nil
					idx.activeResolution.Store(nil)
				}
			}
		}
		idx.resolutionMu.Unlock()
		if err != nil {
			return err
		}
	}
	return nil
}

// abandonWarmResolutions marks the passes whose shared resolve failed, so a
// mutation that overtakes one recovers by itself instead of waiting for a
// retry. A later shared resolve that succeeds still certifies them. A pass
// the resolve already completed is left alone: only its certificate is
// outstanding, and the mutation holding it issues that.
func abandonWarmResolutions(pending map[*Indexer]*resolutionCompletion) {
	for idx, work := range pending {
		idx.resolutionMu.Lock()
		if idx.warmResolution == work && !work.resolved {
			work.claimed = false
			work.abandoned = true
		}
		idx.resolutionMu.Unlock()
	}
}

// The direct full pass upserts raw extraction rows and resolves after every
// worker has finished. Remove each caller's old outgoing rows only once its
// replacement is ready. EvictFile would also remove other files' incoming
// edges, including ones already written by another worker.
func (idx *Indexer) removePriorAliasEdges(file string) {
	if file == "" {
		return
	}
	removePriorAliasEdgesBatch(idx.graph, []string{file})
}

func removePriorAliasEdgesBatch(store graph.Store, files []string) {
	if store == nil || len(files) == 0 {
		return
	}
	var ids []string
	var nodeFiles map[string]string
	{
		fileNodes := store.GetFileNodesByPaths(files)
		if len(fileNodes) == 0 {
			return
		}
		nodeFiles = make(map[string]string)
		for file, nodes := range fileNodes {
			if file == "" {
				continue
			}
			for _, n := range nodes {
				if n == nil || n.ID == "" {
					continue
				}
				if _, seen := nodeFiles[n.ID]; !seen {
					ids = append(ids, n.ID)
					nodeFiles[n.ID] = file
				}
			}
		}
	}
	if len(ids) == 0 {
		return
	}
	var prior []*graph.Edge
	for fromID, edges := range store.GetOutEdgesByNodeIDs(ids) {
		file := nodeFiles[fromID]
		if file == "" {
			continue
		}
		for _, e := range edges {
			if e != nil && e.FilePath == file {
				prior = append(prior, e)
			}
		}
	}
	graph.RemoveEdgesExact(store, prior)
}
