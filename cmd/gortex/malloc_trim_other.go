//go:build !linux || !cgo

package main

// trimCMalloc is a no-op where malloc_trim does not exist (or without cgo).
func trimCMalloc() {}
