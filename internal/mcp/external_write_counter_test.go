//go:build !gortex_mcp_sharded || gortex_mcp_shard2

package mcp

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"os"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"github.com/zeebo/blake3"

	"github.com/zzet/gortex/internal/pathkey"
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

// A deferred parse retains commit ownership without holding the path lock.
func TestRetainedProjectionDoesNotHideExternalWrite(t *testing.T) {
	s, path, _, _ := eventProjectionFixture(t)
	key := pathkey.MutationKey(path)
	_, release, err := acquireMutationPath(t.Context(), path)
	require.NoError(t, err)
	noteProjectionPathCommit(key, 1)
	retained := retainProjectionPathCommit(key, 1)
	release()
	require.NotNil(t, retained)
	defer releaseProjectionPathCommit(key, retained)
	require.False(t, mutationPathBusy(key))
	require.True(t, projectionPathCommitCurrent(key, retained, 1))

	require.NoError(t, os.WriteFile(path, []byte("package main\n\nfunc EventC() {}\n"), 0o600))
	_, err = s.projectCurrentTrackedFile(t.Context(), t.Context(), path, "main.go", "main.go")
	require.NoError(t, err)
	require.EqualValues(t, 1, pendingFileProjections.externalWrites.Load())
}

// A tool write whose projection is refused leaves the old projection on the
// path. The next read finds the tool's own bytes there.
func TestRefusedToolProjectionIsNoExternalWrite(t *testing.T) {
	const next = "package main\n\nfunc EventB() {}\n"
	refused := func(path string) *preparedFileProjection {
		sum := sha256.Sum256([]byte(next))
		return &preparedFileProjection{
			key: pathkey.MutationKey(path), rawHash: blake3.Sum256([]byte(next)),
			contentSHA256: hex.EncodeToString(sum[:]), refusal: "build_deadline",
		}
	}
	for _, tc := range []struct {
		name  string
		write func(t *testing.T, ctx context.Context, s *Server, path string)
	}{
		{name: "single write", write: func(t *testing.T, ctx context.Context, s *Server, path string) {
			_, err := s.commitFileMutation(ctx, "write_file", "", "", "main.go", path, []byte(next), 0o600,
				sourceMutationOperation{kind: sourceWrite, projection: refused(path)})
			require.NoError(t, err)
		}},
		{name: "rename", write: func(t *testing.T, ctx context.Context, s *Server, path string) {
			prepared := refused(path)
			record, err := s.commitFileMutation(ctx, "rename_symbol", "", "", "main.go", path, []byte(next), 0o600,
				sourceMutationOperation{kind: sourceCohortWrite, projection: prepared})
			require.NoError(t, err)
			s.publishCommittedProjectionCohort(ctx, []committedFileProjection{{record: record, prepared: prepared}})
		}},
		{name: "batch edit", write: func(t *testing.T, ctx context.Context, s *Server, path string) {
			require.NoError(t, os.WriteFile(path, []byte(next), 0o600))
			receipt := batchTransactionReceipt{Files: []batchTransactionFile{{Path: path}}}
			s.publishBatchProjections(ctx, &batchTransactionState{}, receipt, nil)
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s, path, _, old := eventProjectionFixture(t)
			held, release, err := acquireMutationPath(t.Context(), path)
			require.NoError(t, err)
			tc.write(t, held, s, path)
			release()
			require.Same(t, old, liveEntry(pendingFileProjections, path), "nothing was published")

			_, err = s.projectCurrentTrackedFile(t.Context(), t.Context(), path, "main.go", "main.go")
			require.NoError(t, err)
			require.Zero(t, pendingFileProjections.externalWrites.Load())
		})
	}
}

// A published tool write owns its path once the lock is free: a read counts
// nothing, and a later write from outside still counts.
func TestPublishedToolWriteIsNoExternalWrite(t *testing.T) {
	s, path, _, old := eventProjectionFixture(t)
	held, release, err := acquireMutationPath(t.Context(), path)
	require.NoError(t, err)
	record, err := s.commitFileMutation(held, "write_file", "", "", "main.go", path, []byte("package main\n\nfunc EventB() {}\n"), 0o600)
	release()
	require.NoError(t, err)
	published := liveEntry(pendingFileProjections, path)
	require.NotNil(t, published)
	require.NotSame(t, old, published)
	require.Equal(t, record.commitSeq, published.commitSeq)

	_, err = s.projectCurrentTrackedFile(t.Context(), t.Context(), path, "main.go", "main.go")
	require.NoError(t, err)
	require.Zero(t, pendingFileProjections.externalWrites.Load())

	require.NoError(t, os.WriteFile(path, []byte("package main\n\nfunc EventC() {}\n"), 0o600))
	_, err = s.projectCurrentTrackedFile(t.Context(), t.Context(), path, "main.go", "main.go")
	require.NoError(t, err)
	require.EqualValues(t, 1, pendingFileProjections.externalWrites.Load())
}
