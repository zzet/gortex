package mcp

import (
	"context"
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	mcplib "github.com/mark3labs/mcp-go/mcp"
	"go.uber.org/zap"

	"github.com/zzet/gortex/internal/config"
	"github.com/zzet/gortex/internal/graph/store_sqlite"
	"github.com/zzet/gortex/internal/graphview"
	"github.com/zzet/gortex/internal/indexer"
	"github.com/zzet/gortex/internal/parser"
	"github.com/zzet/gortex/internal/parser/languages"
	"github.com/zzet/gortex/internal/query"
	"github.com/zzet/gortex/internal/reconcile"
	"github.com/zzet/gortex/internal/search"
)

const (
	refTestFamily   = "fam-ref"
	refTestCheckout = "co-ref"
	refTestSession  = "ref-session"
	refTestPrefix   = "repo"
)

type refStack struct {
	srv       *Server
	store     *store_sqlite.Store
	leases    *graphview.LeaseManager
	lifecycle *indexer.CheckoutLifecycle
	repo      string
	graphID   string

	featureCommit string
	featureTree   string
}

func refIsolateGit(t *testing.T) {
	t.Helper()
	if _, err := exec.LookPath("git"); err != nil {
		t.Skipf("git not on PATH: %v", err)
	}
	t.Setenv("GIT_CONFIG_GLOBAL", os.DevNull)
	t.Setenv("GIT_CONFIG_SYSTEM", os.DevNull)
	t.Setenv("GIT_CONFIG_NOSYSTEM", "1")
	t.Setenv("GIT_AUTHOR_NAME", "ref test")
	t.Setenv("GIT_AUTHOR_EMAIL", "ref@example.invalid")
	t.Setenv("GIT_COMMITTER_NAME", "ref test")
	t.Setenv("GIT_COMMITTER_EMAIL", "ref@example.invalid")
	t.Setenv("GIT_TERMINAL_PROMPT", "0")
}

func refGit(t *testing.T, dir string, args ...string) string {
	t.Helper()
	out, err := exec.Command("git", append([]string{"-C", dir}, args...)...).CombinedOutput()
	if err != nil {
		t.Fatalf("git %s: %v\n%s", strings.Join(args, " "), err, out)
	}
	return strings.TrimSpace(string(out))
}

func refWriteFiles(t *testing.T, dir string, files map[string]string) {
	t.Helper()
	for name, body := range files {
		if err := os.WriteFile(filepath.Join(dir, name), []byte(body), 0o644); err != nil {
			t.Fatalf("write %s: %v", name, err)
		}
	}
}

// newRefStack is newUnadmittedRefStack plus the one lifecycle action the
// reconciler-driven path performs and a hand-written catalog cannot imply:
// opening the repository's admission.
//
// Serving a ref view acquires a repository read on the graph it composes over
// (indexer.(*CheckoutLifecycle).EnsureRefView, ref_view_service.go:44), and a
// read may only be admitted against an owner this process registered. In
// production bindDedicatedGraph registers it while writing the very rows
// seedRefCatalog writes by hand (checkout_lifecycle.go:826, :866), reached from
// recordCheckout on both the boot seed and the track path. RegisterRepositoryOwner
// is that same privileged boundary, and it revalidates the catalog identity
// rather than trusting the fixture, so the seeded rows still have to be
// authority-valid for this to succeed.
func newRefStack(t *testing.T) *refStack {
	t.Helper()
	stack := newUnadmittedRefStack(t)
	if err := stack.lifecycle.RegisterRepositoryOwner(context.Background(), stack.graphID); err != nil {
		t.Fatalf("register the repository owner: %v", err)
	}
	return stack
}

// newUnadmittedRefStack builds the repository, indexes main, writes the catalog
// identity the reconciler would have written, and wires a server that can serve
// views of committed state — but leaves the repository's admission closed, the
// state a graph is in before its owner is registered.
func newUnadmittedRefStack(t *testing.T) *refStack {
	t.Helper()
	refIsolateGit(t)

	base := t.TempDir()
	repo := filepath.Join(base, "repo")
	if err := os.MkdirAll(repo, 0o755); err != nil {
		t.Fatalf("mkdir repo: %v", err)
	}
	resolved, err := filepath.EvalSymlinks(repo)
	if err == nil {
		repo = resolved
	}

	refWriteFiles(t, repo, map[string]string{
		".gortex.yaml": "workspace: main-ws\n",
		"keep.go":      "package repo\n\nfunc Keeper() {}\n",
		"edit.go":      "package repo\n\nfunc Old() {}\n",
	})
	refGit(t, repo, "init", "--initial-branch=main")
	refGit(t, repo, "add", "-A")
	refGit(t, repo, "commit", "-m", "main")
	headTree := refGit(t, repo, "rev-parse", "HEAD^{tree}")

	refGit(t, repo, "switch", "--force-create", "feature", "main")
	refWriteFiles(t, repo, map[string]string{
		"edit.go":  "package repo\n\nfunc New() {}\n",
		"added.go": "package repo\n\nfunc Fresh() {}\n",
	})
	refGit(t, repo, "add", "-A")
	refGit(t, repo, "commit", "-m", "feature")
	featureCommit := refGit(t, repo, "rev-parse", "HEAD^{commit}")
	featureTree := refGit(t, repo, "rev-parse", "HEAD^{tree}")
	refGit(t, repo, "tag", "v1", featureCommit)
	refGit(t, repo, "update-ref", "refs/remotes/origin/feature", featureCommit)
	refGit(t, repo, "switch", "--force", "main")

	store, err := store_sqlite.Open(filepath.Join(base, "store.sqlite"))
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	t.Cleanup(func() { _ = store.Close() })

	cfgPath := filepath.Join(base, "config.yaml")
	gc := &config.GlobalConfig{Repos: []config.RepoEntry{{Path: repo, Name: refTestPrefix}}}
	gc.SetConfigPath(cfgPath)
	if err := gc.Save(); err != nil {
		t.Fatalf("save config: %v", err)
	}
	cm, err := config.NewConfigManager(cfgPath)
	if err != nil {
		t.Fatalf("config manager: %v", err)
	}

	reg := parser.NewRegistry()
	languages.RegisterAll(reg)
	bm := search.NewNull()
	mi := indexer.NewMultiIndexer(store, reg, bm, cm, zap.NewNop())
	registerMCPFixtureRepos(t, mi, cm)

	graphID := indexer.GraphIDFor(refTestPrefix)
	seedRefCatalog(t, store, graphID, repo, headTree)

	leases := graphview.NewLeaseManager()
	lifecycle, err := indexer.NewCheckoutLifecycle(indexer.CheckoutLifecycleConfig{
		MultiIndexer:  mi,
		ConfigManager: cm,
		Graph:         store,
		Logger:        zap.NewNop(),
		ViewLeases:    leases,
	})
	if err != nil {
		t.Fatalf("build the lifecycle: %v", err)
	}

	eng := query.NewEngine(store)
	eng.SetSearch(bm)
	srv := NewServer(eng, store, nil, nil, zap.NewNop(), nil, MultiRepoOptions{
		MultiIndexer:      mi,
		ConfigManager:     cm,
		CheckoutLifecycle: lifecycle,
	})
	srv.SetMaterializer(&graphview.Materializer{Store: store, Catalog: store.Catalog(), Leases: leases})

	return &refStack{
		srv: srv, store: store, leases: leases, lifecycle: lifecycle,
		repo: repo, graphID: graphID,
		featureCommit: featureCommit, featureTree: featureTree,
	}
}

func seedRefCatalog(t *testing.T, store *store_sqlite.Store, graphID, repo, headTree string) {
	t.Helper()
	ctx := context.Background()
	catalog := store.Catalog()
	if err := catalog.UpsertRepositoryFamily(ctx, store_sqlite.RepositoryFamily{
		FamilyID:          refTestFamily,
		CommonDirIdentity: filepath.Join(repo, ".git"),
		State:             reconcile.FamilyStateReady,
		CreatedAt:         100,
		LastSeen:          100,
	}); err != nil {
		t.Fatalf("UpsertRepositoryFamily: %v", err)
	}
	if err := catalog.UpsertCheckout(ctx, store_sqlite.Checkout{
		CheckoutID:    refTestCheckout,
		Incarnation:   "inc-ref",
		FamilyID:      refTestFamily,
		RootPath:      repo,
		GitDir:        filepath.Join(repo, ".git"),
		AdminName:     "@main",
		State:         store_sqlite.CheckoutStateReady,
		DesiredMode:   store_sqlite.CheckoutModeDedicated,
		EffectiveMode: store_sqlite.CheckoutModeDedicated,
		HeadRef:       "refs/heads/main",
		HeadTree:      headTree,
		LastSeen:      101,
	}); err != nil {
		t.Fatalf("UpsertCheckout: %v", err)
	}
	if err := catalog.UpsertDedicatedGraph(ctx, store_sqlite.DedicatedGraph{
		GraphID:         graphID,
		OwnerCheckoutID: refTestCheckout,
		RepoPrefix:      refTestPrefix,
		FamilyID:        refTestFamily,
		IsPrimaryBase:   true,
		State:           reconcile.GraphStateReady,
	}); err != nil {
		t.Fatalf("UpsertDedicatedGraph: %v", err)
	}
}

// dirty rewrites a file in the working tree without committing it. The bytes
// it leaves behind are what a working-copy read returns and what a view of
// committed state must never return.
func (r *refStack) dirty(t *testing.T, name, body string) {
	t.Helper()
	refWriteFiles(t, r.repo, map[string]string{name: body})
}

func refSelector(kind, value string) map[string]any {
	return map[string]any{"kind": kind, "value": value}
}

// call drives one request through the whole tool middleware into a real
// handler, exactly as a client would.
func (r *refStack) call(
	t *testing.T,
	tool string,
	view map[string]any,
	args map[string]any,
	handler func(context.Context, mcplib.CallToolRequest) (*mcplib.CallToolResult, error),
) (*mcplib.CallToolResult, error) {
	t.Helper()
	if args == nil {
		args = map[string]any{}
	}
	if view != nil {
		merged := map[string]any{}
		for k, v := range view {
			merged[k] = v
		}
		if _, named := merged["graph_id"]; !named {
			merged["graph_id"] = r.graphID
		}
		args["view"] = merged
	}
	req := mcplib.CallToolRequest{}
	req.Params.Name = tool
	req.Params.Arguments = args
	ctx := WithSessionCWD(WithSessionID(context.Background(), refTestSession), r.repo)
	return r.srv.wrapToolHandler(handler)(ctx, req)
}

func (r *refStack) readFile(t *testing.T, view map[string]any, path string) (*mcplib.CallToolResult, error) {
	t.Helper()
	return r.call(t, "read_file", view, map[string]any{"path": path}, r.srv.handleReadFile)
}

// awaitRefViewReady polls EnsureRefView until the committed view has published
// a generation, preventing cold-build grace expiry (view_building) from racing
// assertions about a ready view.
func (r *refStack) awaitRefViewReady(t *testing.T, kind graphview.SelectorKind, value string) {
	t.Helper()
	deadline := time.Now().Add(30 * time.Second)
	for {
		res, err := r.lifecycle.EnsureRefView(context.Background(), indexer.RefViewSelection{
			GraphID:       r.graphID,
			SelectorKind:  refSelectorKind(kind),
			SelectorValue: value,
		})
		if err != nil {
			t.Fatalf("await ref view %s %q: %v", kind, value, err)
		}
		if res.State == store_sqlite.RefViewReady && res.GenerationID > 0 {
			return
		}
		if res.State == store_sqlite.RefViewFailed {
			t.Fatalf("ref view %s %q failed to build", kind, value)
		}
		if time.Now().After(deadline) {
			t.Fatalf("ref view %s %q did not become ready (state=%s)", kind, value, res.State)
		}
		time.Sleep(25 * time.Millisecond)
	}
}

func refResultObject(t *testing.T, res *mcplib.CallToolResult) map[string]any {
	t.Helper()
	var obj map[string]any
	if err := json.Unmarshal([]byte(viewResultText(t, res)), &obj); err != nil {
		t.Fatalf("unmarshal result: %v\n%s", err, viewResultText(t, res))
	}
	return obj
}

func refResultString(t *testing.T, obj map[string]any, key string) string {
	t.Helper()
	value, _ := obj[key].(string)
	return value
}

// refViewGeneration reads the one ref-view generation the fixture published.
func (r *refStack) refViewGeneration(t *testing.T) int64 {
	t.Helper()
	rows, err := r.store.Catalog().ListViewGenerations(context.Background(), store_sqlite.ViewGenerationFilter{
		GraphID: r.graphID,
	})
	if err != nil {
		t.Fatalf("list generations: %v", err)
	}
	for _, row := range rows {
		if row.OwnerKind == "ref_view" && row.State == store_sqlite.ViewGenerationReady {
			return row.GenerationID
		}
	}
	t.Fatalf("no ref view generation was published: %+v", rows)
	return 0
}
