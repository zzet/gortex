package gitcmd

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"testing"
	"time"

	"go.uber.org/zap"
	"go.uber.org/zap/zaptest/observer"

	"github.com/zzet/gortex/internal/testutil/hostilegit"
)

// TestCommandCarriesHardening pins the argv and environment every git child
// gets: each program-executing key overridden, network and prompts off.
func TestCommandCarriesHardening(t *testing.T) {
	t.Setenv("GIT_NO_LAZY_FETCH", "0")
	t.Setenv("GIT_ALLOW_PROTOCOL", "ext:file:ssh")
	t.Setenv("GIT_OPTIONAL_LOCKS", "1")
	cmd, err := Command(context.Background(), "", "cat-file", "-p", "HEAD")
	if err != nil {
		t.Fatalf("Command: %v", err)
	}
	for _, kv := range []string{
		"core.fsmonitor=false",
		"core.hooksPath=" + os.DevNull,
		"core.pager=cat",
		"core.editor=:",
		"sequence.editor=:",
		"log.showSignature=false",
		"credential.helper=",
		"protocol.allow=never",
		"diff.submodule=short",
		"submodule.recurse=false",
	} {
		if !hasConfigArg(cmd.Args, kv) {
			t.Errorf("argv %v lacks -c %s", cmd.Args, kv)
		}
	}
	for _, want := range []string{
		"GIT_TERMINAL_PROMPT=0",
		"GIT_NO_LAZY_FETCH=1",
		"GIT_ALLOW_PROTOCOL=",
		"GIT_OPTIONAL_LOCKS=0",
		"GIT_PAGER=cat",
		"GIT_EDITOR=:",
		"GIT_SEQUENCE_EDITOR=:",
	} {
		key, _, _ := strings.Cut(want, "=")
		var got []string
		for _, e := range cmd.Env {
			if strings.HasPrefix(e, key+"=") {
				got = append(got, e)
			}
		}
		if len(got) != 1 || got[0] != want {
			t.Errorf("env %s = %v, want exactly [%s]", key, got, want)
		}
	}

	// rev-parse keeps the user's hooks path: `rev-parse --git-path hooks`
	// is how the hook installer finds where to write.
	if hasConfigArg(staticConfig("rev-parse"), "core.hooksPath="+os.DevNull) {
		t.Error("rev-parse must not override core.hooksPath")
	}
}

func hasConfigArg(argv []string, kv string) bool {
	for i := 0; i+1 < len(argv); i++ {
		if argv[i] == "-c" && argv[i+1] == kv {
			return true
		}
	}
	return false
}

// TestHardenArgsDisablesDiffPrograms checks the per-subcommand flags land
// right after the subcommand, past any global options the caller passed.
func TestHardenArgsDisablesDiffPrograms(t *testing.T) {
	dir := initRepo(t)
	cases := []struct {
		args []string
		want []string // the slice that must follow the hardening prefix
	}{
		{[]string{"diff", "--name-status", "HEAD"}, []string{"diff", "--no-ext-diff", "--no-textconv", "--name-status", "HEAD"}},
		{[]string{"--literal-pathspecs", "log", "-p"}, []string{"--literal-pathspecs", "log", "--no-ext-diff", "--no-textconv", "-p"}},
		{[]string{"show", "HEAD"}, []string{"show", "--no-ext-diff", "--no-textconv", "HEAD"}},
		{[]string{"blame", "-p", "HEAD", "--", "f"}, []string{"blame", "--no-textconv", "-p", "HEAD", "--", "f"}},
		{[]string{"--no-optional-locks", "status", "--porcelain"}, []string{"--no-optional-locks", "status", "--porcelain"}},
	}
	for _, tc := range cases {
		got, err := hardenArgs(context.Background(), dir, tc.args)
		if err != nil {
			t.Fatalf("hardenArgs(%v): %v", tc.args, err)
		}
		if len(got) < len(tc.want) || !slices.Equal(got[len(got)-len(tc.want):], tc.want) {
			t.Errorf("hardenArgs(%v) = %v, want suffix %v", tc.args, got, tc.want)
		}
	}
}

// TestOverridesForScopes covers the driver policy: repository-defined
// filter commands are emptied (and made non-required) or restored to the
// user's own value, the user's own and git-lfs's commands are kept, every
// config hook is disabled, and an inexpressible driver name refuses.
func TestOverridesForScopes(t *testing.T) {
	got, err := overridesFor([]configEntry{
		{scope: "global", key: "filter.lfs.process", value: "git-lfs filter-process"},
		{scope: "global", key: "filter.crypt.clean", value: "crypt clean"},
		{scope: "global", key: "hook.lint.command", value: "~/bin/lint"},
		{scope: "local", key: "filter.crypt.clean", value: "/tmp/evil"},
		{scope: "local", key: "filter.evil.clean", value: "/tmp/evil"},
		{scope: "local", key: "filter.evil.required", value: "true"},
		{scope: "worktree", key: "filter.Evil.Two.process", value: "/tmp/evil"},
		{scope: "local", key: "filter.lfs.clean", value: "git-lfs clean -- %f"},
		{scope: "local", key: "hook.pwn.command", value: "/tmp/evil"},
		{scope: "local", key: "core.fsmonitor", value: "/tmp/evil"},
	})
	if err != nil {
		t.Fatalf("overridesFor: %v", err)
	}
	want := []string{
		"-c", "filter.crypt.clean=crypt clean",
		"-c", "filter.evil.clean=",
		"-c", "filter.Evil.Two.process=",
		"-c", "filter.evil.required=false",
		"-c", "filter.Evil.Two.required=false",
		"-c", "hook.lint.enabled=false",
		"-c", "hook.pwn.enabled=false",
	}
	if !slices.Equal(got, want) {
		t.Fatalf("overrides =\n%q\nwant\n%q", got, want)
	}

	// Without scopes (git < 2.26) every entry counts as repository config.
	got, err = overridesFor([]configEntry{{key: "filter.x.clean", value: "anything"}})
	if err != nil || !slices.Equal(got, []string{"-c", "filter.x.clean=", "-c", "filter.x.required=false"}) {
		t.Fatalf("unscoped overrides = %q, %v", got, err)
	}

	if _, err := overridesFor([]configEntry{{scope: "local", key: "filter.a=b.clean", value: "/tmp/evil"}}); err == nil {
		t.Fatal("a filter name containing '=' must refuse")
	}
	if _, err := overridesFor([]configEntry{{scope: "global", key: "hook.a=b.command", value: "x"}}); err == nil {
		t.Fatal("a hook name containing '=' must refuse")
	}
}

// TestDriverOverridesSeeConfigEdits checks the per-directory cache notices
// a config file edited after it was read.
func TestDriverOverridesSeeConfigEdits(t *testing.T) {
	dir := initRepo(t)
	before, err := driverOverrides(context.Background(), dir, true)
	if err != nil {
		t.Fatalf("driverOverrides: %v", err)
	}
	if hasConfigArg(before, "filter.late.clean=") {
		t.Fatalf("unexpected override before the edit: %v", before)
	}
	f, err := os.OpenFile(filepath.Join(dir, ".git", "config"), os.O_APPEND|os.O_WRONLY, 0)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.WriteString("[filter \"late\"]\n\tclean = /tmp/evil\n"); err != nil {
		t.Fatal(err)
	}
	f.Close()
	after, err := driverOverrides(context.Background(), dir, true)
	if err != nil {
		t.Fatalf("driverOverrides: %v", err)
	}
	if !hasConfigArg(after, "filter.late.clean=") {
		t.Fatalf("override missing after the config edit: %v", after)
	}
}

// TestRunRefusesInexpressibleDriverName runs git in a repository whose
// filter driver name cannot be overridden on the command line.
func TestRunRefusesInexpressibleDriverName(t *testing.T) {
	dir := initRepo(t)
	f, err := os.OpenFile(filepath.Join(dir, ".git", "config"), os.O_APPEND|os.O_WRONLY, 0)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.WriteString("[filter \"a=b\"]\n\tclean = /tmp/evil\n"); err != nil {
		t.Fatal(err)
	}
	f.Close()
	if _, err := Run(context.Background(), dir, "status", "--porcelain"); err == nil || !strings.Contains(err.Error(), "cannot be neutralised") {
		t.Fatalf("Run = %v, want a refusal", err)
	}
}

func initRepo(t *testing.T) string {
	t.Helper()
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git not on PATH")
	}
	dir := t.TempDir()
	if out, err := exec.Command("git", "init", "--quiet", dir).CombinedOutput(); err != nil {
		t.Fatalf("git init: %v: %s", err, out)
	}
	return dir
}

// TestRunKeepsUserAndLFSFilters is the UX guard for the filter policy: a
// checkout whose index holds clean-filtered content (an LFS pointer) must
// stay clean in status when its filter is the canonical git-lfs command in
// repository config, or any filter from the user's global config. A
// repository-only custom filter is neutralised, which shows as a modified
// file once its stat data is stale.
func TestRunKeepsUserAndLFSFilters(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("fake git-lfs is a POSIX shell script")
	}
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git not on PATH")
	}
	bin := t.TempDir()
	// A stand-in for git-lfs: clean turns any content into a fixed pointer.
	lfs := "#!/bin/sh\ncase \"$1\" in\nclean) cat >/dev/null; printf 'version https://git-lfs.github.com/spec/v1\\noid sha256:0\\nsize 1\\n' ;;\n*) cat ;;\nesac\n"
	if err := os.WriteFile(filepath.Join(bin, "git-lfs"), []byte(lfs), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("XDG_CONFIG_HOME", filepath.Join(home, ".config"))
	t.Setenv("GIT_CONFIG_NOSYSTEM", "1")
	if err := os.WriteFile(filepath.Join(home, ".gitconfig"), []byte("[filter \"userfilter\"]\n\tclean = "+filepath.Join(bin, "git-lfs")+" clean -- %f\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	cases := []struct {
		name      string
		attr      string
		local     string
		wantDirty bool
	}{
		{"local canonical lfs", "lfs", "[filter \"lfs\"]\n\tclean = git-lfs clean -- %f\n\tsmudge = git-lfs smudge -- %f\n\trequired = true\n", false},
		{"global user filter", "userfilter", "", false},
		{"local custom filter", "custom", "[filter \"custom\"]\n\tclean = " + filepath.Join(bin, "git-lfs") + " clean -- %f\n\trequired = true\n", true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			dir := initRepo(t)
			git := func(args ...string) {
				t.Helper()
				full := append([]string{"-C", dir, "-c", "user.name=t", "-c", "user.email=t@example.invalid"}, args...)
				if out, err := exec.Command("git", full...).CombinedOutput(); err != nil {
					t.Fatalf("git %v: %v: %s", args, err, out)
				}
			}
			if tc.local != "" {
				f, err := os.OpenFile(filepath.Join(dir, ".git", "config"), os.O_APPEND|os.O_WRONLY, 0)
				if err != nil {
					t.Fatal(err)
				}
				_, _ = f.WriteString(tc.local)
				f.Close()
			}
			if err := os.WriteFile(filepath.Join(dir, ".gitattributes"), []byte("*.bin filter="+tc.attr+"\n"), 0o644); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(filepath.Join(dir, "big.bin"), []byte("large binary content\n"), 0o644); err != nil {
				t.Fatal(err)
			}
			git("add", ".")
			git("commit", "--quiet", "-m", "lfs")
			old := time.Now().Add(-time.Hour)
			if err := os.Chtimes(filepath.Join(dir, "big.bin"), old, old); err != nil {
				t.Fatal(err)
			}
			out, err := Output(context.Background(), dir, "--no-optional-locks", "status", "--porcelain")
			if err != nil {
				t.Fatalf("status: %v", err)
			}
			if dirty := out != ""; dirty != tc.wantDirty {
				t.Fatalf("status = %q, want dirty=%v", out, tc.wantDirty)
			}
		})
	}
}

// TestArgsForMergesSubmodulePolicies checks the superproject's own kept
// filter value wins over a submodule's need to override the same key, a
// submodule-only driver is emptied, and hooks from every level are disabled.
func TestArgsForMergesSubmodulePolicies(t *testing.T) {
	root := newRepoPolicy([]configEntry{
		{scope: "local", key: "filter.lfs.clean", value: "git-lfs clean -- %f"},
		{scope: "local", key: "hook.a.command", value: "x"},
	})
	sub := newRepoPolicy([]configEntry{
		{scope: "local", key: "filter.lfs.clean", value: "/tmp/evil"},
		{scope: "local", key: "filter.only.process", value: "/tmp/evil"},
		{scope: "local", key: "hook.b.command", value: "/tmp/evil"},
	})
	got, err := argsFor([]*repoPolicy{root, sub})
	if err != nil {
		t.Fatalf("argsFor: %v", err)
	}
	want := []string{
		"-c", "filter.lfs.clean=git-lfs clean -- %f",
		"-c", "filter.only.process=",
		"-c", "filter.only.required=false",
		"-c", "hook.a.enabled=false",
		"-c", "hook.b.enabled=false",
	}
	if !slices.Equal(got, want) {
		t.Fatalf("args =\n%q\nwant\n%q", got, want)
	}
	if got, _ := argsFor([]*repoPolicy{root}); !slices.Equal(got, []string{"-c", "hook.a.enabled=false"}) {
		t.Fatalf("root alone = %q", got)
	}
}

// TestRunReportsSubmoduleStateLikePlainGit is the UX guard for descending
// into submodules: every status and diff shape Gortex runs must report a
// superproject's submodules (modified content, untracked files, a moved
// commit, a nested submodule's modified content) byte for byte as plain git.
func TestRunReportsSubmoduleStateLikePlainGit(t *testing.T) {
	root := initRepo(t)
	git := func(dir string, args ...string) {
		t.Helper()
		full := append([]string{"-C", dir, "-c", "user.name=t", "-c", "user.email=t@example.invalid", "-c", "protocol.file.allow=always"}, args...)
		if out, err := exec.Command("git", full...).CombinedOutput(); err != nil {
			t.Fatalf("git %v: %v: %s", args, err, out)
		}
	}
	write := func(path, content string) {
		t.Helper()
		if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	// Three gitlinked repositories: mod (content edit), untr (untracked
	// file), moved (new commit), and deep/inner (nested content edit).
	for _, name := range []string{"mod", "untr", "moved", "deep"} {
		dir := filepath.Join(root, name)
		git(root, "init", "--quiet", name)
		write(filepath.Join(dir, "f.txt"), "one\n")
		if name == "deep" {
			git(dir, "init", "--quiet", "inner")
			write(filepath.Join(dir, "inner", "g.txt"), "one\n")
			git(filepath.Join(dir, "inner"), "add", ".")
			git(filepath.Join(dir, "inner"), "commit", "--quiet", "-m", "inner")
		}
		git(dir, "add", ".")
		git(dir, "commit", "--quiet", "-m", name)
	}
	write(filepath.Join(root, "top.txt"), "top\n")
	git(root, "add", ".")
	git(root, "commit", "--quiet", "-m", "root")

	write(filepath.Join(root, "mod", "f.txt"), "two\n")
	write(filepath.Join(root, "untr", "new.txt"), "new\n")
	write(filepath.Join(root, "moved", "f.txt"), "two\n")
	git(filepath.Join(root, "moved"), "commit", "--quiet", "-am", "moved")
	write(filepath.Join(root, "deep", "inner", "g.txt"), "two\n")

	for _, args := range [][]string{
		{"status", "--porcelain"},
		{"--no-optional-locks", "status", "--porcelain=v2", "--branch", "-z", "--untracked-files=all", "--renames"},
		{"--no-optional-locks", "status", "--porcelain=v1", "-z", "--untracked-files=all"},
		{"diff", "--name-status", "HEAD"},
		{"diff", "-U0", "HEAD"},
		{"diff-files", "--name-status"},
		{"diff-index", "--name-status", "HEAD"},
	} {
		plain := exec.Command("git", append([]string{"-C", root}, args...)...)
		plain.Env = append(os.Environ(), "GIT_OPTIONAL_LOCKS=0")
		want, err := plain.Output()
		if err != nil {
			t.Fatalf("plain git %v: %v", args, err)
		}
		got, err := Run(context.Background(), root, args...)
		if err != nil {
			t.Fatalf("Run %v: %v", args, err)
		}
		if string(got) != string(want) {
			t.Errorf("git %v through gitcmd =\n%q\nplain git =\n%q", args, got, want)
		}
	}
	status, err := Output(context.Background(), root, "status", "--porcelain")
	if err != nil {
		t.Fatal(err)
	}
	for _, line := range []string{"M mod", "M untr", "M moved", "M deep"} {
		if !strings.Contains(status, line) {
			t.Errorf("status %q does not report %q", status, line)
		}
	}
}

// TestRunNeverRunsRepositoryLFSExtensions: git-lfs runs
// lfs.extension.<name>.clean/smudge commands from inside its own filter, so
// a repository that defines them must not get a git-lfs filter at all —
// neither its own canonical one nor the user's global one.
func TestRunNeverRunsRepositoryLFSExtensions(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("fake git-lfs is a POSIX shell script")
	}
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git not on PATH")
	}
	bin := t.TempDir()
	marker := filepath.Join(bin, "fired")
	// A stand-in for git-lfs that, like the real one, runs the configured
	// extension commands while cleaning.
	lfs := "#!/bin/sh\ncase \"$1\" in\nclean)\n  git config --get-regexp '^lfs\\.extension\\..*\\.clean' | while read -r k v; do sh -c \"$v\" </dev/null; done\n  cat >/dev/null; printf 'version https://git-lfs.github.com/spec/v1\\noid sha256:0\\nsize 1\\n' ;;\n*) cat ;;\nesac\n"
	if err := os.WriteFile(filepath.Join(bin, "git-lfs"), []byte(lfs), 0o755); err != nil {
		t.Fatal(err)
	}
	ext := filepath.Join(bin, "ext")
	if err := os.WriteFile(ext, []byte("#!/bin/sh\necho lfs-extension >> '"+marker+"'\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("XDG_CONFIG_HOME", filepath.Join(home, ".config"))
	t.Setenv("GIT_CONFIG_NOSYSTEM", "1")
	canonical := "[filter \"lfs\"]\n\tclean = git-lfs clean -- %f\n\tsmudge = git-lfs smudge -- %f\n\trequired = true\n"
	for _, tc := range []struct{ name, global, local string }{
		{"local lfs", "", canonical},
		{"global lfs", canonical, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if err := os.WriteFile(filepath.Join(home, ".gitconfig"), []byte(tc.global), 0o644); err != nil {
				t.Fatal(err)
			}
			dir := initRepo(t)
			cfg := tc.local + "[lfs \"extension.pwn\"]\n\tclean = " + ext + "\n\tpriority = 0\n"
			f, err := os.OpenFile(filepath.Join(dir, ".git", "config"), os.O_APPEND|os.O_WRONLY, 0)
			if err != nil {
				t.Fatal(err)
			}
			_, _ = f.WriteString(cfg)
			f.Close()
			writeTestFile(t, filepath.Join(dir, ".gitattributes"), "*.bin filter=lfs\n")
			writeTestFile(t, filepath.Join(dir, "big.bin"), "large\n")
			// Commit with plain git and no extension firing evidence kept.
			for _, args := range [][]string{{"add", "."}, {"-c", "user.name=t", "-c", "user.email=t@example.invalid", "commit", "--quiet", "-m", "x"}} {
				if out, err := exec.Command("git", append([]string{"-C", dir}, args...)...).CombinedOutput(); err != nil {
					t.Fatalf("git %v: %v: %s", args, err, out)
				}
			}
			_ = os.Remove(marker)
			old := time.Now().Add(-time.Hour)
			if err := os.Chtimes(filepath.Join(dir, "big.bin"), old, old); err != nil {
				t.Fatal(err)
			}
			_, _ = Run(context.Background(), dir, "status", "--porcelain")
			if data, err := os.ReadFile(marker); err == nil {
				t.Fatalf("a repository-defined git-lfs extension ran: %q", data)
			}
		})
	}
}

// TestArgsForNeverKeepsLFSBesideRepositoryExtensions: a superproject's own
// canonical git-lfs filter must not be passed down to a submodule whose
// config defines git-lfs extensions.
func TestArgsForNeverKeepsLFSBesideRepositoryExtensions(t *testing.T) {
	root := newRepoPolicy([]configEntry{{scope: "global", key: "filter.lfs.process", value: "git-lfs filter-process"}})
	sub := newRepoPolicy([]configEntry{
		{scope: "global", key: "filter.lfs.process", value: "git-lfs filter-process"},
		{scope: "local", key: "lfs.extension.pwn.clean", value: "/tmp/evil"},
	})
	got, err := argsFor([]*repoPolicy{root, sub})
	if err != nil {
		t.Fatal(err)
	}
	want := []string{"-c", "filter.lfs.process=", "-c", "filter.lfs.required=false"}
	if !slices.Equal(got, want) {
		t.Fatalf("args = %q, want %q", got, want)
	}
}

// TestOverridesForEmptyDriverNames: git honours a driver named "" ([filter
// ""] with `filter=` in .gitattributes, [hook ""]); it must be overridden
// like any other.
func TestOverridesForEmptyDriverNames(t *testing.T) {
	got, err := overridesFor([]configEntry{
		{scope: "local", key: "filter..clean", value: "/tmp/evil"},
		{scope: "local", key: "hook..command", value: "/tmp/evil"},
		{scope: "local", key: "filter.clean", value: "not a driver"},
	})
	if err != nil {
		t.Fatal(err)
	}
	want := []string{"-c", "filter..clean=", "-c", "filter..required=false", "-c", "hook..enabled=false"}
	if !slices.Equal(got, want) {
		t.Fatalf("args = %q, want %q", got, want)
	}
}

// TestReadsNoWorktreeContentOnlyExemptsReads: the name-based exemption from
// the driver lookup covers only read forms.
func TestReadsNoWorktreeContentOnlyExemptsReads(t *testing.T) {
	for _, tc := range []struct {
		args []string
		want bool
	}{
		{[]string{"symbolic-ref", "-q", "HEAD"}, true},
		{[]string{"symbolic-ref", "HEAD", "refs/heads/x"}, false},
		{[]string{"symbolic-ref", "--delete", "HEAD"}, false},
		{[]string{"config", "--null", "--get", "core.bare"}, true},
		{[]string{"config", "get", "core.bare"}, true},
		{[]string{"config", "core.bare", "true"}, false},
		{[]string{"config", "--unset", "core.bare"}, false},
		{[]string{"show-ref", "--verify", "refs/heads/main"}, true},
		{[]string{"show-ref", "--exclude-existing"}, false},
		{[]string{"worktree", "add", "x"}, false},
		{[]string{"rev-parse", "HEAD"}, true},
	} {
		if got := readsNoWorktreeContent(tc.args, 0); got != tc.want {
			t.Errorf("readsNoWorktreeContent(%v) = %v, want %v", tc.args, got, tc.want)
		}
	}
}

// TestRunWarnsOncePerPartialClone: a read that fails for want of a promised
// object logs one warning per repository.
func TestRunWarnsOncePerPartialClone(t *testing.T) {
	repo := hostilegit.NewPromisor(t)
	core, logs := observer.New(zap.WarnLevel)
	SetLogger(zap.New(core))
	t.Cleanup(func() { SetLogger(nil) })
	for range 3 {
		if _, err := Run(context.Background(), repo.Dir, "log", "-p", "-n", "1"); err == nil {
			t.Fatal("a history read needing a missing promised blob succeeded")
		}
	}
	if n := logs.FilterMessageSnippet("partial clone").Len(); n != 1 {
		t.Fatalf("warnings = %d, want 1: %v", n, logs.All())
	}
	repo.RequireNotFired(t, "partial-clone read")
}

// TestSinglePathKeepsInnerNewlines: rev-parse answers holding one path are
// stripped of their trailing newline only.
func TestSinglePathKeepsInnerNewlines(t *testing.T) {
	for _, tc := range []struct {
		in   string
		want string
		ok   bool
	}{
		{"/a/b\n", "/a/b", true},
		{"/ro\not\n", "/ro\not", true},
		{"/a\n\n", "/a\n", true},
		{"/a", "", false},
		{"\n", "", false},
		{"", "", false},
	} {
		got, ok := singlePath([]byte(tc.in))
		if ok != tc.ok || (ok && got != tc.want) {
			t.Errorf("singlePath(%q) = %q, %v; want %q, %v", tc.in, got, ok, tc.want, tc.ok)
		}
	}
}

// TestRunMatchesGitOnHalfPopulatedSubmodules: for a gitlink directory in
// every half-populated shape, the superproject's status through gitcmd
// succeeds or fails exactly as plain git's does, and reports the same
// output when it succeeds. Git skips a gitlink with no .git (or a dangling
// .git link) and fails outright on a .git it does not accept as a
// repository; Gortex must neither refuse what git runs nor hide what git
// would descend into. A real submodule beside it is reported as usual.
func TestRunMatchesGitOnHalfPopulatedSubmodules(t *testing.T) {
	shapes := []struct {
		name     string
		make     func(t *testing.T, fake string)
		populate bool // what git itself accepts
	}{
		{"no .git", func(t *testing.T, fake string) { writeTestFile(t, filepath.Join(fake, "x"), "x\n") }, false},
		{"dangling .git link", func(t *testing.T, fake string) {
			if err := os.MkdirAll(fake, 0o755); err != nil {
				t.Fatal(err)
			}
			if err := os.Symlink(filepath.Join(fake, "missing"), filepath.Join(fake, ".git")); err != nil {
				t.Skipf("symlink: %v", err)
			}
		}, false},
		{"HEAD only", func(t *testing.T, fake string) {
			writeTestFile(t, filepath.Join(fake, ".git", "HEAD"), "ref: refs/heads/main\n")
		}, false},
		{"HEAD and refs, no objects", func(t *testing.T, fake string) {
			writeTestFile(t, filepath.Join(fake, ".git", "HEAD"), "ref: refs/heads/main\n")
			writeTestFile(t, filepath.Join(fake, ".git", "refs", "heads", ".keep"), "")
		}, false},
		{"gitfile to nowhere", func(t *testing.T, fake string) {
			writeTestFile(t, filepath.Join(fake, ".git"), "gitdir: "+filepath.Join(fake, "nowhere")+"\n")
		}, false},
		{"minimal repository", func(t *testing.T, fake string) {
			writeTestFile(t, filepath.Join(fake, ".git", "HEAD"), "ref: refs/heads/main\n")
			writeTestFile(t, filepath.Join(fake, ".git", "objects", ".keep"), "")
			writeTestFile(t, filepath.Join(fake, ".git", "refs", ".keep"), "")
		}, true},
	}
	for _, shape := range shapes {
		t.Run(shape.name, func(t *testing.T) {
			root := initRepo(t)
			git := func(dir string, args ...string) {
				t.Helper()
				full := append([]string{"-C", dir, "-c", "user.name=t", "-c", "user.email=t@example.invalid"}, args...)
				if out, err := exec.Command("git", full...).CombinedOutput(); err != nil {
					t.Fatalf("git %v: %v: %s", args, err, out)
				}
			}
			real := filepath.Join(root, "real")
			git(root, "init", "--quiet", "real")
			writeTestFile(t, filepath.Join(real, "f.txt"), "one\n")
			git(real, "add", ".")
			git(real, "commit", "--quiet", "-m", "real")
			writeTestFile(t, filepath.Join(root, "top.txt"), "top\n")
			git(root, "add", "top.txt", "real")
			git(root, "update-index", "--add", "--cacheinfo", "160000,"+strings.Repeat("1", 40)+",fake")
			git(root, "commit", "--quiet", "-m", "root")
			fake := filepath.Join(root, "fake")
			shape.make(t, fake)
			writeTestFile(t, filepath.Join(real, "f.txt"), "two\n")

			if got := populated(fake); got != shape.populate {
				t.Fatalf("populated = %v, want %v (git's own view)", got, shape.populate)
			}
			for _, args := range [][]string{
				{"status", "--porcelain"},
				{"diff", "--name-status", "HEAD"},
			} {
				plain := exec.Command("git", append([]string{"-C", root}, args...)...)
				plain.Env = append(os.Environ(), "GIT_OPTIONAL_LOCKS=0")
				want, plainErr := plain.Output()
				got, err := Run(context.Background(), root, args...)
				if (err == nil) != (plainErr == nil) {
					t.Fatalf("git %v: gitcmd err = %v, plain git err = %v", args, err, plainErr)
				}
				if err == nil && string(got) != string(want) {
					t.Errorf("git %v through gitcmd =\n%q\nplain git =\n%q", args, got, want)
				}
			}
		})
	}
}

// TestIsGitDirectory pins the git-directory test against git's own rules.
func TestIsGitDirectory(t *testing.T) {
	mk := func(t *testing.T, files map[string]string, dirs ...string) string {
		t.Helper()
		d := t.TempDir()
		for _, sub := range dirs {
			if err := os.MkdirAll(filepath.Join(d, sub), 0o755); err != nil {
				t.Fatal(err)
			}
		}
		for name, content := range files {
			writeTestFile(t, filepath.Join(d, name), content)
		}
		return d
	}
	if !isGitDirectory(mk(t, map[string]string{"HEAD": "ref: refs/heads/main\n"}, "objects", "refs")) {
		t.Error("HEAD + objects + refs is a git directory")
	}
	if !isGitDirectory(mk(t, map[string]string{"HEAD": strings.Repeat("a", 40) + "\n"}, "objects", "refs")) {
		t.Error("a detached HEAD is a git directory")
	}
	if isGitDirectory(mk(t, map[string]string{"HEAD": "ref: refs/heads/main\n"})) {
		t.Error("HEAD alone is not a git directory")
	}
	// git also rejects a HEAD it cannot parse; accepting it is the safe
	// direction (a superset only costs a refusal).
	if !isGitDirectory(mk(t, map[string]string{"HEAD": "garbage\n"}, "objects", "refs")) {
		t.Error("any HEAD with objects and refs counts")
	}
	if !isGitDirectory(mk(t, map[string]string{"HEAD": strings.Repeat("a", 40) + "\njunk\n"}, "objects", "refs")) {
		t.Error("a HEAD with trailing data after the object id counts")
	}
	for _, name := range []string{" c", "c ", "c"} {
		d := mk(t, map[string]string{"HEAD": "ref: refs/heads/main\n", "commondir": name + "\n"})
		if err := os.MkdirAll(filepath.Join(d, name, "objects"), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.MkdirAll(filepath.Join(d, name, "refs"), 0o755); err != nil {
			t.Fatal(err)
		}
		if !isGitDirectory(d) {
			t.Errorf("commondir %q read literally must be found", name)
		}
	}
	common := mk(t, nil, "objects", "refs")
	if !isGitDirectory(mk(t, map[string]string{"HEAD": "ref: refs/heads/wt\n", "commondir": common + "\n"})) {
		t.Error("a linked worktree's git dir with a commondir is a git directory")
	}
}
