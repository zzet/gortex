package languages

import (
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/zzet/gortex/internal/graph"
)

func TestMarkdownExtractor_Headings(t *testing.T) {
	src := []byte(`# Getting Started

## Installation

Some text here.

## Usage

More text.

### Advanced
`)
	e := NewMarkdownExtractor()
	result, err := e.Extract("README.md", src)
	require.NoError(t, err)

	vars := nodesOfKind(result.Nodes, graph.KindVariable)
	assert.GreaterOrEqual(t, len(vars), 3)

	names := make([]string, len(vars))
	for i, v := range vars {
		names[i] = v.Name
	}
	assert.Contains(t, names, "Getting Started")
	assert.Contains(t, names, "Installation")
	assert.Contains(t, names, "Usage")
}

func TestMarkdownExtractor_Links(t *testing.T) {
	src := []byte(`# Docs

See [CONTRIBUTING](CONTRIBUTING.md) for guidelines.

Check the [config](docs/config.md) and [API](docs/api.md).

External link [Google](https://google.com) should be skipped.
`)
	e := NewMarkdownExtractor()
	result, err := e.Extract("README.md", src)
	require.NoError(t, err)

	imports := edgesOfKind(result.Edges, graph.EdgeImports)
	assert.Len(t, imports, 3) // CONTRIBUTING.md, docs/config.md, docs/api.md

	targets := make([]string, len(imports))
	for i, e := range imports {
		targets[i] = e.To
	}
	assert.Contains(t, targets, "unresolved::import::CONTRIBUTING.md")
	assert.Contains(t, targets, "unresolved::import::docs/config.md")
	assert.Contains(t, targets, "unresolved::import::docs/api.md")
}

func TestMarkdownExtractor_CodeBlocks(t *testing.T) {
	src := []byte("# Example\n\n```bash\ngortex mcp\n```\n\n```go\nfunc main() {}\n```\n")
	e := NewMarkdownExtractor()
	result, err := e.Extract("README.md", src)
	require.NoError(t, err)

	vars := nodesOfKind(result.Nodes, graph.KindVariable)
	// Should have heading + 2 code blocks
	codeBlocks := 0
	for _, v := range vars {
		if _, ok := v.Meta["code_language"]; ok {
			codeBlocks++
		}
	}
	assert.Equal(t, 2, codeBlocks)
}

func TestMarkdownExtractor_FileNode(t *testing.T) {
	src := []byte("# Title\n")
	e := NewMarkdownExtractor()
	result, err := e.Extract("doc.md", src)
	require.NoError(t, err)

	files := nodesOfKind(result.Nodes, graph.KindFile)
	require.Len(t, files, 1)
	assert.Equal(t, "doc.md", files[0].Name)
}

func TestMarkdownExtractor_Extensions(t *testing.T) {
	e := NewMarkdownExtractor()
	assert.Equal(t, "markdown", e.Language())
	assert.Equal(t, []string{".md", ".mdx"}, e.Extensions())
}

func TestMarkdownExtractor_WikiLinks(t *testing.T) {
	src := []byte(`# Notes

See [[Other Page]] for details, and [[guide/setup|the setup guide]].

A heading anchor [[Reference#Section]] resolves to the page.

A same-page anchor [[#Local Heading]] is not a document relation.
`)
	e := NewMarkdownExtractor()
	result, err := e.Extract("notes.md", src)
	require.NoError(t, err)

	imports := edgesOfKind(result.Edges, graph.EdgeImports)
	targets := make([]string, len(imports))
	for i, ed := range imports {
		targets[i] = ed.To
	}
	assert.Contains(t, targets, "unresolved::import::Other Page")
	assert.Contains(t, targets, "unresolved::import::guide/setup")
	assert.Contains(t, targets, "unresolved::import::Reference")
	// The same-page anchor [[#Local Heading]] has no document target.
	assert.NotContains(t, targets, "unresolved::import::")
}

func TestMarkdownExtractor_Frontmatter(t *testing.T) {
	src := []byte(`---
title: My Note
tags:
  - parsing
  - graph
related: "[[Parent Note]]"
up: ../index.md
---

# My Note

Body text with a [[Sibling]] link.
`)
	e := NewMarkdownExtractor()
	result, err := e.Extract("note.md", src)
	require.NoError(t, err)

	imports := make([]string, 0)
	refs := make([]string, 0)
	for _, ed := range result.Edges {
		switch ed.Kind {
		case graph.EdgeImports:
			imports = append(imports, ed.To)
		case graph.EdgeReferences:
			refs = append(refs, ed.To)
		}
	}
	// Frontmatter wiki-link, frontmatter doc path, and a body wiki-link.
	assert.Contains(t, imports, "unresolved::import::Parent Note")
	assert.Contains(t, imports, "unresolved::import::../index.md")
	assert.Contains(t, imports, "unresolved::import::Sibling")
	// `tags:` entries become topic relations.
	assert.Contains(t, refs, "unresolved::tag::parsing")
	assert.Contains(t, refs, "unresolved::tag::graph")
}

// Only path links are marked for the resolver; wiki links and frontmatter values are not.
func TestMarkdownExtractor_MarksOnlyPathLinks(t *testing.T) {
	src := []byte(`---
up: ../index.md
---

# Doc

Path [p](../a.md "Title"), image ![](img/b.png), wiki [[Wiki Page]] and [r][ref].

[ref]: <c d.md>

| Cell |
| ---- |
| [cell](e%20f.md?x=1#top) |
`)
	result, err := NewMarkdownExtractor().Extract("docs/doc.md", src)
	require.NoError(t, err)

	marked := map[string]string{}
	for _, ed := range edgesOfKind(result.Edges, graph.EdgeImports) {
		v, _ := ed.Meta[graph.MarkdownPathLinkMeta].(string)
		marked[ed.To] = v
	}
	assert.Equal(t, map[string]string{
		"unresolved::import::../index.md": "",
		"unresolved::import::../a.md":     "../a.md",
		"unresolved::import::img/b.png":   "img/b.png",
		"unresolved::import::Wiki Page":   "",
		"unresolved::import::c d.md":      "c d.md",
		"unresolved::import::e f.md":      "e f.md",
	}, marked)
}

// One target linked both ways keeps one edge, and the path link marks it.
func TestMarkdownExtractor_PathLinkMarksEarlierWikiOrFrontmatterEdge(t *testing.T) {
	src := []byte(`---
up: ../index.md
---

# Doc

Wiki [[guide.md]] then [guide](guide.md) and [index](../index.md).
`)
	result, err := NewMarkdownExtractor().Extract("docs/doc.md", src)
	require.NoError(t, err)

	imports := edgesOfKind(result.Edges, graph.EdgeImports)
	require.Len(t, imports, 2)
	for _, ed := range imports {
		assert.Equal(t, strings.TrimPrefix(ed.To, "unresolved::import::"), ed.Meta[graph.MarkdownPathLinkMeta])
	}
}

// A footnote definition parses as a reference definition but names no file.
func TestMarkdownExtractor_FootnoteIsNotALink(t *testing.T) {
	src := []byte("# Doc\n\nClaim.[^n]\n\n[^n]: Ibid.\n")
	result, err := NewMarkdownExtractor().Extract("docs/doc.md", src)
	require.NoError(t, err)
	assert.Empty(t, edgesOfKind(result.Edges, graph.EdgeImports))
}

// One file written two ways is one link edge.
func TestMarkdownExtractor_PathLinkSpellingsShareOneEdge(t *testing.T) {
	src := []byte("# Doc\n\n[a](./b.md)\n\n[b](b.md) and [c](x/../b.md)\n")
	result, err := NewMarkdownExtractor().Extract("docs/doc.md", src)
	require.NoError(t, err)
	imports := edgesOfKind(result.Edges, graph.EdgeImports)
	require.Len(t, imports, 1)
	assert.Equal(t, "unresolved::import::b.md", imports[0].To)
}

// A destination with a URL scheme or a protocol-relative host names no file.
func TestMarkdownExtractor_URLSchemesAreNotLinks(t *testing.T) {
	src := []byte(`# Doc

Mail [m](mailto:a@example.com), image ![](data:image/png;base64,iVBORw0KGgo=), host [h](//cdn.example.com/x.md).

[r]: ftp://host/file.md
[s]: mailto:b@example.com

| Call |
| ---- |
| [t](tel:+15551234) |
`)
	result, err := NewMarkdownExtractor().Extract("docs/doc.md", src)
	require.NoError(t, err)
	assert.Empty(t, edgesOfKind(result.Edges, graph.EdgeImports))
}

// An empty label is an image only after "!"; a C++ lambda in prose is not a link.
func TestMarkdownExtractor_EmptyLabelNeedsImageMarker(t *testing.T) {
	src := []byte("# Doc\n\nUse `std::sort(v.begin(), v.end(), [](int x, int y) { return x < y; })`.\n")
	result, err := NewMarkdownExtractor().Extract("docs/doc.md", src)
	require.NoError(t, err)
	assert.Empty(t, edgesOfKind(result.Edges, graph.EdgeImports))
}

func TestMarkdownExtractor_CodeSpansDoNotEmitLinks(t *testing.T) {
	src := []byte("# Docs\n\nWrite `[label](fake/path.md)` and `[[Fake Page]]`.\n\nReal [path](real/path.md) and [[Real Page]] stay.\n\nA link next to `[ignored](ignored/path.md)` is [adjacent](adjacent/path.md).\n\n| Syntax | Page |\n| ------ | ---- |\n| `[x](table/fake.md)` | [cell](table/real.md) |\n")
	result, err := NewMarkdownExtractor().Extract("docs/doc.md", src)
	require.NoError(t, err)

	imports := edgesOfKind(result.Edges, graph.EdgeImports)
	targets := make([]string, 0, len(imports))
	for _, edge := range imports {
		targets = append(targets, edge.To)
	}
	assert.ElementsMatch(t, []string{
		"unresolved::import::real/path.md",
		"unresolved::import::Real Page",
		"unresolved::import::adjacent/path.md",
		"unresolved::import::table/real.md",
	}, targets)
}

// A link around an image keeps both targets: the badge and the page it links to.
func TestMarkdownExtractor_LinkAroundImageKeepsBothTargets(t *testing.T) {
	src := []byte(`# Doc

[![build](badge.svg)](docs/ci.md) and [![](img/logo.png "Logo") docs](guide.md#top).

![plain](img/plain.png)
`)
	result, err := NewMarkdownExtractor().Extract("README.md", src)
	require.NoError(t, err)

	marked := map[string]string{}
	for _, ed := range edgesOfKind(result.Edges, graph.EdgeImports) {
		v, _ := ed.Meta[graph.MarkdownPathLinkMeta].(string)
		marked[ed.To] = v
	}
	assert.Equal(t, map[string]string{
		"unresolved::import::badge.svg":     "badge.svg",
		"unresolved::import::docs/ci.md":    "docs/ci.md",
		"unresolved::import::img/logo.png":  "img/logo.png",
		"unresolved::import::guide.md":      "guide.md",
		"unresolved::import::img/plain.png": "img/plain.png",
	}, marked)
}

// A badge inside a link to a URL still yields the badge image when it is a path.
func TestMarkdownExtractor_LinkAroundImageSkipsURLTargets(t *testing.T) {
	src := []byte("# Doc\n\n[![build](badge.svg)](https://ci.example.com/run)\n")
	result, err := NewMarkdownExtractor().Extract("README.md", src)
	require.NoError(t, err)
	imports := edgesOfKind(result.Edges, graph.EdgeImports)
	require.Len(t, imports, 1)
	assert.Equal(t, "unresolved::import::badge.svg", imports[0].To)
}
