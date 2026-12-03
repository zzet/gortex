package indexer

import (
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestReconcileCollectsOnlyOwnFreshAppliedEditBytes(t *testing.T) {
	idx, store := newSQLiteIndexer(t)
	t.Cleanup(idx.Close)
	idx.SetRepoPrefix("fixture")
	root := t.TempDir()
	first := filepath.Join(root, "first.go")
	second := filepath.Join(root, "second.go")
	unchanged := filepath.Join(root, "unchanged.go")
	const before = "package fixture\nfunc Original() {}\n"
	writeFile(t, first, before)
	writeFile(t, second, "package fixture\nfunc Other() {}\n")
	writeFile(t, unchanged, "package fixture\nfunc Unchanged() {}\n")
	_, err := idx.Index(root)
	require.NoError(t, err)

	const earlier = "package fixture\nfunc Earlier() {}\n"
	const latest = "package fixture\nfunc Latest() {}\n"
	// The earlier commit's exact bytes appear in a different member of the
	// same batch. They cannot certify the earlier commit on first.go.
	bumpMtime(t, first, latest)
	bumpMtime(t, second, earlier)
	edits := &repositorySourceEditReads{
		owner: idx,
		files: map[string]repositorySourceEditRead{"first.go": {}, "second.go": {}, "unchanged.go": {}},
	}
	result, _, _, err := idx.incrementalReindexPathsWithReceiptMode(root, []string{first, second, unchanged}, incrementalPathMode{
		detectDeletions: true,
		sourceEditReads: edits,
	})
	require.NoError(t, err)
	require.Empty(t, result.FailedFiles)
	require.NotNil(t, store.GetNode("fixture/first.go::Latest"))
	require.NotNil(t, store.GetNode("fixture/second.go::Earlier"))
	require.Nil(t, store.GetNode("fixture/first.go::Earlier"))
	require.Equal(t, readRepairBlobSHA([]byte(latest)), edits.files["first.go"].appliedBlob)
	require.Equal(t, readRepairBlobSHA([]byte(earlier)), edits.files["second.go"].appliedBlob)
	require.Empty(t, edits.files["unchanged.go"].appliedBlob)
	require.False(t, edits.wants(&Indexer{}, "first.go"), "an unrelated owner cannot collect this edit's bytes")
}
