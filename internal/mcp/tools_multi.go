package mcp

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"github.com/mark3labs/mcp-go/mcp"
	"go.uber.org/zap"

	"github.com/zzet/gortex/internal/agents"
	"github.com/zzet/gortex/internal/config"
	"github.com/zzet/gortex/internal/indexer"
	"github.com/zzet/gortex/internal/pathkey"
	"github.com/zzet/gortex/internal/viewmetrics"
)

// trackAcceptedHeadroom is how long before the MCP request deadline the
// track handler stops waiting for the first index and answers `accepted`.
// Without the headroom the daemon aborts the request first and the caller
// sees a bare timeout instead of a usable answer.
const trackAcceptedHeadroom = 5 * time.Second

// registerMultiRepoTools registers MCP tools for multi-repo management:
// track_repository, untrack_repository, set_active_project, get_active_project.
func (s *Server) registerMultiRepoTools() {
	s.addTool(
		mcp.NewTool("track_repository",
			mcp.WithDescription("Add a repository to the tracked workspace at runtime. Indexes immediately and persists to config."),
			mcp.WithString("path", mcp.Required(), mcp.Description("Absolute path to repository. From an agent session it must be a git repository root outside home's hidden directories and system trees.")),
			mcp.WithString("name", mcp.Description("Optional repo prefix override")),
			mcp.WithBoolean("as_worktree", mcp.Description("Track a linked git worktree as an independent instance (derived `<base>@<workspace>` prefix, from the workspace its .gortex.yaml declares or else its branch). Required when its repo is already tracked or configured: such a worktree is served automatically over that checkout, so the track is refused without this.")),
			mcp.WithBoolean("force", mcp.Description("Track even when the path is the home directory, a non-repository ancestor of it, or a filesystem root (refused by default to avoid an unbounded crawl); records allow_broad_root on the entry. Operator channel only — refused for agent sessions, since the tracked-root set is the file-access boundary.")),
		),
		s.handleTrackRepository,
	)

	s.addTool(
		mcp.NewTool("untrack_repository",
			mcp.WithDescription("Remove a repository from the tracked workspace at runtime. Evicts nodes/edges and persists to config. "+
				"A checkout the family can still serve from another corpus is demoted into the automatic lane and the call runs "+
				"outright; a plan that removes rows — a primary corpus with its closure, or a checkout with nowhere to be demoted "+
				"to — is previewed instead and needs confirm:true."),
			mcp.WithString("path", mcp.Required(), mcp.Description("Path or repo prefix to remove")),
			mcp.WithBoolean("confirm", mcp.Description("Run a plan that removes rows. Without it such a plan is only previewed.")),
		),
		s.handleUntrackRepository,
	)

	s.addTool(
		mcp.NewTool("set_active_project",
			mcp.WithDescription("Switch the active project scope. Persists to config and re-scopes all subsequent queries."),
			mcp.WithString("project", mcp.Required(), mcp.Description("Project name to activate")),
		),
		s.handleSetActiveProject,
	)

	s.addTool(
		mcp.NewTool("get_active_project",
			mcp.WithDescription("Return the current active project name and its list of member repositories."),
			mcp.WithString("format", mcp.Description("Output format: json (default), gcx (GCX1 compact wire format), or toon")),
			mcp.WithNumber("max_bytes", mcp.Description("Cap the marshaled response at this many bytes; truncation metadata rides on the response.")),
		),
		s.handleGetActiveProject,
	)

	s.addTool(
		mcp.NewTool("query_project",
			mcp.WithDescription("Search symbols in another project or repository without switching the "+
				"active project. A read-only, one-shot cross-project lookup: it resolves the named "+
				"project (or a bare tracked-repo prefix), searches it, and returns — the active project "+
				"and the session scope are left unchanged. Use this instead of set_active_project for a "+
				"quick look into another project."),
			mcp.WithString("project", mcp.Required(),
				mcp.Description("Project name, per-repo project tag, or tracked-repo prefix to search")),
			mcp.WithString("query", mcp.Required(), mcp.Description("Symbol search query")),
			mcp.WithNumber("limit", mcp.Description("Max results (default: 20)")),
		),
		s.handleQueryProject,
	)
}

// handleTrackRepository validates the path, indexes the repo, and persists to GlobalConfig.
func (s *Server) handleTrackRepository(ctx context.Context, req mcp.CallToolRequest) (*mcp.CallToolResult, error) {
	path, err := req.RequireString("path")
	if err != nil {
		return mcp.NewToolResultError("path is required"), nil
	}

	if s.multiIndexer == nil {
		return mcp.NewToolResultError("multi-repo indexing is not enabled"), nil
	}

	entry := config.RepoEntry{Path: path}
	if name, ok := req.GetArguments()["name"].(string); ok && name != "" {
		entry.Name = name
	}
	if asWT, ok := req.GetArguments()["as_worktree"].(bool); ok {
		entry.AsWorktree = asWT
	}
	if force, ok := req.GetArguments()["force"].(bool); ok && force {
		// force skips unsafeRootBlocked, the guard that refuses `/`, a
		// Windows drive root, $HOME and its ancestors. That guard is not
		// only a crawl bound: the tracked-root set IS the confinement boundary for
		// every file-path tool (guardRepoRoots), so tracking `/` would
		// widen read and write access to the whole filesystem — and the
		// change persists to the global config. An agent session must not
		// be able to do that to itself; the operator CLI still can.
		if s.confineCallerPaths(ctx) {
			return mcp.NewToolResultError(
				"force is not available to an agent session: it would track a root such as /, " +
					"your home directory or one of its ancestors, widening file access for every tool and persisting that to " +
					"your global config. Track the specific repository you need instead."), nil
		}
		entry.Force = true
	}

	// A fresh repo's first index routinely outruns the MCP request deadline,
	// and registration only lands *after* TrackRepoCtx returns — so the
	// cancelled index left the repo untracked and a retry just repeated the
	// cycle (#326). Run the index on a context detached from the request and
	// answer `accepted` before the deadline, so the work continues
	// server-side the way boot indexing does.
	absPath, err := filepath.Abs(path)
	if err != nil {
		return mcp.NewToolResultError(fmt.Sprintf("invalid path: %s", path)), nil
	}
	absPath = pathkey.NormalizeVolume(absPath) // lexical only; no serving-path EvalSymlinks
	confined := s.confineCallerPaths(ctx)
	// The agent-root policy judges the path the caller asked for before
	// anything reads it: a refused path never has its worktrees listed.
	if confined {
		if refusal := s.agentTrackRootRefusal(ctx, absPath); refusal != "" {
			return mcp.NewToolResultError(refusal), nil
		}
	}
	// A bare repository's directory is nobody's working copy: track the
	// worktree on its HEAD branch instead, as `gortex track` does (#1746).
	// Ordinary directories cost a stat and a small config read; git runs
	// only for a bare root. The worktree it maps to is judged again.
	if bare, bareErr := indexer.ResolveBareRootWorktree(ctx, absPath); bareErr != nil {
		return mcp.NewToolResultError(bareErr.Error()), nil
	} else if bare != nil {
		path = bare.Worktree
		absPath = pathkey.NormalizeVolume(bare.Worktree)
		entry.Path = absPath
		if confined {
			if refusal := s.agentTrackRootRefusal(ctx, absPath); refusal != "" {
				return mcp.NewToolResultError(refusal), nil
			}
		}
	}
	// A linked worktree of a family that is already tracked or configured is
	// served automatically over that family. Refuse to build it a separate
	// graph unless as_worktree asks for one, the same rule `gortex track`
	// applies, for agent sessions and the operator channel alike (#935). A
	// worktree that is itself tracked or configured is not refused, so a
	// re-track still reads its current state.
	if !entry.AsWorktree {
		if refusal := s.linkedWorktreeTrackRefusal(ctx, absPath); refusal != "" {
			return mcp.NewToolResultError(refusal), nil
		}
	}
	key := trackRequestKey(absPath, entry)
	if result, err, found := s.storedTrackOutcome(ctx, req, path, entry, key); found {
		return result, err
	}
	if s.lifecycle == nil {
		return mcp.NewToolResultError("checkout lifecycle is not wired"), nil
	}
	// Cancellation stops advisory preflight, but does not cancel the detached
	// registration contract (#326). That producer performs authoritative
	// admission even when this request already spent its deadline.
	canonical, preflightErr := s.lifecycle.PreflightTrackRoot(ctx, entry)
	if canonical != "" {
		key = trackRequestKey(pathkey.NormalizeVolume(canonical), entry)
		if result, err, found := s.storedTrackOutcome(ctx, req, path, entry, key); found {
			return result, err
		}
	}
	canceledPreflight := ctx.Err() != nil && errors.Is(preflightErr, ctx.Err())
	if preflightErr != nil && !canceledPreflight {
		return s.trackRepositoryOutcome(ctx, req, path, entry, repositoryTrackOutcome{err: preflightErr}, false)
	}
	if answer, loading := s.configuredRepoStillLoading(ctx, req, path); loading {
		return answer, nil
	}
	s.expireTrackOutcomes(time.Now())
	job := &repositoryTrackJob{done: make(chan struct{})}
	if _, busy := s.trackInFlight.LoadOrStore(key, job); busy {
		return s.trackRepositoryAccepted(ctx, req, path)
	}
	// Remember the lexical spelling too: the next retry can read its result
	// before touching the filesystem. Canonical aliases share producer admission.
	s.trackInFlight.Store(trackRequestKey(absPath, entry), job)

	// The index below outlives this request by design, so it must not outlive
	// the payload the request was reading: join the view's lease before the
	// goroutine starts and release it when the goroutine actually exits,
	// cancellation tail included. Nil when this request read the base corpus,
	// which is the common case for a track call — nothing to pin.
	pin := handoffRequestView(ctx, viewmetrics.HandoffRepositoryIndex)
	go func() {
		defer pin.release()
		// WithoutCancel keeps the request's values (progress token, session)
		// while dropping its cancellation, so the daemon's request lifetime
		// can no longer kill a half-written first index.
		//
		// Registration also persists the config, attaches the watcher and
		// invalidates every session's cached workspace binding — the last of
		// which is what stops the session that ran `track` to repair its own
		// uncovered cwd from staying blind to the repo it just added. It
		// happens inside the goroutine because the caller may already have
		// answered `accepted` and returned.
		res, trackErr := s.lifecycle.Register(
			s.progressCtx(context.WithoutCancel(ctx), req), entry, indexer.TrackSourceMCP)
		if trackErr == nil && res.CatalogErr != nil {
			s.logger.Warn("track: recording the checkout identity failed",
				zap.String("path", path), zap.Error(res.CatalogErr))
		}
		job.outcome = snapshotTrackOutcome(res, trackErr)
		prefix, collisionOwner := res.Prefix, ""
		var collision *indexer.PrefixCollisionError
		if errors.As(trackErr, &collision) {
			prefix, collisionOwner = collision.Prefix, collision.ExistingPath
		}
		job.witness = s.multiIndexer.CaptureTrackOutcome(prefix, collisionOwner)
		job.completed = time.Now()
		pin.release() // done publishes a physically joined handoff tail
		close(job.done)
	}()

	// A nil channel blocks forever, so a request with no deadline (CLI, tests)
	// keeps today's fully synchronous contract.
	var answerBy <-chan time.Time
	if deadline, ok := ctx.Deadline(); ok {
		wait := max(time.Until(deadline)-trackAcceptedHeadroom, 0)
		timer := time.NewTimer(wait)
		defer timer.Stop()
		answerBy = timer.C
	}

	select {
	case <-job.done:
		job.outcomeReported.Store(true)
		return s.trackRepositoryOutcome(ctx, req, path, entry, job.outcome, false)
	case <-answerBy:
		return s.respondJSONOrTOON(ctx, req, map[string]any{
			"status": "accepted",
			"path":   path,
			"detail": "initial index is still running server-side and is no longer bound to this request; call track again to read the tracked result",
		})
	}
}

// linkedWorktreeTrackRefusal returns why absPath must not be tracked as a
// separate graph, or "" when it may be: absPath is a linked worktree whose
// family is represented by a tracked or configured root, and absPath is not
// itself one of those roots. The refusal names as_worktree and, when the view
// can be explained, its current state.
func (s *Server) linkedWorktreeTrackRefusal(ctx context.Context, absPath string) string {
	target := pathkey.CanonicalExistingRoot(absPath)
	if !indexer.ResolveWorktree(target).IsWorktree {
		return ""
	}
	roots := agents.FamilyRepoRoots(s.trackedRepoRoots(), s.multiIndexer.ConfiguredRepoRoots())
	family := agents.LinkedWorktreeFamily(target, roots)
	if family == "" {
		return ""
	}
	refusal := agents.LinkedWorktreeTrackRefusal(target, family, "as_worktree: true")
	if s.lifecycle != nil {
		if view, err := s.lifecycle.ExplainView(ctx, target); err == nil {
			route := "none"
			if view.Route != nil {
				route = view.Route.State
			}
			refusal += "\n" + agents.ExplainViewSummary(view.CheckoutState, view.EffectiveMode, route, view.Reason)
		}
	}
	return refusal
}

// agentTrackRootRefusal is the extra root policy for an agent session's track
// call, or "" when absPath may be tracked. Tracking widens the file-path
// confinement boundary of every tool and persists to the global config, so an
// agent session may add only a real git work-tree root
// (indexer.IsGitWorkTreeRoot — a stray .git marker does not count) that is:
//
//   - never the filesystem or a drive root or the home directory itself,
//     whatever the spelling (no exemption, no force);
//   - not an ancestor of home, even one that is itself a repository;
//   - not inside a hidden directory under home (~/.config, ~/.ssh, ...) or a
//     system or tool tree (/etc, /usr/bin, Homebrew, %ProgramFiles%, ...) —
//     see indexer.AgentProtectedTreeReason for the ordering that keeps
//     /root/<project>, /var/home/<u>/..., /var/www and /opt/<app> trackable.
//
// Two exemptions lift the last two rules. The work tree containing the
// session's own working directory is allowed: the harness chose that
// directory, not the model, so an agent started inside ~/.config/nvim or in a
// devcontainer workspace that contains $HOME can track it. And re-tracking a
// root that is already registered or configured is allowed, since it adds
// nothing to the boundary; it is how a session repairs a configured
// repository whose load failed.
//
// An agent session can still track any other git repository the daemon's
// user can read; cross-repository work is a supported flow. A path that does
// not name an existing directory is left to the ordinary track flow, which
// reports it precisely.
func (s *Server) agentTrackRootRefusal(ctx context.Context, absPath string) string {
	if info, err := os.Stat(absPath); err != nil || !info.IsDir() {
		return ""
	}
	const agentCannot = ". An agent session cannot track it; track the specific repository you need instead."
	if reason := indexer.HomeOrFilesystemRootReason(absPath); reason != "" {
		return reason + agentCannot
	}
	if isOwnWorkTreeRoot(ctx, absPath) {
		return ""
	}
	if reason := indexer.AgentUnsafeRootReason(absPath); reason != "" {
		return reason + agentCannot
	}
	if s.isKnownTrackRoot(absPath) {
		return ""
	}
	operatorHint := fmt.Sprintf("Ask the operator to run `gortex track %s` from a terminal if this directory should be indexed.", absPath)
	if reason := indexer.AgentProtectedTreeReason(absPath); reason != "" {
		return reason + ". " + operatorHint
	}
	if !indexer.IsGitWorkTreeRoot(absPath) {
		return fmt.Sprintf("refusing to track %s from an agent session: it is not a git repository root "+
			"(no .git directory or worktree file pointing at a git dir). Tracking widens file access for "+
			"every tool, so an agent session may track only a repository's root directory. Track that "+
			"root instead. %s", absPath, operatorHint)
	}
	return ""
}

// isOwnWorkTreeRoot reports whether absPath is the git work-tree root that
// contains the session's own working directory: the nearest ancestor of the
// session cwd (inclusive) that is a real work-tree root, compared by
// filesystem identity.
func isOwnWorkTreeRoot(ctx context.Context, absPath string) bool {
	cwd := SessionCWDFromContext(ctx)
	if cwd == "" {
		return false
	}
	target, err := os.Stat(absPath)
	if err != nil {
		return false
	}
	for cur := filepath.Clean(cwd); ; {
		if indexer.IsGitWorkTreeRoot(cur) {
			info, err := os.Stat(cur)
			return err == nil && os.SameFile(info, target)
		}
		parent := filepath.Dir(cur)
		if parent == cur {
			return false
		}
		cur = parent
	}
}

// isKnownTrackRoot reports whether absPath is exactly — not merely inside —
// a root that is already registered or configured. It stats the filesystem,
// so it belongs on the track path only.
func (s *Server) isKnownTrackRoot(absPath string) bool {
	if s.multiIndexer == nil {
		return false
	}
	if _, ok := s.multiIndexer.RepoLoadFor(absPath); ok {
		return true
	}
	roots := s.multiIndexer.ConfiguredRepoRoots()
	for _, meta := range s.multiIndexer.AllMetadata() {
		if meta != nil && meta.RootPath != "" {
			roots = append(roots, meta.RootPath)
		}
	}
	canonical := pathkey.CanonicalExistingRoot(absPath)
	for _, root := range roots {
		if pathkey.SamePathIdentity(root, absPath) ||
			pathkey.SamePathIdentity(pathkey.CanonicalExistingRoot(root), canonical) {
			return true
		}
	}
	return false
}

// handleUntrackRepository removes a repo from the workspace and persists to GlobalConfig.
func (s *Server) handleUntrackRepository(ctx context.Context, req mcp.CallToolRequest) (*mcp.CallToolResult, error) {
	path, err := req.RequireString("path")
	if err != nil {
		return mcp.NewToolResultError("path is required"), nil
	}

	if s.multiIndexer == nil {
		return mcp.NewToolResultError("multi-repo indexing is not enabled"), nil
	}
	if s.lifecycle == nil {
		return mcp.NewToolResultError("checkout lifecycle is not wired"), nil
	}

	// What an untrack of this path does is a property of the catalog, so it is
	// read before anything is torn down. The lifecycle uses the fail-closed
	// destructive resolver; an unknown token is guidance, never a path relative
	// to the daemon's working directory. A plan that removes rows is shown and
	// not run; a plan that keeps the checkout is the ordinary untrack.
	preview, err := s.lifecycle.PreviewUntrack(ctx, path)
	if errors.Is(err, indexer.ErrCheckoutNotTracked) {
		return repoNotTrackedGuidance(path), nil
	}
	if err != nil {
		return untrackFailure(path, err), nil
	}
	if destructiveUntrackPlan(preview.Plan) && !req.GetBool("confirm", false) {
		return s.respondJSONOrTOON(ctx, req, untrackPreviewPayload("untrack", preview,
			"nothing was written; call untrack_repository again with confirm:true to run this plan"))
	}

	// The lifecycle revokes the tracking intents, runs the plan's saga and
	// drives every side effect from it: watcher detach, graph eviction,
	// config persist, session invalidation, analysis rerun.
	result, err := s.lifecycle.ApplyConfirmedUntrack(ctx, preview)
	if err != nil {
		return untrackFailure(path, err), nil
	}
	status := "untracked"
	switch {
	case result.Plan == indexer.UntrackPlanAlreadyAutomatic:
		status = "already_automatic"
	case result.Demoted:
		status = "demoted"
	}
	return s.respondJSONOrTOON(ctx, req, untrackResultPayload(status, result))
}

// handleSetActiveProject validates the project name, updates the active project,
// persists to GlobalConfig, and re-scopes queries.
func (s *Server) handleSetActiveProject(ctx context.Context, req mcp.CallToolRequest) (*mcp.CallToolResult, error) {
	project, err := req.RequireString("project")
	if err != nil {
		return mcp.NewToolResultError("project is required"), nil
	}

	if s.configManager == nil {
		return mcp.NewToolResultError("configuration manager is not available"), nil
	}

	gc := s.configManager.Global()

	// Validate project exists.
	repos, resolveErr := gc.ResolveRepos(project)
	if resolveErr != nil {
		// Build list of available projects for the error message.
		available := gc.ProjectNames()
		return mcp.NewToolResultError(fmt.Sprintf(
			"project not found: %s (available: %s)", project, strings.Join(available, ", "),
		)), nil
	}

	// Update active project in config and on server.
	gc.SetActiveProject(project)
	s.activeProject = project

	// Persist to disk.
	if saveErr := gc.Save(); saveErr != nil {
		s.logger.Warn("failed to persist active project change",
			zap.String("project", project), zap.Error(saveErr))
	}

	return s.respondJSONOrTOON(ctx, req, map[string]any{
		"status":  "active",
		"project": project,
		"repos":   buildRepoList(repos),
	})
}

// handleGetActiveProject returns the current active project name and its repo list.
func (s *Server) handleGetActiveProject(ctx context.Context, req mcp.CallToolRequest) (*mcp.CallToolResult, error) {
	return s.respondJSONOrTOON(ctx, req, s.buildActiveProjectPayload(ctx))
}

// buildActiveProjectPayload returns the same data the `get_active_project`
// tool emits. Shared with the `gortex://active-project` resource.
//
// For a workspace-bound session it reports the session's own resolved
// scope — the boundary the query tools actually enforce — rather than
// the process-global config default, which would mask whether scoping
// is in effect.
func (s *Server) buildActiveProjectPayload(ctx context.Context) map[string]any {
	if sessWS, sessProj, bound := s.sessionScope(ctx); bound {
		return map[string]any{
			"workspace": sessWS,
			"project":   sessProj,
			"bound":     true,
			"repos":     s.sessionWorkspaceRepos(ctx),
		}
	}

	if s.configManager == nil {
		return map[string]any{
			"project": "",
			"repos":   []any{},
		}
	}

	gc := s.configManager.Global()
	project := s.activeProject
	if project == "" {
		project = gc.ActiveProjectName()
	}

	result := map[string]any{
		"project": project,
	}

	if project == "" {
		result["repos"] = buildRepoList(gc.ReposSnapshot())
		return result
	}

	repos, resolveErr := gc.ResolveRepos(project)
	if resolveErr != nil {
		// Common after the workspace bind drops to "unbound"
		// while a stale active_project still points at a project
		// the workspace no longer discovers. Fall back to the
		// workspace-level repo list and record the drift in `note`.
		result["project"] = ""
		result["repos"] = buildRepoList(gc.ReposSnapshot())
		result["note"] = fmt.Sprintf("active_project %q not found in current workspace; returning top-level repos", project)
		return result
	}

	result["repos"] = buildRepoList(repos)
	return result
}

// resolveRepoPrefix resolves a path-or-prefix string to a repo prefix by
// consulting only the in-memory MultiIndexer state. Use
// resolveRepoPrefixOrReconcile when drift between persisted config and
// in-memory state could produce a false miss.
func (s *Server) resolveRepoPrefix(pathOrPrefix string) string {
	if s.multiIndexer == nil || pathOrPrefix == "" {
		return ""
	}

	// Check if it is a known prefix directly.
	if meta := s.multiIndexer.GetMetadata(pathOrPrefix); meta != nil {
		return pathOrPrefix
	}

	// Files and working directories inside a tracked repository are valid
	// selectors too. RepoForFile owns the longest-root and canonical-alias
	// rules shared with every request path; duplicating them here previously
	// made administrative selectors disagree with graph routing.
	absInput, err := filepath.Abs(pathOrPrefix)
	if err != nil {
		return ""
	}
	return s.multiIndexer.RepoForFile(absInput)
}

func (s *Server) resolveRepoPrefixForRequest(ctx context.Context, pathOrPrefix string) string {
	if s.multiIndexer == nil || pathOrPrefix == "" {
		return ""
	}
	if s.multiIndexer.GetMetadata(pathOrPrefix) != nil {
		return pathOrPrefix
	}
	if view := requestViewPathRoot(ctx); view.repoPrefix != "" && !requestReadsCommittedTree(ctx) && s.selectorMatchesViewRoot(ctx, view, pathOrPrefix, true) {
		return view.repoPrefix
	}
	return s.resolveRepoPrefix(pathOrPrefix)
}

// diffJoinPrefix resolves the graph repo prefix used to join repo-relative
// diff / forge file paths to indexed nodes: multi-repo daemons key file
// paths as "<prefix>/<rel>" while git and forge APIs emit repo-relative
// paths. repoRoot is the already-resolved working-tree root. Returns "" in
// single-repo / unprefixed mode, where the raw lookup already matches.
func (s *Server) diffJoinPrefix(repoRoot string) string {
	if repoRoot == "" {
		return ""
	}
	if p := s.resolveRepoPrefix(repoRoot); p != "" {
		return p
	}
	if s.indexer != nil && s.indexer.RootPath() == repoRoot {
		return s.indexer.RepoPrefix()
	}
	return ""
}

// diffRepoScope resolves the working-tree root and graph repo prefix a
// diff-driven handler operates on. An explicit selector (a repo prefix or a
// filesystem path — the CLI defaults to the caller's working directory) is
// normalized and honoured exclusively: when it names nothing tracked the
// result is empty so the caller errors instead of silently diffing another
// repo. With no selector the lone tracked repo wins, then the session's
// cwd-bound repo (clients dial the daemon with their working directory).
// Both empty means no resolvable working tree.
//
// A request routed to a worktree view reads that view's working copy, so the
// diff runs there too; the prefix stays the tracked repository's, which is how
// the graph keys the view's files. A view of another repository, or one that
// reads a committed tree (a ref view, or a routed checkout whose working-tree
// layer was withdrawn), keeps the tracked root.
func (s *Server) diffRepoScope(ctx context.Context, repo string) (repoRoot, repoPrefix string) {
	repoRoot, repoPrefix = s.trackedDiffRepoScope(ctx, repo)
	if view := requestViewPathRoot(ctx); repoRoot != "" && view.serves(repoPrefix) && !requestReadsCommittedTree(ctx) {
		repoRoot = view.root
	}
	return repoRoot, repoPrefix
}

func (s *Server) trackedDiffRepoScope(ctx context.Context, repo string) (repoRoot, repoPrefix string) {
	if repo != "" {
		if p := s.resolveRepoPrefixForRequest(ctx, repo); p != "" {
			repo = p
		}
		// A selector still has to stay inside the session. Every other
		// scope path intersects an explicit repo with the session's
		// ceiling; this one resolved against the whole tracked set, so a
		// session bound to one repo could name another and diff its
		// working tree.
		if ceiling := s.sessionRepoCeiling(ctx); len(ceiling) > 0 && !ceiling[repo] {
			return "", ""
		}
		root := pickRepoRoot(s.collectRepoRoots(repo), repo)
		if root == "" {
			return "", ""
		}
		return root, s.diffJoinPrefix(root)
	}
	if view := requestViewPathRoot(ctx); view.repoPrefix != "" && !requestReadsCommittedTree(ctx) && s.multiIndexer != nil {
		rv := requestViewFromContext(ctx)
		if ceiling := s.sessionRepoCeiling(ctx); (SessionCWDFromContext(ctx) != "" || (view.explicit && rv != nil && rv.rider != nil)) && (len(ceiling) == 0 || ceiling[view.repoPrefix]) {
			if root, ok := s.multiIndexer.RepoRoot(view.repoPrefix); ok && root != "" {
				return root, view.repoPrefix
			}
		}
	}
	if root := pickRepoRoot(s.collectRepoRoots(""), ""); root != "" {
		return root, s.diffJoinPrefix(root)
	}
	if cwd := SessionCWDFromContext(ctx); cwd != "" && s.multiIndexer != nil {
		if prefix := s.cwdRepoPrefix(ctx, cwd); prefix != "" {
			if root, ok := s.multiIndexer.RepoRoot(prefix); ok && root != "" {
				return root, prefix
			}
		}
	}
	// A session bound to the repos its cwd CONTAINS has no home repo, so
	// none of the branches above resolve. When the ceiling names exactly
	// one repo that is still an unambiguous answer; several is genuinely
	// ambiguous and must stay unresolved so the caller asks rather than
	// guesses.
	if ceiling := s.sessionRepoCeiling(ctx); len(ceiling) == 1 {
		for prefix := range ceiling {
			if root, ok := s.multiIndexer.RepoRoot(prefix); ok && root != "" {
				return root, prefix
			}
		}
	}
	return "", ""
}

// resolveDiffRoot is diffRepoScope plus the standalone-server fallback,
// with a single rule for when "." is a legitimate working tree.
//
// "." is the daemon PROCESS's cwd. That is the right answer only for a
// standalone, indexer-less server started inside the tree it serves.
// Inside the daemon it is wherever `gortex daemon start` happened to run
// — unrelated to the caller, and not necessarily a tree the session is
// scoped to at all. Falling back to it there answers a question nobody
// asked, from a directory the session may not be entitled to see.
//
// The session shapes that reach here are the ones with no home repo: a
// session bound to several contained repos, or one whose cwd resolves to
// no repo. Both want an actionable error naming the candidates, not a
// silent diff of the daemon's launch directory.
func (s *Server) resolveDiffRoot(ctx context.Context, repo string) (repoRoot, repoPrefix string, err error) {
	repoRoot, repoPrefix = s.diffRepoScope(ctx, repo)
	if repoRoot != "" {
		return repoRoot, repoPrefix, nil
	}
	if s.multiIndexer == nil {
		return ".", repoPrefix, nil
	}
	if repo != "" {
		return "", "", fmt.Errorf("repo %q names no tracked repository with a working tree", repo)
	}
	if candidates := sortedRepoNames(s.sessionRepoCeiling(ctx)); len(candidates) > 0 {
		return "", "", fmt.Errorf(
			"this session spans %d repositories (%s) — pass repo:<name> to say which working tree to diff",
			len(candidates), strings.Join(candidates, ", "))
	}
	return "", "", fmt.Errorf("no working tree resolved for this session — pass repo:<name>")
}

// sortedRepoNames renders a repo allow-set deterministically for an error
// message.
func sortedRepoNames(repos map[string]bool) []string {
	if len(repos) == 0 {
		return nil
	}
	out := make([]string, 0, len(repos))
	for p := range repos {
		out = append(out, p)
	}
	sort.Strings(out)
	return out
}

// resolveRepoPrefixOrReconcile resolves a path-or-prefix to a repo prefix
// and reconciles persisted-config state into the in-memory MultiIndexer on
// miss. Warmup can silently drop a repo (transient index failure, daemon
// restart with a stale snapshot, crash mid-warmup) and leave it listed
// under get_active_project but absent from mi.repos; the user's next
// operation then errors with "not a tracked repository" for something
// they can plainly see in the project list. Here, if the input matches a
// persisted config entry, we auto-track it before returning the prefix.
func (s *Server) resolveRepoPrefixOrReconcile(ctx context.Context, pathOrPrefix string) string {
	if prefix := s.resolveRepoPrefix(pathOrPrefix); prefix != "" {
		return prefix
	}
	if s.multiIndexer == nil || s.configManager == nil {
		return ""
	}

	absInput, _ := filepath.Abs(pathOrPrefix)
	for _, entry := range s.configManager.Global().ReposSnapshot() {
		entryAbs, _ := filepath.Abs(entry.Path)
		if entry.Path != pathOrPrefix && entryAbs != absInput &&
			config.ResolvePrefix(entry) != pathOrPrefix {
			continue
		}
		if _, err := s.multiIndexer.TrackRepoCtx(indexer.WithIndexOrigin(ctx, "mcp_auto_track"), entry); err != nil {
			s.logger.Warn("auto-track from config failed",
				zap.String("path", entry.Path), zap.Error(err))
			return ""
		}
		return s.resolveRepoPrefix(pathOrPrefix)
	}
	return ""
}

// buildRepoList converts a slice of RepoEntry to a JSON-friendly list.
func buildRepoList(repos []config.RepoEntry) []map[string]string {
	list := make([]map[string]string, 0, len(repos))
	for _, r := range repos {
		entry := map[string]string{
			"path":   r.Path,
			"prefix": config.ResolvePrefix(r),
		}
		if r.Ref != "" {
			entry["ref"] = r.Ref
		}
		list = append(list, entry)
	}
	return list
}
