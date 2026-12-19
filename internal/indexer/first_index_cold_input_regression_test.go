//go:build !gortex_indexer_sharded || gortex_indexer_shard1

package indexer

import (
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"
	"github.com/zzet/gortex/internal/config"
	"github.com/zzet/gortex/internal/parser"
	"github.com/zzet/gortex/internal/parser/languages"
	"go.uber.org/zap"
)

func TestFirstIndexColdInputDeclarationAndDocumentCompletion(t *testing.T) {
	for _, tc := range []struct {
		name, file, source string
		shadow             bool
	}{
		{"text_direct", "doc.txt", "hello", false},
		{"text_shadow", "doc.txt", "hello", true},
		{"go_same_line", "app.go", "package app\nconst A=1; const B=2\n", false},
		{"go_grouped", "app.go", "package app\nconst (A=1; B=2)\n", false},
		{"go_neighbor_iota", "app.go", "package app\nconst A=1; const (B=iota; C)\n", false},
		{"go_computed", "app.go", "package app\nconst A=1+2; const B=A\n", false},
		{"go_same_line_shadow", "app.go", "package app\nconst A=1; const B=2\n", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			store, _ := newFirstIndexStore(t)
			if tc.shadow {
				t.Setenv("GORTEX_SHADOW_MAX_FILES", "10000")
			} else {
				t.Setenv("GORTEX_SHADOW_MAX_FILES", "0")
			}
			root := t.TempDir()
			writeFile(t, filepath.Join(root, tc.file), tc.source)
			registry := newAssetTestRegistry()
			if tc.file == "app.go" {
				registry = parser.NewRegistry()
				registry.Register(languages.NewGoExtractor())
			}
			idx := New(store, registry, config.Default().Index, zap.NewNop())
			idx.SetRepoPrefix("repo")
			t.Cleanup(idx.Close)
			_, err := idx.IndexCtx(t.Context(), root)
			require.NoError(t, err)
			_, found, err := store.GetRepoIndexState("repo")
			require.NoError(t, err)
			require.True(t, found, "successful cold input must reach provenance publication")
			require.NotEmpty(t, store.LoadFileMtimes("repo"))
		})
	}
}
