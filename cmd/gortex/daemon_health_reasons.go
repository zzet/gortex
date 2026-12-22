package main

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"go.uber.org/zap"

	"github.com/zzet/gortex/internal/daemon"
	"github.com/zzet/gortex/internal/graph"
	"github.com/zzet/gortex/internal/graph/store_sqlite"
	"github.com/zzet/gortex/internal/indexer"
	"github.com/zzet/gortex/internal/platform"
)

// Low-disk thresholds for the store's volume. Free space under the threshold
// (the larger of the floor and the share of the volume) is degraded; it clears
// only once free space is back above the threshold plus the clear margin, so a
// volume hovering at the line does not flap.
const (
	healthDiskLowFloor        = uint64(1) << 30 // 1 GiB
	healthDiskLowPercent      = 5
	healthDiskClearFloor      = uint64(512) << 20 // 512 MiB
	healthDiskClearPercent    = 1
	healthDiskSampleInterval  = 5 * time.Second
	healthTerminalDwell       = 30 * time.Second
	healthStoreDirResolveWait = 2 * time.Second
)

// diskLowThreshold is the free space under which the store's volume is low.
func diskLowThreshold(total uint64) uint64 {
	return max(healthDiskLowFloor, total/100*healthDiskLowPercent)
}

// diskLowClearMargin is how far above the threshold free space must climb
// before a low volume reads healthy again.
func diskLowClearMargin(total uint64) uint64 {
	return max(healthDiskClearFloor, total/100*healthDiskClearPercent)
}

// recoveryStoppedRepo is a repository whose automatic recovery of an
// interrupted index stopped after its attempt bound.
type recoveryStoppedRepo struct {
	Prefix  string
	Summary string
	Since   time.Time
}

// recoveryStoppedLister reports the repositories whose automatic recovery
// stopped; each reads as recovery_stopped.
type recoveryStoppedLister interface {
	RecoveryStoppedRepos() []recoveryStoppedRepo
}

// workRecordRecovery lists stopped recoveries from the store's durable
// work-outstanding records. Those are read from the store's in-memory mirror,
// never SQL, so health can ask on every poll. A store without the records
// reports none.
type workRecordRecovery struct{ store graph.Store }

func (w workRecordRecovery) RecoveryStoppedRepos() []recoveryStoppedRepo {
	var out []recoveryStoppedRepo
	for _, rec := range daemon.WorkOutstandingFor(w.store, nil) {
		if !rec.RecoveryStopped {
			continue
		}
		var since time.Time
		if rec.StartedUnix > 0 {
			since = time.Unix(rec.StartedUnix, 0)
		}
		out = append(out, recoveryStoppedRepo{Prefix: rec.Prefix, Summary: rec.Summary, Since: since})
	}
	return out
}

// healthMonitor answers "is this daemon healthy, and if not, why" for
// /v1/health, /healthz and daemon status. Every input is in memory or one
// statfs: the repository load table (an atomic snapshot), the recovery source,
// and a disk sample taken at most once per healthDiskSampleInterval. It runs
// no query and takes no controller lock, because health is polled.
type healthMonitor struct {
	now           func() time.Time
	diskUsage     func(dir string) (total, avail uint64, err error)
	dir           string
	repoLoads     func() []indexer.RepoLoad
	watchStatuses atomic.Pointer[func() map[string]indexer.RepoWatchStatus]
	recovery      recoveryStoppedLister
	dwell         time.Duration
	logger        *zap.Logger

	mu             sync.Mutex
	sampledAt      time.Time
	diskKnown      bool
	total, avail   uint64
	diskLow        bool
	diskLowSince   time.Time
	probeErrLogged bool
}

func newHealthMonitor(ctx context.Context, g graph.Store, mi *indexer.MultiIndexer, logger *zap.Logger) *healthMonitor {
	m := &healthMonitor{
		now:       time.Now,
		diskUsage: platform.DiskUsageBytes,
		dir:       storeVolumeDir(ctx, g),
		dwell:     healthTerminalDwell,
		logger:    logger,
	}
	if mi != nil {
		m.repoLoads = mi.RepoLoads
	}
	if g != nil {
		m.recovery = workRecordRecovery{store: g}
	}
	return m
}

// storeVolumeDir is the directory holding the store's main database file, the
// final symlink resolved (its target can be on another volume). Health
// resolves it at attachment so requests can sample disk without querying
// the store. A non-file store or a failed lookup yields an empty directory.
func storeVolumeDir(ctx context.Context, g graph.Store) string {
	store, ok := g.(*store_sqlite.Store)
	if !ok || store == nil {
		return ""
	}
	ctx, cancel := context.WithTimeout(ctx, healthStoreDirResolveWait)
	defer cancel()
	path, err := store.MainDatabasePath(ctx)
	if err != nil || path == "" {
		return ""
	}
	if resolved, err := filepath.EvalSymlinks(path); err == nil {
		path = resolved
	}
	return filepath.Dir(path)
}

// timedReason is a reason with the exact moment its condition began, which
// the dwell is measured from.
type timedReason struct {
	reason daemon.HealthReason
	since  time.Time
}

// setWatchStatuses registers a lock-free provider of per-repo file-watcher
// statuses so health reports repositories that fell back to the adaptive poller.
func (m *healthMonitor) setWatchStatuses(fn func() map[string]indexer.RepoWatchStatus) {
	if m == nil {
		return
	}
	if fn == nil {
		m.watchStatuses.Store(nil)
		return
	}
	m.watchStatuses.Store(&fn)
}

// Snapshot is the daemon's health now. A nil monitor reports ok.
func (m *healthMonitor) Snapshot() daemon.HealthSnapshot {
	if m == nil {
		return daemon.HealthSnapshot{Status: daemon.HealthStatusOK}
	}
	now := m.now()
	var reasons []timedReason
	if disk, ok := m.diskReason(now); ok {
		reasons = append(reasons, disk)
	}
	if m.repoLoads != nil {
		for _, rec := range m.repoLoads() {
			if rec.State != indexer.RepoLoadFailed {
				continue
			}
			since := rec.Since
			if since.IsZero() {
				since = now
			}
			r := daemon.HealthReason{Prefix: rec.Prefix, Message: rec.Reason, SinceUnix: since.Unix()}
			if rec.ErrorCode == daemon.ErrPrefixCollision {
				r.Code = daemon.HealthReasonRepoPrefixCollision
			} else {
				r.Code, r.Terminal = daemon.HealthReasonRepoFailed, true
			}
			reasons = append(reasons, timedReason{reason: r, since: since})
		}
	}
	if src := m.watchStatuses.Load(); src != nil && *src != nil {
		for prefix, ws := range (*src)() {
			if !ws.PollerFallback {
				continue
			}
			since := ws.FallbackSince
			if since.IsZero() {
				since = now
			}
			reasons = append(reasons, timedReason{reason: daemon.HealthReason{
				Code:      daemon.HealthReasonWatcherPollerFallback,
				Prefix:    prefix,
				Message:   ws.Reason,
				SinceUnix: since.Unix(),
				Terminal:  false,
			}, since: since})
		}
	}
	if m.recovery != nil {
		for _, repo := range m.recovery.RecoveryStoppedRepos() {
			since := repo.Since
			if since.IsZero() {
				since = now
			}
			reasons = append(reasons, timedReason{reason: daemon.HealthReason{
				Code: daemon.HealthReasonRecoveryStopped, Prefix: repo.Prefix,
				Message: repo.Summary, SinceUnix: since.Unix(),
			}, since: since})
		}
	}
	sort.SliceStable(reasons, func(i, j int) bool {
		a, b := reasons[i].reason, reasons[j].reason
		if a.Code != b.Code {
			return a.Code < b.Code
		}
		return a.Prefix < b.Prefix
	})

	snap := daemon.HealthSnapshot{Status: daemon.HealthStatusOK}
	for _, r := range reasons {
		snap.Reasons = append(snap.Reasons, r.reason)
		if r.reason.Terminal && now.Sub(r.since) >= m.dwell {
			snap.Unavailable = true
		}
	}
	if len(snap.Reasons) > 0 {
		snap.Status = daemon.HealthStatusDegraded
	}
	return snap
}

// diskReason samples the store's volume (at most once per interval) and
// reports disk_low while it is low. An unknown volume reports nothing: health
// never fails closed on a probe it could not make.
func (m *healthMonitor) diskReason(now time.Time) (timedReason, bool) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.sampledAt.IsZero() || now.Sub(m.sampledAt) >= healthDiskSampleInterval {
		m.sampleDiskLocked(now)
	}
	if !m.diskKnown || !m.diskLow {
		return timedReason{}, false
	}
	return timedReason{reason: daemon.HealthReason{
		Code: daemon.HealthReasonDiskLow,
		Message: fmt.Sprintf("%s free of %s on the store's volume, below the %s threshold",
			formatBytes(m.avail), formatBytes(m.total), formatBytes(diskLowThreshold(m.total))),
		SinceUnix: m.diskLowSince.Unix(),
		Terminal:  true,
	}, since: m.diskLowSince}, true
}

func (m *healthMonitor) sampleDiskLocked(now time.Time) {
	m.sampledAt = now
	if m.dir == "" || m.diskUsage == nil {
		m.diskKnown = false
		return
	}
	total, avail, err := m.diskUsage(m.dir)
	if err != nil || total == 0 {
		if !m.probeErrLogged && m.logger != nil {
			m.probeErrLogged = true
			m.logger.Warn("daemon: store volume free space is unknown; health reports no disk reason",
				zap.String("dir", m.dir), zap.Error(err))
		}
		m.diskKnown, m.diskLow, m.diskLowSince = false, false, time.Time{}
		return
	}
	m.diskKnown, m.total, m.avail = true, total, avail
	threshold := diskLowThreshold(total)
	switch {
	case !m.diskLow && avail < threshold:
		m.diskLow, m.diskLowSince = true, now
	case m.diskLow && avail >= threshold+diskLowClearMargin(total):
		m.diskLow, m.diskLowSince = false, time.Time{}
	}
}

// healthzOKBody is /healthz's answer while no terminal reason has held for the
// dwell. It is byte-for-byte the body the probe always returned.
const healthzOKBody = `{"status":"ok","transport":"streamable-http","spec":"mcp-2026-03-26"}`

// healthzState is the health source /healthz reads. It is set after the HTTP
// surface is built, so it is held behind an atomic pointer; unset, the probe
// answers ok as it always did.
type healthzState struct {
	source atomic.Pointer[func() daemon.HealthSnapshot]
}

func (h *healthzState) set(source func() daemon.HealthSnapshot) {
	if h == nil {
		return
	}
	if source == nil {
		h.source.Store(nil)
		return
	}
	h.source.Store(&source)
}

func (h *healthzState) snapshot() (daemon.HealthSnapshot, bool) {
	if h == nil {
		return daemon.HealthSnapshot{}, false
	}
	source := h.source.Load()
	if source == nil || *source == nil {
		return daemon.HealthSnapshot{}, false
	}
	return (*source)(), true
}

// serve answers /healthz: 503 once a terminal reason (a repository that
// failed to load, low disk) has held for the dwell, 200 otherwise. The probe
// is exempt from auth, so the 503 body carries reason codes only: no paths,
// prefixes or error text.
func (h *healthzState) serve(w http.ResponseWriter, _ *http.Request) {
	w.Header().Set("Content-Type", "application/json")
	if snap, ok := h.snapshot(); ok && snap.Unavailable {
		type healthzReason struct {
			Code string `json:"code"`
		}
		body := struct {
			Status    string          `json:"status"`
			Reasons   []healthzReason `json:"reasons"`
			Transport string          `json:"transport"`
			Spec      string          `json:"spec"`
		}{Status: daemon.HealthStatusUnavailable, Transport: "streamable-http", Spec: "mcp-2026-03-26"}
		seen := map[string]bool{}
		for _, r := range snap.Reasons {
			if r.Terminal && !seen[r.Code] {
				seen[r.Code] = true
				body.Reasons = append(body.Reasons, healthzReason{Code: r.Code})
			}
		}
		w.WriteHeader(http.StatusServiceUnavailable)
		_ = json.NewEncoder(w).Encode(body)
		return
	}
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write([]byte(healthzOKBody))
}

// healthSnapshot is the controller's view of the daemon's health.
func (c *realController) healthSnapshot() daemon.HealthSnapshot {
	if c == nil {
		return daemon.HealthSnapshot{Status: daemon.HealthStatusOK}
	}
	return c.health.Snapshot()
}

// markFailedRepoLoad records a failed load for an unloaded repository.
// A prefix collision keeps its own error code and a missing path its own flag.
func markFailedRepoLoad(tracked *daemon.TrackedRepoStatus, rec indexer.RepoLoad) {
	if !tracked.Unloaded || tracked.Missing || rec.State != indexer.RepoLoadFailed || rec.ErrorCode == daemon.ErrPrefixCollision {
		return
	}
	tracked.State, tracked.StateReason, tracked.Loading = daemon.RepoStateFailed, rec.Reason, false
}

// renderDaemonHealth prints one line when the daemon is degraded.
func renderDaemonHealth(w io.Writer, st daemon.StatusResponse) {
	if st.Health == nil || st.Health.Status == "" || st.Health.Status == daemon.HealthStatusOK {
		return
	}
	codes := make([]string, 0, len(st.Health.Reasons))
	for _, r := range st.Health.Reasons {
		label := r.Code
		if r.Prefix != "" {
			label += " " + r.Prefix
		}
		codes = append(codes, label)
	}
	line := "health: " + st.Health.Status
	if len(codes) > 0 {
		line += " (" + strings.Join(codes, ", ") + ")"
	}
	if st.Health.Unavailable {
		line += "; /healthz answers 503"
	}
	fmt.Fprintln(w, line)
	for _, r := range st.Health.Reasons {
		if r.Code == daemon.HealthReasonDiskLow && r.Message != "" {
			fmt.Fprintf(w, "   %s\n", r.Message)
		}
	}
}

// renderRepoLoadFailureWarning lists the repositories whose load failed, with
// the reason, under the repo table.
func renderRepoLoadFailureWarning(w io.Writer, rows []daemon.TrackedRepoStatus) {
	var failed []daemon.TrackedRepoStatus
	for _, r := range rows {
		if r.State == daemon.RepoStateFailed {
			failed = append(failed, r)
		}
	}
	if len(failed) == 0 {
		return
	}
	subject := "repo failed to load"
	if len(failed) > 1 {
		subject = "repos failed to load"
	}
	fmt.Fprintf(w, "\n!! %d tracked %s, so the daemon holds no index:\n", len(failed), subject)
	for _, r := range failed {
		reason := r.StateReason
		if reason == "" {
			reason = "no reason recorded"
		}
		fmt.Fprintf(w, "     %-24s %s\n", r.Prefix, reason)
	}
	fmt.Fprintln(w, "   Free the cause (disk space, permissions), then index it again with: gortex track <path>")
}
