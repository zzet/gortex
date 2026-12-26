//go:build !gortex_mcp_sharded || gortex_mcp_shard2

package mcp

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestReadLinesOfAFileWithALongLine(t *testing.T) {
	srv, _, repoRoot := newSingleRepoServer(t)
	root, err := filepath.EvalSymlinks(repoRoot)
	require.NoError(t, err)
	long := `var data = "` + strings.Repeat("x", 200_000) + `"`
	lines := []string{"package main", "func before() {}", long, "func after() {}"}
	content := strings.Join(lines, "\n") + "\n"
	path := filepath.Join(root, "long.go")
	require.NoError(t, os.WriteFile(path, []byte(content), 0o600))

	ctx := WithSessionCWD(context.Background(), root)
	for i, want := range lines {
		got, from, total, err := srv.readLinesForCtx(ctx, path, i+1, i+1, 0)
		require.NoError(t, err)
		require.True(t, want == got, "line %d has %d bytes, want %d", i+1, len(got), len(want))
		require.Equal(t, i+1, from)
		require.Equal(t, len(content), total)
		got = srv.readSingleLineAt(ctx, path, i+1)
		require.True(t, want == got, "single line %d has %d bytes, want %d", i+1, len(got), len(want))
	}
}
