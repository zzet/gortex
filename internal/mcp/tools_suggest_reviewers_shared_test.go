package mcp

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"
	"go.uber.org/zap"

	"github.com/zzet/gortex/internal/config"
	"github.com/zzet/gortex/internal/graph"
	"github.com/zzet/gortex/internal/indexer"
	"github.com/zzet/gortex/internal/query"
)

// rootOnlyIndexer builds an indexer whose only job is to report repoRoot as its
// RootPath so collectRepoRoots / pickRepoRoot resolve the CODEOWNERS repo. It
// indexes nothing.
func rootOnlyIndexer(repoRoot string) *indexer.Indexer {
	reg := testRegistry()
	idx := indexer.New(graph.New(), reg, config.Default().Index, zap.NewNop())
	idx.SetRootPath(repoRoot)
	return idx
}

// reviewerTestServer builds a server over a synthetic graph with two functions
// authored by different people and a CODEOWNERS file mapping one of the files.
func reviewerTestServer(t *testing.T) (*Server, string, string) {
	t.Helper()
	repoRoot := t.TempDir()

	// CODEOWNERS maps pkg/auth/** to the @org/secteam team.
	require.NoError(t, os.MkdirAll(filepath.Join(repoRoot, ".github"), 0o755))
	require.NoError(t, os.WriteFile(
		filepath.Join(repoRoot, ".github", "CODEOWNERS"),
		[]byte("pkg/auth/ @org/secteam\n"),
		0o644,
	))

	g := graph.New()
	authID := "pkg/auth/login.go::Login"
	g.AddNode(&graph.Node{
		ID: authID, Kind: graph.KindFunction, Name: "Login",
		FilePath: "pkg/auth/login.go", StartLine: 1, EndLine: 10,
		Meta: map[string]any{"last_authored": map[string]any{
			"email": "alice@example.com", "timestamp": int64(1_700_000_000), "commit": "abc",
		}},
	})
	utilID := "pkg/util/util.go::Helper"
	g.AddNode(&graph.Node{
		ID: utilID, Kind: graph.KindFunction, Name: "Helper",
		FilePath: "pkg/util/util.go", StartLine: 1, EndLine: 10,
		Meta: map[string]any{"last_authored": map[string]any{
			"email": "bob@example.com", "timestamp": int64(1_700_000_100), "commit": "def",
		}},
	})

	srv := NewServer(query.NewEngine(g), g, nil, nil, zap.NewNop(), nil)
	// Wire a co-change link: login.go historically changes with util.go,
	// so util.go's author (bob) becomes a co-change expert.
	srv.cochangeByFile = map[string]map[string]float64{
		"pkg/auth/login.go": {"pkg/util/util.go": 0.8},
	}
	// Point the single indexer's root at the CODEOWNERS repo so the handler
	// resolves it. NewServer has no indexer here, so override collectRepoRoots
	// via the multiIndexer-less path: stash the root on a tiny test indexer.
	srv.indexer = rootOnlyIndexer(repoRoot)
	return srv, authID, repoRoot
}
