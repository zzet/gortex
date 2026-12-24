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

// A decorator is outside the method's own lines, so taking only the method
// leaves the decorator with nothing to decorate.
func TestSafeDelete_RefusesNewSyntaxErrors(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "mod.py")
	src := "class Tool:\n    @staticmethod\n    def only():\n        return 1\n"
	require.NoError(t, os.WriteFile(path, []byte(src), 0o644))
	srv := indexFixture(t, dir)
	args := map[string]any{"id": "mod.py::Tool.only", "force": true}

	preview := readCascadeJSON(t, callSafeDeleteCascade(t, srv, args))
	assert.Contains(t, preview["commit_error"], "parse gate")

	args["dry_run"] = false
	res := callSafeDeleteCascade(t, srv, args)
	require.True(t, res.IsError)
	assert.Contains(t, res.Content[0].(mcplib.TextContent).Text, "parse gate")
	assert.Equal(t, src, readSource(t, path))
}
