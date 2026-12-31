//go:build !gortex_indexer_sharded || gortex_indexer_shard1

package indexer

import (
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"testing"

	"github.com/stretchr/testify/require"
	"go.uber.org/zap"

	"github.com/zzet/gortex/internal/config"
	"github.com/zzet/gortex/internal/graph"
	"github.com/zzet/gortex/internal/parser"
	"github.com/zzet/gortex/internal/parser/languages"
	"github.com/zzet/gortex/internal/search"
)

// TestJavaAnonymousComparatorFreshAndSave models Gson's LinkedTreeMap /
// LinkedHashTreeMap pattern: each class declares its own private static
// anonymous Comparator<Comparable>, and LinkedHashTreeMap invokes
// comparator.compare(key, nearest.key) on an externally-typed Comparator
// field. Neither a fresh index nor a save may bind that call (even
// speculatively) to an unreachable private anonymous Comparator, and both
// states must agree.
func TestJavaAnonymousComparatorFreshAndSave(t *testing.T) {
	const linkedTreeMap = `package com.google.gson.internal;

import java.util.AbstractMap;
import java.util.Comparator;

public final class LinkedTreeMap<K, V> extends AbstractMap<K, V> {
  private static final Comparator<Comparable> NATURAL_ORDER = new Comparator<Comparable>() {
    @Override
    public int compare(Comparable a, Comparable b) {
      return a.compareTo(b);
    }
  };

  private final Comparator<? super K> comparator;

  public LinkedTreeMap(Comparator<? super K> comparator) {
    this.comparator = comparator != null ? comparator : (Comparator) NATURAL_ORDER;
  }

  int lookup(K key, K nearestKey) {
    return comparator.compare(key, nearestKey);
  }
}
`
	const linkedHashTreeMap = `package com.google.gson.internal;

import java.util.AbstractMap;
import java.util.Comparator;

public final class LinkedHashTreeMap<K, V> extends AbstractMap<K, V> {
  // Extra line so the anonymous Comparator starts on a different line than in LinkedTreeMap.
  private static final Comparator<Comparable> NATURAL_ORDER = new Comparator<Comparable>() {
    @Override
    public int compare(Comparable a, Comparable b) {
      return a.compareTo(b);
    }
  };

  Comparator<? super K> comparator;

  public LinkedHashTreeMap(Comparator<? super K> comparator) {
    this.comparator = comparator != null ? comparator : (Comparator) NATURAL_ORDER;
  }

  int find(K key, K nearestKey) {
    return comparator.compare(key, nearestKey);
  }
}
`
	collectCompareCalls := func(g graph.Store) []string {
		var out []string
		for _, e := range g.AllEdges() {
			if e.Kind == graph.EdgeCalls && (e.From == "gson/com/google/gson/internal/LinkedHashTreeMap.java::LinkedHashTreeMap.find" ||
				e.From == "com/google/gson/internal/LinkedHashTreeMap.java::LinkedHashTreeMap.find" ||
				e.From == "gson/com/google/gson/internal/LinkedTreeMap.java::LinkedTreeMap.lookup" ||
				e.From == "com/google/gson/internal/LinkedTreeMap.java::LinkedTreeMap.lookup") {
				out = append(out, fmt.Sprintf("%s -[%s (%s, spec=%v)]-> %s", e.From, e.Kind, e.Origin, e.IsSpeculative(), e.To))
			}
		}
		sort.Strings(out)
		return out
	}

	writeFixture := func(t *testing.T, root string) (string, string) {
		t.Helper()
		ltmPath := filepath.Join(root, "com", "google", "gson", "internal", "LinkedTreeMap.java")
		lhtmPath := filepath.Join(root, "com", "google", "gson", "internal", "LinkedHashTreeMap.java")
		require.NoError(t, os.MkdirAll(filepath.Dir(ltmPath), 0o755))
		writeFile(t, ltmPath, linkedTreeMap)
		writeFile(t, lhtmPath, linkedHashTreeMap)
		return ltmPath, lhtmPath
	}

	t.Run("multi_indexer_fresh_and_save", func(t *testing.T) {
		repoDir := filepath.Join(t.TempDir(), "gson")
		ltmPath, lhtmPath := writeFixture(t, repoDir)

		cfgPath := filepath.Join(t.TempDir(), "config.yaml")
		gc := &config.GlobalConfig{Repos: []config.RepoEntry{{Path: repoDir, Name: "gson"}}}
		gc.SetConfigPath(cfgPath)
		require.NoError(t, gc.Save())
		cm, err := config.NewConfigManager(cfgPath)
		require.NoError(t, err)

		reg := parser.NewRegistry()
		reg.Register(languages.NewJavaExtractor())
		g := graph.New()
		mi := NewMultiIndexer(g, reg, search.NewNull(), cm, zap.NewNop())
		_, err = mi.IndexAll()
		require.NoError(t, err)

		want := []string{
			"gson/com/google/gson/internal/LinkedHashTreeMap.java::LinkedHashTreeMap.find -[calls (, spec=false)]-> unresolved::*.compare",
			"gson/com/google/gson/internal/LinkedTreeMap.java::LinkedTreeMap.lookup -[calls (, spec=false)]-> unresolved::*.compare",
		}
		require.Equal(t, want, collectCompareCalls(g), "fresh IndexAll must keep comparator.compare unresolved")

		writeFile(t, lhtmPath, linkedHashTreeMap+"\n// saved\n")
		_, err = mi.IncrementalReindexRepo("gson", []string{lhtmPath})
		require.NoError(t, err)
		require.Equal(t, want, collectCompareCalls(g), "after saving LinkedHashTreeMap.java")

		writeFile(t, ltmPath, linkedTreeMap+"\n// saved\n")
		_, err = mi.IncrementalReindexRepo("gson", []string{ltmPath})
		require.NoError(t, err)
		require.Equal(t, want, collectCompareCalls(g), "after saving LinkedTreeMap.java")
	})

	t.Run("sqlite_indexer_fresh_and_save", func(t *testing.T) {
		dir := t.TempDir()
		ltmPath, lhtmPath := writeFixture(t, dir)

		idx, _ := newSQLiteIndexer(t)
		idx.SetRootPath(dir)
		_, err := idx.Index(dir)
		require.NoError(t, err)

		want := []string{
			"com/google/gson/internal/LinkedHashTreeMap.java::LinkedHashTreeMap.find -[calls (, spec=false)]-> unresolved::*.compare",
			"com/google/gson/internal/LinkedTreeMap.java::LinkedTreeMap.lookup -[calls (, spec=false)]-> unresolved::*.compare",
		}
		require.Equal(t, want, collectCompareCalls(idx.Graph()), "fresh SQLite Index must keep comparator.compare unresolved")

		writeFile(t, lhtmPath, linkedHashTreeMap+"\n// saved\n")
		_, err = idx.IncrementalReindexPaths(dir, []string{lhtmPath})
		require.NoError(t, err)
		require.Equal(t, want, collectCompareCalls(idx.Graph()), "after saving LinkedHashTreeMap.java")

		writeFile(t, ltmPath, linkedTreeMap+"\n// saved\n")
		_, err = idx.IncrementalReindexPaths(dir, []string{ltmPath})
		require.NoError(t, err)
		require.Equal(t, want, collectCompareCalls(idx.Graph()), "after saving LinkedTreeMap.java")
	})

	t.Run("single_anonymous_comparator_fresh_and_save", func(t *testing.T) {
		const linkedHashTreeMapNoOwnAnon = `package com.google.gson.internal;

import java.util.AbstractMap;
import java.util.Comparator;

public final class LinkedHashTreeMap<K, V> extends AbstractMap<K, V> {
  Comparator<? super K> comparator;

  int find(K key, K nearestKey) {
    return comparator.compare(key, nearestKey);
  }
}
`
		repoDir := filepath.Join(t.TempDir(), "gson")
		ltmPath := filepath.Join(repoDir, "com", "google", "gson", "internal", "LinkedTreeMap.java")
		lhtmPath := filepath.Join(repoDir, "com", "google", "gson", "internal", "LinkedHashTreeMap.java")
		require.NoError(t, os.MkdirAll(filepath.Dir(ltmPath), 0o755))
		writeFile(t, ltmPath, linkedTreeMap)
		writeFile(t, lhtmPath, linkedHashTreeMapNoOwnAnon)

		cfgPath := filepath.Join(t.TempDir(), "config.yaml")
		gc := &config.GlobalConfig{Repos: []config.RepoEntry{{Path: repoDir, Name: "gson"}}}
		gc.SetConfigPath(cfgPath)
		require.NoError(t, gc.Save())
		cm, err := config.NewConfigManager(cfgPath)
		require.NoError(t, err)

		reg := parser.NewRegistry()
		reg.Register(languages.NewJavaExtractor())
		g := graph.New()
		mi := NewMultiIndexer(g, reg, search.NewNull(), cm, zap.NewNop())
		_, err = mi.IndexAll()
		require.NoError(t, err)

		want := []string{
			"gson/com/google/gson/internal/LinkedHashTreeMap.java::LinkedHashTreeMap.find -[calls (, spec=false)]-> unresolved::*.compare",
			"gson/com/google/gson/internal/LinkedTreeMap.java::LinkedTreeMap.lookup -[calls (, spec=false)]-> unresolved::*.compare",
		}
		require.Equal(t, want, collectCompareCalls(g), "fresh IndexAll")

		writeFile(t, lhtmPath, linkedHashTreeMapNoOwnAnon+"\n// saved\n")
		_, err = mi.IncrementalReindexRepo("gson", []string{lhtmPath})
		require.NoError(t, err)
		require.Equal(t, want, collectCompareCalls(g), "after saving LinkedHashTreeMap.java")
	})
}
