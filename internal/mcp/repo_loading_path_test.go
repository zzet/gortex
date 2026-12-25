//go:build !gortex_mcp_sharded || gortex_mcp_shard2

package mcp

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/zzet/gortex/internal/config"
)

func TestReadFile_AbsolutePathDuringWarmup(t *testing.T) {
	srv, mi, primary := newLoadingServer(t)
	other := wsRepo(t, "other", "omega", "OmegaThing")
	linked := t.TempDir()
	admin := filepath.Join(primary, ".git", "worktrees", "linked")
	require.NoError(t, os.MkdirAll(admin, 0o755))
	require.NoError(t, os.WriteFile(filepath.Join(admin, "commondir"), []byte("../.."), 0o644))
	require.NoError(t, os.WriteFile(filepath.Join(linked, ".git"), []byte("gitdir: "+admin), 0o644))
	// Announce again: the fixture announced primary before it had a Git directory.
	mi.ForgetRepoLoad(primary)
	entries := []config.RepoEntry{{Path: primary, Name: "repo-l"}, {Path: other, Name: "other"}}
	mi.ExpectRepos(entries)
	outside := t.TempDir()
	for _, dir := range []string{primary, linked, outside} {
		require.NoError(t, os.WriteFile(filepath.Join(dir, "probe.txt"), []byte("probe contents\n"), 0o644))
	}
	ctx := sessionCtx("warmup-read", other)
	read := func(path string) (string, bool) {
		t.Helper()
		res, err := srv.handleReadFile(ctx, readReq(map[string]any{"path": path}))
		require.NoError(t, err)
		return readText(t, res), res.IsError
	}
	requireLoading := func(path string) {
		t.Helper()
		text, isError := read(path)
		require.True(t, isError, text)
		require.Contains(t, text, "still loading")
		require.Contains(t, text, "retry")
		require.NotContains(t, text, "escapes")
	}
	requireRefused := func(path string) {
		t.Helper()
		text, isError := read(path)
		require.True(t, isError, text)
		require.Contains(t, text, errPathEscape.Error())
		require.NotContains(t, text, "still loading")
	}
	inPrimary, inLinked := filepath.Join(primary, "probe.txt"), filepath.Join(linked, "probe.txt")
	inOutside := filepath.Join(outside, "probe.txt")

	srv.PublishReadiness("parallel_parse", false, nil)
	requireLoading(inPrimary)
	requireRefused(inOutside)

	_, err := mi.TrackRepoCtx(t.Context(), entries[1])
	require.NoError(t, err)
	requireLoading(inPrimary)
	requireLoading(inLinked)
	requireRefused(inOutside)
	requireRefused(filepath.Dir(primary))

	// The primary registers before warmup discovers and routes its worktree.
	_, err = mi.TrackRepoCtx(t.Context(), entries[0])
	require.NoError(t, err)
	srv.PublishReadiness("resolve", false, nil)
	text, isError := read(inPrimary)
	require.False(t, isError, text)
	require.Contains(t, text, "probe contents")
	requireLoading(inLinked)
	requireRefused(inOutside)
	requireRefused(filepath.Dir(primary))

	// Worktree builds wait for the end of warmup, not for a queryable graph.
	srv.PublishReadiness("ready", true, nil)
	requireLoading(inLinked)
	requireRefused(inOutside)

	for _, terminal := range []string{"enrichment_complete", "warmup_incomplete"} {
		srv.PublishReadiness(terminal, true, nil)
		requireRefused(inLinked)
		requireRefused(inOutside)
	}
}
