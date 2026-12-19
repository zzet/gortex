package mcp

import (
	"testing"

	"github.com/zzet/gortex/internal/embedding"
)

func resetRerankProviderForTest(t *testing.T) {
	t.Helper()
	// Pin the baked offline provider: these policy tests must not load or
	// download user model assets. Reset publication without changing HOME.
	t.Setenv("GORTEX_POTION", "0")
	embedding.SetCodeEmbedderEnabled(false)
	embedding.SetCodeEmbedderEnabled(true)
	t.Cleanup(func() {
		embedding.SetCodeEmbedderEnabled(false)
		embedding.SetCodeEmbedderEnabled(true)
	})
}
