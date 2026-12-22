package indexer

import "testing"

// chainAssertBuildsOnFold checks that the routed chain stands on fold.
func chainAssertBuildsOnFold(t *testing.T, f *coordinatorFixture, fold int64) {
	t.Helper()
	route := f.route()
	row, _ := f.generation(route.DirtyGenerationID)
	for row.GenerationID != 0 && row.BaseGenerationID != route.CommitGenerationID {
		if row.BaseGenerationID == fold {
			return
		}
		row, _ = f.generation(row.BaseGenerationID)
	}
	if row.GenerationID == fold {
		return
	}
	t.Fatalf("the routed chain does not stand on the fold %d", fold)
}
