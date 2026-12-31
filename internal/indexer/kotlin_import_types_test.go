//go:build !gortex_indexer_sharded || gortex_indexer_shard1

package indexer

import (
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
	"go.uber.org/zap"

	"github.com/zzet/gortex/internal/config"
	"github.com/zzet/gortex/internal/graph"
)

// kotlinTypeLinksOf lists where the type-position links of a file go.
func kotlinTypeLinksOf(g graph.Reader, file string) []string {
	var out []string
	for _, e := range g.AllEdges() {
		if e.FilePath != file {
			continue
		}
		switch e.Kind {
		case graph.EdgeTypedAs, graph.EdgeReturns, graph.EdgeReferences, graph.EdgeInstantiates, graph.EdgeExtends, graph.EdgeImplements:
			out = append(out, fmt.Sprintf("%d %s %s", e.Line, e.Kind, e.To))
		}
	}
	slices.Sort(out)
	return out
}

// The import that names a type decides what its simple name means in a Kotlin file.
func TestKotlinTypeFollowsItsImport(t *testing.T) {
	const (
		otherTest   = "package app.other;\n\npublic class Test {}\n"
		samePackage = "package app;\n\npublic class Test {}\n"
		inPackage   = "repo/app/Test.java::Test"
		inOther     = "repo/app/other/Test.java::Test"
	)
	use := func(imports string) string {
		return "package app\n\n" + imports + "\nfun use(t: Test): Test {\n    val made: Test = Test()\n    return made\n}\n"
	}
	annotatedUse := strings.Replace(use("import app.other.Test"), "fun use", "@Test\nfun use", 1)
	for _, tc := range []struct {
		name           string
		files          map[string]string
		want           string // the target of every type link of Use.kt, "" when each stays open
		wantAnnotation string
	}{
		{"a type of another package", map[string]string{"app/Use.kt": use("import app.other.Test"), "app/Test.java": samePackage, "app/other/Test.java": otherTest}, inOther, ""},
		{"no import", map[string]string{"app/Use.kt": use(""), "app/Test.java": samePackage, "app/other/Test.java": otherTest}, inPackage, ""},
		{"a Kotlin type", map[string]string{"app/Use.kt": use("import app.other.Test"), "app/Test.java": samePackage, "app/other/Types.kt": "package app.other\n\nclass Test\n"}, "repo/app/other/Types.kt::Test", ""},
		{"a whole package", map[string]string{"app/Use.kt": use("import app.other.*"), "app/Test.java": samePackage, "app/other/Test.java": otherTest}, inPackage, ""},
		{"an aliased import", map[string]string{"app/Use.kt": "package app\n\nimport app.other.Test as T\n\nfun use(t: T) {}\n", "app/Test.java": samePackage, "app/other/Test.java": otherTest}, "", ""},
		{"an annotation with the same name", map[string]string{"app/Use.kt": annotatedUse, "app/Test.java": samePackage, "app/other/Test.java": otherTest}, inOther, "repo/annotation::kotlin::Test"},
		{"an explicit import without a candidate", map[string]string{"app/Use.kt": use("import outside.Test"), "app/Test.java": samePackage}, "", ""},
		{"a nested Java type", map[string]string{"app/Use.kt": use("import app.Outer.Test"), "app/Outer.java": "package app;\n\nclass Outer {\n    static class Test {}\n}\n", "app/A.java": "package app;\n\nclass Test {}\n"}, "repo/app/Outer.java::Test", ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := builderTempDir(t, "repo")
			builderWriteTree(t, dir, tc.files)
			store := builderOpenStore(t, "new")
			builderIndex(t, store, dir)
			links := kotlinTypeLinksOf(store, "repo/app/Use.kt")
			require.NotEmpty(t, links)
			for _, link := range links {
				if tc.want == "" {
					require.True(t, graph.IsUnresolvedTarget(linkTarget(link)), link)
					continue
				}
				require.Equal(t, tc.want, linkTarget(link), link)
			}
			if tc.wantAnnotation != "" {
				var annotations []string
				for _, e := range store.AllEdges() {
					if e.FilePath == "repo/app/Use.kt" && e.Kind == graph.EdgeAnnotated {
						annotations = append(annotations, e.To)
					}
				}
				require.Equal(t, []string{tc.wantAnnotation}, annotations)
			}
		})
	}

	// Each save of the import line gives the links of a new index: removing it
	// falls back to the type of the same package, restoring it binds the
	// imported type again — the fresh-vs-saves comparison #3582 asks for.
	t.Run("saves", func(t *testing.T) {
		dir := builderTempDir(t, "repo")
		builderWriteTree(t, dir, map[string]string{"app/Use.kt": use("import app.other.Test"), "app/Test.java": samePackage, "app/other/Test.java": otherTest})
		store := builderOpenStore(t, "saves")
		idx := New(store, builderRegistry(), config.Default().Index, zap.NewNop())
		defer idx.Close()
		idx.SetRepoPrefix(builderRepoPrefix)
		_, err := idx.Index(dir)
		require.NoError(t, err)
		for i, step := range []struct {
			name, file, text string // no text: the file is deleted
			want             string
		}{
			{"no import", "app/Use.kt", use(""), inPackage},
			{"the import again", "app/Use.kt", use("import app.other.Test"), inOther},
			{"the imported file is deleted", "app/other/Test.java", "", ""},
			{"the imported file is restored", "app/other/Test.java", otherTest, inOther},
			{"no import once more", "app/Use.kt", use(""), inPackage},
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
			links := kotlinTypeLinksOf(store, "repo/app/Use.kt")
			require.NotEmpty(t, links, step.name)
			require.Equal(t, kotlinTypeLinksOf(clean, "repo/app/Use.kt"), links, step.name)
			for _, link := range links {
				if step.want == "" {
					require.True(t, graph.IsUnresolvedTarget(linkTarget(link)), step.name+": "+link)
					continue
				}
				require.Equal(t, step.want, linkTarget(link), step.name+": "+link)
			}
		}
	})
}

// linkTarget returns the target field of a "line kind target" link string.
func linkTarget(link string) string {
	parts := strings.Fields(link)
	if len(parts) < 3 {
		return link
	}
	return parts[2]
}
