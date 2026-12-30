//go:build !gortex_mcp_sharded || gortex_mcp_shard2

package mcp

import (
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap"

	"github.com/zzet/gortex/internal/config"
	"github.com/zzet/gortex/internal/graph"
	"github.com/zzet/gortex/internal/indexer"
)

// moveJSTS runs move_symbol and returns the decoded response.
func moveJSTS(t *testing.T, srv *Server, args map[string]any) map[string]any {
	t.Helper()
	result := callTool(t, srv, "move_symbol", args)
	require.False(t, result.IsError, "result error: %v", result.Content)
	return decodeFileOpsResult(t, result)
}

// refuseJSTS runs move_symbol, expects a refusal and checks that no file
// changed.
func refuseJSTS(t *testing.T, srv *Server, dir string, files map[string]string, args map[string]any) string {
	t.Helper()
	result := callTool(t, srv, "move_symbol", args)
	require.True(t, result.IsError, "expected a refusal, got %v", result.Content)
	for rel, want := range files {
		got, err := os.ReadFile(filepath.Join(dir, rel))
		require.NoError(t, err)
		assert.Equal(t, want, string(got), "%s changed although the move was refused", rel)
	}
	return mustErrText(t, result)
}

func readRel(t *testing.T, dir, rel string) string {
	t.Helper()
	b, err := os.ReadFile(filepath.Join(dir, rel))
	require.NoError(t, err)
	return string(b)
}

type graphFacts interface {
	AllNodes() []*graph.Node
	AllEdges() []*graph.Edge
}

// jstsFacts lists the nodes and edges of the TypeScript and JavaScript files.
func jstsFacts(g graphFacts) []string {
	ids := map[string]bool{}
	var out []string
	for _, n := range g.AllNodes() {
		if isJSTSSourcePath(n.FilePath) {
			ids[n.ID] = true
			out = append(out, fmt.Sprintf("node %s %s", n.ID, n.Kind))
		}
	}
	for _, e := range g.AllEdges() {
		if ids[e.From] || ids[e.To] {
			out = append(out, fmt.Sprintf("edge %s -%s-> %s", e.From, e.Kind, e.To))
		}
	}
	sort.Strings(out)
	return out
}

// assertMatchesFreshIndex checks that the server's graph after a move holds
// the same TypeScript and JavaScript nodes and edges as a fresh index of the
// files on disk.
func assertMatchesFreshIndex(t *testing.T, srv *Server, dir string) {
	t.Helper()
	fresh := graph.New()
	idx := indexer.New(fresh, testRegistry(), config.Default().Index, zap.NewNop())
	_, err := idx.Index(dir)
	require.NoError(t, err)
	assert.Equal(t, jstsFacts(fresh), jstsFacts(srv.engineFor(t.Context()).Reader()), "index after the move differs from a fresh index")
}

func TestMoveSymbolJSTS_RewritesNamedImporterAndCarriesImports(t *testing.T) {
	srv, dir := setupMoveInlineRepo(t, map[string]string{
		"src/a.ts": `import { helper } from './util';

/** Foo doc */
export function Foo(): number {
  return helper();
}

export const Bar = 1;
`,
		"src/util.ts": "export function helper(): number { return 1; }\n",
		"src/b.ts":    "export const existing = 2;\n",
		"src/c.ts":    "import { Foo, Bar } from './a';\n\nexport const x = Foo() + Bar;\n",
	})

	resp := moveJSTS(t, srv, map[string]any{"id": "src/a.ts::Foo", "target_file": "src/b.ts"})
	assert.Equal(t, "typescript", resp["language"])
	assert.Equal(t, "src/b.ts::Foo", resp["target_id"])
	assert.Equal(t, float64(1), resp["references_rewritten"])

	assert.Equal(t, "export const Bar = 1;\n", readRel(t, dir, "src/a.ts"))
	assert.Equal(t, `import { helper } from './util';

export const existing = 2;

/** Foo doc */
export function Foo(): number {
  return helper();
}
`, readRel(t, dir, "src/b.ts"))
	assert.Equal(t, "import { Bar } from './a';\nimport { Foo } from './b';\n\nexport const x = Foo() + Bar;\n", readRel(t, dir, "src/c.ts"))
	assertMatchesFreshIndex(t, srv, dir)
}

func TestMoveSymbolJSTS_SingleImportKeepsSpecifierStyle(t *testing.T) {
	srv, dir := setupMoveInlineRepo(t, map[string]string{
		"src/a.ts":       "export const Foo = 1;\nexport const Other = 2;\n",
		"src/lib/b.ts":   "export const B = 1;\n",
		"src/js.ts":      "import { Foo } from \"./a.js\";\nexport const y = Foo;\n",
		"src/plain.ts":   "import type { Foo as F } from './a';\nexport type Y = typeof F;\n",
		"src/deep/c.tsx": "import { Foo } from '../a';\nexport const z = Foo;\n",
	})

	resp := moveJSTS(t, srv, map[string]any{"id": "src/a.ts::Foo", "target_file": "src/lib/b.ts"})
	assert.Equal(t, float64(3), resp["references_rewritten"])

	assert.Equal(t, "export const Other = 2;\n", readRel(t, dir, "src/a.ts"))
	assert.Equal(t, "export const B = 1;\n\nexport const Foo = 1;\n", readRel(t, dir, "src/lib/b.ts"))
	assert.Equal(t, "import { Foo } from \"./lib/b.js\";\nexport const y = Foo;\n", readRel(t, dir, "src/js.ts"))
	assert.Equal(t, "import type { Foo as F } from './lib/b';\nexport type Y = typeof F;\n", readRel(t, dir, "src/plain.ts"))
	assert.Equal(t, "import { Foo } from '../lib/b';\nexport const z = Foo;\n", readRel(t, dir, "src/deep/c.tsx"))
	assertMatchesFreshIndex(t, srv, dir)
}

func TestMoveSymbolJSTS_RepointsBarrelAndLeavesItsConsumers(t *testing.T) {
	srv, dir := setupMoveInlineRepo(t, map[string]string{
		"src/a.ts":     "export function Foo() { return 1; }\n\nexport function Keep() { return 2; }\n",
		"src/b.ts":     "export const B = 1;\n",
		"src/index.ts": "export { Foo, Keep } from './a';\n",
		"src/d.tsx":    "import { Foo } from './index';\nexport const y = Foo();\n",
	})

	moveJSTS(t, srv, map[string]any{"id": "src/a.ts::Foo", "target_file": "src/b.ts"})

	assert.Equal(t, "export function Keep() { return 2; }\n", readRel(t, dir, "src/a.ts"))
	assert.Equal(t, "export { Keep } from './a';\nexport { Foo } from './b';\n", readRel(t, dir, "src/index.ts"))
	assert.Equal(t, "import { Foo } from './index';\nexport const y = Foo();\n", readRel(t, dir, "src/d.tsx"))
	assertMatchesFreshIndex(t, srv, dir)
}

func TestMoveSymbolJSTS_SourceThatStillUsesTheNameImportsIt(t *testing.T) {
	srv, dir := setupMoveInlineRepo(t, map[string]string{
		"src/a.ts": "import { x } from './x';\n\nexport interface Shape { n: number }\n\nexport function area(s: Shape): number { return s.n + x; }\n",
		"src/x.ts": "export const x = 1;\n",
		"src/b.ts": "export const B = 1;\n",
	})

	moveJSTS(t, srv, map[string]any{"id": "src/a.ts::Shape", "target_file": "src/b.ts"})

	assert.Equal(t, "import { x } from './x';\nimport type { Shape } from './b';\n\nexport function area(s: Shape): number { return s.n + x; }\n", readRel(t, dir, "src/a.ts"))
	assert.Equal(t, "export const B = 1;\n\nexport interface Shape { n: number }\n", readRel(t, dir, "src/b.ts"))
	assertMatchesFreshIndex(t, srv, dir)
}

func TestMoveSymbolJSTS_CreatesTargetWithDirectiveAndRebasedImports(t *testing.T) {
	srv, dir := setupMoveInlineRepo(t, map[string]string{
		"src/a.tsx": `'use client';

import React from 'react';
import { theme } from './theme';

export const Button = () => <button style={theme}>{React.version}</button>;

export const Other = 1;
`,
		"src/theme.ts": "export const theme = {};\n",
	})

	resp := moveJSTS(t, srv, map[string]any{"id": "src/a.tsx::Button", "target_file": "src/ui/Button.tsx"})
	require.NotEmpty(t, resp["touched"])

	assert.Equal(t, "'use client';\n\nexport const Other = 1;\n", readRel(t, dir, "src/a.tsx"))
	assert.Equal(t, `'use client';

import React from 'react';
import { theme } from '../theme';

export const Button = () => <button style={theme}>{React.version}</button>;
`, readRel(t, dir, "src/ui/Button.tsx"))
	assertMatchesFreshIndex(t, srv, dir)
}

func TestMoveSymbolJSTS_MovesIntoTargetThatImportedIt(t *testing.T) {
	srv, dir := setupMoveInlineRepo(t, map[string]string{
		"src/a.js": "export function Foo() { return 1; }\nexport const A = 1;\n",
		"src/b.js": "import { Foo, A } from './a';\n\nexport const B = Foo() + A;\n",
	})

	moveJSTS(t, srv, map[string]any{"id": "src/a.js::Foo", "target_file": "src/b.js"})

	assert.Equal(t, "export const A = 1;\n", readRel(t, dir, "src/a.js"))
	assert.Equal(t, "import { A } from './a';\n\nexport const B = Foo() + A;\n\nexport function Foo() { return 1; }\n", readRel(t, dir, "src/b.js"))
	assertMatchesFreshIndex(t, srv, dir)
}

func TestMoveSymbolJSTS_DropsSourceImportOnlyTheMovedCodeUsed(t *testing.T) {
	srv, dir := setupMoveInlineRepo(t, map[string]string{
		"src/a.ts": "import { B } from './b';\n\nexport function Foo() { return B; }\nexport const A = 1;\n",
		"src/b.ts": "export const B = 2;\n",
	})

	moveJSTS(t, srv, map[string]any{"id": "src/a.ts::Foo", "target_file": "src/b.ts"})

	assert.Equal(t, "export const A = 1;\n", readRel(t, dir, "src/a.ts"))
	assert.Equal(t, "export const B = 2;\n\nexport function Foo() { return B; }\n", readRel(t, dir, "src/b.ts"))
	assertMatchesFreshIndex(t, srv, dir)
}

func TestMoveSymbolJSTS_MergesIntoImporterExistingTargetImport(t *testing.T) {
	srv, dir := setupMoveInlineRepo(t, map[string]string{
		"src/a.ts": "export const Foo = 1;\nexport const A = 1;\n",
		"src/b.ts": "export const B = 2;\n",
		"src/c.ts": "import { B } from './b';\nimport { Foo } from './a';\n\nexport const c = Foo + B;\n",
	})

	moveJSTS(t, srv, map[string]any{"id": "src/a.ts::Foo", "target_file": "src/b.ts"})

	assert.Equal(t, "import { B, Foo } from './b';\n\nexport const c = Foo + B;\n", readRel(t, dir, "src/c.ts"))
	assertMatchesFreshIndex(t, srv, dir)
}

func TestMoveSymbolJSTS_SnippetTakesTargetLineEndings(t *testing.T) {
	srv, dir := setupMoveInlineRepo(t, map[string]string{
		"src/a.ts": "export const A = 1;\r\nexport function Foo() {\r\n  return 1;\r\n}\r\n",
		"src/b.ts": "export const B = 2;\n",
	})

	moveJSTS(t, srv, map[string]any{"id": "src/a.ts::Foo", "target_file": "src/b.ts"})

	assert.Equal(t, "export const A = 1;\r\n", readRel(t, dir, "src/a.ts"))
	assert.Equal(t, "export const B = 2;\n\nexport function Foo() {\n  return 1;\n}\n", readRel(t, dir, "src/b.ts"))
}

func TestMoveSymbolJSTS_DryRunWritesNothing(t *testing.T) {
	files := map[string]string{
		"src/a.ts": "export const Foo = 1;\n",
		"src/b.ts": "export const B = 1;\n",
		"src/c.ts": "import { Foo } from './a';\nexport const c = Foo;\n",
	}
	srv, dir := setupMoveInlineRepo(t, copyFiles(files))

	resp := moveJSTS(t, srv, map[string]any{"id": "src/a.ts::Foo", "target_file": "src/b.ts", "dry_run": true})
	assert.Equal(t, true, resp["dry_run"])
	assert.Equal(t, float64(3), resp["files_touched"])
	for rel, want := range files {
		assert.Equal(t, want, readRel(t, dir, rel))
	}
}

func copyFiles(files map[string]string) map[string]string {
	out := make(map[string]string, len(files))
	for k, v := range files {
		out[k] = v
	}
	return out
}

func TestMoveSymbolJSTS_Refusals(t *testing.T) {
	cases := []struct {
		name   string
		files  map[string]string
		args   map[string]any
		reason string
	}{
		{
			name: "default export",
			files: map[string]string{
				"src/a.ts": "export default function Foo() { return 1; }\n",
				"src/b.ts": "export const B = 1;\n",
			},
			args:   map[string]any{"id": "src/a.ts::Foo", "target_file": "src/b.ts"},
			reason: "default export",
		},
		{
			name: "unexported helper",
			files: map[string]string{
				"src/a.ts": "function helper() { return 1; }\nexport function Foo() { return helper(); }\n",
				"src/b.ts": "export const B = 1;\n",
			},
			args:   map[string]any{"id": "src/a.ts::Foo", "target_file": "src/b.ts"},
			reason: "uses helper, which src/a.ts does not export",
		},
		{
			name: "export star",
			files: map[string]string{
				"src/a.ts":     "export const Foo = 1;\n",
				"src/b.ts":     "export const B = 1;\n",
				"src/index.ts": "export * from './a';\n",
			},
			args:   map[string]any{"id": "src/a.ts::Foo", "target_file": "src/b.ts"},
			reason: "export *",
		},
		{
			name: "namespace import",
			files: map[string]string{
				"src/a.ts": "export const Foo = 1;\n",
				"src/b.ts": "export const B = 1;\n",
				"src/c.ts": "import * as a from './a';\nexport const c = a.Foo;\n",
			},
			args:   map[string]any{"id": "src/a.ts::Foo", "target_file": "src/b.ts"},
			reason: "namespace import a",
		},
		{
			name: "dynamic import",
			files: map[string]string{
				"src/a.ts": "export const Foo = 1;\n",
				"src/b.ts": "export const B = 1;\n",
				"src/c.ts": "export const load = () => import('./a');\n",
			},
			args:   map[string]any{"id": "src/a.ts::Foo", "target_file": "src/b.ts"},
			reason: "import() or require()",
		},
		{
			name: "dynamic import in target",
			files: map[string]string{
				"src/a.ts": "export const Foo = 1;\n",
				"src/b.ts": "export const load = () => import('./a');\n",
			},
			args:   map[string]any{"id": "src/a.ts::Foo", "target_file": "src/b.ts"},
			reason: "import() or require()",
		},
		{
			name: "require",
			files: map[string]string{
				"src/a.js":  "export const Foo = 1;\n",
				"src/b.js":  "export const B = 1;\n",
				"src/c.cjs": "const a = require('./a.js');\nmodule.exports = a.Foo;\n",
			},
			args:   map[string]any{"id": "src/a.js::Foo", "target_file": "src/b.js"},
			reason: "import() or require()",
		},
		{
			name: "cycle",
			files: map[string]string{
				"src/a.ts": "export const base = 1;\nexport const Foo = base + 1;\nexport const twice = Foo * 2;\n",
				"src/b.ts": "export const B = 1;\n",
			},
			args:   map[string]any{"id": "src/a.ts::Foo", "target_file": "src/b.ts"},
			reason: "import each other",
		},
		{
			name: "target declares the name",
			files: map[string]string{
				"src/a.ts": "export const Foo = 1;\n",
				"src/b.ts": "export const Foo = 2;\n",
			},
			args:   map[string]any{"id": "src/a.ts::Foo", "target_file": "src/b.ts"},
			reason: "already declares Foo",
		},
		{
			name: "jsx into a .ts file",
			files: map[string]string{
				"src/a.tsx": "export const Foo = () => <div />;\n",
				"src/b.ts":  "export const B = 1;\n",
			},
			args:   map[string]any{"id": "src/a.tsx::Foo", "target_file": "src/b.ts"},
			reason: "contains JSX",
		},
		{
			name: "typescript into javascript",
			files: map[string]string{
				"src/a.ts": "export const Foo: number = 1;\n",
				"src/b.js": "export const B = 1;\n",
			},
			args:   map[string]any{"id": "src/a.ts::Foo", "target_file": "src/b.js"},
			reason: "TypeScript code into a JavaScript file",
		},
		{
			name: "declared with other names",
			files: map[string]string{
				"src/a.ts": "export const Foo = 1, Bar = 2;\n",
				"src/b.ts": "export const B = 1;\n",
			},
			args:   map[string]any{"id": "src/a.ts::Foo", "target_file": "src/b.ts"},
			reason: "declared together with other names",
		},
		{
			name: "use client source into a target without it",
			files: map[string]string{
				"src/a.tsx": "'use client';\n\nexport const Foo = 1;\n",
				"src/b.tsx": "export const B = 1;\n",
			},
			args:   map[string]any{"id": "src/a.tsx::Foo", "target_file": "src/b.tsx"},
			reason: "starts with 'use client'",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			srv, dir := setupMoveInlineRepo(t, copyFiles(tc.files))
			body := refuseJSTS(t, srv, dir, tc.files, tc.args)
			assert.Contains(t, body, tc.reason)
		})
	}
}

func TestMoveSymbolJSTS_RefusesPathAliasImporter(t *testing.T) {
	files := map[string]string{
		"tsconfig.json": `{"compilerOptions": {"baseUrl": ".", "paths": {"@/*": ["src/*"]}}}` + "\n",
		"src/a.ts":      "export const Foo = 1;\n",
		"src/b.ts":      "export const B = 1;\n",
		"src/c.ts":      "import { Foo } from '@/a';\nexport const c = Foo;\n",
	}
	srv, dir := setupMoveInlineRepo(t, copyFiles(files))
	usages := srv.engineFor(t.Context()).FindUsages("src/a.ts::Foo")
	imported := false
	for _, e := range usages.Edges {
		imported = imported || (e.Kind == graph.EdgeImports && strings.HasPrefix(e.From, "src/c.ts"))
	}
	if !imported {
		t.Skip("the indexer did not resolve the tsconfig path alias in this harness")
	}
	body := refuseJSTS(t, srv, dir, files, map[string]any{"id": "src/a.ts::Foo", "target_file": "src/b.ts"})
	assert.Contains(t, body, "path alias or a package name")
}
