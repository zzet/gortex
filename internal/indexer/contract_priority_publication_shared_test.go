package indexer

import "testing"

func priorityBatchRequest(t *testing.T, f *contractWorkerFixture) (ContractFollowupBatchRequest, ContractFollowupRequest, ContractFollowupRequest) {
	t.Helper()
	a := f.request(t, "repo-a", "priority-a")
	b := f.request(t, "repo-b", "priority-b")
	// Deliberately put the priority target second in the captured vector.
	return ContractFollowupBatchRequest{Snapshot: a.Snapshot, Targets: []ContractFollowupTarget{
		{Key: b.Snapshot.Key, Work: b.Snapshot.Work, Payload: b.Payload, Catalog: b.Catalog},
		{Key: a.Snapshot.Key, Work: a.Snapshot.Work, Payload: a.Payload, Catalog: a.Catalog},
	}, RebuildReason: a.RebuildReason, Registry: a.Registry, Config: a.Config, Leases: a.Leases,
		Yield: a.Yield, ScratchParent: t.TempDir(), PriorityRepos: []string{"repo-a"}}, a, b
}
