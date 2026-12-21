//go:build !linux

package pathkey

func noSymlinks(string) bool { return false }
