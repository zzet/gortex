//go:build linux && cgo

package main

/*
#include <stdlib.h> // defines __GLIBC__ on glibc
#ifdef __GLIBC__
#include <malloc.h>
#endif

static void gortex_malloc_trim(void) {
#ifdef __GLIBC__
	malloc_trim(0);
#endif
}
*/
import "C"

import gortexmcp "github.com/zzet/gortex/internal/mcp"

// glibc keeps freed chunks in its arenas, so the cgo side of the process
// (tree-sitter's parse buffers) can stay resident after a burst. SQLite is
// not affected: the pure-Go driver allocates outside the C heap. The trim
// runs in the memory release's quiet window, never beside a tool call or
// background job that is still running. Other C libraries (musl) have no
// malloc_trim, so the call compiles to nothing there.
func init() {
	gortexmcp.SetCHeapTrimmer(func() { C.gortex_malloc_trim() })
}
