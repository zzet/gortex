package main

import (
	"bytes"
	"os"
	"path/filepath"
	"testing"

	"github.com/spf13/cobra"

	"github.com/zzet/gortex/internal/config"
	"github.com/zzet/gortex/internal/testenv"
)

// `gortex track --force` records an explicit allow_broad_root opt-in on the
// entry, which every later warmup honours.
func TestTrack_OfflineForcePersistsBroadRootOptIn(t *testing.T) {
	parent := filepath.Join(t.TempDir(), "users")
	home := filepath.Join(parent, "me")
	if err := os.MkdirAll(home, 0o755); err != nil {
		t.Fatal(err)
	}
	testenv.SandboxAt(t, home)
	t.Setenv("GORTEX_AUTOSTART", "off")
	t.Setenv("GORTEX_DAEMON_SOCKET", filepath.Join(t.TempDir(), "nonexistent.sock"))
	trackName = ""
	trackAsWorktree = false
	trackForce = true
	t.Cleanup(func() { trackForce = false })

	cmd := &cobra.Command{}
	cmd.SetErr(&bytes.Buffer{})
	if err := runTrack(cmd, []string{parent}); err != nil {
		t.Fatalf("a forced broad-root track must succeed: %v", err)
	}
	gc, err := config.LoadGlobal()
	if err != nil {
		t.Fatal(err)
	}
	entry := gc.FindRepoByPath(parent)
	if entry == nil || !entry.AllowBroadRoot {
		t.Fatalf("a forced broad root must persist allow_broad_root; entry=%+v", entry)
	}
}

// `gortex init --force` in a broad root records the same opt-in on the
// global config entry it writes, so the daemon loads that root on start.
func TestEnsureGlobalConfigRecordsBroadRootOptInOnForce(t *testing.T) {
	parent := filepath.Join(t.TempDir(), "users")
	home := filepath.Join(parent, "me")
	if err := os.MkdirAll(home, 0o755); err != nil {
		t.Fatal(err)
	}
	testenv.SandboxAt(t, home)
	prev := initForce
	initForce = true
	t.Cleanup(func() { initForce = prev })

	if err := ensureGlobalConfig(parent); err != nil {
		t.Fatal(err)
	}
	gc, err := config.LoadGlobal()
	if err != nil {
		t.Fatal(err)
	}
	entry := gc.FindRepoByPath(parent)
	if entry == nil || !entry.AllowBroadRoot {
		t.Fatalf("init --force in a broad root must record allow_broad_root; entry=%+v", entry)
	}
}
