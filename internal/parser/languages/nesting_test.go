package languages

import (
	"os"
	"os/exec"
	"runtime/debug"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/zzet/gortex/internal/parser"
	"github.com/zzet/gortex/internal/parser/tsitter"
)

// TestNestingLimit runs in a process of its own, because a stack that grows too
// large ends the process. The child allows 64 MB instead of Go's 1 GB, so
// small files are enough and every walker has to stay far below the real end.
func TestNestingLimit(t *testing.T) {
	const child = "GORTEX_TEST_NESTING_CHILD"
	if os.Getenv(child) == "" {
		cmd := exec.Command(os.Args[0], "-test.run=^TestNestingLimit$", "-test.v")
		cmd.Env = append(os.Environ(), child+"=1")
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("child: %v\n%.4000s", err, out)
		}
		return
	}
	debug.SetMaxStack(64 << 20)

	nest := func(before, open, end, after string, n int) string {
		return before + strings.Repeat(open, n) + strings.Repeat(end, n) + after
	}
	for _, tc := range []struct {
		file, src string
		ex        parser.Extractor
	}{
		{"deep.kt", nest("fun f() { ", "if (a) { ", "} ", "}\n", 60_000), NewKotlinExtractor()},
		{"deep.rb", nest("def f\n", "if a\n", "end\n", "end\n", 60_000), NewRubyExtractor()},
	} {
		_, err := tc.ex.Extract(tc.file, []byte(tc.src))
		require.ErrorIs(t, err, tsitter.ErrTooDeep, tc.file)
	}

	// A long chain is one level per term, but it is not nested.
	chain := strings.Repeat(`"a" + `, 20_000) + `"a"`
	for _, tc := range []struct {
		file, src string
		ex        parser.Extractor
	}{
		{"chain.go", "package p\n\nvar x = " + chain + "\n\nfunc Keep() {}\n", NewGoExtractor()},
		{"chain.js", "const x = " + chain + ";\nfunction Keep() {}\n", NewJavaScriptExtractor()},
		{"chain.kt", "val x = " + chain + "\nfun Keep() {}\n", NewKotlinExtractor()},
		{"chain.rb", "x = " + chain + "\nclass Keep\nend\n", NewRubyExtractor()},
	} {
		res, err := tc.ex.Extract(tc.file, []byte(tc.src))
		require.NoError(t, err, tc.file)
		var names []string
		for _, n := range res.Nodes {
			names = append(names, n.Name)
		}
		require.Contains(t, names, "Keep", tc.file)
	}
}
