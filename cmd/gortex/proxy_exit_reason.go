package main

import (
	"bufio"
	"encoding/json"
	"errors"
	"io"
	"os"
	"path/filepath"
	"sync"
	"syscall"
	"time"

	"github.com/zzet/gortex/internal/daemon"
	"github.com/zzet/gortex/internal/platform"
)

// The stdio proxy's event log: one JSON line per episode (the proxy exiting,
// losing its daemon connection, finding an incompatible daemon, or failing to
// get a daemon started), so `gortex doctor` can say why an MCP session ended
// or went dark after the host has discarded the proxy's stderr.
//
// A line has a fixed set of fields. Request and tool arguments, tool names,
// results, frame bytes, file contents, paths and environment values are never
// recorded: a cause is a fixed word, never an error's text, since error text
// can carry a path.
const (
	proxyEventLogName = "mcp-proxy-events.jsonl"
	// proxyEventLogMaxBytes is the size past which the log is rotated: the
	// file becomes <name>.1, replacing an older one, and a new file starts.
	proxyEventLogMaxBytes = 1 << 20
	// proxyEventLogFiles is how many files the log ever spans: the current
	// one and the rotated <name>.1.
	proxyEventLogFiles = 2
	// proxyEventClientFieldMax bounds the client name and version the host
	// reported, which are the only host-chosen text in a line.
	proxyEventClientFieldMax = 64
)

// The event kinds.
const (
	proxyEventExit         = "exit"
	proxyEventDisconnect   = "disconnect"
	proxyEventMismatch     = "mismatch"
	proxyEventEnsureFailed = "ensure_failed"
)

// proxyEnsureCauseExitedAfterStart is the ensure_failed cause of a daemon
// that came up after an autostart re-run and was lost soon after.
const proxyEnsureCauseExitedAfterStart = "daemon_exited_after_start"

// proxyEvent is one line of the event log.
type proxyEvent struct {
	At             time.Time `json:"at"`
	Event          string    `json:"event"`
	Cause          string    `json:"cause"`
	PID            int       `json:"pid"`
	ClientName     string    `json:"client_name,omitempty"`
	ClientVersion  string    `json:"client_version,omitempty"`
	ProxyVersion   string    `json:"proxy_version,omitempty"`
	DaemonVersion  string    `json:"daemon_version,omitempty"`
	DaemonInstance string    `json:"daemon_instance,omitempty"`
	Generation     uint64    `json:"generation"`
}

// abnormal reports whether the event is worth a user's attention: anything
// but the proxy ending because its host closed stdin, went away or cancelled.
func (e proxyEvent) abnormal() bool {
	if e.Event != proxyEventExit {
		return true
	}
	switch e.Cause {
	case "stdin_eof", "orphaned", "ctx_cancelled":
		return false
	}
	return true
}

// proxyEventLog appends events to a size-capped, rotated JSONL file. A nil
// log records nothing. Writes are best effort: a failure never affects the
// session.
type proxyEventLog struct {
	path     string
	maxBytes int64
	mu       sync.Mutex
}

// defaultProxyEventLogPath is the event log in the user's Gortex cache.
func defaultProxyEventLogPath() string {
	return filepath.Join(platform.CacheDir(), proxyEventLogName)
}

func newProxyEventLog(path string) *proxyEventLog {
	return &proxyEventLog{path: path, maxBytes: proxyEventLogMaxBytes}
}

// record appends one event. Before a write that would take the file past
// the cap, the file is rotated to <path>.1. The lock is per process: two
// proxies rotating at once can lose a line, or the older rotated file when
// both renames land; the log is a diagnostic, never a record of work.
func (l *proxyEventLog) record(event proxyEvent) {
	if l == nil || l.path == "" {
		return
	}
	line, err := json.Marshal(event)
	if err != nil {
		return
	}
	line = append(line, '\n')
	l.mu.Lock()
	defer l.mu.Unlock()
	if err := os.MkdirAll(filepath.Dir(l.path), 0o700); err != nil {
		return
	}
	if info, err := os.Stat(l.path); err == nil && info.Size() > 0 && info.Size()+int64(len(line)) > l.maxBytes {
		_ = platform.ReplaceFile(l.path, l.path+".1")
	}
	file, err := os.OpenFile(l.path, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o600)
	if err != nil {
		return
	}
	_, _ = file.Write(line)
	_ = file.Close()
}

// readProxyEvents returns the newest event and the newest abnormal event in
// the log at path, reading the rotated file first. Missing files and lines
// that do not parse are skipped.
func readProxyEvents(path string) (last, lastAbnormal *proxyEvent) {
	for _, name := range []string{path + ".1", path} {
		file, err := os.Open(name)
		if err != nil {
			continue
		}
		scanner := bufio.NewScanner(file)
		scanner.Buffer(make([]byte, 0, 4096), 64<<10)
		for scanner.Scan() {
			var event proxyEvent
			if json.Unmarshal(scanner.Bytes(), &event) != nil || event.Event == "" {
				continue
			}
			copied := event
			last = &copied
			if event.abnormal() {
				lastAbnormal = &copied
			}
		}
		_ = file.Close()
	}
	return last, lastAbnormal
}

// proxyEventCause names a connection error with a fixed word: fallback for
// an error it does not recognise, with the errno name appended when there is
// one. It never returns the error's text.
func proxyEventCause(err error, fallback string) string {
	switch {
	case err == nil:
		return fallback
	case errors.Is(err, io.EOF), errors.Is(err, io.ErrUnexpectedEOF):
		return "eof"
	case errors.Is(err, daemon.ErrProtocolVersionMismatch):
		return "version_mismatch"
	case errors.Is(err, os.ErrDeadlineExceeded):
		return "write_timeout"
	case errors.Is(err, syscall.ECONNREFUSED):
		return "refused"
	case errors.Is(err, syscall.ENOENT), errors.Is(err, daemon.ErrDaemonUnavailable):
		return "missing_socket"
	}
	if name := proxyErrnoName(err); name != "" {
		return fallback + ":" + name
	}
	return fallback
}

// proxyErrnoName returns the symbolic name of the errno behind err, for the
// errnos a daemon connection commonly ends with.
func proxyErrnoName(err error) string {
	var errno syscall.Errno
	if !errors.As(err, &errno) {
		return ""
	}
	switch errno {
	case syscall.ECONNRESET:
		return "ECONNRESET"
	case syscall.EPIPE:
		return "EPIPE"
	case syscall.ETIMEDOUT:
		return "ETIMEDOUT"
	case syscall.EACCES:
		return "EACCES"
	}
	return ""
}

// proxyEventClientInfo returns the client name and version from a host's
// initialize request, bounded in length.
func proxyEventClientInfo(initialize []byte) (name, version string) {
	if len(initialize) == 0 {
		return "", ""
	}
	var envelope struct {
		Params struct {
			ClientInfo struct {
				Name    string `json:"name"`
				Version string `json:"version"`
			} `json:"clientInfo"`
		} `json:"params"`
	}
	if json.Unmarshal(initialize, &envelope) != nil {
		return "", ""
	}
	return truncateProxyEventField(envelope.Params.ClientInfo.Name), truncateProxyEventField(envelope.Params.ClientInfo.Version)
}

func truncateProxyEventField(value string) string {
	if len(value) <= proxyEventClientFieldMax {
		return value
	}
	cut := proxyEventClientFieldMax
	for cut > 0 && value[cut]&0xC0 == 0x80 {
		cut--
	}
	return value[:cut]
}
