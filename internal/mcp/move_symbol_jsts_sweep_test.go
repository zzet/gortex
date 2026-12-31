//go:build !gortex_mcp_sharded || gortex_mcp_shard2

package mcp

import (
	"fmt"
	"math/rand"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
)

// TestMoveSymbolJSTS_SweepKeepsEvaluationOrder moves a function between
// two ES modules for many generated importers and checks with Node that
// every entry point prints the same thing before and after, or that the
// move is refused with every file left as it was. Every module logs its
// name when it loads, so any change in which modules load, or in their
// order, shows in the output.
//
// It is slow, so it runs only when GORTEX_JSTS_MOVE_SWEEP is set; its
// value is the number of cases (default 300), and
// GORTEX_JSTS_MOVE_SWEEP_SEED picks another seed.
func TestMoveSymbolJSTS_SweepKeepsEvaluationOrder(t *testing.T) {
	n := os.Getenv("GORTEX_JSTS_MOVE_SWEEP")
	if n == "" {
		t.Skip("set GORTEX_JSTS_MOVE_SWEEP to run")
	}
	node, err := exec.LookPath("node")
	if err != nil {
		t.Skip("node is not installed")
	}
	cases, err := strconv.Atoi(n)
	if err != nil || cases <= 0 {
		cases = 300
	}
	seed := int64(1)
	if s := os.Getenv("GORTEX_JSTS_MOVE_SWEEP_SEED"); s != "" {
		seed, _ = strconv.ParseInt(s, 10, 64)
	}

	sources := []string{
		// answer uses an import the rest of the source also uses
		"import { d } from './dep.js';\nimport { d2 } from './dep2.js';\n\nconsole.log('source');\n\nexport function answer() { return d + 41; }\nexport const retained = d2 + d;\n",
		// answer is the only user of dep.js
		"import { d } from './dep.js';\nimport { d2 } from './dep2.js';\n\nconsole.log('source');\n\nexport function answer() { return d + 41; }\nexport const retained = d2;\n",
		// answer uses nothing
		"import { d2 } from './dep2.js';\n\nconsole.log('source');\n\nexport function answer() { return 42; }\nexport const retained = d2;\n",
		// the source still uses answer after the move
		"import { d } from './dep.js';\n\nconsole.log('source');\n\nexport function answer() { return d + 41; }\nexport const retained = () => answer();\n",
	}
	targets := []string{
		"", // the move creates the target
		"export const T = 1;\n",
		"console.log('target');\n\nexport const T = 1;\n",
		"import { d2 } from './dep2.js';\n\nexport const T = d2;\n",
		"import './dep.js';\n\nexport const T = 1;\n",
		"import { d } from './dep.js';\n\nexport const T = d;\n",
		"import { other } from './other.js';\n\nexport const T = other;\n",
	}
	statements := []string{
		"import { answer as a%d } from './src/source.js';",
		"import { retained as r%d } from './src/source.js';",
		"import { answer as a%d, retained as r%d } from './src/source.js';",
		"import './src/source.js';",
		"import './src/between.js';",
		"import './src/target.js';",
		"import { T as t%d } from './src/target.js';",
		"export { answer as e%d } from './src/source.js';",
		"export { retained as x%d } from './src/source.js';",
		"import * as n%d from './src/source.js';",
		"import './src/dep2.js';",
		"import './src/other.js';",
	}

	moved, refused, skipped := 0, 0, 0
	defer func() {
		t.Logf("%d moved, %d refused with files unchanged, %d skipped", moved, refused, skipped)
	}()
	rng := rand.New(rand.NewSource(seed))
	for i := 0; i < cases; i++ {
		src := sources[rng.Intn(len(sources))]
		tgt := targets[rng.Intn(len(targets))]
		var lines, calls []string
		for j, k := 0, 1+rng.Intn(4); j < k; j++ {
			st := statements[rng.Intn(len(statements))]
			id := len(lines) + 1
			st = strings.ReplaceAll(st, "%d", strconv.Itoa(id))
			if strings.Contains(st, "answer as a") {
				calls = append(calls, "a"+strconv.Itoa(id)+"()")
			}
			lines = append(lines, st)
		}
		consumer := strings.Join(lines, "\n") + "\nconsole.log('end', " + strings.Join(append(calls, "0"), " + ") + ");\n"
		files := map[string]string{
			"package.json":    "{ \"type\": \"module\" }\n",
			"src/dep.js":      "console.log('dep');\n\nexport const d = 1;\n",
			"src/dep2.js":     "console.log('dep2');\n\nexport const d2 = 2;\n",
			"src/other.js":    "console.log('other');\n\nexport const other = 3;\n",
			"src/between.js":  "console.log('between');\n",
			"src/source.js":   src,
			"consumer.js":     consumer,
			"target_first.js": "import './src/target.js';\nimport './src/source.js';\n",
			"source_first.js": "import './src/source.js';\nimport './src/target.js';\n",
		}
		entries := []string{"consumer.js", "target_first.js", "source_first.js"}
		if tgt != "" {
			files["src/target.js"] = tgt
		} else {
			// Nothing can load a target that does not exist yet.
			if strings.Contains(consumer, "target.js") {
				continue
			}
			delete(files, "target_first.js")
			delete(files, "source_first.js")
			entries = []string{"consumer.js"}
		}
		t.Run(fmt.Sprintf("case%03d", i), func(t *testing.T) {
			srv, dir := setupMoveInlineRepo(t, copyFiles(files))
			before, ok := tryNode(node, dir, entries)
			if !ok {
				skipped++
				t.Skipf("the generated importer does not run:\n%s", consumer)
			}
			result := callTool(t, srv, "move_symbol", map[string]any{"id": "src/source.js::answer", "target_file": "src/target.js"})
			if result.IsError {
				for rel, want := range files {
					got, err := os.ReadFile(filepath.Join(dir, rel))
					require.NoError(t, err)
					require.Equal(t, want, string(got), "%s changed although the move was refused", rel)
				}
				refused++
				return
			}
			after, ok := tryNode(node, dir, entries)
			require.True(t, ok, "a file no longer runs after the move:\nconsumer before:\n%s\nafter:\n%s\nsource after:\n%s\ntarget after:\n%s", consumer, readRel(t, dir, "consumer.js"), readRel(t, dir, "src/source.js"), readRel(t, dir, "src/target.js"))
			moved++
			require.Equal(t, before, after, "output changed:\nconsumer before:\n%s\nconsumer after:\n%s\nsource before:\n%s\nsource after:\n%s\ntarget before:\n%s\ntarget after:\n%s", consumer, readRel(t, dir, "consumer.js"), src, readRel(t, dir, "src/source.js"), tgt, readRel(t, dir, "src/target.js"))
		})
	}
}

func tryNode(node, dir string, entries []string) ([]string, bool) {
	var out []string
	for _, entry := range entries {
		cmd := exec.Command(node, entry)
		cmd.Dir = dir
		b, err := cmd.CombinedOutput()
		if err != nil {
			return nil, false
		}
		out = append(out, entry+": "+strings.Join(strings.Fields(string(b)), " "))
	}
	return out, true
}
