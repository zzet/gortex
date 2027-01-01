//go:build !gortex_indexer_sharded || gortex_indexer_shard1

package indexer

import (
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"sort"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
	"go.uber.org/zap"

	"github.com/zzet/gortex/internal/config"
	"github.com/zzet/gortex/internal/graph"
	"github.com/zzet/gortex/internal/parser"
	"github.com/zzet/gortex/internal/parser/languages"
	"github.com/zzet/gortex/internal/search"
	"github.com/zzet/gortex/internal/semantic"
	"github.com/zzet/gortex/internal/semantic/tstypes"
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

// TestJavaQualifiedStaticCallFreshAndSave models jsoup's
// HttpConnection.Response.execute, which calls RequestDispatch.get(req, prevRes)
// while the enclosing HttpConnection declares its own get(). The class written
// in front of the call decides its target, not the enclosing classes, from a
// nested and from an anonymous class alike, on a fresh index and after a save.
func TestJavaQualifiedStaticCallFreshAndSave(t *testing.T) {
	const httpConnection = `package org.jsoup.helper;

import java.util.Objects;

public class HttpConnection {
  public Document get() { return null; }
  static HttpConnection connect(String url) { return null; }
  static boolean equals(Object a, Object b) { return a == b; }

  public static class Response {
    static Response execute(Request req, Response prevRes) {
      RequestExecutor executor = RequestDispatch.get(req, prevRes);
      HttpConnection.connect("a");
      connect("b");
      Objects.equals(req, prevRes);
      return null;
    }
  }

  Runnable task(Request req) {
    return new Runnable() {
      @Override public void run() {
        RequestDispatch.get(req, null);
        get();
      }
    };
  }
}
`
	const requestDispatch = `package org.jsoup.helper;

class RequestDispatch {
  static RequestExecutor get(Request request, Response previousResponse) { return null; }
}
`
	const dir = "org/jsoup/helper/"
	collect := func(g graph.Store, prefix string) []string {
		var out []string
		for _, e := range g.AllEdges() {
			if e.Kind != graph.EdgeCalls {
				continue
			}
			from, inFile := strings.CutPrefix(e.From, prefix+dir+"HttpConnection.java::")
			if inFile && !strings.HasSuffix(e.To, ".<init>") {
				out = append(out, fmt.Sprintf("%d %s -> %s", e.Line, from, strings.TrimPrefix(e.To, prefix)))
			}
		}
		sort.Strings(out)
		return out
	}
	want := []string{
		"12 Response.execute -> " + dir + "RequestDispatch.java::RequestDispatch.get",
		"13 Response.execute -> " + dir + "HttpConnection.java::HttpConnection.connect",
		"14 Response.execute -> " + dir + "HttpConnection.java::HttpConnection.connect",
		"23 Runnable$anon@21.run -> " + dir + "RequestDispatch.java::RequestDispatch.get",
		"24 Runnable$anon@21.run -> " + dir + "HttpConnection.java::HttpConnection.get",
	}
	// java.util.Objects is not in the repository, so its call stays open.
	const external = "15 Response.execute -> unresolved::*.equals"

	writeFixture := func(t *testing.T, root string) (string, string) {
		t.Helper()
		pkg := filepath.Join(root, filepath.FromSlash(dir))
		require.NoError(t, os.MkdirAll(pkg, 0o755))
		connPath, dispatchPath := filepath.Join(pkg, "HttpConnection.java"), filepath.Join(pkg, "RequestDispatch.java")
		writeFile(t, connPath, httpConnection)
		writeFile(t, dispatchPath, requestDispatch)
		return connPath, dispatchPath
	}
	check := func(t *testing.T, g graph.Store, prefix, when string) {
		t.Helper()
		all := append([]string{external}, want...)
		sort.Strings(all)
		require.Equal(t, all, collect(g, prefix), when)
	}

	t.Run("multi_indexer_fresh_and_save", func(t *testing.T) {
		repoDir := filepath.Join(t.TempDir(), "jsoup")
		connPath, dispatchPath := writeFixture(t, repoDir)

		cfgPath := filepath.Join(t.TempDir(), "config.yaml")
		gc := &config.GlobalConfig{Repos: []config.RepoEntry{{Path: repoDir, Name: "jsoup"}}}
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
		check(t, g, "jsoup/", "fresh IndexAll")

		writeFile(t, connPath, httpConnection+"\n// saved\n")
		_, err = mi.IncrementalReindexRepo("jsoup", []string{connPath})
		require.NoError(t, err)
		check(t, g, "jsoup/", "after saving HttpConnection.java")

		writeFile(t, dispatchPath, requestDispatch+"\n// saved\n")
		_, err = mi.IncrementalReindexRepo("jsoup", []string{dispatchPath})
		require.NoError(t, err)
		check(t, g, "jsoup/", "after saving RequestDispatch.java")
	})

	t.Run("sqlite_indexer_fresh_and_save", func(t *testing.T) {
		root := t.TempDir()
		connPath, dispatchPath := writeFixture(t, root)

		idx, _ := newSQLiteIndexer(t)
		idx.SetRootPath(root)
		_, err := idx.Index(root)
		require.NoError(t, err)
		check(t, idx.Graph(), "", "fresh SQLite Index")

		writeFile(t, connPath, httpConnection+"\n// saved\n")
		_, err = idx.IncrementalReindexPaths(root, []string{connPath})
		require.NoError(t, err)
		check(t, idx.Graph(), "", "after saving HttpConnection.java")

		require.NoError(t, os.Remove(dispatchPath))
		_, err = idx.IncrementalReindexPaths(root, []string{dispatchPath})
		require.NoError(t, err)
		require.NotContains(t, strings.Join(collect(idx.Graph(), ""), "\n"), "12 Response.execute -> "+dir,
			"without RequestDispatch.java its call must not fall back to HttpConnection.get")

		writeFile(t, dispatchPath, requestDispatch)
		_, err = idx.IncrementalReindexPaths(root, []string{dispatchPath})
		require.NoError(t, err)
		check(t, idx.Graph(), "", "after restoring RequestDispatch.java")
	})
}

// The class in front of a call decides among classes, and the arguments decide
// among its overloads: BooleanUtils.and of Commons Lang calls the
// requireNonEmpty with two parameters, and DataUtil of jsoup the notEmpty with
// two. The same holds for padding, which is the name of a field too.
func TestJavaQualifiedCallKeepsItsOverload(t *testing.T) {
	const (
		validate = "org/jsoup/helper/Validate.java"
		dataUtil = "org/jsoup/helper/DataUtil.java"
		inLang   = "org/apache/commons/lang3/"
	)
	files := map[string]string{
		validate: `package org.jsoup.helper;

public class Validate {
  static final String[] padding = {};
  public static void notEmpty(String string) {}
  public static void notEmpty(String string, String msg) {}
  public static String padding(int width) { return ""; }
  public static String padding(int width, int max) { return ""; }
}
`,
		dataUtil: `package org.jsoup.helper;

public class DataUtil {
  static void detectCharset(String name) {
    Validate.notEmpty(name, "Must set charset arg");
    Validate.notEmpty(name);
    Validate.padding(1, 2);
    Validate.padding(1);
  }
}
`,
		inLang + "ObjectUtils.java": `package org.apache.commons.lang3;

public class ObjectUtils {
  public static <T> T requireNonEmpty(final T obj) { return requireNonEmpty(obj, "object"); }
  public static <T> T requireNonEmpty(final T obj, final String message) { return obj; }
}
`,
		inLang + "BooleanUtils.java": `package org.apache.commons.lang3;

public class BooleanUtils {
  public static boolean and(final boolean... array) {
    ObjectUtils.requireNonEmpty(array, "array");
    return true;
  }
}
`,
	}
	want := []string{
		dataUtil + ":5 -> " + validate + "::Validate.notEmpty_L6",
		dataUtil + ":6 -> " + validate + "::Validate.notEmpty",
		dataUtil + ":7 -> " + validate + "::Validate.padding_L8",
		dataUtil + ":8 -> " + validate + "::Validate.padding_L7",
		inLang + "BooleanUtils.java:5 -> " + inLang + "ObjectUtils.java::ObjectUtils.requireNonEmpty_L5",
	}
	sort.Strings(want)

	root := t.TempDir()
	for name, body := range files {
		writeFileMk(t, filepath.Join(root, filepath.FromSlash(name)), body)
	}
	idx, _ := newSQLiteIndexer(t)
	mgr := semantic.NewManager(semantic.Config{Enabled: true, EnrichOnWatch: true}, zap.NewNop())
	mgr.RegisterProvider(tstypes.NewProvider(tstypes.JavaSpec(), zap.NewNop()))
	idx.SetSemanticManager(mgr)
	check := func(when string) {
		t.Helper()
		var got []string
		for _, e := range idx.Graph().AllEdges() {
			if e.Kind == graph.EdgeCalls && (e.FilePath == dataUtil || e.FilePath == inLang+"BooleanUtils.java") {
				got = append(got, fmt.Sprintf("%s:%d -> %s", e.FilePath, e.Line, e.To))
			}
		}
		sort.Strings(got)
		require.Equal(t, want, got, when)
	}
	idx.SetRootPath(root)
	_, err := idx.Index(root)
	require.NoError(t, err)
	check("fresh index")

	// The callers first, then the classes that they name.
	for _, name := range []string{dataUtil, inLang + "BooleanUtils.java", validate, inLang + "ObjectUtils.java"} {
		file := filepath.Join(root, filepath.FromSlash(name))
		writeFile(t, file, files[name]+"\n// saved\n")
		_, err = idx.IncrementalReindexPaths(root, []string{file})
		require.NoError(t, err)
		check("after saving " + name)
	}
}

// Gson's GraphAdapterBuilder calls in.nextString() on its declared JsonReader
// in an anonymous TypeAdapter. The type analysis confirms the link to
// JsonReader, and an ordinary save must keep it, also if it moves the class and
// with it the line in the ID of the caller.
func TestJavaAnonymousClassKeepsConfirmedCallsAfterSave(t *testing.T) {
	const (
		dir     = "com/google/gson/"
		builder = dir + "graph/GraphAdapterBuilder.java"
		reader  = dir + "stream/JsonReader.java::JsonReader."
	)
	files := map[string]string{
		dir + "stream/JsonReader.java": `package com.google.gson.stream;

public class JsonReader {
  public String nextString() { return ""; }
  public String nextName() { return ""; }
  public String nextName(int depth) { return ""; }
  public void close() {}
  @Override public String toString() { return ""; }
}
`,
		// It overrides nextString, so the call alone may mean either.
		dir + "internal/bind/JsonTreeReader.java": `package com.google.gson.internal.bind;

import com.google.gson.stream.JsonReader;

public final class JsonTreeReader extends JsonReader {
  @Override public String nextString() { return ""; }
  @Override public void close() {}
}
`,
		dir + "TypeAdapter.java": `package com.google.gson;

import com.google.gson.stream.JsonReader;

public abstract class TypeAdapter<T> {
  public abstract T read(JsonReader in);
  @Override public String toString() { return ""; }
}
`,
		builder: `package com.google.gson.graph;

import com.google.gson.TypeAdapter;
import com.google.gson.internal.bind.JsonTreeReader; import com.google.gson.stream.JsonReader;

public final class GraphAdapterBuilder {
  <T> TypeAdapter<T> create() {
    return new TypeAdapter<T>() {
      @Override public T read(JsonReader in) {
        String currentName = in.nextString();
        in.nextName(1);
        close();
        return null;
      }

      void close() {}
      @Override public String toString() { return ""; }
      String readTree(JsonTreeReader tree) { return tree.nextString(); }
    };
  }
}
`,
		// It stays as it is. A class that only moves declares no toString for it.
		dir + "Types.java": `package com.google.gson;

import com.google.gson.stream.JsonReader;

final class Types {
  String describe(JsonReader reader) { return "for " + reader.toString(); }
}
`,
	}
	calls := func(g graph.Store) []string {
		var out []string
		for _, e := range g.AllEdges() {
			if e.Kind == graph.EdgeCalls && (e.FilePath == builder || e.FilePath == dir+"Types.java") && e.Origin != graph.OriginSpeculative {
				_, caller, _ := strings.Cut(e.From, "::")
				out = append(out, fmt.Sprintf("%s:%d -> %s", caller, e.Line, e.To))
			}
		}
		sort.Strings(out)
		return out
	}
	want := func(above int) []string {
		class := fmt.Sprintf("TypeAdapter$anon@%d", 8+above)
		out := []string{
			fmt.Sprintf("%s.read:%d -> %snextString", class, 10+above, reader),
			fmt.Sprintf("%s.readTree:%d -> %sinternal/bind/JsonTreeReader.java::JsonTreeReader.nextString", class, 18+above, dir),
			fmt.Sprintf("%s.read:%d -> %snextName_L6", class, 11+above, reader),
			fmt.Sprintf("%s.read:%d -> %s::%s.close", class, 12+above, builder, class),
			fmt.Sprintf("Types.describe:6 -> %stoString", reader),
		}
		sort.Strings(out)
		return out
	}

	root := t.TempDir()
	for name, body := range files {
		writeFileMk(t, filepath.Join(root, filepath.FromSlash(name)), body)
	}
	idx, _ := newSQLiteIndexer(t)
	// By default, a save does not run the type analysis again.
	mgr := semantic.NewManager(semantic.Config{Enabled: true}, zap.NewNop())
	mgr.RegisterProvider(tstypes.NewProvider(tstypes.JavaSpec(), zap.NewNop()))
	idx.SetSemanticManager(mgr)
	idx.SetRootPath(root)
	_, err := idx.Index(root)
	require.NoError(t, err)
	fresh := calls(idx.Graph())
	for _, call := range want(0) {
		require.Contains(t, fresh, call, "fresh index")
	}

	for _, save := range []struct {
		name, path, body string
		above            int
	}{
		{"the other caller", dir + "Types.java", files[dir+"Types.java"] + "// saved\n", 0},
		{"a comment at the end", builder, files[builder] + "// saved\n", 0},
		{"two lines above the class", builder, "// one\n// two\n" + files[builder], 2},
		{"the lines removed again", builder, files[builder], 0},
	} {
		file := filepath.Join(root, filepath.FromSlash(save.path))
		writeFile(t, file, save.body)
		_, err = idx.IncrementalReindexPaths(root, []string{file})
		require.NoError(t, err)
		got := calls(idx.Graph())
		for _, call := range want(save.above) {
			require.Contains(t, got, call, "after saving "+save.name)
		}
	}
}

// Of two anonymous classes of one type, only the first has a confirmed link.
// Whatever line a save puts the second on, its call stays open.
func TestJavaAnonymousClassDoesNotTakeTheLinkOfAnother(t *testing.T) {
	const (
		file    = "Readers.java"
		next    = "Reader.java::Reader.next"
		first   = "  Task a = new Task() {\n    public Object run(Reader in) { return in.next(); }\n  };\n"
		second  = "  Task b = new Task() {\n    public Object run(Reader in) { return in.next(); }\n  };\n"
		between = "  int between;\n"
	)
	class := func(body string) string { return "class Readers {\n" + body + "}\n" }
	for _, tc := range []struct {
		name, body string
		want       map[int]bool // by the line of the call: whether it has the link
	}{
		{"a comment at the end", class(first+second) + "// saved\n", map[int]bool{3: true, 6: false}},
		{"the second moved", class(first + between + second), map[int]bool{3: true, 7: false}},
		{"both moved", class(between + first + second), map[int]bool{4: false, 7: false}},
		{"the second where the first was", class(second), map[int]bool{3: false}},
		{"the first where the second was", class(between + between + between + first + second), map[int]bool{6: false, 9: false}},
	} {
		for _, route := range []string{"IncrementalReindexPaths", "IndexFile"} {
			t.Run(tc.name+"/"+route, func(t *testing.T) {
				root := t.TempDir()
				for name, body := range map[string]string{
					"Reader.java":     "public class Reader {\n  public Object next() { return null; }\n}\n",
					"PeekReader.java": "public class PeekReader extends Reader {\n  @Override public Object next() { return null; }\n}\n",
					"Task.java":       "public interface Task {\n  Object run(Reader in);\n}\n",
					file:              class(first + second),
				} {
					writeFileMk(t, filepath.Join(root, name), body)
				}
				idx, _ := newSQLiteIndexer(t)
				mgr := semantic.NewManager(semantic.Config{Enabled: true}, zap.NewNop())
				mgr.RegisterProvider(tstypes.NewProvider(tstypes.JavaSpec(), zap.NewNop()))
				idx.SetSemanticManager(mgr)
				idx.SetRootPath(root)
				_, err := idx.Index(root)
				require.NoError(t, err)

				calls := func() map[int]bool {
					out := map[int]bool{}
					for _, e := range idx.Graph().AllEdges() {
						if e.Kind == graph.EdgeCalls && e.FilePath == file && e.Origin != graph.OriginSpeculative &&
							(e.To == next || graph.IsUnresolvedTarget(e.To)) {
							out[e.Line] = out[e.Line] || e.To == next
						}
					}
					return out
				}
				require.Equal(t, map[int]bool{3: true, 6: true}, calls(), "fresh index")
				for _, e := range idx.Graph().AllEdges() {
					if e.Kind != graph.EdgeCalls || e.FilePath != file || e.Line != 6 {
						continue
					}
					idx.Graph().RemoveEdge(e.From, e.To, e.Kind)
					if e.To == next {
						idx.Graph().AddEdge(&graph.Edge{
							From: e.From, To: graph.UnresolvedMarker + "*.next", Kind: e.Kind, FilePath: file, Line: e.Line,
							Meta: map[string]any{"java_receiver": "expr", "recorded_on_object": true, "return_usage": "returned"},
						})
					}
				}
				require.Equal(t, map[int]bool{3: true, 6: false}, calls(), "before the save")

				path := filepath.Join(root, file)
				writeFile(t, path, tc.body)
				if route == "IndexFile" {
					err = idx.IndexFile(path)
				} else {
					_, err = idx.IncrementalReindexPaths(root, []string{path})
				}
				require.NoError(t, err)
				require.Equal(t, tc.want, calls())
			})
		}
	}
}

// Anonymous classes of one type share a link that a save moves with them only if
// all of them have it. Otherwise each class that stays where it is keeps its own.
func TestAnonymousClassesShareReuseKeys(t *testing.T) {
	for id, want := range map[string]string{
		"a/B.java::B.read":                            "a/B.java::B.read",
		"a/B.java::TypeAdapter$anon@93.read":          "a/B.java::TypeAdapter$anon@.read",
		"a/B.java::TypeAdapter$anon@93":               "a/B.java::TypeAdapter$anon@",
		"a/B.java::T$anon@9.read#param:x$anon@12.get": "a/B.java::T$anon@.read#param:x$anon@.get",
	} {
		require.Equal(t, want, withoutAnonymousLines(id))
	}

	const (
		reader = "R.java::Reader.next"
		other  = "R.java::Iterator.next"
		open   = "unresolved::*.next"
	)
	type class struct {
		line int
		to   string
	}
	for _, tc := range []struct {
		name        string
		prior, want []class
	}{
		{"one link in both, moved", []class{{8, reader}, {20, reader}}, []class{{10, reader}, {22, reader}}},
		{"one link in both, one class more", []class{{8, reader}}, []class{{10, reader}, {22, reader}}},
		{"open in the second, nothing moved", []class{{8, reader}, {20, open}}, []class{{8, reader}, {20, open}}},
		{"open in the second, which moved", []class{{8, reader}, {20, open}}, []class{{8, reader}, {21, open}}},
		{"open in the first, second moved", []class{{8, open}, {20, reader}}, []class{{8, open}, {21, open}}},
		{"open in the second, both moved", []class{{8, reader}, {20, open}}, []class{{10, open}, {22, open}}},
		{"open in the second, now on the line of the first", []class{{8, reader}, {20, open}}, []class{{8, open}}},
		{"open in the first, now on the line of the second", []class{{8, open}, {9, reader}}, []class{{9, open}, {10, open}}},
		{"two links, nothing moved", []class{{8, reader}, {20, other}}, []class{{8, reader}, {20, other}}},
		{"two links, both moved", []class{{8, reader}, {20, other}}, []class{{10, open}, {22, open}}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			state := func(classes []class) (nodes []*graph.Node, edges []*graph.Edge) {
				for _, c := range classes {
					id := fmt.Sprintf("B.java::T$anon@%d.read", c.line)
					nodes = append(nodes, &graph.Node{ID: id, Name: "read", Kind: graph.KindMethod, FilePath: "B.java", StartLine: c.line + 1})
					edges = append(edges, &graph.Edge{From: id, To: c.to, Kind: graph.EdgeCalls, FilePath: "B.java", Line: c.line + 2, Meta: map[string]any{"receiver_type": "Reader"}})
				}
				return nodes, edges
			}
			prior, priorEdges := state(tc.prior)
			targets := []*graph.Node{
				{ID: reader, Name: "next", Kind: graph.KindMethod, FilePath: "R.java"},
				{ID: other, Name: "next", Kind: graph.KindMethod, FilePath: "R.java"},
			}
			all := append(slices.Clone(prior), targets...)
			g := graph.New()
			g.AddBatch(all, priorEdges)
			byID, outByNode, existing := map[string]*graph.Node{}, map[string][]*graph.Edge{}, map[string]struct{}{}
			for _, n := range all {
				byID[n.ID], existing[n.ID] = n, struct{}{}
			}
			for _, e := range priorEdges {
				outByNode[e.From] = append(outByNode[e.From], e)
			}
			check := func(path string, reuse map[reuseKey]*reuseVal, apply func([]*graph.Edge)) {
				fresh, edges := state(tc.want)
				for _, e := range edges {
					e.To = open
				}
				dropMovedAnonymousReuse(reuse, prior, fresh)
				apply(edges)
				for i, e := range edges {
					require.Equal(t, tc.want[i].to, e.To, "%s: class on line %d", path, tc.want[i].line)
				}
			}
			stored, _, _ := captureIncrementalState(g, "B.java")
			check("captureIncrementalState", stored, func(edges []*graph.Edge) { applyResolvedOutEdges(g, edges, stored, nil) })
			staged, _ := captureIncrementalStateFromView(prior, outByNode, byID, nil)
			check("captureIncrementalStateFromView", staged, func(edges []*graph.Edge) { applyResolvedOutEdgesFromView(edges, staged, existing, nil) })
		})
	}
}
