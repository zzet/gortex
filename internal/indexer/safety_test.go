package indexer

import (
	"context"
	"os"
	"os/exec"
	"os/user"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"github.com/zzet/gortex/internal/config"
	"github.com/zzet/gortex/internal/pathkey"
)

func TestUnsafeIndexRootReason(t *testing.T) {
	// A normal temporary directory is safe to index.
	if r := UnsafeIndexRootReason(t.TempDir()); r != "" {
		t.Errorf("a temp dir was flagged unsafe: %q", r)
	}

	// The POSIX filesystem root is refused.
	if runtime.GOOS != "windows" {
		if r := UnsafeIndexRootReason("/"); r == "" {
			t.Error("filesystem root was not flagged unsafe")
		}
	}

	home, err := os.UserHomeDir()
	if err != nil || home == "" {
		return
	}

	// The home directory itself is refused.
	if r := UnsafeIndexRootReason(home); r == "" {
		t.Errorf("home directory %q was not flagged unsafe", home)
	}
	// A trailing-slash / unclean form of home is still refused.
	if r := UnsafeIndexRootReason(home + string(filepath.Separator) + "."); r == "" {
		t.Errorf("unclean home path %q was not flagged unsafe", home)
	}
	// A subdirectory of home is safe.
	if r := UnsafeIndexRootReason(filepath.Join(home, "code", "project")); r != "" {
		t.Errorf("a home subdirectory was flagged unsafe: %q", r)
	}
}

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

// An ancestor of the home directory contains every project and dotfile under
// home, so it is at least as broad as home itself and must be refused too.
func TestUnsafeIndexRootReasonRefusesHomeAncestors(t *testing.T) {
	base, home := setFakeHome(t)

	for _, p := range []string{
		home,
		filepath.Dir(home),                   // .../volume/users — the /home or /Users analogue
		filepath.Dir(filepath.Dir(home)),     // .../volume
		base,                                 // further up still
		filepath.Join(home, "..", "..", "."), // unclean spelling of an ancestor
	} {
		if r := UnsafeIndexRootReason(p); r == "" {
			t.Errorf("home or home ancestor %q was not flagged unsafe", p)
		}
	}

	// Siblings and descendants of home that are not home are still allowed,
	// including a sibling whose name merely shares home's name as a prefix.
	for _, p := range []string{
		filepath.Join(home, "code", "project"),
		filepath.Join(home, ".config"),
		filepath.Join(filepath.Dir(home), "someone-else"),
		filepath.Join(filepath.Dir(home), "me-too"),
		filepath.Join(base, "volume", "shared"),
	} {
		if err := os.MkdirAll(p, 0o755); err != nil {
			t.Fatal(err)
		}
		if r := UnsafeIndexRootReason(p); r != "" {
			t.Errorf("%q is not home or an ancestor of it but was flagged unsafe: %q", p, r)
		}
	}
}

// A symlinked spelling of home or one of its ancestors names the same tree,
// so it is refused like the real path.
func TestUnsafeIndexRootReasonRefusesSymlinkedHomeAncestor(t *testing.T) {
	base, home := setFakeHome(t)
	links := t.TempDir()
	for name, target := range map[string]string{
		"to-users": filepath.Dir(home),
		"to-home":  home,
	} {
		link := filepath.Join(links, name)
		if err := os.Symlink(target, link); err != nil {
			t.Skipf("symlinks unavailable: %v", err)
		}
		if r := UnsafeIndexRootReason(link); r == "" {
			t.Errorf("symlink %q -> %q was not flagged unsafe", link, target)
		}
	}
	// A symlink to a directory that is not on home's ancestry stays allowed.
	shared := filepath.Join(base, "volume", "shared")
	if err := os.MkdirAll(shared, 0o755); err != nil {
		t.Fatal(err)
	}
	link := filepath.Join(links, "to-shared")
	if err := os.Symlink(shared, link); err != nil {
		t.Skipf("symlinks unavailable: %v", err)
	}
	if r := UnsafeIndexRootReason(link); r != "" {
		t.Errorf("symlink to a non-ancestor %q was flagged unsafe: %q", shared, r)
	}
}

// On a case-insensitive volume an ancestor spelled with different letter case
// is the same directory and must be refused.
func TestUnsafeIndexRootReasonCaseInsensitiveAncestor(t *testing.T) {
	_, home := setFakeHome(t)
	prev := pathkey.CaseInsensitivePaths
	pathkey.CaseInsensitivePaths = true
	t.Cleanup(func() { pathkey.CaseInsensitivePaths = prev })

	ancestor := filepath.Dir(home)
	vol := filepath.VolumeName(ancestor)
	upper := vol + strings.ToUpper(strings.TrimPrefix(ancestor, vol))
	if r := UnsafeIndexRootReason(upper); r == "" {
		t.Errorf("case variant %q of a home ancestor was not flagged unsafe", upper)
	}
}

func TestTrackUnsafeRootGate(t *testing.T) {
	if home, err := os.UserHomeDir(); err == nil && home != "" {
		// The home root is blocked unless the caller forces it.
		if reason, blocked := unsafeRootBlocked(home, false); !blocked || reason == "" {
			t.Errorf("home should be blocked without force: reason=%q blocked=%v", reason, blocked)
		}
		if _, blocked := unsafeRootBlocked(home, true); blocked {
			t.Error("force should override the unsafe-root block")
		}
	}
	// A safe directory is never blocked.
	if _, blocked := unsafeRootBlocked(t.TempDir(), false); blocked {
		t.Error("a safe temp dir should not be blocked")
	}

	// An ancestor of home is blocked unless forced, like home itself.
	_, home := setFakeHome(t)
	parent := filepath.Dir(home)
	if reason, blocked := unsafeRootBlocked(parent, false); !blocked || reason == "" {
		t.Errorf("home ancestor should be blocked without force: reason=%q blocked=%v", reason, blocked)
	}
	if _, blocked := unsafeRootBlocked(parent, true); blocked {
		t.Error("force should override the unsafe-root block for a home ancestor")
	}
}

// macOS firmlinks give the data volume a second spelling of every user
// directory (/System/Volumes/Data/Users/<u>) that EvalSymlinks does not
// resolve. It is the same directory, so it must be refused like the plain
// spelling.
func TestUnsafeIndexRootReasonFirmlinkAlias(t *testing.T) {
	if runtime.GOOS != "darwin" {
		t.Skip("firmlinks are macOS-only")
	}
	home, err := user.Current()
	if err != nil || home.HomeDir == "" {
		t.Skip("no account home directory")
	}
	for _, p := range []string{home.HomeDir, filepath.Dir(home.HomeDir)} {
		alias := "/System/Volumes/Data" + p
		ai, aerr := os.Stat(alias)
		pi, perr := os.Stat(p)
		if aerr != nil || perr != nil || !os.SameFile(ai, pi) {
			t.Skipf("no firmlink alias for %s", p)
		}
		if r := UnsafeIndexRootReason(alias); r == "" {
			t.Errorf("firmlink alias %q of %q was not flagged unsafe", alias, p)
		}
	}
	// The data-volume root contains home through the firmlinks, though it is
	// not the same directory as any ancestor of /Users/<u>.
	if r := UnsafeIndexRootReason("/System/Volumes/Data"); r == "" {
		t.Error("the data-volume root /System/Volumes/Data was not flagged unsafe")
	}
}

// os.UserHomeDir reads only $HOME, so an unset HOME used to disable the
// home rule entirely. The account's home directory still counts.
func TestUnsafeIndexRootReasonFallsBackToAccountHome(t *testing.T) {
	u, err := user.Current()
	if err != nil || u.HomeDir == "" || !filepath.IsAbs(u.HomeDir) || filepath.Dir(u.HomeDir) == u.HomeDir {
		t.Skip("no usable account home directory")
	}
	if _, err := os.Stat(u.HomeDir); err != nil {
		t.Skipf("account home directory missing: %v", err)
	}
	t.Setenv("HOME", "")
	t.Setenv("USERPROFILE", "")
	if r := UnsafeIndexRootReason(u.HomeDir); r == "" {
		t.Errorf("account home %q was not flagged unsafe with HOME unset", u.HomeDir)
	}
	if r := UnsafeIndexRootReason(filepath.Dir(u.HomeDir)); r == "" {
		t.Errorf("parent of account home %q was not flagged unsafe with HOME unset", u.HomeDir)
	}
}

// A devcontainer or CI job often sets HOME inside the checked-out
// workspace. An operator tracking that workspace — a real git work-tree root
// that happens to contain home — is not refused; a non-repository ancestor,
// or one holding only a stray .git marker, still is.
func TestUnsafeIndexRootReasonAllowsGitWorkspaceContainingHome(t *testing.T) {
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git binary not available")
	}
	base := t.TempDir()
	workspace := filepath.Join(base, "workspace")
	gitInitRepo(t, workspace)
	home := filepath.Join(workspace, ".home")
	if err := os.MkdirAll(home, 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home)

	if r := UnsafeIndexRootReason(workspace); r != "" {
		t.Errorf("a git workspace containing HOME was refused for the operator: %q", r)
	}
	if r := UnsafeIndexRootReason(home); r == "" {
		t.Error("HOME itself must still be refused")
	}
	// The parent of the workspace is not a repository root.
	if r := UnsafeIndexRootReason(base); r == "" {
		t.Errorf("non-repository ancestor %q of HOME was not refused", base)
	}

	// An ancestor carrying only an empty .git directory is not a work tree.
	fake := filepath.Join(t.TempDir(), "fake")
	fakeHome := filepath.Join(fake, "me")
	if err := os.MkdirAll(filepath.Join(fake, ".git"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(fakeHome, 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("HOME", fakeHome)
	t.Setenv("USERPROFILE", fakeHome)
	if r := UnsafeIndexRootReason(fake); r == "" {
		t.Errorf("ancestor %q with a stray .git marker was not refused", fake)
	}
}

// The refusal names the exact operator remedy instead of a force option the
// CLI did not have.
func TestTrackHomeAncestorRefusalNamesRemedy(t *testing.T) {
	_, home := setFakeHome(t)
	parent := filepath.Dir(home)
	_, mi, _ := newWorktreeTestIndexer(t)
	_, err := mi.TrackRepoCtx(context.Background(), config.RepoEntry{Path: parent})
	if err == nil {
		t.Fatal("tracking a home ancestor without an opt-in must fail")
	}
	for _, want := range []string{"gortex track --force", "allow_broad_root"} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("refusal %q does not name the remedy %q", err.Error(), want)
		}
	}
}
