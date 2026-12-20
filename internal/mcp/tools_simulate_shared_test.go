package mcp

import (
	"encoding/json"
	"os"
)

// buildSingleFileEdit constructs a WorkspaceEdit that replaces the
// full body of `path` with `newContent`. The range spans (0,0) ..
// (very-far-end), which lspPositionToByteOffset clamps to len(content).
// Used by every test below so the WorkspaceEdit JSON is constructed
// in one place.
func buildSingleFileEdit(path, newContent string) string {
	edit := map[string]any{
		"documentChanges": []any{
			map[string]any{
				"textDocument": map[string]any{"uri": path, "version": 0},
				"edits": []any{
					map[string]any{
						"range": map[string]any{
							"start": map[string]any{"line": 0, "character": 0},
							"end":   map[string]any{"line": 100000, "character": 0},
						},
						"newText": newContent,
					},
				},
			},
		},
	}
	b, _ := json.Marshal(edit)
	return string(b)
}

// writeSeedFile is a thin os.WriteFile wrapper kept local to this
// test file so the test imports don't grow.
func writeSeedFile(path, content string) error {
	return os.WriteFile(path, []byte(content), 0o644)
}
