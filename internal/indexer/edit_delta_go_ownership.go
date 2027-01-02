package indexer

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"iter"
	"path"
	"sort"
	"strings"
	"sync"
	"time"

	"go.uber.org/zap"

	"github.com/zzet/gortex/internal/graph"
	"github.com/zzet/gortex/internal/resolver"
)

// The Go package ownership a delta's resolver consults is derived from the
// repository's Go file inventory (every Go file's directory) and the go.mod /
// go.work manifests above those directories. The inventory is what makes it
// expensive: the resolver's own factory feeds it a full-row scan of every file
// node in the repository, once per resolver pass, so a delta paid that scan
// twice (the catch-up and the affected-by pass) on every save.
//
// A delta's view is the immutable stack below plus the files it writes. The
// stack's inventory is therefore kept across deltas over the same stack (like
// the contract registry and the base projection cache), and each delta
// overlays its own change set as its view holds it. The manifests are still
// read from the delta's source on every delta, so an edited go.mod is never
// served stale. Within one delta the prepared lookup is shared by every pass:
// the delta's file set and source do not change between them.

type editDeltaGoInventoryEntry struct {
	key   string
	meta  editDeltaKeyMeta
	files []string // graph paths of the stack's Go files, sorted
	bytes int64
}

var editDeltaGoInventories struct {
	sync.Mutex
	entries []editDeltaGoInventoryEntry // most recent last
}

func cachedEditDeltaGoInventory(key string) ([]string, bool) {
	if editDeltaBudget.Limit() <= 0 {
		return nil, false
	}
	editDeltaGoInventories.Lock()
	defer editDeltaGoInventories.Unlock()
	for i := len(editDeltaGoInventories.entries) - 1; i >= 0; i-- {
		entry := editDeltaGoInventories.entries[i]
		if entry.key != key {
			continue
		}
		copy(editDeltaGoInventories.entries[i:], editDeltaGoInventories.entries[i+1:])
		editDeltaGoInventories.entries[len(editDeltaGoInventories.entries)-1] = entry
		return entry.files, true
	}
	return nil, false
}

func storeEditDeltaGoInventory(key string, files []string) {
	storeEditDeltaGoInventoryWithEvict(key, files, true)
}

func storeEditDeltaGoInventoryWithEvict(invKey string, files []string, allowEvict bool) {
	newBytes := estimateGoInventoryBytes(invKey, files)
	meta := parseEditDeltaKeyMeta(invKey)
	keepBaseKey := editDeltaBaseKeyFromScopeKey(invKey)
	limit := editDeltaBudget.Limit()
	if limit <= 0 {
		return
	}
	if newBytes > limit {
		if !allowEvict {
			return
		}
		editDeltaGoInventories.Lock()
		var oldBytes int64
		for i, entry := range editDeltaGoInventories.entries {
			if entry.key == invKey {
				oldBytes = entry.bytes
				copy(editDeltaGoInventories.entries[i:], editDeltaGoInventories.entries[i+1:])
				editDeltaGoInventories.entries[len(editDeltaGoInventories.entries)-1] = editDeltaGoInventoryEntry{}
				editDeltaGoInventories.entries = editDeltaGoInventories.entries[:len(editDeltaGoInventories.entries)-1]
				break
			}
		}
		editDeltaGoInventories.Unlock()
		if oldBytes > 0 {
			editDeltaBudget.Release(oldBytes)
		}
		return
	}
	if !editDeltaBudget.HasHeadroom(newBytes) {
		editDeltaGoInventories.Lock()
		if editDeltaBudget.Limit() <= 0 {
			editDeltaGoInventories.Unlock()
			return
		}
		need := newBytes
		for i, entry := range editDeltaGoInventories.entries {
			if entry.key != invKey {
				continue
			}
			oldBytes := entry.bytes
			if newBytes <= oldBytes {
				updated := editDeltaGoInventoryEntry{key: invKey, meta: meta, files: files, bytes: newBytes}
				copy(editDeltaGoInventories.entries[i:], editDeltaGoInventories.entries[i+1:])
				editDeltaGoInventories.entries[len(editDeltaGoInventories.entries)-1] = updated
				editDeltaGoInventories.Unlock()
				if diff := oldBytes - newBytes; diff > 0 {
					editDeltaBudget.Release(diff)
				}
				return
			}
			need = newBytes - oldBytes
			break
		}
		editDeltaGoInventories.Unlock()
		if allowEvict && need > 0 && !editDeltaBudget.HasHeadroom(need) && !editDeltaMetaInvalidated(meta) {
			evictEditDeltaForHeadroom(invKey, keepBaseKey, need, false)
		}
	}

	editDeltaGoInventories.Lock()
	defer editDeltaGoInventories.Unlock()
	if editDeltaBudget.Limit() <= 0 || editDeltaMetaInvalidated(meta) {
		return
	}
	idx := -1
	for i, entry := range editDeltaGoInventories.entries {
		if entry.key == invKey {
			idx = i
			break
		}
	}
	if idx >= 0 {
		oldBytes := editDeltaGoInventories.entries[idx].bytes
		if newBytes <= oldBytes {
			updated := editDeltaGoInventoryEntry{key: invKey, meta: meta, files: files, bytes: newBytes}
			copy(editDeltaGoInventories.entries[idx:], editDeltaGoInventories.entries[idx+1:])
			editDeltaGoInventories.entries[len(editDeltaGoInventories.entries)-1] = updated
			if diff := oldBytes - newBytes; diff > 0 {
				editDeltaBudget.Release(diff)
			}
			return
		}
		if editDeltaBudget.TryReserve(newBytes - oldBytes) {
			updated := editDeltaGoInventoryEntry{key: invKey, meta: meta, files: files, bytes: newBytes}
			copy(editDeltaGoInventories.entries[idx:], editDeltaGoInventories.entries[idx+1:])
			editDeltaGoInventories.entries[len(editDeltaGoInventories.entries)-1] = updated
			return
		}
		if !allowEvict {
			return
		}
		copy(editDeltaGoInventories.entries[idx:], editDeltaGoInventories.entries[idx+1:])
		editDeltaGoInventories.entries[len(editDeltaGoInventories.entries)-1] = editDeltaGoInventoryEntry{}
		editDeltaGoInventories.entries = editDeltaGoInventories.entries[:len(editDeltaGoInventories.entries)-1]
		editDeltaBudget.Release(oldBytes)
		return
	}
	if !allowEvict && len(editDeltaGoInventories.entries) >= editDeltaMaxStackEntries {
		return
	}
	if !editDeltaBudget.TryReserve(newBytes) {
		return
	}
	editDeltaGoInventories.entries = append(editDeltaGoInventories.entries, editDeltaGoInventoryEntry{
		key:   invKey,
		meta:  meta,
		files: files,
		bytes: newBytes,
	})
	for len(editDeltaGoInventories.entries) > editDeltaMaxStackEntries {
		oldest := editDeltaGoInventories.entries[0]
		copy(editDeltaGoInventories.entries, editDeltaGoInventories.entries[1:])
		editDeltaGoInventories.entries[len(editDeltaGoInventories.entries)-1] = editDeltaGoInventoryEntry{}
		editDeltaGoInventories.entries = editDeltaGoInventories.entries[:len(editDeltaGoInventories.entries)-1]
		editDeltaBudget.Release(oldest.bytes)
		editDeltaCacheEvictions.Add(1)
	}
}

// goInventoryOf lists the graph paths of the Go file nodes in nodes, sorted.
func goInventoryOf(nodes iter.Seq[*graph.Node]) []string {
	var files []string
	for node := range nodes {
		if node != nil && node.Kind == graph.KindFile && node.Language == "go" {
			files = append(files, node.FilePath)
		}
	}
	sort.Strings(files)
	return files
}

// editDeltaGoOwnership is one delta's ownership factory state.
type editDeltaGoOwnership struct {
	idx     *Indexer
	key     string
	changed []string // graph paths of the delta's change set
	// base is the stack's inventory, read from the delta's view before any
	// write when the cache does not hold it.
	base     []string
	baseHit  bool
	prepared map[string]resolver.GoPackageOwnershipLookup
	ready    bool
	calls    int // factory calls
	prepares int // lookups actually prepared
	// manifestChange is set when the change set holds a module or workspace
	// manifest: the ownership then depends on the working tree's manifests,
	// and neither reuses nor keeps a lookup across deltas.
	manifestChange bool
	reused         bool // the lookup came from an earlier delta
}

type editDeltaGoOwnershipLookupEntry struct {
	lookup map[string]resolver.GoPackageOwnershipLookup
	meta   editDeltaKeyMeta
}

// editDeltaGoOwnershipLookups keeps prepared ownership lookups across deltas.
// A lookup is a pure function of the Go file set (each file's directory) and
// the module and workspace manifests on the directories' ancestor chains,
// read from the checkout. Those are the commit's unless the change set holds
// one (then nothing is reused), so the key is the checkout root, the commit
// the checkout stands on (its HEAD, not the stack: consecutive edits stack
// generations but stand on one commit) and the exact file set. Preparing one reads a manifest candidate per directory
// ancestor from the working tree: about 15 ms per edit on this repository.
var editDeltaGoOwnershipLookups struct {
	sync.Mutex
	entries map[string]editDeltaGoOwnershipLookupEntry
	keys    []string
}

// editDeltaGoOwnershipLookupEntries bounds the kept lookups.
const editDeltaGoOwnershipLookupEntries = 16

func cachedEditDeltaGoOwnership(key string) (map[string]resolver.GoPackageOwnershipLookup, bool) {
	if editDeltaBudget.Limit() <= 0 {
		return nil, false
	}
	editDeltaGoOwnershipLookups.Lock()
	defer editDeltaGoOwnershipLookups.Unlock()
	v, ok := editDeltaGoOwnershipLookups.entries[key]
	if !ok {
		return nil, false
	}
	return v.lookup, true
}

func storeEditDeltaGoOwnership(key string, lookup map[string]resolver.GoPackageOwnershipLookup) {
	storeEditDeltaGoOwnershipWithMeta(key, editDeltaKeyMeta{}, lookup)
}

func storeEditDeltaGoOwnershipWithMeta(lookupKey string, meta editDeltaKeyMeta, lookup map[string]resolver.GoPackageOwnershipLookup) {
	if editDeltaBudget.Limit() <= 0 {
		return
	}
	editDeltaGoOwnershipLookups.Lock()
	defer editDeltaGoOwnershipLookups.Unlock()
	if editDeltaBudget.Limit() <= 0 || editDeltaMetaInvalidated(meta) {
		return
	}
	if editDeltaGoOwnershipLookups.entries == nil {
		editDeltaGoOwnershipLookups.entries = make(map[string]editDeltaGoOwnershipLookupEntry)
	}
	if _, ok := editDeltaGoOwnershipLookups.entries[lookupKey]; !ok {
		editDeltaGoOwnershipLookups.keys = append(editDeltaGoOwnershipLookups.keys, lookupKey)
	}
	editDeltaGoOwnershipLookups.entries[lookupKey] = editDeltaGoOwnershipLookupEntry{
		lookup: lookup,
		meta:   meta,
	}
	for len(editDeltaGoOwnershipLookups.keys) > editDeltaGoOwnershipLookupEntries {
		oldest := editDeltaGoOwnershipLookups.keys[0]
		delete(editDeltaGoOwnershipLookups.entries, oldest)
		copy(editDeltaGoOwnershipLookups.keys, editDeltaGoOwnershipLookups.keys[1:])
		editDeltaGoOwnershipLookups.keys[len(editDeltaGoOwnershipLookups.keys)-1] = ""
		editDeltaGoOwnershipLookups.keys = editDeltaGoOwnershipLookups.keys[:len(editDeltaGoOwnershipLookups.keys)-1]
	}
}

func resetEditDeltaGoOwnershipLookups() {
	editDeltaGoOwnershipLookups.Lock()
	defer editDeltaGoOwnershipLookups.Unlock()
	editDeltaGoOwnershipLookups.entries, editDeltaGoOwnershipLookups.keys = nil, nil
}

// commitKey is the commit the delta's checkout stands on, from the build's
// HEAD sample; the stack key when the build carries none.
func (o *editDeltaGoOwnership) commitKey() string {
	if p := o.idx.headProvenance; p != nil && p.sha != "" {
		return "commit\x00" + p.sha
	}
	return "stack\x00" + o.key
}

// goOwnershipLookupKey is the cache key of a lookup over files: the commit
// (or stack), the checkout root and a digest of the sorted file set.
func goOwnershipLookupKey(stackKey, root string, files []string) string {
	sorted := append([]string(nil), files...)
	sort.Strings(sorted)
	h := sha256.New()
	for _, f := range sorted {
		h.Write([]byte(f))
		h.Write([]byte{0})
	}
	return stackKey + "\x00" + root + "\x00" + hex.EncodeToString(h.Sum(nil))
}

// primeEditDeltaGoOwnership installs the per-stack ownership factory on idx's
// resolver. It must run before the delta writes: on a cache miss it reads the
// stack's inventory from idx's view, which is then still the stack. A change
// set with no Go path leaves the resolver's own factory in place.
func primeEditDeltaGoOwnership(idx *Indexer, key string, changedRel []string) *editDeltaGoOwnership {
	if idx == nil || idx.resolver == nil || key == "" {
		return nil
	}
	changed := make([]string, 0, len(changedRel))
	goChange := false
	for _, rel := range changedRel {
		if strings.HasSuffix(rel, ".go") {
			goChange = true
		}
		changed = append(changed, idx.prefixPath(rel))
	}
	if !goChange {
		return nil
	}
	manifestChange := changeSetHasManifest(changedRel)
	// Over a dirty chain the inventory is kept for the stack below the chain:
	// the paths the chain speaks for are overlaid like the change set's, and
	// a manifest the chain edited is a manifest change.
	var chainTouched []string
	var belowChain graph.Reader
	if dw, ok := idx.graph.(*graph.DeltaWriter); ok && dw.ChainLayers() > 0 {
		below, split := dw.ChainSplitBase()
		if !split {
			return nil
		}
		belowChain = below
		for p := range dw.ChainTouchedPaths() {
			chainTouched = append(chainTouched, p)
			if changeSetHasManifest([]string{p}) {
				manifestChange = true
			}
		}
		sort.Strings(chainTouched)
		changed = append(changed, chainTouched...)
	}
	o := &editDeltaGoOwnership{idx: idx, key: key, changed: changed, manifestChange: manifestChange}
	_, o.baseHit = cachedEditDeltaGoInventory(key)
	// A pre-warm reading the same inventory is waited for, not repeated.
	o.base = singleFlightValue("inventory\x00"+key,
		func() ([]string, bool) { return cachedEditDeltaGoInventory(key) },
		func() []string {
			files := goInventoryOf(graph.NodesInScopeSeq(idx.graph, []string{idx.repoPrefix}, nil, graph.KindFile))
			if belowChain != nil {
				files = goInventoryBelowChain(files, chainTouched, belowChain, idx.repoPrefix)
			}
			storeEditDeltaGoInventory(key, files)
			return files
		},
	)
	idx.resolver.SetGoPackageOwnershipFactory(o.factory)
	return o
}

// currentFiles is the delta view's Go inventory: the stack's, with the change
// set's paths as the view holds them now.
func (o *editDeltaGoOwnership) currentFiles() iter.Seq[*graph.Node] {
	set := make(map[string]struct{}, len(o.base)+len(o.changed))
	for _, p := range o.base {
		set[p] = struct{}{}
	}
	for _, p := range o.changed {
		delete(set, p)
	}
	for _, nodes := range o.idx.graph.GetFileNodesByPaths(o.changed) {
		for _, node := range nodes {
			if node != nil && node.Kind == graph.KindFile && node.Language == "go" && node.RepoPrefix == o.idx.repoPrefix {
				set[node.FilePath] = struct{}{}
			}
		}
	}
	prefix := o.idx.repoPrefix
	return func(yield func(*graph.Node) bool) {
		for p := range set {
			if !yield(&graph.Node{ID: p, Kind: graph.KindFile, Language: "go", RepoPrefix: prefix, FilePath: p}) {
				return
			}
		}
	}
}

func (o *editDeltaGoOwnership) factory(ctx context.Context, prefixes []string, files iter.Seq[*graph.Node]) (map[string]resolver.GoPackageOwnershipLookup, error) {
	// The indexer prepares ownership for its own repository only
	// (Indexer.prepareGoPackageOwnership targets idx.repoPrefix); another
	// requested prefix (a source with no repository among the pending) gets
	// no lookup either way, so it must not cost a scan of every requested
	// repository's files.
	own := false
	for _, prefix := range prefixes {
		if prefix == o.idx.repoPrefix {
			own = true
		}
	}
	if !own {
		return nil, ctx.Err()
	}
	prefixes = []string{o.idx.repoPrefix}
	o.calls++
	if o.ready {
		return o.prepared, nil
	}
	started := time.Now()
	current := o.currentFiles()
	var lookupKey string
	if !o.manifestChange {
		var paths []string
		for node := range current {
			paths = append(paths, node.FilePath)
		}
		lookupKey = goOwnershipLookupKey(o.commitKey(), o.idx.rootPath, paths)
		if cached, ok := cachedEditDeltaGoOwnership(lookupKey); ok {
			o.prepared, o.ready, o.reused = cached, true, true
			return cached, nil
		}
	}
	o.prepares++
	prepared, err := o.idx.prepareGoPackageOwnership(ctx, prefixes, current)
	if err != nil {
		return nil, err
	}
	o.prepared, o.ready = prepared, true
	if lookupKey != "" {
		var meta editDeltaKeyMeta
		if o.idx.headProvenance == nil || o.idx.headProvenance.sha == "" {
			meta = parseEditDeltaKeyMeta(o.key)
		}
		storeEditDeltaGoOwnershipWithMeta(lookupKey, meta, prepared)
	}
	if o.idx.logger != nil {
		o.idx.logger.Info("edit delta: go package ownership",
			zap.Bool("inventory_cached", o.baseHit),
			zap.Int("stack_go_files", len(o.base)),
			zap.Int64("prepare_ms", time.Since(started).Milliseconds()))
	}
	return prepared, nil
}

// goInventoryBelowChain is the Go inventory of the stack below a dirty chain
// from the delta's view's inventory (viewFiles, read before the delta
// writes): every path the chain speaks for (touched) is answered by the stack
// below the chain instead.
func goInventoryBelowChain(viewFiles, touched []string, below graph.Reader, repoPrefix string) []string {
	skip := make(map[string]struct{}, len(touched))
	for _, p := range touched {
		skip[p] = struct{}{}
	}
	set := make(map[string]struct{}, len(viewFiles))
	for _, p := range viewFiles {
		if _, t := skip[p]; !t {
			set[p] = struct{}{}
		}
	}
	for _, p := range touched {
		for _, node := range below.GetFileNodes(p) {
			if node != nil && node.Kind == graph.KindFile && node.Language == "go" && node.RepoPrefix == repoPrefix {
				set[node.FilePath] = struct{}{}
			}
		}
	}
	files := make([]string, 0, len(set))
	for p := range set {
		files = append(files, p)
	}
	sort.Strings(files)
	return files
}

// goPackageFilesOf lists the Go files of dir (a graph path) as the delta's view
// holds them, from its ownership's inventory when it has one.
func goPackageFilesOf(o *editDeltaGoOwnership, idx *Indexer, dir string) []string {
	files := graph.NodesInScopeSeq(idx.graph, []string{idx.repoPrefix}, nil, graph.KindFile)
	if o != nil {
		files = o.currentFiles()
	}
	var out []string
	for _, file := range goInventoryOf(files) {
		if path.Dir(file) == dir {
			out = append(out, file)
		}
	}
	return out
}
