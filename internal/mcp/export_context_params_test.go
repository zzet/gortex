//go:build !gortex_mcp_sharded || gortex_mcp_shard1

package mcp

import (
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
)

// export_context renders Markdown by default, so the forwarded smart_context
// options whose effect is a result field must say those fields need
// format: json. smart_context returns them on every call and carries no note.
func TestExportContextPackParamsNoteFormatJSON(t *testing.T) {
	t.Setenv("GORTEX_LAZY_TOOLS", "0")
	srv := newFullTestServer(t)
	tools := srv.mcpServer.ListTools()

	description := func(tool, key string) string {
		st, ok := tools[tool]
		require.True(t, ok, "%s is registered", tool)
		prop, ok := st.Tool.InputSchema.Properties[key].(map[string]any)
		require.True(t, ok, "%s declares %s", tool, key)
		text, _ := prop["description"].(string)
		return text
	}

	for _, key := range []string{"estimate", "if_none_match", "delta_from"} {
		require.True(t, strings.HasSuffix(description("export_context", key), exportContextResultNote),
			"export_context %s must say its result fields need format: json", key)
		require.NotContains(t, description("smart_context", key), "format: json",
			"smart_context %s returns its result fields on every call", key)
	}
}
