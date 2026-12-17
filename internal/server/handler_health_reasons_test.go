package server

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"reflect"
	"testing"

	mcpserver "github.com/mark3labs/mcp-go/server"
	"go.uber.org/zap"

	"github.com/zzet/gortex/internal/daemon"
)

func serveHealth(t *testing.T, h *Handler) (HealthResponse, map[string]any) {
	t.Helper()
	rec := httptest.NewRecorder()
	h.handleHealth(rec, httptest.NewRequest(http.MethodGet, "/v1/health", nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("/v1/health must always answer 200, got %d", rec.Code)
	}
	var resp HealthResponse
	if err := json.Unmarshal(rec.Body.Bytes(), &resp); err != nil {
		t.Fatalf("decode: %v", err)
	}
	var raw map[string]any
	if err := json.Unmarshal(rec.Body.Bytes(), &raw); err != nil {
		t.Fatalf("decode: %v", err)
	}
	return resp, raw
}

func newCountersOnlyHealthHandler(t *testing.T) *Handler {
	t.Helper()
	store := statsFailStore{Store: seededGraph(t), t: t}
	srv := mcpserver.NewMCPServer("gortex-test", "0.0.1-test", mcpserver.WithToolCapabilities(false))
	return NewHandler(srv, store, "0.0.1-test", zap.NewNop())
}

// A daemon with health reasons reports "degraded" with the reasons, still
// answers 200 (a federation peer treats anything else as unreachable), and
// keeps every other field exactly as it was. The health source is consulted
// once per request and the totals still come from the counters.
func TestHealthReportsDegradedWithReasonsAndKeepsTheShape(t *testing.T) {
	h := newCountersOnlyHealthHandler(t)
	h.SetReadOnly(true)
	baseline, _ := serveHealth(t, h)

	reasons := []daemon.HealthReason{
		{Code: daemon.HealthReasonDiskLow, Message: "800 MiB free", SinceUnix: 10, Terminal: true},
		{Code: daemon.HealthReasonRepoFailed, Prefix: "repo", Message: "indexing: disk I/O error", SinceUnix: 20, Terminal: true},
	}
	calls := 0
	h.SetHealthSource(func() daemon.HealthSnapshot {
		calls++
		return daemon.HealthSnapshot{Status: daemon.HealthStatusDegraded, Reasons: reasons, Unavailable: true}
	})
	resp, raw := serveHealth(t, h)

	if calls != 1 {
		t.Errorf("health source consulted %d times, want 1", calls)
	}
	if resp.Status != daemon.HealthStatusDegraded {
		t.Errorf("status = %q, want degraded", resp.Status)
	}
	if !reflect.DeepEqual(resp.Reasons, reasons) {
		t.Errorf("reasons = %+v, want %+v", resp.Reasons, reasons)
	}
	if _, ok := raw["reasons"]; !ok {
		t.Error("a degraded response must carry the reasons field")
	}
	if resp.Indexed != baseline.Indexed || resp.Nodes != baseline.Nodes || resp.Edges != baseline.Edges ||
		resp.Version != baseline.Version || resp.SchemaVersion != baseline.SchemaVersion ||
		resp.APIVersion != baseline.APIVersion || resp.ReadOnly != baseline.ReadOnly ||
		!reflect.DeepEqual(resp.Capabilities, baseline.Capabilities) {
		t.Errorf("degraded health changed the advertisement:\n got %+v\nwant %+v", resp, baseline)
	}
}

// A healthy source, and no source at all, leave the response as it always
// was: status ok and no reasons field.
func TestHealthWithoutReasonsStaysOK(t *testing.T) {
	for name, source := range map[string]func() daemon.HealthSnapshot{
		"no source": nil,
		"healthy source": func() daemon.HealthSnapshot {
			return daemon.HealthSnapshot{Status: daemon.HealthStatusOK}
		},
	} {
		t.Run(name, func(t *testing.T) {
			h := newCountersOnlyHealthHandler(t)
			h.SetHealthSource(source)
			resp, raw := serveHealth(t, h)
			if resp.Status != daemon.HealthStatusOK {
				t.Errorf("status = %q, want ok", resp.Status)
			}
			if _, ok := raw["reasons"]; ok {
				t.Errorf("a healthy response must not carry reasons: %v", raw["reasons"])
			}
		})
	}
}
