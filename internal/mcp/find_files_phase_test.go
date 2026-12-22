//go:build !gortex_mcp_sharded || gortex_mcp_shard2

package mcp

import (
	"context"
	"testing"

	"github.com/stretchr/testify/require"
	"go.uber.org/zap"
	"go.uber.org/zap/zaptest/observer"

	"github.com/zzet/gortex/internal/graph"
	"github.com/zzet/gortex/internal/graphview"
)

func TestFindFilesAutoPrimaryUsesSelectedProjectionAndDebugPhases(t *testing.T) {
	v := newViewStack(t)
	// Unowned files on the requested path: the session's workspace check
	// keeps the one in its workspace and drops the other, which only works
	// when the location rows carry their workspace.
	require.NoError(t, v.store.AddBatchChecked([]*graph.Node{
		{ID: "unowned-main-ws", Kind: graph.KindFile, FilePath: "edit.go", WorkspaceID: "main-ws", Language: "go"},
		{ID: "unowned-other-ws", Kind: graph.KindFile, FilePath: "edit.go", WorkspaceID: "other-ws", Language: "go"},
	}, nil))
	tracked := &findFilesProjectionStore{Store: v.store}
	v.srv.graph = tracked
	installContractCoreKindTestRuntime(t, v.srv)
	logs, observed := observer.New(zap.DebugLevel)
	v.srv.logger = zap.New(logs)
	ctx := WithSessionCWD(WithSessionID(context.Background(), viewTestSession), v.repoRoot)
	selected, err := v.srv.selectRequestView(ctx, graphview.Selector{Kind: graphview.SelectorAuto}, requestViewPolicy{})
	require.NoError(t, err)
	require.Nil(t, selected, "primary Auto reads the shared indexed corpus")
	ctx, overlay, err := v.srv.prepareOverlayRequest(ctx)
	require.NoError(t, err)
	require.Nil(t, overlay)
	require.Implements(t, (*graph.ScopedNodeProjectionSequencer)(nil), v.srv.readerFor(ctx))
	res, err := v.srv.handleFindFiles(ctx, makeReq("find_files", map[string]any{"query": "edit.go", "repo": "repo", "path": "edit.go"}))
	require.NoError(t, err)
	require.False(t, res.IsError)
	require.Zero(t, tracked.globalReads)
	require.Equal(t, 1, tracked.locationReads)
	require.Zero(t, tracked.summaryReads, "no project narrows the scope, so file locations suffice")
	require.Zero(t, tracked.fullReads, "Auto primary must use selected file locations")
	require.Equal(t, []string{"", "repo"}, tracked.projectedRepos)
	var ids []string
	for _, file := range decodeFindFiles(t, res).Files {
		ids = append(ids, file.ID)
	}
	require.Contains(t, ids, "unowned-main-ws")
	require.NotContains(t, ids, "unowned-other-ws", "the workspace-bound session excludes another workspace's file")
	phases := observed.FilterMessage("find_files phases").All()
	require.Len(t, phases, 1)
	fields := phases[0].ContextMap()
	require.Equal(t, true, fields["node_projection_used"])
	require.Equal(t, true, fields["node_projection_supported"])
	require.Equal(t, true, fields["location_projection_used"])
	require.Equal(t, false, fields["summary_projection_used"])
	require.Greater(t, fields["visited"].(int64), int64(0))
	v.srv.logger = zap.NewNop()
	before := tracked.globalReads
	again, err := v.srv.handleFindFiles(ctx, makeReq("find_files", map[string]any{"query": "edit.go", "repo": "repo", "path": "edit.go"}))
	require.NoError(t, err)
	require.Equal(t, res, again, "debug phases must not change output")
	require.Equal(t, before, tracked.globalReads)

	// An exact selected reader without the optional summary capability keeps
	// the full scoped fallback and reports that distinction in debug phases.
	v.srv.graph = findFilesFullProjectionStore{Store: v.store, selected: v.store}
	v.srv.logger = zap.New(logs)
	fallback, err := v.srv.handleFindFiles(ctx, makeReq("find_files", map[string]any{"query": "edit.go", "repo": "repo", "path": "edit.go"}))
	require.NoError(t, err)
	require.Equal(t, res, fallback)
	phases = observed.FilterMessage("find_files phases").All()
	require.Len(t, phases, 2)
	fields = phases[1].ContextMap()
	require.Equal(t, true, fields["node_projection_used"])
	require.Equal(t, false, fields["summary_projection_used"])
	require.Equal(t, false, fields["location_projection_used"])
}
