package indexer

import (
	"os"
	"path/filepath"
	"testing"
)

// editWorktreeFile overwrites one file in the checkout and returns a func that
// puts the original bytes back. Restoring the bytes is what makes the working
// tree's content fingerprint equal to what it was: the fingerprint hashes the
// reported effective content over HEAD's tree, so a file whose bytes are back
// to HEAD's leaves git reporting nothing at all.
func editWorktreeFile(t *testing.T, root, name, content string) func() {
	t.Helper()
	path := filepath.Join(root, name)
	before, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read %s: %v", path, err)
	}
	if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
		t.Fatalf("write %s: %v", path, err)
	}
	return func() {
		t.Helper()
		if err := os.WriteFile(path, before, 0o644); err != nil {
			t.Fatalf("restore %s: %v", path, err)
		}
	}
}

const editedIsland = `package fixture

func Island() {
	Helper()
}
`
