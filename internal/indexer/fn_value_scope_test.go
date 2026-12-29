//go:build !gortex_indexer_sharded || gortex_indexer_shard1

package indexer

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"
)

// Two functions with a local function of the same name each pass their own one,
// also after a save that keeps the functions and their lines, but not their places.
func TestFnValueFollowsItsPlace(t *testing.T) {
	const (
		str = "def test_string(runner):\n    def cli(arg):\n        return arg\n\n    runner.invoke(cli)\n\n\n"
		num = "def test_int(runner):\n    def cli(arg):\n        return arg + 1\n\n    runner.invoke(cli)\n\n\n"
		// The function of line 2 is now local to another function.
		moved = "def other(runner):\n    def cli(arg):\n        return arg\ndef test_string(runner):\n    runner.invoke(cli)\n\n\n"
	)
	index := func(t *testing.T, body string) []string {
		dir := builderTempDir(t, "repo")
		builderWriteTree(t, dir, map[string]string{"test_a.py": body})
		store := builderOpenStore(t, "new")
		builderIndex(t, store, dir)
		return fnValueRegistrations(t, store)
	}
	require.Equal(t, []string{
		"repo/test_a.py::test_int -> repo/test_a.py::cli_L9 @repo/test_a.py",
		"repo/test_a.py::test_string -> repo/test_a.py::cli @repo/test_a.py",
	}, index(t, str+num))

	f := newCoordinatorFixtureIndexedBy(t, map[string]string{"test_a.py": str + num}, builderIndex)
	c := f.inertCoordinator(t, CheckoutCoordinatorConfig{})
	coordinatorReconcile(t, c)
	require.NoError(t, os.WriteFile(filepath.Join(f.worktree, "test_a.py"), []byte(moved+num), 0o644))
	require.True(t, coordinatorReconcile(t, c).DirtyBuilt)
	view := chainMaterialize(t, f)
	defer view.Close()
	clean := builderOpenStore(t, "clean")
	builderIndex(t, clean, f.worktree)
	want := []string{"repo/test_a.py::test_int -> repo/test_a.py::cli_L9 @repo/test_a.py"}
	require.Equal(t, want, fnValueRegistrations(t, clean))
	require.Equal(t, want, fnValueRegistrations(t, view.Reader))
}
