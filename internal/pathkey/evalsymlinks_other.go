//go:build !linux && !windows

package pathkey

func noSymlinks(string) bool { return false }

func evalSymlinksPlain(string) (string, bool) { return "", false }
