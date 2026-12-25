package resolver

import (
	"sync"

	"github.com/zzet/gortex/internal/graph"
)

// lowerLayerFieldState answers the same-directory Go field ambiguity check
// against the layer beneath a sparse layer build.
//
// The pass itself carries only the changed files and the resolution context
// they name, so a same-named field in an unchanged file of the same folder is
// absent there. Counting it here keeps resolveFieldRef from linking to the one
// field the pass happened to read, which a clean index of the same tree leaves
// unresolved.
//
// excluded holds graph paths the build changed or deleted: the layer below
// still holds their previous rows, but the composed view hides them, so their
// old field rows must not count as candidates.
type lowerLayerFieldState struct {
	lookup   func(repo, name string) []*graph.Node
	excluded map[string]struct{}

	mu    sync.RWMutex
	cache map[string][]*graph.Node
}

// SetLowerLayerFieldLookup installs the layer beneath a layer build's field
// fallback candidate lookup. Pass nil to remove it (for example after a
// pass). Setup-only: call before resolving, never concurrently with a pass.
func (r *Resolver) SetLowerLayerFieldLookup(lookup func(repo, name string) []*graph.Node, excluded map[string]struct{}) {
	if lookup == nil {
		r.lowerLayerFields = nil
		return
	}
	r.lowerLayerFields = &lowerLayerFieldState{lookup: lookup, excluded: excluded}
}

// lowerLayerGoFields returns the layer-below Go field nodes named name in the
// caller's repository, excluding paths the build superseded. Answers are cached
// for the life of the installed state so repeated reads of one field name cost
// one lookup.
func (r *Resolver) lowerLayerGoFields(repo, name string) []*graph.Node {
	state := r.lowerLayerFields
	if state == nil {
		return nil
	}
	key := repo + "\x00" + name
	state.mu.RLock()
	hits, ok := state.cache[key]
	state.mu.RUnlock()
	if ok {
		return hits
	}
	raw := state.lookup(repo, name)
	filtered := make([]*graph.Node, 0, len(raw))
	for _, n := range raw {
		if n == nil || n.Kind != graph.KindField || n.Language != "go" {
			continue
		}
		if repo != "" && n.RepoPrefix != "" && n.RepoPrefix != repo {
			continue
		}
		if _, stale := state.excluded[n.FilePath]; stale {
			continue
		}
		filtered = append(filtered, n)
	}
	state.mu.Lock()
	if state.cache == nil {
		state.cache = make(map[string][]*graph.Node)
	}
	state.cache[key] = filtered
	state.mu.Unlock()
	return filtered
}
