//go:build !gortex_mcp_sharded || gortex_mcp_shard1

package mcp

import (
	"bytes"
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"sync"
	"testing"
	"time"

	mcplib "github.com/mark3labs/mcp-go/mcp"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap"

	"github.com/zzet/gortex/internal/config"
	"github.com/zzet/gortex/internal/graph"
	"github.com/zzet/gortex/internal/graph/store_sqlite"
	"github.com/zzet/gortex/internal/query"
	"github.com/zzet/gortex/internal/tokens"
	"github.com/zzet/gortex/internal/viewmetrics"
)

type registeredSummaryMetadataObserverKey struct{}

type registeredSummaryMetadataObserver struct {
	metadata func(context.Context, string, []string) (map[string]graph.FileMetaRow, error)
	bundle   func(context.Context, func(context.Context, graph.FileEditingContextRows) error) error
}

type registeredSummaryMetadataStore struct{ *store_sqlite.Store }

func (s *registeredSummaryMetadataStore) FileMetasByPathsContext(ctx context.Context, repo string, paths []string) (map[string]graph.FileMetaRow, error) {
	if obs, ok := ctx.Value(registeredSummaryMetadataObserverKey{}).(*registeredSummaryMetadataObserver); ok {
		return obs.metadata(ctx, repo, paths)
	}
	return s.Store.FileMetasByPathsContext(ctx, repo, paths)
}

func (s *registeredSummaryMetadataStore) WithFileEditingContextReader(ctx context.Context, fn func(context.Context, graph.FileEditingContextRows) error) error {
	if obs, ok := ctx.Value(registeredSummaryMetadataObserverKey{}).(*registeredSummaryMetadataObserver); ok {
		return obs.bundle(ctx, fn)
	}
	return s.Store.WithFileEditingContextReader(ctx, fn)
}

func TestRegisteredFullAckSummaryRecoversAfterMetadataPoolDeadline(t *testing.T) {
	for _, scenario := range []string{"unchanged", "changed_bytes_same_stamp", "intervening_owner"} {
		t.Run(scenario, func(t *testing.T) {
			testRegisteredSummaryMetadataPoolDeadline(t, scenario)
		})
	}
}

func testRegisteredSummaryMetadataPoolDeadline(t *testing.T, scenario string) {
	t.Helper()
	selectedProjectionRegistry(t)
	require.True(t, tokens.EncoderReady())
	t.Setenv("GORTEX_QUERY_LOG", filepath.Join(t.TempDir(), "query-log.jsonl"))
	root, err := filepath.EvalSymlinks(t.TempDir())
	require.NoError(t, err)
	path := filepath.Join(root, "main.go")
	const before = "func BeforeSummary() int { return 1 }"
	const own = "func AcknowledgedSummary() int { return 2 }"
	const ownID = "main.go::AcknowledgedSummary"
	const beforeID = "main.go::BeforeSummary"
	require.NoError(t, os.WriteFile(path, []byte("package probe\n\n"+before+"\n"), 0600))
	sql, err := store_sqlite.Open(filepath.Join(t.TempDir(), "summary.sqlite"))
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, sql.Close()) })
	backend := &registeredSummaryMetadataStore{Store: sql}
	idx := newProjectionTestIndexer(t, backend)
	_, err = idx.Index(root)
	require.NoError(t, err)
	s := NewServer(query.NewEngine(backend), backend, idx, nil, zap.NewNop(), nil)
	s.editAckMode = config.EditAckFull
	t.Cleanup(func() {
		s.DrainBackground()
		s.queryLog.Close()
	})
	const session = "full-ack-summary-metadata-pool"
	require.NoError(t, s.ConnectSession(session, func([]byte) error { return nil }))
	t.Cleanup(func() { s.DisconnectSession(session) })
	base := s.WithClientSession(WithSessionID(t.Context(), session), session)
	s.NoteSessionToolPolicy(session, FacadeSurfaceVersion, "hide")
	require.NotNil(t, s.MCPServer().HandleMessage(base, []byte(`{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"protocolVersion":"2025-06-18","capabilities":{},"clientInfo":{"name":"summary-metadata-pool","version":"1"}}}`)))
	s.MCPServer().HandleMessage(base, []byte(`{"jsonrpc":"2.0","method":"notifications/initialized"}`))

	ack := snapshotRegisteredCall(t, s, base, 2, "edit", snapshotEditArgs(path, before, own))
	commit := extractTextResult(t, ack)
	require.Equal(t, "full", commit["ack_mode"])
	require.Equal(t, mutationDiskCommitted, commit["disk_status"])
	require.Equal(t, mutationGraphFresh, commit["graph_status"])
	require.Equal(t, true, commit["reindexed"])
	require.NotEmpty(t, commit["mutation_receipt"])
	require.Positive(t, commit["commit_seq"])
	raw, err := os.ReadFile(path)
	require.NoError(t, err)
	require.Equal(t, fmt.Sprintf("%x", sha256.Sum256(raw)), commit["content_sha256"])
	require.NotNil(t, sql.GetNode(ownID))
	require.Nil(t, sql.GetNode(beforeID))
	require.Nil(t, liveEntry(pendingFileProjections, path))
	stamp, err := statDiskStamp(path)
	require.NoError(t, err)

	change := func() error { return nil }
	switch scenario {
	case "changed_bytes_same_stamp":
		changed := bytes.Replace(raw, []byte("AcknowledgedSummary"), []byte("OtherCurrentSummary"), 1)
		require.NotEqual(t, raw, changed)
		require.Len(t, changed, len(raw))
		change = func() error {
			if err := os.WriteFile(path, changed, 0600); err != nil {
				return err
			}
			if err := os.Chtimes(path, stamp.info.ModTime(), stamp.info.ModTime()); err != nil {
				return err
			}
			current, err := statDiskStamp(path)
			if err != nil {
				return err
			}
			if !stamp.matches(current) {
				return errors.New("fixture bytes changed with a changed stamp")
			}
			return nil
		}
	case "intervening_owner":
		owner, buildErr := projectFile(t.Context(), idx, path, raw, 100, stamp)
		require.NoError(t, buildErr)
		change = func() error {
			before := pendingFileProjections.snap.Load()
			if err := pendingFileProjections.publish(owner); err != nil {
				return err
			}
			if liveEntry(pendingFileProjections, path) != owner {
				return errors.New("fixture owner was not installed")
			}
			pendingFileProjections.drop(owner)
			if liveEntry(pendingFileProjections, path) != nil || pendingFileProjections.ownerAbsentSince(before, owner.key) {
				return errors.New("fixture owner did not leave an intervening revision")
			}
			return nil
		}
	}

	const inUse = "store_reader_inuse{pool=interactive}"
	const wait = "store_reader_wait_seconds{pool=interactive}"
	pool := func() (int64, int64) {
		var sample viewmetrics.Snapshot
		sql.AppendReaderPoolMetrics(&sample)
		return sample.Gauges[inUse], sample.Durations[wait].Count
	}
	const safety = 3 * time.Second
	count := min(runtime.NumCPU(), 8)
	acquired := make(chan struct{}, count)
	holderErrors := make(chan error, count)
	release := make(chan struct{})
	releasePool := sync.OnceFunc(func() { close(release) })
	t.Cleanup(releasePool)
	holderCtx, cancelHolders := context.WithCancel(t.Context())
	t.Cleanup(cancelHolders)
	held := errors.New("release fixture reader without another acquisition")
	for range count {
		go func() {
			holderErrors <- sql.WithFileEditingContextReader(holderCtx, func(context.Context, graph.FileEditingContextRows) error {
				acquired <- struct{}{}
				<-release
				return held
			})
		}()
	}
	var joinErr error
	joinPool := sync.OnceFunc(func() {
		releasePool()
		deadline := time.NewTimer(safety)
		defer deadline.Stop()
		for range count {
			select {
			case holderErr := <-holderErrors:
				if !errors.Is(holderErr, held) {
					joinErr = errors.Join(joinErr, fmt.Errorf("owned reader holder: %v", holderErr))
				}
			case <-deadline.C:
				joinErr = errors.Join(joinErr, errors.New("owned reader holders did not join"))
				return
			}
		}
	})
	t.Cleanup(func() {
		joinPool()
		require.NoError(t, joinErr)
	})
	for range count {
		select {
		case <-acquired:
		case <-time.After(safety):
			t.Fatal("SQLite reader holder did not enter its actual checked transaction")
		}
	}
	used, _ := pool()
	require.EqualValues(t, count, used)

	var metadataErr, bundleErr, changeErr error
	var metadataWait, bundleWait bool
	var metadataBudget, bundleBudget time.Duration
	var noProof, noLayer bool
	var deferred string
	var bundleEntered bool
	var scopes int
	observer := &registeredSummaryMetadataObserver{}
	observer.metadata = func(ctx context.Context, repo string, paths []string) (map[string]graph.FileMetaRow, error) {
		deadline, hasDeadline := ctx.Deadline()
		allowance, _ := ctx.Value(projectedSourceAllowanceKey{}).(*projectedSourceAllowance)
		if metadataErr != nil || len(paths) != 1 || paths[0] != "main.go" ||
			allowance == nil || allowance.tool != "get_file_summary" || !hasDeadline {
			return sql.FileMetasByPathsContext(ctx, repo, paths)
		}
		metadataBudget = time.Until(deadline)
		_, beforeWait := pool()
		rows, err := sql.FileMetasByPathsContext(ctx, repo, paths)
		used, afterWait := pool()
		metadataErr = err
		metadataWait = used == int64(count) && afterWait > beforeWait
		return rows, err
	}
	observer.bundle = func(ctx context.Context, fn func(context.Context, graph.FileEditingContextRows) error) error {
		proof, _ := ctx.Value(canonicalSummarySourceKey{}).(*canonicalSummarySource)
		if proof == nil {
			return sql.WithFileEditingContextReader(ctx, fn)
		}
		scopes++
		if scopes != 1 {
			return sql.WithFileEditingContextReader(ctx, fn)
		}
		if deadline, ok := ctx.Deadline(); ok {
			bundleBudget = time.Until(deadline)
		}
		noProof = proof.registry == nil
		noLayer = len(requestProjectionLayers(ctx)) == 0
		deferred = requestDeferredProjectionFiles(ctx)["main.go"]
		_, beforeWait := pool()
		bundleErr = sql.WithFileEditingContextReader(ctx, func(ctx context.Context, rows graph.FileEditingContextRows) error {
			bundleEntered = true
			return fn(ctx, rows)
		})
		used, afterWait := pool()
		bundleWait = used == int64(count) && afterWait > beforeWait
		joinPool()
		if joinErr == nil {
			changeErr = change()
		}
		return bundleErr
	}

	caller, cancel := context.WithTimeout(base, 5*time.Second)
	defer cancel()
	args := map[string]any{"operation": "summary", "target": map[string]any{"file": path},
		"output": map[string]any{"format": "json", "max_bytes": 0}}
	leaf, ok := s.facades.legacy("get_file_summary")
	require.True(t, ok)
	leafDone := make(chan struct{})
	markLeafDone := sync.OnceFunc(func() { close(leafDone) })
	s.facades.capture(leaf.tool, func(ctx context.Context, req mcplib.CallToolRequest) (*mcplib.CallToolResult, error) {
		if ctx.Value(registeredSummaryMetadataObserverKey{}) == observer {
			defer markLeafDone()
		}
		return leaf.handler(ctx, req)
	})
	result, callErr := externalVersionRegisteredCall(s, context.WithValue(caller, registeredSummaryMetadataObserverKey{}, observer), 3, "read", args)
	joinPool()
	select {
	case <-leafDone:
	case <-time.After(safety):
		t.Fatal("the actual selected summary handler did not join")
	}
	require.NoError(t, callErr)
	require.NotNil(t, result)
	require.NoError(t, caller.Err(), "both private expiries must leave the registered caller live")
	require.NoError(t, joinErr)
	require.NoError(t, changeErr)
	require.ErrorIs(t, metadataErr, context.DeadlineExceeded)
	require.Positive(t, metadataBudget)
	require.LessOrEqual(t, metadataBudget, projectedReadBudget)
	require.True(t, metadataWait, "canonical proof must observe actual interactive pool admission")
	require.True(t, noProof)
	require.True(t, noLayer)
	require.Equal(t, "external_write", deferred)
	require.ErrorIs(t, bundleErr, context.DeadlineExceeded)
	require.Positive(t, bundleBudget)
	require.LessOrEqual(t, bundleBudget, fileStoreRowsBudget)
	require.True(t, bundleWait, "the initial summary must also wait for an actual reader")
	require.False(t, bundleEntered)
	require.Positive(t, scopes)
	used, _ = pool()
	require.Zero(t, used, "actual reader capacity recovered before any later rescue")

	reply := extractTextResult(t, result)
	freshness, ok := reply["freshness"].(map[string]any)
	require.True(t, ok, "%v", reply)
	require.Equal(t, "pending", freshness["graph_freshness"])
	require.Equal(t, "store_busy", freshness["reason"])
	require.Equal(t, false, freshness["complete"])
	require.NotEqual(t, true, freshness["readback_exact"])
	require.Empty(t, reply["edges"])
	require.Empty(t, reply["dependents"])
	require.NotContains(t, resultText(result), beforeID)
	nodes, ok := reply["nodes"].([]any)
	require.True(t, ok, "%v", reply)
	ids := make([]string, 0, len(nodes))
	for _, row := range nodes {
		node, ok := row.(map[string]any)
		require.True(t, ok, "%v", row)
		id, ok := node["id"].(string)
		require.True(t, ok, "%v", node)
		ids = append(ids, id)
	}
	if scenario != "unchanged" {
		// Late recovery cannot borrow a moved selection. Only the last
		// published rows answer, labelled with the deferred projection.
		require.Equal(t, "external_write", freshness["file_reason"])
		require.Contains(t, ids, ownID, "a deferred file keeps its last published definitions")
		require.NotContains(t, resultText(result), "main.go::OtherCurrentSummary", "unindexed bytes do not answer")
		return
	}

	quiet := snapshotRegisteredCall(t, s, caller, 4, "read", args)
	require.Contains(t, resultText(quiet), ownID, "the acknowledged file must remain normally readable after recovery")
	assert.Contains(t, ids, ownID,
		"same-request checked own definition missing after real metadata and bundle waits ended; scopes=%d freshness=%v",
		scopes, freshness)
	for _, id := range ids {
		require.Contains(t, id, "main.go::", "only the selected file's rows may answer")
	}
}
