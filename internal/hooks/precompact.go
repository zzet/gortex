package hooks

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"sort"
	"strings"
	"sync/atomic"
	"time"

	"github.com/zzet/gortex/internal/textsafe"
)

// PreCompactInput is the JSON structure Claude Code sends to PreCompact hooks.
// Fields that aren't used here are still included so future logic can branch
// on the trigger ("auto" vs "manual") or respect custom_instructions.
type PreCompactInput struct {
	HookEventName      string `json:"hook_event_name"`
	SessionID          string `json:"session_id"`
	TranscriptPath     string `json:"transcript_path"`
	CWD                string `json:"cwd"`
	Trigger            string `json:"trigger"`
	CustomInstructions string `json:"custom_instructions"`
}

// compactionReinjectionAdvisory is the load-bearing half of the post-compaction
// block. Claude Code rebuilds the window from the summary, the most recent
// exchanges, and up to five recently-read files, which it re-reads from disk and
// re-injects as system-reminder blocks. That path calls the Read tool directly,
// so no PreToolUse hook sees it and none of Gortex's redirects apply: the agent
// wakes up holding raw whole-file content it never asked for. Telling it so is
// what stops it paying for the same bytes twice.
const compactionReinjectionAdvisory = "This session was just compacted. Claude Code rebuilt the context window from " +
	"the summary, the most recent exchanges, and up to five recently-read files — re-read from disk and " +
	"re-injected as `system-reminder` blocks. That content is already in context and did not pass through " +
	"Gortex, so re-reading those files buys nothing and pays for the same bytes twice.\n\n" +
	"Continue with Gortex: call `explore` for the task, then inspect with `search`, `read`, `relations`, " +
	"or `trace`. Do not re-read indexed files.\n\n"

// runPreCompact handles a PreCompact hook invocation given the raw stdin bytes
// already read by the dispatcher.
//
// It deliberately emits nothing. PreCompact has no context-injection contract in
// Claude Code: its documented output is a top-level `decision: "block"` (or exit
// code 2), both of which *block compaction* — and `hookSpecificOutput.additionalContext`
// is honoured only for SessionStart, Setup, SubagentStart, the tool events, Stop
// and SubagentStop. PreCompact is not on that list, and its stdout is not one of
// the three events (UserPromptSubmit, UserPromptExpansion, SessionStart) whose
// plain stdout becomes context. A briefing emitted here therefore never reaches
// the model, whatever shape it takes.
//
// The orientation snapshot is delivered instead by SessionStart with
// source="compact", which does honour additionalContext and fires once the new
// context window has been built. See buildCompactionBriefing and runSessionStart.
//
// The event is still handled so hook-effectiveness telemetry records the
// compaction, and so there is a place to hang a future PreCompact decision.
// It never blocks compaction.
func runPreCompact(data []byte, _ int) {
	started := time.Now()
	var input PreCompactInput
	if err := json.Unmarshal(data, &input); err != nil {
		return
	}
	if input.HookEventName != "PreCompact" {
		return
	}
	logHookEffectiveness("PreCompact", false, daemonReachableFn(), 0, time.Since(started))
}

// buildCompactionBriefing renders the post-compaction orientation block that
// SessionStart(source="compact") injects.
//
// Unlike the rest of the briefing surface it always returns something: the
// re-injection advisory costs no daemon call and is the most valuable half of
// the block, so an unreachable bridge degrades to advisory-only rather than to
// silence.
func buildCompactionBriefing(port int) string {
	var sb strings.Builder
	sb.WriteString("\n## Gortex Post-Compaction Snapshot\n\n")
	sb.WriteString(compactionReinjectionAdvisory)

	stats := callServerTool(port, "graph_stats", nil)
	if stats == "" {
		// No bridge => the advisory above is the whole value.
		return sb.String()
	}

	if summary := renderStatsSummary(stats); summary != "" {
		sb.WriteString("**Index:** ")
		sb.WriteString(summary)
		sb.WriteString("\n\n")
	}

	if churn := renderSymbolHistory(port); churn != "" {
		// Not session-scoped: get_symbol_history reads the process-global
		// Server.symHistory, which every client of a shared daemon writes to.
		sb.WriteString("### Recently Modified Symbols (Gortex-tracked edits on this daemon, all clients)\n\n")
		sb.WriteString(churn)
		sb.WriteString("\n")
	}

	if hot := renderHotspots(port); hot != "" {
		sb.WriteString("### Top Hotspots (highest fan-in/out — likely load-bearing)\n\n")
		sb.WriteString(hot)
		sb.WriteString("\n")
	}

	if fb := renderFeedback(port); fb != "" {
		sb.WriteString("### Feedback-Ranked Symbols (most useful in past tasks)\n\n")
		sb.WriteString(fb)
		sb.WriteString("\n")
	}

	sb.WriteString("_End of Gortex snapshot._\n")
	return sb.String()
}

// renderStatsSummary produces one-line "nodes=X edges=Y languages=a,b,c".
func renderStatsSummary(raw string) string {
	var stats struct {
		TotalNodes int            `json:"total_nodes"`
		TotalEdges int            `json:"total_edges"`
		ByLanguage map[string]int `json:"by_language"`
	}
	if err := json.Unmarshal([]byte(raw), &stats); err != nil {
		return ""
	}

	// Pick the 3 most-represented languages.
	type langCount struct {
		name string
		n    int
	}
	var langs []langCount
	for k, v := range stats.ByLanguage {
		langs = append(langs, langCount{k, v})
	}
	sort.Slice(langs, func(i, j int) bool { return langs[i].n > langs[j].n })
	if len(langs) > 3 {
		langs = langs[:3]
	}
	var names []string
	for _, l := range langs {
		names = append(names, l.name)
	}

	return fmt.Sprintf("%d nodes, %d edges, languages: %s",
		stats.TotalNodes, stats.TotalEdges, strings.Join(names, ", "))
}

// renderSymbolHistory lists the top modified symbols (compact text).
func renderSymbolHistory(port int) string {
	raw := callServerTool(port, "get_symbol_history", nil)
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return ""
	}
	return inertRows(raw, 10)
}

// renderHotspots returns the top hotspots from the analyze tool.
func renderHotspots(port int) string {
	raw := callServerTool(port, "analyze", map[string]any{
		"kind": "hotspots",
	})
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return ""
	}
	return inertRows(raw, 8)
}

// renderFeedback returns the most-useful symbols from past sessions.
func renderFeedback(port int) string {
	raw := callServerTool(port, "feedback", map[string]any{
		"action": "query",
		"top_n":  5,
	})
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return ""
	}
	return inertRows(raw, 8)
}

// inertRows renders a tool's structured JSON answer as one inert line per
// item: each repo-derived value is sanitised on its own, before the item is
// joined into a line, so a newline inside a name cannot start a new line. Text
// that is not a JSON list of objects falls back to inertLines.
func inertRows(raw string, max int) string {
	var v any
	if err := json.Unmarshal([]byte(raw), &v); err != nil {
		return inertLines(raw, max)
	}
	rows := jsonRows(v)
	if len(rows) == 0 {
		return inertLines(raw, max)
	}
	if len(rows) > max {
		rows = rows[:max]
	}
	var sb strings.Builder
	for _, row := range rows {
		keys := make([]string, 0, len(row))
		for k, val := range row {
			switch val.(type) {
			case string, float64, bool:
				keys = append(keys, k)
			}
		}
		sort.Strings(keys)
		for i, k := range keys {
			if i > 0 {
				sb.WriteString(" ")
			}
			sb.WriteString(textsafe.InlineLabel(k, 40))
			sb.WriteString("=")
			sb.WriteString(textsafe.InlineLabel(fmt.Sprint(row[k]), 200))
		}
		sb.WriteString("\n")
	}
	return sb.String()
}

// jsonRows finds the list of objects in a decoded tool answer: the value
// itself, or the first (by key order) list of objects inside an object.
func jsonRows(v any) []map[string]any {
	collect := func(list []any) []map[string]any {
		var out []map[string]any
		for _, e := range list {
			if m, ok := e.(map[string]any); ok {
				out = append(out, m)
			}
		}
		return out
	}
	switch t := v.(type) {
	case []any:
		return collect(t)
	case map[string]any:
		keys := make([]string, 0, len(t))
		for k := range t {
			keys = append(keys, k)
		}
		sort.Strings(keys)
		for _, k := range keys {
			if list, ok := t[k].([]any); ok {
				if rows := collect(list); len(rows) > 0 {
					return rows
				}
			}
		}
	}
	return nil
}

// inertText renders multi-line tool text one inert line at a time: each line
// loses control, bidi and invisible characters and backticks and is bounded to
// width runes. Lines already split from the tool's text stay lines; a hostile
// name cannot add formatting to them.
func inertText(s string, width int) string {
	lines := strings.Split(strings.TrimRight(s, "\n"), "\n")
	for i, l := range lines {
		lines[i] = textsafe.InlineLabel(l, width)
	}
	return strings.Join(lines, "\n") + "\n"
}

// inertLines is cappedLines for compact tool text that quotes repo-derived
// symbol names: each line is rendered as one bounded, inert line.
func inertLines(s string, max int) string {
	lines := strings.Split(strings.TrimRight(cappedLines(s, max), "\n"), "\n")
	for i, l := range lines {
		lines[i] = textsafe.InlineLabel(l, 300)
	}
	return strings.Join(lines, "\n") + "\n"
}

// cappedLines returns the first `max` lines of s, joined with newlines.
func cappedLines(s string, max int) string {
	lines := strings.Split(s, "\n")
	if len(lines) > max {
		lines = lines[:max]
	}
	return strings.Join(lines, "\n") + "\n"
}

// cappedText caps s by line count first and then by bytes, so a single
// enormous line — a JSON payload from a tool that ignored `compact` — cannot
// blow the briefing budget. cappedLines alone counts newlines, which bounds
// nothing when the whole payload is one line. The byte cut lands on a line
// boundary when one exists inside the budget.
func cappedText(s string, maxLines, maxBytes int) string {
	out := cappedLines(s, maxLines)
	if maxBytes <= 0 || len(out) <= maxBytes {
		return out
	}
	cut := out[:maxBytes]
	if nl := strings.LastIndexByte(cut, '\n'); nl > 0 {
		cut = cut[:nl]
	}
	return cut + "\n… truncated …\n"
}

// callServerTool resolves a Gortex tool call for a hook handler and returns
// "" on any error so callers degrade silently. See callServerToolReach for
// how the call is carried and for the reachability verdict a caller that
// reports a stalled daemon needs instead. Under a hook deadline
// (beginStopDeadline) the call returns by that deadline whatever the
// transports do.
func callServerTool(port int, name string, args map[string]any) string {
	if !hookDeadline().IsZero() {
		raw, _, _ := callServerToolWithin(port, name, args, callServerToolTimeout)
		return raw
	}
	raw, _ := callServerToolReach(port, name, args)
	return raw
}

// callServerToolDialFn is the TCP dialer callServerToolHTTP uses; tests swap
// it to simulate slow dial refusals past detectChangesBudget without needing a
// packet-dropping firewall.
var callServerToolDialFn = (&net.Dialer{}).DialContext

// callProbe tracks transport progress inside callServerToolReachCtx so
// callServerToolWithin can tell a slow failed/pending TCP dial apart from a
// connected daemon that stalled before answering.
type callProbe struct {
	inHTTP        atomic.Bool
	dialConnected atomic.Bool
}

// callServerToolReach resolves a Gortex tool call for a hook handler and
// reports whether a daemon was reached. Live hook invocations carry a CWD and
// use the daemon's default AF_UNIX socket first; the optional HTTP REST surface
// is a compatibility fallback for older integrations and focused tests. It
// returns "" on any error so callers degrade silently.
//
// The socket fallback is gated on a set hookCWD (see setHookCWD): the pure-HTTP
// unit tests never set it, so they keep their existing "no bridge" semantics,
// while a live hook process — which sets hookCWD from the payload — reaches a
// normally-running daemon that only listens on the socket.
//
// reached is true once a transport got an answer — the daemon socket read a
// response frame, or an HTTP response arrived — whatever it said: a tool
// error or a non-200 counts, since something is listening. It is false only
// when no transport did — every dial was refused, every connection dropped —
// which is what an unreachable bridge looks like, however long the failure
// took. It is not inferred from the reply's timing: a refused dial can
// outlast a briefing's whole budget (#2250).
//
// The daemon socket is tried first and is authoritative: when it answers
// with nothing usable — it refuses a wait_deadline that passed before it took
// the call up — the call ends there, reached, instead of falling through to
// the HTTP port, which nothing usually listens on in a live session, whose
// silence would then read as an unreachable bridge. Only an unreachable
// socket falls through to HTTP.
func callServerToolReach(port int, name string, args map[string]any) (raw string, reached bool) {
	return callServerToolReachCtx(context.Background(), port, name, args, loadHookCWD(), callServerToolDaemonFn, callServerToolDialFn, nil)
}

func callServerToolReachCtx(
	ctx context.Context,
	port int,
	name string,
	args map[string]any,
	cwd string,
	daemonFn func(string, string, map[string]any) (raw string, reached bool),
	dialFn func(context.Context, string, string) (net.Conn, error),
	probe *callProbe,
) (raw string, reached bool) {
	if cwd != "" {
		if raw, socketReached := daemonFn(cwd, name, args); raw != "" || socketReached {
			// Answered, with text or with nothing usable: either way the
			// daemon's answer stands (see callServerToolReach).
			return raw, true
		}
	}
	if probe != nil {
		probe.inHTTP.Store(true)
	}
	return callServerToolHTTPCtx(ctx, port, name, args, dialFn, probe)
}

// toolReply is one resolved tool call: the text a daemon answered with, and
// whether a daemon answered at all.
type toolReply struct {
	raw     string
	reached bool
}

// callServerToolWithin is callServerTool bounded by timeout. answered is false
// when a connected HTTP call or an in-flight daemon socket call did not return
// in time: the bridge is reachable but busy, which a briefing reports instead
// of folding it into the silence of an unreachable bridge. If the timeout fires
// while the HTTP fallback has still not established a TCP connection, no
// listener accepted the call, so it resolves as unreachable (answered=true,
// reached=false). reached is callServerToolReach's verdict, and false whenever
// answered is, since an abandoned call says nothing. The abandoned call ends
// with the hook process.
//
// A hook deadline that comes before timeout bounds the call instead, and skips
// it when too little is left; either way the loss is recorded for the briefing.
func callServerToolWithin(port int, name string, args map[string]any, timeout time.Duration) (raw string, answered, reached bool) {
	byDeadline := false
	deadline := hookDeadline()
	if !deadline.IsZero() {
		left := time.Until(deadline)
		if left < hookCallMinBudget {
			markHookDeadlineCut()
			return "", false, false
		}
		if left < timeout {
			timeout, byDeadline = left, true
		}
	}
	ctx, cancel := context.WithCancel(context.Background())
	cwd := loadHookCWD()
	daemonFn := callServerToolDaemonFn
	dialFn := callServerToolDialFn
	var probe callProbe

	done := make(chan toolReply, 1)
	go func() {
		raw, reached := callServerToolReachCtx(ctx, port, name, args, cwd, daemonFn, dialFn, &probe)
		done <- toolReply{raw: raw, reached: reached}
	}()
	timer := time.NewTimer(timeout)
	defer timer.Stop()
	select {
	case reply := <-done:
		cancel()
		if byDeadline && !reply.reached && time.Until(deadline) < hookCallMinBudget {
			// The socket call ended at the same deadline just before the timer.
			markHookDeadlineCut()
			return "", false, false
		}
		return reply.raw, true, reply.reached
	case <-timer.C:
		if byDeadline {
			markHookDeadlineCut()
		}
		unreached := probe.inHTTP.Load() && !probe.dialConnected.Load()
		cancel()
		if unreached {
			return "", true, false
		}
		return "", false, false
	}
}

// callServerToolHTTP issues a POST /v1/tools/{name} against the server and
// returns the text content from the first response block, and whether the
// server answered at all. reached is true once any HTTP response has arrived,
// whatever its status or body: something is listening on the port. It is false
// only when the request failed before that (server unreachable, connection
// dropped). The text is empty on any error (server unreachable, non-200,
// missing content).
func callServerToolHTTP(port int, name string, args map[string]any) (raw string, reached bool) {
	return callServerToolHTTPCtx(context.Background(), port, name, args, callServerToolDialFn, nil)
}

func callServerToolHTTPCtx(
	ctx context.Context,
	port int,
	name string,
	args map[string]any,
	dialFn func(context.Context, string, string) (net.Conn, error),
	probe *callProbe,
) (raw string, reached bool) {
	if args == nil {
		args = map[string]any{}
	}
	body, err := json.Marshal(map[string]any{"arguments": args})
	if err != nil {
		return "", false
	}
	if dialFn == nil {
		dialFn = (&net.Dialer{}).DialContext
	}
	transport := &http.Transport{
		DisableKeepAlives: true,
		DialContext: func(dialCtx context.Context, network, addr string) (net.Conn, error) {
			conn, err := dialFn(dialCtx, network, addr)
			if err == nil && probe != nil {
				probe.dialConnected.Store(true)
			}
			return conn, err
		},
	}
	defer transport.CloseIdleConnections()

	client := &http.Client{
		Timeout:   2 * time.Second,
		Transport: transport,
	}
	url := fmt.Sprintf("http://localhost:%d/v1/tools/%s", port, name)
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, url, bytes.NewReader(body))
	if err != nil {
		return "", false
	}
	req.Header.Set("Content-Type", "application/json")
	resp, err := client.Do(req)
	if err != nil {
		return "", false
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return "", true
	}

	respBody, err := io.ReadAll(resp.Body)
	if err != nil {
		return "", true
	}

	var parsed struct {
		Content []struct {
			Type string `json:"type"`
			Text string `json:"text"`
		} `json:"content"`
		IsError bool `json:"isError"`
	}
	if err := json.Unmarshal(respBody, &parsed); err != nil {
		return "", true
	}
	if parsed.IsError || len(parsed.Content) == 0 {
		return "", true
	}
	return parsed.Content[0].Text, true
}
