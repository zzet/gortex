//go:build !gortex_indexer_sharded || gortex_indexer_shard1

package indexer

import (
	"fmt"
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
		use         = "class Use {\n    Object make() { return new Test(); }\n}\n"
		otherTest   = "package app.other;\n\npublic class Test {}\n"
		samePackage = "package app;\n\npublic class Test {}\n"
		kotlinUse   = "package app\n\nimport app.other.Test\n\nclass Use : Test() {\n    val made: Test = Test()\n}\n"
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
		{"its own nested type", map[string]string{"app/Use.java": "package app;\n\nimport org.junit.Test;\n\nclass Use {\n    Object make() { return new Test(); }\n    static class Test {}\n}\n", "app/other/Test.java": otherTest}, "repo/app/Use.java::Test"},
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

	// The annotation has no declaration in the project, so its uses share one node.
	for name, files := range map[string]map[string]string{
		"a library annotation":                          {},
		"a library annotation, a type of the same name": {"app/other/Test.java": otherTest, "app/Test.java": samePackage},
	} {
		t.Run(name, func(t *testing.T) {
			dir := builderTempDir(t, "repo")
			files["app/Use.java"] = "package app;\n\nimport org.junit.jupiter.api.Test;\n\nclass Use {\n    @Test\n    void make() {}\n}\n"
			builderWriteTree(t, dir, files)
			store := builderOpenStore(t, "new")
			builderIndex(t, store, dir)
			require.Equal(t, []string{"6 references repo/annotation::java::Test"}, typeLinksOf(store, "repo/app/Use.java"))
		})
	}

	// A Kotlin file follows its single import of the name too (#3582): the
	// imported app.other.Test wins over the same-package app.Test.
	kotlinLinks := []string{"5 extends repo/app/other/Test.java::Test", "6 instantiates repo/app/other/Test.java::Test"}
	t.Run("a Kotlin file", func(t *testing.T) {
		dir := builderTempDir(t, "repo")
		builderWriteTree(t, dir, map[string]string{"app/Use.kt": kotlinUse, "app/Test.java": samePackage, "app/other/Test.java": otherTest})
		store := builderOpenStore(t, "new")
		builderIndex(t, store, dir)
		require.Equal(t, kotlinLinks, typeLinksOf(store, "repo/app/Use.kt"))
	})

	// An annotation and a parent, as in a test class. Each save gives the links of a new index.
	t.Run("saves", func(t *testing.T) {
		const inPackage, inOther = "repo/app/Test.java::Test", "repo/app/other/Test.java::Test"
		use := func(imported string) string {
			return "package app;\n\n" + imported + "\n\nclass Use extends Test {\n    @Test\n    Object make() { return new Test(); }\n}\n"
		}
		dir := builderTempDir(t, "repo")
		builderWriteTree(t, dir, map[string]string{"app/Use.java": use("import org.junit.Test;"), "app/Use.kt": kotlinUse, "app/Test.java": samePackage, "app/other/Test.java": otherTest})
		store := builderOpenStore(t, "saves")
		idx := New(store, builderRegistry(), config.Default().Index, zap.NewNop())
		defer idx.Close()
		idx.SetRepoPrefix(builderRepoPrefix)
		_, err := idx.Index(dir)
		require.NoError(t, err)
		for i, step := range []struct {
			name, file, text string // no text: the file is deleted
			want             string // what Test means in Use.java, "" if the links stay open
		}{
			{"a type of the project", "app/Use.java", use("import app.other.Test;"), inOther},
			{"a library", "app/Use.java", use("import org.junit.Test;"), ""},
			{"back", "app/Use.java", use("import app.other.Test;"), inOther},
			{"no import", "app/Use.java", use(""), inPackage},
			{"the import again", "app/Use.java", use("import app.other.Test;"), inOther},
			{"the type deleted", "app/other/Test.java", "", ""},
			{"the type restored", "app/other/Test.java", otherTest, inOther},
		} {
			file := filepath.Join(dir, filepath.FromSlash(step.file))
			if step.text == "" {
				require.NoError(t, os.Remove(file), step.name)
			} else {
				require.NoError(t, os.WriteFile(file, []byte(step.text), 0o600), step.name)
			}
			_, err := idx.IncrementalReindexPaths(dir, []string{step.file})
			require.NoError(t, err, step.name)
			clean := builderOpenStore(t, fmt.Sprint("clean", i))
			builderIndex(t, clean, dir)
			links := typeLinksOf(store, "repo/app/Use.java")
			require.Equal(t, typeLinksOf(clean, "repo/app/Use.java"), links, step.name)
			// The Kotlin file follows its import of app.other.Test (#3582):
			// bound while that type exists, open once it is deleted.
			wantKotlin := kotlinLinks
			if step.file == "app/other/Test.java" && step.text == "" {
				wantKotlin = []string{"5 extends unresolved::Test", "6 instantiates unresolved::Test"}
			}
			require.Equal(t, wantKotlin, typeLinksOf(store, "repo/app/Use.kt"), step.name)
			if step.want == "" {
				require.NotContains(t, fmt.Sprint(links), "Test.java::Test", step.name)
				continue
			}
			for _, link := range []string{"5 references ", "6 references ", "7 instantiates "} {
				require.Contains(t, links, link+step.want, step.name)
			}
		}
	})
}
