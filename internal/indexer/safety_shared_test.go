package indexer

import (
	"os"
	"path/filepath"
	"testing"
)

// setFakeHome points os.UserHomeDir at a directory nested a few levels inside
// a fresh temp dir and returns (base, home). Not parallel-safe: HOME is
// process-global.
func setFakeHome(t *testing.T) (base, home string) {
	t.Helper()
	base = t.TempDir()
	home = filepath.Join(base, "volume", "users", "me")
	if err := os.MkdirAll(home, 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home)
	pinAccountHome(t, home)
	return base, home
}

// pinAccountHome replaces the account-home lookup for one test, so the
// broad-root rules never compare against the developer's real home
// directory. Not parallel-safe.
func pinAccountHome(t *testing.T, home string) {
	t.Helper()
	prev := accountHomeDir
	accountHomeDir = func() string { return home }
	t.Cleanup(func() { accountHomeDir = prev })
}
