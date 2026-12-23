package mcp

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"
	"github.com/zzet/gortex/internal/config"
	"go.uber.org/zap"
)

func ackModeServer(t *testing.T, mode string) (*Server, string) {
	t.Helper()
	s, root := setupTestServer(t)
	file := filepath.Join(t.TempDir(), "config.yaml")
	body := ""
	if mode != "" {
		body = "edit:\n  ack: " + mode + "\n"
	}
	require.NoError(t, os.WriteFile(file, []byte(body), 0o600))
	cm, err := config.NewConfigManager(file)
	require.NoError(t, err)
	s = NewServer(s.engine, s.graph, s.indexer, nil, zap.NewNop(), nil, MultiRepoOptions{ConfigManager: cm})
	return s, root
}
