package indexer

import (
	"context"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"
	"go.uber.org/zap"

	"github.com/zzet/gortex/internal/graph"
)

// addWorkspaceWorkerFile indexes one Go file of repo, in workspace, into the
// worker fixture, accepting the repo's inputs the first time it is seen.
func addWorkspaceWorkerFile(t *testing.T, f *contractWorkerFixture, repo, workspace, path, source string) {
	t.Helper()
	f.sources[path] = []byte(source)
	extractor, _ := f.registry.GetByLanguage("go")
	parsed, err := extractor.Extract(filepath.Base(path), f.sources[path])
	require.NoError(t, err)
	if parsed.Tree != nil {
		defer parsed.Tree.Release()
	}
	stripTypeShape(parsed)
	idx := New(graph.New(), f.registry, f.cfg, zap.NewNop())
	defer idx.Close()
	idx.repoPrefix, idx.workspaceID, idx.projectID = repo, workspace, "project"
	idx.applyRepoPrefix(parsed.Nodes, parsed.Edges)
	for _, node := range parsed.Nodes {
		node.WorkspaceID, node.ProjectID = workspace, "project"
	}
	require.NoError(t, f.store.AddBatchChecked(parsed.Nodes, parsed.Edges))
	policy, err := contractFollowupPolicy(idx, "go")
	require.NoError(t, err)
	f.files = append(f.files, ContractFollowupFile{RepoPrefix: repo, WorkspaceID: workspace, ProjectID: "project", Path: path, Language: "go", SourceFingerprint: contractInputHash(f.sources[path]), Policy: policy})
	for _, input := range f.inputs {
		if input.State.RepoPrefix == repo {
			return
		}
	}
	state := graph.ContractInputState{RepoPrefix: repo, InputVersion: "worker-boundary-v1", InputFingerprint: repo + "-accepted"}
	work := graph.ContractWork{Token: repo + "-token", RepoPrefix: repo, FilePath: path, InputVersion: state.InputVersion, InputFingerprint: state.InputFingerprint, State: graph.ContractWorkPending}
	require.NoError(t, f.store.BeginContractInputMutationContext(context.Background(), nil, state, []graph.ContractWork{work}))
	require.NoError(t, f.store.AcceptContractInputMutationContext(context.Background(), state))
	state.Accepted = true
	f.inputs = append(f.inputs, graph.ContractInputWitness{State: state, Found: true})
	f.work[repo] = work
}
