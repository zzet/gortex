package indexer

import (
	"context"
	"errors"
	"fmt"
	"iter"
	"path/filepath"
	"slices"
	"sort"
	"sync"
	"sync/atomic"
	"time"

	"go.uber.org/zap"

	"github.com/zzet/gortex/internal/config"
	"github.com/zzet/gortex/internal/contracts"
	"github.com/zzet/gortex/internal/graph"
	"github.com/zzet/gortex/internal/pathkey"
	"github.com/zzet/gortex/internal/reach"
	"github.com/zzet/gortex/internal/resolver"
)

// resolveWorkspaceID returns the workspace slug for an indexer
// emitting nodes for the repo with the given fallback prefix.
//
// Resolution order (highest priority first):
//
//  1. RepoEntry.Workspace — user-level override in
//     `~/.gortex/config.yaml`. Lets users pin OSS / read-only
//     repos to a workspace without leaving a `.gortex.yaml` artifact
//     in the repo itself, and lets users override a workspace the
//     repo author chose (the OSS author's slug shouldn't pollute the
//     user's local graph identity).
//  2. `.gortex.yaml::workspace:` — source of truth when the user is
//     the same person who owns the repo (typical for first-party /
//     monorepo setups).
//  3. Falls back to `fallbackPrefix` (the repo prefix). This is the
//     "files without a workspace declaration get workspace =
//     repo-name" default.
//
// Empty `fallbackPrefix` returns "" — single-repo callers that don't
// pass a prefix accept that the workspace slug stays empty, in which
// case the boundary checks treat the node as "no workspace declared"
// and degrade to the legacy RepoPrefix-keyed comparison.
func resolveWorkspaceID(entry *config.RepoEntry, cfg *config.Config, fallbackPrefix string) string {
	if entry != nil && entry.Workspace != "" {
		return entry.Workspace
	}
	if cfg != nil && cfg.Workspace != "" {
		return cfg.Workspace
	}
	return fallbackPrefix
}

// resolveProjectID returns the project slug for an indexer emitting
// nodes for the repo with the given fallback prefix.
//
// Resolution order mirrors resolveWorkspaceID:
//
//  1. RepoEntry.Project — global config override.
//  2. `.gortex.yaml::project:`.
//  3. Per-file `projects[]` paths-glob lookup is the monorepo case.
//     The current implementation stamps a single project slug per
//     repo; the per-file refinement is a follow-up.
//  4. Falls back to `fallbackPrefix` (the repo prefix). Same
//     "missing → repo-name" rule as workspace.
func resolveProjectID(entry *config.RepoEntry, cfg *config.Config, fallbackPrefix string) string {
	if entry != nil && entry.Project != "" {
		return entry.Project
	}
	if cfg != nil && cfg.Project != "" {
		return cfg.Project
	}
	return fallbackPrefix
}

// ScopeForCWD resolves a working directory to the (workspace, project)
// scope of the tracked repo that physically contains it. The longest
// matching repo root wins so a repo nested inside another resolves to
// the inner one.
//
// When cwd is inside no tracked repo but is a PARENT of tracked repos
// (a session started at a workspace root above its repos), it binds to
// the contained repos' workspace — provided they all share one
// effective workspace slug. A single contained repo keeps its full
// scope (home repo included, so locality ranking works); several repos
// in one workspace bind with no home repo. Contained repos spanning
// DIFFERENT workspaces fail closed: a single-workspace session scope
// cannot express the union, and widening silently would cross the
// isolation boundary.
//
// ok is false when neither direction matches — callers MUST fail
// closed (return no cross-workspace data) rather than widening to the
// global graph.
//
// A repo whose effective WorkspaceID is empty (no `.gortex.yaml::
// workspace:` and no global-config override) is treated as its own
// singleton workspace keyed on the repo prefix — the same fallback
// rule resolveWorkspaceID and QueryOptions.scopeAllows use, so the
// session boundary stays consistent with the node stamps.
func (mi *MultiIndexer) ScopeForCWD(cwd string) (workspaceID, projectID, repoPrefix string, ok bool) {
	if mi == nil || cwd == "" {
		return "", "", "", false
	}
	cwd = filepath.Clean(cwd)

	mi.mu.RLock()
	defer mi.mu.RUnlock()

	bestPrefix := mi.bestRepoPrefixForPathLocked(cwd)
	if bestPrefix == "" {
		// Reverse containment only. A root too broad to be anyone's
		// project lexically contains every tracked repo, so it must not
		// bind here either — `/` over a set of repos that happen to share
		// one declared slug would otherwise resolve to that whole
		// workspace, walking straight past the same guard in
		// ContainedReposScope.
		if unsafeScopeRootReason(cwd) != "" {
			return "", "", "", false
		}
		return mi.scopeForWorkspaceRootLocked(cwd)
	}

	ws, proj := bestPrefix, bestPrefix
	if idx := mi.indexers[bestPrefix]; idx != nil {
		if v := idx.WorkspaceID(); v != "" {
			ws = v
		}
		if v := idx.ProjectID(); v != "" {
			proj = v
		}
	}
	return ws, proj, bestPrefix, true
}

// bestRepoPrefixForPathLocked returns the innermost repository containing
// path. It deliberately completes one lexical pass before touching the
// filesystem: a request inside one of many ordinarily-spelled repositories
// must not EvalSymlinks every unrelated root before reaching its match. Only
// when no lexical root matches do we canonicalize the candidate once and
// compare it with canonical roots. Caller holds mi.mu (read or write).
func (mi *MultiIndexer) bestRepoPrefixForPathLocked(path string) string {
	if prefix := mi.bestRepoPrefixForSpellingLocked(filepath.Clean(path), false); prefix != "" {
		return prefix
	}
	return mi.bestRepoPrefixForSpellingLocked(pathkey.CanonicalPath(path), true)
}

func (mi *MultiIndexer) bestRepoPrefixForSpellingLocked(path string, canonicalRoots bool) string {
	var bestPrefix string
	bestLen := -1
	for prefix, meta := range mi.repos {
		if meta == nil {
			continue
		}
		root := filepath.Clean(meta.RootPath)
		if root == "" || root == "." {
			continue
		}
		if canonicalRoots {
			root = pathkey.CanonicalPath(root)
		}
		if pathkey.HasPathPrefix(path, root) && len(root) > bestLen {
			bestPrefix = prefix
			bestLen = len(root)
		}
	}
	return bestPrefix
}

// ContainedReposScope resolves a working directory that CONTAINS tracked
// repos — a session opened at a root above its repos — to the exact set of
// repo prefixes rooted under it, together with the effective workspace slug
// of each.
//
// It is ScopeForCWD's reverse-containment arm without the
// one-workspace-slug requirement. That requirement exists because a session
// scope is a single slug and a union cannot be expressed as one; this
// function answers a different question, whose answer needs no slug at all:
// which tracked repos does this directory physically contain? Callers MUST
// enforce the returned prefixes as a hard allow-set. Doing so is strictly
// narrower than binding to a slug: a slug names every repo that declares it,
// wherever it sits on disk, whereas containment names only what lies under
// this cwd.
//
// The returned workspaces are informational — they let a `workspace:`
// selector narrow *within* the session. They must never widen it.
//
// ok is false when cwd contains no tracked repo; the caller then fails
// closed exactly as before.
//
// A root too broad to be anyone's project — `/`, a Windows drive root,
// the home directory, or an ancestor of it that is not a git work-tree
// root — is refused outright even though it lexically contains every
// tracked repo. Containment is only a meaningful boundary when the
// directory was a deliberate choice, and the first three are what an
// editor hands us when it has NOT made one: resolveLaunchCWD falls back to
// them when no workspace hint is available. Binding them would turn "the
// client forgot to set a cwd" into a session scoped to the entire graph.
func (mi *MultiIndexer) ContainedReposScope(cwd string) (repos []string, workspaces []string, ok bool) {
	if mi == nil || cwd == "" {
		return nil, nil, false
	}
	cwd = filepath.Clean(cwd)
	if unsafeScopeRootReason(cwd) != "" {
		return nil, nil, false
	}

	mi.mu.RLock()
	defer mi.mu.RUnlock()

	seenWS := make(map[string]bool)
	for prefix, meta := range mi.repos {
		if meta == nil {
			continue
		}
		root := filepath.Clean(meta.RootPath)
		if root == "" || root == "." || !pathkey.CanonicalHasPathPrefix(root, cwd) {
			continue
		}
		repos = append(repos, prefix)
		if ws := mi.effectiveWorkspaceLocked(prefix); !seenWS[ws] {
			seenWS[ws] = true
			workspaces = append(workspaces, ws)
		}
	}
	if len(repos) == 0 {
		return nil, nil, false
	}
	sort.Strings(repos)
	sort.Strings(workspaces)
	return repos, workspaces, true
}

// unsafeScopeRootReason applies the broad-root guard to a session cwd before
// it binds the repositories below it. UnsafeIndexRootReason already checks
// the spelling a client supplied, its symlink-resolved form and its
// filesystem identity, so a link to $HOME or / cannot bind a session to every
// repository below that root. A git workspace that contains $HOME (a
// devcontainer) binds, consistent with tracking it.
func unsafeScopeRootReason(root string) string {
	return UnsafeIndexRootReason(root)
}

// effectiveWorkspaceLocked returns a tracked repo's effective workspace
// slug under the singleton fallback every scope path shares: a repo that
// declares none is its own workspace, keyed on its repo prefix. Caller
// holds mi.mu (read).
func (mi *MultiIndexer) effectiveWorkspaceLocked(prefix string) string {
	if idx := mi.indexers[prefix]; idx != nil {
		if v := idx.WorkspaceID(); v != "" {
			return v
		}
	}
	return prefix
}

// scopeForWorkspaceRootLocked is ScopeForCWD's reverse-containment
// fallback: cwd contains tracked repos instead of living inside one.
// Caller holds mi.mu (read).
func (mi *MultiIndexer) scopeForWorkspaceRootLocked(cwd string) (workspaceID, projectID, repoPrefix string, ok bool) {
	var (
		contained []string // repo prefixes rooted under cwd
		sharedWS  string
	)
	for prefix, meta := range mi.repos {
		if meta == nil {
			continue
		}
		root := filepath.Clean(meta.RootPath)
		if root == "" || root == "." || !pathkey.CanonicalHasPathPrefix(root, cwd) {
			continue
		}
		ws := mi.effectiveWorkspaceLocked(prefix) // singleton fallback, same rule as ReposInWorkspace
		if len(contained) > 0 && ws != sharedWS {
			return "", "", "", false // spans workspaces — fail closed
		}
		sharedWS = ws
		contained = append(contained, prefix)
	}
	switch len(contained) {
	case 0:
		return "", "", "", false
	case 1:
		prefix := contained[0]
		proj := prefix
		if idx := mi.indexers[prefix]; idx != nil {
			if v := idx.ProjectID(); v != "" {
				proj = v
			}
		}
		return sharedWS, proj, prefix, true
	default:
		// Several repos, one workspace: no single home repo or project.
		return sharedWS, "", "", true
	}
}

// ReposInWorkspace returns the set of repo prefixes whose effective
// workspace slug equals workspaceID. It is the complete list of repos
// a workspace-scoped session is permitted to see — used to bound the
// query surface for handlers that filter by repo prefix rather than
// routing through the engine's WorkspaceID-aware traversal.
//
// The effective slug follows the same singleton fallback as
// ScopeForCWD: a repo with no declared workspace is its own workspace
// keyed on the repo prefix.
func (mi *MultiIndexer) ReposInWorkspace(workspaceID string) map[string]bool {
	out := make(map[string]bool)
	if mi == nil || workspaceID == "" {
		return out
	}
	mi.mu.RLock()
	defer mi.mu.RUnlock()
	for prefix := range mi.repos {
		ws := prefix
		if idx := mi.indexers[prefix]; idx != nil {
			if v := idx.WorkspaceID(); v != "" {
				ws = v
			}
		}
		if ws == workspaceID {
			out[prefix] = true
		}
	}
	return out
}

// RepoWorkspaceGroups splits contract analysis by configured workspace.
// Unconfigured repos share one default group. Session scope is unchanged.
func (mi *MultiIndexer) RepoWorkspaceGroups(repos []string) [][]string {
	if len(repos) == 0 {
		return nil
	}
	sorted := slices.Clone(repos)
	sort.Strings(sorted)
	sorted = slices.Compact(sorted)
	index := make(map[string]int)
	var groups [][]string
	mi.mu.RLock()
	defer mi.mu.RUnlock()
	for _, repo := range sorted {
		var ws string
		if idx := mi.indexers[repo]; idx != nil {
			ws = idx.contractWorkspace
		}
		at, ok := index[ws]
		if !ok {
			at = len(groups)
			index[ws] = at
			groups = append(groups, nil)
		}
		groups[at] = append(groups[at], repo)
	}
	return groups
}

// BackfillWorkspaceSlugs walks every node and contract attached to
// the MultiIndexer's tracked repos and stamps WorkspaceID / ProjectID
// from the per-repo `.gortex.yaml` whenever those fields are empty.
//
// This closes the upgrade gap: a snapshot written by a daemon
// before WorkspaceID existed has WorkspaceID="" everywhere; gob
// decodes additive fields as zero. Without backfill, EffectiveWorkspace
// falls back to RepoPrefix and explicit shared-workspace setups
// (multiple repos declaring `workspace: shared`) silently lose
// identity until every file is touched. This pass re-stamps them
// once at warmup.
//
// Returns the count of nodes and contracts updated for telemetry.
// Idempotent: re-running on an already-stamped graph is a no-op.
func (mi *MultiIndexer) BackfillWorkspaceSlugs() (nodesStamped, contractsStamped int) {
	nodesStamped, contractsStamped, _ = mi.BackfillWorkspaceSlugsWithImpact()
	return nodesStamped, contractsStamped
}

// BackfillWorkspaceSlugsWithImpact preserves BackfillWorkspaceSlugs' changed-row
// telemetry and separately reports node stamps that can alter effective
// workspace eligibility. Backends without the exact-impact capability fail
// closed by reporting every changed node as resolution-affecting.
func (mi *MultiIndexer) BackfillWorkspaceSlugsWithImpact() (nodesStamped, contractsStamped, resolutionAffected int) {
	return mi.backfillWorkspaceSlugsWithImpact()
}

// backfillWorkspaceSlugsWithImpact retains public changed-row telemetry and
// separately reports stamps that can alter cross-workspace eligibility.
func (mi *MultiIndexer) backfillWorkspaceSlugsWithImpact() (nodesStamped, contractsStamped, resolutionAffected int) {
	if mi == nil || mi.graph == nil || mi.configMgr == nil {
		return 0, 0, 0
	}
	mi.mu.RLock()
	repoMeta := make(map[string]string, len(mi.repos))
	for prefix, meta := range mi.repos {
		if meta != nil {
			repoMeta[prefix] = meta.RootPath
		}
	}
	mi.mu.RUnlock()

	type slugs struct{ ws, proj string }
	bySlug := make(map[string]slugs, len(repoMeta))
	// Map each repo prefix to its global-config RepoEntry so we honour
	// the user-level workspace/project override even on backfill.
	for prefix, root := range repoMeta {
		// Make sure the per-repo `.gortex.yaml` is loaded — at warmup
		// time TrackRepoCtx/ReconcileRepoCtx already calls this, but
		// run defensively in case BackfillWorkspaceSlugs is invoked
		// on a path that didn't.
		mi.configMgr.LoadWorkspaceConfig(prefix, root)
	}
	// Operator overrides (global-config entries) and the one-owner-per-name
	// rule for repo-local names are applied together, once for all repos.
	for prefix, sp := range mi.liveRepoSlugs() {
		bySlug[prefix] = slugs{ws: sp.ws, proj: sp.proj}
	}
	// Stored names that no longer match the grant (a restart after a name
	// changed) are re-stamped in the background.
	defer mi.scheduleSlugReconcile()

	slugRows := make([]graph.WorkspaceSlug, 0, len(bySlug))
	for prefix, s := range bySlug {
		slugRows = append(slugRows, graph.WorkspaceSlug{
			RepoPrefix: prefix,
			Workspace:  s.ws,
			Project:    s.proj,
		})
	}
	sort.Slice(slugRows, func(i, j int) bool { return slugRows[i].RepoPrefix < slugRows[j].RepoPrefix })
	if backfiller, ok := mi.graph.(graph.WorkspaceSlugImpactBackfiller); ok {
		result := backfiller.BackfillWorkspaceSlugsWithImpact(slugRows)
		nodesStamped = result.Changed
		resolutionAffected = result.ResolutionAffected
	} else if backfiller, ok := mi.graph.(graph.WorkspaceSlugBackfiller); ok {
		nodesStamped = backfiller.BackfillWorkspaceSlugs(slugRows)
		// Unknown implementations do not expose the effective-boundary delta;
		// fail closed and preserve the former full-resolve behavior.
		resolutionAffected = nodesStamped
	}

	// Per-repo contract registries: rehydrated from snapshot they
	// carry RepoPrefix but no Workspace/Project slugs.
	mi.mu.RLock()
	indexers := make(map[string]*Indexer, len(mi.indexers))
	for k, v := range mi.indexers {
		indexers[k] = v
	}
	mi.mu.RUnlock()
	for prefix, idx := range indexers {
		s, ok := bySlug[prefix]
		if !ok {
			continue
		}
		reg := idx.ContractRegistry()
		if reg == nil {
			continue
		}
		all := reg.All()
		fresh := make([]contracts.Contract, 0, len(all))
		dirty := false
		for _, c := range all {
			if (c.WorkspaceID == "" && s.ws != "") || (c.ProjectID == "" && s.proj != "") {
				if c.WorkspaceID == "" {
					c.WorkspaceID = s.ws
				}
				if c.ProjectID == "" {
					c.ProjectID = s.proj
				}
				dirty = true
				contractsStamped++
			}
			fresh = append(fresh, c)
		}
		if dirty {
			reg.Clear()
			for _, c := range fresh {
				reg.Add(c)
			}
		}
	}
	return nodesStamped, contractsStamped, resolutionAffected
}

// RunGlobalResolve runs a cross-repo + cross-workspace resolution
// pass over the merged graph, then reconciles contract bridge edges.
// Used post-warmup (after BackfillWorkspaceSlugs) and any other time
// the daemon needs to refresh cross-repo edges without re-indexing
// every file. Idempotent — safe to call repeatedly.
func (mi *MultiIndexer) RunGlobalResolve() {
	mi.runCrossRepoResolve(true)
}

// RunGlobalResolveContext is the producer-owned variant used during daemon
// startup, so shutdown does not replace an expired context with Background.
func (mi *MultiIndexer) RunGlobalResolveContext(ctx context.Context) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	return mi.runCrossRepoResolveContext(ctx, true)
}

// RetryStartupResolve reruns a startup resolve that failed, after the
// watchers may have started. master reruns the whole-graph master resolve
// (RunPreEnrichResolve) ahead of the cross-repo pass; the cross-repo pass
// alone does not replace it, because its same-repo tier matches by name only.
// Without master it reruns the whole-graph cross-repo catch-up. Either way the
// derived links follow (implements, overrides, tests, capabilities and so on):
// the startup derived them from the references that were bound by then. A write
// the store refuses anywhere in this fails the retry.
//
// It holds the batch transition gate's write side and the reachability
// topology writer for the complete pass, as EndBatch does, so every watcher,
// MCP and janitor mutation waits at batch admission before taking a lane and
// runs wholly before or after it.
//
// Edits and watcher batches wait for the whole pass; the hold is logged.
func (mi *MultiIndexer) RetryStartupResolve(ctx context.Context, master bool) error {
	mi.batchMutationGate.Lock()
	held := time.Now()
	defer func() {
		mi.batchMutationGate.Unlock()
		mi.logger.Info("indexer: startup resolve retry released mutation admission",
			zap.Bool("master", master), zap.Duration("held", time.Since(held)))
	}()
	if err := ctx.Err(); err != nil {
		return err
	}
	finishTopologyMutation := reach.BeginTopologyMutation(mi.graph)
	defer finishTopologyMutation(true)
	refusedBefore := refusedRebinds(mi.graph)
	if master {
		// The gate's write side is held here, so the go.mod drain inside takes
		// repository lanes only (goModGateHeld): batch admission would wait on
		// this hold.
		if err := mi.runPreEnrichResolve(ctx, nil, nil, goModGateHeld); err != nil {
			return err
		}
		// RunPreEnrichResolve's cross-repo pass leaves contract bridges to the
		// later global pass, which a startup retry does not run.
		mi.ReconcileContractEdges()
	} else if err := mi.runCrossRepoResolveContext(ctx, true); err != nil {
		return err
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	mi.runGlobalGraphPassesTopologyHeld(ctx, nil, false)
	// Those passes do not report a refused write themselves.
	if refusedRebinds(mi.graph) != refusedBefore {
		return fmt.Errorf("derive links after the startup resolve: %w", resolver.ErrReindexWriteRefused)
	}
	return ctx.Err()
}

// refusedRebinds samples how many rebind batches the store dropped so far
// (store_sqlite.Store.RefusedRebinds); a store without that count drops none. The
// store counts for all its writers, so a step that compares two samples also
// repeats or fails for a write that another one lost meanwhile.
func refusedRebinds(g graph.Store) int64 {
	if counter, ok := g.(interface{ RefusedRebinds() int64 }); ok {
		return counter.RefusedRebinds()
	}
	return 0
}

const (
	derivationTries       = 2
	derivationRetryBudget = 5 * time.Second
)

func (mi *MultiIndexer) SetDerivationRetryBudgetForTest(budget time.Duration) {
	mi.derivationBudget = budget
}

func (mi *MultiIndexer) retryBudget() time.Duration {
	if mi.derivationBudget > 0 {
		return mi.derivationBudget
	}
	return derivationRetryBudget
}

func (mi *MultiIndexer) graphWithRebindBudget(budget time.Duration) graph.Store {
	if limiter, ok := mi.graph.(interface {
		WithRebindWaitBudget(time.Duration) graph.Store
	}); ok {
		return limiter.WithRebindWaitBudget(budget)
	}
	return mi.graph
}

// RetryStartupDerivation derives the links of the whole graph again, without
// resolving references. It holds the batch gate's write side meanwhile, so edits
// wait for it, and it fails if the store refuses one of its writes, as in
// RetryStartupResolve: keep the two in step.
func (mi *MultiIndexer) RetryStartupDerivation(ctx context.Context) error {
	mi.batchMutationGate.Lock()
	held := time.Now()
	defer func() {
		mi.batchMutationGate.Unlock()
		mi.logger.Info("indexer: startup derivation retry released mutation admission", zap.Duration("held", time.Since(held)))
	}()
	if err := ctx.Err(); err != nil {
		return err
	}
	finishTopologyMutation := reach.BeginTopologyMutation(mi.graph)
	defer finishTopologyMutation(true)
	refusedBefore := refusedRebinds(mi.graph)
	mi.runGlobalGraphPassesOn(ctx, mi.graphWithRebindBudget(mi.retryBudget()), nil, false)
	if err := ctx.Err(); err != nil {
		return err
	}
	if refusedRebinds(mi.graph) != refusedBefore {
		return fmt.Errorf("derive links: %w", resolver.ErrReindexWriteRefused)
	}
	return nil
}

func (mi *MultiIndexer) repeatRefusedDerivation(ctx context.Context, derive func(graph.Store)) error {
	g := mi.graph
	for try := 1; ; try++ {
		before := refusedRebinds(mi.graph)
		started := time.Now()
		derive(g)
		took := time.Since(started)
		if err := ctx.Err(); err != nil {
			return err
		}
		if refusedRebinds(mi.graph) == before {
			return nil
		}
		if try == derivationTries {
			return fmt.Errorf("derive links: %w", resolver.ErrReindexWriteRefused)
		}
		mi.logger.Warn("indexer: the store refused a write of the derived links; deriving them again")
		g = mi.graphWithRebindBudget(min(mi.retryBudget(), took))
	}
}

// SetResolveRecoveredRepoHookForTest installs a hook on mi that fires inside
// ResolveRecoveredRepo at deterministic phase boundaries ("before_publish"
// before acquiring the reachability topology writer, and "mid_publish" inside
// the topology mutation between cross-repo frontier resolution and the Go
// module / contract follow-ups). It returns a restore function. Production
// never installs one.
func (mi *MultiIndexer) SetResolveRecoveredRepoHookForTest(hook func(phase, prefix string)) (restore func()) {
	var ptr *func(phase, prefix string)
	if hook != nil {
		ptr = &hook
	}
	previous := mi.resolveRecoveredRepoHook.Swap(ptr)
	return func() { mi.resolveRecoveredRepoHook.Store(previous) }
}

func (mi *MultiIndexer) fireResolveRecoveredRepoHook(phase, prefix string) {
	if ptr := mi.resolveRecoveredRepoHook.Load(); ptr != nil && *ptr != nil {
		(*ptr)(phase, prefix)
	}
}

// ResolveRecoveredRepo refreshes cross-repo references, Go/npm consumers, and
// contract bridges for one repository that recovered in the background after
// startup. Unlike RetryStartupResolve, it runs under the recovered repository's
// own topology mutation lane (shared batch admission) rather than holding
// batchMutationGate exclusively, so edits and watcher batches in unrelated
// repositories never wait at admission. Edge publication runs under
// beginRepositoryTopologyMutation, matching TrackRepoCtx, so reachability
// readers and consumer-repository mutations cannot observe half-published
// cross-repo edges and reachability caches are invalidated when edges change.
func (mi *MultiIndexer) ResolveRecoveredRepo(ctx context.Context, prefix string) error {
	if mi == nil || prefix == "" {
		return nil
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	mi.mu.RLock()
	idx := mi.indexers[prefix]
	mi.mu.RUnlock()
	if idx == nil {
		return nil
	}
	return mi.coordinateRepositoryTopologyMutation(ctx, idx, func() error {
		if err := ctx.Err(); err != nil {
			return err
		}
		files := graph.ReadRepoFilePaths(mi.graph, prefix, "", nil, nil)
		if npmFiles := mi.npmConsumerFilesForRepoContext(ctx, prefix); len(npmFiles) > 0 {
			files = append(files, npmFiles...)
		}
		mi.fireResolveRecoveredRepoHook("before_publish", prefix)
		if err := ctx.Err(); err != nil {
			return err
		}
		finishTopologyMutation := mi.beginRepositoryTopologyMutation(ctx)
		topologyChanged := false
		defer func() { finishTopologyMutation(topologyChanged) }()
		var resolveErr error
		if len(files) > 0 {
			stats := mi.runCrossRepoResolveFiles(files)
			if stats.Mutated() {
				topologyChanged = true
			}
			if stats != nil && stats.WriteRefused {
				resolveErr = errors.Join(resolveErr, resolver.ErrReindexWriteRefused)
			}
		}
		mi.fireResolveRecoveredRepoHook("mid_publish", prefix)
		if err := ctx.Err(); err != nil {
			return err
		}
		goRes, err := mi.postPublishGoModulesForRecovery(ctx, idx)
		if err != nil {
			mi.logger.Warn("post-recovery Go module follow-up", zap.String("repo", prefix), zap.Error(err))
			resolveErr = errors.Join(resolveErr, err)
		}
		if goRes.RefusedForScope || goRes.StillOwed {
			resolveErr = errors.Join(resolveErr, resolver.ErrReindexWriteRefused)
		}
		if goRes.Mutated {
			topologyChanged = true
		}
		if contractChanged, _ := mi.reconcileContractEdgesTracked(); contractChanged {
			topologyChanged = true
		}
		if err := ctx.Err(); err != nil {
			return err
		}
		return resolveErr
	})
}

// runCrossRepoResolve runs the cross-repo resolver over the shared graph,
// lifting references that span repo boundaries. When reconcileContracts is
// true it also reconciles contract-bridge edges; the pre-enrichment resolve
// stage (RunPreEnrichResolve) passes false because the contract pass has not
// committed its nodes yet.
//
// The pass is deliberately whole-graph. Unlike the same-repo master resolve
// (which the warm restart scopes to the changed repos), the cross-repo pass
// cannot be scoped to the changed repos' own out-edges: an INBOUND reference
// from an unchanged repo into a symbol a changed repo just added is owned by
// the unchanged repo, so a changed-repo-scoped edge set never contains it, and
// a bare unresolved name gives no hint which repo it will bind into. Resolving
// only the changed repos' out-edges here left those inbound edges unbound until
// the post-enrichment global resolve, so cross-repo queries returned incomplete
// results for the whole enrichment window even though the daemon reported ready.
func (mi *MultiIndexer) newCrossRepoResolver() *resolver.CrossRepoResolver {
	if mi == nil || mi.graph == nil {
		return nil
	}
	cr := resolver.NewCrossRepo(mi.graph)
	cr.SetIncomingBacklog(&mi.incomingBacklog)
	cr.SetLogger(mi.logger)
	cr.SetCrossWorkspaceDepLookup(mi.crossWorkspacePassLookup())
	modules, revision := mi.goModuleSnapshot()
	cr.SetGoModules(modules)
	cr.SetGoModuleReplacements(mi.trackedGoModuleReplacements())
	cr.SetGoModuleDepRetry(&mi.goModuleRetry, revision)
	cr.SetNpmAliasResolver(mi.npmAliasResolver())
	cr.SetNpmDependencyLookup(mi.npmDependencyLookup())
	lookup, recheck := mi.npmPackageLookups()
	cr.SetNpmPackageLookup(lookup)
	cr.SetNpmRequireRecheck(recheck)
	cr.SetPathAliasResolver(mi.pathAliasResolver())
	cr.SetWorkspaceMembership(mi.workspaceMembershipResolver())
	cr.SetRetryStateBridge(
		mi.takePendingCrossRepoRepoints,
		mi.savePendingCrossRepoRepoints,
		mi.hasPendingCrossRepoForRepo,
		mi.knownRepoPrefixes,
	)
	mi.applyRemoteStitch(cr)
	return cr
}

func (mi *MultiIndexer) runCrossRepoResolve(reconcileContracts bool) {
	if err := mi.runCrossRepoResolveContext(context.Background(), reconcileContracts); err != nil {
		mi.logger.Error("cross-repo resolve", zap.Error(err))
	}
}

func (mi *MultiIndexer) runCrossRepoResolveContext(ctx context.Context, reconcileContracts bool) error {
	cr := mi.newCrossRepoResolver()
	if cr == nil {
		return nil
	}
	mi.mu.RLock()
	indexers := make([]*Indexer, 0, len(mi.indexers))
	for _, idx := range mi.indexers {
		indexers = append(indexers, idx)
	}
	mi.mu.RUnlock()
	for _, idx := range indexers {
		edges := idx.resolver.TakeDeferredGoModuleEdges()
		if err := cr.ResolveDeferredGoModuleEdges(edges); err != nil {
			return err
		}
		mi.synthesizeDeferredGoModuleCalls(idx, edges)
	}
	_, resolveErr := cr.ResolveAllContext(ctx)
	if resolveErr != nil && !errors.Is(resolveErr, resolver.ErrReindexWriteRefused) {
		return resolveErr
	}
	if ctx != nil {
		if err := ctx.Err(); err != nil {
			return err
		}
	}
	if reconcileContracts {
		mi.ReconcileContractEdges()
	}
	// Bounded by the calls this pass actually bound; the deferred
	// fallback lane runs with no global test-edges pass behind it.
	mi.finishGoModuleCalls(cr)
	mi.reconcileRetargetedTestCalls(cr.TakeRetargetedTestCallFiles())
	return resolveErr
}

// runCrossRepoResolveFiles binds both outgoing and incoming unresolved edges
// for one coordinated mutation frontier. Its caller owns the repository lane
// and the topology-writer gates of every repository the mutation can affect, so
// the graph cannot expose a half-resolved batch between same-repo, semantic,
// and cross-repository phases.
func (mi *MultiIndexer) runCrossRepoResolveFiles(filePaths []string) *resolver.CrossRepoStats {
	return mi.runCrossRepoResolveMutationFiles(filePaths, filePaths)
}

// runCrossRepoResolveFilesBounded is runCrossRepoResolveFiles plus the incoming
// leg's admission fact, for a caller that must fall back to the whole-graph
// pass when the frontier's incoming half was refused for size.
func (mi *MultiIndexer) runCrossRepoResolveFilesBounded(filePaths []string) (*resolver.CrossRepoStats, resolver.CrossRepoIncomingAdmission) {
	if len(filePaths) == 0 {
		return nil, resolver.CrossRepoIncomingAdmission{}
	}
	cr := mi.newCrossRepoResolver()
	if cr == nil {
		return nil, resolver.CrossRepoIncomingAdmission{}
	}
	stats, admission := cr.ResolveMutationFrontiersBounded(filePaths, filePaths, filePaths)
	if mi.finishGoModuleCalls(cr) {
		stats.MarkMutated()
	}
	if retargeted := cr.TakeRetargetedTestCallFiles(); len(retargeted) > 0 {
		mi.reconcileRetargetedTestCalls(retargeted)
		stats.MarkMutated()
	}
	return stats, admission
}

func (mi *MultiIndexer) runCrossRepoResolveMutationFiles(resolutionFiles, materializationFiles []string) *resolver.CrossRepoStats {
	return mi.runCrossRepoResolveMutationFrontiers(resolutionFiles, materializationFiles, materializationFiles)
}

func (mi *MultiIndexer) runCrossRepoResolveMutationFrontiers(resolutionFiles, edgeSourceFiles, definitionFiles []string) *resolver.CrossRepoStats {
	return mi.runCrossRepoResolveMutation("", nil, resolutionFiles, edgeSourceFiles, definitionFiles, nil, 0)
}

// runCrossRepoResolveForRepo is runCrossRepoResolveFiles for the catch-up of one
// repository's mutation. evidence is what the repository's own pass learned
// about the references parked on the names it declares (nil without any).
func (mi *MultiIndexer) runCrossRepoResolveForRepo(repoPrefix string, evidence *resolver.IncomingEvidence, files []string, observe func(time.Time, time.Time), maxWait time.Duration) *resolver.CrossRepoStats {
	return mi.runCrossRepoResolveMutation(repoPrefix, evidence, files, files, files, observe, maxWait)
}

func (mi *MultiIndexer) runCrossRepoResolveMutation(repoPrefix string, evidence *resolver.IncomingEvidence, resolutionFiles, edgeSourceFiles, definitionFiles []string, observe func(time.Time, time.Time), maxWait time.Duration) *resolver.CrossRepoStats {
	if len(resolutionFiles) == 0 && len(edgeSourceFiles) == 0 && len(definitionFiles) == 0 {
		return nil
	}
	cr := mi.newCrossRepoResolver()
	if cr == nil {
		return nil
	}
	cr.SetMutation(repoPrefix, evidence)
	stats := cr.ResolveMutationFrontiersObservedWithTimeout(resolutionFiles, edgeSourceFiles, definitionFiles, observe, maxWait)
	if maxWait > 0 && stats != nil && stats.WriteRefused {
		return stats
	}
	if mi.finishGoModuleCalls(cr) {
		stats.MarkMutated()
	}
	if retargeted := cr.TakeRetargetedTestCallFiles(); len(retargeted) > 0 {
		mi.reconcileRetargetedTestCalls(retargeted)
		stats.MarkMutated()
	}
	return stats
}

// runCrossRepoResolveOwed runs a cross-repository pass over what earlier ones
// left in the incoming backlog, and reports whether the store refused a write.
func (mi *MultiIndexer) runCrossRepoResolveOwed() (refused bool) {
	cr := mi.newCrossRepoResolver()
	if cr == nil {
		return false
	}
	stats := cr.ResolveOwedIncoming()
	mi.finishGoModuleCalls(cr)
	mi.reconcileRetargetedTestCalls(cr.TakeRetargetedTestCallFiles())
	return stats.WriteRefused
}

// crossWorkspaceLookup builds a resolver.CrossWorkspaceDepLookup from
// the MultiIndexer's per-repo configs. The closure captures `mi` so a
// post-construction config reload (`Reload` on the ConfigManager) is
// picked up automatically — each call walks the current per-repo
// configs and aggregates declarations whose source workspace matches.
//
// Why iterate per-repo: the schema places `cross_workspace_deps`
// inside a repo's `.gortex.yaml`, keyed implicitly to that repo's
// `workspace`. Two repos can both declare workspace = "tuck" with
// overlapping but possibly extended dep lists; the union forms the
// effective rule set for source workspace "tuck".
type crossWorkspaceRuleSnapshot struct {
	revision         uint64
	repoCount        int
	rulesByWorkspace map[string][]resolver.CrossWorkspaceDepRule
}

func (mi *MultiIndexer) buildCrossWorkspaceRuleSnapshot() *crossWorkspaceRuleSnapshot {
	if mi == nil || mi.configMgr == nil {
		return &crossWorkspaceRuleSnapshot{rulesByWorkspace: make(map[string][]resolver.CrossWorkspaceDepRule)}
	}

	for {
		revision := mi.configMgr.Revision()
		rulesByWorkspace, repoCount := mi.collectCrossWorkspaceRules()
		if revision == mi.configMgr.Revision() {
			return &crossWorkspaceRuleSnapshot{
				revision:         revision,
				repoCount:        repoCount,
				rulesByWorkspace: rulesByWorkspace,
			}
		}
	}
}

func (mi *MultiIndexer) crossWorkspaceRepoCount() int {
	if mi == nil {
		return 0
	}
	mi.mu.RLock()
	count := len(mi.repos)
	mi.mu.RUnlock()
	return count
}

func (mi *MultiIndexer) collectCrossWorkspaceRules() (map[string][]resolver.CrossWorkspaceDepRule, int) {
	rulesByWorkspace := make(map[string][]resolver.CrossWorkspaceDepRule)
	mi.mu.RLock()
	repoPrefixes := make([]string, 0, len(mi.repos))
	roots := make(map[string]string, len(mi.repos))
	for prefix, meta := range mi.repos {
		repoPrefixes = append(repoPrefixes, prefix)
		if meta != nil {
			roots[prefix] = meta.RootPath
		}
	}
	repoCount := len(mi.repos)
	mi.mu.RUnlock()
	sort.Strings(repoPrefixes)
	// Live prefixes already have an owner. Read overrides by that owner's
	// root without resolving configured collisions or reading other workspaces.
	liveSlugs := mi.liveRepoSlugs()
	for _, prefix := range repoPrefixes {
		cfg := mi.configMgr.GetRepoConfig(prefix)
		if cfg == nil {
			continue
		}
		repoWS := liveSlugs[prefix].ws
		for _, dep := range cfg.CrossWorkspaceDeps {
			if dep.Workspace == "" {
				continue
			}
			rulesByWorkspace[repoWS] = append(rulesByWorkspace[repoWS], resolver.CrossWorkspaceDepRule{
				Workspace: dep.Workspace,
				Modules:   append([]string(nil), dep.Modules...),
			})
		}
	}
	return rulesByWorkspace, repoCount
}

// crossWorkspacePassLookup freezes one immutable config snapshot for an
// individual cross-repository pass, so a concurrent reload cannot change
// eligibility rules halfway through that pass.
func (mi *MultiIndexer) crossWorkspacePassLookup() resolver.CrossWorkspaceDepLookup {
	snapshot := mi.buildCrossWorkspaceRuleSnapshot()
	return func(sourceWS string) []resolver.CrossWorkspaceDepRule {
		return snapshot.rulesByWorkspace[sourceWS]
	}
}

// crossWorkspaceLookup is the long-lived watcher lookup. It keeps its hot path
// allocation-free while rebuilding the immutable snapshot once per config
// revision so ConfigManager.Reload remains visible without watcher restart.
func (mi *MultiIndexer) crossWorkspaceLookup() resolver.CrossWorkspaceDepLookup {
	if mi == nil || mi.configMgr == nil {
		return func(string) []resolver.CrossWorkspaceDepRule { return nil }
	}

	var current atomic.Pointer[crossWorkspaceRuleSnapshot]
	var refreshMu sync.Mutex
	current.Store(mi.buildCrossWorkspaceRuleSnapshot())

	return func(sourceWS string) []resolver.CrossWorkspaceDepRule {
		snapshot := current.Load()
		configRevision := mi.configMgr.Revision()
		repoCount := mi.crossWorkspaceRepoCount()
		if snapshot.revision != configRevision || snapshot.repoCount != repoCount {
			refreshMu.Lock()
			snapshot = current.Load()
			configRevision = mi.configMgr.Revision()
			repoCount = mi.crossWorkspaceRepoCount()
			if snapshot.revision != configRevision || snapshot.repoCount != repoCount {
				snapshot = mi.buildCrossWorkspaceRuleSnapshot()
				current.Store(snapshot)
			}
			refreshMu.Unlock()
		}
		// The snapshot is immutable after construction. Resolver consumers
		// must treat the returned rules and their Modules slices as read-only;
		// returning them directly keeps this hot lookup allocation-free.
		return snapshot.rulesByWorkspace[sourceWS]
	}
}

// resolveDeferredGoModules is the post-publication tail shared by cold-shadow callers.
func (mi *MultiIndexer) resolveDeferredGoModules(idx *Indexer) error {
	_, err := mi.resolveDeferredGoModulesTracked(idx)
	return err
}

func (mi *MultiIndexer) resolveDeferredGoModulesTracked(idx *Indexer) (bool, error) {
	edges := idx.resolver.TakeDeferredGoModuleEdges()
	if len(edges) == 0 {
		return false, nil
	}
	cr := mi.newCrossRepoResolver()
	changed, err := cr.ResolveDeferredGoModuleEdgesChanged(edges)
	if err != nil {
		return changed, err
	}
	mi.synthesizeDeferredGoModuleCalls(idx, edges)
	if idx.externalCallSynthesisEnabled() {
		changed = true
	}
	if mi.finishGoModuleCalls(cr) {
		changed = true
	}
	if retargeted := cr.TakeRetargetedTestCallFiles(); len(retargeted) > 0 {
		mi.reconcileRetargetedTestCalls(retargeted)
		changed = true
	}
	return changed, nil
}

func (mi *MultiIndexer) resolveIncomingGoModules(repo string) error {
	_, err := mi.resolveIncomingGoModulesTracked(repo)
	return err
}

func (mi *MultiIndexer) resolveIncomingGoModulesTracked(repo string) (bool, error) {
	if mi.graph == nil || len(mi.graph.RepoPrefixes()) < 2 || !hasGoModule(mi.trackedGoModules(), repo) {
		return false, nil
	}
	cr := mi.newCrossRepoResolver()
	changed, err := cr.ResolveGoModuleIncomingForRepoChanged(repo)
	if err != nil {
		return changed, err
	}
	if mi.finishGoModuleCalls(cr) {
		changed = true
	}
	if retargeted := cr.TakeRetargetedTestCallFiles(); len(retargeted) > 0 {
		mi.reconcileRetargetedTestCalls(retargeted)
		changed = true
	}
	return changed, nil
}

// resolveReplacedReferences binds the links other repositories keep into repo
// that were parked while its rows were replaced or while it was untracked. The
// scan reads the unresolved rows that carry the parking mark.
func (mi *MultiIndexer) resolveReplacedReferences(ctx context.Context, repo string) (changed bool, err error) {
	if mi.graph == nil {
		return false, nil
	}
	cr := mi.newCrossRepoResolver()
	var page []*graph.Edge
	flush := func() error {
		stats := cr.ResolveReplacedReferences(page)
		changed = changed || stats.Resolved > 0
		page = page[:0]
		if stats.WriteRefused {
			return resolver.ErrReindexWriteRefused
		}
		return nil
	}
	for edge, err := range unresolvedEdgesWithMeta(ctx, mi.graph, graph.ReplacedTargetMeta) {
		if err != nil {
			return changed, err
		}
		if target, _ := graph.ReplacedTarget(edge); graph.RepoPrefixOfID(target) != repo {
			continue
		}
		if page = append(page, edge); len(page) == 2048 {
			if err := flush(); err != nil {
				return changed, err
			}
		}
	}
	return changed, flush()
}

// rebindAfterFailedReplacement puts back the parked links into idx's repository
// whose target survived a replacement that failed with cause. The others wait
// for the next rebuild. It returns cause with any error of its own.
func (idx *Indexer) rebindAfterFailedReplacement(cause error) error {
	mi := idx.repositoryMutationOwner
	if mi == nil {
		return cause
	}
	_, err := mi.resolveReplacedReferences(context.Background(), idx.repoPrefix)
	_, goErr := mi.resolveIncomingGoModulesTracked(idx.repoPrefix)
	return errors.Join(cause, err, goErr)
}

// unresolvedEdgesWithMeta streams the unresolved edges whose metadata holds
// key. An error ends the stream.
func unresolvedEdgesWithMeta(ctx context.Context, store graph.Store, key string) iter.Seq2[*graph.Edge, error] {
	return func(yield func(*graph.Edge, error) bool) {
		has := func(e *graph.Edge) bool { return e != nil && e.Meta != nil && e.Meta[key] != nil }
		pager, ok := store.(graph.UnresolvedEdgePager)
		if !ok {
			for e := range store.EdgesWithUnresolvedTarget() {
				if err := ctx.Err(); err != nil {
					yield(nil, err)
					return
				}
				if has(e) && !yield(e, nil) {
					return
				}
			}
			return
		}
		scan, err := pager.BeginUnresolvedEdgeScan(ctx)
		if err != nil {
			yield(nil, err)
			return
		}
		scan.MetaContains = key
		var afterID int64
		for {
			page, err := pager.ReadUnresolvedEdgePage(ctx, scan, afterID, 2048, 16<<20)
			if err != nil {
				yield(nil, err)
				return
			}
			for _, e := range page.Edges {
				if has(e) && !yield(e, nil) {
					return
				}
			}
			if page.Exhausted || page.NextID <= afterID {
				return
			}
			afterID = page.NextID
		}
	}
}

// postPublishGoModules keeps every full-index caller on the same module tail.
// New providers need the revision sweep; re-indexes probe their definitions.
func (mi *MultiIndexer) postPublishGoModules(ctx context.Context, idx *Indexer, newProvider bool) error {
	_, err := mi.postPublishGoModulesTracked(ctx, idx, newProvider)
	return err
}

func (mi *MultiIndexer) postPublishGoModulesTracked(ctx context.Context, idx *Indexer, newProvider bool) (bool, error) {
	changed, err := mi.resolveDeferredGoModulesTracked(idx)
	if err != nil {
		return changed, err
	}
	if idx.deferResolve.Load() {
		return changed, nil // the batch's shared pass owns resolution
	}
	replacedChanged, err := mi.resolveReplacedReferences(ctx, idx.repoPrefix)
	changed = changed || replacedChanged
	if err != nil {
		return changed, err
	}
	incomingChanged, err := mi.resolveIncomingGoModulesTracked(idx.repoPrefix)
	if incomingChanged {
		changed = true
	}
	if err != nil {
		return changed, err
	}
	if !newProvider {
		return changed, nil
	}
	cr := mi.newCrossRepoResolver()
	retryChanged, err := cr.RetryGoModuleDepsChanged(ctx)
	if retryChanged {
		changed = true
	}
	if err != nil {
		return changed, err
	}
	if mi.finishGoModuleCalls(cr) {
		changed = true
	}
	if retargeted := cr.TakeRetargetedTestCallFiles(); len(retargeted) > 0 {
		mi.reconcileRetargetedTestCalls(retargeted)
		changed = true
	}
	return changed, nil
}

// postPublishGoModulesForRecovery runs the Go module follow-up for one
// recovered repository, finalizing every subset that commits while reporting a
// repository-scoped refusal/owed outcome to ResolveRecoveredRepo. Shared
// startup/track callers stay on postPublishGoModulesTracked and keep their
// best-effort behavior.
func (mi *MultiIndexer) postPublishGoModulesForRecovery(ctx context.Context, idx *Indexer) (resolver.GoModulePassResult, error) {
	var total resolver.GoModulePassResult
	prefix := idx.repoPrefix

	if edges := idx.resolver.TakeDeferredGoModuleEdges(); len(edges) > 0 {
		cr := mi.newCrossRepoResolver()
		res, err := cr.ResolveDeferredGoModuleEdgesForScope(edges, prefix)
		total.Merge(res)
		mi.synthesizeDeferredGoModuleCalls(idx, edges)
		if idx.externalCallSynthesisEnabled() {
			total.Mutated = true
		}
		if mi.finishGoModuleCalls(cr) {
			total.Mutated = true
		}
		if retargeted := cr.TakeRetargetedTestCallFiles(); len(retargeted) > 0 {
			mi.reconcileRetargetedTestCalls(retargeted)
			total.Mutated = true
		}
		if err != nil {
			return total, err
		}
	}
	if idx.deferResolve.Load() {
		return total, nil // the batch's shared pass owns resolution
	}
	if mi.graph != nil && len(mi.graph.RepoPrefixes()) >= 2 && hasGoModule(mi.trackedGoModules(), prefix) {
		cr := mi.newCrossRepoResolver()
		res, err := cr.ResolveGoModuleIncomingForScope(prefix)
		total.Merge(res)
		if mi.finishGoModuleCalls(cr) {
			total.Mutated = true
		}
		if retargeted := cr.TakeRetargetedTestCallFiles(); len(retargeted) > 0 {
			mi.reconcileRetargetedTestCalls(retargeted)
			total.Mutated = true
		}
		if err != nil {
			return total, err
		}
	}
	cr := mi.newCrossRepoResolver()
	res, err := cr.RetryGoModuleDepsForScope(ctx, prefix)
	total.Merge(res)
	if mi.finishGoModuleCalls(cr) {
		total.Mutated = true
	}
	if retargeted := cr.TakeRetargetedTestCallFiles(); len(retargeted) > 0 {
		mi.reconcileRetargetedTestCalls(retargeted)
		total.Mutated = true
	}
	// Re-evaluate StillOwed after the final RetryGoModuleDepsForScope drain so
	// an edge refused earlier and then bound here does not stay owed.
	total.StillOwed = res.StillOwed
	return total, err
}

func (mi *MultiIndexer) synthesizeDeferredGoModuleCalls(idx *Indexer, edges []*graph.Edge) {
	if !idx.externalCallSynthesisEnabled() || len(edges) == 0 {
		return
	}
	seen := make(map[string]bool)
	var files []string
	for _, e := range edges {
		if e != nil && e.FilePath != "" && !seen[e.FilePath] {
			seen[e.FilePath] = true
			files = append(files, e.FilePath)
		}
	}
	resolver.SynthesizeExternalCallsForFiles(mi.graph, true, files)
}

func (mi *MultiIndexer) synthesizeDemotedGoModuleCalls(files []string) {
	var enabled []string
	for _, file := range files {
		if idx := mi.GetIndexer(graph.RepoPrefixOfID(file)); idx != nil && idx.externalCallSynthesisEnabled() {
			enabled = append(enabled, file)
		}
	}
	resolver.SynthesizeDemotedGoCallsForFiles(mi.graph, true, enabled)
}

// SeedGoModuleDeps warms the persisted-binding retry state. The daemon's
// background warmup owns this call after readiness, before starting watchers.
func (mi *MultiIndexer) SeedGoModuleDeps(ctx context.Context) error {
	cr := mi.newCrossRepoResolver()
	if cr == nil {
		return nil
	}
	if err := cr.RetryGoModuleDeps(ctx); err != nil {
		return err
	}
	mi.finishGoModuleCalls(cr)
	mi.reconcileRetargetedTestCalls(cr.TakeRetargetedTestCallFiles())
	return nil
}
