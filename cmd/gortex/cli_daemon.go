package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/zzet/gortex/internal/daemon"
	"github.com/zzet/gortex/internal/gitstate"
	"github.com/zzet/gortex/internal/indexer"
	gortexmcp "github.com/zzet/gortex/internal/mcp"
	"github.com/zzet/gortex/internal/pathkey"
)

// daemonRoutingProbeTimeout bounds the "does the daemon own this repo?" probe
// that precedes every CLI graph query. Short on purpose: the answer only picks
// an execution backend, and waiting on a busy daemon to learn it is strictly
// worse than getting on with the query.
const daemonRoutingProbeTimeout = 3 * time.Second

// daemonProbeIndeterminate reports whether a control probe failed in a way
// that means "the daemon is busy", as opposed to giving a real answer. Covers
// both ends: the client's own deadline, and the daemon answering that it could
// not finish in time.
func daemonProbeIndeterminate(err error, resp daemon.ControlResponse) bool {
	if errors.Is(err, daemon.ErrDaemonUnresponsive) {
		return true
	}
	return err == nil && !resp.OK && resp.ErrorCode == daemon.ErrTimeout
}

// ErrNoExecutor signals that no warm daemon owns the repo and no explicit
// daemonless path (--oneshot) was selected — the caller decides whether to
// fall back (Stage 1) or refuse (Stage 3).
var ErrNoExecutor = errors.New("no warm daemon and --oneshot not set")

// ErrRepoNotTracked is the typed form of the daemon's repo_not_tracked
// refusal, distinguished so a CLI command can fall back rather than treat
// it as a hard error.
var ErrRepoNotTracked = errors.New("repository not tracked by the daemon")

const (
	cliLegacyToolSurface = "core"
	cliLegacyToolMode    = "defer"
)

// cliExecutor runs a registered MCP tool by name and returns its raw
// result JSON (the same payload the MCP server returns).
type cliExecutor interface {
	CallTool(ctx context.Context, tool string, args map[string]any) (json.RawMessage, error)
	Close() error
}

// daemonExecutor relays a one-shot tools/call over the daemon's AF_UNIX
// ModeMCP channel — the same warm graph the editor proxies hit, no cold
// index. It pins the JSON wire format so per-tool decoding is stable.
type daemonExecutor struct {
	client            *daemon.Client
	nextID            int
	pinJSONDefault    bool
	defaultFormatMeta bool
}

func (d *daemonExecutor) CallTool(ctx context.Context, tool string, args map[string]any) (json.RawMessage, error) {
	d.nextID++
	frame, err := buildToolCallFrameWithOptions(d.nextID, tool, args, d.pinJSONDefault, d.defaultFormatMeta)
	if err != nil {
		return nil, err
	}
	if deadline, ok := ctx.Deadline(); ok {
		if err := d.client.Conn.SetDeadline(deadline); err != nil {
			return nil, err
		}
		defer func() { _ = d.client.Conn.SetDeadline(time.Time{}) }()
	}
	if err := d.client.WriteMCPFrame(frame); err != nil {
		return nil, err
	}
	resp, err := d.client.ReadMCPFrame()
	if err != nil {
		return nil, err
	}
	return extractToolResult(resp)
}

// buildToolCallFrame constructs the JSON-RPC tools/call frame, pinning the
// JSON wire format so the daemon's per-client GCX/TOON auto-selection does
// not defeat the per-tool decode.
func buildToolCallFrame(id int, tool string, args map[string]any) ([]byte, error) {
	return buildToolCallFrameWithDefault(id, tool, args, true)
}

func buildToolCallFrameWithDefault(id int, tool string, args map[string]any, pinJSON bool) ([]byte, error) {
	return buildToolCallFrameWithOptions(id, tool, args, pinJSON, false)
}

func buildToolCallFrameWithOptions(id int, tool string, args map[string]any, pinJSON, defaultFormatMeta bool) ([]byte, error) {
	if args == nil {
		args = map[string]any{}
	}
	// Default to JSON, but honour a caller-provided format (e.g.
	// mermaid / dot for diagram output) so the CLI can request the
	// daemon's other renderers.
	injectedDefault := false
	if _, ok := args["format"]; pinJSON && !ok {
		args["format"] = "json"
		injectedDefault = true
	}
	params := map[string]any{"name": tool, "arguments": args}
	if defaultFormatMeta || injectedDefault {
		params["_meta"] = map[string]any{gortexmcp.MetaKeyDefaultFormat: true}
	}
	return json.Marshal(map[string]any{
		"jsonrpc": "2.0",
		"id":      id,
		"method":  "tools/call",
		"params":  params,
	})
}

func (d *daemonExecutor) Close() error { return d.client.Close() }

// extractToolResult unwraps a JSON-RPC tools/call response: a
// repo_not_tracked error maps to the typed sentinel, any other error is
// surfaced verbatim, and a success returns the tool's JSON payload (the
// text of the first content block).
func extractToolResult(resp []byte) (json.RawMessage, error) {
	var rpc struct {
		Result json.RawMessage `json:"result"`
		Error  *struct {
			Code    int    `json:"code"`
			Message string `json:"message"`
			Data    struct {
				repoLoadingDetails
				Repo       string `json:"repo"`
				RepoPath   string `json:"repo_path"`
				Path       string `json:"path"`
				Reason     string `json:"reason"`
				Suggestion string `json:"suggestion"`
			} `json:"data"`
		} `json:"error"`
	}
	if err := json.Unmarshal(resp, &rpc); err != nil {
		return nil, fmt.Errorf("decode daemon response: %w", err)
	}
	if rpc.Error != nil {
		data := rpc.Error.Data
		switch data.ErrorCode {
		case "repo_not_tracked":
			return nil, ErrRepoNotTracked
		case string(gortexmcp.ErrCodeRepoLoading), string(gortexmcp.ErrCodeRepoRebuilding):
			repo := data.Repo
			if repo == "" {
				repo = data.RepoPath
			}
			if repo == "" {
				repo = data.Path
			}
			admissionReason := ""
			if data.Reason == "identity_pending" || data.Reason == "scope_binding_pending" {
				admissionReason = data.Reason
			}
			return nil, &repoLoadingError{repo: repo, details: data.repoLoadingDetails, admissionReason: admissionReason}
		case string(gortexmcp.ErrCodeRepoUnavailable):
			return nil, fmt.Errorf("the gortex daemon could not load %s after its restart (%s). %s",
				data.RepoPath, data.Reason, data.Suggestion)
		}
		return nil, errors.New(rpc.Error.Message)
	}
	var res struct {
		Content []struct {
			Type string `json:"type"`
			Text string `json:"text"`
		} `json:"content"`
		IsError bool `json:"isError"`
		// The ModeMCP reply is the MCP server's HandleMessage frame
		// marshalled verbatim, so an additive _meta.freshness block on an
		// error result survives to here (other transports may drop it;
		// absence is the ordinary plain-error path below).
		Meta *struct {
			Freshness *struct {
				GraphFreshness string `json:"graph_freshness"`
				FreshReason    string `json:"fresh_reason"`
				WaitDeadline   string `json:"wait_deadline"`
				WaitedMs       *int64 `json:"waited_ms"`
			} `json:"freshness"`
		} `json:"_meta"`
	}
	if err := json.Unmarshal(rpc.Result, &res); err != nil || len(res.Content) == 0 {
		return rpc.Result, nil
	}
	payload := json.RawMessage(res.Content[0].Text)
	if res.IsError {
		text := toolErrorText(res.Content[0].Text)
		if res.Meta != nil && res.Meta.Freshness != nil &&
			(res.Meta.Freshness.GraphFreshness != "" || res.Meta.Freshness.FreshReason != "") {
			f := res.Meta.Freshness
			return nil, &strictFreshnessError{
				msg:            text,
				graphFreshness: f.GraphFreshness,
				freshReason:    f.FreshReason,
				waitDeadline:   f.WaitDeadline,
				waitedMs:       f.WaitedMs,
			}
		}
		return nil, errors.New(text)
	}
	return payload, nil
}

// toolErrorText is the CLI error text for a tool error. A typed not-found
// body carries its "symbol not found: <id>" headline in message; the CLI
// prints that headline as the first line and the body after it, so a script
// that reads the first line of a not-found error sees the same headline for
// the typed form as for the prose one. Every other error is unchanged.
func toolErrorText(text string) string {
	var body struct {
		ErrorCode string `json:"error_code"`
		Message   string `json:"message"`
	}
	if json.Unmarshal([]byte(text), &body) != nil || body.ErrorCode != string(gortexmcp.ErrCodeSymbolNotFound) ||
		!strings.HasPrefix(body.Message, "symbol not found: ") || strings.ContainsAny(body.Message, "\r\n") {
		return text
	}
	return body.Message + "\n" + text
}

// symbolNotFoundGuidanceError turns a tool's recoverable symbol_not_found
// guidance into a CLI error, so a query on an id the index doesn't know exits
// non-zero instead of printing an empty result. Any other payload is nil.
func symbolNotFoundGuidanceError(payload json.RawMessage) error {
	var body struct {
		Recoverable bool   `json:"recoverable"`
		Condition   string `json:"condition"`
		Message     string `json:"message"`
	}
	if json.Unmarshal(payload, &body) != nil || !body.Recoverable ||
		body.Condition != string(gortexmcp.ErrCodeSymbolNotFound) {
		return nil
	}
	return errors.New(body.Message)
}

// resolveExecutor decides where a CLI graph query runs. This Stage-1 slice
// covers the daemon-first case (a warm daemon that owns the repo) and the
// no-executor case; --oneshot and autostart land with the shared
// constructor and the autostart primitive.
func resolveExecutor(repoPath string) (cliExecutor, error) {
	return resolveExecutorWithToolSurface(repoPath, cliLegacyToolSurface, cliLegacyToolMode, os.Stderr)
}

// resolveExecutorWithToolSurface is the daemon-first executor with an
// optional per-connection MCP surface. Ordinary CLI verbs explicitly request
// core/defer so legacy tool names keep their historical semantics regardless
// of daemon/client defaults; compact calls request facade-v1/hide. Neither path
// changes the shared daemon or any other session.
func resolveExecutorWithToolSurface(repoPath, tools, toolsMode string, diagnostics io.Writer) (cliExecutor, error) {
	return resolveExecutorWithToolSurfaceAndMeta(repoPath, tools, toolsMode, false, diagnostics)
}

func resolveExecutorWithToolSurfaceAndMeta(repoPath, tools, toolsMode string, defaultFormatMeta bool, diagnostics io.Writer) (cliExecutor, error) {
	abs, err := filepath.Abs(repoPath)
	if err != nil {
		abs = repoPath
	}
	if !daemon.IsRunning() {
		return nil, ErrNoExecutor
	}
	verdict := probeCWDReach(abs, diagnostics)
	switch verdict.reach {
	case reachDaemon, reachStartupScoped:
	case reachStartupUnknown:
		return nil, fmt.Errorf("retry shortly because the starting gortex daemon could not verify repository ownership for %s", abs)
	case reachUnboundWorktree:
		// The daemon knows the family and would serve the worktree once it is
		// bound; refusing with ErrNoExecutor here would hand the caller the
		// `gortex track <worktree>` remedy, which is the one thing that must
		// not happen for a worktree.
		return nil, worktreeCWDErr(abs, verdict.family, verdict.familyRepo)
	default:
		return nil, ErrNoExecutor
	}
	c, err := daemon.Dial(daemon.Handshake{
		Mode:       daemon.ModeMCP,
		ClientName: "cli",
		CWD:        abs,
		Tools:      tools,
		ToolsMode:  toolsMode,
		Role:       daemon.RoleOperator,
	})
	if err != nil {
		if verdict.reach == reachStartupScoped {
			return nil, fmt.Errorf("could not reconnect to the gortex daemon during repository startup: %w", err)
		}
		return nil, ErrNoExecutor
	}
	if verdict.startupDaemon != "" && c.Ack.DaemonInstance != verdict.startupDaemon {
		_ = c.Close()
		return nil, errors.New("retry shortly because the gortex daemon changed while resolving repository startup")
	}
	return &daemonExecutor{
		client:            c,
		pinJSONDefault:    tools != gortexmcp.FacadeSurfaceVersion,
		defaultFormatMeta: defaultFormatMeta,
	}, nil
}

// cwdReach is how the running daemon reaches a working directory.
type cwdReach int

const (
	// reachNone — no tracked repo and no registered checkout covers the path.
	reachNone cwdReach = iota
	// reachDaemon — the daemon can answer for the path.
	reachDaemon
	// reachUnboundWorktree — the path is a linked git worktree of a tracked
	// repository that the daemon has not bound to a checkout view.
	reachUnboundWorktree
	// reachStartupScoped — a verified configured scope can receive the
	// original graph request while the startup dispatcher is active.
	reachStartupScoped
	// reachStartupUnknown — the daemon is starting and cannot verify this
	// path's configured scope yet.
	reachStartupUnknown
)

// cwdVerdict is what the routing probe decided about one working directory.
type cwdVerdict struct {
	reach cwdReach
	// startupDaemon binds a pre-controller scope witness to the daemon
	// that will receive the original tool call.
	startupDaemon string
	// family is the linked-worktree family the path belongs to. Set only for
	// reachUnboundWorktree.
	family worktreeFamily
	// familyRepo is the tracked working copy that proves the daemon knows the
	// family. It is the repository the remedy names and the one the checkout
	// verbs relay through — never the worktree itself, which must not be
	// tracked as a repository of its own.
	familyRepo string
}

// daemonOwnsRepo reports whether the running daemon can answer for abs.
func daemonOwnsRepo(abs string) bool {
	return probeCWDReach(abs, os.Stderr).reach == reachDaemon
}

// probeCWDReach asks the running daemon how it reaches abs.
//
// This runs ahead of every CLI graph query, which made it the single point
// where a busy daemon stalled the whole CLI: Status serialises behind the
// controller mutex that track / reload / enrichment hold for minutes, and the
// call had no bound on either end. It now reads the tracked roots from
// ControlProbe (trackedReposOf), which touches no store and no mutex; Status
// is asked only by a daemon too old to answer probe.
//
// It gets a short budget, and when that budget expires it FAILS OPEN — the
// answer is unknown, not "no". Treating an indeterminate probe as "not ours"
// would be a lie with an actively harmful remedy: the caller would be told
// "the daemon does not track <path> — add it with `gortex track <path>`",
// when the daemon does track it and `track` is itself the unbounded operation
// holding the lock. Proceeding to the MCP path costs nothing to be wrong
// about: that path does not need the controller mutex, and a genuinely
// untracked repo comes back as repo_not_tracked, which surfaces the same
// message this probe would have produced. A configured repo the daemon is
// still loading after a restart reads as ours here (the probe lists the
// config) and comes back from the MCP path as repo_loading, never as "not
// tracked".
func probeCWDReach(abs string, diagnostics io.Writer) cwdVerdict {
	c, err := daemon.Dial(daemon.Handshake{Mode: daemon.ModeControl, ClientName: "cli"})
	if err != nil {
		return cwdVerdict{reach: reachNone}
	}
	defer c.Close()
	st, answer := trackedReposOf(c)
	switch answer {
	case trackedReposStartupPending:
		if startupConfiguresCWD(c.Ack.DaemonInstance, abs) {
			return cwdVerdict{reach: reachStartupScoped, startupDaemon: c.Ack.DaemonInstance}
		}
		return cwdVerdict{reach: reachStartupUnknown}
	case trackedReposIndeterminate:
		fmt.Fprintf(diagnostics,
			"[gortex] daemon did not answer within %s (a track / reload / enrichment may be holding it) — asking it anyway\n",
			daemonRoutingProbeTimeout)
		return cwdVerdict{reach: reachDaemon}
	case trackedReposUnknown:
		return cwdVerdict{reach: reachNone}
	}
	if trackedReposReach(st, abs) {
		return cwdVerdict{reach: reachDaemon}
	}
	// abs lies in no tracked repo root, which is the ordinary shape of a
	// linked worktree: the family is tracked through its main checkout and the
	// worktree is a directory the repository registry never covers. The
	// catalog binds such a path to its family's view, exactly as an MCP
	// session cwd is bound, so the daemon is still the one that answers.
	if checkoutBindsCWD(c, abs) {
		return cwdVerdict{reach: reachDaemon}
	}
	// A worktree of a tracked family that no checkout is bound to yet. The
	// query cannot be served, but the caller must not be told to track it.
	if fam, ok := linkedWorktreeAt(abs); ok {
		if repo := familyRepoIn(st, fam); repo != "" {
			// While the family's repository is still loading after a restart
			// no worktree can be bound, and reconciling would not change
			// that. The daemon answers the worktree with repo_loading, which
			// is the truthful message.
			if trackedRepoLoading(st, repo) {
				return cwdVerdict{reach: reachDaemon}
			}
			return cwdVerdict{reach: reachUnboundWorktree, family: fam, familyRepo: repo}
		}
	}
	return cwdVerdict{reach: reachNone}
}

// A startup ControlProbe speaks for the daemon, not for the caller's repo.
// Ask its scoped metadata reader for the configured root before relaying.
func startupConfiguresCWD(instance, cwd string) bool {
	if instance == "" {
		return false
	}
	deadline := time.Now().Add(daemonRoutingProbeTimeout)
	if root := startupConfiguredRoot(deadline, instance, cwd); root != "" && pathkey.HasPathPrefix(cwd, root) {
		return true
	}
	if time.Now().After(deadline) {
		return false
	}
	main := gitstate.LinkedCheckoutMain(cwd)
	if main == "" || time.Now().After(deadline) {
		return false
	}
	root := startupConfiguredRoot(deadline, instance, main)
	return root != "" && pathkey.SamePathIdentity(root, main)
}

func startupConfiguredRoot(deadline time.Time, instance, cwd string) string {
	client, err := daemon.DialToWithDeadline(daemon.SocketPath(), daemon.Handshake{
		Mode: daemon.ModeMCP, CWD: cwd, ClientName: "cli",
		Tools: cliLegacyToolSurface, ToolsMode: cliLegacyToolMode, Role: daemon.RoleOperator,
	}, deadline)
	if err != nil {
		return ""
	}
	defer client.Close()
	if client.Ack.DaemonInstance != instance {
		return ""
	}
	executor := &daemonExecutor{client: client, pinJSONDefault: true}
	data, err := executor.CallTool(context.Background(), "index_health", nil)
	if err != nil {
		return ""
	}
	var health struct {
		Status string `json:"status"`
		Phase  string `json:"phase"`
		Reason string `json:"reason"`
		Repos  []struct {
			Path  string                `json:"path"`
			State indexer.RepoLoadState `json:"state"`
		} `json:"repos"`
	}
	if json.Unmarshal(data, &health) != nil || health.Status != "loading" || health.Phase == "" || health.Reason != "" ||
		len(health.Repos) != 1 || !filepath.IsAbs(health.Repos[0].Path) {
		return ""
	}
	// Both startup dispatchers use the scoped loading frame. The runtime
	// can take over between ControlProbe and index_health, changing the
	// phase while the configured repository is still queued or running.
	repo := health.Repos[0]
	if repo.State != indexer.RepoLoadQueued && repo.State != indexer.RepoLoadRunning && repo.State != indexer.RepoLoadRebuilding {
		return ""
	}
	return repo.Path
}

// trackedRootContains reports whether p lies inside a tracked repo root.
func trackedRootContains(st daemon.StatusResponse, p string) bool {
	for _, repo := range st.TrackedRepos {
		if repo.Path != "" && pathkey.CanonicalHasPathPrefix(p, repo.Path) {
			return true
		}
	}
	return false
}

// trackedReposReach adds reverse containment to trackedRootContains: p is a
// root ABOVE tracked repos. The MCP dispatcher serves this shape
// (cmd/gortex/daemon_mcp.go cwdReachable), and the two gates answering
// differently for the same directory is a difference the user experiences as
// "the agent can query this folder but the CLI cannot".
func trackedReposReach(st daemon.StatusResponse, p string) bool {
	if trackedRootContains(st, p) {
		return true
	}
	for _, repo := range st.TrackedRepos {
		if repo.Path != "" && pathkey.CanonicalHasPathPrefix(repo.Path, p) {
			return true
		}
	}
	return false
}

// checkoutBindsCWD asks the daemon whether abs sits inside a registered
// checkout the family's shared automatic lane serves — the only shape of
// checkout the MCP dispatcher's own gate admits.
//
// file_coverage is the control-surface answer to "which graph serves this
// path", and its view block names both the checkout that owns the path and the
// kind of view that answered for it. It has to be the control surface: the tool
// surface is what this pre-flight guards, so asking it here would be circular.
//
// The verdict is probeViewServesAutomaticLane, not "the answer named a
// checkout". Those two differ for exactly the cases the dispatcher refuses — a
// live dedicated checkout, the family primary, and any checkout sitting in a
// grace or transition state — all of which carry a CheckoutID on a
// ProbeViewBase answer. Admitting them here made this pre-flight looser than
// the dispatcher's CheckoutServesCWDChecked, which is the divergence
// trackedReposReach's comment above calls a user-visible defect class. A
// dedicated checkout and the family primary are tracked repositories, so
// trackedReposReach has already admitted them before this arm runs; what this
// narrows is the registered-but-unserved checkout, whose remedy is the family
// reconcile below.
//
// A daemon too old to know the verb reports no checkout, leaving the caller
// with exactly the verdict it reached before this arm existed. A daemon too
// BUSY to answer inside the routing budget reports a binding instead: that is
// the fail-open the status probe above takes, for the same reason. Silence is
// not evidence that the worktree is unbound, and answering it with the
// reconcile remedy would be the same lie in a new place.
func checkoutBindsCWD(c *daemon.Client, abs string) bool {
	resp, err := c.ControlWithTimeout(daemon.ControlFileCoverage,
		daemon.FileCoverageParams{Path: abs}, daemonRoutingProbeTimeout)
	if daemonProbeIndeterminate(err, resp) {
		return true
	}
	if err != nil || !resp.OK {
		return false
	}
	var out daemon.FileCoverageResult
	if err := json.Unmarshal(resp.Result, &out); err != nil {
		return false
	}
	return probeViewServesAutomaticLane(out.View)
}

// worktreeFamily identifies the set of working copies a linked git worktree
// shares a git directory with.
type worktreeFamily struct {
	// mainRepo is the family's main checkout — the directory holding the
	// shared git directory. Empty when the family has none: a bare hub
	// (`git clone --bare`) owns worktrees but is nobody's working copy, so
	// there is no main checkout to name, let alone to track.
	mainRepo string
	// commonDir is the shared git directory every worktree of the family
	// resolves through. It is the family's identity, and the only handle the
	// error message has when mainRepo is empty.
	commonDir string
}

// linkedWorktreeAt describes the linked git worktree abs sits in, reporting
// false when it sits in none. A cwd is not necessarily a worktree root, so
// the nearest enclosing `.git` is what gets classified.
func linkedWorktreeAt(abs string) (worktreeFamily, bool) {
	for dir := filepath.Clean(abs); ; {
		if _, err := os.Lstat(filepath.Join(dir, ".git")); err == nil {
			info := indexer.ResolveWorktree(dir)
			if !info.IsWorktree {
				return worktreeFamily{}, false
			}
			fam := worktreeFamily{commonDir: info.GitCommonDir}
			// ResolveWorktree names a main checkout only when the shared git
			// directory is itself called `.git`; a bare hub's is not, and it
			// leaves MainRepoPath as the queried directory. A worktree is
			// never its own main checkout, so that answer is dropped.
			if info.MainRepoPath != dir {
				fam.mainRepo = info.MainRepoPath
			}
			return fam, true
		}
		parent := filepath.Dir(dir)
		if parent == dir {
			return worktreeFamily{}, false
		}
		dir = parent
	}
}

// familyRepoIn returns the tracked repository that belongs to fam, or "" when
// the daemon tracks none of the family's working copies.
//
// Membership is the shared git directory, not root containment: a family's
// tracked working copy can be its main checkout OR any sibling worktree, and
// a bare hub has no main checkout at all — a worktree is the only working
// copy such a family can ever offer.
func familyRepoIn(st daemon.StatusResponse, fam worktreeFamily) string {
	if fam.mainRepo != "" && trackedRootContains(st, fam.mainRepo) {
		return fam.mainRepo
	}
	if fam.commonDir == "" {
		return ""
	}
	for _, repo := range st.TrackedRepos {
		if repo.Path == "" {
			continue
		}
		if indexer.ResolveWorktree(repo.Path).GitCommonDir == fam.commonDir {
			return repo.Path
		}
	}
	return ""
}

// trackedFamilyRepo asks the running daemon which of fam's working copies it
// tracks. Used on the arms that have no probe verdict to hand.
func trackedFamilyRepo(fam worktreeFamily) string {
	if !daemon.IsRunning() {
		return ""
	}
	c, err := daemon.Dial(daemon.Handshake{Mode: daemon.ModeControl, ClientName: "cli"})
	if err != nil {
		return ""
	}
	defer c.Close()
	st, answer := trackedReposOf(c)
	if answer != trackedReposKnown {
		return ""
	}
	return familyRepoIn(st, fam)
}

// trackedReposAnswer is what the routing pre-flight learned about the tracked
// repositories.
type trackedReposAnswer int

const (
	// trackedReposKnown — the daemon listed its tracked repositories.
	trackedReposKnown trackedReposAnswer = iota
	// trackedReposIndeterminate — the daemon is up and did not answer inside
	// the routing budget.
	trackedReposIndeterminate
	// trackedReposUnknown — the daemon answered with an error or an unusable
	// payload.
	trackedReposUnknown
	// trackedReposStartupPending — the control socket is in its
	// pre-controller phase and cannot yet list the tracked repositories.
	trackedReposStartupPending
)

// trackedReposOf lists the repositories the daemon tracks, identity only.
//
// It asks ControlProbe first. The routing pre-flight runs ahead of every CLI
// graph query and every hook that shells out to one, and needs nothing but
// the tracked roots. ControlStatus aggregates per-repo counts, the view
// census, a stop-the-world MemStats and the controller mutex, so its latency
// follows whatever the indexer is doing: measured 0.2–2.6 s per call on the
// live daemon while it published checkout edits, against 0.2 ms for probe.
// Probe reads the config registry only; the paths it lists are the tracked
// roots status reconciles against. A daemon too old to know probe answers it
// with an error, and only then is status asked, so an older daemon keeps the
// answer it gave before.
func trackedReposOf(c *daemon.Client) (daemon.StatusResponse, trackedReposAnswer) {
	resp, err := c.ControlWithTimeout(daemon.ControlProbe, nil, daemonRoutingProbeTimeout)
	if daemonProbeIndeterminate(err, resp) {
		return daemon.StatusResponse{}, trackedReposIndeterminate
	}
	if err == nil && !resp.OK && resp.ErrorCode == daemon.ErrRepoLoading && resp.Retryable {
		return daemon.StatusResponse{}, trackedReposStartupPending
	}
	if err == nil && resp.OK {
		var probe daemon.ProbeResponse
		if json.Unmarshal(resp.Result, &probe) != nil {
			return daemon.StatusResponse{}, trackedReposUnknown
		}
		st := daemon.StatusResponse{Version: probe.Version, PID: probe.PID, Ready: probe.Ready}
		for _, repo := range probe.TrackedRepos {
			st.TrackedRepos = append(st.TrackedRepos, daemon.TrackedRepoStatus{
				Prefix: repo.Prefix, Path: repo.Path, Name: repo.Name,
				Loading: repo.State == daemon.RepoStateLoading,
			})
		}
		return st, trackedReposKnown
	}
	if err != nil {
		// The connection failed mid-request; a status on the same connection
		// would fail the same way.
		return daemon.StatusResponse{}, trackedReposUnknown
	}
	resp, err = c.ControlWithTimeout(daemon.ControlStatus, nil, daemonRoutingProbeTimeout)
	if daemonProbeIndeterminate(err, resp) {
		return daemon.StatusResponse{}, trackedReposIndeterminate
	}
	if err != nil || !resp.OK {
		return daemon.StatusResponse{}, trackedReposUnknown
	}
	var st daemon.StatusResponse
	if json.Unmarshal(resp.Result, &st) != nil {
		return daemon.StatusResponse{}, trackedReposUnknown
	}
	return st, trackedReposKnown
}

// worktreeCWDErr explains a linked git worktree the daemon cannot answer for.
// familyRepo is the family's tracked working copy, or "" when it has none.
//
// The remedy is never `gortex track <worktree>`. A linked worktree registered
// as a repository of its own is indexed a second time and stops being served
// through its family, which is what the family model exists to prevent — and
// for a bare hub, whose worktrees have no main checkout above them, naming the
// worktree would also be naming it as its own main.
func worktreeCWDErr(worktree string, fam worktreeFamily, familyRepo string) error {
	if familyRepo != "" {
		return fmt.Errorf(
			"the gortex daemon tracks %s but has not bound the worktree %s to a view yet — run `gortex repos reconcile %s` and retry",
			familyRepo, worktree, familyRepo)
	}
	remedy := fmt.Sprintf("track its main checkout with `gortex track %s`", fam.mainRepo)
	if fam.mainRepo == "" {
		remedy = fmt.Sprintf(
			"track one of the family's own worktrees with `gortex track <checkout>` (its shared git directory %s is bare, so the family has no main checkout)",
			fam.commonDir)
	}
	if !daemon.IsRunning() {
		return fmt.Errorf(
			"no gortex daemon is running — start it with `gortex daemon start --detach`, then %s; %s is served through the family, not as a repository of its own",
			remedy, worktree)
	}
	return fmt.Errorf(
		"the gortex daemon does not track the family %s is a linked worktree of — %s; the worktree is then served through it",
		worktree, remedy)
}

// checkoutsRelayPath resolves the repository path the checkout verbs relay
// through.
//
// Those verbs exist to inspect and repair the binding between a working copy
// and its family, so the cwd whose binding is what's broken must not be the
// path that decides whether they may run: the routing pre-flight would refuse
// them with the very error that recommends them, and take the diagnostic verbs
// for that state down with it. An unbound worktree relays through the tracked
// working copy of its own family instead. Nothing but the daemon route depends
// on this path — every one of these verbs names its subject explicitly or asks
// about the whole catalog.
func checkoutsRelayPath(repoPath string) string {
	abs, err := filepath.Abs(repoPath)
	if err != nil || !daemon.IsRunning() {
		return repoPath
	}
	// Only a linked worktree can take the unbound shape. Classifying that on
	// the filesystem first keeps an ordinary cwd from paying for a second
	// routing probe, and keeps a worktree the daemon DOES serve on its own
	// cwd — relaying that one away would answer it in another view.
	if _, ok := linkedWorktreeAt(abs); !ok {
		return repoPath
	}
	if v := probeCWDReach(abs, os.Stderr); v.reach == reachUnboundWorktree && v.familyRepo != "" {
		return v.familyRepo
	}
	return repoPath
}
