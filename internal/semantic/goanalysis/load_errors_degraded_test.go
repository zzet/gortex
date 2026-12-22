package goanalysis

import (
	"fmt"
	"go/token"
	"go/types"
	"path/filepath"
	"strings"
	"testing"
	"unicode/utf8"

	"github.com/stretchr/testify/require"
	"go.uber.org/zap"
	"golang.org/x/tools/go/packages"

	"github.com/zzet/gortex/internal/graph"
	"github.com/zzet/gortex/internal/graph/store_sqlite"
	"github.com/zzet/gortex/internal/semantic"
)

// enrichOffline runs EnrichRepo on a module fixture offline: no proxy, an
// empty module cache, and -mod=mod, so a module no requirement provides is a
// load error rather than a vendor or read-only refusal.
func enrichOffline(t *testing.T, root string, includeTest bool, nodes []*graph.Node, edges []*graph.Edge) *semantic.EnrichResult {
	t.Helper()
	t.Setenv("GOPROXY", "off")
	t.Setenv("GOFLAGS", "-mod=mod")
	t.Setenv("GOMODCACHE", t.TempDir())
	store, err := store_sqlite.Open(filepath.Join(t.TempDir(), "graph.sqlite"))
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, store.Close()) })
	store.AddBatch(nodes, edges)
	provider := NewProvider(ModeTypeCheck, includeTest, zap.NewNop())
	t.Cleanup(func() { require.NoError(t, provider.Close()) })
	res, err := provider.EnrichRepo(store, "", root)
	require.NoError(t, err)
	return res
}

// A package whose import no required module provides fails to load. The
// pass still enriches the package that loaded, but it reports itself
// degraded, naming the failed package and the counts.
func TestEnrichDegradedOnPackageLoadErrors(t *testing.T) {
	root := resolvedTempDir(t)
	writeGoMod(t, root, "example.com/broken")
	writeFile(t, root, "a/a.go", "package a\n\nimport \"example.com/missing/pkg\"\n\nfunc A() { pkg.Do() }\n")
	writeFile(t, root, "b/b.go", "package b\n\nfunc B() {\n\tC()\n}\n\nfunc C() {}\n")

	res := enrichOffline(t, root, false, []*graph.Node{
		{ID: "b/b.go::B", Kind: graph.KindFunction, Name: "B", FilePath: "b/b.go", StartLine: 3, EndLine: 5, Language: "go"},
		{ID: "b/b.go::C", Kind: graph.KindFunction, Name: "C", FilePath: "b/b.go", StartLine: 7, EndLine: 7, Language: "go"},
		{ID: "b/b.go", Kind: graph.KindFile, Name: "b.go", FilePath: "b/b.go", Language: "go"},
	}, []*graph.Edge{{
		From: "b/b.go::B", To: "unresolved::C", Kind: graph.EdgeCalls,
		FilePath: "b/b.go", Line: 4, Confidence: 0.25, ConfidenceLabel: "HEURISTIC",
	}})

	require.True(t, res.Degraded, "a pass with packages that failed to load must report degraded")
	require.Contains(t, res.DegradedReason, "go/packages: 1 of 2 packages failed to load (example.com/broken/a): ")
	require.Contains(t, res.DegradedReason, "example.com/missing/pkg")
	require.Contains(t, res.DegradedReason, "): a/a.go:3:8: ", "the first error's position is relative to the repository root")
	require.NotContains(t, res.DegradedReason, root)
	require.Positive(t, res.EdgesConfirmed+res.EdgesAdded, "the loadable package's call must still land")
}

// Soft type errors (an unused import) leave a load whole; a hard type error
// in user code (an undefined name) does not, nor does an error only the
// compiler reports (go list's echo is then the only hard error). The reason
// holds one clean line.
func TestEnrichDegradedOnlyOnHardTypeErrors(t *testing.T) {
	for _, tc := range []struct {
		name, src, reason string // reason "" means not degraded
	}{
		{"unused import", "package soft\n\nimport \"fmt\"\n\nfunc F() {}\n", ""},
		{"undefined name", "package soft\n\nfunc F() { undefinedName() }\n",
			"go/packages: 1 of 1 packages failed to load (example.com/soft): f.go:3:12: undefined: undefinedName; compiler links in their files may be missing"},
		{"compiler only", "package soft\n\n//go:linkname nanotime runtime.nanotime\nfunc nanotime() int64\n\nfunc F() int64 { return nanotime() }\n",
			"go/packages: 1 of 1 packages failed to load (example.com/soft): f.go:3:3: //go:linkname only allowed in Go files that import \"unsafe\"; compiler links in their files may be missing"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			root := resolvedTempDir(t)
			writeGoMod(t, root, "example.com/soft")
			writeFile(t, root, "f.go", tc.src)
			res := enrichOffline(t, root, false, nil, nil)
			require.Equal(t, tc.reason != "", res.Degraded, res.DegradedReason)
			require.Equal(t, tc.reason, res.DegradedReason)
		})
	}
}

// With tests loaded, a package and its test variant share a path: the
// package counts once among the failed and the loaded ones.
func TestEnrichDegradedCountsPackagesNotTestVariants(t *testing.T) {
	root := resolvedTempDir(t)
	writeGoMod(t, root, "example.com/tests")
	writeFile(t, root, "p.go", "package p\n\nfunc F() { undefinedName() }\n")
	writeFile(t, root, "p_test.go", "package p\n\nimport \"testing\"\n\nfunc TestF(t *testing.T) { F() }\n")
	res := enrichOffline(t, root, true, nil, nil)
	require.Equal(t, "go/packages: 1 of 2 packages failed to load (example.com/tests): p.go:3:12: undefined: undefinedName; compiler links in their files may be missing", res.DegradedReason)
}

// The reason's error line: one line in slash form, relative to the
// repository root wherever the root appears, a go list position joined to
// the module directory below the root, a compiler echo's first line that is
// not a soft error's, and at most 200 bytes cut on a rune boundary. Each case
// names its path separator, so every case runs the same on every OS.
func TestDegradedReasonLine(t *testing.T) {
	fset := token.NewFileSet()
	file := fset.AddFile("/repo/backend/x.go", -1, 100)
	file.SetLines([]int{0, 20})
	unused := types.Error{Fset: fset, Pos: file.Pos(0), Msg: "\"fmt\" imported and not used", Soft: true}
	for _, tc := range []struct {
		name, loadDir string
		pkg           *packages.Package
		want          string
	}{
		{"absolute in-root position and path", "/repo", &packages.Package{Errors: []packages.Error{{Kind: packages.TypeError, Pos: "/repo/x/x.go:2:3", Msg: "could not import z (open /repo/z/go.mod)\nsecond line"}}},
			"x/x.go:2:3: could not import z (open z/go.mod)"},
		{"list position below the root", "/repo/backend", &packages.Package{Errors: []packages.Error{{Kind: packages.ListError, Pos: "a/a.go:3:8", Msg: "no required module provides package m; to add it:\n\tgo get m"}}},
			"backend/a/a.go:3:8: no required module provides package m; to add it:"},
		{"compiler echo below the root", "/repo/backend", &packages.Package{TypeErrors: []types.Error{unused}, Errors: []packages.Error{
			{Kind: packages.ListError, Msg: "# example.com/x\n./x.go:1:1: \"fmt\" imported and not used\n./x.go:2:2: missing function body"},
			{Kind: packages.TypeError, Pos: "/repo/backend/x.go:1:1", Msg: "\"fmt\" imported and not used"},
		}}, "backend/x.go:2:2: missing function body"},
		{"cut on a rune boundary", "/repo", &packages.Package{Errors: []packages.Error{{Kind: packages.ListError, Pos: "-", Msg: "x" + strings.Repeat("é", 150)}}},
			"x" + strings.Repeat("é", 99)},
		{"windows list position below the root", `C:\repo\backend`, &packages.Package{Errors: []packages.Error{{Kind: packages.ListError, Pos: `a\a.go:3:8`, Msg: "no required module provides package m; to add it:"}}},
			"backend/a/a.go:3:8: no required module provides package m; to add it:"},
		{"windows compiler echo", `C:\repo`, &packages.Package{Errors: []packages.Error{{Kind: packages.ListError, Msg: "# example.com/x\n.\\x.go:2:2: missing function body"}}},
			"x.go:2:2: missing function body"},
		{"windows absolute in-root position and path", `C:\repo`, &packages.Package{Errors: []packages.Error{{Kind: packages.TypeError, Pos: `C:\repo\x\x.go:2:3`, Msg: `could not import z (open C:\repo\z\go.mod)`}}},
			"x/x.go:2:3: could not import z (open z/go.mod)"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			root, sep := "/repo", '/'
			if strings.HasPrefix(tc.loadDir, `C:\`) { // a Windows case
				root, sep = `C:\repo`, '\\'
			}
			tc.pkg.ID, tc.pkg.PkgPath = "example.com/x", "example.com/x"
			got := classifyLoadErrors([]*packages.Package{tc.pkg}).degradedReason(root, tc.loadDir, sep)
			require.True(t, utf8.ValidString(got))
			require.Equal(t, "go/packages: 1 of 1 packages failed to load (example.com/x): "+tc.want+"; compiler links in their files may be missing", got)
		})
	}
}

// The reason names at most five failed packages, sorted, says more failed,
// and shows the first named package's error.
func TestDegradedReasonCapsFailedPackages(t *testing.T) {
	var pkgs []*packages.Package
	for _, n := range []int{7, 3, 6, 1, 5, 2, 4} {
		path := fmt.Sprintf("example.com/many/p%d", n)
		pkgs = append(pkgs, &packages.Package{ID: path, PkgPath: path, Errors: []packages.Error{{Pos: path + ".go:1:1", Msg: "canned", Kind: packages.ListError}}})
	}
	pkgs = append(pkgs, &packages.Package{ID: "example.com/many", PkgPath: "example.com/many"})
	got := classifyLoadErrors(pkgs).degradedReason("/repo", "/repo", '/')
	require.Equal(t, "go/packages: 7 of 8 packages failed to load (example.com/many/p1, example.com/many/p2, example.com/many/p3, example.com/many/p4, example.com/many/p5, ...): example.com/many/p1.go:1:1: canned; compiler links in their files may be missing", got)
}
