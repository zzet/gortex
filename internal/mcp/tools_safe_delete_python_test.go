//go:build !gortex_mcp_sharded || gortex_mcp_shard1

package mcp

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	mcplib "github.com/mark3labs/mcp-go/mcp"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestSafeDelete_EmptiedPythonBlock(t *testing.T) {
	const rest = "\n\nprint(\"ready\")\n"
	for _, tt := range []struct {
		name, src, id, want string
		cascade             string
		inserted            string
	}{
		{
			name:     "only method",
			src:      "class Alone:\n    def only(self):\n        return 1\n" + rest,
			id:       "Alone.only",
			want:     "class Alone:\n    pass\n" + rest,
			inserted: "    pass",
		},
		{
			name:     "comment above the method",
			src:      "class Alone:\n    # Says one.\n    # Always.\n    def only(self):\n        return 1\n" + rest,
			id:       "Alone.only",
			want:     "class Alone:\n    pass\n" + rest,
			inserted: "    pass",
		},
		{
			name:     "comment stays behind",
			src:      "class Alone:\n    # Kept.\n\n    def only(self):\n        return 1\n" + rest,
			id:       "Alone.only",
			want:     "class Alone:\n    # Kept.\n\n    pass\n" + rest,
			inserted: "    pass",
		},
		{
			name:     "nested class, tabs and CRLF",
			src:      "class Outer:\r\n\tclass Inner:\r\n\t\tdef only(self):\r\n\t\t\treturn 1\r\n",
			id:       "Inner.only",
			want:     "class Outer:\r\n\tclass Inner:\r\n\t\tpass\r\n",
			inserted: "\t\tpass",
		},
		{
			name:     "cascade takes every method",
			src:      "class Chain:\n    def first(self):\n        return self.second()\n\n    def second(self):\n        return self.third()\n\n    def third(self):\n        return 3\n" + rest,
			id:       "Chain.first",
			cascade:  "apply",
			want:     "class Chain:\n    pass\n" + rest,
			inserted: "    pass",
		},
		{
			name:     "if body",
			src:      "DEBUG = True\nif DEBUG:\n    def only():\n        return 1\n" + rest,
			id:       "only",
			want:     "DEBUG = True\nif DEBUG:\n    pass\n" + rest,
			inserted: "    pass",
		},
		{
			name:     "function body",
			src:      "def outer():\n    def only():\n        return 1\n" + rest,
			id:       "only",
			want:     "def outer():\n    pass\n" + rest,
			inserted: "    pass",
		},
		{
			name:     "file with an older syntax error",
			src:      "class Alone:\n    def only(self):\n        return 1\n\n\nbroken = (1,\n",
			id:       "Alone.only",
			want:     "class Alone:\n    pass\n\n\nbroken = (1,\n",
			inserted: "    pass",
		},
		{
			name: "another method stays",
			src:  "class Pair:\n    def one(self):\n        return 1\n\n    def two(self):\n        return 2\n",
			id:   "Pair.one",
			want: "class Pair:\n    def two(self):\n        return 2\n",
		},
		{
			name: "docstring stays",
			src:  "class Doc:\n    \"\"\"Has a body.\"\"\"\n\n    def only(self):\n        return 1\n" + rest,
			id:   "Doc.only",
			want: "class Doc:\n    \"\"\"Has a body.\"\"\"\n" + rest,
		},
	} {
		t.Run(tt.name, func(t *testing.T) {
			dir := t.TempDir()
			path := filepath.Join(dir, "mod.py")
			require.NoError(t, os.WriteFile(path, []byte(tt.src), 0o644))
			srv := indexFixture(t, dir)
			args := map[string]any{"id": "mod.py::" + tt.id, "force": true}
			if tt.cascade != "" {
				args["cascade"] = tt.cascade
			}

			check := func(resp map[string]any) {
				t.Helper()
				if tt.inserted == "" {
					assert.NotContains(t, resp, "inserted")
					return
				}
				rows, _ := resp["inserted"].([]any)
				require.Len(t, rows, 1, "%v", resp)
				row := rows[0].(map[string]any)
				assert.Equal(t, "mod.py", row["file"])
				assert.Equal(t, tt.inserted, row["text"])
				assert.Equal(t, resp["start_line"], row["line"])
			}

			preview := readCascadeJSON(t, callSafeDeleteCascade(t, srv, args))
			assert.Equal(t, "preview", preview["status"])
			check(preview)
			assert.Equal(t, tt.src, readSource(t, path), "a dry run must not write")

			args["dry_run"] = false
			done := readCascadeJSON(t, callSafeDeleteCascade(t, srv, args))
			assert.Equal(t, "deleted", done["status"])
			check(done)
			assert.Equal(t, preview["preview"], done["preview"])
			assert.Equal(t, strings.TrimRight(tt.want, "\r\n"), strings.TrimRight(readSource(t, path), "\r\n"))
		})
	}
}

// refuseSafeDelete checks that a delete is refused for the given reason, in the
// dry run and for real, and that no file changes.
func refuseSafeDelete(t *testing.T, files map[string]string, args map[string]any, reason string) {
	t.Helper()
	dir := t.TempDir()
	for name, src := range files {
		require.NoError(t, os.WriteFile(filepath.Join(dir, name), []byte(src), 0o644))
	}
	srv := indexFixture(t, dir)

	preview := readCascadeJSON(t, callSafeDeleteCascade(t, srv, args))
	assert.Equal(t, "preview", preview["status"])
	assert.Contains(t, preview["commit_error"], reason, "%v", preview)

	args["dry_run"] = false
	res := callSafeDeleteCascade(t, srv, args)
	require.True(t, res.IsError)
	assert.Contains(t, res.Content[0].(mcplib.TextContent).Text, reason)
	for name, src := range files {
		assert.Equal(t, src, readSource(t, filepath.Join(dir, name)), name)
	}
}

// A decorator is outside the lines of its definition, so it would stay behind
// and apply to whatever follows.
func TestSafeDelete_RefusesToLeaveDecorator(t *testing.T) {
	for _, tt := range []struct{ name, src, id, line string }{
		{
			name: "only method",
			src:  "class Tool:\n    @staticmethod\n    def only():\n        return 1\n",
			id:   "Tool.only", line: "line 2",
		},
		{
			name: "another method follows",
			src:  "class Tool:\n    @staticmethod\n    def a():\n        return 1\n\n    def b(self):\n        return 2\n",
			id:   "Tool.a", line: "line 2",
		},
		{
			name: "module level",
			src:  "import functools\n\n\n@functools.cache\ndef a():\n    return 1\n\n\ndef b():\n    return 2\n",
			id:   "a", line: "line 4",
		},
	} {
		t.Run(tt.name, func(t *testing.T) {
			refuseSafeDelete(t, map[string]string{"mod.py": tt.src},
				map[string]any{"id": "mod.py::" + tt.id, "force": true}, "has a decorator on "+tt.line)
		})
	}
}

// The target's file comes first and could be written on its own. The refusal
// in the second file has to keep it as it was.
func TestSafeDelete_RefusalInSecondFileWritesNothing(t *testing.T) {
	refuseSafeDelete(t, map[string]string{
		"top.py": "import low\n\n\ndef top():\n    return low.helper()\n",
		"low.py": "import functools\n\n\n@functools.cache\ndef helper():\n    return 1\n",
	}, map[string]any{"id": "top.py::top", "cascade": "apply"}, "low.py::helper has a decorator")
}

// The parse gate is not only for Python: an `export default` on its own line
// is outside the function's lines, and alone it is a syntax error.
func TestSafeDelete_ParseGateCoversOtherLanguages(t *testing.T) {
	refuseSafeDelete(t, map[string]string{
		"mod.js": "export default\nfunction only() {\n  return 1;\n}\n",
	}, map[string]any{"id": "mod.js::only", "force": true}, "parse gate")
}
