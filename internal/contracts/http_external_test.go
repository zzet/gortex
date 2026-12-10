package contracts

import (
	"reflect"
	"testing"
)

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
		t.Fatal("external consumer must stay visible in registry (`contracts list`)")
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

func TestHTTPExternalConsumer_WorkspacePublicHostOrphansStayVisible(t *testing.T) {
	tsSrc := []byte(`
const API = "https://api.myapp.com/api";

async function load() {
  await fetch(` + "`${API}/users`" + `);
  await fetch(` + "`${API}/orders`" + `);
  await fetch("https://api.stripe.com/v1/charges");
}
`)
	cs := (&HTTPExtractor{}).Extract("app.ts", tsSrc, nil, nil)
	if len(cs) != 3 {
		t.Fatalf("expected 3 TS consumers, got %d: %+v", len(cs), cs)
	}

	reg := NewRegistry()
	for _, c := range cs {
		c.RepoPrefix = "frontend"
		c.WorkspaceID = "myapp"
		c.ProjectID = "myapp"
		reg.Add(c)
	}
	// Backend in the same workspace provides /api/users, while /api/orders was
	// removed or renamed. Because api.myapp.com pairs on /api/users, it is a
	// workspace host and the broken /api/orders call must stay visible as an
	// orphan in both Match and Validate.
	reg.Add(Contract{
		ID:          "http::GET::/api/users",
		Type:        ContractHTTP,
		Role:        RoleProvider,
		FilePath:    "routes.go",
		RepoPrefix:  "backend",
		WorkspaceID: "myapp",
		ProjectID:   "myapp",
	})

	res := Match(reg)
	if len(res.Matched) != 1 || res.Matched[0].ContractID != "http::GET::/api/users" {
		t.Fatalf("expected /api/users to pair, got %+v", res.Matched)
	}
	if len(res.OrphanConsumers) != 1 || res.OrphanConsumers[0].ID != "http::GET::/api/orders" {
		t.Fatalf("expected broken workspace-host call /api/orders as sole orphan in Match (stripe omitted), got %+v", res.OrphanConsumers)
	}

	issues := Validate(reg, nil)
	if len(issues) != 1 || issues[0].Kind != IssueOrphanConsumer || issues[0].ContractID != "http::GET::/api/orders" {
		t.Fatalf("expected /api/orders orphan_consumer issue in Validate (stripe omitted), got %+v", issues)
	}
	if len(reg.ByID("http::GET::/v1/charges")) != 1 {
		t.Error("third-party Stripe consumer must remain listed in Registry")
	}

	// Workspace isolation: a consumer in an unrelated workspace calling
	// api.myapp.com/api/orders (where that workspace has no matching provider
	// for api.myapp.com) must not inherit myapp's workspace-host status.
	otherReg := NewRegistry()
	for _, c := range reg.All() {
		otherReg.Add(c)
	}
	otherReg.Add(Contract{
		ID:          "http::GET::/api/orders",
		Type:        ContractHTTP,
		Role:        RoleConsumer,
		FilePath:    "other.ts",
		RepoPrefix:  "other-svc",
		WorkspaceID: "other-ws",
		ProjectID:   "other-ws",
		Meta: map[string]any{
			"method":   "GET",
			"path":     "/api/orders",
			"host":     "api.myapp.com",
			"external": true,
		},
	})
	otherRes := Match(otherReg)
	for _, o := range otherRes.OrphanConsumers {
		if o.WorkspaceID == "other-ws" {
			t.Errorf("unrelated workspace must not inherit workspace-host classification from myapp: %+v", o)
		}
	}

	// Monorepo project boundary: sibling projects inside one workspace do not
	// pair, yet a consumer calling a route provided by a sibling project in
	// the same workspace via a dotted host must still surface as an orphan.
	monoReg := NewRegistry()
	monoReg.Add(Contract{
		ID:          "http::POST::/api/auth/login",
		Type:        ContractHTTP,
		Role:        RoleProvider,
		FilePath:    "api/main.go",
		RepoPrefix:  "monorepo-api",
		WorkspaceID: "monorepo",
		ProjectID:   "api",
	})
	workerCs := (&HTTPExtractor{}).Extract("worker/client.go", []byte(`package main
import (
	"net/http"
	"strings"
)
func doLogin() {
	http.Post("http://api.example.com/api/auth/login", "application/json", strings.NewReader(""))
}
`), nil, nil)
	if len(workerCs) != 1 {
		t.Fatalf("expected 1 worker consumer, got %d: %+v", len(workerCs), workerCs)
	}
	workerCs[0].RepoPrefix = "monorepo-worker"
	workerCs[0].WorkspaceID = "monorepo"
	workerCs[0].ProjectID = "worker"
	monoReg.Add(workerCs[0])

	monoRes := Match(monoReg)
	if len(monoRes.Matched) != 0 {
		t.Fatalf("cross-project contracts must not pair, got %+v", monoRes.Matched)
	}
	if len(monoRes.OrphanProviders) != 1 || len(monoRes.OrphanConsumers) != 1 {
		t.Fatalf("expected 1 orphan provider and 1 orphan consumer across monorepo projects, got providers=%+v consumers=%+v",
			monoRes.OrphanProviders, monoRes.OrphanConsumers)
	}
}

func TestHTTPExternalConsumer_IdentifierFallbackRouteGuard(t *testing.T) {
	src := []byte(`import requests

HEALTH_URL = "http://billing-svc:8080"
HEALTH_ROOT_URL = "http://billing-svc:8080/"
BAD_CFG_URL = "http://billing-svc:8080/etc/passwd"
STATIC_URL = "http://billing-svc:8080/static/app.js"
INVOICES_URL = "http://billing-svc:8080/v1/invoices"
TICKER_URL = "https://api.exchange.example/v2/ticker"

def check():
    requests.get(HEALTH_URL)
    requests.get(HEALTH_ROOT_URL)
    requests.get(f"{HEALTH_URL}")
    requests.get(BAD_CFG_URL)
    requests.get(STATIC_URL)
    requests.get(INVOICES_URL)
    requests.get(TICKER_URL)
`)
	cs := (&HTTPExtractor{}).Extract("client.py", src, nil, nil)
	consumers := clientConsumers(cs)
	if len(consumers) != 2 {
		t.Fatalf("expected only INVOICES_URL and TICKER_URL consumers (bare origin and non-route paths dropped), got %d: %+v", len(consumers), consumers)
	}
	byID := make(map[string]Contract, len(consumers))
	for _, c := range consumers {
		byID[c.ID] = c
	}
	inv, ok := byID["http::GET::/v1/invoices"]
	if !ok {
		t.Fatalf("missing http::GET::/v1/invoices in %+v", consumers)
	}
	assertMetaString(t, inv, "host", "billing-svc")
	if ext, _ := inv.Meta["external"].(bool); ext {
		t.Errorf("single-label billing-svc must not be marked external: %+v", inv.Meta)
	}

	ticker, ok := byID["http::GET::/v2/ticker"]
	if !ok {
		t.Fatalf("missing http::GET::/v2/ticker in %+v", consumers)
	}
	assertMetaString(t, ticker, "host", "api.exchange.example")
	if ext, _ := ticker.Meta["external"].(bool); !ext {
		t.Errorf("api.exchange.example expected meta.external=true, got %+v", ticker.Meta)
	}
}

func TestHTTPExternalConsumer_InterpolatedClientURLContractIDs(t *testing.T) {
	pySrc := []byte(`import requests

def get_user(uid):
    return requests.get(f"/users/{uid}")
`)
	pyConsumers := clientConsumers((&HTTPExtractor{}).Extract("users.py", pySrc, nil, nil))
	if len(pyConsumers) != 1 {
		t.Fatalf("expected 1 Python consumer, got %d: %+v", len(pyConsumers), pyConsumers)
	}
	if pyConsumers[0].ID != "http::GET::/users/{p1}" {
		t.Errorf("Python interpolated URL contract ID = %q, want %q", pyConsumers[0].ID, "http::GET::/users/{p1}")
	}
	assertMetaString(t, pyConsumers[0], "path", "/users/{p1}")
	if gotParams, _ := pyConsumers[0].Meta["path_param_names"].([]string); !reflect.DeepEqual(gotParams, []string{"uid"}) {
		t.Errorf("Python path_param_names = %v, want [uid]", gotParams)
	}

	rbSrc := []byte(`require 'httparty'

BASE = "https://api.example.org"

def fetch_local(id)
  HTTParty.get("/v1/local/#{id}")
end

def fetch_remote(id)
  HTTParty.get("#{BASE}/v1/things/#{id}")
end
`)
	rbConsumers := clientConsumers((&HTTPExtractor{}).Extract("client.rb", rbSrc, nil, nil))
	if len(rbConsumers) != 2 {
		t.Fatalf("expected 2 Ruby consumers, got %d: %+v", len(rbConsumers), rbConsumers)
	}
	byID := make(map[string]Contract, len(rbConsumers))
	for _, c := range rbConsumers {
		byID[c.ID] = c
	}

	local, ok := byID["http::GET::/v1/local/{p1}"]
	if !ok {
		t.Fatalf("missing Ruby http::GET::/v1/local/{p1} in %+v", rbConsumers)
	}
	assertMetaString(t, local, "path", "/v1/local/{p1}")
	if gotParams, _ := local.Meta["path_param_names"].([]string); !reflect.DeepEqual(gotParams, []string{"id"}) {
		t.Errorf("Ruby local path_param_names = %v, want [id]", gotParams)
	}
	if ext, _ := local.Meta["external"].(bool); ext {
		t.Errorf("relative Ruby URL must not be marked external: %+v", local.Meta)
	}

	remote, ok := byID["http::GET::/v1/things/{p1}"]
	if !ok {
		t.Fatalf("missing Ruby http::GET::/v1/things/{p1} in %+v", rbConsumers)
	}
	assertMetaString(t, remote, "host", "api.example.org")
	if ext, _ := remote.Meta["external"].(bool); !ext {
		t.Errorf("Ruby third-party URL expected meta.external=true, got %+v", remote.Meta)
	}
	if gotParams, _ := remote.Meta["path_param_names"].([]string); !reflect.DeepEqual(gotParams, []string{"id"}) {
		t.Errorf("Ruby remote path_param_names = %v, want [id]", gotParams)
	}
}

func TestHTTPExternalConsumer_TSWrapperTemplatePreservesWrapperPath(t *testing.T) {
	if got := NormalizeHTTPPath("https://api.example.com/${path}"); got != "/{p1}" {
		t.Errorf("NormalizeHTTPPath(https://api.example.com/${path}) = %q, want /{p1}", got)
	}

	tsSrc := []byte(`
const API_URL = "https://api.example.com";

async function doFetch(path: string) {
  return fetch(` + "`${API_URL}${path}`" + `);
}

async function serverFetch(path: string) {
  return fetch(` + "`${SERVER_URL}${path}`" + `);
}

async function notify(server: string, topic: string) {
  return fetch(` + "`${server}/${topic}`" + `, { method: "POST" });
}
`)
	cs := (&HTTPExtractor{}).Extract("lib/api.ts", tsSrc, nil, nil)
	if len(cs) != 2 {
		t.Fatalf("expected 2 wrapper consumer contracts (notify dropped), got %d: %+v", len(cs), cs)
	}
	sawResolvedHost := false
	for _, c := range cs {
		if c.ID != "http::GET::/{p1}" {
			t.Errorf("wrapper contract ID = %q, want http::GET::/{p1}", c.ID)
		}
		path, _ := c.Meta["path"].(string)
		if !isWrapperPath(path) {
			t.Errorf("wrapper contract path %q must satisfy isWrapperPath", path)
		}
		if host, _ := c.Meta["host"].(string); host == "api.example.com" {
			sawResolvedHost = true
		}
	}
	if !sawResolvedHost {
		t.Errorf("expected resolved API_URL wrapper contract to retain host=api.example.com, got %+v", cs)
	}
}

func TestSameFileURLConsts_LazyEvaluation(t *testing.T) {
	src := "// Licensed under https://www.apache.org/licenses/LICENSE-2.0\nconst API_URL = \"https://api.example.com\";\n"
	fc := &sameFileURLConsts{text: src}

	if got, unresolved := resolveLeadingTemplateURL("/api/users", fc); got != "/api/users" || unresolved {
		t.Fatalf("plain route = (%q, %v), want (/api/users, false)", got, unresolved)
	}
	if got, unresolved := resolveLeadingTemplateURL("https://api.stripe.com/v1/charges", fc); got != "https://api.stripe.com/v1/charges" || unresolved {
		t.Fatalf("literal URL = (%q, %v), want literal without unresolved", got, unresolved)
	}
	if fc.parsed {
		t.Fatal("sameFileURLConsts must not scan files when no consumer has a leading placeholder or identifier fallback")
	}

	if got, unresolved := resolveLeadingTemplateURL("${API_URL}/v1/users", fc); got != "https://api.example.com/v1/users" || unresolved {
		t.Fatalf("placeholder URL = (%q, %v), want (https://api.example.com/v1/users, false)", got, unresolved)
	}
	if !fc.parsed {
		t.Fatal("expected sameFileURLConsts to parse once a leading placeholder is resolved")
	}
}
