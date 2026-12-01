package indexer

import (
	"os"
	"path/filepath"
	"sort"
	"sync"
	"time"

	"go.uber.org/zap"

	"github.com/zzet/gortex/internal/config"
	"github.com/zzet/gortex/internal/pathkey"
)

var slugClashWarned = &config.WarnOnce{}

type slugCandidate struct {
	prefix       string
	root         string
	rank         int
	entry        *config.RepoEntry
	cfg          *config.Config
	opWS, opProj string // operator-configured values ("" = none)
	family       string // git common dir shared by linked worktrees ("" = none)
}

type slugPair struct{ ws, proj string }

func (p slugPair) pair() (string, string) { return p.ws, p.proj }

// resolveRepoSlugs returns the workspace and project names for the repo with
// the given prefix and root.
//
// Precedence for one name: operator config (a global-config repos entry)
// always wins and may place several repos in one workspace; then every
// repository's own default name (its prefix); then names repositories claim in
// their own .gortex.yaml, granted in owner order (global-config order, then
// repos already tracked, then prefix). A repo-local claim that another
// repository already holds is not honoured: the repo gets its default name and
// one warning is logged. Linked worktrees of one git repository share their
// canonical checkout's claim. Nothing is persisted.
func (mi *MultiIndexer) resolveRepoSlugs(entry *config.RepoEntry, cfg *config.Config, prefix, root string) (ws, proj string) {
	if mi == nil || mi.configMgr == nil {
		return resolveWorkspaceID(entry, cfg, prefix), resolveProjectID(entry, cfg, prefix)
	}
	self := &slugCandidate{prefix: prefix, root: root, entry: entry, cfg: cfg}
	if entry != nil && (entry.Workspace != "" || entry.Project != "") {
		// Remember the operator names this repo was tracked with, so a later
		// re-evaluation agrees even when the entry is not in the global config.
		mi.slugEntries.Store(prefix, *entry)
	}
	mi.mu.RLock()
	roots := make(map[string]string, len(mi.repos))
	for p, meta := range mi.repos {
		if meta != nil && p != prefix {
			roots[p] = meta.RootPath
		}
	}
	_, selfLive := mi.repos[prefix]
	mi.mu.RUnlock()
	return mi.assignSlugs(self, roots, selfLive)[prefix].pair()
}

// liveRepoSlugs resolves every live repo's names in one pass.
func (mi *MultiIndexer) liveRepoSlugs() map[string]slugPair {
	mi.mu.RLock()
	roots := make(map[string]string, len(mi.repos))
	for p, meta := range mi.repos {
		if meta != nil {
			roots[p] = meta.RootPath
		}
	}
	mi.mu.RUnlock()
	return mi.assignSlugs(nil, roots, false)
}

// parsedClaim is one repo's own workspace/project claims, cached by file
// identity so a warmup that resolves N repos does not re-parse N files N times.
type parsedClaim struct {
	mtime time.Time
	size  int64
	ws    string
	proj  string
}

var claimCache sync.Map // path -> parsedClaim

func repoLocalClaims(root string) (ws, proj string) {
	path := filepath.Join(root, ".gortex.yaml")
	fi, err := os.Stat(path)
	if err != nil {
		return "", ""
	}
	if v, ok := claimCache.Load(path); ok {
		if pc := v.(parsedClaim); pc.mtime.Equal(fi.ModTime()) && pc.size == fi.Size() {
			return pc.ws, pc.proj
		}
	}
	pc := parsedClaim{mtime: fi.ModTime(), size: fi.Size()}
	if cfg, err := config.ParseWorkspaceFile(path); err == nil {
		if config.ValidSlug(cfg.Workspace) {
			pc.ws = cfg.Workspace
		}
		if config.ValidSlug(cfg.Project) {
			pc.proj = cfg.Project
		}
	}
	claimCache.Store(path, pc)
	return pc.ws, pc.proj
}

func (mi *MultiIndexer) assignSlugs(self *slugCandidate, roots map[string]string, selfLive bool) map[string]slugPair {
	lookup := mi.configMgr.RepoPathLookup()
	configured := mi.configMgr.Global().AllRepoEntries()
	order := map[string]int{}
	for i, e := range configured {
		if _, dup := order[pathkey.CanonicalPath(e.Path)]; !dup {
			order[pathkey.CanonicalPath(e.Path)] = i
		}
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
		if self.entry == nil {
			self.entry = lookup(self.root)
		}
		self.rank = rankOf(self.root, selfLive)
		seen[pathkey.CanonicalPath(self.root)] = true
	}
	for p, r := range roots {
		seen[pathkey.CanonicalPath(r)] = true
		e := lookup(r)
		if e == nil {
			if v, ok := mi.slugEntries.Load(p); ok {
				remembered := v.(config.RepoEntry)
				e = &remembered
			}
		}
		cands = append(cands, &slugCandidate{prefix: p, root: r, rank: rankOf(r, true), entry: e, cfg: mi.configMgr.GetRepoConfig(p)})
	}
	// Configured repositories that are not live yet still own their names, so
	// the outcome does not depend on the order warmup tracks them in.
	for _, e := range configured {
		if seen[pathkey.CanonicalPath(e.Path)] {
			continue
		}
		seen[pathkey.CanonicalPath(e.Path)] = true
		pfx := config.ResolvePrefix(e)
		dup := false
		for _, c := range cands {
			dup = dup || c.prefix == pfx
		}
		if dup {
			continue // lost the prefix collision; it owns no names
		}
		entry := e
		var wcfg *config.Config
		if ws, proj := repoLocalClaims(e.Path); ws != "" || proj != "" {
			wcfg = &config.Config{Workspace: ws, Project: proj}
		}
		cands = append(cands, &slugCandidate{prefix: pfx, root: e.Path, rank: rankOf(e.Path, false), entry: &entry, cfg: wcfg})
	}
	for _, c := range cands {
		if c.entry != nil {
			c.opWS, c.opProj = c.entry.Workspace, c.entry.Project
		}
		c.family = gitFamily(c.root)
	}
	sort.Slice(cands, func(i, j int) bool {
		if cands[i].rank != cands[j].rank {
			return cands[i].rank < cands[j].rank
		}
		return cands[i].prefix < cands[j].prefix
	})
	familyOf := map[string]string{}
	for _, c := range cands {
		familyOf[c.prefix] = c.family
	}
	// Reserve every operator-pinned name, then every repo's default name, then
	// grant repo-local claims in owner order.
	wsTaken, projTaken := map[string]string{}, map[string]string{}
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
		owner, used := taken[claim]
		if !used || owner == c.prefix || (c.family != "" && familyOf[owner] == c.family) {
			if !used {
				taken[claim] = c.prefix
			}
			return claim
		}
		if slugClashWarned.First(kind+"\x00"+c.prefix+"\x00"+claim) && mi.logger != nil {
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

// gitFamily is the git common directory of root: the key every linked worktree
// of one repository shares with its canonical checkout. "" when unknown.
func gitFamily(root string) string {
	if root == "" {
		return ""
	}
	if dir := ResolveWorktree(root).GitCommonDir; dir != "" {
		return pathkey.CanonicalPath(dir)
	}
	return ""
}

type slugReconciler struct {
	mu      sync.Mutex
	running bool
	again   bool
}

// scheduleSlugReconcile re-evaluates the granted names after the tracked set or
// its config changed, coalescing bursts into one background pass.
func (mi *MultiIndexer) scheduleSlugReconcile() {
	if mi == nil || mi.configMgr == nil {
		return
	}
	// The comparison is cheap and runs on the caller's goroutine; only a repo
	// that actually needs re-stamping starts background work.
	if len(mi.staleSlugRepos()) == 0 {
		return
	}
	r := &mi.slugRec
	r.mu.Lock()
	if r.running {
		r.again = true
		r.mu.Unlock()
		return
	}
	r.running = true
	r.mu.Unlock()
	go func() {
		for {
			mi.ReconcileSlugAssignments()
			r.mu.Lock()
			if !r.again {
				r.running = false
				r.mu.Unlock()
				return
			}
			r.again = false
			r.mu.Unlock()
		}
	}()
}

// staleSlugRepos lists live repos whose stamped names differ from what the
// current tracked set grants. A repo stamped with empty names is left to the
// legacy backfill.
func (mi *MultiIndexer) staleSlugRepos() []string {
	want := mi.liveRepoSlugs()
	var changed []string
	mi.mu.RLock()
	for prefix, w := range want {
		idx := mi.indexers[prefix]
		if idx == nil || idx.WorkspaceID() == "" || idx.ProjectID() == "" {
			continue
		}
		if idx.WorkspaceID() != w.ws || idx.ProjectID() != w.proj {
			changed = append(changed, prefix)
		}
	}
	mi.mu.RUnlock()
	return changed
}

// ReconcileSlugAssignments compares the names each live repo was stamped with
// to what the current tracked set grants, and fully re-indexes any repo whose
// names changed (a later-tracked repo's own name, or an operator pin, outranks
// an earlier repo-local claim), so its nodes and contracts carry the new names.
// A repo stamped with empty names is left to the legacy backfill. It returns
// the number of repos re-indexed.
func (mi *MultiIndexer) ReconcileSlugAssignments() int {
	if mi == nil || mi.configMgr == nil {
		return 0
	}
	changed := mi.staleSlugRepos()
	sort.Strings(changed)
	n := 0
	for _, prefix := range changed {
		if _, err := mi.IndexRepo(prefix); err != nil {
			if mi.logger != nil {
				mi.logger.Warn("re-indexing a repository after its workspace/project name changed failed", zap.String("repo", prefix), zap.Error(err))
			}
			continue
		}
		n++
	}
	if n > 0 {
		mi.ReconcileContractEdges()
	}
	return n
}
