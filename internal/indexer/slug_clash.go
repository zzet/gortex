package indexer

import (
	"path/filepath"
	"sort"
	"sync"

	"go.uber.org/zap"

	"github.com/zzet/gortex/internal/config"
	"github.com/zzet/gortex/internal/pathkey"
)

// slugClashWarned remembers which clashes were already reported.
var slugClashWarned sync.Map

type slugCandidate struct {
	prefix       string
	rank         int
	entry        *config.RepoEntry
	cfg          *config.Config
	opWS, opProj string // operator-configured values ("" = none)
}

// resolveRepoSlugs returns the workspace and project slugs for the repo with
// the given prefix and root. Operator config (a global-config repos entry)
// always wins and may place several repos in one workspace. A name a
// repository claims in its own .gortex.yaml is honoured only when no other
// tracked repository already uses it; on a clash the repo gets its default
// derived name, as if it had claimed nothing. The outcome is a function of the
// configured set and a fixed owner order (global-config order, then prefix),
// not of the order repos were tracked in, and nothing is persisted.
func (mi *MultiIndexer) resolveRepoSlugs(entry *config.RepoEntry, cfg *config.Config, prefix, root string) (ws, proj string) {
	if mi == nil || mi.configMgr == nil {
		return resolveWorkspaceID(entry, cfg, prefix), resolveProjectID(entry, cfg, prefix)
	}
	self := &slugCandidate{prefix: prefix, rank: 1 << 30, entry: entry, cfg: cfg}
	mi.mu.RLock()
	roots := make(map[string]string, len(mi.repos))
	for p, meta := range mi.repos {
		if meta != nil && p != prefix {
			roots[p] = meta.RootPath
		}
	}
	_, selfLive := mi.repos[prefix]
	mi.mu.RUnlock()
	return mi.assignSlugs(self, roots, root, selfLive)[prefix].pair()
}

// liveRepoSlugs resolves every live repo's slugs in one pass.
func (mi *MultiIndexer) liveRepoSlugs() map[string]slugPair {
	mi.mu.RLock()
	roots := make(map[string]string, len(mi.repos))
	for p, meta := range mi.repos {
		if meta != nil {
			roots[p] = meta.RootPath
		}
	}
	mi.mu.RUnlock()
	return mi.assignSlugs(nil, roots, "", false)
}

type slugPair struct{ ws, proj string }

func (p slugPair) pair() (string, string) { return p.ws, p.proj }

func (mi *MultiIndexer) assignSlugs(self *slugCandidate, roots map[string]string, selfRoot string, selfLive bool) map[string]slugPair {
	lookup := mi.configMgr.RepoPathLookup()
	order := map[string]int{}
	for i, e := range mi.configMgr.Global().Repos {
		order[pathkey.CanonicalPath(e.Path)] = i
	}
	// Configured repos rank by their position in the global config; live
	// repos outside it keep their place ahead of a repo being tracked now.
	rankOf := func(root string, live bool) int {
		if r, ok := order[pathkey.CanonicalPath(root)]; ok {
			return r
		}
		if live {
			return 1 << 29
		}
		return 1 << 30
	}
	var cands []*slugCandidate
	seen := map[string]bool{}
	if self != nil {
		cands = append(cands, self)
		self.entry = lookupOr(self.entry, lookup, selfRoot)
		self.rank = rankOf(selfRoot, selfLive)
		seen[pathkey.CanonicalPath(selfRoot)] = true
	}
	for p, r := range roots {
		seen[pathkey.CanonicalPath(r)] = true
		cands = append(cands, &slugCandidate{prefix: p, rank: rankOf(r, true), entry: lookup(r), cfg: mi.configMgr.GetRepoConfig(p)})
	}
	// Configured repositories that are not live yet still own their names, so
	// the outcome does not depend on the order warmup tracks them in.
	for i := range mi.configMgr.Global().Repos {
		e := mi.configMgr.Global().Repos[i]
		if seen[pathkey.CanonicalPath(e.Path)] {
			continue
		}
		var wcfg *config.Config
		if parsed, err := config.ParseWorkspaceFile(filepath.Join(e.Path, ".gortex.yaml")); err == nil {
			wcfg = parsed
			if !config.ValidSlug(wcfg.Workspace) {
				wcfg.Workspace = ""
			}
			if !config.ValidSlug(wcfg.Project) {
				wcfg.Project = ""
			}
		}
		entry := e
		pfx := config.ResolvePrefix(e)
		dup := false
		for _, c := range cands {
			dup = dup || c.prefix == pfx
		}
		if dup {
			// A configured repo whose prefix is already owned lost the
			// prefix collision; it owns no names.
			continue
		}
		cands = append(cands, &slugCandidate{prefix: pfx, rank: rankOf(e.Path, false), entry: &entry, cfg: wcfg})
	}
	for _, c := range cands {
		if c.entry != nil {
			c.opWS, c.opProj = c.entry.Workspace, c.entry.Project
		}
	}
	sort.Slice(cands, func(i, j int) bool {
		if cands[i].rank != cands[j].rank {
			return cands[i].rank < cands[j].rank
		}
		return cands[i].prefix < cands[j].prefix
	})
	// Reserve every operator-pinned name and every repo's default name, then
	// grant repo-local claims in owner order.
	wsTaken := map[string]string{}
	projTaken := map[string]string{}
	const operator = "\x00operator"
	for _, c := range cands {
		wsTaken[c.prefix], projTaken[c.prefix] = c.prefix, c.prefix
	}
	for _, c := range cands {
		if c.opWS != "" {
			wsTaken[c.opWS] = operator
		}
		if c.opProj != "" {
			projTaken[c.opProj] = operator
		}
	}
	out := make(map[string]slugPair, len(cands))
	grant := func(c *slugCandidate, kind, op, claim string, taken map[string]string) string {
		if op != "" {
			return op
		}
		if claim == "" {
			return c.prefix
		}
		if owner, used := taken[claim]; !used || owner == c.prefix {
			taken[claim] = c.prefix
			return claim
		}
		if _, dup := slugClashWarned.LoadOrStore(kind+"\x00"+c.prefix+"\x00"+claim, struct{}{}); !dup && mi.logger != nil {
			mi.logger.Warn("repo config "+kind+" name is already used by another tracked repository; using the default name instead. Only operator config (global config repos entries or workspace definitions) can place two repositories in one "+kind,
				zap.String("repo", c.prefix), zap.String("name", claim))
		}
		return c.prefix
	}
	for _, c := range cands {
		var cw, cp string
		if c.cfg != nil {
			cw, cp = c.cfg.Workspace, c.cfg.Project
		}
		out[c.prefix] = slugPair{
			ws:   grant(c, "workspace", c.opWS, cw, wsTaken),
			proj: grant(c, "project", c.opProj, cp, projTaken),
		}
	}
	return out
}

func lookupOr(e *config.RepoEntry, lookup config.RepoPathLookup, root string) *config.RepoEntry {
	if e != nil {
		return e
	}
	return lookup(root)
}
