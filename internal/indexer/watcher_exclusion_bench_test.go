//go:build !gortex_indexer_sharded || gortex_indexer_shard1

package indexer

import (
	"os"
	"path/filepath"
	"testing"

	"go.uber.org/zap"

	"github.com/zzet/gortex/internal/config"
	"github.com/zzet/gortex/internal/excludes"
)

var watcherExclusionResult bool

// BenchmarkWatcherExclusion measures warm-cache event checks. Fixture creation
// and each path's first per-folder ignore-file read are outside the timed loop.
func BenchmarkWatcherExclusion(b *testing.B) {
	for _, negation := range []bool{false, true} {
		name := "without_negation"
		if negation {
			name = "with_gitkeep"
		}
		b.Run(name, func(b *testing.B) {
			root := b.TempDir()
			writeWatcherExclusionFixture(b, root)
			patterns := append([]string{}, excludes.Builtin...)
			if negation {
				patterns = append(patterns, "!.gitkeep")
			}
			w, err := NewWatcher(&Indexer{rootPath: root}, config.WatchConfig{Exclude: patterns}, zap.NewNop())
			if err != nil {
				b.Fatal(err)
			}
			filter := &watcherExcludeFilter{w: w}
			for _, tc := range []struct{ name, rel string }{
				{"admitted_file", "src/main.go"},
				{"admitted_folder", "src"},
				{"ignored_tree", "node_modules/pkg/index.js"},
				{"deep_ignored_tree", "node_modules/pkg/a/b/c/d/e/f/index.js"},
				{"mcp", ".claude/mcp.json"},
			} {
				path := filepath.Join(root, tc.rel)
				b.Run(tc.name, func(b *testing.B) {
					b.Run("backend", func(b *testing.B) {
						watcherExclusionResult = filter.ShouldInclude(path)
						b.ReportAllocs()
						b.ResetTimer()
						for i := 0; i < b.N; i++ {
							watcherExclusionResult = filter.ShouldInclude(path)
						}
					})
					b.Run("full", func(b *testing.B) {
						watcherExclusionResult = w.isExcluded(path)
						b.ReportAllocs()
						b.ResetTimer()
						for i := 0; i < b.N; i++ {
							watcherExclusionResult = w.isExcluded(path)
						}
					})
				})
			}
		})
	}
}

// BenchmarkWatcherManagedExclusion measures the backend filter as the daemon
// runs it: the policy comes from a ConfigManager, whose ignore files are on
// disk.
func BenchmarkWatcherManagedExclusion(b *testing.B) {
	root := b.TempDir()
	writeWatcherExclusionFixture(b, root)
	if err := os.Mkdir(filepath.Join(root, ".git"), 0o755); err != nil {
		b.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, ".gitignore"), []byte("*.log\n/dist/\n.env\n!.env.example\n"), 0o644); err != nil {
		b.Fatal(err)
	}
	cm, err := config.NewConfigManager(filepath.Join(b.TempDir(), "config.yaml"))
	if err != nil {
		b.Fatal(err)
	}
	cm.LoadWorkspaceConfig("app", root)
	w, err := NewWatcher(&Indexer{rootPath: root}, config.WatchConfig{}, zap.NewNop())
	if err != nil {
		b.Fatal(err)
	}
	// Stop before the fixture is deleted: the scheduled policy check would
	// see its ignore file vanish and reconcile.
	w.degradedNoFsnotify = true
	b.Cleanup(func() {
		if err := w.Stop(); err != nil {
			b.Error(err)
		}
	})
	w.currentExcludePatterns = func() []string { return cm.EffectiveExclude("app") }
	w.currentIncludePatterns = func() []string { return cm.EffectiveInclude("app") }
	w.excludePolicyPatterns = cm.EffectiveExclude("app")
	w.excludePolicyMatcher = excludes.New(w.excludePolicyPatterns)
	filter := &watcherExcludeFilter{w: w}
	for _, tc := range []struct{ name, rel string }{
		{"admitted_file", "src/main.go"},
		{"ignored_tree", "node_modules/pkg/index.js"},
		{"deep_ignored_tree", "node_modules/pkg/a/b/c/d/e/f/index.js"},
		{"git_object", ".git/objects/ab/cdef0123456789"},
	} {
		path := filepath.Join(root, tc.rel)
		b.Run(tc.name, func(b *testing.B) {
			b.ReportAllocs()
			for b.Loop() {
				watcherExclusionResult = filter.ShouldInclude(path)
			}
		})
	}
}
