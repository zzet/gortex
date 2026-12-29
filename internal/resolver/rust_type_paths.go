package resolver

import (
	"strings"
	"sync"

	"github.com/zzet/gortex/internal/graph"
)

// A resolver pass may bind many different types through one module. Build
// the file's module, import and declaration tables once, then let parallel
// workers read them without sharing the call walk's mutable maps.
type rustMountEvidence struct {
	children map[rustModuleUseKey]rustCallChild
	uses     map[rustModuleUseKey]rustModuleUse
	types    map[rustModuleUseKey]*graph.Node // present and nil means ambiguous
}

func (r *Resolver) rustMountEvidenceFor(repo, file string) *rustMountEvidence {
	key := rustAliasKey{repo: repo, file: file}
	cache := &r.rustValueProviders.mountEvidence
	load, ok := cache.Load(key)
	if !ok {
		load, _ = cache.LoadOrStore(key, sync.OnceValue(func() *rustMountEvidence {
			calls := rustModuleCalls{g: r.graph}
			nodes := r.graph.GetFileNodes(file)
			decls := calls.fileModuleDecls(repo, file, nodes)
			ev := &rustMountEvidence{
				children: make(map[rustModuleUseKey]rustCallChild, len(decls)),
				uses:     calls.fileUses(file).named,
				types:    make(map[rustModuleUseKey]*graph.Node),
			}
			for k, decl := range decls {
				if decl != nil {
					at := rustCallModule{file: file, scope: k.scope}
					ev.children[k] = rustCallChild{decl: decl, module: calls.declModule(repo, at, k.name, decl)}
				}
			}
			for _, n := range nodes {
				if n.Language != "rust" || n.RepoPrefix != repo || n.Kind != graph.KindType && n.Kind != graph.KindInterface ||
					n.Meta["rust_block_local"] == true || n.Meta["rust_in_impl"] == true || n.Meta["type_flavor"] == "associated_type" {
					continue
				}
				scope, _ := n.Meta["scope_mod"].(string)
				k := rustModuleUseKey{scope: scope, name: n.Name}
				if prior, exists := ev.types[k]; exists && (prior == nil || prior.ID != n.ID) {
					n = nil
				}
				ev.types[k] = n
			}
			return ev
		}))
	}
	return load.(func() *rustMountEvidence)()
}

// Only a bare type without explicit module or import evidence can fall
// through to the generic cascade. A missing qualified target must never
// pick up an unrelated declaration by basename.
func (r *Resolver) bindRustQualifiedTypePath(e *graph.Edge, raw string, stats *ResolveStats) bool {
	caller := r.cachedGetNode(e.From)
	if caller == nil || caller.Language != "rust" {
		return false
	}
	scope, _ := e.Meta["rust_scope_mod"].(string)
	if scope == "" {
		scope, _ = caller.Meta["scope_mod"].(string)
	}
	from := rustCallModule{file: caller.FilePath, scope: scope}
	repo := caller.RepoPrefix
	modules := rustModuleCalls{evidence: func(file string) *rustMountEvidence {
		return r.rustMountEvidenceFor(repo, file)
	}}
	derive := e.Meta["via"] == "derive"
	target, settled := modules.typePath(repo, from, raw)
	if target != nil && (!derive || target.Kind == graph.KindInterface) {
		// Keep the extractor's origin. In particular a parameter annotation
		// is structural type evidence, not a call to the type.
		e.To = target.ID
		stats.Resolved++
		return true
	}
	if derive || settled {
		stats.Unresolved++
		return true
	}
	return false
}

// Follow the path from the spelling's own module. A named re-export
// restarts lookup at its declaring module, not at the consumer. The same
// hop bound as the call walker stops cycles without a visited-set scan.
func (c *rustModuleCalls) typePath(repo string, from rustCallModule, raw string) (*graph.Node, bool) {
	at := from
	qualified := strings.Contains(raw, "::")
	for range rustAliasDepthLimit {
		part, rest, more := strings.Cut(raw, "::")
		switch part {
		case "", rustAbsoluteImport:
			return nil, true
		case "crate":
			for at.file != "" && !at.root() {
				at = c.parent(repo, at)
			}
		case "self":
		case "super":
			at = c.parent(repo, at)
		default:
			if !more {
				if n, ok := c.evidence(at.file).types[rustModuleUseKey{scope: at.scope, name: part}]; ok {
					return n, true
				}
			}
			if use, ok := c.use(at, part); ok {
				if use.ambiguous || !c.visible(repo, from, at, use.visibility, false) {
					return nil, true
				}
				raw = use.source
				if more {
					raw += "::" + rest
				}
				qualified = true
				continue
			}
			if !more {
				return nil, qualified
			}
			at = c.child(repo, at, part).module
		}
		if !more || at.file == "" {
			return nil, true
		}
		raw = rest
	}
	return nil, true
}
