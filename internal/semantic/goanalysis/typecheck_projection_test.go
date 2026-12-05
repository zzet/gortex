package goanalysis

import (
	"context"
	"fmt"
	"go/ast"
	"go/parser"
	"go/token"
	"go/types"
	"runtime"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
	"github.com/zzet/gortex/internal/semantic"
	"golang.org/x/tools/go/packages"
)

func projectedTypecheckFixture(t testing.TB, count int) (*checkoutTypecheckState, []*packages.Package, map[string][]*ast.File) {
	t.Helper()
	const path = "example.test/p"
	var src strings.Builder
	src.WriteString("package p\ntype row struct{ Value int }\nfunc keep[T any](v T) T { return v }\n")
	for i := 0; i < count; i++ {
		fmt.Fprintf(&src, `
func f%d(v any) int {
	if r, ok := v.(row); ok { return keep(r.Value) }
	switch x := v.(type) {
	case int:
		for i := 0; i < 2; i++ { x += i }
		return x
	}
	return 0
}
`, i)
	}
	fset := token.NewFileSet()
	f, err := parser.ParseFile(fset, "p.go", src.String(), parser.SkipObjectResolution)
	require.NoError(t, err)
	st := &checkoutTypecheckState{fset: fset, sizes: types.SizesFor("gc", runtime.GOARCH)}
	return st, []*packages.Package{{ID: path, PkgPath: path, Name: "p"}}, map[string][]*ast.File{path: {f}}
}

func TestTypecheckCacheRecordsOnlyProjectedInfo(t *testing.T) {
	st, roots, src := projectedTypecheckFixture(t, 1)
	pkgs, err := st.typecheckRoots(context.Background(), roots, src, nil, nil, &semantic.CompilerCacheStats{})
	require.NoError(t, err)
	require.Len(t, pkgs, 1)
	require.Empty(t, pkgs[0].Errors)
	info := pkgs[0].TypesInfo
	require.NotEmpty(t, info.Types)
	require.NotEmpty(t, info.Defs)
	require.NotEmpty(t, info.Uses)
	require.Nil(t, info.Implicits)
	require.Nil(t, info.Instances)
	require.Nil(t, info.Scopes)
	require.Nil(t, info.Selections)
	require.Nil(t, info.FileVersions)
}

func BenchmarkTypecheckCacheProjectedInfo(b *testing.B) {
	st, roots, src := projectedTypecheckFixture(b, 256)
	ctx := context.Background()
	b.ReportAllocs()
	for b.Loop() {
		pkgs, err := st.typecheckRoots(ctx, roots, src, nil, nil, &semantic.CompilerCacheStats{})
		if err != nil || len(pkgs) != 1 || len(pkgs[0].Errors) != 0 {
			b.Fatalf("type-check failed: %v, %v", pkgs, err)
		}
	}
}
