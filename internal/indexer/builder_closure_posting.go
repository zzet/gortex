package indexer

import (
	"context"
	"iter"
	"slices"
	"sort"
	"sync"
	"sync/atomic"

	"github.com/zzet/gortex/internal/graph"
	"github.com/zzet/gortex/internal/graph/store_sqlite"
	"github.com/zzet/gortex/internal/resolver"
)

// The method-name posting over the layer below's interfaces, kept across
// builds. An interface's methods live in Meta, so finding one by method name
// takes a scan of the interface nodes; that scan is paid once per payload
// layer, not once per save.
//
// Entries are per generation, not per composed stack: a dirty chain grows by
// one generation on every save, and only that new generation is scanned. The
// key carries the handle's input revision, so a write to a layer (generation
// zero, or a derived-row correction) is a new entry. Entries hold ids only;
// the composed base decides which of them are still visible and what they
// declare now.

type closurePostingKey struct {
	revision   store_sqlite.PayloadInputRevision
	repoPrefix string
}

type closurePostingEntry struct {
	key     closurePostingKey
	posting map[string][]string // method name -> interface ids; read-only
}

const closurePostingMaxEntries = 128

var closurePostingCache struct {
	sync.Mutex
	entries []closurePostingEntry // most recently used last
}

// closurePostingScans counts the interface scans run, for tests.
var closurePostingScans atomic.Int64

func closurePostingLookup(key closurePostingKey) (map[string][]string, bool) {
	closurePostingCache.Lock()
	defer closurePostingCache.Unlock()
	entries := closurePostingCache.entries
	for i := len(entries) - 1; i >= 0; i-- {
		if entries[i].key == key {
			entry := entries[i]
			closurePostingCache.entries = append(slices.Delete(entries, i, i+1), entry)
			return entry.posting, true
		}
	}
	return nil, false
}

func closurePostingStore(key closurePostingKey, posting map[string][]string) {
	closurePostingCache.Lock()
	defer closurePostingCache.Unlock()
	entries := slices.DeleteFunc(closurePostingCache.entries, func(e closurePostingEntry) bool {
		return e.key == key
	})
	if len(entries) >= closurePostingMaxEntries {
		entries = slices.Delete(entries, 0, len(entries)-closurePostingMaxEntries+1)
	}
	closurePostingCache.entries = append(entries, closurePostingEntry{key: key, posting: posting})
}

// closureBaseLayers is the generation handles base composes, or false when
// base does not name them.
func closureBaseLayers(base LayerBase) ([]*store_sqlite.Store, bool) {
	switch layer := base.(type) {
	case *store_sqlite.Store:
		return []*store_sqlite.Store{layer}, true
	case commitLayerBase:
		var handles []*store_sqlite.Store
		if layer.cloneCorpusBase != nil {
			handles = append(handles, layer.cloneCorpusBase)
		}
		for _, source := range layer.cloneSources {
			if source.Handle == nil {
				return nil, false
			}
			handles = append(handles, source.Handle)
		}
		return handles, len(handles) > 0
	}
	return nil, false
}

// scanInterfacePosting indexes one reader's interfaces of this repository by
// the method names they declare.
func (w *closureWalk) scanInterfacePosting(nodes iter.Seq[*graph.Node]) (map[string][]string, error) {
	closurePostingScans.Add(1)
	ctx := w.buildContext()
	posting := make(map[string][]string)
	checked := 0
	for node := range nodes {
		checked++
		if checked%256 == 0 {
			if err := ctx.Err(); err != nil {
				return nil, err
			}
		}
		if !w.postingInterface(node) {
			continue
		}
		for _, name := range resolver.InterfaceMethodNames(node.Meta) {
			if name != "" {
				posting[name] = append(posting[name], node.ID)
			}
		}
	}
	// A cancelled read can end the scan early; never keep a partial posting.
	return posting, ctx.Err()
}

func (w *closureWalk) postingInterface(node *graph.Node) bool {
	if node == nil || node.ID == "" || node.FilePath == "" || node.Kind != graph.KindInterface {
		return false
	}
	if node.RepoPrefix != "" && w.req.RepoPrefix != "" && node.RepoPrefix != w.req.RepoPrefix {
		return false
	}
	return resolver.ImplementsByMethodSet(node)
}

// layerInterfacePosting is one generation's posting, from the cache or scanned.
func (w *closureWalk) layerInterfacePosting(ctx context.Context, handle *store_sqlite.Store) (map[string][]string, error) {
	// Sampled before the scan: a write during it leaves the entry under a
	// revision no later build asks for.
	revision, err := handle.PayloadInputRevisionContext(ctx)
	if err != nil {
		return nil, err
	}
	key := closurePostingKey{revision: revision, repoPrefix: w.req.RepoPrefix}
	if posting, ok := closurePostingLookup(key); ok {
		return posting, nil
	}
	posting, err := w.scanInterfacePosting(handle.NodesByKind(graph.KindInterface))
	if err != nil {
		return nil, err
	}
	closurePostingStore(key, posting)
	return posting, nil
}

// baseInterfacePosting returns, for each of names, the interfaces of the layer
// below that declare a method of that name.
func (w *closureWalk) baseInterfacePosting(names map[string]struct{}) map[string][]*graph.Node {
	var postings []map[string][]string
	if handles, ok := closureBaseLayers(w.req.Base); ok {
		for _, handle := range handles {
			posting, err := w.layerInterfacePosting(w.buildContext(), handle)
			if err != nil {
				w.err = err
				return nil
			}
			postings = append(postings, posting)
		}
	} else {
		posting, err := w.scanInterfacePosting(w.req.Base.NodesByKind(graph.KindInterface))
		if err != nil {
			w.err = err
			return nil
		}
		postings = append(postings, posting)
	}

	wanted := make(map[string]struct{})
	for _, posting := range postings {
		for name := range names {
			for _, id := range posting[name] {
				wanted[id] = struct{}{}
			}
		}
	}
	if len(wanted) == 0 {
		return nil
	}
	ids := make([]string, 0, len(wanted))
	for id := range wanted {
		ids = append(ids, id)
	}
	sort.Strings(ids)
	// A layer's posting can name an interface a higher layer removed or
	// changed; the composed base has the version that counts.
	nodes := w.req.Base.GetNodesByIDs(ids)
	out := make(map[string][]*graph.Node, len(names))
	for _, id := range ids {
		node := nodes[id]
		if !w.postingInterface(node) {
			continue
		}
		for _, name := range resolver.InterfaceMethodNames(node.Meta) {
			if _, ok := names[name]; ok {
				out[name] = append(out[name], node)
			}
		}
	}
	return out
}
