package hooks

import (
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/zzet/gortex/internal/agents"
	"github.com/zzet/gortex/internal/daemon"
)

// Tools-absent degradation (#2405). The PreToolUse hook hard-denies native
// Read of indexed files and redirects to Gortex MCP tools. In a session that
// was already running when Gortex was installed, those MCP tools are not
// registered — the tool list is fixed at startup — so the redirect names
// tools the session cannot call and leaves no way to read the file. Tool
// presence is proven by a positive signal: the hook observed a Gortex MCP tool
// call from the session, or the daemon reports a registered agent MCP session
// for the workspace. Only the daemon's positive report that no agent MCP
// session is registered stands enforcement down; an unanswered probe keeps it
// live. This mirrors the daemon-outage stand-down (#486) in
// daemon_degraded.go: drop to advisory guidance, surface one notice per
// session, then go quiet.

// toolsAbsentNotice is the once-per-session PreToolUse notice for a session
// that has not registered the Gortex MCP tools.
const toolsAbsentNotice = "[Gortex] Gortex MCP tools are not registered in this session — the session likely started before Gortex was installed, and restarting the session loads the tools. " +
	"Per-call graph enforcement is standing down to advisory guidance for this session. " +
	"This notice fires once per session."

// A one-event hook can exit without persisting either form of positive
// evidence. Bound how long another process can trust an earlier absence.
const toolsAbsentTTL = time.Minute

// Keep evidence separate from sessionState. Its best-effort writers can
// replace a stale snapshot even when the session lock times out.
type toolsState struct {
	// GortexMCPSeen records that the hook has observed at least one Gortex
	// MCP tool call from this session — proof the session has the Gortex
	// MCP tools registered (see tools_absent.go, #2405).
	GortexMCPSeen bool `json:"gortex_mcp_seen,omitempty"`
	// ProbeID identifies a reservation, including after a probe timeout.
	// Pending, unknown and present results all keep enforcement live.
	ProbeID string `json:"probe_id,omitempty"`
	// ToolsAbsent records that the daemon positively reported no agent MCP
	// session registered for this workspace.
	ToolsAbsent bool `json:"tools_absent,omitempty"`
	// Measure freshness from probe start, independently of retention mtime.
	// Old records without a timestamp must be revalidated.
	AbsentSince time.Time `json:"absent_since,omitzero"`
	// UnknownSince distinguishes an unanswered probe from pending or present.
	UnknownSince time.Time `json:"unknown_since,omitzero"`
	// ToolsAbsentNotified records that the tools-absent stand-down notice
	// already fired for this session, so it fires once per session rather
	// than once per tool call (see toolsAbsentNoticeOnce).
	ToolsAbsentNotified bool `json:"tools_absent_notified,omitempty"`
}

// Hash the original ID because sessionStatePath maps e.g. team/a and
// team_a to the same name. Keep the same rules for unusable IDs.
func toolsStatePath(sessionID string) string {
	base := sessionStateDir()
	if base == "" || sanitizeSessionID(sessionID) == "" {
		return ""
	}
	key := sha256.Sum256([]byte(sessionID))
	return filepath.Join(base, "mcp-tools", hex.EncodeToString(key[:])+".json")
}

var writeToolsState = agents.AtomicWriteFile

// If even the fallback marker cannot be created, retain the observation
// in this process until a locked write succeeds or session retention ends.
var pendingToolsSeen sync.Map // tools state path -> observation time

// updateToolsState reports true only for a committed callback change.
// Never replace unreadable evidence or run the callback without the lock.
func updateToolsState(sessionID string, update func(*toolsState) bool) bool {
	path := toolsStatePath(sessionID)
	if path == "" {
		return false
	}
	dir := filepath.Dir(path)
	if os.MkdirAll(dir, 0o755) != nil {
		return false
	}
	release, ok := lockStateFile(filepath.Join(dir, sessionStateLockName), sessionStateLockWait)
	if !ok {
		return false
	}
	defer release()

	// A failed observation can leave a marker without acquiring this lock.
	// Fold it into the record before allowing any cached decision or RPC
	// completion. Only retire it after persisting the positive evidence.
	marker := path + ".seen.json"
	_, local := pendingToolsSeen.Load(path)
	info, markerErr := os.Stat(marker)
	if !os.IsNotExist(markerErr) && (markerErr != nil || !info.Mode().IsRegular()) {
		return false
	}
	recoverSeen := local || markerErr == nil
	var st toolsState
	data, err := os.ReadFile(path)
	if err == nil {
		if json.Unmarshal(data, &st) != nil {
			return false
		}
	} else if !os.IsNotExist(err) {
		return false
	}
	if recoverSeen {
		st = toolsState{GortexMCPSeen: true}
	}
	changed := update(&st)
	if !changed && !recoverSeen {
		if err == nil {
			now := time.Now()
			_ = os.Chtimes(path, now, now)
		}
		return false
	}
	data, err = json.Marshal(st)
	if err != nil || writeToolsState(path, data, 0o644) != nil {
		return false
	}
	if recoverSeen {
		pendingToolsSeen.Delete(path)
		_ = os.Remove(marker)
	}
	trimStateDir(dir, path, sessionStateTTL, sessionStateHardCap)
	return changed
}

// markGortexMCPSeen records idempotently that the hook observed a Gortex MCP
// tool call from this session; a blank session id is a no-op.
func markGortexMCPSeen(sessionID string) {
	path := toolsStatePath(sessionID)
	if path == "" {
		return
	}
	alreadySeen := false
	if updateToolsState(sessionID, func(st *toolsState) bool {
		alreadySeen = st.GortexMCPSeen
		*st = toolsState{GortexMCPSeen: true}
		return !alreadySeen
	}) || alreadySeen {
		return
	}
	// Independent of both the shared lock and atomic rename. Existence
	// alone proves presence, even to a subsequent hook process.
	if err := os.WriteFile(path+".seen.json", nil, 0o644); err != nil {
		seen := time.Now()
		pendingToolsSeen.Store(path, seen)
		time.AfterFunc(sessionStateTTL, func() {
			// An older timer must not remove a newer observation.
			pendingToolsSeen.CompareAndDelete(path, seen)
		})
	}
}

// toolsRegisteredProbeFn is the seam tests stub to avoid a live daemon.
var toolsRegisteredProbeFn = toolsRegisteredViaDaemon

// An unanswered probe or ambiguous workspace keeps enforcement live.
func toolsRegisteredViaDaemon(cwd string) (present, known bool) {
	var resp daemon.StatusResponse
	if err := controlRoundTrip(daemon.ControlStatus, daemon.StatusParams{}, &resp, time.Second); err != nil {
		return false, false
	}
	return toolsRegisteredInStatus(resp, cwd)
}

func toolsRegisteredInStatus(resp daemon.StatusResponse, cwd string) (present, known bool) {
	if resp.Sessions > len(resp.MCPSessions) {
		return false, false
	}
	for _, row := range resp.MCPSessions {
		if strings.TrimSpace(row.ClientName) == "" {
			return false, false
		}
		if !agentLikeClientName(row.ClientName) {
			continue
		}
		// Effective CWD can move between sibling directories in one repo.
		// Disregard a row only if both directories resolve to distinct
		// tracked workspaces. Missing or stale paths prove nothing.
		a, b := canonicalWorkspacePath(row.Cwd), canonicalWorkspacePath(cwd)
		if a == "" || b == "" {
			return false, false
		}
		if workspacePathsOverlap(a, b) {
			return true, true
		}
		var foundA, foundB bool
		for _, repo := range resp.TrackedRepos {
			root := canonicalWorkspacePath(repo.Path)
			if root == "" {
				return false, false
			}
			inA, inB := pathWithinWorkspace(root, a), pathWithinWorkspace(root, b)
			if inA && inB {
				return true, true
			}
			foundA = foundA || inA
			foundB = foundB || inB
		}
		if !foundA || !foundB {
			return false, false
		}
	}
	return false, true
}

func canonicalWorkspacePath(path string) string {
	if !filepath.IsAbs(path) {
		return ""
	}
	resolved, err := filepath.EvalSymlinks(path)
	if err != nil {
		return ""
	}
	return resolved
}

// agentLikeClientName reports whether a status row's client name looks like an
// agent proxy rather than one of Gortex's internal clients (gortex-hook,
// gortex-hook-sessionstart, cli, init-doctor, doctor-legacy-census).
// The Streamable HTTP bridge registers real MCP sessions as "http".
func agentLikeClientName(name string) bool {
	if name == "" || name == "cli" || name == "repos" {
		return false
	}
	if strings.HasPrefix(name, "cli-") || strings.HasPrefix(name, "gortex-") {
		return false
	}
	return !strings.Contains(name, "doctor")
}

// The inputs are canonical absolute paths. Compare whole components.
func workspacePathsOverlap(a, b string) bool {
	return pathWithinWorkspace(a, b) || pathWithinWorkspace(b, a)
}

// Re-probe after toolsAbsentTTL on confirmed absence or an unanswered probe.
// Only confirmed absence stands enforcement down. Pending and present
// reservations last until eviction (24h inactivity, 128 records). Failed
// reservations issue no RPC. Each new reservation gets a fresh ID so an
// older reply cannot commit.
// Release the tools lock before the RPC
// (its timeout exceeds sessionStateLockWait). Concurrent denies stay enforced
// while the answer is pending. An observation during the RPC always wins.
func sessionToolsAbsent(sessionID, cwd string) bool {
	var absent bool
	var probeID string
	reserved := updateToolsState(sessionID, func(st *toolsState) bool {
		if st.GortexMCPSeen {
			return false
		}
		if st.ToolsAbsent {
			if age := time.Since(st.AbsentSince); age >= 0 && age < toolsAbsentTTL {
				absent = true
				return false
			}
		} else if st.ProbeID != "" {
			if st.UnknownSince.IsZero() {
				return false // pending or present
			}
			if age := time.Since(st.UnknownSince); age >= 0 && age < toolsAbsentTTL {
				return false
			}
		}
		probeID = rand.Text()
		// Retire the stale result before unlocking, preserving notice deduplication.
		*st = toolsState{ProbeID: probeID, ToolsAbsentNotified: st.ToolsAbsentNotified}
		return true
	})
	if !reserved {
		return absent
	}
	started := time.Now()
	present, known := toolsRegisteredProbeFn(cwd)
	if known && present {
		return false
	}
	committed := updateToolsState(sessionID, func(st *toolsState) bool {
		if st.GortexMCPSeen || st.ProbeID != probeID {
			return false
		}
		if !known {
			st.UnknownSince = started
			return true
		}
		if time.Since(started) >= toolsAbsentTTL {
			return false
		}
		st.ToolsAbsent = true
		st.AbsentSince = started
		st.UnknownSince = time.Time{}
		return true
	})
	return known && committed
}

func toolsAbsentNoticeOnce(sessionID string) string {
	if updateToolsState(sessionID, func(st *toolsState) bool {
		if !st.ToolsAbsent || st.GortexMCPSeen || st.ToolsAbsentNotified {
			return false
		}
		st.ToolsAbsentNotified = true
		return true
	}) {
		return toolsAbsentNotice
	}
	return ""
}
