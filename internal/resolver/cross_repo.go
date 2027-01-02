package resolver

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"os"
	"path"
	"runtime"
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"go.uber.org/zap"

	"github.com/zzet/gortex/internal/graph"
)

// CrossRepoStats holds counts from a cross-repo resolution pass.
type CrossRepoStats struct {
	Resolved        int            `json:"resolved"`
	Unresolved      int            `json:"unresolved"`
	CrossRepoEdges  int            `json:"cross_repo_edges"`
	ByRepo          map[string]int `json:"by_repo"`
	WriteRefused    bool           `json:"write_refused,omitempty"`
	peakPendingPage int
	peakLookupKeys  int
	mutated         bool
}

// Mutated reports whether the pass added, rebound, restubbed, or flushed any
// graph edges.
func (s *CrossRepoStats) Mutated() bool {
	return s != nil && (s.Resolved > 0 || s.CrossRepoEdges > 0 || s.mutated)
}

// MarkMutated records an edge mutation performed by a follow-up tail outside
// the resolver's primary resolution counters.
func (s *CrossRepoStats) MarkMutated() {
	if s != nil {
		s.mutated = true
	}
}

// CrossWorkspaceDepRule names one allowed dependency from a source
// workspace into another. Mirrors config.CrossWorkspaceDep but lives
// here so the resolver doesn't import internal/config (avoids a cycle
// once future steps wire workspace plumbing through manager.go).
type CrossWorkspaceDepRule struct {
	// Workspace is the *target* workspace slug — the workspace whose
	// nodes are eligible to be referenced from the source workspace.
	Workspace string
	// Modules is the list of import-path prefixes that the source
	// workspace is allowed to follow into the target. Iteration 1
	// only supports prefix-style matches (longest prefix wins).
	Modules []string
}

// CrossWorkspaceDepLookup returns the list of declared cross-workspace
// dependencies for a *source* workspace. Empty / nil result means the
// source workspace has no declared cross-workspace deps and so the
// resolver must keep cross-workspace candidates ineligible.
type CrossWorkspaceDepLookup func(sourceWorkspaceID string) []CrossWorkspaceDepRule

// CrossRepoResolver resolves unresolved edges across repository boundaries.
//
// dirIndex / lastDirIndex are scratch maps populated for the duration
// of a single Resolve* pass — they let resolveImport look up candidate
// file nodes by directory in O(1) instead of scanning the whole graph
// (which is O(N) per import edge, O(N×M) total). Maps are nil between
// passes so we don't pay the memory cost while idle.
//
// mu is the graph-wide resolver lock shared with every Resolver built
// from the same Graph. Private to CrossRepoResolver is not enough: the
// coordinated incremental tail and master resolution both iterate shared
// predicate projections and mutate Edge.To in place. Sharing
// g.ResolveMutex() serialises both resolver types against the same graph;
// the incremental coordinator additionally keeps its repository lane and
// topology-writer gate held around the one batched cross-repo pass.
//
// crossWorkspaceLookup is the workspace-boundary check. Empty (nil)
// means the resolver is in legacy mode: cross-repo / cross-workspace
// candidates resolve as if no boundary existed — for callers that
// haven't plumbed config through yet. When set, candidates whose
// WorkspaceID differs from
// the caller's are accepted only when the source workspace declared
// the target workspace via `cross_workspace_deps` AND, for import
// edges, the import path has a declared-module prefix.
type CrossRepoResolver struct {
	graph graph.Store
	// nodeByID / nodesByName: per-pass batched lookup cache, the
	// cross-repo mirror of the fields on Resolver (resolver.go).
	// Populated by warmLookupCache before the per-edge fan-out and
	// cleared on return; cachedGetNode / cachedFindNodesByName consult
	// them first. Without it the cross-repo pass fires one
	// GetNode/FindNodesByName query per pending edge — across 200k+
	// unresolved edges that is a warmup hang on disk backends.
	logger   *zap.Logger
	nodeByID map[string]*graph.Node
	// hotCache retains node-by-ID and global name-bucket lookups across the
	// pages of one cross-repo pass (see resolve_hot_cache.go). Nodes are not
	// created during the pass (it only reindexes edges), so retention is
	// sound; an interleaving writer is detected via the store mutation
	// revision at the chunk yield and flushes it.
	hotCache *resolveHotCache
	// nameLookupKeepsAllKinds makes the name warm-up read every kind, as it
	// did before crossRepoNonCandidateKinds; tests compare the two.
	nameLookupKeepsAllKinds bool
	// placeholderSrcIdx is the cross-repo mirror of the field of the same
	// name on Resolver: the per-ResolveAll-pass set of dataflow placeholder
	// sources consulted before any reconciliation probe (see
	// placeholder_sources.go). Reset at pass start.
	placeholderSrcIdx placeholderSourceIndex
	nodesByName       map[string][]*graph.Node
	nodesByNameRepo   map[string]map[string][]*graph.Node
	nodesByQualName   map[string][]*graph.Node
	declaredTypes     sync.Map // repository + "\x00" + name -> bool, see declaresType
	dirIndex          map[string][]graph.FileNodeIdentity
	lastDirIndex      map[string][]graph.FileNodeIdentity
	luaByBase         map[string][]graph.FileNodeIdentity
	// reachableReposByFile maps a caller file's ID to the set of repo
	// prefixes that file imports (derived from resolved EdgeImports
	// edges). It is the import-reachability evidence gate: a name-only
	// cross-repo function/method/type candidate is eligible only when
	// the caller's file actually imports the candidate's repo. Without
	// it, `FindNodesByName` spanning a multi-repo graph resolves short
	// common names (`len`, `string`, `Language`, `set`) to whichever
	// repo sorts first — the name-collision false positives the analyzer
	// surfaced. Built once per Resolve* pass, torn down after.
	reachableReposByFile map[string]map[string]struct{}
	// importedDirsByFile retains the package placement from those same import
	// rows. A Go call the per-repo package guard refused must not regain a
	// same-repo name-only binding just because the repository is reachable.
	importedDirsByFile map[string]map[string]struct{}
	// javaImportsByFile lists the paths that a Java file imports, as org/acme/Type.
	// These imports have no target in the graph.
	javaImportsByFile  map[string][]string
	jsTSBindingsByFile map[string]map[string]string
	rustImportsByFile  map[string]*rustCallImports
	rustValueProviders rustCargoProviders
	// Per-pass cache for JS/TS local require() resolution so parallel workers
	// share out-edge adjacency, node lookups, and tracked-npm target/probe lookups without N+1 reads.
	requireCacheMu     sync.RWMutex
	outEdgesByFile     map[string][]*graph.Edge
	requireTargetCache map[string]jsRequireTarget
	requireNodeByID    map[string]*graph.Node
	npmProbeCache      map[npmProbeKey]*graph.Node
	// depModuleIndex bridges Go imports to dep::<module> contract
	// nodes from the caller's go.mod. Same shape and rationale as
	// the field of the same name on Resolver — see resolver.go for
	// the full doc. Cross-repo always scopes by callerRepo, so a
	// dep declared by repo A's go.mod never satisfies an import in
	// repo B even if the module path matches.
	depModuleIndex map[string][]depModuleEntry
	mu             *sync.Mutex
	// validateLiveness turns on the concurrent-edit guards in resolveEdge.
	// Set only on the chunked resolve path (ResolveAll with chunking), where
	// the pass releases mu between chunks so an interactive single-file edit
	// can interleave and evict nodes/edges the once-built per-pass indexes
	// still reference. With it on, resolveEdge skips an edge that is no
	// longer live (reindexing an evicted edge half-resurrects it and can
	// panic) and refuses a resolution whose target node was evicted (a
	// dangling edge). Off (the default, and the whole-pass-locked path) it is
	// a no-op: nothing can mutate the graph mid-pass, so every edge and
	// candidate is live by construction.
	validateLiveness     bool
	crossWorkspaceLookup CrossWorkspaceDepLookup
	goModules            map[string]string
	goModulePaths        goModulePathIndex
	goModuleRepos        goModuleRepos
	goModuleReplacements map[string][]GoModuleReplacement
	goModuleRetry        *GoModuleDepRetry
	goModuleRevision     uint64
	goModuleScope        *goModuleScopeTracker
	goModuleWaiting      *placeholderSourceIndex // of the running multi-batch pass
	goModuleDemotedMu    sync.Mutex
	goModuleDemotedFiles map[string]struct{}
	goModuleSourceFiles  map[string]struct{}
	goModuleSourceSites  map[graph.EdgeSite]map[string]struct{}
	// npmAlias rewrites a JS/TS import specifier that matches an
	// npm-alias dependency key in the importing file's nearest-
	// ancestor package.json. Same contract as the field of the
	// same name on Resolver — see npm_alias.go.
	npmAlias NpmAliasResolver
	// npmDep reports whether a bare JS/TS specifier is declared by the
	// importer as a dependency resolving outside the repository. Same
	// contract as the field of the same name on Resolver — see
	// npm_dependency.go.
	npmDep            NpmDependencyLookup
	npmPackages       NpmPackageLookup
	npmRequireRecheck NpmRequireRecheck
	// pathAlias expands a JS/TS tsconfig/jsconfig path-alias / baseUrl
	// import specifier to the repo-prefixed file stem it targets. Same
	// contract as the field of the same name on Resolver — see
	// jsts_imports.go.
	pathAlias PathAliasResolver
	// workspaceMembers maps a file path to the package-manager
	// workspace it belongs to, used to prefer a same-workspace
	// candidate on a same-named import collision. Same contract as
	// the field of the same name on Resolver — see
	// workspace_membership.go.
	workspaceMembers WorkspaceMembership

	// Cross-daemon proxy-edge minting (off by default). When edgesEnabled
	// and prober != nil, a function call that local resolution leaves
	// unresolved is, as a last resort, stitched to a proxy node standing
	// in for a symbol a remote daemon owns — but only on positive remote
	// evidence (a find_declaration hit AND a non-empty import hint).
	edgesEnabled bool
	prober       RemoteDeclarationProber
	proxyBudget  int

	// retargetedTestCallFiles mirrors Resolver.retargetedTestCallFiles for
	// the cross-repository pass: caller files of test-classified calls this
	// pass bound, drained via TakeRetargetedTestCallFiles so the indexer
	// can reconcile their tests projections.
	retargetedMu            sync.Mutex
	retargetedTestCallFiles map[string]struct{}

	// takeRetryState / saveRetryState hand off unapplied placeholder repoints
	// strictly while cr.mu (g.ResolveMutex()) is held, preventing concurrent
	// short-lived resolvers from stealing another lane's retry queue.
	takeRetryState       func(RetryTakeOpts) (CrossRepoRetryState, uint64)
	saveRetryState       func(CrossRepoRetryState, RetryBridgeSaveMeta)
	hasPendingBridgeRepo func(string) bool
	knownBridgePrefixes  func() []string
	passReindexMaxWait   time.Duration
	// incomingBacklog has the parked references that passes left to a later one.
	// mutationRepo and incomingEvidence are set by SetMutation.
	incomingBacklog  *IncomingBacklog
	mutationRepo     string
	incomingEvidence *IncomingEvidence
	// chunkYieldHook is a deterministic inter-chunk interleave seam used by
	// resolver tests. Nil in production.
	chunkYieldHook func()
}

// SetRetryStateBridge installs callbacks invoked strictly while cr.mu
// (g.ResolveMutex()) is held to inherit and return unapplied placeholder
// repoints across short-lived CrossRepoResolver instances.
func (cr *CrossRepoResolver) SetRetryStateBridge(
	take func(RetryTakeOpts) (CrossRepoRetryState, uint64),
	save func(CrossRepoRetryState, RetryBridgeSaveMeta),
	hasPending func(string) bool,
	knownPrefixes func() []string,
) {
	cr.takeRetryState = take
	cr.saveRetryState = save
	cr.hasPendingBridgeRepo = hasPending
	cr.knownBridgePrefixes = knownPrefixes
}

func (cr *CrossRepoResolver) applyReindexEdges(batch []graph.EdgeReindex) bool {
	return reindexEdgesAppliedWithWindow(cr.graph, batch, cr.passReindexMaxWait)
}

func (cr *CrossRepoResolver) knownRepoPrefixes() []string {
	if cr.knownBridgePrefixes != nil {
		return cr.knownBridgePrefixes()
	}
	if cr.graph == nil {
		return nil
	}
	return cr.graph.RepoPrefixes()
}

func (cr *CrossRepoResolver) knownRepoPrefixesSet() map[string]struct{} {
	prefixes := cr.knownRepoPrefixes()
	if len(prefixes) == 0 {
		return nil
	}
	out := make(map[string]struct{}, len(prefixes))
	for _, p := range prefixes {
		if p != "" {
			out[p] = struct{}{}
		}
	}
	return out
}

func (cr *CrossRepoResolver) inMemoryRepoForEdge(e *graph.Edge) string {
	if e != nil && e.From != "" {
		if cr.nodeByID != nil {
			if n := cr.nodeByID[e.From]; n != nil && n.RepoPrefix != "" {
				return n.RepoPrefix
			}
		}
		if n, ok := cr.hotCache.peekNode(e.From); ok && n != nil && n.RepoPrefix != "" {
			return n.RepoPrefix
		}
	}
	return ""
}

func (cr *CrossRepoResolver) retryOptsForFilesLocked(fileSlices ...[]string) RetryTakeOpts {
	known := cr.knownRepoPrefixesSet()
	repos := make(map[string]struct{}, 1)
	if len(known) > 0 {
		for _, slice := range fileSlices {
			for _, fp := range slice {
				if fp == "" {
					continue
				}
				p := graph.RepoPrefixOfID(fp)
				if _, ok := known[p]; ok {
					repos[p] = struct{}{}
				} else {
					repos[""] = struct{}{}
				}
			}
		}
	} else if cr.takeRetryState == nil && cr.saveRetryState == nil {
		repos[""] = struct{}{}
	} else {
		repos[""] = struct{}{}
		for _, slice := range fileSlices {
			for _, fp := range slice {
				if p := graph.RepoPrefixOfID(fp); p != "" {
					repos[p] = struct{}{}
				}
			}
		}
	}
	if len(repos) == 0 {
		return RetryTakeOpts{}
	}
	if cr.hasPendingBridgeRepo != nil && len(cr.placeholderSrcIdx.deferred) == 0 {
		anyPending := false
		for repo := range repos {
			if cr.hasPendingBridgeRepo(repo) {
				anyPending = true
				break
			}
		}
		if !anyPending {
			return RetryTakeOpts{}
		}
	}
	return RetryTakeOpts{Repos: repos}
}

func (cr *CrossRepoResolver) retryOptsForRepoLocked(repoPrefix string) RetryTakeOpts {
	if repoPrefix == "" {
		return RetryTakeOpts{AllRepos: true}
	}
	if cr.hasPendingBridgeRepo != nil && !cr.hasPendingBridgeRepo(repoPrefix) && len(cr.placeholderSrcIdx.deferred) == 0 {
		return RetryTakeOpts{}
	}
	return RetryTakeOpts{Repos: map[string]struct{}{repoPrefix: {}}}
}

func (cr *CrossRepoResolver) allowedRepointFuncForOptsLocked(opts RetryTakeOpts) func(graph.PlaceholderRepoint) bool {
	if opts.AllRepos {
		return nil
	}
	repos := opts.Repos
	var known map[string]struct{}
	knownLoaded := false
	return func(rp graph.PlaceholderRepoint) bool {
		if len(repos) == 0 {
			return false
		}
		if rp.RepoPrefix != "" {
			_, ok := repos[rp.RepoPrefix]
			return ok
		}
		if !knownLoaded {
			known = cr.knownRepoPrefixesSet()
			knownLoaded = true
		}
		if len(known) > 0 {
			_, ok := repos[RepoForFilePath(rp.FilePath, known, "")]
			return ok
		}
		_, ok := repos[""]
		return ok
	}
}

func (cr *CrossRepoResolver) countRepointsByRepoLocked(repoints []graph.PlaceholderRepoint) map[string]int {
	if len(repoints) == 0 {
		return nil
	}
	var known map[string]struct{}
	knownLoaded := false
	counts := make(map[string]int, 2)
	for _, rp := range repoints {
		repo := rp.RepoPrefix
		if repo == "" {
			if !knownLoaded {
				known = cr.knownRepoPrefixesSet()
				knownLoaded = true
			}
			repo = RepoForFilePath(rp.FilePath, known, "")
		}
		counts[repo]++
	}
	return counts
}

type crossRepoBridgeSession struct {
	cr         *CrossRepoResolver
	active     bool
	refused    func() bool
	passEpoch  uint64
	takenRepos map[string]int
	yielded    map[string]int
}

func (cr *CrossRepoResolver) beginRetryBridgeLocked(opts RetryTakeOpts, refused func() bool) crossRepoBridgeSession {
	s := crossRepoBridgeSession{cr: cr, refused: refused}
	if cr.takeRetryState == nil && cr.saveRetryState == nil {
		return s
	}
	s.active = true
	if cr.takeRetryState != nil {
		initial, ep := cr.takeRetryState(opts)
		s.passEpoch = ep
		if len(initial.TakenRepos) > 0 {
			s.takenRepos = initial.TakenRepos
		} else if len(initial.Repoints) > 0 {
			s.takenRepos = cr.countRepointsByRepoLocked(initial.Repoints)
		}
		if len(initial.Repoints) > 0 {
			cr.placeholderSrcIdx.adoptOwnedDeferred(
				initial.Repoints,
				initial.NeedsDedup,
				true,
				initial.UniformRepo,
				initial.HasUniformRepo,
				initial.HeadDropped,
			)
		}
	}
	return s
}

func (s *crossRepoBridgeSession) releaseForYield() {
	if !s.active || s.cr.saveRetryState == nil {
		return
	}
	snap := s.cr.placeholderSrcIdx.takeDeferredSnapshot()
	if len(snap.repoints) == 0 {
		return
	}
	if counts := s.cr.countRepointsByRepoLocked(snap.repoints); len(counts) > 0 {
		if s.yielded == nil {
			s.yielded = make(map[string]int, len(counts))
		}
		for repo, n := range counts {
			s.yielded[repo] += n
		}
	}
	s.cr.saveRetryState(CrossRepoRetryState{
		Repoints:       snap.repoints,
		NeedsDedup:     snap.needsDedup,
		HasUniformRepo: snap.hasUniformRepo,
		UniformRepo:    snap.uniformRepo,
		HeadDropped:    snap.headDropped,
	}, RetryBridgeSaveMeta{
		TakeEpoch: s.passEpoch,
		IsYield:   true,
	})
}

func (s *crossRepoBridgeSession) reabsorb(opts RetryTakeOpts, mutated bool) {
	if !s.active || s.cr.takeRetryState == nil {
		if mutated {
			s.cr.placeholderSrcIdx.beginPass()
		}
		return
	}
	opts.HasMaxEpoch = true
	opts.MaxEpoch = s.passEpoch
	taken, _ := s.cr.takeRetryState(opts)
	reabCounts := taken.TakenRepos
	if len(reabCounts) == 0 && len(taken.Repoints) > 0 {
		reabCounts = s.cr.countRepointsByRepoLocked(taken.Repoints)
	}
	if len(reabCounts) > 0 || len(s.yielded) > 0 {
		for repo, add := range reabCounts {
			net := s.takenRepos[repo] + add - s.yielded[repo]
			if net <= 0 {
				delete(s.takenRepos, repo)
			} else {
				if s.takenRepos == nil {
					s.takenRepos = make(map[string]int, len(reabCounts))
				}
				s.takenRepos[repo] = net
			}
		}
		for repo, sub := range s.yielded {
			if _, handled := reabCounts[repo]; handled {
				continue
			}
			net := s.takenRepos[repo] - sub
			if net <= 0 {
				delete(s.takenRepos, repo)
			} else {
				s.takenRepos[repo] = net
			}
		}
		if len(s.takenRepos) == 0 {
			s.takenRepos = nil
		}
	}
	s.yielded = nil
	if len(taken.Repoints) > 0 {
		if mutated {
			s.cr.placeholderSrcIdx.adoptOwnedDeferred(
				taken.Repoints,
				taken.NeedsDedup,
				true,
				taken.UniformRepo,
				taken.HasUniformRepo,
				taken.HeadDropped,
			)
		} else if len(s.cr.placeholderSrcIdx.deferred) == 0 {
			// Preserve the live pass census without calling beginPass() when
			// no interleaving mutation occurred during the yield.
			s.cr.placeholderSrcIdx.deferred = taken.Repoints
			s.cr.placeholderSrcIdx.needsDedup = taken.NeedsDedup
			s.cr.placeholderSrcIdx.hasUniformRepo = taken.HasUniformRepo
			s.cr.placeholderSrcIdx.uniformRepo = taken.UniformRepo
			s.cr.placeholderSrcIdx.headDropped = taken.HeadDropped
		} else {
			old := s.cr.placeholderSrcIdx.deferred
			s.cr.placeholderSrcIdx.deferred = append(s.cr.placeholderSrcIdx.deferred, taken.Repoints...)
			if len(old) == 0 || &s.cr.placeholderSrcIdx.deferred[0] != &old[0] {
				s.cr.placeholderSrcIdx.headDropped = 0
			}
			s.cr.placeholderSrcIdx.needsDedup = true
			s.cr.placeholderSrcIdx.hasUniformRepo = false
			s.cr.placeholderSrcIdx.uniformRepo = ""
		}
	} else if mutated {
		s.cr.placeholderSrcIdx.beginPass()
	}
}

func (s *crossRepoBridgeSession) finish() {
	if !s.active || s.cr.saveRetryState == nil {
		return
	}
	snap := s.cr.placeholderSrcIdx.takeDeferredSnapshot()
	for repo, sub := range s.yielded {
		net := s.takenRepos[repo] - sub
		if net <= 0 {
			delete(s.takenRepos, repo)
		} else {
			s.takenRepos[repo] = net
		}
	}
	if len(s.takenRepos) == 0 {
		s.takenRepos = nil
	}
	if len(snap.repoints) > 0 || len(s.takenRepos) > 0 {
		isRefused := s.refused != nil && s.refused()
		s.cr.saveRetryState(CrossRepoRetryState{
			Repoints:       snap.repoints,
			NeedsDedup:     snap.needsDedup,
			HasUniformRepo: snap.hasUniformRepo,
			UniformRepo:    snap.uniformRepo,
			HeadDropped:    snap.headDropped,
		}, RetryBridgeSaveMeta{
			TakenRepos: s.takenRepos,
			TakeEpoch:  s.passEpoch,
			IsYield:    false,
			Refused:    isRefused,
		})
	}
}

// noteRetargetedCall mirrors Resolver.noteRetargetedCall for the
// cross-repository pass.
func (cr *CrossRepoResolver) noteRetargetedCall(e *graph.Edge) {
	if e == nil || e.Kind != graph.EdgeCalls || e.FilePath == "" {
		return
	}
	if graph.IsUnresolvedTarget(e.To) {
		return
	}
	if !isTestFilePath(e.FilePath) && !nodeStampedTest(cr.cachedGetNode(e.From)) {
		return
	}
	cr.retargetedMu.Lock()
	if cr.retargetedTestCallFiles == nil {
		cr.retargetedTestCallFiles = make(map[string]struct{})
	}
	cr.retargetedTestCallFiles[e.FilePath] = struct{}{}
	cr.retargetedMu.Unlock()
}

// TakeRetargetedTestCallFiles drains the accumulated test-caller frontier,
// sorted for determinism.
func (cr *CrossRepoResolver) TakeRetargetedTestCallFiles() []string {
	cr.retargetedMu.Lock()
	defer cr.retargetedMu.Unlock()
	if len(cr.retargetedTestCallFiles) == 0 {
		return nil
	}
	files := make([]string, 0, len(cr.retargetedTestCallFiles))
	for file := range cr.retargetedTestCallFiles {
		files = append(files, file)
	}
	cr.retargetedTestCallFiles = nil
	sort.Strings(files)
	return files
}

// NewCrossRepo creates a CrossRepoResolver for the given graph.
func NewCrossRepo(g graph.Store) *CrossRepoResolver {
	return &CrossRepoResolver{graph: g, mu: g.ResolveMutex(), logger: zap.NewNop(), incomingBacklog: NewIncomingBacklog()}
}

// SetLogger attaches a logger so ResolveAll emits pass progress (the
// cross-repo mirror of Resolver.SetLogger). A nil logger becomes a no-op.
func (cr *CrossRepoResolver) SetLogger(l *zap.Logger) {
	if l == nil {
		l = zap.NewNop()
	}
	cr.logger = l
}

// SetCrossWorkspaceDepLookup wires the boundary rule. After this
// call, the resolver will refuse cross-workspace candidates that
// aren't covered by an explicit declaration in the source workspace's
// `cross_workspace_deps`. Legacy graphs (no WorkspaceID on either
// side) keep working — when both From and To carry empty workspace
// slugs the boundary check trivially passes.
func (cr *CrossRepoResolver) SetCrossWorkspaceDepLookup(lookup CrossWorkspaceDepLookup) {
	cr.crossWorkspaceLookup = lookup
}

// callerWorkspaceID returns the workspace slug for the From-side of
// an edge. Falls back to RepoPrefix to match Contract.Effective-
// Workspace's "missing → repo-name" rule.
func (cr *CrossRepoResolver) callerWorkspaceID(e *graph.Edge) string {
	from := cr.cachedGetNode(e.From)
	if from == nil {
		return ""
	}
	if from.WorkspaceID != "" {
		return from.WorkspaceID
	}
	return from.RepoPrefix
}

// candidateWorkspaceID extracts the same slug from a candidate node.
func candidateWorkspaceID(n *graph.Node) string {
	if n == nil {
		return ""
	}
	if n.WorkspaceID != "" {
		return n.WorkspaceID
	}
	return n.RepoPrefix
}

func fileCandidateWorkspaceID(file graph.FileNodeIdentity) string {
	if file.WorkspaceID != "" {
		return file.WorkspaceID
	}
	return file.RepoPrefix
}

// crossWorkspaceEligible reports whether sourceWS is permitted to
// reach a candidate in targetWS, optionally constrained by the
// candidate's import path. importPath == "" means "any module"
// (function/method calls — they don't carry an import path so the
// only check is workspace-pair declaration).
func (cr *CrossRepoResolver) crossWorkspaceEligible(sourceWS, targetWS, importPath string) bool {
	return crossWorkspaceEligible(cr.crossWorkspaceLookup, sourceWS, targetWS, importPath)
}

func crossWorkspaceEligible(lookup CrossWorkspaceDepLookup, sourceWS, targetWS, importPath string) bool {
	if sourceWS == targetWS {
		return true
	}
	if lookup == nil {
		// Legacy / unwired callers: no boundary enforcement.
		return true
	}
	rules := lookup(sourceWS)
	for _, rule := range rules {
		if rule.Workspace != targetWS {
			continue
		}
		if importPath == "" {
			// Function/method call into a declared cross-workspace
			// dep is allowed once the workspace pair is declared —
			// iteration 1 doesn't try to require an import-path
			// match for non-import edges.
			return true
		}
		for _, m := range rule.Modules {
			if m == importPath || strings.HasPrefix(importPath, m+"/") {
				return true
			}
		}
	}
	return false
}

// pickImportCandidate chooses the best cross-repo file candidate for an
// import: a candidate in the importer's own workspace wins outright;
// otherwise the first candidate the cross-workspace policy permits is
// used. Returns nil when no candidate clears the boundary, so the caller
// falls through to its dep-module / external handling.
//
// This replaces the old "first dir match, then a single boundary check
// that bailed to external" rule, which mis-resolved when two same-named
// modules live in different workspaces — the worktree-instance case,
// where the importer's workspace has its own copy of the imported module
// but the canonical copy (in another workspace) sorted first.
func (cr *CrossRepoResolver) pickImportCandidate(callerWS, importPath string, candidates []graph.FileNodeIdentity) (graph.FileNodeIdentity, bool) {
	for _, candidate := range candidates {
		if fileCandidateWorkspaceID(candidate) == callerWS {
			return candidate, true
		}
	}
	for _, candidate := range candidates {
		if cr.crossWorkspaceEligible(callerWS, fileCandidateWorkspaceID(candidate), importPath) {
			return candidate, true
		}
	}
	return graph.FileNodeIdentity{}, false
}

// pickQualNameCandidate applies repository/workspace policy to the complete
// qualified-name candidate set. The boolean reports an ambiguous eligible
// foreign set, which must stay unresolved rather than bind by row order.
func (cr *CrossRepoResolver) pickQualNameCandidate(callerRepo, callerWS, qualName string, candidates []*graph.Node) (*graph.Node, bool) {
	if candidate := lowestIDQualNameCandidate(candidates, func(n *graph.Node) bool {
		return n.RepoPrefix == callerRepo && candidateWorkspaceID(n) == callerWS
	}); candidate != nil {
		return candidate, false
	}
	if candidate := lowestIDQualNameCandidate(candidates, func(n *graph.Node) bool {
		return n.RepoPrefix == callerRepo
	}); candidate != nil {
		return candidate, false
	}
	if candidate := lowestIDQualNameCandidate(candidates, func(n *graph.Node) bool {
		return candidateWorkspaceID(n) == callerWS
	}); candidate != nil {
		return candidate, false
	}

	var eligible *graph.Node
	for _, candidate := range candidates {
		if candidate == nil || !cr.crossWorkspaceEligible(callerWS, candidateWorkspaceID(candidate), qualName) {
			continue
		}
		if eligible != nil {
			return nil, true
		}
		eligible = candidate
	}
	return eligible, false
}

// ResolveAll resolves all unresolved edges in the graph, trying same-repo
// matches first, then cross-repo search. Sets Edge.CrossRepo = true for
// cross-repo matches.
func (cr *CrossRepoResolver) ResolveAll() *CrossRepoStats {
	stats, err := cr.ResolveAllContext(context.Background())
	if err != nil {
		cr.logger.Error("cross-repo resolve: ResolveAll", zap.Error(err))
	}
	return stats
}

// ResolveAllContext is ResolveAll with cancellation propagated through the
// unresolved-edge pager. The compatibility wrapper above preserves the
// historical best-effort API for non-lifecycle callers.
// TakePendingPlaceholderRepoints detaches any deferred placeholder dataflow
// source repoints that a refused write left unapplied so a caller constructing
// a fresh CrossRepoResolver can hand them to the retry pass.
func (cr *CrossRepoResolver) TakePendingPlaceholderRepoints() []graph.PlaceholderRepoint {
	cr.mu.Lock()
	defer cr.mu.Unlock()
	return cr.placeholderSrcIdx.takeDeferred()
}

// InheritPendingPlaceholderRepoints attaches unapplied placeholder repoints
// from a prior refused pass on the same store.
func (cr *CrossRepoResolver) InheritPendingPlaceholderRepoints(repoints []graph.PlaceholderRepoint) {
	if len(repoints) == 0 {
		return
	}
	cr.mu.Lock()
	defer cr.mu.Unlock()
	cr.placeholderSrcIdx.inheritDeferred(repoints)
}

func (cr *CrossRepoResolver) ResolveAllContext(ctx context.Context) (retStats *CrossRepoStats, retErr error) {
	stats := &CrossRepoStats{ByRepo: make(map[string]int)}
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return stats, err
	}
	cr.mu.Lock()
	defer cr.mu.Unlock()
	restore := cr.incomingBacklog.settle(true, nil)
	defer func() {
		if retErr != nil || retStats == nil || retStats.WriteRefused {
			restore()
		}
	}()
	bridge := cr.beginRetryBridgeLocked(RetryTakeOpts{AllRepos: true}, func() bool {
		return (retStats != nil && retStats.WriteRefused) || errors.Is(retErr, ErrReindexWriteRefused)
	})
	defer bridge.finish()
	defer cr.clearRequireCache()
	defer cr.clearDirIndexes()
	if err := ctx.Err(); err != nil {
		return stats, err
	}
	if err := cr.retryGoModuleDeps(ctx, stats); err != nil {
		return stats, err
	}
	// Fresh placeholder-source census per pass while retaining any deferred
	// repoints a prior refused write left unapplied.
	cr.placeholderSrcIdx.beginPass()
	// Flush previously queued deferred repoints BEFORE streaming or yielding
	// cr.mu between chunks; in-pass deferred repoints are handed back across
	// each inter-chunk yield so concurrent repo lanes never certify on an empty
	// bridge while their dataflow edges remain unapplied.
	if cr.placeholderSrcIdx.hasDeferred() {
		if _, ok := cr.placeholderSrcIdx.applyDeferredApplied(cr.graph); !ok {
			stats.WriteRefused = true
			return stats, fmt.Errorf("%w: cross-repo placeholder sources", ErrReindexWriteRefused)
		}
	}
	// Flush deferred moves on non-refusal exits (e.g. cancellation after chunk 1
	// committed), but never fire back into a contended writer gate after a
	// refusal — keep idx.deferred for retry instead.
	defer func() {
		if errors.Is(retErr, ErrReindexWriteRefused) || (retStats != nil && retStats.WriteRefused) {
			return
		}
		if _, ok := cr.placeholderSrcIdx.applyDeferredApplied(cr.graph); !ok {
			if retStats != nil {
				retStats.WriteRefused = true
			}
			if retErr == nil {
				retErr = fmt.Errorf("%w: cross-repo placeholder sources", ErrReindexWriteRefused)
			}
		}
	}()
	if err := cr.resolveTrackedNpmImports(ctx, graph.EdgesLightSeq(cr.graph, graph.EdgeImports), stats); err != nil {
		return stats, err
	}
	// Share the master resolver's stable high-water/keyset stream. The cold
	// residual can exceed 200k edges; retaining it plus the cross-repo name,
	// raw-name, repo and qualified-name caches was the second whole-corpus heap
	// spike after Resolver.ResolveAll itself.
	pendingStream := newUnresolvedEdgeStreamContext(ctx, cr.graph)
	defer pendingStream.close()
	pendingBefore := pendingStream.scan.PendingBefore
	if !pendingStream.countKnown {
		pendingBefore = 0
	}
	var pendingTotal atomic.Int64
	pendingTotal.Store(int64(pendingBefore))
	var pendingLoaded atomic.Int64
	pending, streamDone, err := pendingStream.nextPage()
	if err != nil {
		return stats, err
	}
	if !pendingStream.countKnown {
		pendingBefore = len(pending)
		pendingTotal.Store(int64(pendingBefore))
	}
	pendingLoaded.Store(int64(len(pending)))
	if len(pending) == 0 && streamDone {
		if cr.placeholderSrcIdx.hasDeferred() {
			if _, ok := cr.placeholderSrcIdx.applyDeferredApplied(cr.graph); !ok {
				stats.WriteRefused = true
				return stats, fmt.Errorf("%w: cross-repo placeholder sources", ErrReindexWriteRefused)
			}
		}
		return stats, nil
	}

	cr.buildDirIndexes()
	cr.buildDepModuleIndex()
	defer cr.clearDepModuleIndex()
	cr.buildReachableReposIndex()
	defer cr.clearReachableReposIndex()

	if resolveHotCacheEnabled() {
		cr.hotCache = newResolveHotCache(resolveHotCacheBudgetBytes(), len(pending))
		defer func() {
			if c := cr.hotCache; c != nil {
				cr.logger.Info("cross-repo resolve: hot cache stats",
					zap.Int64("node_hits", c.nodeHits),
					zap.Int64("node_misses", c.nodeMisses),
					zap.Int64("name_hits", c.nameHits),
					zap.Int64("name_misses", c.nameMisses))
			}
			cr.hotCache = nil
		}()
	}

	passStart := time.Now()
	cr.logger.Info("cross-repo resolve: pass start",
		zap.Int("pending", pendingBefore),
		zap.Int("first_page", len(pending)))
	var processed atomic.Int64
	progressDone := make(chan struct{})
	var progressOnce sync.Once
	stopProgress := func() {
		progressOnce.Do(func() { close(progressDone) })
	}
	defer stopProgress()
	go func() {
		t := time.NewTicker(3 * time.Second)
		defer t.Stop()
		for {
			select {
			case <-progressDone:
				return
			case <-t.C:
				cr.logger.Info("cross-repo resolve: compute progress",
					zap.Int64("processed", processed.Load()),
					zap.Int64("pending_loaded", pendingLoaded.Load()),
					zap.Int64("pending_total", pendingTotal.Load()),
					zap.Duration("elapsed", time.Since(passStart)))
			}
		}
	}()

	// Resolve one bounded page at a time. Lookup maps are warmed and cleared per
	// page, so raw/bare name negatives and repo buckets cannot accumulate with
	// corpus size. Worker batches remain bounded by the smaller super-chunk.
	cr.validateLiveness = resolveChunkEnabled()
	superChunk := resolvePendingPageRows
	if cr.validateLiveness && resolveChunkSize() < superChunk {
		superChunk = resolveChunkSize()
	}
	if superChunk < 1 {
		superChunk = 1
	}
	reindexTotal := 0
	for {
		if err := ctx.Err(); err != nil {
			return stats, err
		}
		cr.warmLookupCache(pending)
		if len(pending) > stats.peakPendingPage {
			stats.peakPendingPage = len(pending)
		}
		lookupKeys := len(cr.nodeByID) + len(cr.nodesByName) + len(cr.nodesByNameRepo) + len(cr.nodesByQualName)
		if lookupKeys > stats.peakLookupKeys {
			stats.peakLookupKeys = lookupKeys
		}
		for base := 0; base < len(pending); base += superChunk {
			if err := ctx.Err(); err != nil {
				return stats, err
			}
			hi := base + superChunk
			if hi > len(pending) {
				hi = len(pending)
			}
			sc := pending[base:hi]

			workers := runtime.NumCPU()
			if workers > len(sc) {
				workers = len(sc)
			}
			if workers < 1 {
				workers = 1
			}
			cloneImports := cr.edgesEnabled && cr.prober != nil
			if !cloneImports {
				for _, e := range sc {
					if e != nil && e.Meta != nil && e.Meta[graph.JSLexicalBindingMeta] == graph.JSLexicalRequire {
						cloneImports = true
						break
					}
				}
			}
			type crossRepoJob struct {
				orig            *graph.Edge
				oldTo           string
				newTo           string
				kind            graph.EdgeKind
				crossRepo       bool
				stitched        bool
				confidence      float64
				confidenceLabel string
				origin          string
				tier            string
				meta            map[string]any
				demotedGoFile   string
			}
			perWorkerBatch := make([][]graph.EdgeReindex, workers)
			perWorkerUndo := make([][]crossRepoEdgeUndo, workers)
			var perWorkerJobs [][]crossRepoJob
			if cloneImports {
				perWorkerJobs = make([][]crossRepoJob, workers)
			}
			perWorkerStats := make([]*CrossRepoStats, workers)
			var wg sync.WaitGroup
			chunk := (len(sc) + workers - 1) / workers
			for w := 0; w < workers; w++ {
				start := w * chunk
				end := start + chunk
				if end > len(sc) {
					end = len(sc)
				}
				if start >= end {
					continue
				}
				wg.Add(1)
				go func(idx int, slice []*graph.Edge) {
					defer wg.Done()
					ws := &CrossRepoStats{ByRepo: make(map[string]int)}
					var batch []graph.EdgeReindex
					var undo []crossRepoEdgeUndo
					var jobs []crossRepoJob
					var scratchBatch []graph.EdgeReindex
					for _, edge := range slice {
						if ctx.Err() != nil {
							break
						}
						if cloneImports && (edge.Kind == graph.EdgeImports || edge.Kind == graph.EdgeReExports) {
							// Clone only import/re-export edges when sibling workers may
							// walk adjacency (require() chunks or remote-stitch probes).
							clone := cloneEdgeForResolve(edge)
							scratchBatch = scratchBatch[:0]
							demoted, stitched := cr.resolveEdge(clone, ws, &scratchBatch)
							if len(scratchBatch) > 0 {
								jobs = append(jobs, crossRepoJob{
									orig:            edge,
									oldTo:           scratchBatch[0].OldTo,
									newTo:           clone.To,
									kind:            clone.Kind,
									crossRepo:       clone.CrossRepo,
									stitched:        stitched,
									confidence:      clone.Confidence,
									confidenceLabel: clone.ConfidenceLabel,
									origin:          clone.Origin,
									tier:            clone.Tier,
									meta:            clone.Meta,
									demotedGoFile:   demoted,
								})
							}
							releaseResolverClone(clone)
						} else {
							origTo := edge.To
							origKind := edge.Kind
							origCrossRepo := edge.CrossRepo
							origConf := edge.Confidence
							origConfLabel := edge.ConfidenceLabel
							origOrigin := edge.Origin
							origTier := edge.Tier
							origMeta := edge.Meta
							demoted, stitched := cr.resolveEdge(edge, ws, &batch)
							if edge.To != origTo {
								undo = append(undo, crossRepoEdgeUndo{
									edge:            edge,
									to:              origTo,
									kind:            origKind,
									crossRepo:       origCrossRepo,
									stitched:        stitched,
									confidence:      origConf,
									confidenceLabel: origConfLabel,
									origin:          origOrigin,
									tier:            origTier,
									meta:            origMeta,
									demotedGoFile:   demoted,
								})
							}
						}
						processed.Add(1)
					}
					perWorkerStats[idx] = ws
					perWorkerBatch[idx] = batch
					perWorkerUndo[idx] = undo
					if cloneImports {
						perWorkerJobs[idx] = jobs
					}
				}(w, sc[start:end])
			}
			wg.Wait()
			if err := ctx.Err(); err != nil {
				for i := range perWorkerUndo {
					for _, u := range perWorkerUndo[i] {
						u.restore()
					}
				}
				return stats, err
			}

			var scBatch []graph.EdgeReindex
			var demotedByEdge map[*graph.Edge]string
			var undoByEdge map[*graph.Edge]crossRepoEdgeUndo
			for i := range perWorkerBatch {
				scBatch = append(scBatch, perWorkerBatch[i]...)
			}
			for i := range perWorkerUndo {
				for _, u := range perWorkerUndo[i] {
					if u.demotedGoFile != "" {
						if demotedByEdge == nil {
							demotedByEdge = make(map[*graph.Edge]string)
						}
						demotedByEdge[u.edge] = u.demotedGoFile
					}
					if undoByEdge == nil {
						undoByEdge = make(map[*graph.Edge]crossRepoEdgeUndo)
					}
					undoByEdge[u.edge] = u
				}
			}
			for i := range perWorkerJobs {
				for _, job := range perWorkerJobs[i] {
					if undoByEdge == nil {
						undoByEdge = make(map[*graph.Edge]crossRepoEdgeUndo)
					}
					undoByEdge[job.orig] = crossRepoEdgeUndo{
						edge:            job.orig,
						to:              job.orig.To,
						kind:            job.orig.Kind,
						crossRepo:       job.orig.CrossRepo,
						stitched:        job.stitched,
						confidence:      job.orig.Confidence,
						confidenceLabel: job.orig.ConfidenceLabel,
						origin:          job.orig.Origin,
						tier:            job.orig.Tier,
						meta:            job.orig.Meta,
					}
					job.orig.To = job.newTo
					job.orig.Kind = job.kind
					job.orig.CrossRepo = job.crossRepo
					job.orig.Confidence = job.confidence
					job.orig.ConfidenceLabel = job.confidenceLabel
					job.orig.Origin = job.origin
					job.orig.Tier = job.tier
					job.orig.Meta = job.meta
					if job.demotedGoFile != "" {
						if demotedByEdge == nil {
							demotedByEdge = make(map[*graph.Edge]string)
						}
						demotedByEdge[job.orig] = job.demotedGoFile
					}
					scBatch = append(scBatch, graph.EdgeReindex{Edge: job.orig, OldTo: job.oldTo})
				}
			}
			var discardedStitches int
			if len(scBatch) > 0 {
				if cr.validateLiveness {
					scBatch, discardedStitches = cr.filterLiveReindexWithUndo(scBatch, undoByEdge)
				}
				if len(scBatch) > 0 {
					if !cr.applyReindexEdges(scBatch) {
						for _, ri := range scBatch {
							if u, ok := undoByEdge[ri.Edge]; ok {
								u.restore()
							}
						}
						stats.WriteRefused = true
						stats.Unresolved += len(sc)
						return stats, fmt.Errorf("%w: %d cross-repo edge(s)", ErrReindexWriteRefused, len(scBatch))
					}
					stats.mutated = true
					// Moves wait for the last page, as in ResolveAll
					// (placeholderSourceIndex.deferRepoints).
					cr.placeholderSrcIdx.deferRepoints(cr.graph, scBatch, cr.inMemoryRepoForEdge)
					for _, ri := range scBatch {
						cr.noteRetargetedCall(ri.Edge)
						if f := demotedByEdge[ri.Edge]; f != "" {
							cr.noteDemotedGoModuleFile(f)
						}
					}
					reindexTotal += len(scBatch)
					DetectCrossRepoEdgesForReindexes(cr.graph, scBatch)
					cr.clearRequireCache()
				}
			}
			for _, ws := range perWorkerStats {
				if ws == nil {
					continue
				}
				stats.Resolved += ws.Resolved
				stats.Unresolved += ws.Unresolved
				stats.CrossRepoEdges += ws.CrossRepoEdges
				for repo, n := range ws.ByRepo {
					stats.ByRepo[repo] += n
				}
			}
			// Undo tryRemoteStitch's counters when a store discarded the proxy node.
			stats.CrossRepoEdges -= discardedStitches
			stats.Unresolved += discardedStitches
			if cr.validateLiveness && (hi < len(pending) || !streamDone) {
				revBefore, revKnown := loadMutationRevision(cr.graph)
				bridge.releaseForYield()
				yieldHook := cr.chunkYieldHook
				cr.mu.Unlock()
				if yieldHook != nil {
					yieldHook()
				}
				runtime.Gosched()
				cr.mu.Lock()
				mutated := !revKnown
				if revKnown {
					if revAfter, _ := loadMutationRevision(cr.graph); revAfter != revBefore {
						mutated = true
						// An interleaving writer may have created nodes or
						// changed name buckets; drop cross-page retention.
						cr.hotCache.flush()
						cr.clearRequireCache()
					}
				} else {
					cr.clearRequireCache()
				}
				if mutated {
					cr.rustValueProviders.clear()
				}
				bridge.reabsorb(RetryTakeOpts{AllRepos: true}, mutated)
				if err := ctx.Err(); err != nil {
					return stats, err
				}
				// A scoped call on this resolver may have cleared the buckets
				// during the yield. Prepare them before starting workers again.
				cr.buildDirIndexes()
			}
		}
		cr.clearLookupCache()
		if streamDone {
			break
		}
		pending, streamDone, err = pendingStream.nextPage()
		if err != nil {
			return stats, err
		}
		if !pendingStream.countKnown {
			pendingBefore += len(pending)
			pendingTotal.Store(int64(pendingBefore))
		}
		pendingLoaded.Add(int64(len(pending)))
	}
	if _, ok := cr.placeholderSrcIdx.applyDeferredApplied(cr.graph); !ok {
		stats.WriteRefused = true
		return stats, fmt.Errorf("%w: cross-repo placeholder sources", ErrReindexWriteRefused)
	}
	stopProgress()
	cr.logger.Info("cross-repo resolve: compute done",
		zap.Int64("pending", pendingLoaded.Load()),
		zap.Int("reindex_batch", reindexTotal),
		zap.Int("super_chunk", superChunk),
		zap.Duration("elapsed", time.Since(passStart)))
	return stats, nil
}

// ResolveForRepo resolves only unresolved edges originating from nodes
// in the specified repository.
func (cr *CrossRepoResolver) ResolveForRepo(repoPrefix string) *CrossRepoStats {
	stats := &CrossRepoStats{ByRepo: make(map[string]int)}
	cr.mu.Lock()
	defer cr.mu.Unlock()
	retryOpts := cr.retryOptsForRepoLocked(repoPrefix)
	allowedRepoint := cr.allowedRepointFuncForOptsLocked(retryOpts)
	bridge := cr.beginRetryBridgeLocked(retryOpts, func() bool { return stats != nil && stats.WriteRefused })
	defer bridge.finish()
	// One backend query for every out-edge from this repo's nodes,
	// instead of GetRepoNodes followed by GetOutEdges per node. On
	// disk backends (SQLite, DuckDB) the per-node loop
	// was O(repo_nodes) round-trips per pass — single-digit minutes
	// of warmup on a multi-repo workspace where this method runs
	// once per tracked repo.
	stats = cr.resolveScopedLocked(cr.graph.GetRepoEdges(repoPrefix))
	if !stats.WriteRefused && cr.placeholderSrcIdx.hasDeferred() {
		if _, ok := cr.placeholderSrcIdx.applyDeferredForScopeApplied(cr.graph, allowedRepoint); !ok {
			stats.WriteRefused = true
		}
	}
	if !stats.WriteRefused {
		DetectCrossRepoEdgesForRepos(cr.graph, []string{repoPrefix})
	}
	return stats
}

// ResolveForFile is the watcher fast path: it re-resolves only the
// out-edges of the changed file, not the whole repo. The watcher fires
// after every single-file save, and the old ResolveForRepo path
// materialised the repo's ENTIRE edge set (hundreds of thousands of
// edges, each with its meta blob) on every keystroke-save — the
// dominant per-edit allocation flood and the cause of the
// "buffer pool is full" crash on a small resident pool. Scoping to the
// changed file's edges turns that into a GetFileNodes lookup plus one
// batched GetOutEdgesByNodeIDs, bounded by the file's size.
//
// relPath must be the repo-relative graph key — callers convert an
// absolute watcher path via Indexer.RelKey first. A path matching no
// nodes is a no-op.
//
// Scope note: this legacy API resolves only edges the changed file owns.
// Coordinated MultiIndexer mutation paths use ResolveFilesAndIncoming instead,
// so a complete Git/storm batch also re-checks other files' unresolved edges
// that point at symbols newly defined by the changed files. ResolveForRepo
// remains for callers that explicitly request a repository-wide recompute.
func (cr *CrossRepoResolver) ResolveForFile(repoPrefix, relPath string) *CrossRepoStats {
	stats := &CrossRepoStats{ByRepo: make(map[string]int)}
	cr.mu.Lock()
	defer cr.mu.Unlock()
	graphPath := relPath
	if repoPrefix != "" && relPath != repoPrefix && !strings.HasPrefix(relPath, repoPrefix+"/") {
		graphPath = repoPrefix + "/" + strings.TrimPrefix(relPath, "/")
	}
	var retryOpts RetryTakeOpts
	if repoPrefix != "" {
		retryOpts = cr.retryOptsForRepoLocked(repoPrefix)
	} else {
		retryOpts = cr.retryOptsForFilesLocked([]string{graphPath})
	}
	allowedRepoint := cr.allowedRepointFuncForOptsLocked(retryOpts)
	var drainRefused bool
	bridge := cr.beginRetryBridgeLocked(retryOpts, func() bool { return (stats != nil && stats.WriteRefused) || drainRefused })
	defer bridge.finish()
	nodes := cr.graph.GetFileNodes(graphPath)
	if len(nodes) > 0 {
		ids := make([]string, 0, len(nodes))
		for _, n := range nodes {
			if n != nil {
				ids = append(ids, n.ID)
			}
		}
		var edges []*graph.Edge
		for _, es := range cr.graph.GetOutEdgesByNodeIDs(ids) {
			edges = append(edges, es...)
		}
		stats = cr.resolveScopedLocked(edges)
		if !stats.WriteRefused {
			DetectCrossRepoEdgesForFiles(cr.graph, []string{graphPath})
		}
	}
	if !stats.WriteRefused && cr.placeholderSrcIdx.hasDeferred() {
		if _, ok := cr.placeholderSrcIdx.flushMatchingDirectApplied(
			cr.graph,
			func(rp graph.PlaceholderRepoint) bool { return rp.FilePath == graphPath },
			cr.passReindexMaxWait,
		); !ok {
			stats.WriteRefused = true
		}
	}
	if !stats.WriteRefused {
		cr.drainNonFrontierRepointsLocked(allowedRepoint, &drainRefused)
	}
	return stats
}

func (cr *CrossRepoResolver) drainNonFrontierRepointsLocked(allowedRepoint func(graph.PlaceholderRepoint) bool, drainRefused *bool) int {
	if !cr.placeholderSrcIdx.hasDeferred() {
		return 0
	}
	flushed, ok := cr.placeholderSrcIdx.flushBoundedDirectApplied(
		cr.graph,
		incrementalFlushRepointBudget,
		allowedRepoint,
		opportunisticDrainWriteTimeout,
	)
	if !ok {
		*drainRefused = true
	}
	if *drainRefused && cr.logger != nil {
		if cr.takeRetryState == nil && cr.saveRetryState == nil {
			cr.logger.Warn("cross-repo resolver: opportunistic retry drain refused under contention; keeping tail queued",
				zap.Int("remaining_repoints", len(cr.placeholderSrcIdx.deferred)))
		} else {
			cr.logger.Info("cross-repo resolver: opportunistic retry drain deferred under contention",
				zap.Int("remaining_repoints", len(cr.placeholderSrcIdx.deferred)))
		}
	}
	return flushed
}

// resolveScopedLocked lifts every unresolved target among edges to its
// real cross-repo node, then materialises the cross_repo_* parallel-edge
// layer. Shared by repository, legacy file, and batched files-plus-incoming
// scopes. Caller holds cr.mu.
func (cr *CrossRepoResolver) resolveScopedLocked(edges []*graph.Edge) *CrossRepoStats {
	defer cr.clearRequireCache()
	defer cr.clearDirIndexes()
	stats := &CrossRepoStats{ByRepo: make(map[string]int)}
	if len(edges) == 0 {
		return stats
	}
	restubbed, err := cr.resolveTrackedNpmImportsScoped(context.Background(), edges, stats)
	if err != nil {
		stats.WriteRefused = true
		return stats
	}
	if len(restubbed) > 0 {
		stats.mutated = true
	}
	pending := make([]*graph.Edge, 0, len(edges)+len(restubbed))
	seen := make(map[graph.EdgeIdentity]struct{}, len(edges)+len(restubbed))
	for _, edge := range edges {
		if edge != nil && graph.IsUnresolvedTarget(edge.To) {
			id := graph.EdgeIdentityFor(edge)
			if _, dup := seen[id]; !dup {
				seen[id] = struct{}{}
				pending = append(pending, edge)
			}
		}
	}
	for _, edge := range restubbed {
		if edge == nil || !graph.IsUnresolvedTarget(edge.To) {
			continue
		}
		id := graph.EdgeIdentityFor(edge)
		if _, dup := seen[id]; !dup {
			seen[id] = struct{}{}
			pending = append(pending, edge)
		}
	}
	if len(pending) == 0 {
		return stats
	}

	var importPending, restPending []*graph.Edge
	for _, edge := range pending {
		if (edge.Kind == graph.EdgeImports || edge.Kind == graph.EdgeReExports) &&
			strings.HasPrefix(graph.UnresolvedName(edge.To), "import::") {
			importPending = append(importPending, edge)
		} else {
			restPending = append(restPending, edge)
		}
	}

	cr.buildDepModuleIndex()
	defer cr.clearDepModuleIndex()
	cr.warmLookupCache(pending)
	defer cr.clearLookupCache()

	if len(importPending) > 0 {
		phase1Stats := &CrossRepoStats{ByRepo: make(map[string]int)}
		var importReindexBatch []graph.EdgeReindex
		var demotedFiles []string
		for _, edge := range importPending {
			c := *edge
			c.Meta = maps.Clone(edge.Meta)
			if demoted, _ := cr.resolveEdge(&c, phase1Stats, &importReindexBatch); demoted != "" {
				demotedFiles = append(demotedFiles, demoted)
			}
		}
		if len(importReindexBatch) > 0 && !cr.applyReindexEdges(importReindexBatch) {
			stats.WriteRefused = true
			stats.Unresolved += len(pending)
			return stats
		}
		if len(importReindexBatch) > 0 {
			stats.mutated = true
		}
		stats.Resolved += phase1Stats.Resolved
		stats.Unresolved += phase1Stats.Unresolved
		stats.CrossRepoEdges += phase1Stats.CrossRepoEdges
		for repo, n := range phase1Stats.ByRepo {
			stats.ByRepo[repo] += n
		}
		for _, f := range demotedFiles {
			cr.noteDemotedGoModuleFile(f)
		}
		if len(importReindexBatch) > 0 {
			for _, ri := range importReindexBatch {
				cr.noteRetargetedCall(ri.Edge)
			}
			if _, ok := reconcilePlaceholderSourcesWithWindow(cr.graph, nil, importReindexBatch, cr.passReindexMaxWait); !ok {
				cr.placeholderSrcIdx.retainRepoints(repointsFromReindexes(importReindexBatch, cr.inMemoryRepoForEdge))
				stats.WriteRefused = true
				stats.Unresolved += len(restPending)
				return stats
			}
			// Phase 1 committed resolved EdgeImports / EdgeReExports; invalidate
			// per-file out-edge caches before Phase 2 inspects barrels/imports.
			cr.clearRequireCache()
		}
	}

	if len(restPending) > 0 {
		// Build reachableReposByFile AFTER Phase 1 so newly resolved EdgeImports
		// are visible to scopedCandidates; skipped completely when no Phase 2 edges exist.
		cr.buildReachableReposIndex()
		defer cr.clearReachableReposIndex()

		phase2Stats := &CrossRepoStats{ByRepo: make(map[string]int)}
		var restReindexBatch []graph.EdgeReindex
		var demotedFiles []string
		for _, edge := range restPending {
			c := *edge
			c.Meta = maps.Clone(edge.Meta)
			if demoted, _ := cr.resolveEdge(&c, phase2Stats, &restReindexBatch); demoted != "" {
				demotedFiles = append(demotedFiles, demoted)
			}
		}
		if len(restReindexBatch) > 0 && !cr.applyReindexEdges(restReindexBatch) {
			stats.WriteRefused = true
			stats.Unresolved += len(restPending)
			return stats
		}
		if len(restReindexBatch) > 0 {
			stats.mutated = true
		}
		stats.Resolved += phase2Stats.Resolved
		stats.Unresolved += phase2Stats.Unresolved
		stats.CrossRepoEdges += phase2Stats.CrossRepoEdges
		for repo, n := range phase2Stats.ByRepo {
			stats.ByRepo[repo] += n
		}
		for _, f := range demotedFiles {
			cr.noteDemotedGoModuleFile(f)
		}
		if len(restReindexBatch) > 0 {
			for _, ri := range restReindexBatch {
				cr.noteRetargetedCall(ri.Edge)
			}
			// nil index: scoped batches are repo- or file-sized, direct
			// probes beat a whole-graph placeholder-source stream.
			if _, ok := reconcilePlaceholderSourcesWithWindow(cr.graph, nil, restReindexBatch, cr.passReindexMaxWait); !ok {
				cr.placeholderSrcIdx.retainRepoints(repointsFromReindexes(restReindexBatch, cr.inMemoryRepoForEdge))
				stats.WriteRefused = true
				return stats
			}
		}
	}
	return stats
}

// buildDirIndexes walks the graph once and populates two lookup maps
// used by resolveImport — the only resolution path that previously
// scanned every node per edge.
//
//   - dirIndex     keys on filePathDir(file.FilePath) for exact matches
//     (importPath equal to the file's directory).
//   - lastDirIndex keys on the last path component of that directory,
//     covering the common case where an import path is a single name
//     like "logger" and we want any file under .../logger/.
//
// These maps are torn down via clearDirIndexes when the pass completes
// so we don't keep ~N pointers alive between resolves.
func (cr *CrossRepoResolver) buildDirIndexes() {
	if cr.dirIndex != nil {
		return
	}
	cr.dirIndex = make(map[string][]graph.FileNodeIdentity, 128)
	cr.lastDirIndex = make(map[string][]graph.FileNodeIdentity, 128)
	cr.luaByBase = nil
	for file := range graph.FileNodeIdentitiesSeq(cr.graph, nil) {
		addLuaModule(&cr.luaByBase, file)
		dir := filePathDir(file.FilePath)
		cr.dirIndex[dir] = append(cr.dirIndex[dir], file)
		last := lastPathComponent(dir)
		if last != "" && last != dir {
			cr.lastDirIndex[last] = append(cr.lastDirIndex[last], file)
		}
	}
	// Path order, not store order (sortFileIdentities).
	for _, files := range cr.dirIndex {
		sortFileIdentities(files)
	}
	for _, files := range cr.lastDirIndex {
		sortFileIdentities(files)
	}
}

// buildDepModuleIndex mirrors Resolver.buildDepModuleIndex — see that
// method for the full rationale. Cross-repo always scopes the lookup
// by callerRepo, so the same dep node reachable here is the one in the
// importing file's own go.mod.
func (cr *CrossRepoResolver) buildDepModuleIndex() {
	by := make(map[string][]depModuleEntry)
	for n := range graph.RepoNodeIdentitiesSeq(cr.graph, nil, graph.KindContract) {
		if !strings.HasPrefix(n.ID, "dep::") {
			continue
		}
		mp := strings.TrimPrefix(n.ID, "dep::")
		if mp == "" || strings.Contains(mp, "::") {
			continue
		}
		by[n.RepoPrefix] = append(by[n.RepoPrefix], depModuleEntry{
			modulePath: mp,
			nodeID:     n.ID,
		})
	}
	for k := range by {
		entries := by[k]
		sort.Slice(entries, func(i, j int) bool {
			return len(entries[i].modulePath) > len(entries[j].modulePath)
		})
	}
	cr.depModuleIndex = by
}

func (cr *CrossRepoResolver) clearDepModuleIndex() {
	cr.depModuleIndex = nil
}

// lookupDepModule returns the dep::<module> contract ID whose module path is a
// prefix of importPath, scoped to callerRepo. Empty means no match.
func (cr *CrossRepoResolver) lookupDepModule(callerRepo, importPath string) string {
	for _, entry := range cr.depModuleIndex[callerRepo] {
		if importPath == entry.modulePath || strings.HasPrefix(importPath, entry.modulePath+"/") {
			return entry.nodeID
		}
	}
	return ""
}

func (cr *CrossRepoResolver) clearDirIndexes() {
	cr.dirIndex = nil
	cr.lastDirIndex = nil
	cr.luaByBase = nil
}

// buildReachableReposIndex walks every resolved EdgeImports edge and
// records, per caller file, the set of repo prefixes that file imports.
// This is the positive evidence the cross-repo name-only fallbacks
// consult: a candidate in repo R is eligible for caller file F only
// when F imports R. Per-repo resolution (resolver.go) runs first and
// resolves imports — including cross-repo imports, with a precise
// import-path match — so by the time this index is built the import
// graph is settled enough to be trustworthy evidence.
func (cr *CrossRepoResolver) buildReachableReposIndex() {
	// A scoped save can interrupt ResolveAll between chunks.
	if cr.reachableReposByFile != nil {
		cr.clearReachableReposIndex()
	}
	idx := make(map[string]map[string]struct{})
	dirs := make(map[string]map[string]struct{})
	cr.jsTSBindingsByFile = make(map[string]map[string]string)
	cr.javaImportsByFile = make(map[string][]string)
	// Materialise metadata-free import projections and batch-load only target
	// placement fields. A per-edge point lookup here is a query round-trip per
	// import on a disk backend, which under the cross-repo pass's import
	// population was a multi-minute cold-warmup stall.
	var imports, rustImports []*graph.Edge
	ids := make(map[string]struct{})
	for e := range graph.EdgesLightSeq(cr.graph, graph.EdgeImports) {
		imports = append(imports, e)
		if strings.HasSuffix(e.From, ".rs") {
			rustImports = append(rustImports, e)
			ids[e.From] = struct{}{}
		}
		if e.To != "" {
			ids[e.To] = struct{}{}
		}
	}
	if len(imports) == 0 {
		cr.reachableReposByFile = idx
		cr.importedDirsByFile = dirs
		return
	}
	idList := make([]string, 0, len(ids))
	for id := range ids {
		idList = append(idList, id)
	}
	placements := graph.NodePlacementsByIDs(cr.graph, idList)
	cr.indexRustLibraries(rustImports, placements)
	for start := 0; start < len(imports); start += resolvePendingPageRows {
		page := imports[start:min(start+resolvePendingPageRows, len(imports))]
		var sites []graph.EdgeSite
		for _, e := range page {
			if e.CrossRepo && isJSTSPath(e.From) || cr.rustImportsByFile[e.From] != nil {
				sites = append(sites, graph.EdgeSite{From: e.From, Line: e.Line, Kind: graph.EdgeImports})
			}
		}
		// Hydrate Rust use trees only for callers with a reachable library,
		// and JS/TS binding markers only for cross-repo imports.
		full := cr.graph.GetEdgeCandidates(nil, sites)
		for _, e := range page {
			for _, candidate := range full.Site(e.From, e.Line, graph.EdgeImports) {
				if candidate.To == e.To && candidate.FilePath == e.FilePath {
					e = candidate
					break
				}
			}
			if file := cr.rustImportsByFile[e.From]; file != nil {
				file.addUse(e)
			}
			// Only resolved imports carry evidence — an unresolved import
			// target tells us nothing about which repo the caller reaches.
			to, ok := placements[e.To]
			if imported, external := strings.CutPrefix(e.To, "external::"); external && strings.HasSuffix(e.From, ".java") {
				cr.javaImportsByFile[e.From] = append(cr.javaImportsByFile[e.From], imported)
			}
			if !ok {
				continue
			}
			if to.FilePath != "" {
				dir := filePathDir(to.FilePath)
				if dirs[e.From] == nil {
					dirs[e.From] = make(map[string]struct{})
				}
				dirs[e.From][dir] = struct{}{}
			}
			if to.RepoPrefix == "" {
				continue
			}
			marked, _ := e.Meta[NpmImportSpecifierMeta].(string)
			npmLinked := marked != "" && e.CrossRepo
			alias := importBindingAlias(e)
			if e.CrossRepo && isJSTSPath(e.From) {
				// JS/TS imports name bindings, not every symbol in the provider.
				if _, name, ok := strings.Cut(e.To, "::"); ok {
					if alias != "" {
						name = alias
					}
					bindings := cr.jsTSBindingsByFile[e.From]
					if bindings == nil {
						bindings = make(map[string]string)
						cr.jsTSBindingsByFile[e.From] = bindings
					}
					if prior, exists := bindings[name]; !exists || prior == e.To {
						bindings[name] = e.To
					} else {
						bindings[name] = "" // Conflicting bindings must not pick a winner.
					}
				}
			}
			if npmLinked {
				continue
			}
			set := idx[e.From]
			if set == nil {
				set = make(map[string]struct{})
				idx[e.From] = set
			}
			set[to.RepoPrefix] = struct{}{}
		}
	}
	cr.reachableReposByFile = idx
	cr.importedDirsByFile = dirs
}

func (cr *CrossRepoResolver) clearReachableReposIndex() {
	cr.reachableReposByFile = nil
	cr.importedDirsByFile = nil
	cr.javaImportsByFile = nil
	cr.jsTSBindingsByFile = nil
	cr.rustImportsByFile = nil
	cr.rustValueProviders.clear()
	cr.clearRequireCache()
}

func (cr *CrossRepoResolver) clearRequireCache() {
	cr.requireCacheMu.Lock()
	cr.outEdgesByFile = nil
	cr.requireTargetCache = nil
	cr.requireNodeByID = nil
	cr.npmProbeCache = nil
	cr.requireCacheMu.Unlock()
}

// A package-guard refusal is stronger than a same-repo match. The cross-repo
// pass may choose a different, actually imported Go package, but cannot
// resurrect an unrelated same-named package the first pass rejected.
func (cr *CrossRepoResolver) guardedGoPackageChecker(e *graph.Edge) func(*graph.Node) bool {
	if refused, _ := e.Meta["guard_reverted"].(bool); !refused {
		return nil
	}
	caller := cr.cachedGetNode(e.From)
	if caller == nil || caller.Language != "go" {
		return nil
	}
	file := cr.callerFileID(e)
	return func(candidate *graph.Node) bool {
		if candidate.RepoPrefix != caller.RepoPrefix {
			return true
		}
		if candidate.FilePath == "" || file == "" {
			return false
		}
		dir := filePathDir(candidate.FilePath)
		if dir == filePathDir(file) {
			return true
		}
		_, imported := cr.importedDirsByFile[file][dir]
		return imported
	}
}

// reachabilityChecker returns a per-edge closure that reports whether the
// caller of e may reach a candidate in targetRepo. It captures the caller's
// repo + import-reachability set ONCE; the per-call repoReachable re-derived
// both via cachedGetNode on every candidate, so a common cross-repo name
// with thousands of candidates paid O(candidates) redundant cache lookups
// per edge — the bulk of cr's compute wall time. Same semantics as
// repoReachable; only the per-candidate cost differs.
func (cr *CrossRepoResolver) reachabilityChecker(e *graph.Edge) func(targetRepo string) bool {
	callerRepo := cr.callerRepoPrefix(e)
	reachableRepos := cr.reachableReposByFile[cr.callerFileID(e)]
	return func(targetRepo string) bool {
		if targetRepo == "" || targetRepo == callerRepo {
			return true
		}
		if reachableRepos == nil {
			return false
		}
		_, ok := reachableRepos[targetRepo]
		return ok
	}
}

// callerFileID returns the graph ID of the file that owns the edge's
// From symbol. File node IDs equal their path, and EdgeImports edges
// are keyed From=fileID, so this is the lookup key for
// reachableReposByFile. Falls back to the edge's own FilePath when the
// From node can't be resolved.
func (cr *CrossRepoResolver) callerFileID(e *graph.Edge) string {
	if from := cr.cachedGetNode(e.From); from != nil {
		if from.Kind == graph.KindFile {
			return from.ID
		}
		if from.FilePath != "" {
			return from.FilePath
		}
	}
	return e.FilePath
}

// resolveEdge dispatches one unresolved edge through the cross-repo
// resolution paths and, when the resolution lifted the To target,
// appends a re-bind job to batch instead of committing a per-edge
// ReindexEdge transaction. The caller flushes the accumulated batch
// after the whole pass via ReindexEdges so disk backends amortise
// the commit cost.
// warmLookupCache batches the per-edge GetNode / FindNodesByName the
// cross-repo worker loop would otherwise fire serially — the mirror of
// Resolver.warmLookupCache (resolver.go). It includes the authoritative
// negative: a queried name with no node records an empty result, so the
// 200k+ external-call stubs return from the cache instead of each
// scanning the unindexed name column (the warmup hang).
func (cr *CrossRepoResolver) warmLookupCache(pending []*graph.Edge) {
	if len(pending) == 0 {
		return
	}
	idSet := make(map[string]struct{}, len(pending))
	nameSet := make(map[string]struct{}, len(pending))
	qualNameSet := make(map[string]struct{})
	for _, e := range pending {
		if e == nil {
			continue
		}
		bare := graph.UnresolvedName(e.To)
		if b := jsLexicalCallBinding(e, bare); b != "" {
			switch b {
			case graph.JSPendingParameter, graph.JSLexicalLocal:
				continue
			case graph.JSLexicalRequire:
				if e.From != "" {
					idSet[e.From] = struct{}{}
				}
				continue
			}
		}
		if e.From != "" {
			idSet[e.From] = struct{}{}
		}
		if name := identifierFromTarget(bare); name != "" {
			nameSet[name] = struct{}{}
		}
		// Seed the RAW unresolved name too. This is pure scan-avoidance and
		// changes no resolution outcome: the legit cross-repo matches use the
		// bare identifier (seeded above) and resolve fine. The problem is the
		// EXTERNAL / unresolvable residual that dominates this pass (stdlib +
		// out-of-tree "calls" that never match a node): resolveFunctionCall
		// looks them up by their full target (e.g. "extern::pkg::Foo"), which
		// the stripped pre-warm key ("Foo") didn't cover, so they missed the
		// cache and fell through to a per-edge FindNodesByName scan — the
		// parallel cross-repo storm. Seeding the raw form lets them hit the
		// authoritative negative instead of scanning.
		if bare != "" {
			nameSet[bare] = struct{}{}
		}
		// Import targets: mirror resolveEdge's dispatch (TrimPrefix of the
		// bare unresolved:: form) so the seeded name matches the complete
		// qualified-name candidate lookup used by resolveImport.
		if t := strings.TrimPrefix(e.To, unresolvedPrefix); strings.HasPrefix(t, "import::") {
			if qn := strings.TrimPrefix(t, "import::"); qn != "" {
				qualNameSet[qn] = struct{}{}
			}
		}
	}
	ids := make([]string, 0, len(idSet))
	for id := range idSet {
		ids = append(ids, id)
	}
	names := make([]string, 0, len(nameSet))
	for n := range nameSet {
		names = append(names, n)
	}
	cr.nodeByID = cr.hotCachedNodesByIDs(ids)
	cr.nodesByName = cr.hotCachedNodesByNames(names)
	// Authoritative negatives: record an empty result for every queried
	// name that has no node, so the cached lookup returns empty instead
	// of falling through to a per-edge FindNodesByName scan.
	if cr.nodesByName == nil {
		cr.nodesByName = make(map[string][]*graph.Node, len(nameSet))
	}
	for n := range nameSet {
		if _, ok := cr.nodesByName[n]; !ok {
			cr.nodesByName[n] = nil
		}
	}
	// Fold every candidate node into the id cache too, so a downstream
	// GetNode on a chosen target hits instead of going to the store.
	if cr.nodeByID == nil && len(cr.nodesByName) > 0 {
		cr.nodeByID = make(map[string]*graph.Node, len(cr.nodesByName))
	}
	for _, hits := range cr.nodesByName {
		for _, n := range hits {
			if n == nil || n.ID == "" {
				continue
			}
			if _, ok := cr.nodeByID[n.ID]; !ok {
				cr.nodeByID[n.ID] = n
			}
		}
	}
	// Index the name hits by repo so resolveFunctionCall / resolveMethodCall
	// collect ONLY the caller's reachable-repo, same-language candidates
	// instead of fetching every same-named node across all repos + languages
	// and discarding the unreachable majority per edge (the cross-repo
	// candidate-iteration cost). Every pre-warmed name gets an entry (empty
	// for an authoritative negative) so scopedCandidates can distinguish
	// "pre-warmed, no node" (return empty) from "not pre-warmed" (fall
	// through to the flat cache).
	cr.nodesByNameRepo = make(map[string]map[string][]*graph.Node, len(cr.nodesByName))
	for name, hits := range cr.nodesByName {
		byRepo := make(map[string][]*graph.Node)
		for _, n := range hits {
			if n == nil {
				continue
			}
			byRepo[n.RepoPrefix] = append(byRepo[n.RepoPrefix], n)
		}
		cr.nodesByNameRepo[name] = byRepo
	}
	// Pre-warm every import qualified-name candidate plus authoritative
	// negatives, avoiding one indexed store probe per cross-repo import edge.
	if len(qualNameSet) > 0 {
		qns := make([]string, 0, len(qualNameSet))
		for q := range qualNameSet {
			qns = append(qns, q)
		}
		cr.nodesByQualName = cr.graph.GetNodesByQualNames(qns)
		if cr.nodesByQualName == nil {
			cr.nodesByQualName = make(map[string][]*graph.Node, len(qualNameSet))
		}
		for q := range qualNameSet {
			if _, ok := cr.nodesByQualName[q]; !ok {
				cr.nodesByQualName[q] = nil
			}
		}
	}
}

func (cr *CrossRepoResolver) clearLookupCache() {
	cr.nodeByID = nil
	cr.nodesByName = nil
	cr.nodesByNameRepo = nil
	cr.nodesByQualName = nil
	cr.declaredTypes.Clear()
	cr.clearRequireCache()
}

// scopedCandidates returns the candidates named `name` the caller of e could
// plausibly resolve to: nodes in the caller's own repo, a repo its file
// imports (reachableReposByFile), or no repo (synthetic) — AND of the
// caller's language (a Go call can't bind a same-named TypeScript symbol).
// This applies the import + language prune at the SOURCE: cachedFindNodesByName
// returns every same-named node across all repos and languages (thousands for
// a common name), which the per-edge loops then iterate and discard; the
// per-pass name→repo index collects only the relevant few. Names absent from
// the index (not pre-warmed) fall through to the flat cache, preserving the
// negative-cache + correctness contract.
//
// Like cachedFindNodesByName, the pre-warmed index holds no parameter,
// local, field or import node (crossRepoNonCandidateKinds): a name only
// those kinds carry reads as an authoritative negative here.
func (cr *CrossRepoResolver) scopedCandidates(e *graph.Edge, name string) []*graph.Node {
	byRepo, ok := cr.nodesByNameRepo[name]
	if !ok {
		return cr.cachedFindNodesByName(name)
	}
	if len(byRepo) == 0 {
		return nil // pre-warmed, no node (authoritative negative)
	}
	caller := cr.cachedGetNode(e.From)
	callerRepo, callerLang, callerFile := "", "", e.FilePath
	if caller != nil {
		callerRepo = caller.RepoPrefix
		callerLang = caller.Language
		if caller.Kind == graph.KindFile {
			callerFile = caller.ID
		} else if caller.FilePath != "" {
			callerFile = caller.FilePath
		}
	}
	reachableRepos := cr.reachableReposByFile[callerFile]
	var out []*graph.Node
	keep := func(repo string) {
		for _, n := range byRepo[repo] {
			if callerLang == "" || n.Language == "" || n.Language == callerLang {
				out = append(out, n)
			}
		}
	}
	keep(callerRepo)
	if callerRepo != "" {
		keep("") // synthetic / no-repo nodes are always reachable
	}
	for r := range reachableRepos {
		if r != callerRepo && r != "" {
			keep(r)
		}
	}
	return out
}

// cachedGetNode consults the per-pass id cache first, falling through to
// the store on a miss (positive-only: absence means "not pre-warmed").
func (cr *CrossRepoResolver) cachedGetNode(id string) *graph.Node {
	if id == "" {
		return nil
	}
	if cr.nodeByID != nil {
		if n, ok := cr.nodeByID[id]; ok {
			return n
		}
	}
	return cr.graph.GetNode(id)
}

// cachedFindNodesByName consults the per-pass name cache first. A
// pre-warmed name with no node returns empty (authoritative negative);
// a name absent from the cache falls through to the store.
//
// The pre-warmed buckets leave out crossRepoNonCandidateKinds (parameters,
// locals, fields, imports), so a name only those kinds carry is a cached
// negative. A future consumer of fields or imports by name must not read
// this cache (or scopedCandidates, built from it) without widening the
// warm-up first.
func (cr *CrossRepoResolver) cachedFindNodesByName(name string) []*graph.Node {
	if name == "" {
		return nil
	}
	if cr.nodesByName != nil {
		if hits, ok := cr.nodesByName[name]; ok {
			return hits
		}
	}
	return cr.graph.FindNodesByName(name)
}

// cachedFindNodesByQualName serves resolveImport's complete candidate lookup
// from the per-pass cache, including authoritative negative slices.
func (cr *CrossRepoResolver) cachedFindNodesByQualName(qualName string) []*graph.Node {
	if qualName == "" {
		return nil
	}
	if cr.nodesByQualName != nil {
		if nodes, ok := cr.nodesByQualName[qualName]; ok {
			return nodes
		}
	}
	return cr.graph.GetNodesByQualNames([]string{qualName})[qualName]
}

type crossRepoEdgeUndo struct {
	edge            *graph.Edge
	to              string
	kind            graph.EdgeKind
	crossRepo       bool
	stitched        bool
	confidence      float64
	confidenceLabel string
	origin          string
	tier            string
	meta            map[string]any
	demotedGoFile   string
}

func (u crossRepoEdgeUndo) restore() {
	if u.edge == nil {
		return
	}
	u.edge.To = u.to
	u.edge.Kind = u.kind
	u.edge.CrossRepo = u.crossRepo
	u.edge.Confidence = u.confidence
	u.edge.ConfidenceLabel = u.confidenceLabel
	u.edge.Origin = u.origin
	u.edge.Tier = u.tier
	u.edge.Meta = u.meta
}

func (cr *CrossRepoResolver) resolveEdge(e *graph.Edge, stats *CrossRepoStats, batch *[]graph.EdgeReindex) (demotedGoFile string, stitched bool) {
	oldTo := e.To
	if target, byName := graph.ReplacedTarget(e); target != "" {
		// Read past the page's cache, and before the record below: a target
		// missing because its replacement runs then always finds the record.
		if node := cr.graph.GetNode(target); node != nil {
			graph.RebindReplacedTarget(e)
			stats.Resolved++
			if e.CrossRepo {
				stats.CrossRepoEdges++
				stats.ByRepo[node.RepoPrefix]++
			}
			*batch = append(*batch, graph.EdgeReindex{Edge: e, OldTo: oldTo})
			return "", false
		}
		if byName == "" || oldTo != byName && cr.beingReplaced(graph.RepoPrefixOfID(target)) {
			stats.Unresolved++
			return "", false
		}
		// The target is gone: from here on it is a reference by name.
		e.To = byName
	}
	// Shared with the master resolver: a derived tests clone is never
	// bound independently on any path (see resolutionExempt). A Rust call whose type is
	// away waits for it, as in the master resolver.
	if resolutionExempt(e) || graph.RestubWaits(e) {
		stats.Unresolved++
		return "", false
	}
	// UnresolvedName handles BOTH the bare `unresolved::X` and the
	// multi-repo `<repo>::unresolved::X` forms; a plain TrimPrefix only
	// strips the bare form, leaving prefixed stubs (which fix-1's widened
	// EdgesWithUnresolvedTarget now feeds this pass) with target=full-id —
	// so the lookup key matched no node and missed the per-pass name cache,
	// turning every prefixed stub into a futile per-edge FindNodesByName
	// scan. Mirrors the master Resolver.resolveEdge.
	target := graph.UnresolvedName(e.To)
	if target == "" {
		target = strings.TrimPrefix(e.To, unresolvedPrefix)
	}

	switch {
	case e.Kind == graph.EdgeCalls && (e.Meta["rust_path"] != nil || e.Meta["rust_bare_call"] == true ||
		strings.HasPrefix(target, "*.") && strings.HasSuffix(e.FilePath, ".rs")):
		// Local paths belong to the Rust scope pass. Only an unambiguous
		// foreign binding may bypass it, never a trailing-name match.
		if pick := cr.rustCrossRepoCall(e, target); pick != nil {
			e.To, e.CrossRepo = pick.ID, true
			e.Origin, e.Confidence = graph.OriginASTInferred, 0.75
			e.ConfidenceLabel = graph.ConfidenceLabelFor(e.Kind, e.Confidence)
			stats.Resolved++
			stats.CrossRepoEdges++
			stats.ByRepo[pick.RepoPrefix]++
		} else {
			stats.Unresolved++
		}
	case strings.HasSuffix(e.FilePath, ".go") && strings.HasPrefix(target, "extern::"):
		demotedGoFile = cr.resolveGoExtern(e, strings.TrimPrefix(target, "extern::"), stats)
	case strings.HasPrefix(target, "import::"):
		before := *e
		before.Meta = maps.Clone(e.Meta)
		cr.resolveImport(e, strings.TrimPrefix(target, "import::"), stats)
		if replaced, _ := graph.ReplacedTarget(&before); replaced != "" && strings.HasPrefix(e.To, "external::") {
			// The package is gone, and its directory is not the import path
			// an external target needs: wait for the repository instead.
			*e = before
			e.To = oldTo
		}
	case e.Meta[graph.CppMemberCallMeta] == true:
		cr.resolveMethodCall(e, target, stats)
	case strings.HasPrefix(target, "*."):
		cr.resolveMethodCall(e, strings.TrimPrefix(target, "*."), stats)
	case e.Meta["rust_value_path"] != nil && (e.Kind == graph.EdgeInstantiates || e.Kind == graph.EdgeReferences):
		raw, _ := e.Meta["rust_value_path"].(string)
		if raw == "" {
			raw = target
		}
		if pick := cr.rustCrossRepoValue(e, raw); pick != nil {
			bindRustValue(e, raw, pick)
			e.CrossRepo = isCrossRepoHop(cr.callerRepoPrefix(e), pick.RepoPrefix)
			e.Origin, e.Confidence = graph.OriginASTResolved, 0.9
			e.ConfidenceLabel = graph.ConfidenceLabelFor(e.Kind, e.Confidence)
			stats.Resolved++
			if e.CrossRepo {
				stats.CrossRepoEdges++
				stats.ByRepo[pick.RepoPrefix]++
			}
		} else {
			stats.Unresolved++
		}
	case ownedInOtherFile(e):
		// A member belongs to a type of its own repository, or to none.
		stats.Unresolved++
	case e.Kind == graph.EdgeExtends || e.Kind == graph.EdgeImplements || e.Kind == graph.EdgeComposes:
		// Type-hierarchy edges never resolve to a function/method.
		// CrossRepoResolver has no type-only resolution path, and a
		// cross-repo supertype requires the child's file to import the
		// parent's repo — which would have let per-repo resolution
		// (or a precise import) land it already. Leave it unresolved
		// rather than let resolveFunctionCall match a coincidental
		// cross-repo function of the same name.
		stats.Unresolved++
	default:
		cr.resolveFunctionCall(e, target, stats)
		// Last-resort cross-daemon proxy-edge stitch: only when local
		// resolution left the edge unresolved, proxy-edge minting is on,
		// and a prober is wired. Never stitch a lexically shadowed or
		// locally required JS/TS call.
		if e.To == oldTo && cr.edgesEnabled && cr.prober != nil && e.Meta[graph.JSLexicalBindingMeta] == nil {
			stitched = cr.tryRemoteStitch(e, target, stats)
		}
	}

	if e.To != oldTo {
		if target, _ := graph.ReplacedTarget(e); target != "" && !graph.IsUnresolvedTarget(e.To) {
			graph.ClearReplacedTarget(e)
		}
		if !graph.IsUnresolvedTarget(e.To) && e.Meta != nil {
			if _, has := e.Meta["guard_reverted"]; has {
				e.Meta = maps.Clone(e.Meta)
				delete(e.Meta, "guard_reverted")
			}
		}
		*batch = append(*batch, graph.EdgeReindex{Edge: e, OldTo: oldTo})
	}
	return demotedGoFile, stitched
}

// beingReplaced reports whether a replacement of repo is running or stopped
// halfway: a target missing now can come back with the rebuild. The answer is
// not kept for the pass, because a replacement can start while the pass runs;
// the store holds the records in memory.
func (cr *CrossRepoResolver) beingReplaced(repo string) bool {
	work, ok := cr.graph.(graph.RepoWorkStore)
	if !ok {
		return false
	}
	_, held := graph.FindRepoWork(work.RepoWork(repo), graph.RepoWorkRetrack)
	return held
}

// ResolveReplacedReferences binds the links that were parked while the whole
// repository of their target was replaced (graph.ParkReplacedTarget). While
// that replacement has not finished, only links whose target exists are bound.
func (cr *CrossRepoResolver) ResolveReplacedReferences(edges []*graph.Edge) *CrossRepoStats {
	stats := &CrossRepoStats{ByRepo: make(map[string]int)}
	if len(edges) == 0 {
		return stats
	}
	seen := make(map[string]struct{})
	var files []string
	for _, e := range edges {
		if _, dup := seen[e.FilePath]; !dup && e.FilePath != "" {
			seen[e.FilePath] = struct{}{}
			files = append(files, e.FilePath)
		}
	}
	cr.mu.Lock()
	defer cr.mu.Unlock()
	bridge := cr.beginRetryBridgeLocked(cr.retryOptsForFilesLocked(files), func() bool { return stats.WriteRefused })
	defer bridge.finish()
	stats = cr.resolveScopedLocked(edges)
	if !stats.WriteRefused && DetectCrossRepoEdgesForFiles(cr.graph, files) > 0 {
		stats.mutated = true
	}
	return stats
}

// filterLiveReindex validates a resolved batch before applying it on the
// chunked path: a concurrent edit during an inter-chunk yield may have evicted
// an edge (reindexing it half-resurrects it and can panic) or its resolved
// target node (a dangling edge). Drop evicted edges; revert a resolution whose
// target is gone. O(batch) — only the edges that actually resolved, NOT the
// whole pending set (an O(pending*out-degree) per-edge check stalled the pass).
func (cr *CrossRepoResolver) filterLiveReindex(batch []graph.EdgeReindex) []graph.EdgeReindex {
	live, _ := cr.filterLiveReindexWithUndo(batch, nil)
	return live
}

func (cr *CrossRepoResolver) filterLiveReindexWithUndo(batch []graph.EdgeReindex, undoByEdge map[*graph.Edge]crossRepoEdgeUndo) ([]graph.EdgeReindex, int) {
	sites := make([]graph.EdgeSite, 0, len(batch))
	targetIDs := make([]string, 0, len(batch))
	for _, reindex := range batch {
		if reindex.Edge == nil {
			continue
		}
		sites = append(sites, graph.EdgeSite{
			From: reindex.Edge.From, Line: reindex.Edge.Line, Kind: reindex.Edge.Kind,
		})
		if !isSyntheticResolveTarget(reindex.Edge.To) && !namesReplacedTargetAgain(reindex.Edge) {
			targetIDs = append(targetIDs, reindex.Edge.To)
		}
	}
	liveCandidates := cr.graph.GetEdgeCandidates(nil, sites)
	targets := cr.graph.GetNodesByIDs(targetIDs)
	discardedStitches := 0
	out := batch[:0]
	for _, reindex := range batch {
		edge := reindex.Edge
		if edge == nil {
			continue
		}
		live := false
		for _, candidate := range liveCandidates.Site(edge.From, edge.Line, edge.Kind) {
			if candidate == edge || (candidate != nil && candidate.To == reindex.OldTo && candidate.FilePath == edge.FilePath) {
				live = true
				break
			}
		}
		if !live {
			continue
		}
		if !isSyntheticResolveTarget(edge.To) && !namesReplacedTargetAgain(edge) && targets[edge.To] == nil {
			if u, ok := undoByEdge[edge]; ok {
				if u.stitched {
					discardedStitches++
				}
				u.restore()
			} else {
				edge.To = reindex.OldTo
			}
			continue
		}
		out = append(out, reindex)
	}
	return out, discardedStitches
}

// isSyntheticResolveTarget reports whether a resolved target is an intentional
// placeholder rather than a concrete graph node (so the chunked path's
// target-liveness guard must not treat its absence as an evicted candidate).
func isSyntheticResolveTarget(to string) bool {
	return strings.HasPrefix(to, "external::") || strings.HasPrefix(to, "extern::") ||
		strings.HasPrefix(to, "dep::") || graph.IsStdlibStub(to)
}

// namesReplacedTargetAgain reports whether e, parked while the repository of
// its target was replaced, goes back to an unresolved reference by name: a
// rewrite that has no target node to check.
func namesReplacedTargetAgain(e *graph.Edge) bool {
	target, byName := graph.ReplacedTarget(e)
	return target != "" && e.To == byName
}

// resolveChunkEnabled reports whether the global resolve passes process their
// pending set in super-chunks, releasing the resolve mutex between chunks so
// interactive single-file edits can interleave instead of waiting out the
// whole pass. Default ON; GORTEX_RESOLVE_CHUNK=0 restores the prior
// whole-pass-locked behaviour.
func resolveChunkEnabled() bool {
	if v := os.Getenv("GORTEX_RESOLVE_CHUNK"); v != "" {
		return v != "0" && !strings.EqualFold(v, "false")
	}
	return true
}

// resolveChunkSize is the number of pending edges resolved + applied per chunk
// before the resolve mutex is yielded. GORTEX_RESOLVE_CHUNK_SIZE overrides;
// default 2048 — large enough to amortise the per-chunk worker barrier, small
// enough that a waiting edit is delayed by at most one chunk's compute.
func resolveChunkSize() int {
	if v := os.Getenv("GORTEX_RESOLVE_CHUNK_SIZE"); v != "" {
		if n, err := strconv.Atoi(v); err == nil && n > 0 {
			return n
		}
	}
	return 2048
}

// callerRepoPrefix returns the RepoPrefix of the node that owns the edge's From field.
func (cr *CrossRepoResolver) callerRepoPrefix(e *graph.Edge) string {
	fromNode := cr.cachedGetNode(e.From)
	if fromNode != nil {
		return fromNode.RepoPrefix
	}
	return ""
}

// isCrossRepoHop reports whether resolving from callerRepo to targetRepo
// actually crosses a repository boundary.
//
// An empty targetRepo is NOT a crossing. Synthetic global externals —
// `dep::…`, `external::…`, non-Go `module::…` — carry no repo prefix because
// they model third-party symbols owned by no repository and visible from
// every one. Stamping Edge.CrossRepo on them inflates cross-repo edge counts
// and files them under stats.ByRepo[""], a key that names no repo, so
// `analyze kind=cross_repo` reports boundary crossings that never happened.
//
// This was invisible while a lone repo indexed unprefixed: caller and
// candidate were both "" so the same-repo tier claimed global externals
// first. Once every repo carries a prefix they fall through to the
// cross-repo fallback tier instead, where the reachability gate admits any
// empty target unconditionally.
func isCrossRepoHop(callerRepo, targetRepo string) bool {
	return targetRepo != "" && targetRepo != callerRepo
}

// csharpVerdictCaller reports whether e's unresolved state is the C#
// member gates' verdict, which no name-only tier may overturn. Keyed to
// exactly "csharp" — razor/fsharp callers never enter those gates, so
// blocking their fallback would only lose edges. A missing caller node
// fails CLOSED on the .cs file path: the dangling-From window is the
// eviction window, where resurrecting a refused bind matters most.
func (cr *CrossRepoResolver) csharpVerdictCaller(e *graph.Edge) bool {
	if cn := cr.cachedGetNode(e.From); cn != nil {
		return cn.Language == "csharp"
	}
	return strings.HasSuffix(e.FilePath, ".cs")
}

// methodOfVisibleType returns the one of methods that a call means. All of them have
// a receiver type of the name that the caller knows. If they belong to several types,
// that is the type in the caller's own file, else the one that a Java import names, else
// the only one in a folder which the file is in or imports from. It returns nil if there
// is none or more than one.
func (cr *CrossRepoResolver) methodOfVisibleType(e *graph.Edge, methods []*graph.Node) *graph.Node {
	file := cr.callerFileID(e)
	return methodSeenFrom(cr.cachedGetNode(e.From), file, methods, cr.importedDirsByFile[file], func() []string { return cr.javaImportsByFile[file] })
}

// methodOfVisibleType is CrossRepoResolver.methodOfVisibleType inside a repository.
func (r *Resolver) methodOfVisibleType(e *graph.Edge, methods []*graph.Node) *graph.Node {
	return methodSeenFrom(r.cachedGetNode(e.From), e.FilePath, methods, r.reachableDirsByFile[e.FilePath], func() []string { return r.javaImportsOf(e.FilePath) })
}

// javaImportsOf returns the paths that a Java file imports, as org/acme/Type. It reads
// them from the graph once in a pass.
func (r *Resolver) javaImportsOf(file string) []string {
	if !strings.HasSuffix(file, ".java") {
		return nil
	}
	get, ok := r.javaImports.Load(file)
	if !ok {
		get, _ = r.javaImports.LoadOrStore(file, sync.OnceValue(func() (imports []string) {
			for _, e := range r.graph.GetOutEdges(file) {
				if imported, external := strings.CutPrefix(e.To, "external::"); external && e.Kind == graph.EdgeImports {
					imports = append(imports, imported)
				}
			}
			return imports
		}))
	}
	return get.(func() []string)()
}

// methodSeenFrom is methodOfVisibleType for a caller in file. The file imports from
// the folders in dirs, and a Java file by the paths in javaImports.
func methodSeenFrom(caller *graph.Node, file string, methods []*graph.Node, dirs map[string]struct{}, javaImports func() []string) *graph.Node {
	if only := methodOfOneType(methods); only != nil || len(methods) == 0 {
		return only
	}
	imports := javaImports()
	var near, named, visible []*graph.Node
	for _, m := range methods {
		dir := filePathDir(m.FilePath)
		_, imported := dirs[dir]
		if m.FilePath == file {
			near = append(near, m)
		}
		if importsJavaType(imports, m) {
			named = append(named, m)
		}
		if imported || exactFileReachable(dirs, m.FilePath) || dir == filePathDir(file) || sameScopePackage(caller, m) {
			visible = append(visible, m)
		}
	}
	if len(near) > 0 {
		return methodOfOneType(near)
	}
	if len(named) > 0 {
		return methodOfOneType(named)
	}
	return methodOfOneType(visible)
}

// importsJavaType reports whether one of the imports of a Java file names the receiver
// type of m. The path of the import ends in the type; the part before it is the package,
// or the class that the type is nested in.
func importsJavaType(imports []string, m *graph.Node) bool {
	declared := "/" + strings.TrimSuffix(m.FilePath, ".java")
	for _, imported := range imports {
		outer, name := path.Split(imported)
		if name == nodeReceiverType(m) && (strings.HasSuffix(declared, "/"+imported) || strings.HasSuffix(declared, "/"+strings.TrimSuffix(outer, "/"))) {
			return true
		}
	}
	return false
}

// methodOfOneType returns the first of methods in their file if one type declares
// them all, else nil. Overloads are methods of one type, and so are the Go methods of
// a type that a folder declares once for each platform.
func methodOfOneType(methods []*graph.Node) *graph.Node {
	var first *graph.Node
	for _, m := range methods {
		switch {
		case first == nil:
			first = m
		case !overloadsOfOne(first, m) && (m.Language != "go" || filePathDir(m.FilePath) != filePathDir(first.FilePath)):
			return nil
		case m.FilePath < first.FilePath || m.FilePath == first.FilePath && m.StartLine < first.StartLine:
			first = m
		}
	}
	return first
}

// onlyOwnDeclaration returns the ID of the one declaration of this name in the
// caller's own repository, or "" if there are several or the main resolver has
// decided about the call. Overloads are one declaration (see onlyDeclaration).
//
// The package guard takes back a link into a folder that the caller's file
// imports nothing from. That is a decision where an import, the package or the
// receiver's type names the declaration, and for member calls in the languages
// of loneMemberLang, whose methods the guard itself keeps if they are declared
// once. Elsewhere it says nothing about the call: Razor, Swift and Ruby need no
// import, C imports a header, and all that a member call in Python has is its
// name. There the guard's own rule holds here: a name that is declared once
// keeps its link, and of several declarations none is taken.
//
// The guard never sees a method with overloads, because the main resolver
// already leaves a call open if several methods have its name. So in the
// languages of loneMemberLang, except Go and Rust, its rule is applied to them
// here: the call gets its link, unless its receiver has a type from outside the
// repository.
//
// Overloads get no link if a function, a method or a type has their name too.
// Kotlin writes a call of the function named(x) like one of an extension with
// that name, and os.read(path) in Scala can be a call of the object read.
func (cr *CrossRepoResolver) onlyOwnDeclaration(e *graph.Edge, candidates []*graph.Node, memberCall bool, kinds ...graph.NodeKind) string {
	caller := cr.cachedGetNode(e.From)
	if caller == nil || !isCallLikeEdge(e.Kind) {
		return ""
	}
	switch caller.Language {
	case "go", "rust", "typescript", "tsx":
		return ""
	case "java":
		if !memberCall {
			return "" // the name of a type: all calls are written as member calls
		}
	case "python":
		if !memberCall {
			return "" // a name of the file, of an import or a builtin: no other file declares it
		}
	}
	only, overloaded := onlyDeclaration(candidates, func(c *graph.Node) bool {
		return c.RepoPrefix != caller.RepoPrefix || !slices.Contains(kinds, c.Kind) ||
			c.Kind == graph.KindMethod && !memberCall && bareCallSkipsMethods(caller.Language)
	})
	if only == nil {
		return ""
	}
	if overloaded && slices.ContainsFunc(candidates, func(c *graph.Node) bool {
		if c.RepoPrefix != caller.RepoPrefix || c.Kind == only.Kind {
			return false
		}
		switch c.Kind {
		case graph.KindFunction, graph.KindMethod, graph.KindType, graph.KindInterface:
			return true
		}
		return false
	}) {
		return ""
	}
	if only.Kind == graph.KindMethod && memberCall && loneMemberLang(caller.Language) {
		receiver := edgeReceiverType(e)
		if !overloaded || receiver != "" && !cr.declaresType(caller.RepoPrefix, receiver) {
			return ""
		}
	}
	return only.ID
}

// declaresType reports whether the repository declares a type of this name.
// It remembers the answers until the lookup cache is cleared.
func (cr *CrossRepoResolver) declaresType(repo, name string) bool {
	key := repo + "\x00" + name
	if known, ok := cr.declaredTypes.Load(key); ok {
		return known.(bool)
	}
	declared := slices.ContainsFunc(cr.cachedFindNodesByName(name), func(n *graph.Node) bool {
		return n != nil && n.RepoPrefix == repo && (n.Kind == graph.KindType || n.Kind == graph.KindInterface)
	})
	cr.declaredTypes.Store(key, declared)
	return declared
}

func (cr *CrossRepoResolver) resolveFunctionCall(e *graph.Edge, funcName string, stats *CrossRepoStats) {
	// Lexical shadows (parameters and non-require locals) have no cross-repo
	// callee; local require() bindings resolve strictly against their own
	// required module rather than unrelated file-wide ES imports.
	if binding := e.Meta[graph.JSLexicalBindingMeta]; binding != nil {
		if binding == graph.JSLexicalRequire {
			cr.resolveJSRequireCall(e, funcName, stats)
			return
		}
		stats.Unresolved++
		return
	}
	file := cr.callerFileID(e)
	pending, _ := e.Meta[graph.JSPendingBindingMeta].(string)
	if pending != "" && pending != graph.JSPendingImport {
		stats.Unresolved++
		return
	}
	if target := cr.jsTSBindingsByFile[file][funcName]; target != "" {
		if imported := cr.cachedGetNode(target); imported != nil && (imported.Kind == graph.KindFunction || imported.Kind == graph.KindMethod) {
			if _, has := e.Meta[graph.JSPendingBindingMeta]; has {
				e.Meta = maps.Clone(e.Meta)
				delete(e.Meta, graph.JSPendingBindingMeta)
			}
			e.To = imported.ID
			stats.Resolved++
			if isCrossRepoHop(cr.callerRepoPrefix(e), imported.RepoPrefix) {
				e.CrossRepo = true
				stats.CrossRepoEdges++
				stats.ByRepo[imported.RepoPrefix]++
			}
			return
		}
	}
	if pending != "" {
		stats.Unresolved++
		return
	}
	candidates := cppTakingArgs(scopePositionalArgHints(e.Meta), cr.scopedCandidates(e, funcName))
	if rustCallOnValue(e) {
		candidates = slices.DeleteFunc(slices.Clone(candidates), func(n *graph.Node) bool { return n.Kind == graph.KindFunction })
	}
	if len(candidates) == 0 {
		stats.Unresolved++
		return
	}

	// A restubbed C# member call travels as a bare name and lands here
	// instead of resolveMethodCall — the member_call evidence in Meta
	// still marks it as a member-gate verdict.
	if mc, _ := e.Meta["member_call"].(bool); mc && cr.csharpVerdictCaller(e) {
		stats.Unresolved++
		return
	}
	// A C# or Go simple name the caller's own declaration space binds (local
	// function, parameter, local) has no in-graph callee; the
	// per-repo pass left it unresolved on purpose and the name-only tier
	// below must not overturn that.
	if localShadowed(e) {
		stats.Unresolved++
		return
	}

	callerRepo := cr.callerRepoPrefix(e)
	if qualifier := scopeMetaString(e.Meta, MetaScopeQualifier); qualifier != "" {
		// The per-repo pass compared the candidates of the caller's repo already.
		scope := cppScopeOfCall(e, MetaScopeQualifier)
		candidates = selectNodes(candidates, func(c *graph.Node) bool { return c.RepoPrefix != callerRepo && !scope.dependent })
		if fits, _ := scope.namespaceMembers(candidates); len(fits) > 0 {
			candidates = fits
		} else {
			candidates = selectNodes(candidates, func(c *graph.Node) bool { return cppClassOf(c) == scope.class })
		}
	}
	callerWS := cr.callerWorkspaceID(e)
	reachable := cr.reachabilityChecker(e)
	packageReachable := cr.guardedGoPackageChecker(e)

	// 1. A same-repo match ends it: the main resolver saw that candidate and
	// left the call unresolved (see resolveMethodCall). Bound here are only the
	// one declaration of the name, where the main resolver gave no verdict, and
	// a Go call the package guard took back, to a package its file imports or
	// is in.
	if only := cr.onlyOwnDeclaration(e, candidates, false, graph.KindFunction, graph.KindMethod); only != "" {
		e.To = only
		stats.Resolved++
		return
	}
	for _, c := range candidates {
		if c.Kind != graph.KindFunction && c.Kind != graph.KindMethod || c.RepoPrefix != callerRepo {
			continue
		}
		if packageReachable == nil {
			stats.Unresolved++
			return
		}
		if packageReachable(c) && cr.bareGoNameMeans(e, funcName, c) {
			e.To = c.ID
			stats.Resolved++
			return
		}
	}

	// 2. Cross-repo fallback: first function/method match (for a bare Go name
	// only what it can mean) that clears BOTH evidence gates —
	//   (a) import-reachability: the caller's file must actually import
	//       the candidate's repo. Without this, a bare name like `len`
	//       or `String` resolves to whichever repo sorts first.
	//   (b) workspace boundary: same-workspace cross-repo is allowed;
	//       cross-workspace requires a declared cross_workspace_deps
	//       entry covering the workspace pair.
	for _, c := range candidates {
		if c.Kind != graph.KindFunction && c.Kind != graph.KindMethod || !cr.bareGoNameMeans(e, funcName, c) {
			continue
		}
		if packageReachable != nil && !packageReachable(c) {
			continue
		}
		if !reachable(c.RepoPrefix) {
			continue
		}
		if !cr.crossWorkspaceEligible(callerWS, candidateWorkspaceID(c), "") {
			continue
		}
		e.To = c.ID
		stats.Resolved++
		if isCrossRepoHop(callerRepo, c.RepoPrefix) {
			e.CrossRepo = true
			stats.CrossRepoEdges++
			stats.ByRepo[c.RepoPrefix]++
		}
		return
	}

	stats.Unresolved++
}

func (cr *CrossRepoResolver) goPackageForNode(n *graph.Node) string {
	if pkg := nodeGoPackage(n); pkg != "" {
		return pkg
	}
	if n != nil && n.FilePath != "" && n.FilePath != n.ID {
		return nodeGoPackage(cr.cachedGetNode(n.FilePath))
	}
	return ""
}

func (cr *CrossRepoResolver) goPackageForEdge(e *graph.Edge) string {
	if e == nil {
		return ""
	}
	if pkg := nodeGoPackage(cr.cachedGetNode(e.From)); pkg != "" {
		return pkg
	}
	if e.FilePath != "" && e.FilePath != e.From {
		return nodeGoPackage(cr.cachedGetNode(e.FilePath))
	}
	return ""
}

func (cr *CrossRepoResolver) bareGoNameMeans(e *graph.Edge, name string, n *graph.Node) bool {
	if n.Kind != graph.KindFunction && n.Kind != graph.KindMethod || !strings.HasSuffix(e.FilePath, ".go") || !isGoIdentifier(name) {
		return true
	}
	return bareGoNameMeansInPackage(e, name, n, cr.goPackageForEdge(e), cr.goPackageForNode(n), nil)
}

func (cr *CrossRepoResolver) resolveImport(e *graph.Edge, importPath string, stats *CrossRepoStats) {
	if target, _ := e.Meta[graph.RelativeFileLinkMeta].(string); target != "" {
		if to := relativeFileLinkTarget(cr.cachedGetNode, jsTSImportCallerFile(e), cr.callerRepoPrefix(e), target); to != "" {
			e.To = to
			stats.Resolved++
		} else {
			e.To = "external::" + target
			// CrossRepoStats groups external misses with unresolved imports.
			stats.Unresolved++
		}
		return
	}
	if isNeluaRequire(e) {
		// An unmatched module is not evidence of a foreign package.
		stats.Unresolved++
		return
	}
	callerRepo := cr.callerRepoPrefix(e)
	callerWS := cr.callerWorkspaceID(e)
	callerFile := jsTSImportCallerFile(e)
	origImportPath := importPath
	ambiguousQualName := false

	// npm-alias rewrite: see Resolver.resolveImport. Applied here too
	// so a JS/TS import of an alias key resolves cross-repo to a
	// locally-vendored real package when the per-repo pass left it
	// unresolved.
	importPath, npmAliased := rewriteNpmAliasImport(cr.npmAlias, callerFile, importPath)

	// JS/TS relative + tsconfig-path-alias / baseUrl import: resolve the
	// specifier onto the in-repo file (or exported symbol) it names, the
	// same as Resolver.resolveImport. Aliases are repo-local, so this is
	// mostly a no-op once the per-repo pass has run; kept for parity so a
	// JS/TS import edge reaching the cross-repo pass still unresolved gets
	// the same treatment (issue #136).
	if to := resolveJSTSImportTarget(cr.cachedGetNode, cr.pathAlias, callerFile, importPath); to != "" {
		e.To = to
		if picked := cr.cachedGetNode(to); picked != nil && isCrossRepoHop(callerRepo, picked.RepoPrefix) {
			e.CrossRepo = true
			stats.CrossRepoEdges++
			stats.ByRepo[picked.RepoPrefix]++
		}
		stats.Resolved++
		return
	}

	// Look at every package node with this qualified name. Exact caller repo,
	// then caller workspace, wins before cross-workspace dependency policy is
	// consulted; an eligible foreign row can no longer shadow a local worktree.
	if candidates := cr.cachedFindNodesByQualName(importPath); len(candidates) > 0 {
		picked, ambiguous := cr.pickQualNameCandidate(callerRepo, callerWS, importPath, candidates)
		if picked != nil {
			e.To = picked.ID
			if isCrossRepoHop(callerRepo, picked.RepoPrefix) {
				e.CrossRepo = true
				stats.CrossRepoEdges++
				stats.ByRepo[picked.RepoPrefix]++
			}
			stats.Resolved++
			return
		}
		ambiguousQualName = ambiguous
		// No unique policy-eligible candidate: retain directory/dependency
		// evidence fallbacks below before deciding that the import is ambiguous.
	}

	// Look for file nodes whose directory matches the import path. Two
	// inverted indexes (built once per Resolve* pass) replace what used
	// to be an O(N) scan of the entire graph per import edge.
	//
	// 1. Exact dir match — `dirIndex[importPath]` covers the case where
	//    the import literally equals a known directory.
	// 2. Last-component match — `lastDirIndex[lastPathComponent(...)]`
	//    covers the common case where an import path is just a name
	//    (e.g. "logger") and any file under .../logger/ is a candidate.
	//
	// Scoped passes build these on the first directory lookup. Full passes
	// build them before starting workers.
	// When a package-manager workspace lookup is installed every
	// same-repo candidate is collected so a same-named collision
	// across two workspace members can be resolved to the importer's
	// own workspace; otherwise the first same-repo hit short-circuits
	// the scan as before.
	collectAll := cr.workspaceMembers != nil
	// A JS/TS bare specifier names a node_modules package or a workspace
	// member — only a directory entry point is evidence. Mirrors
	// Resolver.resolveImport; see isJSTSDirEntryPoint (issue #450).
	bareJSTS := isJSTSBareSpecifier(callerFile, importPath)
	// Declared node_modules package — no in-repo directory is a candidate.
	// Mirrors Resolver.resolveImport; see declaresExternalNpmDep.
	externalNpmDep := bareJSTS && (declaresExternalNpmDep(cr.npmDep, callerFile, origImportPath) || declaresExternalNpmDep(cr.npmDep, callerFile, importPath))
	bareMod, bareSym := importPath, ""
	if bareJSTS {
		bareMod, bareSym = splitImportSpecSymbol(importPath)
	}
	var goImport *goForeignImport
	if strings.HasSuffix(e.FilePath, ".go") {
		goImport = newGoForeignImport(importPath, callerRepo, cr.goModules, cr.goModulePaths, cr.goModuleReplacements)
	}
	var sameRepo graph.FileNodeIdentity
	var sameRepoFound bool
	var sameRepoAll, crossRepoAll []graph.FileNodeIdentity
	consider := func(file graph.FileNodeIdentity) {
		if bareJSTS && !isJSTSDirEntryPoint(file.FilePath) {
			return
		}
		if file.RepoPrefix == callerRepo {
			if !sameRepoFound {
				sameRepo, sameRepoFound = file, true
			}
			if collectAll {
				sameRepoAll = append(sameRepoAll, file)
			}
			return
		}
		// Cross-repo file candidate: require a precise import-path
		// suffix match. lastDirIndex / the full-scan fallback key on the
		// last path component only, so without this gate an import of
		// `.../tree-sitter-c/bindings/go` resolves to whichever
		// `*/bindings/go` directory sorts first. Collect every match so
		// the workspace-aware pick below can prefer the importer's own
		// workspace instead of the first one encountered.
		if goImport != nil && !goImport.admits(file) {
			return
		}
		if dirMatchesImport(filePathDir(file.FilePath), bareMod) {
			crossRepoAll = append(crossRepoAll, file)
		}
	}
	stop := func() bool { return sameRepoFound && !collectAll }
	if externalNpmDep {
		// Declared node_modules package — skip the cascade outright.
	} else {
		cr.buildDirIndexes()
		for _, file := range cr.dirIndex[bareMod] {
			consider(file)
			if stop() {
				break
			}
		}
		if !sameRepoFound || collectAll {
			for _, file := range cr.lastDirIndex[lastPathComponent(bareMod)] {
				consider(file)
				if stop() {
					break
				}
			}
		}
	}

	if sameRepoFound {
		// Name-collision tie-break: prefer the same-repo file in the
		// importing file's own package-manager workspace.
		if workspaceFile, ok := cr.preferSameWorkspaceFile(callerFile, sameRepoAll); ok {
			sameRepo = workspaceFile
		}
		to := sameRepo.ID
		if bareJSTS && bareSym != "" {
			if symID := to + "::" + bareSym; cr.cachedGetNode(symID) != nil {
				to = symID
			}
		}
		e.To = to
		stats.Resolved++
		return
	}
	if goImport != nil {
		// See Resolver.resolveImport: the module path decides before the name.
		if file, ok := goImport.file(cr.dirIndex, callerWS, cr.crossWorkspaceLookup); ok {
			crossRepoAll = []graph.FileNodeIdentity{file}
		}
	}
	// Cross-repo directory match: prefer a candidate in the caller's own
	// workspace, then any the cross-workspace policy permits. Never bail
	// on the first ineligible candidate — a same-workspace instance (a
	// worktree of the imported module tracked under its own prefix) may
	// appear later in the list.
	if picked, ok := cr.pickImportCandidate(callerWS, bareMod, crossRepoAll); ok {
		to := picked.ID
		if bareJSTS && bareSym != "" {
			if symID := to + "::" + bareSym; cr.cachedGetNode(symID) != nil {
				to = symID
			}
		}
		e.To = to
		stats.Resolved++
		if isCrossRepoHop(callerRepo, picked.RepoPrefix) {
			e.CrossRepo = true
			stats.CrossRepoEdges++
			stats.ByRepo[picked.RepoPrefix]++
		}
		return
	}

	// No file node matched. Try the dep::<module> contract from the
	// caller's go.mod before giving up. The dep node lives in the
	// caller's own repo, so this is a same-repo edge.
	if depNodeID := cr.lookupDepModule(callerRepo, importPath); depNodeID != "" {
		e.To = depNodeID
		stats.Resolved++
		return
	}

	// npm-alias sub-path: a rewritten import like `@acme/shared-lib/util`
	// addresses a path inside the real package — fall back to the
	// package node itself. See Resolver.resolveImport.
	if npmAliased {
		if pkg := npmPackagePrefix(importPath); pkg != "" {
			if candidates := cr.cachedFindNodesByQualName(pkg); len(candidates) > 0 {
				node, ambiguous := cr.pickQualNameCandidate(callerRepo, callerWS, pkg, candidates)
				if node != nil {
					e.To = node.ID
					if isCrossRepoHop(callerRepo, node.RepoPrefix) {
						e.CrossRepo = true
						stats.CrossRepoEdges++
						stats.ByRepo[node.RepoPrefix]++
					}
					stats.Resolved++
					return
				}
				ambiguousQualName = ambiguousQualName || ambiguous
			}
		}
	}

	if ambiguousQualName {
		stats.Unresolved++
		return
	}

	// External/unresolvable import.
	fallbackSpec := importPath
	if npmAliased {
		if _, origSym := splitImportSpecSymbol(origImportPath); origSym != "" {
			fallbackSpec = origImportPath
		}
	}
	e.To = "external::" + fallbackSpec
	stats.Unresolved++
}

// typeNear is Resolver.typeNear over all repositories. The one of from goes before
// the others.
func (cr *CrossRepoResolver) typeNear(name string, from *graph.Node) *graph.Node {
	named := cr.cachedFindNodesByName(name)
	own := slices.DeleteFunc(slices.Clone(named), func(n *graph.Node) bool { return n.RepoPrefix != from.RepoPrefix })
	if n := nearestType(own, from.FilePath, filePathDir); n != nil {
		return n
	}
	return nearestType(named, from.FilePath, filePathDir)
}

func (cr *CrossRepoResolver) resolveMethodCall(e *graph.Edge, methodName string, stats *CrossRepoStats) {
	if pythonBuiltinReceiverCall(e) || goStdlibReceiver(e) {
		stats.Unresolved++
		return
	}
	candidates := cppTakingArgs(scopePositionalArgHints(e.Meta), cr.scopedCandidates(e, methodName))
	if len(candidates) == 0 {
		stats.Unresolved++
		return
	}

	callerRepo := cr.callerRepoPrefix(e)
	if named, ok := kotlinImportedCandidates(e, candidates); ok {
		// The main resolver has decided about the caller's own repository. It
		// leaves a call open that may mean a member of the caller's class.
		if len(named) == 0 || slices.ContainsFunc(named, func(c *graph.Node) bool { return c.RepoPrefix == callerRepo }) ||
			kotlinCallerHasMember(cr.graph, cr.cachedGetNode(e.From), candidates, cr.typeNear) {
			stats.Unresolved++
			return
		}
		candidates = named
	}
	if caller := cr.cachedGetNode(e.From); caller != nil && caller.Language == "cpp" &&
		slices.ContainsFunc(candidates, func(c *graph.Node) bool { return c.Kind == graph.KindMethod && c.RepoPrefix == callerRepo }) {
		// The main resolver has left the call open: see resolveCppMemberCall.
		stats.Unresolved++
		return
	}
	callerWS := cr.callerWorkspaceID(e)
	receiverType := edgeReceiverType(e)
	reachable := cr.reachabilityChecker(e)

	// If we have a type hint, try exact type match first. Both exact-type
	// tiers stamp OriginASTResolved like the main resolver's Passes 1/2 —
	// unstamped, their receiver-typed evidence would be indistinguishable
	// from the name-tier binds semantic enrichment is allowed to reclaim.
	if receiverType != "" {
		// If a Go call remembers a method, the guard may have refused that of another
		// type of the name (remembersAnotherMethod). It is not one for this step then.
		candidates := candidates
		if len(graph.FormerTargets(e)) > 0 {
			if allowed := cr.guardedGoPackageChecker(e); allowed != nil {
				candidates = slices.DeleteFunc(slices.Clone(candidates), func(c *graph.Node) bool { return !allowed(c) })
			}
		}
		// Exact type in the caller's own repository, else in another one that its
		// file reaches by import and workspace.
		var own, other []*graph.Node
		for _, c := range candidates {
			switch {
			case c.Kind != graph.KindMethod || nodeReceiverType(c) != receiverType:
			case c.RepoPrefix == callerRepo:
				own = append(own, c)
			case reachable(c.RepoPrefix) && cr.crossWorkspaceEligible(callerWS, candidateWorkspaceID(c), ""):
				other = append(other, c)
			}
		}
		named, confidence := own, 0.95
		if len(own) == 0 {
			named, confidence = other, 0.85
		}
		if len(named) > 0 {
			target := cr.methodOfVisibleType(e, named)
			if target == nil {
				stats.Unresolved++
				return
			}
			e.To = target.ID
			e.Confidence = confidence
			e.Origin = graph.OriginASTResolved
			stats.Resolved++
			if isCrossRepoHop(callerRepo, target.RepoPrefix) {
				e.CrossRepo = true
				stats.CrossRepoEdges++
				stats.ByRepo[target.RepoPrefix]++
			}
			return
		}
	}

	// Fallback: name-only matching in another repository (methods first, then
	// functions for pkg.Func() calls).
	//
	// Each step ends at a declaration of its kind in the caller's own
	// repository. The main resolver owns every match inside a repository and
	// left this call unresolved as a verdict: several methods share the name,
	// or the only one is out of the caller's reach. Binding one of them here
	// would be a guess the main resolver refused, and going on to another
	// repository would be a worse one. Only where the main resolver has no
	// verdict to give is the one declaration of a name bound here (see
	// onlyOwnDeclaration).
	//
	// C# member calls never take it: the main resolver owns C# member
	// semantics (instance-member precedence, receiver shape, using
	// visibility) and leaves a call unresolved as a VERDICT — ambiguity
	// or provable inapplicability. A name-only bind here would resurrect
	// exactly the misbinds those gates refuse (an extension from an
	// invisible namespace, a shape-conflicted overload) with no
	// confidence and no origin. The exact-receiver tiers above remain
	// available to C#.
	//
	// A Lua call through a required module stays in its repository, as a require
	// does. If the module is a library, resolveLuaModuleCall left the call open.
	// One of the repository can pass on the function of another file, so there the
	// one declaration of the name is bound: a method or, if the repository has none
	// of the name, a function. Methods that compete leave the call open.
	if cr.csharpVerdictCaller(e) {
		stats.Unresolved++
		return
	}
	if spec, _ := e.Meta[graph.LuaModuleMeta].(string); spec != "" {
		if cr.luaModuleMayBeOwn(e, spec) {
			kind, repo := graph.KindFunction, cr.callerRepoPrefix(e)
			if slices.ContainsFunc(candidates, func(c *graph.Node) bool {
				return c.Kind == graph.KindMethod && c.RepoPrefix == repo
			}) {
				kind = graph.KindMethod
			}
			if only := cr.onlyOwnDeclaration(e, candidates, true, kind); only != "" {
				e.To = only
				stats.Resolved++
				return
			}
		}
		stats.Unresolved++
		return
	}
	if only := cr.onlyOwnDeclaration(e, candidates, true, graph.KindMethod); only != "" {
		e.To = only
		stats.Resolved++
		return
	}
	for _, c := range candidates {
		if c.Kind == graph.KindMethod && c.RepoPrefix == callerRepo {
			stats.Unresolved++
			return
		}
	}
	if only, several := cr.onlyReachableDeclaration(e, candidates, graph.KindMethod, callerWS, reachable); only != nil {
		cr.bindByName(e, only, callerRepo, stats)
		return
	} else if several {
		stats.Unresolved++
		return
	}
	// A Python attribute call on an object never lands on a free function
	// (see pythonObjectReceiverCall); only a module-qualified call may. Nor does a
	// Rust call that a save has parked and that led to a method (rustCallOnValue).
	if pythonObjectReceiverCall(e) || rustCallOnValue(e) {
		stats.Unresolved++
		return
	}
	if only := cr.onlyOwnDeclaration(e, candidates, true, graph.KindFunction); only != "" {
		e.To = only
		stats.Resolved++
		return
	}
	for _, c := range candidates {
		if c.Kind == graph.KindFunction && c.RepoPrefix == callerRepo {
			stats.Unresolved++
			return
		}
	}
	if only, _ := cr.onlyReachableDeclaration(e, candidates, graph.KindFunction, callerWS, reachable); only != nil {
		cr.bindByName(e, only, callerRepo, stats)
		return
	}

	stats.Unresolved++
}

// bindByName links a call to a declaration that only its name points to.
func (cr *CrossRepoResolver) bindByName(e *graph.Edge, target *graph.Node, callerRepo string, stats *CrossRepoStats) {
	e.To = target.ID
	stats.Resolved++
	if isCrossRepoHop(callerRepo, target.RepoPrefix) {
		e.CrossRepo = true
		stats.CrossRepoEdges++
		stats.ByRepo[target.RepoPrefix]++
	}
}

// onlyReachableDeclaration returns the one declaration of the kind among the
// candidates that pass the reachability and workspace gates. If there are several,
// in one repository or in more, the name does not tell which of them the call means:
// then the result is nil and several is true. Overloads are one declaration (see
// onlyDeclaration).
//
// Of several methods in one repository, a call gets the only one in a folder that
// its file imports from. A field access gets none: what it names is a field.
func (cr *CrossRepoResolver) onlyReachableDeclaration(e *graph.Edge, candidates []*graph.Node, kind graph.NodeKind, callerWS string, reachable func(string) bool) (only *graph.Node, several bool) {
	excluded := func(c *graph.Node) bool {
		return c.Kind != kind || !reachable(c.RepoPrefix) ||
			!cr.crossWorkspaceEligible(callerWS, candidateWorkspaceID(c), "")
	}
	var first *graph.Node
	for _, c := range candidates {
		if excluded(c) {
			continue
		}
		if first == nil {
			first = c
		} else if c.RepoPrefix != first.RepoPrefix {
			return nil, true
		}
	}
	if first == nil {
		return nil, false
	}
	only, _ = onlyDeclaration(candidates, func(c *graph.Node) bool {
		// A standard library function the other repository calls is a node of
		// that repository, but b.WriteString() is not its io.WriteString.
		return excluded(c) || kind == graph.KindFunction && graph.IsStdlibStub(c.ID)
	})
	if only == nil && kind == graph.KindMethod && (e.Kind == graph.EdgeCalls || e.Kind == graph.EdgeArgOf) {
		imported := cr.importedDirsByFile[cr.callerFileID(e)]
		only, _ = onlyDeclaration(candidates, func(c *graph.Node) bool {
			_, in := imported[filePathDir(c.FilePath)]
			return !in || excluded(c)
		})
	}
	return only, only == nil
}

// hotCacheNameSpace keeps cross-repo global name buckets from colliding with
// the master resolver's repository/language-scoped keys in a shared cache.
const hotCacheNameSpace = "xrepo"

// hotCachedNodesByIDs answers as many IDs as possible from the pass-scoped
// hot cache and fetches only the misses. Result shape matches
// graph.GetNodesByIDs: positives only.
func (cr *CrossRepoResolver) hotCachedNodesByIDs(ids []string) map[string]*graph.Node {
	if cr.hotCache == nil {
		return cr.graph.GetNodesByIDs(ids)
	}
	out := make(map[string]*graph.Node, len(ids))
	missing := make([]string, 0, len(ids))
	for _, id := range ids {
		if n, ok := cr.hotCache.getNode(id); ok {
			out[id] = n
		} else {
			missing = append(missing, id)
		}
	}
	if len(missing) > 0 {
		for id, n := range cr.graph.GetNodesByIDs(missing) {
			if n == nil {
				continue
			}
			out[id] = n
			cr.hotCache.putNode(n)
		}
	}
	return out
}

// crossRepoNonCandidateKinds are node kinds no cross-repository lookup by name
// can choose: every consumer of the pass's name buckets keeps only functions,
// methods, types, interfaces, variables and constants. Parameters, locals,
// fields and import nodes carry the commonest names in a codebase (err, ok,
// ctx, import aliases) and were nearly all of the rows an edit's warm-up read.
var crossRepoNonCandidateKinds = []graph.NodeKind{graph.KindLocal, graph.KindParam, graph.KindField, graph.KindImport}

func (cr *CrossRepoResolver) findCandidateNodesByNames(names []string) map[string][]*graph.Node {
	if cr.nameLookupKeepsAllKinds {
		return cr.graph.FindNodesByNames(names)
	}
	return graph.FindNodesByNamesExcludingKinds(cr.graph, names, crossRepoNonCandidateKinds)
}

// hotCachedNodesByNames answers global name buckets from the pass-scoped hot
// cache, including cached negatives — no nodes are created while the pass
// holds its mutex, and an interleaving writer flushes the cache at the chunk
// yield. Only cache misses reach the store.
func (cr *CrossRepoResolver) hotCachedNodesByNames(names []string) map[string][]*graph.Node {
	if cr.hotCache == nil {
		return cr.findCandidateNodesByNames(names)
	}
	out := make(map[string][]*graph.Node, len(names))
	missing := make([]string, 0, len(names))
	for _, name := range names {
		if hits, ok := cr.hotCache.getNames(hotNameKey("", hotCacheNameSpace, name)); ok {
			if hits != nil {
				out[name] = hits
			}
		} else {
			missing = append(missing, name)
		}
	}
	if len(missing) > 0 {
		fetched := cr.findCandidateNodesByNames(missing)
		for _, name := range missing {
			hits := fetched[name]
			if hits != nil {
				out[name] = hits
			}
			cr.hotCache.putNames(hotNameKey("", hotCacheNameSpace, name), hits)
		}
	}
	return out
}
