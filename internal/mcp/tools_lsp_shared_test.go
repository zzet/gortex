package mcp

import (
	"context"
	"os"
	"path/filepath"
	"testing"

	"go.uber.org/zap"

	"github.com/zzet/gortex/internal/graph"
	"github.com/zzet/gortex/internal/indexer"
	"github.com/zzet/gortex/internal/semantic"
	"github.com/zzet/gortex/internal/semantic/lsp"
)

// lspEnrichmentStack is a viewStack with a semantic manager attached (no
// providers, so nothing spawns) and a real graph node to enrich.
type lspEnrichmentStack struct {
	*viewStack
	node      *graph.Node
	root      string
	authority *indexer.OutputGenerationAuthority
}

func newLSPEnrichmentStack(t *testing.T) *lspEnrichmentStack {
	t.Helper()
	stack := newViewStack(t)
	// A zero Manager registers no providers and no router. Tests that need
	// effectful admission add an available candidate explicitly.
	stack.srv.semanticMgr = &semantic.Manager{}

	var node *graph.Node
	for _, n := range stack.store.AllNodes() {
		if n.Kind == graph.KindFunction && n.RepoPrefix == "repo" && n.Name == "Keeper" {
			node = n
			break
		}
	}
	if node == nil {
		t.Fatal("the fixture indexed no repo.Keeper function to enrich")
	}
	abs, err := stack.srv.absolutePath(node.FilePath)
	if err != nil {
		t.Fatalf("absolutePath(%q): %v", node.FilePath, err)
	}
	root, err := stack.srv.workspaceRootFor(abs)
	if err != nil {
		t.Fatalf("workspaceRootFor(%q): %v", abs, err)
	}
	if root != stack.repoRoot {
		t.Fatalf("the fixture node resolves to workspace %q, want %q", root, stack.repoRoot)
	}
	return &lspEnrichmentStack{
		viewStack: stack, node: node, root: root,
		authority: stack.srv.outputGenerationAuthority(),
	}
}

// standingReceipt admits an enrichment for the owner the on-demand helper will
// name, so a later admission for the same owner supersedes it and no admission
// leaves it fulfilable. It is the only way to observe an admission that is
// abandoned immediately afterwards.
func (s *lspEnrichmentStack) standingReceipt(t *testing.T, producer string) *EnrichmentOutput {
	t.Helper()
	out, err := BeginBaseEnrichment(context.Background(), s.authority, s.srv.graph,
		producer, s.node.RepoPrefix, s.root)
	if err != nil {
		t.Fatalf("standing %s receipt: %v", producer, err)
	}
	return out
}

// The command is available, so this candidate is admitted, but its passive
// endpoint does not exist. Startup fails without spawning a subprocess. Even
// this failed attempt must name its output and remain ineligible for replay.
func registerFailingLSPCandidate(t *testing.T, srv *Server) {
	t.Helper()
	executable, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	provider := lsp.NewProviderFromSpec(&lsp.ServerSpec{
		Name: "failing-enrichment-fixture", Command: executable, Languages: []string{"go"},
		Connect: &lsp.ConnectSpec{Network: "unix", Address: filepath.Join(t.TempDir(), "absent.sock")},
	}, zap.NewNop())
	srv.semanticMgr = semantic.NewManager(semantic.Config{}, zap.NewNop())
	srv.semanticMgr.RegisterProvider(provider)
	t.Cleanup(func() {
		if err := provider.Close(); err != nil {
			t.Error(err)
		}
	})
}
