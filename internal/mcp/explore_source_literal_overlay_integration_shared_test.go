package mcp

import (
	"os"
	"path/filepath"
	"testing"
	"time"

	"go.uber.org/zap"

	"github.com/zzet/gortex/internal/config"
	"github.com/zzet/gortex/internal/daemon"
	"github.com/zzet/gortex/internal/graph"
	"github.com/zzet/gortex/internal/indexer"
	"github.com/zzet/gortex/internal/parser"
	"github.com/zzet/gortex/internal/parser/languages"
	"github.com/zzet/gortex/internal/query"
)

func newExploreSourceLiteralMultiRepoTestServer(t *testing.T) (*Server, string) {
	t.Helper()
	store := graph.New()
	reg := parser.NewRegistry()
	languages.RegisterAll(reg)
	base := indexer.New(store, reg, config.IndexConfig{}, zap.NewNop())
	managerPath := filepath.Join(t.TempDir(), "missing-global.yaml")
	configManager, err := config.NewConfigManager(managerPath)
	if err != nil {
		t.Fatalf("config manager: %v", err)
	}
	multi := indexer.NewMultiIndexer(store, reg, base.Search(), configManager, zap.NewNop())
	for _, prefix := range []string{"target", "other"} {
		root := t.TempDir()
		if err := os.WriteFile(filepath.Join(root, "disk.go"), []byte("package repo\nvar _ = \"needle\"\n"), 0o644); err != nil {
			t.Fatalf("write %s: %v", prefix, err)
		}
		if _, err := multi.TrackRepo(config.RepoEntry{
			Name: prefix, Path: root, Workspace: "workspace", Project: "project",
		}); err != nil {
			t.Fatalf("track %s: %v", prefix, err)
		}
	}
	engine := query.NewEngine(store)
	server := NewServer(engine, store, nil, nil, zap.NewNop(), nil, MultiRepoOptions{
		MultiIndexer: multi, ConfigManager: configManager,
	})
	manager := daemon.NewOverlayManager(time.Hour)
	server.SetOverlayManager(manager)
	const sessionID = "literal-overlay-multi-test"
	if err := manager.RegisterWithID(sessionID, "workspace"); err != nil {
		t.Fatalf("register overlay: %v", err)
	}
	return server, sessionID
}
