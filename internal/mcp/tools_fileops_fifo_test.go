//go:build !windows

package mcp

import (
	"context"
	"fmt"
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
	for label, fn := range map[string]func() string{
		"write_file": func() string {
			text, _ := singleTextContent(callFileTool(t, ctx, "write_file", srv.handleWriteFile, map[string]any{"path": fifo, "content": "package x\n"}))
			return text
		},
		"edit_file": func() string {
			text, _ := singleTextContent(callFileTool(t, ctx, "edit_file", srv.handleEditFile, map[string]any{"path": fifo, "old_string": "a", "new_string": "b"}))
			return text
		},
		"language probe": func() string { return srv.detectLanguageForPath(ctx, fifo, "pipe.go") },
		"graph-path read": func() string {
			_, err := srv.readFileWithinRepo(ctx, fifo)
			return fmt.Sprint(err)
		},
		"utf16 probe":      func() string { return fmt.Sprint(fileLooksUTF16(fifo)) },
		"overlay sha":      func() string { return fmt.Sprint(overlaySHAMatches(fifo, "abc")) },
		"single-line read": func() string { return srv.readSingleLineAt(ctx, fifo, 1) },
	} {
		done := make(chan string, 1)
		go func() { done <- fn() }()
		select {
		case text := <-done:
			if label == "write_file" || label == "edit_file" {
				require.Contains(t, text, "not a regular file", label)
			}
		case <-time.After(5 * time.Second):
			t.Fatalf("%s blocked on a FIFO", label)
		}
	}
}
