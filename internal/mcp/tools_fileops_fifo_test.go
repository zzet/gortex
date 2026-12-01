//go:build !windows

package mcp

import (
	"context"
	"path/filepath"
	"syscall"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

// TestReadFileRefusesSpecialFiles: a FIFO (or any non-regular file) inside a
// repository is refused at once with a clear error instead of blocking the
// request until its deadline.
func TestReadFileRefusesSpecialFiles(t *testing.T) {
	srv, _, repoRoot := newSingleRepoServer(t)
	realRoot, err := filepath.EvalSymlinks(repoRoot)
	require.NoError(t, err)
	fifo := filepath.Join(realRoot, "pipe.go")
	require.NoError(t, syscall.Mkfifo(fifo, 0o600))

	ctx := WithSessionCWD(context.Background(), realRoot)
	for _, path := range []string{fifo, "pipe.go"} {
		done := make(chan string, 1)
		go func() {
			res := callFileTool(t, ctx, "read_file", srv.handleReadFile, map[string]any{"path": path})
			text, _ := singleTextContent(res)
			if !res.IsError {
				text = "served: " + text
			}
			done <- text
		}()
		select {
		case text := <-done:
			require.Contains(t, text, "not a regular file", path)
		case <-time.After(5 * time.Second):
			t.Fatalf("read_file %s blocked on a FIFO", path)
		}
	}
	done := make(chan struct{})
	go func() {
		_ = srv.detectLanguageForPath(ctx, fifo, "pipe.go")
		_, _ = srv.readFileWithinRepo(ctx, fifo)
		close(done)
	}()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("a graph-path read or the language probe blocked on a FIFO")
	}
}
