package indexer

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap"

	"github.com/zzet/gortex/internal/config"
	"github.com/zzet/gortex/internal/graph"
	"github.com/zzet/gortex/internal/parser"
	"github.com/zzet/gortex/internal/parser/languages"
)

const markdownLinkSource = `---
parent: ../ref/frontmatter.md
---
# Guide

Sibling folder [b](../ref/b.md) and same folder [s](sibling.md).
Anchor [c](../ref/c.md#part) and missing [m](../ref/missing.md).
URL [u](https://example.com/ref/b.md) and wiki [[wiki.md]].
Titled [t](../ref/titled.md "Title") and angle [a](<../ref/two words.md>).
Encoded [e](../ref/encoded%20name.md) and query [q](../ref/query.md?plain=1).
Image ![diagram](../img/diagram.svg) and empty alt ![](../img/empty.svg).
Reference [r][def].

[def]: ../ref/defined.md

| Doc | Note |
| --- | ---- |
| [cell](../ref/cell.md) | x |
`

// indexMarkdownLinkRepo indexes a repository whose docs/guide/a.md links into its own and a sibling folder.
func indexMarkdownLinkRepo(t *testing.T, repoPrefix string) (graph.Store, *Indexer, string) {
	t.Helper()
	return indexMarkdownFiles(t, repoPrefix, map[string]string{
		"docs/guide/a.md":          markdownLinkSource,
		"docs/guide/sibling.md":    "# Sibling\n",
		"docs/guide/wiki.md":       "# Wiki\n",
		"docs/ref/b.md":            "# B\n",
		"docs/ref/c.md":            "# C\n",
		"docs/ref/frontmatter.md":  "# Frontmatter\n",
		"docs/ref/titled.md":       "# Titled\n",
		"docs/ref/two words.md":    "# Two words\n",
		"docs/ref/encoded name.md": "# Encoded\n",
		"docs/ref/query.md":        "# Query\n",
		"docs/ref/defined.md":      "# Defined\n",
		"docs/ref/cell.md":         "# Cell\n",
		"docs/img/diagram.svg":     "<svg xmlns=\"http://www.w3.org/2000/svg\"></svg>\n",
		"docs/img/empty.svg":       "<svg xmlns=\"http://www.w3.org/2000/svg\"></svg>\n",
	})
}

func indexMarkdownFiles(t *testing.T, repoPrefix string, files map[string]string) (graph.Store, *Indexer, string) {
	t.Helper()
	dir := t.TempDir()
	for name, body := range files {
		path := filepath.Join(dir, filepath.FromSlash(name))
		require.NoError(t, os.MkdirAll(filepath.Dir(path), 0o755))
		require.NoError(t, os.WriteFile(path, []byte(body), 0o644))
	}
	g := newSqliteGraph(t)
	reg := parser.NewRegistry()
	languages.RegisterAll(reg)
	idx := New(g, reg, config.Default().Index, zap.NewNop())
	if repoPrefix != "" {
		idx.SetRepoPrefix(repoPrefix)
	}
	_, err := idx.Index(dir)
	require.NoError(t, err)
	idx.ResolveAll()
	return g, idx, dir
}

func markdownImportTargets(g graph.Store, from string) map[string]bool {
	out := map[string]bool{}
	for _, e := range g.GetOutEdges(from) {
		if e.Kind == graph.EdgeImports {
			out[e.To] = true
		}
	}
	return out
}

func TestMarkdownRelativeLinksBindToLinkedFile(t *testing.T) {
	for _, repoPrefix := range []string{"", "repo"} {
		t.Run("prefix="+repoPrefix, func(t *testing.T) {
			g, idx, _ := indexMarkdownLinkRepo(t, repoPrefix)
			path := idx.prefixPath
			source := path("docs/guide/a.md")
			require.NotNil(t, g.GetNode(source))
			targets := markdownImportTargets(g, source)

			for name, file := range map[string]string{
				"sibling folder":       "docs/ref/b.md",
				"same folder":          "docs/guide/sibling.md",
				"anchor":               "docs/ref/c.md",
				"title":                "docs/ref/titled.md",
				"angle brackets":       "docs/ref/two words.md",
				"percent encoding":     "docs/ref/encoded name.md",
				"query":                "docs/ref/query.md",
				"reference definition": "docs/ref/defined.md",
				"table cell":           "docs/ref/cell.md",
			} {
				assert.True(t, targets[path(file)], "%s link must bind to %s, got %v", name, path(file), targets)
			}

			// Dependents of the target list the linking document.
			var dependents []string
			for _, e := range g.GetInEdges(path("docs/ref/b.md")) {
				if e.Kind == graph.EdgeImports {
					dependents = append(dependents, e.From)
				}
			}
			assert.Contains(t, dependents, source)

			// A missing file keeps today's external stub.
			assert.True(t, targets["external::../ref/missing.md"], "missing target must stay external, got %v", targets)
			// A URL is not a link edge.
			for to := range targets {
				assert.NotContains(t, to, "example.com")
			}
			// Wiki links and frontmatter relations keep their current handling.
			assert.False(t, targets[path("docs/guide/wiki.md")], "wiki link must not bind relative to the folder")
			assert.False(t, targets[path("docs/ref/frontmatter.md")], "frontmatter relation must not bind relative to the folder")
		})
	}
}

func TestMarkdownImageLinksBindToIndexedFile(t *testing.T) {
	g, idx, _ := indexMarkdownLinkRepo(t, "repo")
	path := idx.prefixPath
	targets := markdownImportTargets(g, path("docs/guide/a.md"))
	for _, file := range []string{"docs/img/diagram.svg", "docs/img/empty.svg"} {
		require.NotNil(t, g.GetNode(path(file)), "fixture: %s must be an indexed file", file)
		assert.True(t, targets[path(file)], "image link must bind to %s, got %v", path(file), targets)
	}
}

// Re-indexing the linking file or the linked file keeps the binding.
func TestMarkdownRelativeLinkSurvivesReindex(t *testing.T) {
	g, idx, dir := indexMarkdownLinkRepo(t, "repo")
	for _, name := range []string{"docs/ref/b.md", "docs/guide/a.md"} {
		path := filepath.Join(dir, filepath.FromSlash(name))
		body, err := os.ReadFile(path)
		require.NoError(t, err)
		require.NoError(t, os.WriteFile(path, append(body, "\nEdited.\n"...), 0o644))
		require.NoError(t, idx.IndexFile(path))
		assert.True(t, markdownImportTargets(g, "repo/docs/guide/a.md")["repo/docs/ref/b.md"], "binding lost after re-indexing %s", name)
	}
}

// A link to a folder names no file, so it must not bind to a file by folder name.
func TestMarkdownFolderLinksStayExternal(t *testing.T) {
	for _, repoPrefix := range []string{"", "repo"} {
		t.Run("prefix="+repoPrefix, func(t *testing.T) {
			g, idx, _ := indexMarkdownFiles(t, repoPrefix, map[string]string{
				"README.md":        "# Readme\n\n[here](./) [docs](docs/) [d](./docs) [ex](examples/)\n",
				"docs/a.md":        "# A\n",
				"docs/z.md":        "# Z\n",
				"examples/main.go": "package main\n\nfunc main() {}\n",
			})
			targets := markdownImportTargets(g, idx.prefixPath("README.md"))
			for _, file := range []string{"README.md", "docs/a.md", "docs/z.md", "examples/main.go"} {
				assert.False(t, targets[idx.prefixPath(file)], "a folder link must not bind to %s, got %v", file, targets)
			}
			assert.True(t, targets["external::docs"], "got %v", targets)
		})
	}
}

// Deleting the linked file leaves the external stub a whole index gives a missing target.
func TestMarkdownLinkToDeletedFileBecomesExternal(t *testing.T) {
	for name, remove := range map[string]func(idx *Indexer, dir, path string) error{
		"evict": func(idx *Indexer, _, path string) error {
			idx.EvictFile(path)
			return nil
		},
		"batch": func(idx *Indexer, dir, path string) error {
			_, err := idx.IncrementalReindexPaths(dir, []string{path})
			return err
		},
	} {
		t.Run(name, func(t *testing.T) {
			g, idx, dir := indexMarkdownLinkRepo(t, "repo")
			path := filepath.Join(dir, "docs", "ref", "b.md")
			require.True(t, markdownImportTargets(g, "repo/docs/guide/a.md")["repo/docs/ref/b.md"])
			require.NoError(t, os.Remove(path))
			require.NoError(t, remove(idx, dir, path))
			targets := markdownImportTargets(g, "repo/docs/guide/a.md")
			assert.True(t, targets["external::../ref/b.md"], "got %v", targets)
			assert.False(t, targets["repo/docs/ref/b.md"], "got %v", targets)
		})
	}
}

// A layer that adds Markdown links must carry each linked file, so the
// composed view binds them as a whole index does.
func TestClosureCarriesMarkdownLinkTargets(t *testing.T) {
	treeA := map[string]string{
		"docs/guide/a.md":            "# A\n",
		"docs/guide/refs/target.md":  "# Target\n",
		"docs/guide/refs/dot.md":     "# Dot\n",
		"docs/guide/refs/pic.svg":    "<svg xmlns=\"http://www.w3.org/2000/svg\"></svg>\n",
		"docs/ref/target.md":         "# Up\n",
		"docs/guide/refs/new-doc.md": "# New doc target\n",
	}
	treeB := map[string]string{}
	for path, body := range treeA {
		treeB[path] = body
	}
	treeB["docs/guide/a.md"] = "# A\n\n[t](refs/target.md) [d](./refs/dot.md) [u](../ref/target.md) ![](refs/pic.svg)\n"
	treeB["docs/guide/new.md"] = "# New\n\n[n](refs/new-doc.md)\n"

	c := buildClosureCase(t, treeA, treeB)
	for _, file := range []string{"docs/guide/refs/target.md", "docs/guide/refs/dot.md", "docs/guide/refs/pic.svg", "docs/ref/target.md", "docs/guide/refs/new-doc.md"} {
		assertClosureCarries(t, c.report, file)
	}
	builderAssertReadersAgree(t, c.composed, c.flat)
}
