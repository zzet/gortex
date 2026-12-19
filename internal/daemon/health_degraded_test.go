package daemon

import (
	"context"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"
)

// degradedRemote answers /v1/health the way a degraded daemon does: 200,
// status "degraded", and the reasons.
func degradedRemote(t *testing.T) *httptest.Server {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte(`{"status":"degraded","indexed":true,"nodes":10,"edges":20,` +
			`"version":"1.0","schema_version":1,"api_version":1,"read_only":true,` +
			`"capabilities":["events","subgraph"],` +
			`"reasons":[{"code":"disk_low","message":"low","since_unix":1,"terminal":true},` +
			`{"code":"repo_failed","prefix":"repo","message":"disk I/O error","since_unix":2,"terminal":true}]}`))
	}))
	t.Cleanup(srv.Close)
	return srv
}

// Every caller of FetchHealth must accept a status other than "ok". A daemon
// that is short of disk or failed one repository still serves the others, so
// federation must keep routing to it: FetchHealth returns no error, the
// capabilities still decode, and the reasons ride along.
func TestFetchHealthAcceptsADegradedRemote(t *testing.T) {
	cli, err := NewServerClient(ServerEntry{Slug: "degraded", URL: degradedRemote(t).URL})
	if err != nil {
		t.Fatal(err)
	}
	h, err := cli.FetchHealth(context.Background())
	if err != nil {
		t.Fatalf("a degraded remote must not read as unreachable: %v", err)
	}
	if h.Status != HealthStatusDegraded {
		t.Errorf("status = %q, want %q", h.Status, HealthStatusDegraded)
	}
	if !h.HasCapability("subgraph") || !h.HasCapability("events") {
		t.Errorf("capabilities lost on a degraded remote: %v", h.Capabilities)
	}
	if len(h.Reasons) != 2 || h.Reasons[0].Code != HealthReasonDiskLow ||
		h.Reasons[1].Code != HealthReasonRepoFailed || h.Reasons[1].Prefix != "repo" || !h.Reasons[1].Terminal {
		t.Errorf("reasons = %+v", h.Reasons)
	}
}

// The federation health cache is what the proxy hydrator and the proxy-edge
// prober read. A degraded remote must pass their capability gate.
func TestFederationHealthCacheAcceptsADegradedRemote(t *testing.T) {
	cli, err := NewServerClient(ServerEntry{Slug: "degraded", URL: degradedRemote(t).URL})
	if err != nil {
		t.Fatal(err)
	}
	cache := newHealthCache(time.Minute)
	h, err := cache.get(context.Background(), cli, 5*time.Second)
	if err != nil {
		t.Fatalf("health cache refused a degraded remote: %v", err)
	}
	if !h.HasCapability("subgraph") {
		t.Errorf("a degraded remote failed the subgraph capability gate: %+v", h)
	}
}
