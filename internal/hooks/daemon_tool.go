package hooks

import (
	"encoding/json"
	"sync"
	"time"

	"github.com/zzet/gortex/internal/daemon"
)

// hookCWD carries the working directory of the in-flight hook invocation so the
// daemon-socket fallback in callServerTool can scope its tools/call handshake to
// the right workspace. A hook binary is single-shot — it reads one stdin
// payload, handles one event, and exits — so a package-level value set once at
// dispatch entry is race-free in production; tests set-and-restore it. The
// mutex is only for tidiness under `go test -race`, where several dispatchers
// run in one process.
var (
	hookCWDMu sync.RWMutex
	hookCWD   string
)

// setHookCWD records the payload CWD for the current hook invocation. Pass ""
// to clear it (dispatchers defer a clear so a value never leaks across the
// sequential tests sharing one process).
func setHookCWD(cwd string) {
	hookCWDMu.Lock()
	hookCWD = cwd
	hookCWDMu.Unlock()
}

// loadHookCWD returns the CWD recorded for the current hook invocation, or ""
// when none was set (the pure-HTTP unit tests, or a dispatcher that opted out
// of the socket fallback).
func loadHookCWD() string {
	hookCWDMu.RLock()
	defer hookCWDMu.RUnlock()
	return hookCWD
}

// callServerToolDaemonFn is the seam production uses to reach the daemon over
// its unix socket; tests swap it so a hook never touches a real daemon. It
// returns the first text content block of the tools/call answer ("" when the
// daemon answered with a tool error or an unusable shape) and whether the
// daemon was reached: its dial and handshake succeeded and a response frame
// was read, whatever that frame said. A failed dial and a tool error both
// yield "", so reached is the only way a caller can tell an unreachable
// bridge from a busy daemon.
var callServerToolDaemonFn = callServerToolViaDaemon

// callServerToolTimeout bounds the whole daemon round-trip (dial + handshake +
// tools/call) per call, so a wedged daemon can never stall a Stop / subagent
// hook past the host's own hook timeout. A hook deadline (beginStopDeadline)
// shortens it further.
const callServerToolTimeout = 5 * time.Second

// stopHookBudget is how long a Stop hook may take from its start to its exit,
// whatever the daemon does. A var so tests can shrink it.
var stopHookBudget = 4 * time.Second

// stopHookTailReserve is the part of stopHookBudget kept back from the daemon
// calls for what runs after the briefing is built: the repeat gate's lock
// wait, the reachability probe the effectiveness log takes (daemon.IsRunning
// dials for up to 200 ms), and writing the JSON before exit.
const stopHookTailReserve = stopReportLockWait + 200*time.Millisecond + 100*time.Millisecond

// hookCallMinBudget is the least time worth starting a call with. Below it a
// call is skipped: it could not finish anyway.
const hookCallMinBudget = 25 * time.Millisecond

// The deadline of the in-flight hook invocation, set like hookCWD: once per
// single-shot hook process, at entry. cut records that a call was skipped or
// abandoned because the deadline was reached, so the briefing can say that
// some of its sections are missing rather than clean.
var (
	hookDeadlineMu  sync.Mutex
	hookDeadlineAt  time.Time
	hookDeadlineCut bool
)

// beginStopDeadline sets the daemon-call deadline of a Stop hook that started
// at started, unless an outer entry point already set one, and returns the
// function that clears what it set. Every call through callServerTool after
// this shares one absolute deadline: dial, handshake, exchange and the HTTP
// fallback alike.
func beginStopDeadline(started time.Time) (end func()) {
	hookDeadlineMu.Lock()
	defer hookDeadlineMu.Unlock()
	if !hookDeadlineAt.IsZero() {
		return func() {}
	}
	hookDeadlineAt = started.Add(stopHookBudget - stopHookTailReserve)
	hookDeadlineCut = false
	return func() {
		hookDeadlineMu.Lock()
		hookDeadlineAt = time.Time{}
		hookDeadlineCut = false
		hookDeadlineMu.Unlock()
	}
}

// hookDeadline returns the deadline of the in-flight hook, or the zero time
// when none is set.
func hookDeadline() time.Time {
	hookDeadlineMu.Lock()
	defer hookDeadlineMu.Unlock()
	return hookDeadlineAt
}

// markHookDeadlineCut records that a call lost its result to the deadline.
func markHookDeadlineCut() {
	hookDeadlineMu.Lock()
	hookDeadlineCut = true
	hookDeadlineMu.Unlock()
}

// hookDeadlineWasCut reports whether any call lost its result to the deadline.
func hookDeadlineWasCut() bool {
	hookDeadlineMu.Lock()
	defer hookDeadlineMu.Unlock()
	return hookDeadlineCut
}

// hookCallDeadline returns the absolute deadline for one call allowed at most
// perCall: now+perCall, or the hook deadline when that comes first.
func hookCallDeadline(perCall time.Duration) time.Time {
	deadline := time.Now().Add(perCall)
	if hook := hookDeadline(); !hook.IsZero() && hook.Before(deadline) {
		return hook
	}
	return deadline
}

const (
	// hookInternalToolSurface must impose no restriction, because the hooks
	// call several tools that are not in the `core` preset: contracts
	// (renderContractMismatches), explain_change_impact (ownedRisk),
	// get_symbol_history (renderSymbolHistory), and feedback.
	//
	// Under a restricted preset those tools are held out of the underlying
	// MCP server until something promotes them, so a tools/call by name comes
	// back "tool not found" and the hook — which treats every failure as an
	// unreachable bridge — silently renders nothing. That is how the Stop
	// briefing's contracts section and the PreCompact churn section came to be
	// dead in the default posture without anyone noticing.
	//
	// "full" resolves to a nil policy (no allow-set, nothing deferred or
	// hidden), so it costs nothing here: a hook dispatches by name and never
	// reads tools/list, so a wide surface carries no payload.
	hookInternalToolSurface = "full"
	hookInternalToolMode    = "defer"
)

// hookMCPHandshake explicitly selects the compatibility surface used by hook
// internals. Hooks call canonical implementation tools such as
// get_file_summary and detect_changes; they are not an agent session and must
// not inherit the compact named-client default, nor an agent-sized preset that
// would silence the tools listed above.
func hookMCPHandshake(cwd string) daemon.Handshake {
	return daemon.Handshake{
		Mode:       daemon.ModeMCP,
		ClientName: "gortex-hook",
		CWD:        cwd,
		Tools:      hookInternalToolSurface,
		ToolsMode:  hookInternalToolMode,
		Role:       daemon.RoleHook,
	}
}

// callServerToolViaDaemon runs one MCP tools/call against the local daemon over
// its AF_UNIX socket and returns the first text content block, or "" on any
// error, and whether the daemon was reached. reached is true once the dial
// and handshake succeeded and a response frame was read, whatever it said: a
// tool error, which parseToolCallText folds into "", counts as much as an
// answer, because something is listening. It is false only when nothing
// answered — the dial failed, or the connection broke before a frame arrived.
// cwd scopes the handshake to the caller's workspace so tools that read the
// working tree (detect_changes) or the active project (analyze) resolve the
// right repo. Mirrors fileIndexedViaDaemon's transport; kept separate so the
// file-indexed probe stays a tight count-only path.
func callServerToolViaDaemon(cwd, name string, args map[string]any) (raw string, reached bool) {
	if args == nil {
		args = map[string]any{}
	}
	// One absolute deadline for the connect, the handshake and the exchange.
	// Without it the handshake alone could wait ControlHandshakeTimeout
	// before the per-call timeout even started.
	deadline := hookCallDeadline(callServerToolTimeout)
	if time.Until(deadline) < hookCallMinBudget {
		return "", false
	}
	client, err := daemon.DialToWithDeadline(daemon.SocketPath(), hookMCPHandshake(cwd), deadline)
	if err != nil {
		return "", false
	}
	defer client.Close()
	_ = client.Conn.SetDeadline(deadline)

	frame, err := json.Marshal(map[string]any{
		"jsonrpc": "2.0",
		"id":      1,
		"method":  "tools/call",
		"params": map[string]any{
			"name":      name,
			"arguments": args,
		},
	})
	if err != nil {
		return "", false
	}
	if err := client.WriteMCPFrame(frame); err != nil {
		return "", false
	}
	resp, err := client.ReadMCPFrame()
	if err != nil {
		return "", false
	}
	return parseToolCallText(resp), true
}

// parseToolCallText unwraps a tools/call JSON-RPC response to the first content
// block's text. Returns "" on a tool error or a shape mismatch; the caller
// tells that from an unreachable bridge by callServerToolViaDaemon's reached,
// not by the text.
func parseToolCallText(resp []byte) string {
	var rpc struct {
		Result struct {
			Content []struct {
				Text string `json:"text"`
			} `json:"content"`
			IsError bool `json:"isError"`
		} `json:"result"`
	}
	if err := json.Unmarshal(resp, &rpc); err != nil {
		return ""
	}
	if rpc.Result.IsError || len(rpc.Result.Content) == 0 {
		return ""
	}
	return rpc.Result.Content[0].Text
}
