package serverstack

import (
	"testing"

	"github.com/stretchr/testify/assert"

	"github.com/zzet/gortex/internal/config"
	"github.com/zzet/gortex/internal/semantic"
)

// TestSemanticProviderConfigCopiesEveryField checks that a configured
// provider reaches the semantic layer whole, including max_parallel (#2312),
// which daemon-mode LSP registration passes to lsp.NewProvider.
func TestSemanticProviderConfigCopiesEveryField(t *testing.T) {
	got := semanticProviderConfig(config.SemanticProviderConfig{
		Name:        "gopls",
		Command:     "/usr/local/bin/gopls",
		Args:        []string{"serve"},
		Languages:   []string{"go"},
		Priority:    7,
		Enabled:     true,
		Mode:        "callgraph",
		Daemon:      true,
		MaxParallel: 4,
		Env:         []string{"GOFLAGS=-mod=mod"},
		Connect:     &config.SemanticConnectConfig{Network: "tcp", Address: "127.0.0.1:9000", FallbackSpawn: true},
	})

	assert.Equal(t, semantic.ProviderConfig{
		Name:        "gopls",
		Command:     "/usr/local/bin/gopls",
		Args:        []string{"serve"},
		Languages:   []string{"go"},
		Priority:    7,
		Enabled:     true,
		Mode:        "callgraph",
		Daemon:      true,
		MaxParallel: 4,
		Env:         []string{"GOFLAGS=-mod=mod"},
		Connect:     &semantic.ConnectConfig{Network: "tcp", Address: "127.0.0.1:9000", FallbackSpawn: true},
	}, got)
}

func TestSemanticProviderConfigWithoutConnect(t *testing.T) {
	got := semanticProviderConfig(config.SemanticProviderConfig{Name: "pyright", Daemon: true, MaxParallel: 2})

	assert.Nil(t, got.Connect)
	assert.Equal(t, 2, got.MaxParallel)
}
