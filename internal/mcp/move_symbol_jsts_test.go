//go:build !gortex_mcp_sharded || gortex_mcp_shard2

package mcp

import (
	"fmt"
	"os"
	"os/exec"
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

	assert.Equal(t, "import './util';\n\nexport const Bar = 1;\n", readRel(t, dir, "src/a.ts"))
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
	assert.Equal(t, "import \"./a.js\";\nimport { Foo } from \"./lib/b.js\";\nexport const y = Foo;\n", readRel(t, dir, "src/js.ts"))
	assert.Equal(t, "import type { Foo as F } from './lib/b';\nexport type Y = typeof F;\n", readRel(t, dir, "src/plain.ts"))
	assert.Equal(t, "import '../a';\nimport { Foo } from '../lib/b';\nexport const z = Foo;\n", readRel(t, dir, "src/deep/c.tsx"))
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

	assert.Equal(t, "'use client';\n\nimport 'react';\nimport './theme';\n\nexport const Other = 1;\n", readRel(t, dir, "src/a.tsx"))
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

	assert.Equal(t, "import './b';\nexport const A = 1;\n", readRel(t, dir, "src/a.ts"))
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

	assert.Equal(t, "import { B, Foo } from './b';\nimport './a';\n\nexport const c = Foo + B;\n", readRel(t, dir, "src/c.ts"))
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

func TestMoveSymbolJSTS_PlacesDeclarationAboveTargetUses(t *testing.T) {
	srv, dir := setupMoveInlineRepo(t, map[string]string{
		"src/x.ts": "export const x = 1;\n",
		"src/a.ts": "export const Foo = 1;\nexport const A = 2;\n",
		"src/b.ts": "import { x } from './x';\nimport { Foo } from './a';\n\nexport const B = Foo + x;\n",
	})

	moveJSTS(t, srv, map[string]any{"id": "src/a.ts::Foo", "target_file": "src/b.ts"})

	assert.Equal(t, "export const A = 2;\n", readRel(t, dir, "src/a.ts"))
	assert.Equal(t, "import { x } from './x';\n\nexport const Foo = 1;\n\nexport const B = Foo + x;\n", readRel(t, dir, "src/b.ts"))
	assertMatchesFreshIndex(t, srv, dir)
}

// runNode runs each entry script with Node.js in dir and returns what it
// printed.
func runNode(t *testing.T, node, dir string, entries ...string) []string {
	t.Helper()
	var out []string
	for _, entry := range entries {
		cmd := exec.Command(node, entry)
		cmd.Dir = dir
		b, err := cmd.CombinedOutput()
		require.NoError(t, err, "%s: %s", entry, b)
		out = append(out, strings.TrimSpace(string(b)))
	}
	return out
}

func TestMoveSymbolJSTS_ImportersKeepEvaluatingTheSource(t *testing.T) {
	node, err := exec.LookPath("node")
	if err != nil {
		t.Skip("node is not installed")
	}
	srv, dir := setupMoveInlineRepo(t, map[string]string{
		"package.json":    "{ \"type\": \"module\" }\n",
		"src/log.js":      "export const log = [];\n",
		"src/register.js": "import { log } from './log.js';\n\nlog.push('register');\n",
		"src/a.js":        "import './register.js';\nimport { log } from './log.js';\n\nlog.push('a');\n\nexport function answer() { return 42; }\nexport const other = 1;\n",
		"src/b.js":        "export const B = 1;\n\nexport function helper() { return B; }\n",
		"src/c.js":        "import { answer } from './a.js';\nimport { log } from './log.js';\n\nexport const run = () => [answer(), ...log].join(',');\n",
		"src/index.js":    "export { answer } from './a.js';\n",
		"src/d.js":        "import { answer } from './index.js';\nimport { log } from './log.js';\n\nexport const run = () => [answer(), ...log].join(',');\n",
		"direct.js":       "import { run } from './src/c.js';\n\nconsole.log(run());\n",
		"barrel.js":       "import { run } from './src/d.js';\n\nconsole.log(run());\n",
	})
	before := runNode(t, node, dir, "direct.js", "barrel.js")
	require.Equal(t, []string{"42,register,a", "42,register,a"}, before)

	moveJSTS(t, srv, map[string]any{"id": "src/a.js::answer", "target_file": "src/b.js"})

	assert.Equal(t, before, runNode(t, node, dir, "direct.js", "barrel.js"))
	assert.Equal(t, "import './a.js';\nimport { answer } from './b.js';\nimport { log } from './log.js';\n\nexport const run = () => [answer(), ...log].join(',');\n", readRel(t, dir, "src/c.js"))
	assert.Equal(t, "import './a.js';\nexport { answer } from './b.js';\n", readRel(t, dir, "src/index.js"))
	assertMatchesFreshIndex(t, srv, dir)
}

func TestMoveSymbolJSTS_SourceKeepsLoadingWhatOnlyTheMovedCodeUsed(t *testing.T) {
	node, err := exec.LookPath("node")
	if err != nil {
		t.Skip("node is not installed")
	}
	srv, dir := setupMoveInlineRepo(t, map[string]string{
		"package.json":  "{ \"type\": \"module\" }\n",
		"src/log.js":    "export const log = [];\n",
		"src/plugin.js": "import { log } from './log.js';\n\nlog.push('plugin');\n\nexport function register() { return 1; }\n",
		"src/a.js":      "import { register } from './plugin.js';\nimport { log } from './log.js';\n\nexport function answer() { return register() + 41; }\nexport const other = () => log.join(',');\n",
		"consumer.js":   "import { other } from './src/a.js';\n\nconsole.log(other());\n",
	})
	before := runNode(t, node, dir, "consumer.js")
	require.Equal(t, []string{"plugin"}, before)

	moveJSTS(t, srv, map[string]any{"id": "src/a.js::answer", "target_file": "src/b.js"})

	assert.Equal(t, before, runNode(t, node, dir, "consumer.js"))
	assert.Equal(t, "import './plugin.js';\nimport { log } from './log.js';\nexport const other = () => log.join(',');\n", readRel(t, dir, "src/a.js"))
	assertMatchesFreshIndex(t, srv, dir)
}

func TestMoveSymbolJSTS_SourceImportsTheMovedCodeOnlyUsed(t *testing.T) {
	for _, tc := range []struct {
		name  string
		files map[string]string
		id    string
		want  string
	}{
		{
			name: "package import keeps a bare import",
			files: map[string]string{
				"src/a.ts": "import React from 'react';\nimport { x } from './x';\n\nexport function Foo() { return React.createElement('div'); }\nexport const A = x;\n",
				"src/x.ts": "export const x = 1;\n",
			},
			id:   "src/a.ts::Foo",
			want: "import 'react';\nimport { x } from './x';\nexport const A = x;\n",
		},
		{
			name: "another import of the module still loads it",
			files: map[string]string{
				"src/a.js":      "import { register } from './plugin.js';\nimport { other } from './plugin.js';\n\nexport function Foo() { return register(); }\nexport const A = other;\n",
				"src/plugin.js": "export function register() { return 1; }\nexport const other = 2;\n",
				"src/b.js":      "export const B = 1;\n",
			},
			id:   "src/a.js::Foo",
			want: "import { other } from './plugin.js';\nexport const A = other;\n",
		},
		{
			name: "an unused JavaScript import still loads the module",
			files: map[string]string{
				"src/a.js":      "import { register } from './plugin.js';\nimport { other } from './plugin.js';\n\nexport function Foo() { return register(); }\nexport const A = 1;\n",
				"src/plugin.js": "export function register() { return 1; }\nexport const other = 2;\n",
				"src/b.js":      "export const B = 1;\n",
			},
			id:   "src/a.js::Foo",
			want: "import { other } from './plugin.js';\nexport const A = 1;\n",
		},
		{
			name: "type-only import goes",
			files: map[string]string{
				"src/a.ts":     "import type { Props } from './props';\n\nexport interface Foo { p: Props }\nexport const A = 1;\n",
				"src/props.ts": "export interface Props { n: number }\n",
				"src/b.ts":     "export const B = 1;\n",
			},
			id:   "src/a.ts::Foo",
			want: "export const A = 1;\n",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			srv, dir := setupMoveInlineRepo(t, tc.files)
			src := strings.SplitN(tc.id, "::", 2)[0]
			tgt := strings.Replace(src, "/a.", "/b.", 1)
			moveJSTS(t, srv, map[string]any{"id": tc.id, "target_file": tgt})
			assert.Equal(t, tc.want, readRel(t, dir, src))
		})
	}
}

func TestMoveSymbolJSTS_KeepsFirstSourceLoadBeforeAnInterveningImport(t *testing.T) {
	node, err := exec.LookPath("node")
	if err != nil {
		t.Skip("node is not installed")
	}
	srv, dir := setupMoveInlineRepo(t, map[string]string{
		"package.json":   "{ \"type\": \"module\" }\n",
		"src/source.js":  "console.log('source');\n\nexport function answer() { return 42; }\nexport const retained = 1;\n",
		"src/between.js": "console.log('between');\n",
		"src/target.js":  "export const T = 1;\n",
		"consumer.js":    "import { answer } from './src/source.js';\nimport './src/between.js';\nexport { retained } from './src/source.js';\nconsole.log(answer());\n",
	})
	before := runNode(t, node, dir, "consumer.js")
	require.Equal(t, []string{"source\nbetween\n42"}, before)

	moveJSTS(t, srv, map[string]any{"id": "src/source.js::answer", "target_file": "src/target.js"})

	assert.Equal(t, before, runNode(t, node, dir, "consumer.js"))
	assert.Equal(t, "import './src/source.js';\nimport { answer } from './src/target.js';\nimport './src/between.js';\nexport { retained } from './src/source.js';\nconsole.log(answer());\n", readRel(t, dir, "consumer.js"))
	assertMatchesFreshIndex(t, srv, dir)
}

func TestMoveSymbolJSTS_KeepsFirstSourceLoadWhenTheNextLoadIsRewrittenToo(t *testing.T) {
	node, err := exec.LookPath("node")
	if err != nil {
		t.Skip("node is not installed")
	}
	srv, dir := setupMoveInlineRepo(t, map[string]string{
		"package.json":   "{ \"type\": \"module\" }\n",
		"src/source.js":  "console.log('source');\n\nexport function answer() { return 42; }\nexport const retained = 1;\n",
		"src/between.js": "console.log('between');\n",
		"src/target.js":  "export const T = 1;\n",
		"consumer.js":    "import { answer as a } from './src/source.js';\nimport { answer as b } from './src/source.js';\nimport './src/between.js';\nexport { retained } from './src/source.js';\nconsole.log(a() + b());\n",
	})
	before := runNode(t, node, dir, "consumer.js")
	require.Equal(t, []string{"source\nbetween\n84"}, before)

	moveJSTS(t, srv, map[string]any{"id": "src/source.js::answer", "target_file": "src/target.js"})

	assert.Equal(t, before, runNode(t, node, dir, "consumer.js"))
	assert.Equal(t, "import './src/source.js';\nimport { answer as a } from './src/target.js';\nimport { answer as b } from './src/target.js';\nimport './src/between.js';\nexport { retained } from './src/source.js';\nconsole.log(a() + b());\n", readRel(t, dir, "consumer.js"))
	assertMatchesFreshIndex(t, srv, dir)
}

func TestMoveSymbolJSTS_KeepsTargetsFirstLoadInPlace(t *testing.T) {
	node, err := exec.LookPath("node")
	if err != nil {
		t.Skip("node is not installed")
	}
	srv, dir := setupMoveInlineRepo(t, map[string]string{
		"package.json":   "{ \"type\": \"module\" }\n",
		"src/source.js":  "console.log('source');\n\nexport function answer() { return 42; }\n",
		"src/between.js": "console.log('between');\n",
		"src/target.js":  "console.log('target');\n\nexport const T = 1;\n",
		"consumer.js":    "import { answer } from './src/source.js';\nimport './src/between.js';\nimport './src/target.js';\nconsole.log(answer());\n",
	})
	before := runNode(t, node, dir, "consumer.js")
	require.Equal(t, []string{"source\nbetween\ntarget\n42"}, before)

	moveJSTS(t, srv, map[string]any{"id": "src/source.js::answer", "target_file": "src/target.js"})

	assert.Equal(t, before, runNode(t, node, dir, "consumer.js"))
	assert.Equal(t, "import './src/source.js';\nimport './src/between.js';\nimport './src/target.js';\nimport { answer } from './src/target.js';\nconsole.log(answer());\n", readRel(t, dir, "consumer.js"))
	assertMatchesFreshIndex(t, srv, dir)
}

func TestMoveSymbolJSTS_KeepsTargetsFirstLoadWhenSplittingAnImport(t *testing.T) {
	node, err := exec.LookPath("node")
	if err != nil {
		t.Skip("node is not installed")
	}
	srv, dir := setupMoveInlineRepo(t, map[string]string{
		"package.json":   "{ \"type\": \"module\" }\n",
		"src/source.js":  "console.log('source');\n\nexport function answer() { return 42; }\nexport const retained = 1;\n",
		"src/between.js": "console.log('between');\n",
		"src/target.js":  "console.log('target');\n\nexport const T = 1;\n",
		"consumer.js":    "import { answer, retained } from './src/source.js';\nimport './src/between.js';\nimport './src/target.js';\nconsole.log(answer() + retained);\n",
	})
	before := runNode(t, node, dir, "consumer.js")
	require.Equal(t, []string{"source\nbetween\ntarget\n43"}, before)

	moveJSTS(t, srv, map[string]any{"id": "src/source.js::answer", "target_file": "src/target.js"})

	assert.Equal(t, before, runNode(t, node, dir, "consumer.js"))
	assert.Equal(t, "import { retained } from './src/source.js';\nimport './src/between.js';\nimport './src/target.js';\nimport { answer } from './src/target.js';\nconsole.log(answer() + retained);\n", readRel(t, dir, "consumer.js"))
}

func TestMoveSymbolJSTS_MovesIntoATargetThatDoesNotExistYet(t *testing.T) {
	node, err := exec.LookPath("node")
	if err != nil {
		t.Skip("node is not installed")
	}
	srv, dir := setupMoveInlineRepo(t, map[string]string{
		"package.json":      "{ \"type\": \"module\" }\n",
		"src/whitespace.js": "console.log('whitespace');\n\nexport const nl = 10;\n",
		"src/util.js":       "import { nl } from './whitespace.js';\n\nconsole.log('util');\n\nexport function codePointToString(c) { return String.fromCharCode(c); }\nexport const lineBreak = () => codePointToString(nl);\n",
		"src/regexp.js":     "import { codePointToString } from './util.js';\nimport './whitespace.js';\n\nconsole.log('regexp');\n\nexport const s = () => codePointToString(65);\n",
		"main.js":           "import { s } from './src/regexp.js';\nimport { lineBreak } from './src/util.js';\n\nconsole.log(s(), lineBreak().length);\n",
	})
	before := runNode(t, node, dir, "main.js")
	require.Equal(t, []string{"whitespace\nutil\nregexp\nA 1"}, before)

	moveJSTS(t, srv, map[string]any{"id": "src/util.js::codePointToString", "target_file": "src/code-point.js"})

	assert.Equal(t, before, runNode(t, node, dir, "main.js"))
	assert.Equal(t, "import './util.js';\nimport { codePointToString } from './code-point.js';\nimport './whitespace.js';\n\nconsole.log('regexp');\n\nexport const s = () => codePointToString(65);\n", readRel(t, dir, "src/regexp.js"))
	assertMatchesFreshIndex(t, srv, dir)
}

func TestMoveSymbolJSTS_DoesNotMergeIntoABareImport(t *testing.T) {
	srv, dir := setupMoveInlineRepo(t, map[string]string{
		"src/util.ts": "export function helper(): number { return 1; }\n",
		"src/a.ts":    "import { helper } from './util';\n\nexport function Foo(): number { return helper(); }\nexport const A = 1;\n",
		"src/b.ts":    "import './util';\n\nexport const B = 2;\n",
	})

	moveJSTS(t, srv, map[string]any{"id": "src/a.ts::Foo", "target_file": "src/b.ts"})

	assert.Equal(t, "import './util';\nimport { helper } from './util';\n\nexport const B = 2;\n\nexport function Foo(): number { return helper(); }\n", readRel(t, dir, "src/b.ts"))
	assertMatchesFreshIndex(t, srv, dir)
}

func TestMoveSymbolJSTS_KeepsSourceFirstWhenTheTargetLoadsModules(t *testing.T) {
	srv, dir := setupMoveInlineRepo(t, map[string]string{
		"src/x.js": "export const x = 1;\n",
		"src/a.js": "import { x } from './x.js';\n\nexport function Foo() { return 1; }\nexport const Bar = x;\n",
		"src/b.js": "import { x } from './x.js';\n\nexport const B = x;\n",
		"src/c.js": "import { Foo } from './a.js';\nimport { Bar } from './a.js';\n\nexport const c = Foo() + Bar;\n",
	})

	moveJSTS(t, srv, map[string]any{"id": "src/a.js::Foo", "target_file": "src/b.js"})

	assert.Equal(t, "import './a.js';\nimport { Foo } from './b.js';\nimport { Bar } from './a.js';\n\nexport const c = Foo() + Bar;\n", readRel(t, dir, "src/c.js"))
}

func TestMoveSymbolJSTS_AddsNoSourceImportWhenNotNeeded(t *testing.T) {
	for _, tc := range []struct {
		name  string
		files map[string]string
		id    string
		want  string
	}{
		{
			name: "an earlier import already loads the source first",
			files: map[string]string{
				"src/a.ts": "export const Foo = 1;\nexport const Bar = 2;\n",
				"src/x.ts": "export const x = 1;\n",
				"src/c.ts": "import { Bar } from './a';\nimport { x } from './x';\nimport { Foo } from './a';\n\nexport const c = Foo + Bar + x;\n",
			},
			id:   "src/a.ts::Foo",
			want: "import { Bar } from './a';\nimport { x } from './x';\nimport { Foo } from './b';\n\nexport const c = Foo + Bar + x;\n",
		},
		{
			name: "a type-only import in between loads nothing",
			files: map[string]string{
				"src/a.ts": "export const Foo = 1;\nexport const Bar = 2;\n",
				"src/t.ts": "export interface T { n: number }\n",
				"src/c.ts": "import { Foo } from './a';\nimport type { T } from './t';\nimport { Bar } from './a';\n\nexport const c: T = { n: Foo + Bar };\n",
			},
			id:   "src/a.ts::Foo",
			want: "import { Foo } from './b';\nimport type { T } from './t';\nimport { Bar } from './a';\n\nexport const c: T = { n: Foo + Bar };\n",
		},
		{
			name: "another import still loads the source",
			files: map[string]string{
				"src/a.ts": "export const Foo = 1;\nexport const Bar = 2;\n",
				"src/c.ts": "import { Foo } from './a';\nimport { Bar } from './a';\n\nexport const c = Foo + Bar;\n",
			},
			id:   "src/a.ts::Foo",
			want: "import { Foo } from './b';\nimport { Bar } from './a';\n\nexport const c = Foo + Bar;\n",
		},
		{
			name: "a type alias or interface is erased",
			files: map[string]string{
				"src/a.ts": "export interface Shape { n: number }\nexport const A = 1;\n",
				"src/c.ts": "import { Shape } from './a';\n\nexport const s: Shape = { n: 1 };\n",
			},
			id:   "src/a.ts::Shape",
			want: "import { Shape } from './b';\n\nexport const s: Shape = { n: 1 };\n",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			tc.files["src/b.ts"] = "export const B = 1;\n"
			srv, dir := setupMoveInlineRepo(t, tc.files)

			moveJSTS(t, srv, map[string]any{"id": tc.id, "target_file": "src/b.ts"})

			assert.Equal(t, tc.want, readRel(t, dir, "src/c.ts"))
		})
	}
}

func TestMoveSymbolJSTS_RefusesNewLoadOfATargetThatRunsCode(t *testing.T) {
	node, err := exec.LookPath("node")
	if err != nil {
		t.Skip("node is not installed")
	}
	files := map[string]string{
		"package.json": "{ \"type\": \"module\" }\n",
		"src/log.js":   "export const log = [];\n",
		"src/a.js":     "import { log } from './log.js';\n\nexport function answer() { return 42; }\nexport const other = log;\n",
		"src/b.js":     "import { log } from './log.js';\n\nlog.push('b');\n\nexport const B = 1;\n",
		"src/c.js":     "import { answer } from './a.js';\nimport { log } from './log.js';\n\nexport const run = () => [answer(), ...log].join(',');\n",
		"direct.js":    "import { run } from './src/c.js';\n\nconsole.log(run());\n",
	}
	srv, dir := setupMoveInlineRepo(t, copyFiles(files))
	before := runNode(t, node, dir, "direct.js")
	require.Equal(t, []string{"42"}, before)

	msg := refuseJSTS(t, srv, dir, files, map[string]any{"id": "src/a.js::answer", "target_file": "src/b.js"})
	assert.Contains(t, msg, "src/c.js would start loading src/b.js, which runs code when it loads (line 3)")
	assert.Equal(t, before, runNode(t, node, dir, "direct.js"))
}

func TestMoveSymbolJSTS_AllowsTargetThatLoadsWhatTheSourceLoads(t *testing.T) {
	srv, dir := setupMoveInlineRepo(t, map[string]string{
		"src/x.ts": "export const x = 1;\n",
		"src/a.ts": "import { x } from './x';\n\nexport const Foo = 1;\nexport const A = x;\n",
		"src/b.ts": "import { x } from './x';\n\nexport const B = x;\n",
		"src/c.ts": "import { Foo } from './a';\n\nexport const c = Foo;\n",
	})

	moveJSTS(t, srv, map[string]any{"id": "src/a.ts::Foo", "target_file": "src/b.ts"})

	assert.Equal(t, "import './a';\nimport { Foo } from './b';\n\nexport const c = Foo;\n", readRel(t, dir, "src/c.ts"))
	assertMatchesFreshIndex(t, srv, dir)
}

func TestMoveSymbolJSTS_AllowsTargetTheImporterAlreadyLoads(t *testing.T) {
	srv, dir := setupMoveInlineRepo(t, map[string]string{
		"src/a.ts": "export const Foo = 1;\nexport const A = 1;\n",
		"src/b.ts": "console.log('b');\n\nexport const B = 2;\n",
		"src/c.ts": "import './b';\nimport { Foo } from './a';\n\nexport const c = Foo;\n",
	})

	moveJSTS(t, srv, map[string]any{"id": "src/a.ts::Foo", "target_file": "src/b.ts"})

	assert.Equal(t, "import './b';\nimport './a';\nimport { Foo } from './b';\n\nexport const c = Foo;\n", readRel(t, dir, "src/c.ts"))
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
			name: "target uses the name and the name uses the target",
			files: map[string]string{
				"src/a.ts": "import { B } from './b';\n\nexport const Foo = () => B + 1;\nexport const A = 1;\n",
				"src/b.ts": "import { Foo } from './a';\n\nexport const C = Foo;\nexport const B = 2;\n",
			},
			args:   map[string]any{"id": "src/a.ts::Foo", "target_file": "src/b.ts"},
			reason: "reorder src/b.ts first",
		},
		{
			name: "new import cycle",
			files: map[string]string{
				"src/a.ts": "export const Foo = 1;\nexport const Z = 3;\nexport const A = Foo + 1;\n",
				"src/b.ts": "import { Z } from './a';\n\nexport const B = Z;\n",
			},
			args:   map[string]any{"id": "src/a.ts::Foo", "target_file": "src/b.ts"},
			reason: "still uses Foo",
		},
		{
			name: "value import used only as a type",
			files: map[string]string{
				"src/a.ts": "export class Foo {}\nexport const A = 1;\n",
				"src/b.ts": "export const B = 1;\n",
				"src/c.ts": "import { Foo } from './a';\n\nexport let x: Foo | undefined;\n",
			},
			args:   map[string]any{"id": "src/a.ts::Foo", "target_file": "src/b.ts"},
			reason: "only as a type",
		},
		{
			name: "declaration runs code at load",
			files: map[string]string{
				"src/a.ts":    "import { make } from './make';\n\nexport const Foo = make();\nexport const A = 1;\n",
				"src/make.ts": "export function make() { return 1; }\n",
				"src/b.ts":    "export const B = 1;\n",
			},
			args:   map[string]any{"id": "src/a.ts::Foo", "target_file": "src/b.ts"},
			reason: "Foo runs code when src/a.ts loads (line 3)",
		},
		{
			name: "target loads a module the source does not",
			files: map[string]string{
				"src/a.ts": "export const Foo = 1;\nexport const A = 1;\n",
				"src/x.ts": "export const x = 1;\n",
				"src/b.ts": "import { x } from './x';\n\nexport const B = x;\n",
				"src/c.ts": "import { Foo } from './a';\n\nexport const c = Foo;\n",
			},
			args:   map[string]any{"id": "src/a.ts::Foo", "target_file": "src/b.ts"},
			reason: "src/c.ts would start loading src/b.ts, which loads \"./x\"",
		},
		{
			name: "source starts loading a target that runs code",
			files: map[string]string{
				"src/a.ts": "export const Foo = () => 1;\nexport const A = () => Foo();\n",
				"src/b.ts": "console.log('b');\n\nexport const B = 1;\n",
			},
			args:   map[string]any{"id": "src/a.ts::Foo", "target_file": "src/b.ts"},
			reason: "src/a.ts would start loading src/b.ts, which runs code when it loads (line 1)",
		},
		{
			name: "import kept or dropped by compiler settings",
			files: map[string]string{
				"src/a.ts":     "import { Props } from './props';\n\nexport interface Foo { p: Props }\nexport const A = 1;\n",
				"src/props.ts": "export interface Props { n: number }\n",
				"src/b.ts":     "export const B = 1;\n",
			},
			args:   map[string]any{"id": "src/a.ts::Foo", "target_file": "src/b.ts"},
			reason: "src/a.ts imports \"./props\" only for Foo, and whether TypeScript keeps that import at runtime depends on compiler settings",
		},
		{
			name: "existing target would start loading a module that runs code",
			files: map[string]string{
				"src/a.js":      "import { register } from './plugin.js';\n\nexport function Foo() { return register(); }\nexport const A = 1;\n",
				"src/plugin.js": "console.log('plugin');\n\nexport function register() { return 1; }\n",
				"src/b.js":      "export const B = 1;\n",
			},
			args:   map[string]any{"id": "src/a.js::Foo", "target_file": "src/b.js"},
			reason: "would make src/b.js load \"./plugin.js\", which runs code when it loads",
		},
		{
			name: "existing target would start loading a package",
			files: map[string]string{
				"src/a.ts": "import React from 'react';\n\nexport function Foo() { return React.createElement('div'); }\nexport const A = 1;\n",
				"src/b.ts": "export const B = 1;\n",
			},
			args:   map[string]any{"id": "src/a.ts::Foo", "target_file": "src/b.ts"},
			reason: "would make src/b.ts load \"react\", which runs code when it loads or which move_symbol cannot check",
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
				"src/a.ts": "export const base = 1;\nexport const Foo = () => base + 1;\nexport const twice = () => Foo() * 2;\n",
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
