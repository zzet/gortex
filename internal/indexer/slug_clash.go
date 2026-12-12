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
		cw := claimWS(c)
		var cp string
		if c.cfg != nil {
			cp = c.cfg.Project
		}
		out[c.prefix] = slugPair{
			ws:   grant(c, "workspace", c.opWS, cw, wsTaken),
			proj: grant(c, "project", c.opProj, cp, projTaken),
		}
	}
	return out
}

// gitFamily is the git common directory of root: the key every linked worktree
// of one repository shares with its canonical checkout. "" when unknown, and
// "" for a linked worktree that git itself does not list under that common
// directory: the worktree's gitdir must carry a `gitdir` file pointing back at
// root's `.git`, so a hand-written `.git` file naming another repository's
// directory cannot join its family.
func gitFamily(root string) string {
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
	return pathkey.CanonicalPath(info.GitCommonDir)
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

type slugReconciler struct {
	mu      sync.Mutex
	running bool
	again   bool
	// pending holds repos whose re-index failed or was interrupted; they stay
	// stale until a re-index succeeds. verified remembers, per repo, the grant
	// its stored stamps were last confirmed against.
	pending  map[string]bool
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
	} else {
		delete(r.pending, prefix)
	}
}

func (r *slugReconciler) isPending(prefix string) bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.pending[prefix]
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
		for attempt := 0; ; {
			_, failed := mi.reconcileSlugAssignments()
			r.mu.Lock()
			retry := failed > 0 && attempt < 6
			if !r.again && !retry {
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
		if idx.WorkspaceID() != w.ws || idx.ProjectID() != w.proj {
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

// Workspace stamp states reported by WorkspaceStamps.
const (
	// WorkspaceStampPending: the daemon has loaded new names for the repo
	// but its re-stamp has not started; a reload or restart starts it.
	WorkspaceStampPending = "pending"
	// WorkspaceStampRestamping: the re-index that re-stamps the repo is
	// queued or running.
	WorkspaceStampRestamping = "restamping"
	// WorkspaceStampFailed: the re-stamp re-index failed and its retries are
	// spent; the repo stays mis-stamped until it is re-indexed.
	WorkspaceStampFailed = "failed"
)

// WorkspaceStamp is one tracked repository whose nodes carry, or may still
// carry, a workspace or project name other than the one it is granted now.
// Lookups scoped to the granted workspace miss those nodes, so most of the
// repo's files look absent while every count still adds up.
type WorkspaceStamp struct {
	Repo      string
	Workspace string // granted workspace
	Project   string // granted project
	State     string // one of the WorkspaceStamp* states
	Files     int    // files the repo had at its last index
}

// WorkspaceStamps lists the tracked repos whose name stamps do not match their
// grant, sorted by repo. It reads the live indexers' stamps, the reconciler's
// bookkeeping and the grants (which, for configured repos that are not live
// yet, stats their git directory and reads their stat-cached .gortex.yaml).
// It never queries the store, so a health probe can call it freely; stored
// stamps that differ after a restart are seen once the startup reconcile has
// flagged the repo. Repos stamped
// with empty names are left to the legacy backfill and not listed.
func (mi *MultiIndexer) WorkspaceStamps() []WorkspaceStamp {
	if mi == nil || mi.configMgr == nil {
		return nil
	}
	want := mi.liveRepoSlugs()
	type live struct {
		ws, proj string
		files    int
	}
	repos := make(map[string]live, len(want))
	mi.mu.RLock()
	for prefix := range want {
		idx := mi.indexers[prefix]
		if idx == nil {
			continue
		}
		l := live{ws: idx.WorkspaceID(), proj: idx.ProjectID()}
		if meta := mi.repos[prefix]; meta != nil {
			l.files = meta.FileCount
		}
		repos[prefix] = l
	}
	mi.mu.RUnlock()

	r := &mi.slugRec
	r.mu.Lock()
	running := r.running
	pending := make(map[string]bool, len(r.pending))
	for prefix, on := range r.pending {
		pending[prefix] = on
	}
	r.mu.Unlock()

	var out []WorkspaceStamp
	for prefix, w := range want {
		l, ok := repos[prefix]
		if !ok {
			continue
		}
		state := ""
		switch {
		case pending[prefix] && running:
			state = WorkspaceStampRestamping
		case pending[prefix]:
			state = WorkspaceStampFailed
		case l.ws == "" || l.proj == "":
			continue
		case l.ws != w.ws || l.proj != w.proj:
			state = WorkspaceStampPending
			if running {
				state = WorkspaceStampRestamping
			}
		default:
			continue
		}
		out = append(out, WorkspaceStamp{Repo: prefix, Workspace: w.ws, Project: w.proj, State: state, Files: l.files})
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Repo < out[j].Repo })
	return out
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

func (mi *MultiIndexer) reconcileSlugAssignments() (reindexed, failed int) {
	if mi == nil || mi.configMgr == nil {
		return 0, 0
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
			failed++
			if mi.logger != nil {
				mi.logger.Warn("re-indexing a repository after its workspace/project name changed failed; it will be retried", zap.String("repo", prefix), zap.Error(err))
			}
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
