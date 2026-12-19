package mcp

import "github.com/zzet/gortex/internal/semantic/lsp"

func fullFileSimulationEdit(path, content string) lsp.WorkspaceEdit {
	return lsp.WorkspaceEdit{Changes: map[string][]lsp.TextEdit{
		path: {{
			Range: lsp.Range{
				Start: lsp.Position{},
				End:   lsp.Position{Line: 100_000},
			},
			NewText: content,
		}},
	}}
}
