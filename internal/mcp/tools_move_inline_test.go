//go:build !gortex_mcp_sharded || gortex_mcp_shard2

package mcp

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/zzet/gortex/internal/graph"
)

// ---------------------------------------------------------------------------
// move_symbol
// ---------------------------------------------------------------------------

func TestMoveSymbol_SamePackage_FunctionRelocated(t *testing.T) {
	srv, dir := setupMoveInlineRepo(t, map[string]string{
		"pkga/a.go": `package pkga

// Foo is the function under test.
func Foo() int { return 42 }
`,
		"pkga/b.go": `package pkga

// existing keeps the file non-empty.
func bar() int { return 1 }
`,
	})

	result := callTool(t, srv, "move_symbol", map[string]any{
		"id":          "pkga/a.go::Foo",
		"target_file": "pkga/b.go",
	})
	require.False(t, result.IsError, "result error: %v", result.Content)
	resp := decodeFileOpsResult(t, result)
	assert.Equal(t, true, resp["same_package"])
	assert.Equal(t, "pkga", resp["target_package"])
	assert.Equal(t, float64(0), resp["references_rewritten"])

	// Foo should be gone from a.go and present in b.go.
	aBytes, err := os.ReadFile(filepath.Join(dir, "pkga/a.go"))
	require.NoError(t, err)
	bBytes, err := os.ReadFile(filepath.Join(dir, "pkga/b.go"))
	require.NoError(t, err)
	assert.NotContains(t, string(aBytes), "func Foo()")
	assert.Contains(t, string(bBytes), "func Foo() int { return 42 }")
	assert.Contains(t, string(bBytes), "// Foo is the function under test.")
}

func TestMoveSymbol_CrossPackage_RewritesThirdPartyCaller(t *testing.T) {
	srv, dir := setupMoveInlineRepo(t, map[string]string{
		"pkga/a.go": `package pkga

func Foo() int { return 42 }
`,
		"pkgb/b.go": `package pkgb
`,
		"pkgc/c.go": `package pkgc

import "example.com/movetest/pkga"

func UseFoo() int {
	return pkga.Foo()
}
`,
	})

	result := callTool(t, srv, "move_symbol", map[string]any{
		"id":          "pkga/a.go::Foo",
		"target_file": "pkgb/b.go",
	})
	require.False(t, result.IsError, "result error: %v", result.Content)
	resp := decodeFileOpsResult(t, result)
	assert.Equal(t, false, resp["same_package"])
	assert.GreaterOrEqual(t, resp["references_rewritten"], float64(1))

	cBytes, err := os.ReadFile(filepath.Join(dir, "pkgc/c.go"))
	require.NoError(t, err)
	assert.Contains(t, string(cBytes), "pkgb.Foo()", "caller's qualifier should be rewritten")
	assert.NotContains(t, string(cBytes), "pkga.Foo()", "old qualifier should be removed")
	assert.Contains(t, string(cBytes), `"example.com/movetest/pkgb"`, "new import should be present")
}

func TestMoveSymbol_CrossPackage_CallerInTarget_BecomesBare(t *testing.T) {
	srv, dir := setupMoveInlineRepo(t, map[string]string{
		"pkga/a.go": `package pkga

func Foo() int { return 42 }
`,
		"pkgb/other.go": `package pkgb

import "example.com/movetest/pkga"

func UseFoo() int {
	return pkga.Foo()
}
`,
		"pkgb/b.go": `package pkgb
`,
	})

	result := callTool(t, srv, "move_symbol", map[string]any{
		"id":          "pkga/a.go::Foo",
		"target_file": "pkgb/b.go",
	})
	require.False(t, result.IsError, "result error: %v", result.Content)

	otherBytes, err := os.ReadFile(filepath.Join(dir, "pkgb/other.go"))
	require.NoError(t, err)
	otherSrc := string(otherBytes)
	assert.Contains(t, otherSrc, "Foo()", "callsite should remain")
	assert.NotContains(t, otherSrc, "pkga.Foo()", "qualifier should be stripped")
	assert.NotContains(t, otherSrc, `"example.com/movetest/pkga"`, "import should be dropped once no other pkga usage remains")
}

func TestMoveSymbol_CrossPackage_CallerInSource_GainsImport(t *testing.T) {
	srv, dir := setupMoveInlineRepo(t, map[string]string{
		"pkga/a.go": `package pkga

func Foo() int { return 42 }
`,
		"pkga/other.go": `package pkga

func UseFoo() int {
	return Foo()
}
`,
		"pkgb/b.go": `package pkgb
`,
	})

	result := callTool(t, srv, "move_symbol", map[string]any{
		"id":          "pkga/a.go::Foo",
		"target_file": "pkgb/b.go",
	})
	require.False(t, result.IsError, "result error: %v", result.Content)

	otherBytes, err := os.ReadFile(filepath.Join(dir, "pkga/other.go"))
	require.NoError(t, err)
	otherSrc := string(otherBytes)
	assert.Contains(t, otherSrc, "pkgb.Foo()", "bare call should be qualified with new pkg")
	assert.Contains(t, otherSrc, `"example.com/movetest/pkgb"`, "new import should be added")
}

func TestMoveSymbol_TargetFileMissing_CreatesIt(t *testing.T) {
	srv, dir := setupMoveInlineRepo(t, map[string]string{
		"pkga/a.go": `package pkga

func Foo() int { return 42 }
`,
	})

	result := callTool(t, srv, "move_symbol", map[string]any{
		"id":             "pkga/a.go::Foo",
		"target_file":    "pkgb/new.go",
		"target_package": "pkgb",
	})
	require.False(t, result.IsError, "result error: %v", result.Content)

	got, err := os.ReadFile(filepath.Join(dir, "pkgb/new.go"))
	require.NoError(t, err)
	assert.Contains(t, string(got), "package pkgb")
	assert.Contains(t, string(got), "func Foo() int { return 42 }")
}

func TestMoveSymbol_DryRun_NoOnDiskChanges(t *testing.T) {
	srv, dir := setupMoveInlineRepo(t, map[string]string{
		"pkga/a.go": `package pkga

func Foo() int { return 42 }
`,
		"pkga/b.go": `package pkga

func keep() int { return 1 }
`,
	})

	origA, _ := os.ReadFile(filepath.Join(dir, "pkga/a.go"))
	origB, _ := os.ReadFile(filepath.Join(dir, "pkga/b.go"))

	result := callTool(t, srv, "move_symbol", map[string]any{
		"id":          "pkga/a.go::Foo",
		"target_file": "pkga/b.go",
		"dry_run":     true,
	})
	require.False(t, result.IsError)
	resp := decodeFileOpsResult(t, result)
	assert.Equal(t, true, resp["dry_run"])

	postA, _ := os.ReadFile(filepath.Join(dir, "pkga/a.go"))
	postB, _ := os.ReadFile(filepath.Join(dir, "pkga/b.go"))
	assert.Equal(t, string(origA), string(postA), "dry run must not write the source file")
	assert.Equal(t, string(origB), string(postB), "dry run must not write the target file")
}

func TestMoveSymbol_UnsupportedLanguage(t *testing.T) {
	srv, dir := setupMoveInlineRepo(t, map[string]string{
		"py/foo.py": `def Foo():
    return 42
`,
	})
	// The Python file may not be indexed in this minimal harness; synthesise
	// a Python node directly so the language gate is exercised.
	g := srv.engineFor(t.Context()).Reader()
	_ = g
	// Insert a fake Python symbol directly into the graph.
	pyNode := &graph.Node{
		ID:        "py/foo.py::Foo",
		Kind:      graph.KindFunction,
		Name:      "Foo",
		FilePath:  "py/foo.py",
		StartLine: 1,
		EndLine:   2,
		Language:  "python",
	}
	srv.graph.AddNode(pyNode)
	_ = dir

	result := callTool(t, srv, "move_symbol", map[string]any{
		"id":          "py/foo.py::Foo",
		"target_file": "py/bar.py",
	})
	require.True(t, result.IsError)
	body := mustErrText(t, result)
	assert.Contains(t, body, "unsupported language")
}

// ---------------------------------------------------------------------------
// inline_symbol
// ---------------------------------------------------------------------------

func TestInlineSymbol_TrivialAccessor(t *testing.T) {
	srv, dir := setupMoveInlineRepo(t, map[string]string{
		"pkg/types.go": `package pkg

type S struct {
	X int
}
`,
		"pkg/accessor.go": `package pkg

func GetX(s *S) int { return s.X }
`,
		"pkg/caller.go": `package pkg

func use() int {
	s := &S{X: 3}
	return GetX(s)
}
`,
	})

	result := callTool(t, srv, "inline_symbol", map[string]any{
		"id": "pkg/accessor.go::GetX",
	})
	require.False(t, result.IsError, "result error: %v", result.Content)
	resp := decodeFileOpsResult(t, result)
	assert.GreaterOrEqual(t, resp["callsites_inlined"], float64(1))
	assert.Equal(t, true, resp["callee_deleted"])

	callerBytes, err := os.ReadFile(filepath.Join(dir, "pkg/caller.go"))
	require.NoError(t, err)
	assert.Contains(t, string(callerBytes), "s.X", "callsite should be replaced with body")
	assert.NotContains(t, string(callerBytes), "GetX(s)", "old call should be gone")

	accessorBytes, err := os.ReadFile(filepath.Join(dir, "pkg/accessor.go"))
	require.NoError(t, err)
	assert.NotContains(t, string(accessorBytes), "func GetX", "callee should be deleted")
}

func TestInlineSymbol_TwoCallsites_BothRewritten(t *testing.T) {
	srv, dir := setupMoveInlineRepo(t, map[string]string{
		"pkg/accessor.go": `package pkg

func Double(x int) int { return x + x }
`,
		"pkg/use.go": `package pkg

func a() int { return Double(2) }
func b() int { return Double(5) }
`,
	})

	result := callTool(t, srv, "inline_symbol", map[string]any{
		"id":           "pkg/accessor.go::Double",
		"delete_after": true,
	})
	require.False(t, result.IsError, "result error: %v", result.Content)
	resp := decodeFileOpsResult(t, result)
	assert.Equal(t, float64(2), resp["callsites_inlined"])

	body, err := os.ReadFile(filepath.Join(dir, "pkg/use.go"))
	require.NoError(t, err)
	src := string(body)
	assert.Contains(t, src, "2 + 2")
	assert.Contains(t, src, "5 + 5")
	assert.NotContains(t, src, "Double(")
}

func TestInlineSymbol_ArgumentSubstitution(t *testing.T) {
	srv, dir := setupMoveInlineRepo(t, map[string]string{
		"pkg/add.go": `package pkg

func Add(a, b int) int { return a + b }
`,
		"pkg/use.go": `package pkg

func f(x, y int) int { return Add(x, y) }
`,
	})

	result := callTool(t, srv, "inline_symbol", map[string]any{
		"id": "pkg/add.go::Add",
	})
	require.False(t, result.IsError)
	body, _ := os.ReadFile(filepath.Join(dir, "pkg/use.go"))
	assert.Contains(t, string(body), "x + y")
}

func TestInlineSymbol_SideEffectArgRefuses(t *testing.T) {
	srv, _ := setupMoveInlineRepo(t, map[string]string{
		"pkg/sq.go": `package pkg

func Square(x int) int { return x * x }

func rand() int { return 7 }

func use() int { return Square(rand()) }
`,
	})

	result := callTool(t, srv, "inline_symbol", map[string]any{
		"id": "pkg/sq.go::Square",
	})
	// The tool returns status=refused with refusals[]. We accept either
	// IsError true (with refusal text) or status=refused on a JSON body.
	if result.IsError {
		body := mustErrText(t, result)
		assert.True(t, strings.Contains(body, "refus") || strings.Contains(body, "side effects"),
			"expected refusal mention, got %q", body)
	} else {
		resp := decodeFileOpsResult(t, result)
		assert.Equal(t, "refused", resp["status"])
		refusals, ok := resp["refusals"].([]any)
		require.True(t, ok, "refusals should be a list")
		require.NotEmpty(t, refusals)
	}
}

func TestInlineSymbol_DeleteAfterFalse_KeepsCallee(t *testing.T) {
	srv, dir := setupMoveInlineRepo(t, map[string]string{
		"pkg/sq.go": `package pkg

func GetX(s *Box) int { return s.X }
`,
		"pkg/types.go": `package pkg

type Box struct {
	X int
}
`,
		"pkg/use.go": `package pkg

func u() int { b := &Box{X: 9}; return GetX(b) }
`,
	})

	result := callTool(t, srv, "inline_symbol", map[string]any{
		"id":           "pkg/sq.go::GetX",
		"delete_after": false,
	})
	require.False(t, result.IsError, "result error: %v", result.Content)
	resp := decodeFileOpsResult(t, result)
	assert.Equal(t, false, resp["callee_deleted"])

	sq, _ := os.ReadFile(filepath.Join(dir, "pkg/sq.go"))
	assert.Contains(t, string(sq), "func GetX", "callee should remain when delete_after=false")
	use, _ := os.ReadFile(filepath.Join(dir, "pkg/use.go"))
	assert.Contains(t, string(use), "b.X", "callsite should still be rewritten")
}

func TestInlineSymbol_RefusesDefer(t *testing.T) {
	srv, _ := setupMoveInlineRepo(t, map[string]string{
		"pkg/d.go": `package pkg

import "fmt"

func WithDefer() int {
	defer fmt.Println("done")
	return 1
}

func use() int { return WithDefer() }
`,
	})

	result := callTool(t, srv, "inline_symbol", map[string]any{
		"id": "pkg/d.go::WithDefer",
	})
	require.True(t, result.IsError, "defer-bearing callees must be refused")
	body := mustErrText(t, result)
	assert.True(t,
		strings.Contains(body, "defer") || strings.Contains(body, "single statement"),
		"expected reason mentioning defer or single-statement constraint, got %q", body)
}

func TestInlineSymbol_RefusesMultipleReturns(t *testing.T) {
	srv, _ := setupMoveInlineRepo(t, map[string]string{
		"pkg/m.go": `package pkg

func TwoReturns() (int, int) { return 1, 2 }

func use() (int, int) { return TwoReturns() }
`,
	})

	result := callTool(t, srv, "inline_symbol", map[string]any{
		"id": "pkg/m.go::TwoReturns",
	})
	require.True(t, result.IsError)
	body := mustErrText(t, result)
	assert.True(t,
		strings.Contains(body, "multiple return values") || strings.Contains(body, "single"),
		"expected multi-return refusal, got %q", body)
}

func TestInlineSymbol_UnsupportedLanguage(t *testing.T) {
	srv, _ := setupMoveInlineRepo(t, map[string]string{
		"py/foo.py": `def Foo(): return 1
`,
	})
	pyNode := &graph.Node{
		ID:        "py/foo.py::Foo",
		Kind:      graph.KindFunction,
		Name:      "Foo",
		FilePath:  "py/foo.py",
		StartLine: 1,
		EndLine:   1,
		Language:  "python",
	}
	srv.graph.AddNode(pyNode)

	result := callTool(t, srv, "inline_symbol", map[string]any{
		"id": "py/foo.py::Foo",
	})
	require.True(t, result.IsError)
	body := mustErrText(t, result)
	assert.Contains(t, body, "unsupported language")
}

func TestInlineSymbol_SubstitutesOnlyParameterReferences(t *testing.T) {
	cases := []struct {
		name, decls, caller, want string
	}{
		{
			name:   "selector field in statement",
			decls:  "type box struct{ val int }\n\nvar p box\n\nfunc target(val int) { p.val = val }",
			caller: "func use() { target(3) }",
			want:   "func use() { p.val = 3 }",
		},
		{
			name:   "selector field in returned expression",
			decls:  "type box struct{ val int }\n\nvar p box\n\nfunc target(val int) int { return p.val + val }",
			caller: "func use() int { return target(3) }",
			want:   "func use() int { return (p.val + 3) }",
		},
		{
			name:   "struct literal key",
			decls:  "type box struct{ val int }\n\nvar p box\n\nfunc target(val int) { p = box{val: val} }",
			caller: "func use() { target(3) }",
			want:   "func use() { p = box{val: 3} }",
		},
		{
			name:   "map literal key and index",
			decls:  "type table map[int]int\n\nvar m table\n\nfunc target(k int) { m = table{k: m[k]} }",
			caller: "func use() { target(3) }",
			want:   "func use() { m = table{3: m[3]} }",
		},
		{
			name:   "shadowed name",
			decls:  "var n int\n\nfunc target(i int) {\n\tfor i := 0; i < 2; i++ {\n\t\tn += i\n\t}\n}",
			caller: "func use() { target(3) }",
			want:   "for i := 0; i < 2; i++ {",
		},
		{
			name:   "argument precedence in statement",
			decls:  "var n int\n\nfunc target(x int) { n = x * 2 }",
			caller: "func use(a, b int) { target(a + b) }",
			want:   "n = (a + b) * 2",
		},
		{
			name:   "argument precedence in returned parameter",
			decls:  "func target(x int) int { return x }",
			caller: "func use(a, b int) int { return target(a+b) * 2 }",
			want:   "return (a + b) * 2",
		},
		{
			name:   "blank parameter",
			decls:  "func target(_ int, x int) { _ = x }",
			caller: "func use() { target(3, 4) }",
			want:   "func use() { _ = 4 }",
		},
		{
			name:   "fresh allocation used once",
			decls:  "type node struct{ next *node }\n\nvar head *node\n\nfunc target(n *node) { head = n }",
			caller: "func use() { target(&node{}) }",
			want:   "func use() { head = (&node{}) }",
		},
		{
			name:   "file without comments",
			decls:  "var n int\n\nfunc target(x int) { n = x }",
			caller: "func use() { target(3) }",
			want:   "package pkg\n\nfunc use() { n = 3 }",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			srv, dir := setupMoveInlineRepo(t, map[string]string{
				"pkg/target.go": "package pkg\n\n" + tc.decls + "\n",
				"pkg/use.go":    "package pkg\n\n" + tc.caller + "\n",
			})

			result := callTool(t, srv, "inline_symbol", map[string]any{"id": "pkg/target.go::target"})
			require.False(t, result.IsError, "result error: %v", result.Content)
			assert.Equal(t, "applied", decodeFileOpsResult(t, result)["status"])

			body, err := os.ReadFile(filepath.Join(dir, "pkg/use.go"))
			require.NoError(t, err)
			assert.Contains(t, string(body), tc.want)
			assert.NotContains(t, string(body), "gortex-inline-marker")
		})
	}
}

func TestInlineSymbol_RefusalLeavesEveryFileUnchanged(t *testing.T) {
	cases := []struct {
		name, decls, caller string
	}{
		{
			name:   "channel receive argument",
			decls:  "func target(x int) int { return x + x }",
			caller: "func use(ch chan int) int { return target(<-ch) }",
		},
		{
			name:   "repeated fresh allocation argument",
			decls:  "type node struct{ next *node }\n\nfunc target(n *node) { n.next = n }",
			caller: "func use() { target(&node{}) }",
		},
		{
			name:   "repeated named map literal",
			decls:  "type table map[int]int\n\nvar a, b table\n\nfunc target(t table) { a, b = t, t }",
			caller: "func use() { target(table{}) }",
		},
		{
			name:   "allocation used in a loop",
			decls:  "type node struct{}\n\nvar all [2]*node\n\nfunc target(n *node) {\n\tfor i := range all {\n\t\tall[i] = n\n\t}\n}",
			caller: "func use() { target(&node{}) }",
		},
		{
			name:   "deferred call with a result",
			decls:  "func other(x int) int { return x }\n\nfunc target(x int) int { return other(x) }",
			caller: "func use() { defer target(3) }",
		},
		{
			name:   "go call without a result",
			decls:  "var n int\n\nfunc target(x int) { n = x }",
			caller: "func use() { go target(3) }",
		},
		{
			name:   "body assigns to its parameter",
			decls:  "var n int\n\nfunc target(x int) {\n\tfor x > 0 {\n\t\tx--\n\t}\n}",
			caller: "func use(a int) int { target(a); return a }",
		},
		{
			name:   "argument named like a local of the body",
			decls:  "var n int\n\nfunc target(x int) {\n\tfor i := 0; i < 2; i++ {\n\t\tn += x\n\t}\n}",
			caller: "func use(i int) { target(i) }",
		},
		{
			name:   "body returns early",
			decls:  "var n int\n\nfunc target(x int) {\n\tif x > 0 {\n\t\treturn\n\t}\n}",
			caller: "func use(a int) { target(a); n++ }",
		},
		{
			name:   "rewritten file does not parse",
			decls:  "type box struct{ val int }\n\nvar p box\n\nvar n int\n\nfunc target(b box) {\n\tif b == p {\n\t\tn++\n\t}\n}",
			caller: "func use() { target(box{}) }",
		},
		{
			name:   "key of an unresolved literal type",
			decls:  "import \"net/url\"\n\nvar u url.URL\n\nfunc target(Path string) { u = url.URL{Path: Path} }",
			caller: "func use() { target(\"a\") }",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			files := map[string]string{
				"pkg/target.go": "package pkg\n\n" + tc.decls + "\n",
				"pkg/use.go":    "package pkg\n\n" + tc.caller + "\n",
			}
			srv, dir := setupMoveInlineRepo(t, files)

			result := callTool(t, srv, "inline_symbol", map[string]any{"id": "pkg/target.go::target"})
			if !result.IsError {
				assert.Equal(t, "refused", decodeFileOpsResult(t, result)["status"])
			}

			for name, want := range files {
				body, err := os.ReadFile(filepath.Join(dir, name))
				require.NoError(t, err)
				assert.Equal(t, want, string(body), name)
			}
		})
	}
}
