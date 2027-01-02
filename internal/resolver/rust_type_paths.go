package resolver

import (
	"path"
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
	globs    map[rustModuleUseKey][]rustGlobPrefix // glob prefixes with per-binding visibility
	types    map[rustModuleUseKey]*graph.Node      // present and nil means ambiguous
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
			fileUses := calls.fileUses(file)
			ev := &rustMountEvidence{
				children: make(map[rustModuleUseKey]rustCallChild, len(decls)),
				uses:     fileUses.named,
				globs:    fileUses.prefixes,
				types:    make(map[rustModuleUseKey]*graph.Node),
			}
			for k, decl := range decls {
				child := rustCallChild{decl: decl, competing: decl == nil}
				if decl != nil {
					at := rustCallModule{file: file, scope: k.scope}
					child.module = calls.declModule(repo, at, k.name, decl)
				}
				ev.children[k] = child
			}
			for _, n := range nodes {
				if n.Language != "rust" || n.RepoPrefix != repo || n.Kind != graph.KindType && n.Kind != graph.KindInterface ||
					n.Meta["synthetic"] == true || n.Meta["rust_block_local"] == true || n.Meta["rust_in_impl"] == true || n.Meta["type_flavor"] == "associated_type" {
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
	if path, _ := e.Meta["rust_type_path"].(string); path != "" {
		raw = path
	} else {
		// Bare type names are already in the placeholder. Do not steal
		// variant, value, impl or callable edges from their own resolvers.
		if e.Meta["rust_value_path"] != nil || strings.Contains(raw, "::") {
			return false
		}
		switch e.Kind {
		case graph.EdgeReturns, graph.EdgeTypedAs, graph.EdgeInstantiates:
		case graph.EdgeReferences:
			switch e.Meta["ref_context"] {
			case "inherit", "cast", "static_access", graph.RefContextGenericArg:
			default:
				return false
			}
		default:
			return false
		}
	}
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
	modules := rustModuleCalls{g: r.graph, typeProviders: &r.rustValueProviders, evidence: func(file string) *rustMountEvidence {
		return r.rustMountEvidenceFor(repo, file)
	}}
	target, settled := modules.typePath(repo, from, raw)
	if target != nil {
		// Keep the extractor's origin. In particular a parameter annotation
		// is structural type evidence, not a call to the type.
		e.To = target.ID
		stats.Resolved++
		return true
	}
	if settled {
		stats.Unresolved++
		return true
	}
	return false
}

// Named re-exports restart lookup at the declaring module. Glob walks
// share a bounded visit set, allocated only on the first glob.
type rustGlobVisit struct {
	module rustCallModule
	name   string
}

type rustGlobWalk struct {
	seen      map[rustGlobVisit]bool
	ambiguous bool
	// capped marks a search that ran out of visit budget before
	// exhausting the globs: incomplete, so it must never bind and
	// never settle — the generic pass keeps its fallback. Genuine
	// conflicts found before the cap remain ambiguous/settled.
	capped bool
}

func (c *rustModuleCalls) typePath(repo string, from rustCallModule, raw string) (*graph.Node, bool) {
	var walk rustGlobWalk
	target, settled := c.typePathSeen(repo, from, raw, &walk)
	if walk.capped && !walk.ambiguous {
		return nil, false
	}
	if walk.ambiguous {
		return nil, true
	}
	return target, settled
}

func (c *rustModuleCalls) typePathSeen(repo string, from rustCallModule, raw string, walk *rustGlobWalk) (*graph.Node, bool) {
	at := from
	qualified := strings.Contains(raw, "::")
	for range rustAliasDepthLimit {
		part, rest, more := strings.Cut(raw, "::")
		switch part {
		case "", rustAbsoluteImport:
			return nil, true
		case "crate":
			for at.file != "" && !at.root() {
				up, ambiguous := c.parentStatus(repo, at)
				if ambiguous {
					return nil, true
				}
				if up.file == "" {
					// Cannot place this file by mounts: prefer the
					// proven matching root derived directly, and
					// stay unsettled when there is none.
					root := c.crateRootFile(repo, from.file)
					if root == "" {
						return nil, false
					}
					at = rustCallModule{file: root}
					break
				}
				at = up
			}
		case "self":
		case "super":
			up, ambiguous := c.parentStatus(repo, at)
			if ambiguous {
				return nil, true
			}
			if up.file == "" {
				return nil, false
			}
			at = up
		default:
			if !more {
				if n, ok := c.evidence(at.file).types[rustModuleUseKey{scope: at.scope, name: part}]; ok {
					if n == nil {
						walk.ambiguous = true
					}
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
				if n, settled := c.globTypeTarget(repo, from, at, part, walk); n != nil || settled {
					return n, settled
				}
				return nil, qualified
			}
			child, declared := c.evidence(at.file).children[rustModuleUseKey{scope: at.scope, name: part}]
			switch {
			case child.module.file != "":
				at = child.module
			case declared:
				// Declared but blocked, competing, or its file is
				// missing: never fall through to Cargo for a name
				// this module does declare.
				return nil, true
			default:
				// Not declared here: the head may name a workspace
				// dependency crate (renames included). An unknown
				// extern stays settled open — never a namesake.
				entry := c.libraryEntry(repo, from.file, part)
				if entry == "" {
					return nil, true
				}
				at = rustCallModule{file: entry}
			}
		}
		if !more || at.file == "" {
			return nil, true
		}
		raw = rest
	}
	return nil, true
}

// Only one distinct target may be visible through all the glob paths.
// A cycle contributes nothing; incomplete searches must not pick a winner.
func (c *rustModuleCalls) globTypeTarget(repo string, from, at rustCallModule, name string, walk *rustGlobWalk) (*graph.Node, bool) {
	entries := c.evidence(at.file).globs[rustModuleUseKey{scope: at.scope}]
	if len(entries) == 0 {
		return nil, false
	}
	key := rustGlobVisit{at, name}
	if walk.seen[key] {
		return nil, true
	}
	if len(walk.seen) >= rustAliasDepthLimit {
		walk.capped = true
		return nil, false
	}
	if walk.seen == nil {
		walk.seen = make(map[rustGlobVisit]bool)
	}
	walk.seen[key] = true
	var hit *graph.Node
	for _, entry := range entries {
		if !c.visible(repo, from, at, entry.visibility, false) {
			continue
		}
		n, _ := c.typePathSeen(repo, at, entry.source+"::"+name, walk)
		if walk.capped {
			// Incomplete search: discard any hit found so far.
			return nil, false
		}
		if walk.ambiguous || (n != nil && hit != nil && hit.ID != n.ID) {
			walk.ambiguous = true
			return nil, true
		}
		if n != nil {
			hit = n
		}
	}
	return hit, hit != nil
}

// libraryEntry returns the entry file of the workspace crate the
// written head names for the caller's package, through the shared
// Cargo provider lookup (dependency renames included). Standard
// library crates and unknown names yield "".
func (c *rustModuleCalls) libraryEntry(repo, file, part string) string {
	if c.typeProviders == nil || c.g == nil || rustStandardCrate(part) {
		return ""
	}
	entry, _ := c.typeProviders.lookup(c.g.GetNode, repo, file, part)
	return entry
}

// crateRootFile derives a file's crate root directly from its path
// shape (library root, binary root), for when the mount climb cannot
// place the file. "" when no root is in the graph.
func (c *rustModuleCalls) crateRootFile(repo, file string) string {
	if c.typeProviders != nil {
		key := rustAliasKey{repo: repo, file: file}
		load, ok := c.typeProviders.typeRoots.Load(key)
		if !ok {
			load, _ = c.typeProviders.typeRoots.LoadOrStore(key, sync.OnceValue(func() string {
				return c.crateRootFileDirect(file)
			}))
		}
		return load.(func() string)()
	}
	return c.crateRootFileDirect(file)
}

func (c *rustModuleCalls) crateRootFileDirect(file string) string {
	crate, _ := rustTraitCrateAndModule(file)
	file = strings.Trim(strings.ReplaceAll(file, "\\", "/"), "/")
	if rustNamedTypeInBinary(crate, file) {
		if path.Base(file) == "main.rs" {
			return file
		}
		srcDir := path.Join(crate, "src")
		rel, ok := strings.CutPrefix(file, srcDir+"/bin/")
		if !ok {
			return file
		}
		parts := strings.Split(rel, "/")
		if len(parts) == 1 {
			return file
		}
		root := path.Join(srcDir, "bin", parts[0], "main.rs")
		if c.g != nil && c.g.GetNode(root) != nil {
			return root
		}
		return ""
	}
	srcDir := path.Join(crate, "src")
	if c.g != nil {
		if root := path.Join(srcDir, "lib.rs"); c.g.GetNode(root) != nil {
			return root
		}
		if root := path.Join(srcDir, "main.rs"); c.g.GetNode(root) != nil {
			return root
		}
	}
	return ""
}
