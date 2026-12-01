package gitcmd

// Repository-config hardening.
//
// Git reads the repository's own configuration (.git/config, config.worktree
// and anything they include) on every invocation, and several keys there name
// a program git runs: core.fsmonitor on any command that refreshes the index,
// filter.<driver>.clean/process whenever working-tree content is hashed,
// hooks on index and ref writes, diff.<driver>.textconv and diff.external when
// a diff is rendered, gpg.program when log.showSignature is set, and the
// transport, ssh, credential and upload-pack settings of a promisor remote
// when a partial clone fetches a missing object. Gortex runs git in every
// tracked checkout, including ones it did not create, so none of those may be
// honoured from repository config. Every git child Gortex starts is built
// here so the hardening cannot be skipped by one call site.
//
// What is applied, and why it is shaped this way:
//
//   - Static -c overrides on every call. Command-line config is read after
//     every config file, so it wins over the repository's value (and over
//     includes). The overrides also reach git's own child processes (a
//     submodule status, for one) through GIT_CONFIG_PARAMETERS.
//   - A fixed environment: no lazy fetch, no transport at all, no prompts, no
//     optional index writes. Gortex never fetches; a read that needs a missing
//     object fails locally instead.
//   - --no-ext-diff/--no-textconv on the diff-rendering subcommands, because
//     diff drivers are chosen per path by .gitattributes and there is no config
//     key that turns textconv off globally.
//   - Per-repository overrides for filter and config-hook drivers, which are
//     keyed by a driver name git cannot be told to ignore wholesale. The names
//     are read from `git config --list` (reading config executes nothing),
//     cached per directory and revalidated against the config files' stat
//     data. A filter driver defined in system or global config is the user's
//     own and is left alone unless repository config redefines it, in which
//     case the user's value is restored; the canonical git-lfs commands are
//     allowed from any scope so LFS checkouts keep their dirty detection.
//
// System config is deliberately still read (no GIT_CONFIG_NOSYSTEM): it is
// administrator-owned, not repository-controlled, and it is where Git for
// Windows installs the LFS filter.

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/zzet/gortex/internal/platform"
	"golang.org/x/sync/errgroup"
	"golang.org/x/sync/singleflight"
)

// staticConfig is applied to every git invocation.
func staticConfig(subcommand string) []string {
	cfg := []string{
		"core.fsmonitor=false",
		"core.pager=cat",
		"core.editor=:",
		"sequence.editor=:",
		"log.showSignature=false",
		"credential.helper=",
		"protocol.allow=never",
		"diff.submodule=short",
		"status.submoduleSummary=false",
		"submodule.recurse=false",
	}
	// rev-parse runs no hooks, and `rev-parse --git-path hooks` must keep
	// answering with the hooks directory the user configured (the git hook
	// installer asks it where to write).
	if subcommand != "rev-parse" {
		cfg = append(cfg, "core.hooksPath="+os.DevNull)
	}
	out := make([]string, 0, 1+2*len(cfg))
	out = append(out, "--no-pager")
	for _, kv := range cfg {
		out = append(out, "-c", kv)
	}
	return out
}

// fixedEnv is set on every git child, replacing any inherited value.
// GIT_ALLOW_PROTOCOL set to an empty list allows no transport at all and,
// unlike protocol.allow, also overrides per-protocol protocol.<name>.allow
// keys a repository may set; GIT_NO_LAZY_FETCH stops a partial clone from
// trying in the first place (git >= 2.44; older git still hits the empty
// allow list).
var fixedEnv = []string{
	"GIT_TERMINAL_PROMPT=0",
	"GIT_NO_LAZY_FETCH=1",
	"GIT_ALLOW_PROTOCOL=",
	"GIT_OPTIONAL_LOCKS=0",
	"GIT_PAGER=cat",
	"GIT_EDITOR=:",
	"GIT_SEQUENCE_EDITOR=:",
}

// Env returns base (os.Environ() when nil) with the hardening variables set.
func Env(base []string) []string {
	if base == nil {
		base = os.Environ()
	}
	env := make([]string, 0, len(base)+len(fixedEnv))
	for _, entry := range base {
		key, _, ok := strings.Cut(entry, "=")
		if ok && isFixedEnvKey(key) {
			continue
		}
		env = append(env, entry)
	}
	return append(env, fixedEnv...)
}

func isFixedEnvKey(key string) bool {
	for _, entry := range fixedEnv {
		fixed, _, _ := strings.Cut(entry, "=")
		if key == fixed {
			return true
		}
	}
	return false
}

// diffRenderFlags are inserted right after the subcommand.
var diffRenderFlags = map[string][]string{
	"diff":        {"--no-ext-diff", "--no-textconv"},
	"log":         {"--no-ext-diff", "--no-textconv"},
	"show":        {"--no-ext-diff", "--no-textconv"},
	"whatchanged": {"--no-ext-diff", "--no-textconv"},
	"blame":       {"--no-textconv"},
	"annotate":    {"--no-textconv"},
	"grep":        {"--no-textconv"},
}

// subcommandIndex returns the index of the subcommand in args, skipping
// git's global options, or -1.
func subcommandIndex(args []string) int {
	for i := 0; i < len(args); i++ {
		a := args[i]
		switch a {
		case "-C", "-c", "--git-dir", "--work-tree", "--namespace", "--exec-path", "--config-env", "--super-prefix":
			i++
			continue
		}
		if strings.HasPrefix(a, "-") {
			continue
		}
		return i
	}
	return -1
}

// readsNoWorktreeContent reports whether the command can neither hash
// working-tree content (running clean filters) nor write the index or refs
// (running hooks). Only these skip the per-repository driver lookup; every
// other subcommand pays it, so a subcommand added later is covered by
// default.
func readsNoWorktreeContent(args []string, sub int) bool {
	if sub < 0 {
		return true
	}
	rest := args[sub+1:]
	switch args[sub] {
	case "rev-parse", "log", "show", "ls-tree", "rev-list",
		"merge-base", "for-each-ref", "name-rev", "diff-tree", "version":
		return true
	case "show-ref":
		// Read-only except for --exclude-existing, which reads stdin.
		return !slices.Contains(rest, "--exclude-existing")
	case "symbolic-ref":
		// Reading is `symbolic-ref [-q] [--short] <name>`; a second operand
		// or --delete writes a ref (and runs the reference-transaction hook).
		return positional(rest) <= 1 && !slices.ContainsFunc(rest, func(a string) bool { return a == "-d" || a == "--delete" })
	case "cat-file":
		return !slices.ContainsFunc(rest, func(a string) bool {
			return a == "--filters" || a == "--textconv" || strings.HasPrefix(a, "--path")
		})
	case "worktree":
		return len(rest) > 0 && rest[0] == "list"
	case "remote":
		return len(rest) > 0 && rest[0] == "get-url"
	case "config":
		return configReadOnly(rest)
	}
	return false
}

// positional counts the operands among args (everything not a flag).
func positional(args []string) int {
	n := 0
	for _, a := range args {
		if !strings.HasPrefix(a, "-") {
			n++
		}
	}
	return n
}

// configReadOnly reports whether `git config <args>` only reads: a --get*
// or --list form, or the get/list subcommands.
func configReadOnly(args []string) bool {
	for _, a := range args {
		switch {
		case a == "--list", a == "-l", a == "--get", a == "--get-all", a == "--get-regexp",
			a == "--get-urlmatch", a == "--get-color", a == "--get-colorbool":
			return true
		case !strings.HasPrefix(a, "-"):
			return a == "get" || a == "list"
		}
	}
	return false
}

// mayDescendIntoSubmodules reports whether git may check a populated
// submodule for local changes by running itself inside it (status, the
// worktree diffs, describe --dirty, and anything with --recurse-submodules).
// That child reads the submodule's own config, so the superproject call
// must also carry the overrides that config needs. Index-only commands
// that never start such a child are exempt, to save the lookup.
func mayDescendIntoSubmodules(args []string, sub int) bool {
	if slices.Contains(args, "--recurse-submodules") {
		return true
	}
	switch args[sub] {
	case "update-index", "ls-files", "hash-object", "check-attr", "check-ignore":
		return false
	}
	return true
}

// hardenArgs returns the argv after "git": -C dir, the overrides, and args
// with diff-render flags inserted after the subcommand.
func hardenArgs(ctx context.Context, dir string, args []string) ([]string, error) {
	sub := subcommandIndex(args)
	name := ""
	if sub >= 0 {
		name = args[sub]
	}
	full := make([]string, 0, len(args)+32)
	if dir != "" {
		full = append(full, "-C", dir)
	}
	full = append(full, staticConfig(name)...)
	if !readsNoWorktreeContent(args, sub) {
		drivers, err := driverOverrides(ctx, dir, mayDescendIntoSubmodules(args, sub))
		if err != nil {
			return nil, err
		}
		full = append(full, drivers...)
	}
	if flags := diffRenderFlags[name]; sub >= 0 && len(flags) > 0 {
		full = append(full, args[:sub+1]...)
		full = append(full, flags...)
		return append(full, args[sub+1:]...), nil
	}
	return append(full, args...), nil
}

// Command returns `git [-C dir] args...` with the repository-config
// hardening applied, for callers that need the *exec.Cmd itself (a
// long-lived pipe, a custom stdin). It does not take a slot in the global
// limiter. A nil ctx means context.Background(); the child is bound to ctx
// as exec.CommandContext binds it.
func Command(ctx context.Context, dir string, args ...string) (*exec.Cmd, error) {
	return CommandEnv(ctx, dir, nil, args...)
}

// CommandEnv is Command with an explicit base environment (nil means the
// process environment). The hardening variables are applied on top of it.
func CommandEnv(ctx context.Context, dir string, env []string, args ...string) (*exec.Cmd, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	full, err := hardenArgs(ctx, dir, args)
	if err != nil {
		return nil, err
	}
	cmd := exec.CommandContext(ctx, "git", full...)
	cmd.Env = Env(env)
	platform.ConfigureBackgroundCommand(cmd)
	return cmd, nil
}

// ---- per-repository driver overrides ----
//
// A child git that the superproject starts inside a submodule inherits the
// superproject's -c overrides (git exports them in GIT_CONFIG_PARAMETERS)
// but reads the submodule's own config. Filter and hook drivers are named
// only in that config, so for a command that may descend into submodules the
// overrides of every populated submodule, found recursively, are added to
// the superproject's. Git still produces the output itself, so what a caller
// sees is unchanged.

// driverCacheTTL bounds how long a repository's driver policy is reused even
// when no config file it was read from changed (a config.worktree or an
// include target created afterwards is not among them). The gitlink list
// needs no TTL: the index file it is read from fully determines it.
const driverCacheTTL = 5 * time.Second

const driverCacheMax = 1024

// maxSubmoduleDepth bounds the nested-submodule walk.
const maxSubmoduleDepth = 16

// submoduleLookupWorkers bounds the concurrent lookups of one walk.
const submoduleLookupWorkers = 8

// repoRef names how a lookup reaches a repository. A superproject is found
// by discovery from dir, exactly as the caller's own git command finds it.
// A submodule is reached the way git's own child reaches it: run in the
// submodule's directory with GIT_DIR=.git, which follows a gitfile or a
// symlinked .git and skips the ownership check discovery applies.
type repoRef struct {
	dir       string
	submodule bool
}

func (r repoRef) prefix() []string {
	var p []string
	if r.dir != "" {
		p = append(p, "-C", r.dir)
	}
	if r.submodule {
		p = append(p, "--git-dir=.git")
	}
	return p
}

func (r repoRef) key() string {
	k := cacheKey(r.dir)
	if r.submodule {
		k += "\x00submodule"
	}
	return k
}

func cacheKey(dir string) string {
	if dir == "" {
		if wd, err := os.Getwd(); err == nil {
			return wd
		}
	}
	return dir
}

// fileStamp is a file's identity at the time a cache entry was built. A
// file that did not exist is stamped as missing, so its creation counts as
// a change.
type fileStamp struct {
	path    string
	missing bool
	info    os.FileInfo
}

func stampFile(path string) fileStamp {
	info, err := os.Stat(path)
	if err != nil {
		return fileStamp{path: path, missing: true}
	}
	return fileStamp{path: path, info: info}
}

func stampsValid(stamps []fileStamp) bool {
	for _, s := range stamps {
		info, err := os.Stat(s.path)
		if s.missing {
			if err == nil {
				return false
			}
			continue
		}
		// SameFile catches an index replaced by rename with an equal size
		// and mtime.
		if err != nil || !os.SameFile(s.info, info) || info.Size() != s.info.Size() || !info.ModTime().Equal(s.info.ModTime()) {
			return false
		}
	}
	return true
}

// lookupCache is a bounded, least-recently-used cache whose refreshes are
// single-flighted per key.
type lookupCache[T any] struct {
	mu      sync.Mutex
	entries map[string]*lookupItem[T]
	flight  singleflight.Group
}

type lookupItem[T any] struct {
	val     T
	stamps  []fileStamp
	expires time.Time // zero: valid while the stamps are
	used    time.Time
}

func (c *lookupCache[T]) get(key string) (T, bool) {
	now := time.Now()
	c.mu.Lock()
	e, ok := c.entries[key]
	if ok {
		e.used = now
	}
	c.mu.Unlock()
	var zero T
	if !ok || (!e.expires.IsZero() && !now.Before(e.expires)) || !stampsValid(e.stamps) {
		return zero, false
	}
	return e.val, true
}

func (c *lookupCache[T]) put(key string, val T, stamps []fileStamp, ttl time.Duration) {
	now := time.Now()
	e := &lookupItem[T]{val: val, stamps: stamps, used: now}
	if ttl > 0 {
		e.expires = now.Add(ttl)
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.entries == nil {
		c.entries = map[string]*lookupItem[T]{}
	}
	if _, ok := c.entries[key]; !ok && len(c.entries) >= driverCacheMax {
		oldest, oldestKey := now, ""
		for k, it := range c.entries {
			if !it.used.After(oldest) {
				oldest, oldestKey = it.used, k
			}
		}
		delete(c.entries, oldestKey)
	}
	c.entries[key] = e
}

// load returns the cached value for key or builds it once for all
// concurrent callers. A build that failed only because the context of the
// caller that ran it ended is retried by a caller whose context is live.
func (c *lookupCache[T]) load(ctx context.Context, key string, build func(context.Context) (T, []fileStamp, time.Duration, error)) (T, error) {
	if v, ok := c.get(key); ok {
		return v, nil
	}
	do := func() (any, error) {
		if v, ok := c.get(key); ok {
			return v, nil
		}
		v, stamps, ttl, err := build(ctx)
		if err != nil {
			return v, err
		}
		c.put(key, v, stamps, ttl)
		return v, nil
	}
	v, err, _ := c.flight.Do(key, do)
	if err != nil && ctx.Err() == nil && (errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded)) {
		v, err = do()
	}
	if err != nil {
		var zero T
		return zero, err
	}
	return v.(T), nil
}

var (
	policyCache  lookupCache[*repoPolicy]
	gitlinkCache lookupCache[gitlinkSet]
)

// lfsCommands are the commands `git lfs install` writes, in any scope. They
// run the user's own git-lfs binary from PATH.
var lfsCommands = map[string]bool{
	"git-lfs clean -- %f":           true,
	"git-lfs smudge -- %f":          true,
	"git-lfs smudge --skip -- %f":   true,
	"git-lfs filter-process":        true,
	"git-lfs filter-process --skip": true,
}

// runsGitLFS reports whether a filter command starts git-lfs, directly or
// as `git lfs`.
func runsGitLFS(command string) bool {
	f := strings.Fields(command)
	if len(f) == 0 {
		return false
	}
	prog := strings.TrimSuffix(strings.ToLower(filepath.Base(f[0])), ".exe")
	return prog == "git-lfs" || (prog == "git" && len(f) > 1 && f[1] == "lfs")
}

// driverOverrides returns the -c overrides for dir's repository and, when
// withSubmodules is set, for every populated submodule below it.
func driverOverrides(ctx context.Context, dir string, withSubmodules bool) ([]string, error) {
	root, err := policyFor(ctx, repoRef{dir: dir})
	if err != nil {
		return nil, err
	}
	policies := []*repoPolicy{root}
	if withSubmodules {
		subs, err := populatedSubmodules(ctx, dir)
		if err != nil {
			return nil, err
		}
		subPolicies := make([]*repoPolicy, len(subs))
		g, gctx := errgroup.WithContext(ctx)
		g.SetLimit(submoduleLookupWorkers)
		for i, sub := range subs {
			g.Go(func() error {
				p, err := policyFor(gctx, repoRef{dir: sub, submodule: true})
				if err != nil {
					return fmt.Errorf("submodule %s: %w", sub, err)
				}
				subPolicies[i] = p
				return nil
			})
		}
		if err := g.Wait(); err != nil {
			return nil, err
		}
		policies = append(policies, subPolicies...)
	}
	args, err := argsFor(policies)
	if err != nil {
		return nil, fmt.Errorf("gitcmd: %s: %w", cacheKey(dir), err)
	}
	return args, nil
}

func policyFor(ctx context.Context, r repoRef) (*repoPolicy, error) {
	return policyCache.load(ctx, r.key(), func(ctx context.Context) (*repoPolicy, []fileStamp, time.Duration, error) {
		entries, err := listConfig(ctx, r)
		if err != nil {
			return nil, nil, 0, err
		}
		return newRepoPolicy(entries), stampOrigins(r.dir, entries), driverCacheTTL, nil
	})
}

// populatedSubmodules returns the working trees of every populated
// submodule of dir's repository, nested ones included, walking one level
// at a time with bounded concurrency.
func populatedSubmodules(ctx context.Context, dir string) ([]string, error) {
	var out []string
	seen := map[string]bool{}
	level := []repoRef{{dir: dir}}
	for depth := 1; len(level) > 0; depth++ {
		if depth > maxSubmoduleDepth {
			return nil, fmt.Errorf("gitcmd: submodules nested deeper than %d below %s; refusing to run git", maxSubmoduleDepth, cacheKey(dir))
		}
		sets := make([]gitlinkSet, len(level))
		g, gctx := errgroup.WithContext(ctx)
		g.SetLimit(submoduleLookupWorkers)
		for i, r := range level {
			g.Go(func() error {
				set, err := gitlinksFor(gctx, r)
				sets[i] = set
				return err
			})
		}
		if err := g.Wait(); err != nil {
			return nil, err
		}
		var next []repoRef
		for _, set := range sets {
			for _, link := range set.links {
				sub := filepath.Join(set.top, filepath.FromSlash(link))
				if seen[sub] || !populated(sub) {
					continue
				}
				seen[sub] = true
				out = append(out, sub)
				next = append(next, repoRef{dir: sub, submodule: true})
			}
		}
		level = next
	}
	return out, nil
}

// gitlinkSet is a repository's working-tree top and its gitlink paths
// (slash-separated, relative to top).
type gitlinkSet struct {
	top   string
	links []string
}

// gitlinksFor lists the gitlink entries in the index of r's repository,
// cached for as long as the index file is unchanged. The index is read
// directly when its format allows, and through `git ls-files` otherwise.
func gitlinksFor(ctx context.Context, r repoRef) (gitlinkSet, error) {
	return gitlinkCache.load(ctx, r.key(), func(ctx context.Context) (gitlinkSet, []fileStamp, time.Duration, error) {
		top, index, hashSize, err := locateIndex(ctx, r)
		if err != nil {
			return gitlinkSet{}, nil, 0, err
		}
		if top == "" {
			// Not a working tree: nothing to descend into, and the caller's
			// own git command reports the problem. Kept only briefly, so a
			// repository created here later is seen.
			return gitlinkSet{}, nil, driverCacheTTL, nil
		}
		stamp := stampFile(index)
		var links []string
		ok := false
		if hashSize > 0 {
			links, ok = readIndexGitlinks(index, hashSize)
		}
		if !ok {
			listed, err := runConfig(ctx, append(append(repoRef{dir: top, submodule: r.submodule}.prefix(), staticConfig("ls-files")...), "ls-files", "--stage", "-z"))
			if err != nil {
				return gitlinkSet{}, nil, 0, err
			}
			links = nil
			for _, rec := range strings.Split(string(listed), "\x00") {
				meta, path, found := strings.Cut(rec, "\t")
				if found && strings.HasPrefix(meta, "160000 ") && !slices.Contains(links, path) {
					links = append(links, path)
				}
			}
		}
		return gitlinkSet{top: top, links: links}, []fileStamp{stamp}, 0, nil
	})
}

// errUnexpectedRevParse is a rev-parse answer whose shape the submodule
// lookup does not recognise. Treating it as "no submodules" would let a
// submodule's own drivers run, so the lookup fails and git is not run.
var errUnexpectedRevParse = errors.New("gitcmd: unexpected rev-parse output; refusing to run git")

// singlePath returns rev-parse output that holds exactly one path: the
// output minus its one trailing newline. A path may itself contain
// newlines, so nothing else is split off.
func singlePath(out []byte) (string, bool) {
	s, ok := strings.CutSuffix(string(out), "\n")
	return s, ok && s != ""
}

// locateIndex finds the working-tree top, the index file and the object id
// width (0 when unknown) of r's repository. Each path comes from its own
// rev-parse answer so a newline inside one cannot be mistaken for a
// separator. top is "" when r is not inside a working tree; for a
// superproject that is not an error (the caller's own command fails the
// same way), for a submodule git would look inside, it is.
func locateIndex(ctx context.Context, r repoRef) (top, index string, hashSize int, err error) {
	base := append(r.prefix(), staticConfig("rev-parse")...)
	out, err := runConfig(ctx, append(base, "rev-parse", "--show-toplevel"))
	if err != nil {
		if ctxErr := ctx.Err(); ctxErr != nil {
			return "", "", 0, ctxErr
		}
		if r.submodule {
			return "", "", 0, fmt.Errorf("submodule %s: %w", r.dir, err)
		}
		return "", "", 0, nil
	}
	top, ok := singlePath(out)
	if !ok || !filepath.IsAbs(top) {
		return "", "", 0, errUnexpectedRevParse
	}
	// The object format is a fixed token, printed first, so everything
	// after its line is the index path.
	if out, err = runConfig(ctx, append(base, "rev-parse", "--show-object-format", "--git-path", "index")); err == nil {
		format, rest, found := strings.Cut(string(out), "\n")
		switch {
		case !found:
			return "", "", 0, errUnexpectedRevParse
		case format == "sha1":
			hashSize = 20
		case format == "sha256":
			hashSize = 32
		}
		out = []byte(rest)
	} else if ctx.Err() == nil {
		// git without --show-object-format: the index is listed by git.
		out, err = runConfig(ctx, append(base, "rev-parse", "--git-path", "index"))
	}
	if err != nil {
		if ctxErr := ctx.Err(); ctxErr != nil {
			return "", "", 0, ctxErr
		}
		return "", "", 0, err
	}
	index, ok = singlePath(out)
	if !ok {
		return "", "", 0, errUnexpectedRevParse
	}
	if !filepath.IsAbs(index) {
		index = filepath.Join(cacheKey(r.dir), index)
	}
	return top, index, hashSize, nil
}

// populated reports whether git would look inside the submodule at sub:
// its .git (followed if it is a symbolic link) is, or is a gitfile pointing
// at, what git itself accepts as a git directory. A directory git does not
// accept is skipped by git too (or makes git fail outright), so no driver
// of it can run; one it does accept is walked, and a lookup failing there
// refuses to run git. Every test here is at most as strict as git's, and
// where git reads a path more literally than a lenient reading would, both
// readings are tried.
func populated(sub string) bool {
	dotgit := filepath.Join(sub, ".git")
	info, err := os.Stat(dotgit)
	if err != nil {
		return false
	}
	if info.IsDir() {
		return isGitDirectory(dotgit)
	}
	data, err := os.ReadFile(dotgit)
	if err != nil {
		return false
	}
	// git takes everything after "gitdir: " up to trailing CR/LF; a lenient
	// reading also trims spaces.
	var targets []string
	if rest, ok := strings.CutPrefix(string(data), "gitdir: "); ok {
		targets = append(targets, strings.TrimRight(rest, "\r\n"))
	}
	if rest, ok := strings.CutPrefix(strings.TrimSpace(string(data)), "gitdir:"); ok {
		targets = append(targets, strings.TrimSpace(rest))
	}
	for _, target := range targets {
		if target == "" {
			continue
		}
		if !filepath.IsAbs(target) {
			target = filepath.Join(sub, target)
		}
		if isGitDirectory(target) {
			return true
		}
	}
	return false
}

// isGitDirectory is a superset of git's is_git_directory: a HEAD that
// exists (git also checks its content; any content is accepted here), and
// objects/ and refs/ in the directory or in the common directory its
// commondir file names. git reads commondir up to trailing CR/LF; the
// space-trimmed and first-line readings are tried as well. Reporting a
// directory git rejects as one only costs a refusal; the reverse would let
// its drivers run unseen.
func isGitDirectory(dir string) bool {
	if _, err := os.Lstat(filepath.Join(dir, "HEAD")); err != nil {
		return false
	}
	dirs := []string{dir}
	if data, err := os.ReadFile(filepath.Join(dir, "commondir")); err == nil {
		raw := strings.TrimRight(string(data), "\r\n")
		first, _, _ := strings.Cut(string(data), "\n")
		for _, c := range []string{raw, strings.TrimSpace(raw), strings.TrimRight(first, "\r")} {
			if c == "" {
				continue
			}
			if !filepath.IsAbs(c) {
				c = filepath.Join(dir, c)
			}
			dirs = append(dirs, c)
		}
	}
	for _, d := range dirs {
		_, objErr := os.Stat(filepath.Join(d, "objects"))
		_, refErr := os.Stat(filepath.Join(d, "refs"))
		if objErr == nil && refErr == nil {
			return true
		}
	}
	return false
}

func stampOrigins(dir string, entries []configEntry) []fileStamp {
	seen := map[string]bool{}
	var out []fileStamp
	for _, e := range entries {
		path, ok := strings.CutPrefix(e.origin, "file:")
		if !ok || path == "" {
			continue
		}
		if !filepath.IsAbs(path) && dir != "" {
			path = filepath.Join(dir, path)
		}
		if seen[path] {
			continue
		}
		seen[path] = true
		if st := stampFile(path); !st.missing {
			out = append(out, st)
		}
	}
	return out
}

type configEntry struct {
	scope, origin, key, value string
}

// listConfig reads every config entry visible to r's repository with its
// scope and origin. `git config` only reads files; it never runs a
// configured program.
func listConfig(ctx context.Context, r repoRef) ([]configEntry, error) {
	base := append(r.prefix(), staticConfig("config")...)
	out, err := runConfig(ctx, append(base, "config", "--null", "--show-origin", "--show-scope", "--list"))
	if err == nil {
		return parseConfigList(out, true), nil
	}
	// git < 2.26 has no --show-scope; every entry is then treated as
	// repository config.
	out, err2 := runConfig(ctx, append(base, "config", "--null", "--show-origin", "--list"))
	if err2 != nil {
		return nil, err
	}
	return parseConfigList(out, false), nil
}

// runConfig runs one of the lookups above. They never start a configured
// program, and they go straight to exec rather than through hardenArgs so
// the lookup cannot recurse into itself.
func runConfig(ctx context.Context, argv []string) ([]byte, error) {
	cmd := exec.CommandContext(ctx, "git", argv...)
	cmd.Env = Env(nil)
	platform.ConfigureBackgroundCommand(cmd)
	var stdout, stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr
	if err := cmd.Run(); err != nil {
		name := "git"
		if sub := subcommandIndex(argv); sub >= 0 {
			name += " " + argv[sub]
		}
		if ctxErr := ctx.Err(); ctxErr != nil && !errors.Is(err, ctxErr) {
			return nil, fmt.Errorf("%s: %w: %s (%w)", name, err, bytes.TrimSpace(stderr.Bytes()), ctxErr)
		}
		return nil, fmt.Errorf("%s: %w: %s", name, err, bytes.TrimSpace(stderr.Bytes()))
	}
	return stdout.Bytes(), nil
}

func parseConfigList(out []byte, withScope bool) []configEntry {
	fields := strings.Split(string(out), "\x00")
	width := 2
	if withScope {
		width = 3
	}
	var entries []configEntry
	for i := 0; i+width <= len(fields); i += width {
		var e configEntry
		j := i
		if withScope {
			e.scope = fields[j]
			j++
		}
		e.origin = fields[j]
		e.key, e.value, _ = strings.Cut(fields[j+1], "\n")
		entries = append(entries, e)
	}
	return entries
}

func trustedScope(scope string) bool {
	return scope == "system" || scope == "global" || scope == "command"
}

type filterKey struct{ name, verb string }

// filterDecision is one repository's answer for one filter command key.
type filterDecision struct {
	// keep is true when the effective value is the user's own (system,
	// global or command-line scope) or a canonical git-lfs command, and is
	// safe to run in this repository.
	keep bool
	// value is the effective value when keep is set, and otherwise the
	// replacement: the user's own value for the key, or "" (no filter).
	value string
}

// repoPolicy is what one repository's visible config needs overridden.
type repoPolicy struct {
	filters map[filterKey]filterDecision
	order   []filterKey
	hooks   []string // sorted names of config-defined hooks
	// lfsUnsafe is set when repository config defines git-lfs extension
	// commands (lfs.extension.<name>.clean/smudge), which git-lfs runs from
	// inside its own filter: no git-lfs filter may run in this repository.
	lfsUnsafe bool
}

// lfsAllows reports whether a filter command may run in this repository:
// anything but git-lfs when the repository defines git-lfs extensions.
func (p *repoPolicy) lfsAllows(command string) bool {
	return !p.lfsUnsafe || !runsGitLFS(command)
}

// splitDriverKey splits section.<name>.verb. The name may be empty
// (`[filter ""]`), which git honours as a driver named "".
func splitDriverKey(key string) (section, name, verb string, ok bool) {
	section, rest, found := strings.Cut(key, ".")
	if !found {
		return "", "", "", false
	}
	dot := strings.LastIndexByte(rest, '.')
	if dot < 0 {
		return "", "", "", false // no subsection: not a driver
	}
	return strings.ToLower(section), rest[:dot], strings.ToLower(rest[dot+1:]), true
}

func newRepoPolicy(entries []configEntry) *repoPolicy {
	type state struct {
		trusted    string
		hasTrusted bool
		last       configEntry
	}
	states := map[filterKey]*state{}
	p := &repoPolicy{filters: map[filterKey]filterDecision{}}
	hooks := map[string]bool{}
	for _, e := range entries {
		if strings.HasPrefix(strings.ToLower(e.key), "lfs.extension.") && !trustedScope(e.scope) {
			p.lfsUnsafe = true
		}
		section, name, verb, ok := splitDriverKey(e.key)
		if !ok {
			continue
		}
		switch section {
		case "hook":
			if verb == "command" {
				hooks[name] = true
			}
		case "filter":
			if verb != "clean" && verb != "smudge" && verb != "process" {
				continue
			}
			k := filterKey{name, verb}
			st := states[k]
			if st == nil {
				st = &state{}
				states[k] = st
				p.order = append(p.order, k)
			}
			if trustedScope(e.scope) {
				st.trusted, st.hasTrusted = e.value, true
			}
			st.last = e
		}
	}
	for _, k := range p.order {
		st := states[k]
		value := st.last.value
		if (trustedScope(st.last.scope) || lfsCommands[strings.TrimSpace(value)]) && p.lfsAllows(value) {
			p.filters[k] = filterDecision{keep: true, value: value}
			continue
		}
		d := filterDecision{}
		if st.hasTrusted && p.lfsAllows(st.trusted) {
			d.value = st.trusted
		}
		p.filters[k] = d
	}
	for name := range hooks {
		p.hooks = append(p.hooks, name)
	}
	slices.Sort(p.hooks)
	return p
}

// argsFor merges the policies of a repository (first) and its submodules
// into one -c list. A filter key is overridden when any of them needs it,
// to a value that is safe for all of them: the first repository's own kept
// value when it has one, else another kept value, else the replacement —
// never a git-lfs command when any of them defines git-lfs extensions.
// Every config hook of any of them is disabled.
func argsFor(policies []*repoPolicy) ([]string, error) {
	lfsUnsafe := false
	var order []filterKey
	seen := map[filterKey]bool{}
	for _, p := range policies {
		lfsUnsafe = lfsUnsafe || p.lfsUnsafe
		for _, k := range p.order {
			if !seen[k] {
				seen[k] = true
				order = append(order, k)
			}
		}
	}
	usable := func(v string) bool { return !lfsUnsafe || !runsGitLFS(v) }
	var out []string
	blanked := map[string]bool{}
	var blankedOrder []string
	for _, k := range order {
		needs := false
		var candidates []string // in preference order
		var rootKept, otherKept, replacement []string
		for i, p := range policies {
			d, ok := p.filters[k]
			if !ok {
				continue
			}
			switch {
			case !d.keep || !usable(d.value):
				needs = true
				replacement = append(replacement, d.value)
			case i == 0:
				rootKept = append(rootKept, d.value)
			default:
				otherKept = append(otherKept, d.value)
			}
		}
		if !needs {
			continue
		}
		if err := checkDriverName("filter", k.name); err != nil {
			return nil, err
		}
		candidates = append(append(append(candidates, rootKept...), otherKept...), replacement...)
		value := ""
		for _, c := range candidates {
			if usable(c) {
				value = c
				break
			}
		}
		out = append(out, "-c", "filter."+k.name+"."+k.verb+"="+value)
		if value == "" && !blanked[k.name] {
			blanked[k.name] = true
			blankedOrder = append(blankedOrder, k.name)
		}
	}
	// An emptied filter that a repository marks required would make git
	// fail every command that touches a matching path.
	for _, name := range blankedOrder {
		out = append(out, "-c", "filter."+name+".required=false")
	}
	var hooks []string
	for _, p := range policies {
		hooks = append(hooks, p.hooks...)
	}
	slices.Sort(hooks)
	for _, name := range slices.Compact(hooks) {
		if err := checkDriverName("hook", name); err != nil {
			return nil, err
		}
		out = append(out, "-c", "hook."+name+".enabled=false")
	}
	return out, nil
}

// overridesFor is argsFor for a single repository's config.
func overridesFor(entries []configEntry) ([]string, error) {
	return argsFor([]*repoPolicy{newRepoPolicy(entries)})
}

// checkDriverName refuses a driver name that cannot be written as a -c key:
// git splits `-c key=value` at the first '=', so such an override would set
// a different key and leave the driver live. Refusing to run git is the
// only safe answer. An empty name is fine: `-c filter..clean=` addresses
// the driver named "".
func checkDriverName(kind, name string) error {
	if strings.ContainsAny(name, "=\n\x00") {
		return fmt.Errorf("repository config defines a %s driver named %q that cannot be neutralised; refusing to run git", kind, name)
	}
	return nil
}
