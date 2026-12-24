//go:build !windows

package mcp

func userConfigCanonicalTarget(cands []string, dir string) (matched string, decided bool) {
	return "", false
}
