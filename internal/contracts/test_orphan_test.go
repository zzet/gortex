package contracts

import (
	"testing"
)

// A fake server in a Go test registers routes nothing in the workspace calls,
// and those routes must not read as orphan providers.
func TestMatch_TestFileContractsAreNotOrphans(t *testing.T) {
	fake := (&HTTPExtractor{}).Extract("internal/thirdparty/client_test.go", []byte(`package thirdparty

import (
	"net/http"
	"net/http/httptest"
	"testing"
)

func TestSellersFallback(t *testing.T) {
	mux := http.NewServeMux()
	mux.HandleFunc("/api/sellers", func(w http.ResponseWriter, r *http.Request) {})
	srv := httptest.NewServer(mux)
	defer srv.Close()
}
`), nil, nil)
	if len(fake) != 1 || fake[0].Role != RoleProvider {
		t.Fatalf("expected one provider from the fake server, got %+v", fake)
	}

	reg := NewRegistry()
	reg.Add(fake[0])
	for _, c := range []Contract{
		{ID: "http::GET::/fixture", Role: RoleProvider, FilePath: "parser/testdata/server.go"},
		{ID: "http::GET::/from-test", Role: RoleConsumer, FilePath: "web/api.test.ts"},
		{ID: "http::GET::/unused", Role: RoleProvider, FilePath: "api/server.go"},
		{ID: "http::GET::/missing", Role: RoleConsumer, FilePath: "web/api.ts"},
	} {
		c.Type = ContractHTTP
		reg.Add(c)
	}

	res := Match(reg)
	if len(res.OrphanProviders) != 1 || res.OrphanProviders[0].ID != "http::GET::/unused" {
		t.Errorf("expected only the production provider as orphan, got %+v", res.OrphanProviders)
	}
	if len(res.OrphanConsumers) != 1 || res.OrphanConsumers[0].ID != "http::GET::/missing" {
		t.Errorf("expected only the production consumer as orphan, got %+v", res.OrphanConsumers)
	}

	issues := Validate(reg, nil)
	if len(issues) != 2 || issues[0].ContractID != "http::GET::/missing" || issues[1].ContractID != "http::GET::/unused" {
		t.Errorf("expected Validate to report only the production orphans, got %+v", issues)
	}
	if len(reg.All()) != 5 {
		t.Errorf("test-file contracts must stay listed in the registry, got %d", len(reg.All()))
	}
}

func TestMatch_TestFileContractsStillPair(t *testing.T) {
	reg := NewRegistry()
	for _, c := range []Contract{
		{ID: "http::GET::/api/users", Type: ContractHTTP, Role: RoleProvider, FilePath: "api/server.go"},
		{ID: "http::GET::/api/users", Type: ContractHTTP, Role: RoleConsumer, FilePath: "api/server_test.go"},
		// Paired by the canonical RPC join, which works on the orphan lists.
		{ID: "grpc::billing.v1.Users::GetUser", Type: ContractGRPC, Role: RoleProvider, FilePath: "users.proto"},
		{ID: "grpc::Users::getUser", Type: ContractGRPC, Role: RoleConsumer, FilePath: "web/users.test.ts"},
	} {
		reg.Add(c)
	}

	res := Match(reg)
	if len(res.Matched) != 2 || len(res.OrphanProviders) != 0 || len(res.OrphanConsumers) != 0 {
		t.Fatalf("expected two pairs and no orphans, got %+v", res)
	}
}

// A repository whose own name is a test marker is not test code.
func TestMatch_RepoNamedLikeTestDirKeepsOrphans(t *testing.T) {
	reg := NewRegistry()
	reg.Add(Contract{
		ID: "http::GET::/unused", Type: ContractHTTP, Role: RoleProvider,
		FilePath: "spec/api/server.go", RepoPrefix: "spec",
	})

	if res := Match(reg); len(res.OrphanProviders) != 1 {
		t.Fatalf("expected the provider to stay an orphan, got %+v", res.OrphanProviders)
	}
}

// Fixture paths like bench/fixtures/ and __fixtures__/ match no test-file
// convention, so the is_test stamp the indexer puts on their contracts is what
// keeps them out of the orphan reports.
func TestMatch_StampedFixtureContractsAreNotOrphans(t *testing.T) {
	reg := NewRegistry()
	for _, c := range []Contract{
		{
			ID: "http::GET::/bench/users", Role: RoleProvider, FilePath: "bench/fixtures/go-http/server.go",
			Meta: map[string]any{"is_test": true, "test_source": "bench_fixtures"},
		},
		{
			ID: "http::GET::/fixture/orders", Role: RoleConsumer, FilePath: "web/src/__fixtures__/orders.ts",
			Meta: map[string]any{"is_test": true, "test_source": "js_fixtures"},
		},
		{ID: "http::GET::/unused", Role: RoleProvider, FilePath: "api/server.go"},
	} {
		c.Type = ContractHTTP
		reg.Add(c)
	}

	res := Match(reg)
	if len(res.OrphanProviders) != 1 || res.OrphanProviders[0].ID != "http::GET::/unused" {
		t.Errorf("expected only the production provider as orphan, got %+v", res.OrphanProviders)
	}
	if len(res.OrphanConsumers) != 0 {
		t.Errorf("expected no orphan consumers, got %+v", res.OrphanConsumers)
	}

	issues := Validate(reg, nil)
	if len(issues) != 1 || issues[0].ContractID != "http::GET::/unused" {
		t.Errorf("expected Validate to report only the production orphan, got %+v", issues)
	}
}
