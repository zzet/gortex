package indexer

import (
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"testing"

	"github.com/stretchr/testify/require"
	"go.uber.org/zap"

	"github.com/zzet/gortex/internal/config"
	"github.com/zzet/gortex/internal/graph"
)

// typeLinksOf lists where the references, instantiations and parents of a file go.
func typeLinksOf(g graph.Reader, file string) []string {
	var out []string
	for _, e := range g.AllEdges() {
		if e.FilePath != file {
			continue
		}
		switch e.Kind {
		case graph.EdgeReferences, graph.EdgeInstantiates, graph.EdgeExtends, graph.EdgeImplements:
			out = append(out, fmt.Sprintf("%d %s %s", e.Line, e.Kind, e.To))
		}
	}
	slices.Sort(out)
	return out
}

// The import that names a type decides what its simple name means in a Java file.
func TestJavaTypeFollowsItsImport(t *testing.T) {
	const (
		use       = "class Use {\n    Object make() { return new Test(); }\n}\n"
		otherTest = "package app.other;\n\npublic class Test {}\n"
		link      = " instantiates repo/app/other/Test.java::Test"
	)
	for _, tc := range []struct {
		name  string
		files map[string]string // app/Use.java is the file that uses the type
		want  string            // the target of the instantiation, "" if it stays open
	}{
		{"a library", map[string]string{"app/Use.java": "package app;\n\nimport org.junit.Test;\n\n" + use, "app/other/Test.java": otherTest}, ""},
		{"a library, a type of the same package", map[string]string{"app/Use.java": "package app;\n\nimport org.junit.Test;\n\n" + use, "app/Test.java": "package app;\n\nclass Test {}\n"}, ""},
		{"a type of the project", map[string]string{"app/Use.java": "package app;\n\nimport app.other.Test;\n\n" + use, "app/other/Test.java": otherTest, "app/Test.java": "package app;\n\npublic class Test {}\n"}, "repo/app/other/Test.java::Test"},
		{"a source folder", map[string]string{"app/Use.java": "package app;\n\nimport app.other.Test;\n\n" + use, "src/main/java/app/other/Test.java": otherTest}, "repo/src/main/java/app/other/Test.java::Test"},
		{"a nested type", map[string]string{"app/Use.java": "package app;\n\nimport app.Outer.Test;\n\n" + use, "app/Outer.java": "package app;\n\npublic class Outer {\n    public static class Test {}\n}\n", "app/other/Test.java": otherTest}, "repo/app/Outer.java::Test"},
		{"nested in a class of another file name", map[string]string{"app/Use.java": "package app;\n\nimport app.Outer.Test;\n\n" + use, "app/All.java": "package app;\n\nclass Outer {\n    static class Test {}\n}\n", "app/other/Test.java": otherTest}, "repo/app/All.java::Test"},
		{"the same package", map[string]string{"app/Use.java": "package app;\n\nimport org.junit.Assert;\n\n" + use, "app/Test.java": "package app;\n\nclass Test {}\n"}, "repo/app/Test.java::Test"},
		{"a whole package", map[string]string{"app/Use.java": "package app;\n\nimport app.other.*;\n\n" + use, "app/other/Test.java": otherTest}, "repo/app/other/Test.java::Test"},
		{"the nested types of a class", map[string]string{"app/Use.java": "package app;\n\nimport org.junit.Test.*;\n\n" + use, "app/Test.java": "package app;\n\nclass Test {}\n"}, "repo/app/Test.java::Test"},
		{"a static method", map[string]string{"app/Use.java": "package app;\n\nimport static org.junit.Make.Test;\n\n" + use, "app/Test.java": "package app;\n\nclass Test {}\n"}, "repo/app/Test.java::Test"},
		{"its own nested type", map[string]string{"app/Use.java": "package app;\n\nimport org.junit.Test;\n\nclass Use {\n    Object make() { return new Test(); }\n    static class Test {}\n}\n"}, "repo/app/Use.java::Test"},
		{"written with its package", map[string]string{"app/Use.java": "package app;\n\nimport org.junit.Test;\n\nclass Use {\n    Object make() { return new app.other.Test(); }\n}\n", "app/other/Test.java": otherTest}, "repo/app/other/Test.java::Test"},
		{"a Kotlin type", map[string]string{"app/Use.java": "package app;\n\nimport app.other.Test;\n\n" + use, "app/other/Types.kt": "package app.other\n\nclass Test\n"}, "repo/app/other/Types.kt::Test"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := builderTempDir(t, "repo")
			builderWriteTree(t, dir, tc.files)
			store := builderOpenStore(t, "new")
			builderIndex(t, store, dir)
			var got []string
			for _, e := range store.AllEdges() {
				if e.Kind == graph.EdgeInstantiates && e.FilePath == "repo/app/Use.java" {
					got = append(got, e.To)
				}
			}
			require.Len(t, got, 1)
			if tc.want == "" {
				require.True(t, graph.IsUnresolvedTarget(got[0]), got[0])
				return
			}
			require.Equal(t, tc.want, got[0])
		})
	}

	// An annotation and a parent, as in a test class. A save that only changes the import
	// gives the links of a new index.
	t.Run("the import changes", func(t *testing.T) {
		file := func(imported string) string {
			return "package app;\n\nimport " + imported + ".Test;\n\nclass Use extends Test {\n    @Test\n    Object make() { return new Test(); }\n}\n"
		}
		dir := builderTempDir(t, "repo")
		builderWriteTree(t, dir, map[string]string{"app/Use.java": file("org.junit"), "app/other/Test.java": otherTest})
		store := builderOpenStore(t, "saves")
		idx := New(store, builderRegistry(), config.Default().Index, zap.NewNop())
		defer idx.Close()
		idx.SetRepoPrefix(builderRepoPrefix)
		_, err := idx.Index(dir)
		require.NoError(t, err)
		require.NotContains(t, typeLinksOf(store, "repo/app/Use.java"), "7"+link)
		for i, imported := range []string{"app.other", "org.junit", "app.other"} {
			step := map[string]string{"app/Use.java": file(imported)}
			require.NoError(t, os.WriteFile(filepath.Join(dir, "app", "Use.java"), []byte(step["app/Use.java"]), 0o600))
			_, err := idx.IncrementalReindexPaths(dir, slices.Sorted(maps.Keys(step)))
			require.NoError(t, err)
			clean := builderOpenStore(t, fmt.Sprint("clean", i))
			builderIndex(t, clean, dir)
			links := typeLinksOf(store, "repo/app/Use.java")
			require.Equal(t, typeLinksOf(clean, "repo/app/Use.java"), links, "step %d", i+1)
			if imported == "app.other" {
				require.Contains(t, links, "7"+link)
				require.Contains(t, links, "5 references repo/app/other/Test.java::Test")
				require.Contains(t, links, "6 references repo/app/other/Test.java::Test")
			} else {
				require.NotContains(t, fmt.Sprint(links), "app/other/Test.java")
			}
		}
	})
}
