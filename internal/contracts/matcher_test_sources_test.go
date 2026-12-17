package contracts

import (
	"slices"
	"testing"
)

// A fake server stood up with httptest in a _test.go file registers routes
// nothing in the workspace calls: the real API is a third-party service. Those
// routes stay in the registry but are not orphans; an unconsumed production
// route still is.
func TestMatch_TestSourceContractsNotReportedAsOrphans(t *testing.T) {
	fakeSrc := []byte(`package thirdparty

import (
	"net/http"
	"net/http/httptest"
	"testing"
)

func TestSellersFallback(t *testing.T) {
	mux := http.NewServeMux()
	mux.HandleFunc("/api/sellers", func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusForbidden)
	})
	mux.HandleFunc("/api/seller/list", func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte("[]"))
	})
	srv := httptest.NewServer(mux)
	defer srv.Close()
}
`)
	prodSrc := []byte(`package api

import "net/http"

func wire(mux *http.ServeMux, h *Handler) {
	mux.HandleFunc("/api/orders", h.Orders)
	mux.HandleFunc("/api/health", h.Health)
}
`)
	ext := &HTTPExtractor{}
	fakes := ext.Extract("internal/thirdparty/client_test.go", fakeSrc, nil, nil)
	if got := sortedContractIDs(fakes); !slices.Equal(got, []string{"http::ANY::/api/seller/list", "http::ANY::/api/sellers"}) {
		t.Fatalf("httptest fake routes = %v", got)
	}
	prod := ext.Extract("internal/api/routes.go", prodSrc, nil, nil)
	if got := sortedContractIDs(prod); !slices.Equal(got, []string{"http::ANY::/api/health", "http::ANY::/api/orders"}) {
		t.Fatalf("production routes = %v", got)
	}

	reg := NewRegistry()
	reg.AddAll(fakes, "svc")
	reg.AddAll(prod, "svc")
	// A test calling a production route still pairs with it.
	reg.Add(Contract{
		ID:         "http::ANY::/api/health",
		Type:       ContractHTTP,
		Role:       RoleConsumer,
		FilePath:   "internal/api/routes_test.go",
		RepoPrefix: "svc",
	})
	// A test client calling a route nobody serves.
	reg.Add(Contract{
		ID:         "http::GET::/api/missing",
		Type:       ContractHTTP,
		Role:       RoleConsumer,
		FilePath:   "internal/api/client_test.go",
		RepoPrefix: "svc",
	})
	// A route under testdata/, stamped by the indexer as a test fixture.
	reg.Add(Contract{
		ID:         "http::GET::/fixture/only",
		Type:       ContractHTTP,
		Role:       RoleProvider,
		FilePath:   "internal/api/testdata/server.go",
		RepoPrefix: "svc",
		Meta:       map[string]any{"is_test": true, "test_source": "testdata"},
	})

	// A production route in a repo tracked under the prefix "spec": the
	// prefix is not a test directory.
	reg.Add(Contract{
		ID:         "http::GET::/api/specs",
		Type:       ContractHTTP,
		Role:       RoleProvider,
		FilePath:   "spec/internal/api/routes.go",
		RepoPrefix: "spec",
	})

	if len(reg.ByID("http::ANY::/api/sellers")) != 1 {
		t.Fatal("test-file provider must stay in the registry (`contracts list`)")
	}

	res := Match(reg)
	if got := sortedContractIDs(res.OrphanProviders); !slices.Equal(got, []string{"http::ANY::/api/orders", "http::GET::/api/specs"}) {
		t.Errorf("orphan providers = %v, want only the production routes", got)
	}
	if len(res.OrphanConsumers) != 0 {
		t.Errorf("orphan consumers = %v, want none", sortedContractIDs(res.OrphanConsumers))
	}
	if len(res.Matched) != 1 || res.Matched[0].ContractID != "http::ANY::/api/health" ||
		res.Matched[0].Consumer.FilePath != "internal/api/routes_test.go" {
		t.Errorf("test consumer must still pair with the production route: %+v", res.Matched)
	}

	var orphanIDs []string
	for _, issue := range Validate(reg, nil) {
		if issue.Kind != IssueOrphanProvider {
			t.Errorf("unexpected Validate issue %+v", issue)
			continue
		}
		orphanIDs = append(orphanIDs, issue.ContractID)
	}
	slices.Sort(orphanIDs)
	if !slices.Equal(orphanIDs, []string{"http::ANY::/api/orders", "http::GET::/api/specs"}) {
		t.Errorf("Validate orphan_provider issues = %v, want only the production routes", orphanIDs)
	}
}

func sortedContractIDs(cs []Contract) []string {
	ids := make([]string, 0, len(cs))
	for _, c := range cs {
		ids = append(ids, c.ID)
	}
	slices.Sort(ids)
	return ids
}
