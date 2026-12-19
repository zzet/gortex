//go:build !linux && !(darwin && cgo)

package main

// parentProcessCWD has no implementation on this platform; the proxy then
// keeps the handshake CWD for the whole session, as it always has.
func parentProcessCWD() string { return "" }
