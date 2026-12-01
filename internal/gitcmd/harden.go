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
	out := make([]string, 0, 2*len(cfg))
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
	case "rev-parse", "symbolic-ref", "log", "show", "ls-tree", "rev-list",
		"merge-base", "for-each-ref", "show-ref", "name-rev", "diff-tree", "version":
		return true
	case "cat-file":
		return !slices.ContainsFunc(rest, func(a string) bool {
			return a == "--filters" || a == "--textconv" || strings.HasPrefix(a, "--path")
		})
	case "worktree":
		return len(rest) > 0 && rest[0] == "list"
	case "remote":
		return len(rest) > 0 && rest[0] == "get-url"
	case "config":
		return true
	}
	return false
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
		drivers, err := driverOverrides(ctx, dir)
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

// driverCacheTTL bounds how long a directory's driver list is reused even
// when no config file it was read from changed (a config.worktree or an
// include target created afterwards is not among those files).
const driverCacheTTL = 5 * time.Second

const driverCacheMax = 1024

type fileStamp struct {
	path    string
	size    int64
	modTime time.Time
}

type driverEntry struct {
	args    []string
	stamps  []fileStamp
	expires time.Time
}

var (
	driverMu    sync.Mutex
	driverCache = map[string]*driverEntry{}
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

func driverOverrides(ctx context.Context, dir string) ([]string, error) {
	key := dir
	if key == "" {
		if wd, err := os.Getwd(); err == nil {
			key = wd
		}
	}
	now := time.Now()
	driverMu.Lock()
	if e, ok := driverCache[key]; ok && now.Before(e.expires) && stampsValid(e.stamps) {
		args := e.args
		driverMu.Unlock()
		return args, nil
	}
	driverMu.Unlock()

	entries, err := listConfig(ctx, dir)
	if err != nil {
		return nil, err
	}
	args, err := overridesFor(entries)
	if err != nil {
		return nil, fmt.Errorf("gitcmd: %s: %w", key, err)
	}
	e := &driverEntry{args: args, stamps: stampOrigins(dir, entries), expires: now.Add(driverCacheTTL)}
	driverMu.Lock()
	if len(driverCache) >= driverCacheMax {
		clear(driverCache)
	}
	driverCache[key] = e
	driverMu.Unlock()
	return args, nil
}

func stampsValid(stamps []fileStamp) bool {
	for _, s := range stamps {
		info, err := os.Stat(s.path)
		if err != nil || info.Size() != s.size || !info.ModTime().Equal(s.modTime) {
			return false
		}
	}
	return true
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
		if info, err := os.Stat(path); err == nil {
			out = append(out, fileStamp{path: path, size: info.Size(), modTime: info.ModTime()})
		}
	}
	return out
}

type configEntry struct {
	scope, origin, key, value string
}

// listConfig reads every config entry visible from dir with its scope and
// origin. `git config` only reads files; it never runs a configured program.
func listConfig(ctx context.Context, dir string) ([]configEntry, error) {
	base := []string{}
	if dir != "" {
		base = append(base, "-C", dir)
	}
	base = append(base, staticConfig("config")...)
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

func runConfig(ctx context.Context, argv []string) ([]byte, error) {
	cmd := exec.CommandContext(ctx, "git", argv...)
	cmd.Env = Env(nil)
	platform.ConfigureBackgroundCommand(cmd)
	var stdout, stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr
	if err := cmd.Run(); err != nil {
		if ctxErr := ctx.Err(); ctxErr != nil && !errors.Is(err, ctxErr) {
			return nil, fmt.Errorf("git config: %w: %s (%w)", err, bytes.TrimSpace(stderr.Bytes()), ctxErr)
		}
		return nil, fmt.Errorf("git config: %w: %s", err, bytes.TrimSpace(stderr.Bytes()))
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

// overridesFor turns the visible config into -c overrides: every
// config-defined hook is disabled, and every filter command that comes from
// repository config is replaced by the user's own value for that key, or
// emptied (which git treats as "no filter") when the user has none.
func overridesFor(entries []configEntry) ([]string, error) {
	type filterKey struct{ name, verb string }
	type filterState struct {
		trusted    string
		hasTrusted bool
		last       configEntry
	}
	filters := map[filterKey]*filterState{}
	var filterOrder []filterKey
	hooks := map[string]bool{}

	for _, e := range entries {
		section, rest, ok := strings.Cut(e.key, ".")
		if !ok {
			continue
		}
		dot := strings.LastIndexByte(rest, '.')
		if dot <= 0 {
			continue
		}
		name, verb := rest[:dot], strings.ToLower(rest[dot+1:])
		switch strings.ToLower(section) {
		case "hook":
			if verb == "command" {
				hooks[name] = true
			}
		case "filter":
			if verb != "clean" && verb != "smudge" && verb != "process" {
				continue
			}
			k := filterKey{name, verb}
			st := filters[k]
			if st == nil {
				st = &filterState{}
				filters[k] = st
				filterOrder = append(filterOrder, k)
			}
			if trustedScope(e.scope) {
				st.trusted, st.hasTrusted = e.value, true
			}
			st.last = e
		}
	}

	var out []string
	blanked := map[string]bool{}
	var blankedOrder []string
	for _, k := range filterOrder {
		st := filters[k]
		if trustedScope(st.last.scope) || lfsCommands[strings.TrimSpace(st.last.value)] {
			continue
		}
		if err := checkDriverName("filter", k.name); err != nil {
			return nil, err
		}
		value := ""
		if st.hasTrusted {
			value = st.trusted
		}
		out = append(out, "-c", "filter."+k.name+"."+k.verb+"="+value)
		if value == "" && !blanked[k.name] {
			blanked[k.name] = true
			blankedOrder = append(blankedOrder, k.name)
		}
	}
	// An emptied filter that the repository marks required would make git
	// fail every command that touches a matching path.
	for _, name := range blankedOrder {
		out = append(out, "-c", "filter."+name+".required=false")
	}
	names := make([]string, 0, len(hooks))
	for name := range hooks {
		names = append(names, name)
	}
	slices.Sort(names)
	for _, name := range names {
		if err := checkDriverName("hook", name); err != nil {
			return nil, err
		}
		out = append(out, "-c", "hook."+name+".enabled=false")
	}
	return out, nil
}

// checkDriverName refuses a driver name that cannot be written as a -c key:
// git splits `-c key=value` at the first '=', so such an override would set
// a different key and leave the driver live. Refusing to run git is the
// only safe answer.
func checkDriverName(kind, name string) error {
	if name == "" || strings.ContainsAny(name, "=\n\x00") {
		return fmt.Errorf("repository config defines a %s driver named %q that cannot be neutralised; refusing to run git", kind, name)
	}
	return nil
}
