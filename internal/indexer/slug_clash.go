package indexer

import (
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"

	"go.uber.org/zap"

	"github.com/zzet/gortex/internal/config"
	"github.com/zzet/gortex/internal/graph"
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

type slugPair struct {
	ws, proj            string
	workspaceConfigured bool
}

func (p slugPair) pair() (string, string) { return p.ws, p.proj }

func (p slugPair) contractWorkspace() string {
	if p.workspaceConfigured {
		return p.ws
	}
	return ""
}

type contractWorkspaceState struct {
	workspace string
	live      bool
	removed   bool
}

func (idx *Indexer) applyRepoSlugGrant(grant slugPair) {
	idx.SetWorkspaceID(grant.ws)
	idx.SetProjectID(grant.proj)
	idx.contractWorkspace = grant.contractWorkspace()
	idx.contractWorkspaceSet = true
}

func (mi *MultiIndexer) applyRepoSlugGrants(idx *Indexer, entry *config.RepoEntry, cfg *config.Config, prefix, root string) {
	grant, peers := mi.resolveRepoSlugGrants(entry, cfg, prefix, root)
	idx.applyRepoSlugGrant(grant)
	for peer, peerGrant := range peers {
		if peer != prefix {
			mi.seedWarmContractWorkspace(peer, peerGrant.contractWorkspace())
		}
	}
}

func (mi *MultiIndexer) setLiveContractWorkspace(prefix, ws string) {
	if mi == nil || prefix == "" {
		return
	}
	mi.contractWorkspaces.Store(prefix, contractWorkspaceState{workspace: ws, live: true})
}

func (mi *MultiIndexer) markRemovedContractWorkspace(prefix string) {
	if mi == nil || prefix == "" {
		return
	}
	mi.contractWorkspaces.Store(prefix, contractWorkspaceState{removed: true})
}

func (mi *MultiIndexer) seedWarmContractWorkspace(prefix, ws string) {
	if mi == nil || prefix == "" {
		return
	}
	next := contractWorkspaceState{workspace: ws}
	for {
		cur, loaded := mi.contractWorkspaces.LoadOrStore(prefix, next)
		if !loaded {
			return
		}
		state := cur.(contractWorkspaceState)
		if state.live || state.removed || state.workspace == ws {
			return
		}
		if mi.contractWorkspaces.CompareAndSwap(prefix, cur, next) {
			return
		}
	}
}

func (mi *MultiIndexer) contractWorkspaceOf(prefix string) (string, bool) {
	if mi == nil {
		return "", false
	}
	v, ok := mi.contractWorkspaces.Load(prefix)
	if !ok {
		return "", false
	}
	state := v.(contractWorkspaceState)
	if state.removed {
		return "", false
	}
	return state.workspace, true
}

// resolveRepoSlugGrant returns the workspace and project names for the repo with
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
func (mi *MultiIndexer) resolveRepoSlugGrant(entry *config.RepoEntry, cfg *config.Config, prefix, root string) slugPair {
	grant, _ := mi.resolveRepoSlugGrants(entry, cfg, prefix, root)
	return grant
}

func (mi *MultiIndexer) resolveRepoSlugGrants(entry *config.RepoEntry, cfg *config.Config, prefix, root string) (slugPair, map[string]slugPair) {
	if mi == nil || mi.configMgr == nil {
		grant := slugPair{
			ws: resolveWorkspaceID(entry, cfg, prefix), proj: resolveProjectID(entry, cfg, prefix),
			workspaceConfigured: resolveWorkspaceID(entry, cfg, "") != "",
		}
		return grant, nil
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
	grants := mi.assignSlugs(self, roots, selfLive)
	return grants[prefix], grants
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

// canonicalPathsOnce wraps canonicalize so that one operation resolves each
// spelling once. Make one per operation and drop it with the operation: a root
// can be moved or replaced by a link at any time.
func canonicalPathsOnce(canonicalize func(string) string) func(string) string {
	resolved := map[string]string{}
	return func(path string) string {
		canonical, ok := resolved[path]
		if !ok {
			canonical = canonicalize(path)
			resolved[path] = canonical
		}
		return canonical
	}
}

func (mi *MultiIndexer) assignSlugs(self *slugCandidate, roots map[string]string, selfLive bool) map[string]slugPair {
	lookup := mi.configMgr.RepoPathLookup()
	configured := mi.configMgr.Global().AllRepoEntries()
	canonicalPath := canonicalPathsOnce(pathkey.CanonicalPath)
	order := map[string]int{}
	for i, e := range configured {
		root := canonicalPath(e.Path)
		if _, dup := order[root]; !dup {
			order[root] = i
		}
	}
	// Configured repos rank by their position in the global config; live
	// repos outside it keep their place ahead of a repo being tracked now.
	rankOf := func(root string, live bool) int {
		if r, ok := order[canonicalPath(root)]; ok {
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
		seen[canonicalPath(self.root)] = true
	}
	for p, r := range roots {
		seen[canonicalPath(r)] = true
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
		root := canonicalPath(e.Path)
		if seen[root] {
			continue
		}
		seen[root] = true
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
		c.family = gitFamily(c.root, canonicalPath)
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
	// Names an operator-configured remote hosts are operator-owned too.
	remote := map[string]bool{}
	mi.remoteHostsMu.RLock()
	hosts := mi.remoteHostsWorkspace
	mi.remoteHostsMu.RUnlock()
	if hosts != nil {
		for _, c := range cands {
			if cw := claimWS(c); cw != "" && hosts(cw) && c.opWS == "" {
				remote[cw] = true
				if _, taken := wsTaken[cw]; !taken || wsTaken[cw] == c.prefix {
					wsTaken[cw] = operator
				}
			}
		}
	}
	out := make(map[string]slugPair, len(cands))
	grant := func(c *slugCandidate, kind, op, claim string, taken map[string]string) (string, bool) {
		if op != "" {
			return op, true
		}
		if claim == "" {
			return c.prefix, false
		}
		owner, used := taken[claim]
		if !used || owner == c.prefix || (c.family != "" && familyOf[owner] == c.family) {
			if !used {
				taken[claim] = c.prefix
			}
			return claim, true
		}
		if slugClashWarned.First(kind+"\x00"+c.prefix+"\x00"+claim) && mi.logger != nil {
			mi.logger.Warn("repo config "+kind+" name is already used by another tracked repository; using the default name instead. Only operator config (global config repos entries or workspace definitions) can place two repositories in one "+kind,
				zap.String("repo", c.prefix), zap.String("name", claim))
		}
		return c.prefix, false
	}
	for _, c := range cands {
		cw := claimWS(c)
		var cp string
		if c.cfg != nil {
			cp = c.cfg.Project
		}
		ws, configured := grant(c, "workspace", c.opWS, cw, wsTaken)
		proj, _ := grant(c, "project", c.opProj, cp, projTaken)
		out[c.prefix] = slugPair{ws: ws, proj: proj, workspaceConfigured: configured}
	}
	mi.warnDefaultGroupCollisions(cands, out)
	return out
}

// warnDefaultGroupCollisions logs when an operator override gives a configured
// repository the same workspace and project IDs as a repository in the default
// group (one without workspace config). They remain separate analysis groups,
// so the override is kept, but a contract with the same ID in both can produce
// ambiguous contract-bridge IDs.
func (mi *MultiIndexer) warnDefaultGroupCollisions(cands []*slugCandidate, grants map[string]slugPair) {
	// Cheap exits first: this runs on every slug resolution, so the common
	// case (no operator override, or warnings off) must not allocate.
	if mi.logger == nil || !mi.logger.Core().Enabled(zap.WarnLevel) {
		return
	}
	hasOverride := false
	for _, c := range cands {
		if c.opWS != "" {
			hasOverride = true
			break
		}
	}
	if !hasOverride {
		return
	}
	// Index the default group by (workspace, project) so only real collisions
	// are visited.
	defaults := map[[2]string][]*slugCandidate{}
	for _, def := range cands {
		if d := grants[def.prefix]; !d.workspaceConfigured {
			defaults[[2]string{d.ws, d.proj}] = append(defaults[[2]string{d.ws, d.proj}], def)
		}
	}
	if len(defaults) == 0 {
		return
	}
	for _, cfgd := range cands {
		g := grants[cfgd.prefix]
		if cfgd.opWS == "" || !g.workspaceConfigured {
			continue
		}
		for _, def := range defaults[[2]string{g.ws, g.proj}] {
			// A checkout and its own unconfigured worktree are one repository.
			if def.prefix == cfgd.prefix || (cfgd.family != "" && cfgd.family == def.family) {
				continue
			}
			// Per daemon (MultiIndexer) lifetime, unbounded by design: the
			// key set is limited by the number of colliding repo pairs. The
			// roots are part of the key so a different repository tracked
			// later under a reused prefix warns again.
			key := strings.Join([]string{cfgd.prefix, cfgd.root, def.prefix, def.root, g.ws, g.proj}, "\x00")
			if _, dup := mi.defaultGroupCollisionWarned.LoadOrStore(key, struct{}{}); dup {
				continue
			}
			mi.logger.Warn("a workspace override puts a configured repository on the same workspace/project IDs as a repository in the default group; they stay separate analysis groups, but contract bridges between them may be ambiguous",
				zap.String("configured_repo", cfgd.prefix), zap.String("default_group_repo", def.prefix),
				zap.String("workspace", g.ws), zap.String("project", g.proj))
		}
	}
}

// gitFamily is the git common directory of root: the key every linked worktree
// of one repository shares with its canonical checkout. "" when unknown, and
// "" for a linked worktree that git itself does not list under that common
// directory: the worktree's gitdir must carry a `gitdir` file pointing back at
// root's `.git`, so a hand-written `.git` file naming another repository's
// directory cannot join its family.
func gitFamily(root string, canonicalize func(string) string) string {
	if root == "" {
		return ""
	}
	info := ResolveWorktree(root)
	if info.GitCommonDir == "" {
		return ""
	}
	if info.IsWorktree && !worktreeBackLinked(root, info.GitCommonDir) {
		return ""
	}
	return canonicalize(info.GitCommonDir)
}

// worktreeBackLinked reports whether the gitdir that root's `.git` file names
// lives directly under `<commonDir>/worktrees/` and has a `gitdir` file pointing
// back at root's `.git`.
func worktreeBackLinked(root, commonDir string) bool {
	abs, err := filepath.Abs(root)
	if err != nil {
		return false
	}
	gitFile := filepath.Join(abs, ".git")
	raw, err := os.ReadFile(gitFile)
	if err != nil {
		return false
	}
	wtGitDir := strings.TrimSpace(strings.TrimPrefix(strings.TrimSpace(string(raw)), "gitdir:"))
	if wtGitDir == "" {
		return false
	}
	if !filepath.IsAbs(wtGitDir) {
		wtGitDir = filepath.Join(abs, wtGitDir)
	}
	// The admin directory must be one git created under the common directory's
	// `worktrees/`; a directory inside the (hostile) tree can fake the files but
	// not live there.
	if !pathkey.EqualPaths(pathkey.CanonicalPath(filepath.Dir(wtGitDir)), pathkey.CanonicalPath(filepath.Join(commonDir, "worktrees"))) {
		return false
	}
	back, err := os.ReadFile(filepath.Join(wtGitDir, "gitdir"))
	if err != nil {
		return false
	}
	target := strings.TrimSpace(string(back))
	if !filepath.IsAbs(target) {
		target = filepath.Join(wtGitDir, target)
	}
	return pathkey.EqualPaths(pathkey.CanonicalPath(target), pathkey.CanonicalPath(gitFile))
}

func claimWS(c *slugCandidate) string {
	if c.cfg == nil {
		return ""
	}
	return c.cfg.Workspace
}

// SetRemoteHostsWorkspace installs the predicate for workspace names hosted by
// operator-configured remote servers (servers.toml workspaces and the cached
// roster). A repo-local claim of such a name is refused: the name belongs to
// the operator, so a repository cannot route its session to a remote by
// claiming it. The function must be cheap and safe for concurrent use.
func (mi *MultiIndexer) SetRemoteHostsWorkspace(fn func(name string) bool) {
	if mi == nil {
		return
	}
	mi.remoteHostsMu.Lock()
	mi.remoteHostsWorkspace = fn
	mi.remoteHostsMu.Unlock()
	mi.scheduleSlugReconcile()
}

// RefreshSlugAssignments re-evaluates the granted names now (after the remote
// server set changed, for instance) and re-stamps any repo whose names differ.
func (mi *MultiIndexer) RefreshSlugAssignments() { mi.scheduleSlugReconcile() }

const (
	// SlugRestampPending reports that a repository's workspace or project
	// changed and its background re-stamp / re-index is running or retrying.
	SlugRestampPending = "restamping"
	// SlugRestampFailed reports that the repository's workspace/project
	// re-stamp failed and is no longer retrying.
	SlugRestampFailed = "failed"
)

// SlugRestampState reports the live workspace/project re-stamp state for
// repoPrefix: SlugRestampPending ("restamping") while a re-stamp is in
// progress or retrying, SlugRestampFailed ("failed") when re-stamping failed
// without recovery, or "" when no re-stamp is outstanding.
func (mi *MultiIndexer) SlugRestampState(repoPrefix string) string {
	if mi == nil {
		return ""
	}
	return mi.slugRec.state(repoPrefix)
}

type slugReconciler struct {
	mu      sync.Mutex
	running bool
	again   bool
	// pending holds repos whose re-index is queued, running, failed, or was
	// interrupted; they stay stale until a re-index succeeds. failed records
	// repos whose re-stamp failed once retries stopped. verified remembers,
	// per repo, the grant its stored stamps were last confirmed against.
	pending  map[string]bool
	failed   map[string]bool
	verified map[string]string
}

func (r *slugReconciler) markPending(prefix string, on bool) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if on {
		if r.pending == nil {
			r.pending = map[string]bool{}
		}
		r.pending[prefix] = true
		delete(r.failed, prefix)
	} else {
		delete(r.pending, prefix)
		delete(r.failed, prefix)
	}
}

func (r *slugReconciler) isPending(prefix string) bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.pending[prefix]
}

func (r *slugReconciler) state(prefix string) string {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.failed[prefix] {
		return SlugRestampFailed
	}
	if r.pending[prefix] && r.running {
		return SlugRestampPending
	}
	return ""
}

func (r *slugReconciler) forget(prefix string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	delete(r.pending, prefix)
	delete(r.failed, prefix)
	delete(r.verified, prefix)
}

func (r *slugReconciler) verifiedFor(prefix, grant string) bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.verified[prefix] == grant
}

func (r *slugReconciler) setVerified(prefix, grant string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.verified == nil {
		r.verified = map[string]string{}
	}
	r.verified[prefix] = grant
}

// slugRetryDelay spaces the retries of a failed name re-index.
var slugRetryDelay = 5 * time.Second

// scheduleSlugReconcile re-evaluates the granted names after the tracked set or
// its config changed, coalescing bursts into one background pass. A repo whose
// re-index failed is retried.
func (mi *MultiIndexer) scheduleSlugReconcile() {
	if mi == nil || mi.configMgr == nil {
		return
	}
	// The comparison is cheap and runs on the caller's goroutine; only a repo
	// that actually needs re-stamping starts background work.
	stale := mi.staleSlugRepos()
	if len(stale) == 0 {
		return
	}
	r := &mi.slugRec
	r.mu.Lock()
	if r.pending == nil {
		r.pending = map[string]bool{}
	}
	for _, prefix := range stale {
		r.pending[prefix] = true
		delete(r.failed, prefix)
	}
	if r.running {
		r.again = true
		r.mu.Unlock()
		return
	}
	r.running = true
	r.mu.Unlock()
	go func() {
		for attempt := 0; ; {
			_, failed := mi.reconcileSlugAssignments()
			r.mu.Lock()
			retry := len(failed) > 0 && attempt < 6
			if !r.again && !retry {
				if len(failed) > 0 {
					if r.failed == nil {
						r.failed = map[string]bool{}
					}
					for _, prefix := range failed {
						if r.pending[prefix] {
							r.failed[prefix] = true
						}
					}
				}
				r.running = false
				r.mu.Unlock()
				return
			}
			r.again = false
			r.mu.Unlock()
			if retry {
				attempt++
				time.Sleep(slugRetryDelay * time.Duration(attempt))
			}
		}
	}()
}

// staleSlugRepos lists live repos whose stamped names differ from what the
// current tracked set grants: the live indexer's stamps differ, a previous
// re-index of the repo did not finish, or (once per repo and grant) the names
// stored on its nodes differ — which is what a restart leaves behind when the
// grant changed while the daemon was down. A repo stamped with empty names is
// left to the legacy backfill.
func (mi *MultiIndexer) staleSlugRepos() []string {
	want := mi.liveRepoSlugs()
	var changed []string
	checker, canCheck := mi.graph.(graph.RepoSlugMismatchChecker)
	mi.mu.RLock()
	idxs := make(map[string]*Indexer, len(want))
	for prefix := range want {
		idxs[prefix] = mi.indexers[prefix]
	}
	mi.mu.RUnlock()
	for prefix, w := range want {
		idx := idxs[prefix]
		if idx == nil {
			continue
		}
		if mi.slugRec.isPending(prefix) {
			changed = append(changed, prefix)
			continue
		}
		if idx.WorkspaceID() == "" || idx.ProjectID() == "" {
			continue
		}
		if idx.WorkspaceID() != w.ws || idx.ProjectID() != w.proj || idx.contractWorkspace != w.contractWorkspace() {
			changed = append(changed, prefix)
			continue
		}
		grant := w.ws + "\x00" + w.proj
		if canCheck && !mi.slugRec.verifiedFor(prefix, grant) {
			if checker.RepoSlugMismatch(prefix, w.ws, w.proj) {
				changed = append(changed, prefix)
				continue
			}
			mi.slugRec.setVerified(prefix, grant)
		}
	}
	return changed
}

// ReconcileSlugAssignments compares the names each live repo was stamped with
// (live and stored) to what the current tracked set grants, and fully
// re-indexes any repo whose names differ (a later-tracked repo's own name, or
// an operator pin, outranks an earlier repo-local claim), so its nodes and
// contracts carry the granted names. A repo stamped with empty names is left to
// the legacy backfill. It returns the number of repos re-indexed.
func (mi *MultiIndexer) ReconcileSlugAssignments() int {
	n, _ := mi.reconcileSlugAssignments()
	return n
}

func (mi *MultiIndexer) reconcileSlugAssignments() (reindexed int, failed []string) {
	if mi == nil || mi.configMgr == nil {
		return 0, nil
	}
	changed := mi.staleSlugRepos()
	sort.Strings(changed)
	// A repo stays pending until its re-index succeeds, so an interrupted or
	// failed pass is retried instead of only logged.
	for _, prefix := range changed {
		mi.slugRec.markPending(prefix, true)
	}
	want := mi.liveRepoSlugs()
	for _, prefix := range changed {
		if _, err := mi.IndexRepo(prefix); err != nil {
			// If the repo was untracked while this pass was running, drop its
			// reconciler entries instead of counting the removal as a failure.
			if mi.GetMetadata(prefix) == nil {
				mi.slugRec.forget(prefix)
				continue
			}
			failed = append(failed, prefix)
			if mi.logger != nil {
				mi.logger.Warn("re-indexing a repository after its workspace/project name changed failed; it will be retried", zap.String("repo", prefix), zap.Error(err))
			}
			continue
		}
		if mi.GetMetadata(prefix) == nil {
			mi.slugRec.forget(prefix)
			continue
		}
		mi.slugRec.markPending(prefix, false)
		if w, ok := want[prefix]; ok {
			mi.slugRec.setVerified(prefix, w.ws+"\x00"+w.proj)
		}
		reindexed++
	}
	if reindexed > 0 {
		mi.ReconcileContractEdges()
	}
	return reindexed, failed
}

// OperatorWorkspaceForCWD returns the workspace the cwd's repository holds by
// operator assignment (its global-config entry's workspace, including names
// the migration pinned), and false for a repo whose workspace is only its own
// default or a name it claimed in its own .gortex.yaml. Remote routing follows
// this value only: a repository cannot route its session to a remote server by
// writing a workspace name into its own config.
func (mi *MultiIndexer) OperatorWorkspaceForCWD(cwd string) (workspace, repoPrefix string, ok bool) {
	if mi == nil || mi.configMgr == nil {
		return "", "", false
	}
	ws, _, prefix, found := mi.ScopeForCWD(cwd)
	if !found || ws == "" {
		return "", "", false
	}
	mi.mu.RLock()
	meta := mi.repos[prefix]
	mi.mu.RUnlock()
	if meta == nil {
		return "", "", false
	}
	var entry *config.RepoEntry
	if e := mi.configMgr.RepoPathLookup()(meta.RootPath); e != nil {
		entry = e
	} else if v, has := mi.slugEntries.Load(prefix); has {
		remembered := v.(config.RepoEntry)
		entry = &remembered
	}
	if entry == nil || entry.Workspace == "" {
		return "", "", false
	}
	// An operator assignment always wins, so it is the granted workspace.
	return entry.Workspace, prefix, true
}
