package contracts

import "testing"

func TestExtractHTTPURLHostAndExternalClassification(t *testing.T) {
	cases := []struct {
		raw      string
		wantHost string
		wantExt  bool
	}{
		{"https://api.exchange.example/v2/ticker", "api.exchange.example", true},
		{"https://API.Stripe.COM:443/v1/charges", "api.stripe.com", true},
		{"https://user:pass@api.github.com/repos/a/b?page=1", "api.github.com", true},
		{"http://1.1.1.1/dns-query", "1.1.1.1", true},
		{"http://service-b/api/users", "service-b", false},
		{"http://service:8080/api/users", "service", false},
		{"http://localhost:8080/api/users", "localhost", false},
		{"http://127.0.0.1:8080/api/users", "127.0.0.1", false},
		{"http://[::1]:8080/api/users", "::1", false},
		{"http://10.0.0.5:8080/internal", "10.0.0.5", false},
		{"http://192.168.1.10/api", "192.168.1.10", false},
		{"http://users.default.svc.cluster.local/v1", "users.default.svc.cluster.local", false},
		{"http://api.internal/v1/health", "api.internal", false},
		{"http://host.docker.internal:9000/v1", "host.docker.internal", false},
		{"https://${HOST}/v1/users", "", false},
		{"/v1/users", "", false},
	}
	for _, tc := range cases {
		gotHost := extractHTTPURLHost(tc.raw)
		if gotHost != tc.wantHost {
			t.Errorf("extractHTTPURLHost(%q) = %q, want %q", tc.raw, gotHost, tc.wantHost)
		}
		gotExt := isExternalHTTPHost(gotHost)
		if gotExt != tc.wantExt {
			t.Errorf("isExternalHTTPHost(%q) = %v, want %v", gotHost, gotExt, tc.wantExt)
		}
	}
}

func TestHTTPExternalConsumer_PythonThirdPartyAndUnresolvedDynamic(t *testing.T) {
	src := []byte(`import requests

BASE_URL = "https://api.exchange.example"
INTERNAL_URL = "http://billing-svc:8080"

def ticker():
    return requests.get(f"{BASE_URL}/v2/ticker")

def notify(server, topic):
    requests.post(f"{server}/{topic}", data="done")

def fetch_internal():
    return requests.get(f"{INTERNAL_URL}/v1/invoices")

def fetch_dynamic_route(base):
    return requests.get(f"{base}/v1/orders")
`)
	cs := (&HTTPExtractor{}).Extract("client.py", src, nil, nil)
	consumers := clientConsumers(cs)
	if len(consumers) != 3 {
		t.Fatalf("expected 3 consumers (ticker, internal, dynamic_route; notify dropped), got %d: %+v", len(consumers), consumers)
	}

	byID := make(map[string]Contract, len(consumers))
	for _, c := range consumers {
		byID[c.ID] = c
	}

	// Third-party API call retains host and external metadata so contracts list
	// still shows it while contracts check omits it from orphans.
	ticker, ok := byID["http::GET::/v2/ticker"]
	if !ok {
		t.Fatalf("missing http::GET::/v2/ticker in %+v", consumers)
	}
	assertMetaString(t, ticker, "host", "api.exchange.example")
	if ext, _ := ticker.Meta["external"].(bool); !ext {
		t.Errorf("ticker consumer expected meta.external=true, got %+v", ticker.Meta)
	}

	// Unresolved host + no literal path segment (`f"{server}/{topic}"`) is omitted.
	for _, c := range consumers {
		if c.Meta["method"] == "POST" {
			t.Errorf("unresolved dynamic URL f\"{server}/{topic}\" must not mint a consumer, got %+v", c)
		}
	}

	// Single-label internal service host stays non-external.
	internal, ok := byID["http::GET::/v1/invoices"]
	if !ok {
		t.Fatalf("missing http::GET::/v1/invoices in %+v", consumers)
	}
	assertMetaString(t, internal, "host", "billing-svc")
	if ext, _ := internal.Meta["external"].(bool); ext {
		t.Errorf("internal service host must not be marked external: %+v", internal.Meta)
	}

	// Unresolved host WITH a concrete path (`/v1/orders`) stays a normal consumer.
	dynRoute, ok := byID["http::GET::/v1/orders"]
	if !ok {
		t.Fatalf("missing http::GET::/v1/orders in %+v", consumers)
	}
	if ext, _ := dynRoute.Meta["external"].(bool); ext {
		t.Errorf("unresolved base with concrete route must not be marked external: %+v", dynRoute.Meta)
	}

	// End-to-end Match and Validate: external consumer is omitted from orphans
	// while internal/unresolved-with-route consumers remain orphans.
	reg := NewRegistry()
	reg.AddAll(consumers, "svc")
	if len(reg.ByID("http::GET::/v2/ticker")) != 1 {
		t.Fatalf("external consumer must stay visible in registry (`contracts list`)")
	}

	res := Match(reg)
	if len(res.OrphanConsumers) != 2 {
		t.Fatalf("expected 2 non-external orphan consumers, got %d: %+v", len(res.OrphanConsumers), res.OrphanConsumers)
	}
	for _, o := range res.OrphanConsumers {
		if o.ID == "http::GET::/v2/ticker" {
			t.Errorf("external consumer must not be reported as orphan in Match: %+v", o)
		}
	}

	issues := Validate(reg, nil)
	if len(issues) != 2 {
		t.Fatalf("expected 2 orphan issues in Validate, got %d: %+v", len(issues), issues)
	}
	for _, is := range issues {
		if is.ContractID == "http::GET::/v2/ticker" {
			t.Errorf("external consumer must not produce orphan issue in Validate: %+v", is)
		}
	}
}

func TestHTTPExternalConsumer_JSAndGoAndProviderMatchStillPairs(t *testing.T) {
	tsSrc := []byte(`
const BASE_URL = "https://api.stripe.com";

async function charge() {
  await fetch(` + "`${BASE_URL}/v1/charges`" + `);
  await fetch(` + "`${server}/${topic}`" + `, { method: "POST" });
  await fetch("http://users-api/v1/users");
}
`)
	tsCs := (&HTTPExtractor{}).Extract("client.ts", tsSrc, nil, nil)
	if len(tsCs) != 2 {
		t.Fatalf("expected 2 TS consumers (charges + users-api; dynamic root dropped), got %d: %+v", len(tsCs), tsCs)
	}

	goSrc := []byte(`package main
import "net/http"
func call() {
	http.Get("https://api.github.com/repos/org/repo")
	http.Get("http://service-b/api/health")
}
`)
	goCs := (&HTTPExtractor{}).Extract("client.go", goSrc, nil, nil)
	if len(goCs) != 2 {
		t.Fatalf("expected 2 Go consumers, got %d: %+v", len(goCs), goCs)
	}

	reg := NewRegistry()
	reg.AddAll(tsCs, "web")
	reg.AddAll(goCs, "worker")
	// Even if a consumer has meta.external=true, if a workspace provider DOES
	// implement the route it still pairs in Matched.
	reg.Add(Contract{
		ID:         "http::GET::/v1/charges",
		Type:       ContractHTTP,
		Role:       RoleProvider,
		FilePath:   "mock.ts",
		RepoPrefix: "web",
	})

	res := Match(reg)
	if len(res.Matched) != 1 || res.Matched[0].ContractID != "http::GET::/v1/charges" {
		t.Fatalf("external consumer with matching workspace provider must still pair: %+v", res.Matched)
	}
	orphanIDs := make(map[string]bool, len(res.OrphanConsumers))
	for _, o := range res.OrphanConsumers {
		orphanIDs[o.ID] = true
	}
	if orphanIDs["http::GET::/repos/org/repo"] {
		t.Errorf("external Go consumer must not be reported as orphan: %+v", res.OrphanConsumers)
	}
	if !orphanIDs["http::GET::/v1/users"] || !orphanIDs["http::GET::/api/health"] {
		t.Errorf("internal single-label service consumers must remain orphans: %+v", res.OrphanConsumers)
	}
}
