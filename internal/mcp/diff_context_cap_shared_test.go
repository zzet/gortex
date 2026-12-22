package mcp

import (
	"fmt"
	"testing"
)

// manyEditedFunctionsRepo commits files functions, one per file, each with a
// parameter and a local, then edits every one of them on the signature line
// and the local's line, so the diff overlaps the function, its parameter and
// its local.
func manyEditedFunctionsRepo(t *testing.T, files int) string {
	t.Helper()
	dir, run, write := initDiffBudgetRepo(t)
	src := func(i, factor int, note string) string {
		return fmt.Sprintf("package pkg\n\nfunc Quote%02d(units int) int {%s\n\tbase := units * %d\n\treturn base + 1\n}\n", i, note, factor)
	}
	for i := range files {
		write(fmt.Sprintf("pkg/quote%02d.go", i), src(i, 100, ""))
	}
	run("add", ".")
	run("commit", "-m", "base")
	run("tag", "base-ref")
	for i := range files {
		write(fmt.Sprintf("pkg/quote%02d.go", i), src(i, 101, " // revised"))
	}
	run("add", ".")
	run("commit", "-m", "change")
	return dir
}
