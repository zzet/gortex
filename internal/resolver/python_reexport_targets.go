package resolver

import (
	"github.com/zzet/gortex/internal/graph"
)

// PythonReexportChange is a save's change to the re-exports of one package
// __init__ module: its file node (as saved, or as it was for a deleted file),
// its re-exports before the save (graph.PyReexportsMeta), the names whose
// re-export changed or went away (Names), and the names the saved file
// re-exports anew or differently (Added).
type PythonReexportChange struct {
	Init  *graph.Node
	Prior map[string]any
	Names []string
	Added []string
}

// PythonReexportPriorTargets returns the definitions the changed names led to
// before the save: each __init__'s prior re-exports, followed through the
// other packages as they are now. A call or import bound through one of those
// re-exports is bound to one of them and carries the __init__ in its
// graph.PyReexportViaMeta (#3062).
//
// A package that another __init__ of the same module shadows or completes
// (the same package at the root and under src/) is followed through the
// changed __init__ alone.
func (r *Resolver) PythonReexportPriorTargets(changes []PythonReexportChange) []*graph.Node {
	return r.pythonReexportTargets(changes, false)
}

// PythonReexportAddedTargets returns the definitions the names a save
// re-exports anew (Added) lead to now: each saved __init__'s re-exports,
// followed through the other packages as they are now. A reference woken for
// one of them binds to one of these.
func (r *Resolver) PythonReexportAddedTargets(changes []PythonReexportChange) []*graph.Node {
	return r.pythonReexportTargets(changes, true)
}

func (r *Resolver) pythonReexportTargets(changes []PythonReexportChange, added bool) []*graph.Node {
	if r == nil || len(changes) == 0 {
		return nil
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	repos := make(map[string]struct{})
	for _, ch := range changes {
		if ch.Init != nil {
			repos[ch.Init.RepoPrefix] = struct{}{}
		}
	}
	prefixes := make([]string, 0, len(repos))
	for prefix := range repos {
		prefixes = append(prefixes, prefix)
	}
	indexes := newPendingFrontierPassIndexes(r)
	r.buildPendingDirIndex = func() { indexes.ensureDir(prefixes) }
	defer r.clearDirIndexes()

	seen := make(map[string]struct{})
	var out []*graph.Node
	for _, ch := range changes {
		init, names := ch.Init, ch.Names
		if init == nil {
			continue
		}
		if added {
			names = ch.Added
		} else {
			if len(ch.Prior) == 0 {
				continue
			}
			prior := *ch.Init
			prior.Meta = map[string]any{graph.PyReexportsMeta: ch.Prior}
			init = &prior
		}
		// The lookup reads the language of the edge's source for its name
		// scope: the __init__ file stands in for the callers.
		probe := &graph.Edge{From: ch.Init.ID, FilePath: ch.Init.FilePath, Kind: graph.EdgeCalls}
		for _, name := range names {
			match, _ := r.pythonReexportedNode(probe, []*graph.Node{init}, name, ch.Init.RepoPrefix)
			if match == nil {
				continue
			}
			if _, dup := seen[match.ID]; dup {
				continue
			}
			seen[match.ID] = struct{}{}
			out = append(out, match)
		}
	}
	return out
}
