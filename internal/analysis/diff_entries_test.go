package analysis

import (
	"os"
	"os/exec"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/zzet/gortex/internal/graph"
)

func diffEntriesRepo(t *testing.T) (dir string, git func(...string), write func(rel, body string)) {
	t.Helper()
	dir = t.TempDir()
	git = func(args ...string) {
		t.Helper()
		out, err := exec.Command("git", append([]string{"-C", dir, "-c", "user.name=t", "-c", "user.email=t@t.test"}, args...)...).CombinedOutput()
		require.NoError(t, err, "git %v: %s", args, out)
	}
	write = func(rel, body string) {
		t.Helper()
		require.NoError(t, os.WriteFile(filepath.Join(dir, rel), []byte(body), 0o600))
	}
	git("init", "-b", "main")
	git("config", "core.autocrlf", "false")
	write("keep.go", "package p\n")
	write("moved.go", "package p\n\nfunc Moved() {}\n")
	write("gone name.go", "package p\n\nfunc Gone() {}\n")
	git("add", ".")
	git("commit", "-m", "base")
	return dir, git, write
}

func TestGitDiffEntriesListsBothSidesOfARename(t *testing.T) {
	dir, git, write := diffEntriesRepo(t)
	git("mv", "moved.go", "now.go")
	git("rm", "gone name.go")
	write("keep.go", "package p\n\nfunc Added() {}\n")

	entries, err := GitDiffEntries(t.Context(), dir, "all", "")
	require.NoError(t, err)
	got := map[string]DiffEntry{}
	for _, e := range entries {
		got[e.Path] = e
		require.True(t, e.Portable())
	}
	require.Len(t, got, 4)
	require.EqualValues(t, 'D', got["moved.go"].Status)
	require.EqualValues(t, 'A', got["now.go"].Status)
	require.EqualValues(t, 'D', got["gone name.go"].Status)
	require.EqualValues(t, 'M', got["keep.go"].Status)

	staged, err := GitDiffEntries(t.Context(), dir, "staged", "")
	require.NoError(t, err)
	require.Len(t, staged, 3)
	require.Equal(t, got["moved.go"].OldOID, got["now.go"].NewOID, "content is named by its object")

	missing := "1111111111111111111111111111111111111111"
	oids := []string{got["gone name.go"].OldOID, missing, got["keep.go"].OldOID}
	var contents []string
	gone := "package p\n\nfunc Gone() {}\n"
	// The limit holds either blob but not both, which takes two reads.
	require.NoError(t, ReadGitBlobs(t.Context(), dir, oids, int64(len(gone)), func(i int, content []byte) {
		require.Len(t, contents, i)
		require.Equal(t, i == 1, content == nil)
		contents = append(contents, string(content))
	}))
	require.Equal(t, []string{gone, "", "package p\n"}, contents)

	var read []bool
	require.NoError(t, ReadGitBlobs(t.Context(), dir, oids, int64(len(gone)-1), func(_ int, content []byte) {
		read = append(read, content != nil)
	}))
	require.Equal(t, []bool{false, false, true}, read, "a blob over the limit is not read")

	_, err = parseRawDiff("not a record\x00path\x00")
	require.Error(t, err)
}

func TestGitDiffEndpointsKeepTheMergeBase(t *testing.T) {
	dir, git, _ := diffEntriesRepo(t)
	git("switch", "-c", "work")
	git("commit", "--allow-empty", "-m", "work")
	head, base, err := GitDiffEndpoints(t.Context(), dir, "compare", "main")
	require.NoError(t, err)
	require.NotEqual(t, head, base)
	git("switch", "main")
	git("commit", "--allow-empty", "-m", "main moves on")
	git("switch", "work")
	head2, base2, err := GitDiffEndpoints(t.Context(), dir, "compare", "main")
	require.NoError(t, err)
	require.Equal(t, [2]string{head, base}, [2]string{head2, base2})
	_, base, err = GitDiffEndpoints(t.Context(), dir, "all", "")
	require.NoError(t, err)
	require.Empty(t, base)
	_, _, err = GitDiffEndpoints(t.Context(), dir, "compare", "--output=x")
	require.Error(t, err)
}

func TestDiffResultNarrow(t *testing.T) {
	dir, _, write := diffEntriesRepo(t)
	write("keep.go", "package p\n\nfunc A() {}\n")
	write("moved.go", "package p\n\nfunc Moved() { _ = 1 }\n")
	full, err := MapGitWorktreeChangesContext(t.Context(), nil, dir, "", "unstaged", "")
	require.NoError(t, err)
	require.Len(t, full.FileChanges, 2)
	hunks := len(full.Hunks)

	narrow := full.Narrow(map[string]bool{"keep.go": true, "gone name.go": true},
		[]FileChange{{Path: "gone name.go", Kind: FileModified}})
	require.Equal(t, []string{"gone name.go", "keep.go"}, narrow.ChangedFiles)
	require.Len(t, narrow.FileChanges, 2)
	for _, h := range narrow.Hunks {
		require.NotEqual(t, "moved.go", h.FilePath)
	}
	require.Len(t, full.Hunks, hunks, "the whole diff is left as it was")
	require.Empty(t, full.Narrow(map[string]bool{}, nil).ChangedFiles)
}

func TestCompareSignatureRustMultiline(t *testing.T) {
	g, id := indexedRustCallee(t, "fn map<T: Clone>(input: Vec<T>) {}", "map")
	n := g.GetNode(id)
	const proposed = `fn map<T: // bound
    Clone>(input: Vec<T>, // first
    fallback: T)`
	require.Equal(t, SignatureDifferent, CompareSignature(g, n, proposed))
	require.Equal(t, SignatureParameters, CompareSignature(g, n, "fn map<T: Clone>(// first\n    input: Vec<T>)"))
	n.Meta["signature"] = `fn map(input: Tag<{"a  b"}>)`
	require.Equal(t, SignatureDifferent, CompareSignature(g, n, `fn map(input: Tag<{"a b"}>)`))
}

func TestCompareSignature(t *testing.T) {
	g := graph.New()
	node := func(signature string) *graph.Node {
		return &graph.Node{ID: "a.go::F", Name: "F", Kind: graph.KindFunction, FilePath: "a.go", Language: "go",
			Meta: map[string]any{"signature": signature}}
	}
	for _, tc := range []struct {
		indexed, proposed string
		want              SignatureMatch
	}{
		{"func F(a int) error", "func  F(a int)  error", SignatureSame},
		{"func F(a int) error", "func F(a int) string", SignatureParameters},
		{"func F(a int) error", "func F(a int, b string) error", SignatureDifferent},
		{"", "func F()", SignatureUnknown},
	} {
		require.Equal(t, tc.want, CompareSignature(g, node(tc.indexed), tc.proposed), "%s against %s", tc.proposed, tc.indexed)
	}
	require.True(t, SameParameters(g, node("func (a *A) F(x int)"), node("func (b B) F(y int) error")), "receivers may differ")
	require.False(t, SameParameters(g, node("func F(a int)"), node("func F(a string)")))
	require.False(t, SameParameters(g, node(""), node("func F()")), "a missing signature is not an empty one")
}
