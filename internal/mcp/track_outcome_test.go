//go:build !gortex_mcp_sharded || gortex_mcp_shard2

package mcp

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	mcplib "github.com/mark3labs/mcp-go/mcp"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/zzet/gortex/internal/config"
	"github.com/zzet/gortex/internal/indexer"
	"github.com/zzet/gortex/internal/pathkey"
)

func TestMCPDeferredCollisionOutcome(t *testing.T) {
	s, mi := newWorktreeMCPServer(t)
	owner, loser := filepath.Join(t.TempDir(), "src"), filepath.Join(t.TempDir(), "src")
	for _, root := range []string{owner, loser} {
		require.NoError(t, os.MkdirAll(root, 0o755))
	}
	entered, release := make(chan struct{}), make(chan struct{})
	var calls atomic.Int32
	mi.SetOnRepoTracked(func(_, root string) {
		if root == loser && calls.Add(1) == 1 {
			close(entered)
			<-release
		}
	})
	// Always release the real producer before fixture cleanup, including when
	// an assertion fails before the owner is installed.
	var released atomic.Bool
	unblock := func() {
		if released.CompareAndSwap(false, true) {
			close(release)
		}
	}
	t.Cleanup(func() {
		unblock()
		s.trackInFlight.Range(func(_, value any) bool {
			select {
			case <-value.(*repositoryTrackJob).done:
			case <-time.After(10 * time.Second):
				t.Error("detached track did not finish after its barrier was released")
			}
			return true
		})
	})
	req := mcplib.CallToolRequest{}
	req.Params.Arguments = map[string]any{"path": loser}
	ctx, cancel := context.WithDeadline(WithOperatorRole(context.Background()), time.Now().Add(trackAcceptedHeadroom+time.Millisecond))
	defer cancel()
	first, err := s.handleTrackRepository(ctx, req)
	require.NoError(t, err)
	require.False(t, first.IsError)
	require.Contains(t, extractTextFromContent(t, first.Content), "accepted")
	select {
	case <-entered:
	case <-time.After(10 * time.Second):
		t.Fatal("detached track did not reach its real pre-registration barrier")
	}
	_, err = mi.TrackRepoCtx(t.Context(), config.RepoEntry{Path: owner})
	require.NoError(t, err)
	unblock()
	key := trackRequestKey(loser, config.RepoEntry{Path: loser})
	value, ok := s.trackInFlight.Load(key)
	require.True(t, ok)
	job := value.(*repositoryTrackJob)
	select {
	case <-job.done:
	case <-time.After(10 * time.Second):
		t.Fatal("detached track did not physically finish")
	}
	second, err := s.handleTrackRepository(WithOperatorRole(t.Context()), req)
	require.NoError(t, err)
	require.True(t, second.IsError)
	payload := second.StructuredContent.(map[string]any)
	require.Equal(t, "prefix_collision", payload["error_code"])
	require.Equal(t, "src", payload["prefix"])
	require.Equal(t, owner, payload["owner_path"])
	require.Equal(t, "present", payload["owner_state"])
	require.Equal(t, int32(1), calls.Load(), "reading a stored collision starts no new track")
	// A remediation request has a different identity and must not replay the
	// previous collision for the same physical root.
	req.Params.Arguments = map[string]any{"path": loser, "name": "other-src"}
	third, err := s.handleTrackRepository(WithOperatorRole(t.Context()), req)
	require.NoError(t, err)
	require.False(t, third.IsError, "%+v", third.Content)
	require.NotNil(t, mi.GetMetadata("other-src"))
	require.Equal(t, int32(2), calls.Load())
}

func TestTrackOutcomeExpiryNeverEvictsARunningProducer(t *testing.T) {
	s, mi := newWorktreeMCPServer(t)
	entry := config.RepoEntry{Path: t.TempDir()}
	key := trackRequestKey(entry.Path, entry)
	running := &repositoryTrackJob{done: make(chan struct{})}
	s.trackInFlight.Store(key, running)
	s.expireTrackOutcomes(time.Now().Add(time.Hour))
	value, found := s.trackInFlight.Load(key)
	require.True(t, found)
	require.Same(t, running, value)
	running.completed = time.Now().Add(-trackOutcomeRetention)
	running.witness = mi.CaptureTrackOutcome("", "")
	close(running.done)
	s.expireTrackOutcomes(time.Now())
	_, found = s.trackInFlight.Load(key)
	require.False(t, found)
}

func TestMCPDeferredConfigPersistenceOutcome(t *testing.T) {
	s, mi, _, dir := newCatalogMCPServer(t)
	repo := pathkey.CanonicalExistingRoot(t.TempDir())
	require.NoError(t, os.WriteFile(filepath.Join(repo, "lib.go"), []byte("package lib\nfunc Foo() {}\n"), 0o644))
	configPath := filepath.Join(dir, "config.yaml")
	require.NoError(t, os.Remove(configPath))
	require.NoError(t, os.Mkdir(configPath, 0o755))

	release := make(chan struct{})
	unblock := sync.OnceFunc(func() { close(release) })
	mi.SetOnRepoTracked(func(string, string) { <-release })
	key := trackRequestKey(repo, config.RepoEntry{Path: repo})
	waitForProducer := func() {
		t.Helper()
		unblock()
		if value, found := s.trackInFlight.Load(key); found {
			select {
			case <-value.(*repositoryTrackJob).done:
			case <-time.After(10 * time.Second):
				t.Fatal("detached track did not finish after release")
			}
		}
	}
	t.Cleanup(waitForProducer)

	req := mcplib.CallToolRequest{}
	req.Params.Arguments = map[string]any{"path": repo}
	ctx := WithOperatorRole(t.Context())
	shortCtx, cancel := context.WithTimeout(ctx, trackAcceptedHeadroom)
	defer cancel()
	first, err := s.handleTrackRepository(shortCtx, req)
	require.NoError(t, err)
	require.False(t, first.IsError)
	require.Contains(t, extractTextFromContent(t, first.Content), "accepted")
	_, found := s.trackInFlight.Load(key)
	require.True(t, found)
	waitForProducer()

	// Restore the write target before polling to distinguish reading the
	// terminal failure from silently rerunning a successful track.
	require.NoError(t, os.Remove(configPath))
	second, err := s.handleTrackRepository(ctx, req)
	require.NoError(t, err)
	require.True(t, second.IsError, "polling must surface the deferred persistence failure")
	require.Contains(t, extractTextFromContent(t, second.Content), "global config")
	require.NoFileExists(t, configPath)

	third, err := s.handleTrackRepository(ctx, req)
	require.NoError(t, err)
	require.False(t, third.IsError, "retry failed: %+v", third.Content)
	saved, err := config.LoadGlobal(configPath)
	require.NoError(t, err)
	require.NotNil(t, saved.FindRepoByPath(repo))
}

func TestMCPDeferredExhaustedStoreOutcomeIsReportedBeforeRetry(t *testing.T) {
	s, mi, _, dir := newCatalogMCPServer(t)
	repo := pathkey.NormalizeVolume(pathkey.CanonicalExistingRoot(t.TempDir()))
	require.NoError(t, os.WriteFile(filepath.Join(repo, "lib.go"), []byte("package lib\nfunc Foo() {}\n"), 0o644))
	entry := config.RepoEntry{Path: repo, Name: "candidate"}
	args := map[string]any{"path": repo, "name": entry.Name}
	const sessionID = "track-store-space-wire"
	require.NoError(t, s.ConnectSession(sessionID, func([]byte) error { return nil }))
	t.Cleanup(func() { s.DisconnectSession(sessionID) })
	s.NoteSessionToolPolicy(sessionID, "all", "defer")
	session := s.WithClientSession(WithOperatorRole(WithClientConnection(WithSessionID(t.Context(), sessionID))), sessionID)
	initializeOn(t, s, session, "track-store-space-test")
	s.MCPServer().HandleMessage(session, []byte(`{"jsonrpc":"2.0","method":"notifications/initialized"}`))
	ctx, cancel := context.WithTimeout(session, 10*time.Second)
	defer cancel()

	// Start at the pending-result boundary. The SQLite Track test owns the
	// physical shortage predicate; this fixture exercises delivery and retry.
	job := &repositoryTrackJob{done: make(chan struct{})}
	key := trackRequestKey(repo, entry)
	s.trackInFlight.Store(key, job)
	complete := sync.OnceFunc(func() { close(job.done) })
	t.Cleanup(func() {
		complete()
		if value, found := s.trackInFlight.Load(key); found && value != job {
			select {
			case <-value.(*repositoryTrackJob).done:
			case <-time.After(10 * time.Second):
				t.Error("retry did not finish before fixture cleanup")
			}
		}
	})
	first, err := externalVersionRegisteredCall(s, ctx, 2, "track_repository", args)
	require.NoError(t, err)
	require.Equal(t, "accepted", lifecycleResultPayload(t, first)["status"])
	value, found := s.trackInFlight.Load(key)
	require.True(t, found)
	require.Same(t, job, value)
	require.Nil(t, mi.GetMetadata(entry.Name))
	job.witness = mi.CaptureTrackOutcome("", "")
	job.outcome = snapshotTrackOutcome(indexer.RegisterResult{}, fmt.Errorf("new index: %w", indexer.ErrTrackStoreSpace))
	job.completed = time.Now()
	complete()

	second, err := externalVersionRegisteredCall(s, ctx, 3, "track_repository", args)
	require.NoError(t, err)
	require.True(t, second.IsError, "the first poll must deliver the refusal")
	payload, structured := second.StructuredContent.(map[string]any)
	assert.True(t, structured)
	assert.Equal(t, "track_store_space", payload["error_code"])
	assert.Equal(t, true, payload["retryable"])
	assert.Nil(t, mi.GetMetadata(entry.Name), "refusal must not publish the repository")

	third, err := externalVersionRegisteredCall(s, ctx, 4, "track_repository", args)
	require.NoError(t, err)
	if assert.False(t, third.IsError, "retry must run a new Track instead of replaying the refusal") {
		assert.Equal(t, "tracked", lifecycleResultPayload(t, third)["status"])
	}
	assert.NotNil(t, mi.GetMetadata(entry.Name))
	assert.NotNil(t, mi.Graph().GetNode("candidate/lib.go::Foo"), "retry must publish the SQLite symbol")
	saved, err := config.LoadGlobal(filepath.Join(dir, "config.yaml"))
	require.NoError(t, err)
	assert.NotNil(t, saved.FindRepoByPath(repo))
}

func TestMCPConfiguredCollisionPrecedesAlreadyConfigured(t *testing.T) {
	s, mi := newWorktreeMCPServer(t)
	owner, loser := filepath.Join(t.TempDir(), "src"), filepath.Join(t.TempDir(), "src")
	for _, root := range []string{owner, loser} {
		require.NoError(t, os.MkdirAll(root, 0o755))
	}
	_, err := mi.TrackRepoCtx(t.Context(), config.RepoEntry{Path: owner})
	require.NoError(t, err)
	mi.ExpectRepos([]config.RepoEntry{{Path: owner}, {Path: loser}})
	req := mcplib.CallToolRequest{}
	req.Params.Arguments = map[string]any{"path": loser}
	result, err := s.handleTrackRepository(t.Context(), req)
	require.NoError(t, err)
	require.True(t, result.IsError)
	require.Equal(t, "prefix_collision", result.StructuredContent.(map[string]any)["error_code"])
	require.NotContains(t, extractTextFromContent(t, result.Content), "already_configured")
}
