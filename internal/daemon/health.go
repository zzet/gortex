package daemon

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
)

// RemoteHealth is the daemon-side view of a remote's GET /v1/health
// advertisement. It mirrors the server's HealthResponse JSON but keeps
// ReadOnly as a *bool so the consumer can distinguish "advertised
// read_only:false" (writable) from "field absent" (an older remote that
// does not advertise) — the latter is treated as read-only (fail-safe).
//
// It lives here, not as a shared type, because internal/daemon must not
// import internal/server (the import direction is server -> daemon).
type RemoteHealth struct {
	Status        string   `json:"status"`
	Indexed       bool     `json:"indexed"`
	Nodes         int      `json:"nodes"`
	Edges         int      `json:"edges"`
	Version       string   `json:"version"`
	UptimeSeconds float64  `json:"uptime_seconds"`
	SchemaVersion int      `json:"schema_version"`
	APIVersion    int      `json:"api_version"`
	ReadOnly      *bool    `json:"read_only"`
	Capabilities  []string `json:"capabilities,omitempty"`
	// Reasons explain a status other than "ok". A remote that predates the
	// field sends none; a degraded remote still answers 200, so a caller
	// that reads only the error and the capabilities keeps working.
	Reasons []HealthReason `json:"reasons,omitempty"`
}

// Health statuses. /v1/health reports ok or degraded and always answers 200;
// unavailable is /healthz's body when it answers 503.
const (
	HealthStatusOK          = "ok"
	HealthStatusDegraded    = "degraded"
	HealthStatusUnavailable = "unavailable"
)

// Health reason codes.
const (
	// HealthReasonRepoFailed: a configured repository's load ended without
	// registering it, so the daemon holds no index for it. Terminal.
	HealthReasonRepoFailed = "repo_failed"
	// HealthReasonRepoPrefixCollision: a configured repository was skipped
	// because its prefix belongs to another root. A configuration problem,
	// not a failure of the daemon, so it is never terminal.
	HealthReasonRepoPrefixCollision = "repo_prefix_collision"
	// HealthReasonDiskLow: free space on the store's volume is below the
	// low-disk threshold. Terminal.
	HealthReasonDiskLow = "disk_low"
	// HealthReasonRecoveryStopped: automatic recovery of an interrupted
	// repository index stopped after its attempt bound; queries over it may
	// be incomplete until it is indexed again.
	HealthReasonRecoveryStopped = "recovery_stopped"
	// HealthReasonWatcherPollerFallback: a repository's native filesystem
	// watcher fell back to the adaptive poller; live watching is retried in
	// the background. Non-terminal (/healthz stays 200).
	HealthReasonWatcherPollerFallback = "watcher_poller_fallback"
)

// HealthReason is one reason a daemon is not fully healthy.
type HealthReason struct {
	Code string `json:"code"`
	// Prefix names the repository the reason is about, when there is one.
	Prefix  string `json:"prefix,omitempty"`
	Message string `json:"message,omitempty"`
	// SinceUnix is when the condition began.
	SinceUnix int64 `json:"since_unix,omitempty"`
	// Terminal reasons are the ones /healthz answers 503 for once they have
	// held for the dwell.
	Terminal bool `json:"terminal,omitempty"`
}

// HealthSnapshot is the daemon's health at one moment: what /v1/health,
// /healthz and daemon status report.
type HealthSnapshot struct {
	Status  string         `json:"status"`
	Reasons []HealthReason `json:"reasons,omitempty"`
	// Unavailable is set once a terminal reason has held for the dwell:
	// /healthz then answers 503.
	Unavailable bool `json:"unavailable,omitempty"`
}

// EffectiveReadOnly reports whether the remote must be treated as
// read-only. An unadvertised read_only (nil) is read-only by fail-safe
// default, so an older remote that predates the field is never assumed
// writable.
func (h RemoteHealth) EffectiveReadOnly() bool {
	return h.ReadOnly == nil || *h.ReadOnly
}

// HasCapability reports whether the remote advertised a named federation
// capability (e.g. "subgraph", "events").
func (h RemoteHealth) HasCapability(name string) bool {
	for _, c := range h.Capabilities {
		if c == name {
			return true
		}
	}
	return false
}

// FetchHealth reads the remote's GET /v1/health under the caller's ctx
// (so a slow remote is bounded by the same per-remote deadline the read
// fan-out uses). The bearer token is sent per call, like every other
// remote hop.
func (c *ServerClient) FetchHealth(ctx context.Context) (RemoteHealth, error) {
	var out RemoteHealth
	u, err := url.JoinPath(c.BaseURL, "v1", "health")
	if err != nil {
		return out, fmt.Errorf("join health URL: %w", err)
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u, nil)
	if err != nil {
		return out, fmt.Errorf("build health request: %w", err)
	}
	if tok := c.resolveAuthToken(); tok != "" {
		req.Header.Set("Authorization", "Bearer "+tok)
	}
	req.Header.Set("Accept", "application/json")
	resp, err := c.httpClient.Do(req)
	if err != nil {
		return out, fmt.Errorf("fetch health from %q: %w", c.Entry.Slug, err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return out, fmt.Errorf("health from %q: status %d", c.Entry.Slug, resp.StatusCode)
	}
	body, err := io.ReadAll(resp.Body)
	if err != nil {
		return out, fmt.Errorf("read health response: %w", err)
	}
	if err := json.Unmarshal(body, &out); err != nil {
		return out, fmt.Errorf("decode health from %q: %w", c.Entry.Slug, err)
	}
	return out, nil
}
