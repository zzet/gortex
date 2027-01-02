//go:build !gortex_mcp_sharded || gortex_mcp_shard2

package mcp

import (
	"encoding/json"
	"os"
	"path/filepath"
	"testing"

	"github.com/mark3labs/mcp-go/mcp"
	"github.com/stretchr/testify/require"
)

type indexDetection struct {
	Baseline     string   `json:"baseline"`
	Note         string   `json:"note"`
	Summary      string   `json:"summary"`
	ErrorCode    string   `json:"error_code"`
	TargetFile   string   `json:"target_file"`
	Risk         string   `json:"risk"`
	Complete     bool     `json:"complete"`
	ChangedFiles []string `json:"changed_files"`
	SeedIDs      []string `json:"impact_seed_ids"`
	FileChanges  []struct {
		Path      string `json:"path"`
		Kind      string `json:"change_kind"`
		Untracked bool   `json:"untracked"`
	} `json:"file_changes"`
	ChangedSymbols []struct {
		ID        string `json:"id"`
		Untracked bool   `json:"untracked"`
	} `json:"changed_symbols"`
	Counts map[string]int `json:"counts"`
}

func (d indexDetection) symbols() []string {
	ids := []string{}
	for _, symbol := range d.ChangedSymbols {
		ids = append(ids, symbol.ID)
	}
	return ids
}

func detectOnFolder(t *testing.T, srv *Server, args map[string]any) indexDetection {
	t.Helper()
	var req mcp.CallToolRequest
	req.Params.Name = "detect_changes"
	req.Params.Arguments = map[string]any{"format": "json"}
	for key, value := range args {
		req.Params.Arguments.(map[string]any)[key] = value
	}
	result, err := srv.handleDetectChanges(t.Context(), req)
	require.NoError(t, err)
	body, ok := singleTextContent(result)
	require.True(t, ok, "%+v", result.Content)
	var out indexDetection
	require.NoError(t, json.Unmarshal([]byte(body), &out), body)
	return out
}

// A tracked folder without git is compared with the last published index.
func TestDetectChangesOnAPlainFolderComparesWithTheIndex(t *testing.T) {
	srv, root := setupTestServer(t)
	write := func(name, text string) {
		t.Helper()
		require.NoError(t, os.WriteFile(filepath.Join(root, name), []byte(text), 0o644))
	}

	clean := detectOnFolder(t, srv, nil)
	require.Empty(t, clean.ErrorCode)
	require.Equal(t, "index", clean.Baseline)
	require.Empty(t, clean.ChangedFiles)
	require.Equal(t, "no changes detected", clean.Summary)

	edited := "package main\n\ntype Config struct {\n\tPort int\n}\n\nfunc main() {\n\thelper()\n}\n\nfunc helper() { println(1) }\n"
	write("main.go", edited)
	write("extra.go", "package main\n\nfunc extra() {}\n")

	changed := detectOnFolder(t, srv, nil)
	require.Equal(t, "index", changed.Baseline)
	require.Contains(t, changed.Note, "no line ranges")
	require.Equal(t, []string{"extra.go", "main.go"}, changed.ChangedFiles)
	require.Len(t, changed.FileChanges, 2)
	require.Equal(t, "added", changed.FileChanges[0].Kind)
	require.True(t, changed.FileChanges[0].Untracked)
	require.Equal(t, "modified", changed.FileChanges[1].Kind)
	require.Zero(t, changed.Counts["hunks"])
	// The index can't say which lines changed, so the whole file counts.
	require.Subset(t, changed.symbols(), []string{"main.go::Config", "main.go::helper", "main.go::main"})
	require.Contains(t, changed.SeedIDs, "main.go::helper")
	require.NotContains(t, changed.SeedIDs, "extra.go::extra")
	require.True(t, changed.Complete)

	one := detectOnFolder(t, srv, map[string]any{"path": "extra.go", "scope": "all"})
	require.Equal(t, "extra.go", one.TargetFile)
	require.Equal(t, []string{"extra.go"}, one.ChangedFiles)

	// Git alone knows a staging area or a base commit.
	for _, args := range []map[string]any{{"scope": "staged"}, {"scope": "compare"}, {"base_ref": "main"}} {
		require.Equal(t, string(ErrCodeNotGitRepository), detectOnFolder(t, srv, args).ErrorCode, "%v", args)
	}

	for _, name := range []string{"main.go", "extra.go"} {
		require.NoError(t, srv.indexer.IndexFile(filepath.Join(root, name)))
	}
	indexed := detectOnFolder(t, srv, nil)
	require.Empty(t, indexed.ChangedFiles)
	require.Equal(t, "index", indexed.Baseline)

	require.NoError(t, os.Remove(filepath.Join(root, "main.go")))
	deleted := detectOnFolder(t, srv, nil)
	require.Equal(t, []string{"main.go"}, deleted.ChangedFiles)
	require.Equal(t, "deleted", deleted.FileChanges[0].Kind)
	require.Contains(t, deleted.symbols(), "main.go::helper")
}
