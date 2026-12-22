package store_sqlite

import (
	"bytes"
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"testing"
)

// BARE_OWNER_V44_TEST_BINARY is the v44 test binary built with testdata/bare-owner-v44/previous_store_test.go.
func TestBareOwnerPreviousBinaryAndBackup(t *testing.T) {
	old := os.Getenv("BARE_OWNER_V44_TEST_BINARY")
	if old == "" {
		t.Skip("requires the previous release fixture binary")
	}
	dir := t.TempDir()
	call := func(action, path string) {
		t.Helper()
		cmd := exec.Command(old, "-test.run=^TestPreviousBareOwnerStore$", "-test.v")
		cmd.Env = append(os.Environ(), "HOME="+dir, "XDG_CONFIG_HOME="+dir, "BARE_OWNER_TEST_STORE="+path, "BARE_OWNER_TEST_ACTION="+action)
		if out, err := cmd.CombinedOutput(); err != nil || !bytes.Contains(out, []byte("--- PASS: TestPreviousBareOwnerStore")) {
			t.Fatalf("previous binary %s: %v\n%s", action, err, out)
		}
	}
	read := func(path string) []byte {
		t.Helper()
		b, err := os.ReadFile(path)
		if err != nil {
			t.Fatal(err)
		}
		return b
	}
	backup := filepath.Join(dir, "original.sqlite")
	call("seed", backup)
	staged := filepath.Join(dir, "upgrade.sqlite")
	if err := os.WriteFile(staged, read(backup), 0600); err != nil {
		t.Fatal(err)
	}
	s, err := Open(staged)
	if err != nil {
		t.Fatal(err)
	}
	c := s.Catalog()
	_, err = c.StageBareOwnerTransition(context.Background(), readBareOwnerFixture(t, c))
	if err != nil {
		t.Fatal(err)
	}
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}
	before := schemaStoreFiles(t, staged)
	for _, action := range []string{"refuse", "refuse-rebuild"} {
		call(action, staged)
		after := schemaStoreFiles(t, staged)
		for _, suffix := range []string{"", "-wal", "-journal"} {
			if (before[suffix] == nil) != (after[suffix] == nil) || !bytes.Equal(before[suffix], after[suffix]) {
				t.Fatalf("%s changed durable file %q", action, suffix)
			}
		}
	}
	restored := filepath.Join(t.TempDir(), "restored.sqlite")
	if err := os.WriteFile(restored, read(backup), 0600); err != nil {
		t.Fatal(err)
	}
	call("restore", restored)
}
