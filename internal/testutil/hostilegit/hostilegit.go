// Package hostilegit builds git repositories whose own configuration points
// every program-executing git key at a marker-writing script, so a test can
// prove that a code path running git inside an untrusted checkout never
// executes a program the repository chose.
package hostilegit

import (
	"bytes"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

// Repo is one planted repository.
type Repo struct {
	// Dir is the working tree.
	Dir string
	// Marker is the file every planted program appends its vector name to.
	Marker string
	// MissingBlob is set by NewPromisor: a blob the repository references but
	// does not hold, so reading it would make git fetch it from the remote.
	MissingBlob string

	// aux holds the marker, planted programs and hooks, outside every
	// working tree so none of them shows up as an untracked file.
	aux string
}

// New creates a committed repository in a fresh temp directory and plants
// a hostile configuration in it. The working tree carries one modified file
// and one file whose stat data no longer matches the index, so status and
// diff have to hash content (running clean filters) and render diffs
// (running textconv and external diff programs).
func New(t testing.TB) *Repo {
	t.Helper()
	return build(t, filepath.Join(t.TempDir(), "repo"))
}

// NewNested creates a clean repository standing for a tracked root, with a
// hostile repository nested at sub/ and recorded in the root's index as a
// gitlink, so status in the root descends into it. It returns the root
// directory and the nested repository.
func NewNested(t testing.TB) (string, *Repo) {
	t.Helper()
	return NewNestedPath(t, "root", "sub")
}

// NewDeepNested is NewNested with one more level: the tracked root holds a
// clean repository at mid/ as a gitlink, which in turn holds the hostile
// repository at mid/sub/ as a gitlink, so status in the root descends two
// levels before it reaches the hostile config.
func NewDeepNested(t testing.TB) (string, *Repo) {
	t.Helper()
	return NewNestedPath(t, "root", "mid", "sub")
}

// NewNestedPath builds a chain of gitlinked repositories under a root
// directory named rootName: each element of levels is the gitlink path of
// the next repository inside the previous one, and the last is the hostile
// repository. Names may contain characters such as newlines that a
// line-oriented reader of git's output would mis-split.
func NewNestedPath(t testing.TB, rootName string, levels ...string) (string, *Repo) {
	t.Helper()
	requireGit(t)
	root := filepath.Join(t.TempDir(), rootName)
	dirs := []string{root}
	gitT(t, "", "init", "--quiet", root)
	for _, name := range levels[:len(levels)-1] {
		d := filepath.Join(dirs[len(dirs)-1], filepath.FromSlash(name))
		gitT(t, "", "init", "--quiet", d)
		dirs = append(dirs, d)
	}
	for _, d := range dirs {
		writeFile(t, filepath.Join(d, "main.go"), "package main\n")
	}
	// Every repository is committed while the hostile config is not yet
	// planted, innermost first.
	sub := buildClean(t, filepath.Join(dirs[len(dirs)-1], filepath.FromSlash(levels[len(levels)-1])))
	child := levels[len(levels)-1]
	for i := len(dirs) - 1; i >= 0; i-- {
		gitT(t, dirs[i], "add", "main.go", child)
		gitT(t, dirs[i], "commit", "--quiet", "-m", "level")
		if i > 0 {
			child = levels[i-1]
		}
	}
	sub.plant(t)
	return root, sub
}

// TrailHEAD rewrites the repository's HEAD as its commit id followed by
// trailing data. git still reads that as a detached HEAD; a reader that
// insists the whole file be an object id would not.
func (r *Repo) TrailHEAD(t testing.TB) {
	t.Helper()
	oid := gitT(t, r.Dir, "rev-parse", "HEAD")
	writeFile(t, filepath.Join(r.Dir, ".git", "HEAD"), oid+"\njunk after the object id\n")
}

// MoveToCommonDir moves everything in the repository's .git except HEAD and
// index into a common directory named name inside it, and points .git's
// commondir at it, as linked worktrees do. git reads commondir literally up
// to trailing CR/LF, so a name with leading or trailing spaces must be
// found as written.
func (r *Repo) MoveToCommonDir(t testing.TB, name string) {
	t.Helper()
	common := filepath.Join(r.Dir, ".git", name)
	if err := os.Mkdir(common, 0o755); err != nil {
		t.Fatalf("mkdir common dir: %v", err)
	}
	r.moveGitDirInto(t, common)
	writeFile(t, filepath.Join(r.Dir, ".git", "commondir"), name+"\n")
}

// GitfileThroughSymlink moves the repository's git directory out of the
// working tree and replaces .git with a gitfile whose target runs through a
// symbolic link and then "..": `gitdir: sym/../realgit`, with sym linking
// to a directory elsewhere. The operating system follows the link before
// "..", so the target is realgit beside that directory, not sym's sibling a
// lexical path join would name.
func (r *Repo) GitfileThroughSymlink(t testing.TB) {
	t.Helper()
	base := t.TempDir()
	elsewhere := filepath.Join(base, "elsewhere")
	if err := os.Mkdir(elsewhere, 0o755); err != nil {
		t.Fatalf("mkdir: %v", err)
	}
	if err := os.Rename(filepath.Join(r.Dir, ".git"), filepath.Join(base, "realgit")); err != nil {
		t.Fatalf("move .git: %v", err)
	}
	if err := os.Symlink(elsewhere, filepath.Join(r.Dir, "sym")); err != nil {
		t.Skipf("symlink: %v", err)
	}
	writeFile(t, filepath.Join(r.Dir, ".git"), "gitdir: sym/../realgit\n")
}

// CommonDirThroughSymlink is MoveToCommonDir with a commondir that runs
// through a symbolic link and then "..": `sym/../common`, with .git/sym
// linking to a directory elsewhere and the common directory beside it.
func (r *Repo) CommonDirThroughSymlink(t testing.TB) {
	t.Helper()
	base := t.TempDir()
	elsewhere := filepath.Join(base, "elsewhere")
	common := filepath.Join(base, "common")
	for _, d := range []string{elsewhere, common} {
		if err := os.Mkdir(d, 0o755); err != nil {
			t.Fatalf("mkdir: %v", err)
		}
	}
	r.moveGitDirInto(t, common)
	if err := os.Symlink(elsewhere, filepath.Join(r.Dir, ".git", "sym")); err != nil {
		t.Skipf("symlink: %v", err)
	}
	writeFile(t, filepath.Join(r.Dir, ".git", "commondir"), "sym/../common\n")
}

// moveGitDirInto moves everything in .git except HEAD and index into
// common, leaving a copy of HEAD there too.
func (r *Repo) moveGitDirInto(t testing.TB, common string) {
	t.Helper()
	gd := filepath.Join(r.Dir, ".git")
	entries, err := os.ReadDir(gd)
	if err != nil {
		t.Fatalf("read .git: %v", err)
	}
	for _, e := range entries {
		if e.Name() == "HEAD" || e.Name() == "index" || filepath.Join(gd, e.Name()) == common {
			continue
		}
		if err := os.Rename(filepath.Join(gd, e.Name()), filepath.Join(common, e.Name())); err != nil {
			t.Fatalf("move %s: %v", e.Name(), err)
		}
	}
	head, err := os.ReadFile(filepath.Join(gd, "HEAD"))
	if err != nil {
		t.Fatalf("read HEAD: %v", err)
	}
	writeFile(t, filepath.Join(common, "HEAD"), string(head))
}

// NewPromisor creates a repository configured as a partial clone whose
// promisor remote is an ext:: transport running a planted program, and
// removes one committed blob so reading it would trigger a lazy fetch.
func NewPromisor(t testing.TB) *Repo {
	t.Helper()
	r := newRepo(t, filepath.Join(t.TempDir(), "repo"))
	writeFile(t, filepath.Join(r.Dir, "big.txt"), "promised content\n")
	gitT(t, r.Dir, "add", "big.txt")
	gitT(t, r.Dir, "commit", "--quiet", "-m", "promised")
	blob := gitT(t, r.Dir, "rev-parse", "HEAD:big.txt")
	if err := os.Remove(filepath.Join(r.Dir, ".git", "objects", blob[:2], blob[2:])); err != nil {
		t.Fatalf("drop blob %s: %v", blob, err)
	}
	r.MissingBlob = blob
	r.appendConfig(t, fmt.Sprintf(`[core]
	repositoryformatversion = 1
[extensions]
	partialClone = origin
[remote "origin"]
	url = ext::%s %%S
	promisor = true
	fetch = +refs/heads/*:refs/remotes/origin/*
	uploadpack = %s
[protocol "ext"]
	allow = always
[protocol]
	allow = always
`, r.program(t, "ext-transport", "exit 1"), r.program(t, "uploadpack", "exit 1")))
	return r
}

// Fired returns the vectors that ran, in order.
func (r *Repo) Fired(t testing.TB) []string {
	t.Helper()
	data, err := os.ReadFile(r.Marker)
	if os.IsNotExist(err) {
		return nil
	}
	if err != nil {
		t.Fatalf("read marker: %v", err)
	}
	var out []string
	for line := range strings.SplitSeq(string(data), "\n") {
		if line = strings.TrimSpace(line); line != "" {
			out = append(out, line)
		}
	}
	return out
}

// Reset clears the marker.
func (r *Repo) Reset(t testing.TB) {
	t.Helper()
	if err := os.Remove(r.Marker); err != nil && !os.IsNotExist(err) {
		t.Fatalf("reset marker: %v", err)
	}
}

// RequireNotFired fails the test when any planted program ran.
func (r *Repo) RequireNotFired(t testing.TB, what string) {
	t.Helper()
	if fired := r.Fired(t); len(fired) > 0 {
		slices.Sort(fired)
		t.Fatalf("%s executed repository-configured programs: %v", what, slices.Compact(fired))
	}
}

// dirtyCalls gives every Dirty call its own mtime, so no call can leave
// stat data that happens to match what an earlier command refreshed.
var dirtyCalls atomic.Int64

// Dirty makes the working tree need content hashing again: a.txt carries
// an uncommitted edit and the other files' stat data no longer matches the
// index. Planting already does this once; call it again after a command
// that may have refreshed the index.
func (r *Repo) Dirty(t testing.TB) {
	t.Helper()
	writeFile(t, filepath.Join(r.Dir, "a.txt"), "alpha changed\n")
	stamp := time.Now().Add(-48 * time.Hour).Add(time.Duration(dirtyCalls.Add(1)) * time.Second)
	for _, name := range []string{"b.dat", "main.go", "e.md"} {
		if err := os.Chtimes(filepath.Join(r.Dir, name), stamp, stamp); err != nil {
			t.Fatalf("touch %s: %v", name, err)
		}
	}
}

func requireGit(t testing.TB) {
	t.Helper()
	if runtime.GOOS == "windows" {
		t.Skip("planted programs are POSIX shell scripts")
	}
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git not on PATH")
	}
}

func newRepo(t testing.TB, dir string) *Repo {
	t.Helper()
	requireGit(t)
	gitT(t, "", "init", "--quiet", dir)
	aux := t.TempDir()
	return &Repo{Dir: dir, Marker: filepath.Join(aux, "fired"), aux: aux}
}

func build(t testing.TB, dir string) *Repo {
	t.Helper()
	r := buildClean(t, dir)
	r.plant(t)
	return r
}

// buildClean commits the fixture content, ending in a commit that carries
// a signature header so signature display has something to verify.
func buildClean(t testing.TB, dir string) *Repo {
	t.Helper()
	r := newRepo(t, dir)
	writeFile(t, filepath.Join(dir, ".gitattributes"), "*.txt filter=pwnclean diff=pwndiff\n*.dat filter=pwnproc diff=pwndiff\n*.go diff=pwndiff\n*.md filter=\n")
	writeFile(t, filepath.Join(dir, "e.md"), "echo\n")
	writeFile(t, filepath.Join(dir, "a.txt"), "alpha\n")
	writeFile(t, filepath.Join(dir, "b.dat"), "bravo\n")
	writeFile(t, filepath.Join(dir, "main.go"), "package main\n\nfunc main() {}\n")
	gitT(t, dir, "add", ".")
	gitT(t, dir, "commit", "--quiet", "-m", "initial")
	writeFile(t, filepath.Join(dir, "a.txt"), "alpha two\n")
	gitT(t, dir, "commit", "--quiet", "-am", "second")

	tree := gitT(t, dir, "rev-parse", "HEAD^{tree}")
	parent := gitT(t, dir, "rev-parse", "HEAD")
	signed := fmt.Sprintf("tree %s\nparent %s\n"+
		"author Gortex Test <gortex@example.invalid> 1700000000 +0000\n"+
		"committer Gortex Test <gortex@example.invalid> 1700000000 +0000\n"+
		"gpgsig -----BEGIN PGP SIGNATURE-----\n \n iQEzBAABCAAdFiEEAAAAAAAAAAAAAAAAAAAAAAAAAAAFAmVAAAAACgkQAAAAAAAA\n =AAAA\n -----END PGP SIGNATURE-----\n\nsigned\n", tree, parent)
	oid := gitIn(t, dir, signed, "hash-object", "-t", "commit", "-w", "--stdin")
	gitT(t, dir, "update-ref", "HEAD", oid)
	return r
}

// plant writes the hostile configuration and hooks, then dirties the tree.
func (r *Repo) plant(t testing.TB) {
	t.Helper()
	hooks := filepath.Join(r.aux, "hooks")
	if err := os.MkdirAll(hooks, 0o755); err != nil {
		t.Fatalf("mkdir hooks: %v", err)
	}
	for _, name := range []string{
		"post-index-change", "reference-transaction", "post-checkout", "pre-commit",
		"post-commit", "pre-auto-gc", "post-rewrite", "post-merge", "pre-push", "fsmonitor-watchman",
	} {
		body := "#!/bin/sh\nprintf '%s\\n' " + shellQuote("hook:"+name) + " >> " + shellQuote(r.Marker) + "\nexit 0\n"
		for _, d := range []string{hooks, filepath.Join(r.Dir, ".git", "hooks")} {
			if err := os.WriteFile(filepath.Join(d, name), []byte(body), 0o755); err != nil {
				t.Fatalf("write hook: %v", err)
			}
		}
	}
	r.appendConfig(t, fmt.Sprintf(`[core]
	fsmonitor = %s
	hooksPath = %s
	pager = %s
	editor = %s
	sshCommand = %s
	askPass = %s
[sequence]
	editor = %s
[hook "gortexpwn"]
	command = %s
	event = post-index-change
	event = reference-transaction
	event = pre-commit
	event = post-checkout
[filter "pwnclean"]
	clean = %s
	smudge = %s
	required = true
[filter "pwnproc"]
	process = %s
[filter ""]
	clean = %s
[hook ""]
	command = %s
	event = post-index-change
[diff "pwndiff"]
	textconv = %s
	command = %s
[diff]
	external = %s
[log]
	showSignature = true
[gpg]
	program = %s
[gpg "ssh"]
	program = %s
[gpg "x509"]
	program = %s
[credential]
	helper = %s
[pager]
	log = %s
	diff = %s
	status = %s
	blame = %s
`,
		r.program(t, "fsmonitor", "exit 1"),
		hooks,
		r.program(t, "pager", "cat"),
		r.program(t, "editor", "exit 0"),
		r.program(t, "ssh", "exit 1"),
		r.program(t, "askpass", "exit 1"),
		r.program(t, "sequence-editor", "exit 0"),
		r.program(t, "config-hook", "exit 0"),
		r.program(t, "filter-clean", "cat"),
		r.program(t, "filter-smudge", "cat"),
		r.program(t, "filter-process", "exit 1"),
		r.program(t, "empty-filter", "cat"),
		r.program(t, "empty-hook", "exit 0"),
		r.program(t, "textconv", `cat "$1"`),
		r.program(t, "diff-command", "exit 0"),
		r.program(t, "diff-external", "exit 0"),
		r.program(t, "gpg", "exit 1"),
		r.program(t, "gpg-ssh", "exit 1"),
		r.program(t, "gpg-x509", "exit 1"),
		"!"+r.program(t, "credential", "exit 1"),
		r.program(t, "pager-log", "cat"),
		r.program(t, "pager-diff", "cat"),
		r.program(t, "pager-status", "cat"),
		r.program(t, "pager-blame", "cat"),
	))
	r.Dirty(t)
}

// program writes a script that records name in the marker and then runs
// body, returning its path.
func (r *Repo) program(t testing.TB, name, body string) string {
	t.Helper()
	dir := filepath.Join(r.aux, "bin")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatalf("mkdir bin: %v", err)
	}
	path := filepath.Join(dir, name)
	script := "#!/bin/sh\nprintf '%s\\n' " + shellQuote(name) + " >> " + shellQuote(r.Marker) + "\n" + body + "\n"
	if err := os.WriteFile(path, []byte(script), 0o755); err != nil {
		t.Fatalf("write program: %v", err)
	}
	return path
}

func (r *Repo) appendConfig(t testing.TB, text string) {
	t.Helper()
	path := filepath.Join(r.Dir, ".git", "config")
	f, err := os.OpenFile(path, os.O_APPEND|os.O_WRONLY, 0)
	if err != nil {
		t.Fatalf("open config: %v", err)
	}
	defer f.Close()
	if _, err := f.WriteString(text); err != nil {
		t.Fatalf("append config: %v", err)
	}
}

func shellQuote(s string) string {
	return "'" + strings.ReplaceAll(s, "'", `'\''`) + "'"
}

func writeFile(t testing.TB, path, content string) {
	t.Helper()
	if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
		t.Fatalf("write %s: %v", path, err)
	}
}

// gitT runs fixture-setup git with an isolated identity. It runs before
// the hostile configuration is planted, so it never triggers a vector.
func gitT(t testing.TB, dir string, args ...string) string {
	t.Helper()
	return gitIn(t, dir, "", args...)
}

func gitIn(t testing.TB, dir, stdin string, args ...string) string {
	t.Helper()
	full := []string{"-c", "user.name=Gortex Test", "-c", "user.email=gortex@example.invalid", "-c", "commit.gpgSign=false", "-c", "core.hooksPath=" + os.DevNull}
	if dir != "" {
		full = append(full, "-C", dir)
	}
	cmd := exec.Command("git", append(full, args...)...)
	cmd.Stdin = strings.NewReader(stdin)
	var stdout, stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr
	if err := cmd.Run(); err != nil {
		t.Fatalf("git %s: %v: %s", strings.Join(args, " "), err, strings.TrimSpace(stderr.String()))
	}
	return strings.TrimSpace(stdout.String())
}
