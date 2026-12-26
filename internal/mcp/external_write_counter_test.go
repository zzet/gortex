//go:build !gortex_mcp_sharded || gortex_mcp_shard2

package mcp

import (
	"os"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

// A tool read is what notices a write from outside the tools, so it is what
// index_health's external_writes has to follow.
func TestToolReadCountsExternalWrite(t *testing.T) {
	add := func(t *testing.T, path, text string) {
		t.Helper()
		raw, err := os.ReadFile(path)
		require.NoError(t, err)
		require.NoError(t, os.WriteFile(path, append(raw, []byte(text)...), 0o600))
	}
	for _, tc := range []struct {
		name   string
		change func(t *testing.T, path string)
		counts bool
	}{
		{name: "unchanged", change: func(*testing.T, string) {}},
		{name: "same bytes after a watcher event", change: func(_ *testing.T, path string) {
			pendingFileProjections.markSuspect(path)
		}},
		{name: "same bytes with a new mtime", change: func(t *testing.T, path string) {
			later := time.Now().Add(time.Hour)
			require.NoError(t, os.Chtimes(path, later, later))
		}},
		{name: "other bytes", counts: true, change: func(t *testing.T, path string) {
			add(t, path, "\nfunc EventB() {}\n")
		}},
		{name: "other bytes after a watcher event", counts: true, change: func(t *testing.T, path string) {
			add(t, path, "\nfunc EventB() {}\n")
			pendingFileProjections.markSuspect(path)
		}},
		{name: "deleted", counts: true, change: func(t *testing.T, path string) {
			require.NoError(t, os.Remove(path))
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s, path, _, _ := eventProjectionFixture(t)
			require.EqualValues(t, 0, pendingProjectionHealth(pendingFileProjections)["external_writes"])
			tc.change(t, path)
			for range 3 {
				_, err := s.projectCurrentTrackedFile(t.Context(), t.Context(), path, "main.go", "main.go")
				require.NoError(t, err)
			}
			want := 0
			if tc.counts {
				want = 1
			}
			require.EqualValues(t, want, pendingProjectionHealth(pendingFileProjections)["external_writes"])
		})
	}
}

func TestToolReadCountsRecreatedFileAsExternalWrite(t *testing.T) {
	s, path, _, _ := eventProjectionFixture(t)
	raw, err := os.ReadFile(path)
	require.NoError(t, err)
	require.NoError(t, os.Remove(path))
	gone, err := s.projectCurrentTrackedFile(t.Context(), t.Context(), path, "main.go", "main.go")
	require.NoError(t, err)
	require.True(t, gone.tombstone)
	require.EqualValues(t, 1, pendingFileProjections.externalWrites.Load())

	require.NoError(t, os.WriteFile(path, raw, 0o600))
	_, err = s.projectCurrentTrackedFile(t.Context(), t.Context(), path, "main.go", "main.go")
	require.NoError(t, err)
	require.EqualValues(t, 2, pendingFileProjections.externalWrites.Load())
}

// Reads that keep failing leave the old projection in place and find the same
// external write again each time.
func TestRepeatedFailedReadsCountOneExternalWrite(t *testing.T) {
	s, path, _, old := eventProjectionFixture(t)
	require.NoError(t, os.WriteFile(path, []byte("package main\n\nfunc EventB() {}\n"), 0o600))
	for range 3 {
		pendingFileProjections.noteExternalWrite(old)
	}
	require.Same(t, old, liveEntry(pendingFileProjections, path))
	require.EqualValues(t, 1, pendingFileProjections.externalWrites.Load())

	next, err := s.projectCurrentTrackedFile(t.Context(), t.Context(), path, "main.go", "main.go")
	require.NoError(t, err)
	require.NotSame(t, old, next)
	pendingFileProjections.noteExternalWrite(old)
	require.EqualValues(t, 1, pendingFileProjections.externalWrites.Load(), "a replaced projection counts nothing")
}

// A tool holds the path from its disk write until its projection is live. A
// read in between must not take the tool's own bytes for an external write.
func TestToolWriteInProgressIsNoExternalWrite(t *testing.T) {
	s, path, _, _ := eventProjectionFixture(t)
	_, release, err := acquireMutationPath(t.Context(), path)
	require.NoError(t, err)
	require.NoError(t, os.WriteFile(path, []byte("package main\n\nfunc EventB() {}\n"), 0o600))
	_, err = s.projectCurrentTrackedFile(t.Context(), t.Context(), path, "main.go", "main.go")
	release()
	require.NoError(t, err)
	require.Zero(t, pendingFileProjections.externalWrites.Load())
}
