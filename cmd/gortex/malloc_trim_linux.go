//go:build linux && cgo

package main

/*
#include <malloc.h>
*/
import "C"

// trimCMalloc hands free glibc arena chunks back to the OS. The C side of
// the process (tree-sitter and SQLite) allocates through malloc, and glibc
// keeps freed chunks in its arenas: measured on a busy daemon, RSS stayed
// ~400 MB above the live set until a trim. Cheap (a few ms), so it runs at
// burst boundaries only, next to the Go-side release.
func trimCMalloc() {
	C.malloc_trim(0)
}
