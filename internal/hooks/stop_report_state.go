package hooks

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"github.com/gofrs/flock"

	"github.com/zzet/gortex/internal/platform"
)

// StopDiagnosticsEnvVar turns the end-of-turn diagnostics briefing off. The
// Stop hook keeps running for everything else it does: the per-turn
// localization state reset and the claim check.
const StopDiagnosticsEnvVar = "GORTEX_HOOK_STOP_DIAGNOSTICS"

// StopDiagnosticsDisabled reports whether this process's environment opts out
// of the Stop diagnostics briefing.
func StopDiagnosticsDisabled() bool {
	return IsStopDiagnosticsOff(os.Getenv(StopDiagnosticsEnvVar))
}

// IsStopDiagnosticsOff reports whether value, as set for StopDiagnosticsEnvVar,
// turns the briefing off: off, 0, false or no.
func IsStopDiagnosticsOff(value string) bool {
	switch strings.ToLower(strings.TrimSpace(value)) {
	case "off", "0", "false", "no":
		return true
	}
	return false
}

// stopReportState is what the repeat gate remembers about the last report a
// session was given: the body, the last completed hunk check and the last
// contract section. Keys are order-insensitive digests, so a report whose lines
// merely come back in another order still counts as the same report.
type stopReportState struct {
	BodyKey         string `json:"body_key,omitempty"`
	HunksKey        string `json:"hunks_key,omitempty"`
	ContractsKey    string `json:"contracts_key,omitempty"`
	UpdatedUnixNano int64  `json:"updated_unix_nano,omitempty"`
}

const (
	// stopReportDirName keeps the gate's files out of the session-state
	// directory proper, whose file cap they would otherwise share.
	stopReportDirName = "stop-report"
	// stopReportLockName serializes the gate's read-compare-write across
	// processes: two Stop entries installed for one session (user and project
	// settings) run at the same time, and only one of them may emit. It is
	// not a .json file, so trimStateDir never prunes it.
	stopReportLockName = ".stop-report.lock"
	// stopReportLockWait bounds the wait for that lock. The gate fails open:
	// past the wait, the report is emitted rather than lost.
	stopReportLockWait = 100 * time.Millisecond
	// stateLockDelay is how often a wait for a state lock tries it again.
	stateLockDelay = 2 * time.Millisecond
)

// stopReportPath returns the gate's state file for a session, or "" when the
// session cannot be identified or no state directory is available.
func stopReportPath(sessionID string) string {
	safe := sanitizeSessionID(sessionID)
	if safe == "" {
		return ""
	}
	dir := sessionStateDir()
	if dir == "" {
		return ""
	}
	return filepath.Join(dir, stopReportDirName, safe+".json")
}

// gateStopReport returns the briefing to emit for report, given what this
// session was shown before:
//   - nothing, when no section changed;
//   - no contract section, when only the body or hunks changed, so
//     repo-wide contract findings are shown once until they change;
//   - the whole report otherwise.
//
// An empty report clears the record without taking the lock, so the same
// change made again after a commit is reported again. A session without an ID, or any state I/O
// failure, gets the whole report: the gate may only ever remove a repeat.
func gateStopReport(sessionID string, report stopReport) string {
	path := stopReportPath(sessionID)
	if path == "" {
		return report.text()
	}
	if report.Body == "" {
		// No lock: a remove racing a concurrent write can only make the next
		// report emit again, which is the direction the gate must fail in.
		// Waiting on the lock and giving up would keep the old record, and a
		// later identical report would then be suppressed — lost.
		_ = os.Remove(path)
		return ""
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return report.text()
	}
	release, ok := lockStopReportDir(filepath.Dir(path))
	if !ok {
		return report.text()
	}
	defer release()

	prev := loadStopReportState(path)
	next := stopReportState{BodyKey: linesKey(report.Body, report.Checks), ContractsKey: linesKey(report.Contracts)}
	// A missed hunk deadline isn't a change. Keep the last complete key so
	// neither the timeout nor recovery repeats an otherwise identical report.
	if report.Hunks.timedOut {
		next.HunksKey = prev.HunksKey
	} else {
		next.HunksKey = linesKey(report.Hunks.text)
	}
	if next.BodyKey == prev.BodyKey && next.HunksKey == prev.HunksKey && next.ContractsKey == prev.ContractsKey {
		return ""
	}
	if !saveStopReportState(path, next) {
		return report.text()
	}
	if report.Contracts != "" && next.ContractsKey == prev.ContractsKey {
		report.Contracts = ""
	}
	return report.text()
}

// linesKey digests text as a set of lines: blank lines are dropped and the
// rest sorted, so a reordering is not a change. Empty text has an empty key.
func linesKey(parts ...string) string {
	var lines []string
	for _, part := range parts {
		for line := range strings.SplitSeq(part, "\n") {
			if line = strings.TrimSpace(line); line != "" {
				lines = append(lines, line)
			}
		}
	}
	if len(lines) == 0 {
		return ""
	}
	sort.Strings(lines)
	sum := sha256.Sum256([]byte(strings.Join(lines, "\n")))
	return hex.EncodeToString(sum[:])
}

// lockStopReportDir takes the gate's cross-process lock for dir within
// stopReportLockWait and returns its release; ok is false when it could not.
func lockStopReportDir(dir string) (release func(), ok bool) {
	return lockStateFile(filepath.Join(dir, stopReportLockName), stopReportLockWait)
}

// lockStateFile takes the cross-process lock at path within wait and returns
// its release; ok is false when it could not.
func lockStateFile(path string, wait time.Duration) (release func(), ok bool) {
	lock := flock.New(path)
	ctx, cancel := context.WithTimeout(context.Background(), wait)
	defer cancel()
	locked, err := lock.TryLockContext(ctx, stateLockDelay)
	if err != nil || !locked {
		_ = lock.Close()
		return nil, false
	}
	return func() { _ = lock.Close() }, true
}

// loadStopReportState reads the gate's record; a missing or unreadable file
// is a session that was shown nothing yet.
func loadStopReportState(path string) stopReportState {
	var st stopReportState
	data, err := os.ReadFile(path)
	if err != nil {
		return st
	}
	if json.Unmarshal(data, &st) != nil {
		return stopReportState{}
	}
	return st
}

// saveStopReportState replaces the gate's record atomically and bounds the
// directory like the other per-session state. It reports whether the record
// was written.
func saveStopReportState(path string, st stopReportState) bool {
	st.UpdatedUnixNano = time.Now().UnixNano()
	data, err := json.Marshal(st)
	if err != nil {
		return false
	}
	dir := filepath.Dir(path)
	tmp, err := os.CreateTemp(dir, ".stop-report-*")
	if err != nil {
		return false
	}
	tmpPath := tmp.Name()
	_, werr := tmp.Write(data)
	cerr := tmp.Close()
	if err := errors.Join(werr, cerr); err != nil {
		_ = os.Remove(tmpPath)
		return false
	}
	if err := platform.ReplaceFile(tmpPath, path); err != nil {
		_ = os.Remove(tmpPath)
		return false
	}
	trimStateDir(dir, path, sessionStateTTL, sessionStateHardCap)
	return true
}
