package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/spf13/cobra"
	"go.uber.org/zap"

	"github.com/zzet/gortex/internal/config"
	"github.com/zzet/gortex/internal/daemon"
	"github.com/zzet/gortex/internal/gitstate"
	"github.com/zzet/gortex/internal/indexer"
	"github.com/zzet/gortex/internal/pathkey"
	"github.com/zzet/gortex/internal/progress"
	"github.com/zzet/gortex/internal/textsafe"
	"github.com/zzet/gortex/internal/tui"
)

var (
	trackName        string
	trackAsWorktree  bool
	trackForce       bool
	trackWait        bool
	trackWaitTimeout time.Duration
	untrackConfirm   bool
	untrackFormat    string
)

// untrackDaemonTool is the daemon-tool relay seam. Untrack goes through the
// tool rather than the control socket because what an untrack does depends on
// the family: a checkout the family can still serve is demoted outright, and a
// plan that removes rows is previewed and needs --confirm. Both decisions are
// the tool's, so the CLI and an agent see the same one.
var untrackDaemonTool = requireDaemonTool

// Injectable seams keep track orchestration and rollback failures testable
// without a live daemon. The real notification receives the absolute deadline
// so dialing and the control round trip consume one shared budget.
var (
	trackStatusFn            = fetchDaemonStatusForCLI
	trackEnsureDaemonReadyFn = ensureDaemonReady
	trackNotifyDaemonTrackFn = notifyDaemonTrack
	trackInventoryFn         = gitstate.Inventory
	trackRollbackSaveFn      = (*config.GlobalConfig).Save
	trackFamilyOverviewFn    = trackedFamilyOverview
)

// trackFamilyOverviewTimeout bounds the family listing a finished track reads
// for its primary-branch warning.
const trackFamilyOverviewTimeout = 2 * time.Second

// trackPollInterval is how often --wait re-queries the daemon. A package var so
// tests can drop it to a sub-millisecond tick instead of waiting whole seconds.
var trackPollInterval = time.Second

var trackCmd = &cobra.Command{
	Use:          "track <path>",
	Short:        "Add a repository to the tracked workspace",
	Long:         "Resolves the path to absolute, validates it exists, and adds it to the global config.",
	Args:         cobra.ExactArgs(1),
	SilenceUsage: true,
	RunE:         runTrack,
}

var untrackCmd = &cobra.Command{
	Use:   "untrack <path>",
	Short: "Remove a repository from the tracked workspace",
	Long: `Resolves the path and removes the matching entry from the global config.
When nothing tracks the target any more, the command says so and succeeds.

Against a running daemon what happens depends on what the checkout's family can
still serve it from. A checkout another corpus can serve is demoted into the
family's automatic lane and the call runs outright. A plan that removes rows —
a primary corpus with everything composed over it, or a checkout with nowhere
to be demoted to — is previewed instead, and runs only with --confirm.`,
	Args:         cobra.ExactArgs(1),
	SilenceUsage: true,
	RunE:         runUntrack,
}

func init() {
	trackCmd.Flags().StringVar(&trackName, "name", "",
		"Explicit repo prefix override (default: directory basename)")
	trackCmd.Flags().BoolVar(&trackAsWorktree, "as-worktree", false,
		"Track a linked git worktree as an independent instance even when its repo is already tracked elsewhere")
	trackCmd.Flags().BoolVar(&trackForce, "force", false,
		"Track a root the safety guard refuses (the filesystem or a drive root, your home directory, or a non-repository ancestor of it); records allow_broad_root: true on the config entry so later daemon starts load it too")
	trackCmd.Flags().BoolVar(&trackWait, "wait", false,
		"Block until the daemon has indexed the repo and the graph is queryable (useful for CI / one-shot scripts)")
	trackCmd.Flags().DurationVar(&trackWaitTimeout, "wait-timeout", 10*time.Minute,
		"With --wait, fail if indexing has not settled within this duration (0 = wait forever)")
	untrackCmd.Flags().BoolVar(&untrackConfirm, "confirm", false,
		"Run a plan that removes rows. Without it such a plan is only previewed.")
	untrackCmd.Flags().StringVar(&untrackFormat, "format", "text", "output format: text|json")
	rootCmd.AddCommand(trackCmd)
	rootCmd.AddCommand(untrackCmd)
}

// declaredWorkspace reads the `workspace:` slug from a repo's own
// `.gortex.yaml`, or "" when the file is absent or declares none. Used by
// the daemon-less track path to derive a stable worktree-instance prefix
// the same way the daemon would.
func declaredWorkspace(repoPath string) string {
	cfg, err := config.ParseWorkspaceFile(filepath.Join(repoPath, ".gortex.yaml"))
	if err != nil || cfg == nil {
		return ""
	}
	return cfg.Workspace
}

// configuredWorktreePrefix applies the daemon's admin-name rule offline.
// The first configured corpus in the git family supplies its base prefix.
func configuredWorktreePrefix(root string, entries []config.RepoEntry, owners map[string]string) string {
	inv, err := trackInventoryFn(context.Background(), root)
	if err != nil {
		return ""
	}
	var admin string
	for _, record := range inv.Records {
		if pathkey.SamePathIdentity(pathkey.CanonicalPath(record.Path), root) {
			admin = record.AdminName
			break
		}
	}
	if admin == "" || admin == gitstate.MainAdminName {
		return ""
	}
	memberKey := func(root string) string {
		if pathkey.CaseInsensitivePaths {
			return strings.ToLower(root)
		}
		return root
	}
	members := make(map[string][]string, len(inv.Records))
	for _, record := range inv.Records {
		root := pathkey.CanonicalPath(record.Path)
		key := memberKey(root)
		members[key] = append(members[key], root)
	}
	for _, entry := range entries {
		root := pathkey.CanonicalPath(entry.Path)
		matched := false
		for _, member := range members[memberKey(root)] {
			if pathkey.SamePathIdentity(member, root) {
				matched = true
				break
			}
		}
		if !matched {
			continue
		}
		if entry.Workspace == "" {
			entry.Workspace = declaredWorkspace(entry.Path)
		}
		base := indexer.EffectiveRepoPrefix(nil, entry)
		return indexer.DedicatedWorktreePrefix(base, admin, root, func(prefix string) (string, bool) {
			owner, held := owners[prefix]
			return pathkey.CanonicalPath(owner), held
		})
	}
	return ""
}

func runTrack(cmd *cobra.Command, args []string) error {
	rawPath := args[0]
	w := cmd.ErrOrStderr()

	// Resolve to absolute path. Normalise the volume (upper-case a Windows
	// drive letter) for this NEW entry so it converges with os.Getwd's
	// convention — the volume is never part of a repo basename, so this is
	// cosmetic and cannot rotate a repo prefix. No-op on POSIX.
	absPath, err := filepath.Abs(rawPath)
	if err != nil {
		return fmt.Errorf("resolving path %s: %w", rawPath, err)
	}
	absPath = pathkey.NormalizeVolume(absPath)
	absPath = pathkey.CanonicalExistingRoot(absPath)

	// Validate path exists and is a directory.
	info, err := os.Stat(absPath)
	if err != nil {
		return fmt.Errorf("path does not exist: %s", absPath)
	}
	if !info.IsDir() {
		return fmt.Errorf("path is not a directory: %s", absPath)
	}
	// A bare repository's directory is nobody's working copy: tracking it
	// would register a root whose walk is every worktree the repository
	// owns. Track the worktree on its HEAD branch instead, as
	// `gortex track <worktree>` would (#1746).
	if mapped, mapErr := mapBareRoot(commandContext(cmd), absPath, w, "gortex track"); mapErr != nil {
		return mapErr
	} else if mapped != absPath {
		absPath = pathkey.CanonicalExistingRoot(pathkey.NormalizeVolume(mapped))
		if info, err = os.Stat(absPath); err != nil {
			return fmt.Errorf("path does not exist: %s", absPath)
		}
	}

	// Read-only preflight must precede every mutation: a linked worktree of
	// an existing family is automatically served unless explicitly requested
	// as an independent graph. Accepted tracks still persist before track RPC.
	gc, err := config.LoadGlobal()
	if err != nil {
		return fmt.Errorf("loading global config: %w", err)
	}
	// Refuse a broad root before anything is written: the daemon would refuse
	// it on every start, leaving a config entry that never loads.
	broadRoot := false
	if reason := indexer.UnsafeIndexRootReason(absPath); reason != "" {
		configured := gc.FindRepoByPath(absPath)
		if !trackForce && (configured == nil || !configured.AllowBroadRoot) {
			return fmt.Errorf("%s; pass --force to track it anyway (recorded as allow_broad_root: true on its config entry)", reason)
		}
		broadRoot = true
	}
	if refuseAutomaticWorktree(w, absPath, gc) {
		return nil
	}
	emitTrackBanner(w, absPath, daemon.IsRunning())
	// 1. Durable config write before handing an accepted track to the daemon.
	// Heal any pre-existing duplicate case-variant entries so the track
	// path (and the persisted config) sees a clean list (#270).
	healDuplicateRepos(gc, nil)
	already := false
	for _, existing := range gc.Repos {
		existingInfo, statErr := os.Stat(existing.Path)
		existingAbs, _ := filepath.Abs(existing.Path)
		if pathkey.SamePathIdentity(existingAbs, absPath) || (statErr == nil && os.SameFile(existingInfo, info)) {
			already = true
			break
		}
	}
	var prefix string
	daemonName := trackName
	if already {
		if entry := gc.FindRepoByPath(absPath); entry != nil && trackName != "" && trackName != config.ResolvePrefix(*entry) {
			return indexer.ConfiguredNameError(absPath, config.ResolvePrefix(*entry), trackName)
		}
		if entry := gc.FindRepoByPath(absPath); entry != nil && daemonName == "" {
			daemonName = entry.Name
		}
		if broadRoot {
			if entry := gc.FindRepoByPath(absPath); entry != nil && !entry.AllowBroadRoot {
				gc.UpdateRepoByPath(absPath, func(entry *config.RepoEntry) { entry.AllowBroadRoot = true })
				if err := gc.Save(); err != nil {
					return fmt.Errorf("saving global config: %w", err)
				}
			}
		}
		prefix = config.ResolvePrefix(config.RepoEntry{Path: absPath, Name: daemonName})
	} else {
		owners := make(map[string]string, len(gc.Repos))
		for _, existing := range gc.Repos {
			resolved := existing
			if resolved.Workspace == "" {
				resolved.Workspace = declaredWorkspace(resolved.Path)
			}
			p := indexer.EffectiveRepoPrefix(nil, resolved)
			if resolved.Name == "" && p != config.ResolvePrefix(resolved) {
				if owner, held := owners[p]; held && !pathkey.SamePathIdentity(pathkey.CanonicalPath(owner), pathkey.CanonicalPath(resolved.Path)) {
					p = indexer.WorktreeInstanceCollisionName(p, pathkey.CanonicalPath(resolved.Path))
				}
			}
			if _, held := owners[p]; !held {
				owners[p] = existing.Path
			}
		}
		entry := config.RepoEntry{Path: absPath, Name: trackName, AllowBroadRoot: broadRoot}
		prefix = config.ResolvePrefix(entry)
		if entry.Name == "" {
			if name := configuredWorktreePrefix(absPath, gc.Repos, owners); name != "" {
				prefix, entry.Name = name, name
			} else if name, separate := indexer.WorktreeInstanceName(absPath, prefix, declaredWorkspace(absPath), trackAsWorktree); separate {
				prefix = name
				if owner, held := owners[prefix]; held && !pathkey.SamePathIdentity(pathkey.CanonicalPath(owner), absPath) {
					prefix = indexer.WorktreeInstanceCollisionName(name, absPath)
				}
				entry.Name = prefix
			}
		}
		if owner, held := owners[prefix]; held && !pathkey.SamePathIdentity(pathkey.CanonicalPath(owner), absPath) {
			collision := indexer.NewPrefixCollisionError(prefix, owner, absPath)
			// Let a running daemon make its own read-only ownership decision,
			// including its deduplicated warning, before refusing locally.
			// Never send a mutating Track or persist this rejected entry.
			if err := preflightDaemonTrack(cmd.Context(), absPath, daemonName); err != nil {
				var authoritative *trackPrefixCollisionError
				if errors.As(err, &authoritative) {
					return authoritative
				}
			}
			return collision
		}
		if err := gc.AddRepo(entry); err != nil {
			return err
		}
		if err := gc.Save(); err != nil {
			return fmt.Errorf("saving global config: %w", err)
		}
	}

	// 2. Best-effort daemon: bring it up (single-flight) and hand it the
	//    repo so indexing starts now. For --wait, one absolute deadline spans
	//    readiness, the track control RPC, and the settle poll. The config write
	//    above remains durable even when that wait budget expires.
	waitDeadline := time.Time{}
	if trackWait && trackWaitTimeout > 0 {
		waitDeadline = time.Now().Add(trackWaitTimeout)
	}
	ensureFn := trackEnsureDaemonReadyFn
	decision, timedOut := beforeTrackDeadline(waitDeadline, func() daemonDecision {
		return ensureFn(daemon.ParseAutostart())
	})
	if timedOut || trackDeadlineExpired(waitDeadline) {
		return trackWaitTimeoutError(absPath, trackWaitTimeout, "waiting for daemon readiness")
	}
	if decision != daemonUnavailable {
		notifyFn := trackNotifyDaemonTrackFn
		notifyErr, notifyTimedOut := beforeTrackDeadline(waitDeadline, func() error {
			return notifyTrackWaitingForLoad(func() error {
				return notifyFn(absPath, daemonName, waitDeadline)
			}, absPath, effectiveLoadingWait(), waitDeadline, w)
		})
		if notifyTimedOut || trackDeadlineExpired(waitDeadline) {
			return trackWaitTimeoutError(absPath, trackWaitTimeout, "waiting for the daemon to accept the repository")
		}
		if notifyErr == nil {
			// --wait blocks until the daemon has actually indexed the repo so
			// a following `gortex analyze` / query sees a complete graph.
			if trackWait {
				if werr := waitForRepoIndexedUntil(w, absPath, waitDeadline, trackWaitTimeout); werr != nil {
					return werr
				}
			}
			emitTrackSummary(w, absPath, trackResult{
				viaDaemon:      true,
				autostarted:    decision == daemonAutostarted,
				prefix:         prefix,
				alreadyTracked: already,
			})
			emitPrimaryBranchWarning(w, absPath)
			return nil
		}
		var configErr *trackConfigPersistenceError
		if errors.As(notifyErr, &configErr) {
			// The daemon indexed the repository. Keep the entry this CLI
			// already wrote so the daemon can use it again after restart.
			return notifyErr
		}
		var spaceErr *trackStoreSpaceError
		if errors.As(notifyErr, &spaceErr) {
			return fmt.Errorf("%w (repository remains tracked in config)", notifyErr)
		}
		var collision *trackPrefixCollisionError
		var loading *repoLoadingError
		if errors.As(notifyErr, &collision) || errors.As(notifyErr, &loading) {
			if !already {
				if err := removeAddedRepoEntry(absPath); err != nil {
					return fmt.Errorf("%w; removing rejected entry from config: %v", notifyErr, err)
				}
			}
			return notifyErr
		}
		if trackWait {
			// The repo is persisted, but --wait promised a queryable graph we
			// can no longer deliver — surface that rather than a soft success.
			return fmt.Errorf("--wait: daemon did not accept the repo (it remains tracked in config): %w", notifyErr)
		}
	} else if trackWait {
		if serviceConfigured() {
			return fmt.Errorf("--wait requires a running daemon, but the configured service-managed daemon is stopped; the repository remains tracked in config — start it with `%s`", serviceStartHint())
		}
		return fmt.Errorf("--wait requires a running daemon, but none is available; the repository remains tracked in config — start it with `gortex daemon start --detach`")
	}

	// 3. Daemon unavailable (autostart off, service-managed daemon stopped,
	//    spawn failed/timed out, or the control hop failed). The repo is
	//    tracked on disk; tell the user the daemon will pick it up later —
	//    success, not error.
	emitTrackSummary(w, absPath, trackResult{
		configOnly:     true,
		serviceManaged: serviceConfigured(),
		repoCount:      len(gc.Repos),
		prefix:         prefix,
		alreadyTracked: already,
	})
	return nil
}

// repoNodeCount returns the indexed node count for the repo at absPath in the
// daemon status, or -1 if the daemon has not registered the repo yet.
func repoNodeCount(st daemon.StatusResponse, absPath string) int {
	for _, r := range st.TrackedRepos {
		if ra, err := filepath.Abs(r.Path); err == nil && pathkey.EqualPaths(ra, absPath) {
			return r.Nodes
		}
	}
	return -1
}

// beforeTrackDeadline runs one potentially blocking wait stage against the
// command's shared absolute deadline. The result channel is buffered so a
// bounded caller can return while an uncancellable readiness probe winds down.
func beforeTrackDeadline[T any](deadline time.Time, fn func() T) (T, bool) {
	if deadline.IsZero() {
		return fn(), false
	}
	remaining := time.Until(deadline)
	if remaining <= 0 {
		var zero T
		return zero, true
	}
	result := make(chan T, 1)
	go func() { result <- fn() }()
	timer := time.NewTimer(remaining)
	defer timer.Stop()
	select {
	case value := <-result:
		return value, false
	case <-timer.C:
		var zero T
		return zero, true
	}
}

func trackDeadlineExpired(deadline time.Time) bool {
	return !deadline.IsZero() && time.Until(deadline) <= 0
}

func trackWaitTimeoutError(absPath string, timeout time.Duration, phase string) error {
	return fmt.Errorf("--wait: timed out after %s %s for %s; repository is tracked in config and daemon work may continue", timeout, phase, absPath)
}

// indexSettled reports whether the repo at absPath looks fully indexed: the
// daemon has registered it, its non-negative node count has stopped moving
// (equal to prevNodes), and the graph is resolved (Ready). Zero is a valid
// settled count for an empty repository; -1 exclusively means not registered.
// Requiring a stable count across two polls is a per-repo heuristic that holds
// even on a warm multi-repo daemon where the global Ready flag is insufficient.
func indexSettled(st daemon.StatusResponse, absPath string, prevNodes int) (settled bool, nodes int) {
	nodes = repoNodeCount(st, absPath)
	if nodes < 0 || !st.Ready {
		return false, nodes
	}
	return nodes == prevNodes, nodes
}

// waitForRepoIndexed polls the daemon until the repo at absPath has settled
// (see indexSettled) or timeout elapses. timeout <= 0 waits forever.
func waitForRepoIndexed(w io.Writer, absPath string, timeout time.Duration) error {
	deadline := time.Time{}
	if timeout > 0 {
		deadline = time.Now().Add(timeout)
	}
	return waitForRepoIndexedUntil(w, absPath, deadline, timeout)
}

type trackStatusResult struct {
	status daemon.StatusResponse
	err    error
}

// waitForRepoIndexedUntil is the runTrack form: deadline was created before
// daemon readiness and registration, so status RPCs and poll sleeps only get
// the budget left over from those earlier stages.
func waitForRepoIndexedUntil(w io.Writer, absPath string, deadline time.Time, timeout time.Duration) error {
	tr := progress.NewTracker(w)
	if noProgress {
		tr = progress.NewTracker(w, progress.WithoutAnimation())
	}
	tr.Start("waiting for indexing to settle (--wait)")
	step := tr.StartStep("indexing " + filepath.Base(absPath))
	step.SetUnit("nodes")

	failTimeout := func() error {
		err := trackWaitTimeoutError(absPath, timeout, "waiting for indexing to settle")
		tr.Fail(err)
		return err
	}
	prevNodes := -1
	statusFn := trackStatusFn
	for {
		statusResult, timedOut := beforeTrackDeadline(deadline, func() trackStatusResult {
			st, err := statusFn()
			return trackStatusResult{status: st, err: err}
		})
		if timedOut || trackDeadlineExpired(deadline) {
			return failTimeout()
		}
		if statusResult.err == nil {
			settled, nodes := indexSettled(statusResult.status, absPath, prevNodes)
			if nodes > 0 {
				step.Progress(int64(nodes), 0)
			}
			if settled {
				step.DoneAs("index settled")
				tr.Done("indexed", humanizeInt(nodes)+" nodes")
				return nil
			}
			prevNodes = nodes
		}
		if trackDeadlineExpired(deadline) {
			return failTimeout()
		}
		delay := trackPollInterval
		if !deadline.IsZero() {
			remaining := time.Until(deadline)
			if remaining <= 0 {
				return failTimeout()
			}
			if delay > remaining {
				delay = remaining
			}
		}
		if delay > 0 {
			timer := time.NewTimer(delay)
			<-timer.C
		}
	}
}

// trackResult bundles the outcome of runTrack so emitTrackSummary can pick the
// right summary card variant without re-deriving facts from the call sites.
type trackResult struct {
	viaDaemon      bool
	autostarted    bool
	configOnly     bool
	serviceManaged bool
	alreadyTracked bool
	repoCount      int    // tracked repo count *after* this call (configOnly path)
	prefix         string // the prefix the repo was registered under (may differ from basename for worktree instances)
}

// trackPrefixCollisionError is the daemon's prefix_collision rejection.
type trackPrefixCollisionError struct{ message string }

func (e *trackPrefixCollisionError) Error() string { return "track rejected: " + e.message }

type trackConfigPersistenceError struct{ message string }

func (e *trackConfigPersistenceError) Error() string { return e.message }

type trackStoreSpaceError struct{ message string }

func (e *trackStoreSpaceError) Error() string { return e.message }

// removeAddedRepoEntry drops only the top-level entry this command added,
// matched by its exact path. Other spellings of the same directory and
// project memberships stay. The config is reloaded first so a track that
// completed meanwhile is preserved.
func removeAddedRepoEntry(path string) error {
	gc, err := config.LoadGlobal()
	if err != nil {
		return err
	}
	for i, entry := range gc.Repos {
		if entry.Path == path {
			gc.Repos = append(gc.Repos[:i], gc.Repos[i+1:]...)
			if err := trackRollbackSaveFn(gc); err != nil {
				return err
			}
			logger := newLogger().WithOptions(zap.WithCaller(false))
			logger.Info("config: removed tracked repo", zap.String("root", path), zap.String("cause", "track_rejected"), zap.String("caller", "removeAddedRepoEntry"))
			_ = logger.Sync()
			return nil
		}
	}
	return nil
}

// notifyTrackWaitingForLoad repeats notify while the daemon is still loading,
// for at most wait and never past the deadline.
func notifyTrackWaitingForLoad(notify func() error, absPath string, wait time.Duration, deadline time.Time, diagnostics io.Writer) error {
	err := notify()
	var loading *repoLoadingError
	if !errors.As(err, &loading) || wait <= 0 {
		return err
	}
	fmt.Fprintf(diagnostics, "[gortex] the daemon is still loading (%s); waiting up to %s to track %s\n",
		loading.progress(), wait.Round(time.Second), absPath)
	start := time.Now()
	until := start.Add(wait)
	if !deadline.IsZero() && deadline.Before(until) {
		until = deadline
	}
	for time.Now().Before(until) {
		time.Sleep(min(loadingWaitPoll, time.Until(until)))
		if err = notify(); !errors.As(err, &loading) {
			return err
		}
	}
	loading.waited = time.Since(start)
	return loading
}

// notifyDaemonTrack hands the repo to a running daemon via the control
// socket. It returns an error when the daemon can't be reached or rejects
// the request. A prefix collision is fatal and rolls back a new config
// entry; transport failures keep the offline-safe config write.
func notifyDaemonTrack(absPath, name string, deadline time.Time) error {
	c, err := daemon.Dial(daemon.Handshake{Mode: daemon.ModeControl, ClientName: "cli"})
	if err != nil {
		return err
	}
	defer c.Close()

	controlTimeout := time.Duration(0)
	if !deadline.IsZero() {
		controlTimeout = time.Until(deadline)
		if controlTimeout <= 0 {
			return fmt.Errorf("track wait deadline expired before the control request")
		}
	}
	resp, err := c.ControlWithTimeout(daemon.ControlTrack, daemon.TrackParams{
		Path:       absPath,
		Name:       name,
		AsWorktree: trackAsWorktree,
		Force:      trackForce,
	}, controlTimeout)
	if err != nil {
		return err
	}
	if !resp.OK {
		if resp.ErrorCode == daemon.ErrRepoLoading {
			return &repoLoadingError{admissionReason: "identity_pending", details: repoLoadingDetails{Phase: "identity_resolution"}}
		}
		if resp.ErrorCode == daemon.ErrPrefixCollision {
			return &trackPrefixCollisionError{message: resp.ErrorMsg}
		}
		if resp.ErrorCode == daemon.ErrTrackConfigPersistence {
			return &trackConfigPersistenceError{message: resp.ErrorMsg}
		}
		if resp.ErrorCode == daemon.ErrTrackStoreSpace {
			return &trackStoreSpaceError{message: resp.ErrorMsg}
		}
		return fmt.Errorf("track rejected: %s %s", resp.ErrorCode, resp.ErrorMsg)
	}
	return nil
}

// trackedFamilyOverview reads the tracked checkout's family from the daemon,
// the same listing `gortex repos families --family <path>` renders. It serves
// only a warning, so it neither waits for a loading repository nor outlasts
// trackFamilyOverviewTimeout.
func trackedFamilyOverview(absPath string) (json.RawMessage, error) {
	exec, err := resolveExecutorWithToolSurface(checkoutsRelayPath(absPath), cliLegacyToolSurface, cliLegacyToolMode, io.Discard)
	if err != nil {
		return nil, err
	}
	defer exec.Close()
	ctx, cancel := context.WithTimeout(context.Background(), trackFamilyOverviewTimeout)
	defer cancel()
	return exec.CallTool(ctx, "list_checkouts", map[string]any{"family": absPath})
}

// emitPrimaryBranchWarning tells the user, after a track, that the family's
// primary is not on its default branch. A track never moves an existing
// primary, so tracking the default-branch checkout after a feature branch
// leaves the feature branch as the base every automatic worktree composes
// over; the warning names the set-primary command that moves it. A family the
// daemon cannot describe right now is skipped: the warning is advice, and
// the track itself has already succeeded.
func emitPrimaryBranchWarning(w io.Writer, absPath string) {
	raw, err := trackFamilyOverviewFn(absPath)
	if err != nil {
		return
	}
	var payload familiesPayload
	if json.Unmarshal(raw, &payload) != nil {
		return
	}
	for _, family := range payload.Families {
		if warning := primaryBranchWarning(family); warning != "" {
			fmt.Fprintf(w, "[gortex] warning: %s\n", warning)
		}
	}
}

// emitTrackBanner prints the gortex mesh banner + subtitle indicating which
// path will be tracked and whether a daemon will pick it up immediately. Only
// emitted when stderr is a TTY — non-TTY runs (CI scripts) stay quiet so
// existing piped output still parses.
func emitTrackBanner(w io.Writer, absPath string, daemonUp bool) {
	if !progress.IsTTY(w) {
		return
	}
	sub := "Adding repository to the workspace."
	if daemonUp {
		sub = "Adding repository — daemon is up, indexing will start immediately."
	}
	banner := tui.Banner{
		Title:    "gortex track",
		Subtitle: sub,
	}.Render()
	fmt.Fprintln(w)
	fmt.Fprintln(w, banner)
	fmt.Fprintln(w, "  "+progress.Row("path", absPath, 6))
	fmt.Fprintln(w)
}

// emitTrackSummary prints the post-track summary card. Three variants: via
// daemon (indexing is live), config-only (daemon will pick it up later), or
// already tracked (idempotent no-op).
func emitTrackSummary(w io.Writer, absPath string, r trackResult) {
	if !progress.IsTTY(w) {
		// Preserve the legacy one-line output for non-TTY callers so
		// scripts that grep this line keep working.
		suffix := ""
		if r.prefix != "" && r.prefix != filepath.Base(absPath) {
			suffix = fmt.Sprintf(" as %q", r.prefix)
		}
		switch {
		case r.viaDaemon:
			fmt.Fprintf(w, "[gortex] tracked %s%s (via daemon)\n", absPath, suffix)
			if r.autostarted {
				fmt.Fprintln(w, "[gortex] started detached daemon (unsupervised — no service supervisor configured)")
			}
		case r.alreadyTracked:
			fmt.Fprintf(w, "[gortex] already tracked: %s\n", absPath)
		case r.configOnly:
			if r.serviceManaged {
				fmt.Fprintf(w, "[gortex] tracked %s%s (config only — service-managed daemon is stopped; start it with `%s`)\n", absPath, suffix, serviceStartHint())
			} else {
				fmt.Fprintf(w, "[gortex] tracked %s%s (config only — start daemon to index)\n", absPath, suffix)
			}
		}
		return
	}

	var stats []string
	if r.prefix != "" && r.prefix != filepath.Base(absPath) {
		stats = append(stats, progress.Stat("prefix", r.prefix, progress.StatGood))
	}
	switch {
	case r.viaDaemon:
		stats = append(stats, progress.Stat("via daemon", "", progress.StatGood))
		if r.autostarted {
			stats = append(stats, progress.Stat("daemon", "started detached", progress.StatWarn))
		}
		stats = append(stats, progress.Stat("indexing", "live", progress.StatGood))
	case r.alreadyTracked:
		stats = append(stats, progress.Stat("already", "tracked", progress.StatNeutral))
		if r.repoCount > 0 {
			stats = append(stats, progress.Stat(strconv.Itoa(r.repoCount), "tracked repos", progress.StatNeutral))
		}
	case r.configOnly:
		stats = append(stats, progress.Stat("written to", "global config", progress.StatGood))
		if r.serviceManaged {
			stats = append(stats, progress.Stat("daemon", "service stopped — not auto-started", progress.StatWarn))
		} else {
			stats = append(stats, progress.Stat("daemon", "offline — start to index", progress.StatWarn))
		}
	}

	fmt.Fprintln(w, "  "+progress.StyleOK.Render("✓")+"  "+progress.StyleStrong.Render(absPath))
	fmt.Fprintln(w, "     "+progress.StatStrip(stats...))

	switch {
	case r.viaDaemon:
		fmt.Fprintln(w, "\n     "+progress.Caption("watch progress: `gortex daemon status --watch`"))
	case r.configOnly:
		if r.serviceManaged {
			fmt.Fprintln(w, "\n     "+progress.Caption(fmt.Sprintf("next: `%s` to index this repo", serviceStartHint())))
		} else {
			fmt.Fprintln(w, "\n     "+progress.Caption("next: `gortex daemon start --detach` to index this repo"))
		}
	}
	fmt.Fprintln(w)
}

func runUntrack(cmd *cobra.Command, args []string) error {
	rawPath := args[0]
	w := cmd.ErrOrStderr()

	// Argument can be either a path or a repo prefix; the daemon accepts
	// both. Resolve to absolute only when it looks like a path (starts
	// with / or . or has a path separator); otherwise treat as a prefix.
	target := rawPath
	if filepath.IsAbs(rawPath) || rawPath == "." || rawPath == ".." {
		abs, err := filepath.Abs(rawPath)
		if err != nil {
			return fmt.Errorf("resolving path %s: %w", rawPath, err)
		}
		target = abs
	} else if info, statErr := os.Stat(rawPath); statErr == nil && info.IsDir() {
		// A relative arg that names an existing directory (e.g. `foo/bar`
		// from cwd) is a path, not a prefix — absolutise it so it resolves
		// against the tracked roots. A bare prefix that names no directory
		// keeps its as-is behaviour.
		if abs, err := filepath.Abs(rawPath); err == nil {
			target = abs
		}
	}

	route, err := untrackDaemonRoute(target)
	if err != nil {
		return err
	}
	if route.index != "" {
		if route.loaded {
			emitUntrackBanner(w, target, true)
		}
		return untrackViaDaemon(cmd, w, route.index, target)
	}

	// Standalone fallback.
	gc, err := config.LoadGlobal()
	if err != nil {
		return fmt.Errorf("loading global config: %w", err)
	}
	removed, err := gc.RemoveRepoAndSaveIfPresent(target)
	if err != nil {
		return fmt.Errorf("saving global config: %w", err)
	}
	if !removed {
		return reportNotTracked(w, target)
	}
	emitUntrackBanner(w, target, false)
	logger := newLogger().WithOptions(zap.WithCaller(false))
	logger.Info("config: removed tracked repo", zap.String("root", target), zap.String("cause", "untrack"), zap.String("caller", "runUntrack"))
	_ = logger.Sync()
	notifyDaemonReload()
	emitUntrackSummary(w, target, untrackResult{configOnly: true, repoCount: len(gc.Repos)})
	return nil
}

// untrackRoute is where an untrack runs. An empty index means that no running
// daemon serves the target.
type untrackRoute struct {
	index  string // folder the untrack tool call goes through
	loaded bool   // the daemon has an index of the target itself to drop
}

// untrackDaemonRoute picks the repository the untrack tool call is routed
// through, or none when no running daemon owns the target.
//
// None is what keeps `gortex untrack` offline-safe: a repo the daemon never
// loaded is still a line in the user's config, and removing that line is
// exactly what the standalone fallback is for.
func untrackDaemonRoute(target string) (untrackRoute, error) {
	if !daemon.IsRunning() {
		return untrackRoute{}, nil
	}
	loadedRoot, probeErr := loadedUntrackRoot(target)
	// Prefixes and automatic checkouts keep the query routing path. An exact
	// root instead needs proof that its own corpus was loaded: query
	// containment may otherwise route a skipped child to its owner.
	index := "."
	if filepath.IsAbs(target) {
		index = target
		if loadedRoot != "" {
			return untrackRoute{index: index, loaded: true}, nil
		}
		gc, err := config.LoadGlobal()
		if err != nil {
			return untrackRoute{}, err
		}
		if gc.FindRepoByPath(target) != nil {
			return untrackRoute{}, probeErr
		}
	}
	abs, err := filepath.Abs(index)
	if err != nil {
		return untrackRoute{}, err
	}
	if daemonOwnsRepo(abs) {
		return untrackRoute{index: index, loaded: loadedRoot != ""}, nil
	}
	if loadedRoot != "" {
		// A prefix names its repository from any folder.
		return untrackRoute{index: loadedRoot, loaded: true}, nil
	}
	// A daemon that could not answer may still have the target loaded, so
	// "not tracked" needs a successful probe.
	return untrackRoute{}, probeErr
}

// loadedUntrackRoot returns the root the daemon has loaded for a path or a
// prefix, or "" when it has none. An error means that the daemon could not say.
func loadedUntrackRoot(target string) (string, error) {
	c, err := daemon.Dial(daemon.Handshake{Mode: daemon.ModeControl, ClientName: "cli-untrack"})
	if err != nil {
		return "", fmt.Errorf("verify loaded root before untrack: %w", err)
	}
	defer c.Close()
	resp, err := c.ControlWithTimeout(daemon.ControlProbe, nil, daemonRoutingProbeTimeout)
	if err != nil {
		return "", fmt.Errorf("verify loaded root before untrack: %w", err)
	}
	if resp.ErrorCode == daemon.ErrRepoLoading {
		return "", fmt.Errorf("verify loaded root before untrack: %s", resp.ErrorMsg)
	}
	var probe daemon.ProbeResponse
	if !resp.OK || json.Unmarshal(resp.Result, &probe) != nil || probe.LoadedRoots == nil {
		return "", fmt.Errorf("daemon cannot verify loaded roots; restart the matching daemon before untracking %s", target)
	}
	roots := []string{target}
	if !filepath.IsAbs(target) {
		roots = nil
		for _, repo := range probe.TrackedRepos {
			if repo.Prefix == target {
				roots = append(roots, repo.Path)
			}
		}
	}
	for _, root := range roots {
		canonical := pathkey.CanonicalPath(root)
		for _, loaded := range *probe.LoadedRoots {
			if pathkey.SamePathIdentity(pathkey.CanonicalPath(loaded), canonical) {
				return root, nil
			}
		}
	}
	return "", nil
}

// reportNotTracked ends an untrack that found nothing to remove. That is no
// failure, so a repeated untrack succeeds. The line names the target, which
// keeps a mistyped path from reading as a removal.
//
// A configured repository that no daemon has loaded is still tracked. Only the
// daemon resolves a prefix, so that target is refused with the path to use.
func reportNotTracked(w io.Writer, target string) error {
	gc, err := config.LoadGlobal()
	if err != nil {
		return fmt.Errorf("loading global config: %w", err)
	}
	var paths []string
	if entry := gc.FindRepoByPath(target); entry != nil {
		paths = append(paths, entry.Path)
	}
	for _, entry := range gc.AllRepoEntries() {
		if config.ResolvePrefix(entry) == target && !slices.Contains(paths, entry.Path) {
			paths = append(paths, entry.Path)
		}
	}
	if len(paths) > 0 {
		return fmt.Errorf("%s is configured, but no running daemon has it loaded; untrack it by its path: %s",
			target, strings.Join(paths, ", "))
	}
	fmt.Fprintf(w, "[gortex] %s is not tracked; nothing was removed\n", target)
	if parent := enclosingRepoPath(gc, target); parent != "" {
		fmt.Fprintf(w, "         It is inside %s. To remove that repository: gortex untrack %s\n",
			parent, textsafe.ShellArg(parent, "<path>"))
	}
	return nil
}

// enclosingRepoPath returns the closest configured repository that target is a
// folder of, or "". A folder with a `.git` of its own, or below one, belongs to
// another repository, so none is named for it.
func enclosingRepoPath(gc *config.GlobalConfig, target string) string {
	if !filepath.IsAbs(target) {
		return ""
	}
	canonical := pathkey.CanonicalPath(target)
	parent := ""
	for _, entry := range gc.AllRepoEntries() {
		if len(entry.Path) > len(parent) && pathkey.HasPathPrefix(canonical, pathkey.CanonicalPath(entry.Path)) {
			parent = entry.Path
		}
	}
	if parent == "" {
		return ""
	}
	root := pathkey.CanonicalPath(parent)
	for dir := canonical; !pathkey.EqualPaths(dir, root) && dir != filepath.Dir(dir); dir = filepath.Dir(dir) {
		if _, err := os.Lstat(filepath.Join(dir, ".git")); err == nil {
			return ""
		}
	}
	return parent
}

// untrackViaDaemon runs the untrack tool and renders what it decided: a
// preview the caller has to confirm, or the plan it carried out.
func untrackViaDaemon(cmd *cobra.Command, w io.Writer, index, target string) error {
	toolArgs := map[string]any{"path": target}
	if untrackConfirm {
		toolArgs["confirm"] = true
	}
	raw, err := untrackDaemonTool(index, "untrack_repository", toolArgs)
	if err != nil {
		// A path inside a tracked repository can still belong to none, for
		// example a repository with its own .git. The daemon refuses it.
		if strings.Contains(err.Error(), indexer.ErrCheckoutTargetNotRoot.Error()) {
			return reportNotTracked(w, target)
		}
		return err
	}
	if untrackFormat == "json" {
		return emitDaemonJSON(cmd, raw)
	}
	var payload checkoutOutcome
	if err := json.Unmarshal(raw, &payload); err != nil || payload.Status == "" {
		var guidance struct {
			Condition string `json:"condition"`
		}
		if json.Unmarshal(raw, &guidance) == nil && guidance.Condition == daemon.ErrRepoNotTracked {
			return reportNotTracked(w, target)
		}
		// A shape a newer daemon added is printed as it came rather than
		// squeezed into a summary card.
		return emitDaemonJSON(cmd, raw)
	}
	switch payload.Status {
	case "preview":
		renderCheckoutOutcome(cmd.OutOrStdout(), target, payload,
			"gortex untrack "+target+" --confirm")
		return nil
	case "already_automatic":
		fmt.Fprintf(w, "[gortex] %s is already automatic; no index rows removed\n", target)
		return nil
	}
	emitUntrackSummary(w, target, untrackResult{viaDaemon: true, demoted: payload.Demoted, pending: payload.Pending})
	return nil
}

// untrackResult mirrors trackResult — kept distinct so the two summaries can
// drift apart later (e.g. untrack might want to show whether the repo had
// pending edits before removal) without one breaking the other.
type untrackResult struct {
	viaDaemon  bool
	configOnly bool
	// demoted reports that the checkout kept its identity and moved to the
	// family's automatic lane instead of being removed.
	demoted bool
	// pending reports that the daemon accepted the untrack but its cleanup is
	// still running; the repository leaves the config when it finishes.
	pending   bool
	repoCount int // tracked repo count *after* removal (configOnly path)
}

// emitUntrackBanner prints the gortex mesh banner + subtitle indicating which
// path is being untracked and where the change will land: the daemon's index
// when it has the target loaded, otherwise the config.
func emitUntrackBanner(w io.Writer, target string, loaded bool) {
	if !progress.IsTTY(w) {
		return
	}
	sub := "Removing repository from the workspace."
	if loaded {
		sub = "Removing repository — daemon will drop the index immediately."
	}
	banner := tui.Banner{
		Title:    "gortex untrack",
		Subtitle: sub,
	}.Render()
	fmt.Fprintln(w)
	fmt.Fprintln(w, banner)
	fmt.Fprintln(w, "  "+progress.Row("target", target, 8))
	fmt.Fprintln(w)
}

// emitUntrackSummary prints the post-untrack summary card. Same TTY vs.
// non-TTY split as the track sibling so script parsers keep working.
func emitUntrackSummary(w io.Writer, target string, r untrackResult) {
	if !progress.IsTTY(w) {
		switch {
		case r.pending:
			fmt.Fprintf(w, "[gortex] untrack of %s accepted (via daemon); cleanup still running — `gortex daemon status` shows it as removing until it is gone\n", target)
		case r.demoted:
			fmt.Fprintf(w, "[gortex] demoted %s to its family's automatic lane (via daemon)\n", target)
		case r.viaDaemon:
			fmt.Fprintf(w, "[gortex] untracked %s (via daemon)\n", target)
		case r.configOnly:
			fmt.Fprintf(w, "[gortex] untracked %s (config only)\n", target)
		}
		return
	}

	var stats []string
	switch {
	case r.pending:
		stats = append(stats, progress.Stat("via daemon", "", progress.StatGood))
		stats = append(stats, progress.Stat("cleanup", "still running", progress.StatWarn))
		stats = append(stats, progress.Stat("gortex daemon status", "shows it as removing until it is gone", progress.StatNeutral))
	case r.demoted:
		stats = append(stats, progress.Stat("via daemon", "", progress.StatGood))
		stats = append(stats, progress.Stat("served from", "the family primary", progress.StatGood))
	case r.viaDaemon:
		stats = append(stats, progress.Stat("via daemon", "", progress.StatGood))
		stats = append(stats, progress.Stat("index", "dropped", progress.StatGood))
	case r.configOnly:
		stats = append(stats, progress.Stat("removed from", "global config", progress.StatGood))
		if r.repoCount >= 0 {
			stats = append(stats, progress.Stat(strconv.Itoa(r.repoCount), "repos remain", progress.StatNeutral))
		}
	}

	fmt.Fprintln(w, "  "+progress.StyleOK.Render("✓")+"  "+progress.StyleStrong.Render(target))
	fmt.Fprintln(w, "     "+progress.StatStrip(stats...))
	fmt.Fprintln(w)
}

// preflightDaemonTrack never starts a daemon or authorizes a mutation. Its
// deadline includes dialing/handshake, and stays below the CLI refusal budget.
// Older daemons reject the distinct verb instead of treating it as Track.
func preflightDaemonTrack(ctx context.Context, path, name string) error {
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	deadline := time.Now().Add(750 * time.Millisecond)
	if callerDeadline, ok := ctx.Deadline(); ok && callerDeadline.Before(deadline) {
		deadline = callerDeadline
	}
	if trackWait && trackWaitTimeout > 0 {
		if waitDeadline := time.Now().Add(trackWaitTimeout); waitDeadline.Before(deadline) {
			deadline = waitDeadline
		}
	}
	client, err := daemon.DialToWithDeadline(daemon.SocketPath(), daemon.Handshake{Mode: daemon.ModeControl, ClientName: "cli"}, deadline)
	if err != nil {
		return err
	}
	defer client.Close()
	stop := context.AfterFunc(ctx, func() { _ = client.Close() })
	defer stop()
	if err := ctx.Err(); err != nil {
		return err
	}
	remaining := time.Until(deadline)
	if remaining <= 0 {
		return context.DeadlineExceeded
	}
	response, err := client.ControlWithTimeout(daemon.ControlTrackPreflight, daemon.TrackParams{Path: path, Name: name, AsWorktree: trackAsWorktree}, remaining)
	if err != nil {
		return err
	}
	if !response.OK {
		if response.ErrorCode == daemon.ErrPrefixCollision {
			return &trackPrefixCollisionError{message: response.ErrorMsg}
		}
		return fmt.Errorf("track preflight rejected: %s %s", response.ErrorCode, response.ErrorMsg)
	}
	return nil
}
