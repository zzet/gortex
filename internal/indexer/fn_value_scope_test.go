//go:build !gortex_indexer_sharded || gortex_indexer_shard1

package indexer

import (
	"os"
	"path/filepath"
	"strings"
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

// A `def` runs where it stands: each use has the function that the name means at
// that point, also after a save that moves the uses.
func TestFnValueFollowsTheDefinitionInForce(t *testing.T) {
	const (
		one   = "    def cli(arg):\n        return arg\n"
		two   = "    def cli(arg):\n        return arg + 1\n"
		use   = "    runner.invoke(cli)\n"
		later = "def test(runner):\n"
	)
	const first, second = "repo/a.py::test -> repo/a.py::cli @repo/a.py", "repo/a.py::test -> repo/a.py::cli_"
	index := func(t *testing.T, body string) []string {
		dir := builderTempDir(t, "repo")
		builderWriteTree(t, dir, map[string]string{"a.py": body})
		store := builderOpenStore(t, "new")
		builderIndex(t, store, dir)
		return fnValueRegistrations(t, store)
	}
	require.Equal(t, []string{first, second + "L5 @repo/a.py"}, index(t, later+one+use+two+use))
	require.Equal(t, []string{first}, index(t, later+one+use+two))
	require.Equal(t, []string{second + "L4 @repo/a.py"}, index(t, later+one+two+use))
	branch := later + "    if runner:\n    " + strings.ReplaceAll(one, "\n ", "\n     ") + "    else:\n    " + strings.ReplaceAll(two, "\n ", "\n     ")
	require.Equal(t, []string{first, second + "L6 @repo/a.py"}, index(t, branch+use))

	f := newCoordinatorFixtureIndexedBy(t, map[string]string{"a.py": later + one + use + two}, builderIndex)
	c := f.inertCoordinator(t, CheckoutCoordinatorConfig{})
	coordinatorReconcile(t, c)
	moved := later + one + strings.ReplaceAll(use, "\n", "  # as before\n") + two + use
	require.NoError(t, os.WriteFile(filepath.Join(f.worktree, "a.py"), []byte(moved), 0o644))
	require.True(t, coordinatorReconcile(t, c).DirtyBuilt)
	view := chainMaterialize(t, f)
	defer view.Close()
	require.Equal(t, []string{first, second + "L5 @repo/a.py"}, fnValueRegistrations(t, view.Reader))
}

// A method of the name counts too: a save that makes the only function of the name
// local to another function, or takes it out of there, changes what the name means
// elsewhere in the file, although every function keeps its ID.
func TestFnValueFollowsItsPlaceBesideAMethod(t *testing.T) {
	const (
		head  = "class T:\n    def cb(self):\n        return 1\n\n\n"
		top   = "def other():\n    return 2\n\n\ndef cb():\n    return 3\n\n\n"
		local = "def other():\n    def cb():\n        return 3\n    return cb()\n\n\n"
		use   = "def use():\n    run(cb)\n"
	)
	toFunction := []string{"repo/a.py::use -> repo/a.py::cb @repo/a.py"}
	toMethod := []string{"repo/a.py::use -> repo/a.py::T.cb @repo/a.py"}
	for _, tc := range []struct {
		name, before, after string
		want                []string
	}{
		{"into a function", head + top + use, head + local + use, toMethod},
		{"out of a function", head + local + use, head + top + use, toFunction},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newCoordinatorFixtureIndexedBy(t, map[string]string{"a.py": tc.before}, builderIndex)
			c := f.inertCoordinator(t, CheckoutCoordinatorConfig{})
			coordinatorReconcile(t, c)
			require.NoError(t, os.WriteFile(filepath.Join(f.worktree, "a.py"), []byte(tc.after), 0o644))
			require.True(t, coordinatorReconcile(t, c).DirtyBuilt)
			view := chainMaterialize(t, f)
			defer view.Close()
			clean := builderOpenStore(t, "clean")
			builderIndex(t, clean, f.worktree)
			require.Equal(t, tc.want, fnValueRegistrations(t, clean))
			require.Equal(t, tc.want, fnValueRegistrations(t, view.Reader))
		})
	}
}
