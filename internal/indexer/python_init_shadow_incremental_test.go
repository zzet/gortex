package indexer

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/zzet/gortex/internal/graph"
)

func TestIncrementalReindex_PythonClassShadowAddAndRemove(t *testing.T) {
	const unshadowed = `class TransactionTest:
    def test_x(self):
        return User(name="u1")


class User:
    def __init__(self, name=""):
        self.name = name
`
	const shadowed = `class TransactionTest:
    def test_x(self):
        User = self.classes.User
        return User(name="u1")


class User:
    def __init__(self, name=""):
        self.name = name
`

	dir := t.TempDir()
	path := filepath.Join(dir, "pkg", "test_tx.py")
	require.NoError(t, os.MkdirAll(filepath.Dir(path), 0o755))
	writeFile(t, path, unshadowed)

	idx, store := newSQLiteIndexer(t)
	idx.SetRootPath(dir)
	_, err := idx.Index(dir)
	require.NoError(t, err)

	const (
		callerID = "pkg/test_tx.py::TransactionTest.test_x"
		classID  = "pkg/test_tx.py::User"
		initID   = "pkg/test_tx.py::User.__init__"
	)

	countCalls := func(to string) int {
		n := 0
		for _, e := range store.GetOutEdges(callerID) {
			if e != nil && e.Kind == graph.EdgeCalls && e.To == to {
				n++
			}
		}
		return n
	}

	// (a) Initial index: unshadowed User() links to User and User.__init__.
	assert.Equal(t, 1, countCalls(classID), "initial unshadowed call should reach User")
	assert.Equal(t, 1, countCalls(initID), "initial unshadowed call should reach User.__init__")

	// (b) Save adding local shadow: both User and User.__init__ edges drop.
	writeFile(t, path, shadowed)
	_, err = idx.IncrementalReindexPaths(dir, []string{path})
	require.NoError(t, err)
	assert.Equal(t, 0, countCalls(classID), "shadowed call must not reuse prior User binding")
	assert.Equal(t, 0, countCalls(initID), "shadowed call must drop prior User.__init__ edge")

	// (c) Save removing local shadow: both User and User.__init__ edges return.
	writeFile(t, path, unshadowed)
	_, err = idx.IncrementalReindexPaths(dir, []string{path})
	require.NoError(t, err)
	assert.Equal(t, 1, countCalls(classID), "unshadowed call must re-bind to User after removing shadow")
	assert.Equal(t, 1, countCalls(initID), "unshadowed call must re-synthesize User.__init__ after removing shadow")
}
