package indexer

import (
	"fmt"
	"os"
	"path/filepath"
	"testing"

	"go.uber.org/zap"

	"github.com/zzet/gortex/internal/config"
	"github.com/zzet/gortex/internal/graph"
	"github.com/zzet/gortex/internal/graph/store_sqlite"
)

// editDeltaBuilder is the property builder, with a development logger when
// GX_EDIT_DELTA_DEBUG is set.
func editDeltaBuilder(t *testing.T, b *SparseGenerationBuilder) *SparseGenerationBuilder {
	t.Helper()
	if os.Getenv("GX_EDIT_DELTA_DEBUG") != "" {
		logger, _ := zap.NewDevelopment()
		b.Logger = logger
	}
	return b
}

// editDeltaTriangulate returns the node and edge rows on which the delta view
// and the primary disagree and the delta view also disagrees with a whole
// index.
func editDeltaTriangulate(delta, primary, flat graph.Reader) []string {
	var bad []string
	check := func(d, p, f []string) {
		count := func(rows []string) map[string]int {
			out := make(map[string]int, len(rows))
			for _, r := range rows {
				out[r]++
			}
			return out
		}
		dc, pc, fc := count(d), count(p), count(f)
		seen := map[string]struct{}{}
		for _, rows := range [][]string{d, p} {
			for _, r := range rows {
				if _, dup := seen[r]; dup {
					continue
				}
				seen[r] = struct{}{}
				if dc[r] != pc[r] && dc[r] != fc[r] {
					bad = append(bad, fmt.Sprintf("delta=%d primary=%d flat=%d %s", dc[r], pc[r], fc[r], r))
				}
			}
		}
	}
	check(builderRenderNodes(delta.AllNodes()), builderRenderNodes(primary.AllNodes()), builderRenderNodes(flat.AllNodes()))
	check(builderRenderEdges(delta.AllEdges()), builderRenderEdges(primary.AllEdges()), builderRenderEdges(flat.AllEdges()))
	return bad
}

// primaryPerSaveOf indexes HEAD of repoDir whole into a fresh store, brings a
// scratch checkout to the working tree's bytes at paths, and applies them
// through the primary per-save path.
func primaryPerSaveOf(t *testing.T, repoDir string, paths []string, cfg config.IndexConfig) *store_sqlite.Store {
	t.Helper()
	scratch := builderTempDir(t, "primary")
	builderGit(t, repoDir, "worktree", "add", "--detach", scratch, "HEAD")
	store := builderOpenStore(t, "primary")
	idx := New(store, builderRegistry(), cfg, zap.NewNop())
	t.Cleanup(func() { idx.Close() })
	idx.SetRepoPrefix(builderRepoPrefix)
	idx.SetWorkspaceID(builderRepoPrefix)
	idx.SetProjectID(builderRepoPrefix)
	if _, err := idx.Index(scratch); err != nil {
		t.Fatalf("primary index: %v", err)
	}
	for _, rel := range paths {
		src := filepath.Join(repoDir, filepath.FromSlash(rel))
		dst := filepath.Join(scratch, filepath.FromSlash(rel))
		data, err := os.ReadFile(src)
		switch {
		case err == nil:
			if err := os.MkdirAll(filepath.Dir(dst), 0o755); err != nil {
				t.Fatalf("mkdir %s: %v", dst, err)
			}
			if err := os.WriteFile(dst, data, 0o644); err != nil {
				t.Fatalf("write %s: %v", dst, err)
			}
		case os.IsNotExist(err):
			_ = os.Remove(dst)
		default:
			t.Fatalf("read %s: %v", src, err)
		}
	}
	if _, err := idx.IncrementalReindexPaths(scratch, paths); err != nil {
		t.Fatalf("primary per-save: %v", err)
	}
	return store
}
