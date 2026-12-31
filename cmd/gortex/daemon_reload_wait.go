package main

import (
	"fmt"
	"io"
	"path/filepath"
	"strings"
	"time"

	"github.com/zzet/gortex/internal/daemon"
	"github.com/zzet/gortex/internal/pathkey"
)

// reloadNotReady is why a scope is not ready yet, or why it never will be.
type reloadNotReady struct {
	// failed is an indexing failure: waiting longer cannot clear it.
	failed bool
	reason string
}

func (r reloadNotReady) Error() string { return r.reason }

// reloadScopeReady reports whether the graph for scope is ready. An empty
// scope is the whole workspace: every tracked repository. A scope that names
// nothing is a failure, not something to keep waiting for.
func reloadScopeReady(st daemon.StatusResponse, scope string) *reloadNotReady {
	repos := reloadScopeRepos(st, scope)
	if scope != "" && len(repos) == 0 {
		return &reloadNotReady{failed: true, reason: fmt.Sprintf("no tracked repository matches %q", scope)}
	}
	var pending []string
	for _, repo := range repos {
		if reason := repoNotReady(repo); reason != nil {
			if reason.failed {
				return reason
			}
			pending = append(pending, reason.reason)
		}
	}
	if len(pending) == 0 {
		return nil
	}
	return &reloadNotReady{reason: strings.Join(pending, "; ")}
}

// isExplicitPathScope reports whether scope should be interpreted as a path
// operand rather than a repository name or prefix. Bare names like
// "absent-label" or "target" must not be resolved against the current working
// directory when running inside a tracked repository.
func isExplicitPathScope(scope string) bool {
	if scope == "." || scope == ".." {
		return true
	}
	if filepath.IsAbs(scope) {
		return true
	}
	return strings.ContainsAny(scope, `/\`)
}

// reloadScopeRepos is the status rows the wait applies to: every tracked
// repository, or the ones scope names by path or by name. When scope is an
// explicit path inside nested checkouts, only the most specific matching
// checkout is returned.
func reloadScopeRepos(st daemon.StatusResponse, scope string) []daemon.TrackedRepoStatus {
	if scope == "" {
		return st.TrackedRepos
	}
	if !isExplicitPathScope(scope) {
		var byName []daemon.TrackedRepoStatus
		for _, repo := range st.TrackedRepos {
			if scope == repo.Name || scope == repo.Prefix {
				byName = append(byName, repo)
			}
		}
		return byName
	}
	var byPath []daemon.TrackedRepoStatus
	for _, repo := range st.TrackedRepos {
		if repo.Path != "" && (pathkey.EqualPaths(repo.Path, scope) || pathkey.CanonicalHasPathPrefix(scope, repo.Path)) {
			byPath = append(byPath, repo)
		}
	}
	if len(byPath) > 1 {
		var specific []daemon.TrackedRepoStatus
		for _, candidate := range byPath {
			shadowed := false
			for _, other := range byPath {
				if other.Path != candidate.Path &&
					pathkey.CanonicalHasPathPrefix(other.Path, candidate.Path) &&
					!pathkey.EqualPaths(other.Path, candidate.Path) {
					shadowed = true
					break
				}
			}
			if !shadowed {
				specific = append(specific, candidate)
			}
		}
		byPath = specific
	}
	return byPath
}

// repoNotReady says why one repository's graph is not ready to trust. A load
// that ended in failure, or a degraded index, will not clear by waiting.
func repoNotReady(repo daemon.TrackedRepoStatus) *reloadNotReady {
	name := repo.Name
	if name == "" {
		name = repo.Prefix
	}
	if repo.Missing {
		reason := repo.LoadReason
		if reason == "" {
			reason = repo.StateReason
		}
		if reason == "" {
			reason = "checkout is missing on disk"
		}
		return &reloadNotReady{failed: true, reason: fmt.Sprintf("%s: %s", name, reason)}
	}
	if repo.LoadState == daemon.RepoStateFailed || repo.State == daemon.RepoStateFailed || repo.IndexDegraded {
		reason := repo.LoadReason
		if reason == "" {
			reason = repo.StateReason
		}
		if reason == "" {
			reason = repo.IndexHealthError
		}
		if reason == "" {
			reason = "indexing failed"
		}
		return &reloadNotReady{failed: true, reason: fmt.Sprintf("%s: %s", name, reason)}
	}
	if repo.Loading || repo.Rebuilding || repo.Unloaded {
		phase := repo.RebuildPhase
		if phase == "" {
			phase = "loading"
		}
		return &reloadNotReady{reason: fmt.Sprintf("%s: %s", name, phase)}
	}
	return nil
}

func reloadDetailMatchesPath(detail daemonReloadError, scope string, repos []daemon.TrackedRepoStatus) bool {
	if detail.Path == "" || !isExplicitPathScope(scope) {
		return false
	}
	if pathkey.EqualPaths(detail.Path, scope) {
		return true
	}
	if len(repos) == 0 || !pathkey.CanonicalHasPathPrefix(scope, detail.Path) {
		return false
	}
	for _, repo := range repos {
		if repo.Path != "" &&
			pathkey.CanonicalHasPathPrefix(repo.Path, detail.Path) &&
			!pathkey.EqualPaths(repo.Path, detail.Path) {
			return false
		}
	}
	return true
}

// matchingStructuredReloadErrors returns error messages whose structured Repo
// or Path identifier matches scope or one of repos.
func matchingStructuredReloadErrors(details []daemonReloadError, scope string, repos []daemon.TrackedRepoStatus) []string {
	if scope == "" || len(details) == 0 {
		return nil
	}
	var matched []string
	for _, detail := range details {
		if reloadDetailMatchesPath(detail, scope, repos) {
			matched = append(matched, detail.Message)
			continue
		}
		if detail.Repo == "" {
			continue
		}
		if detail.Repo == scope {
			matched = append(matched, detail.Message)
			continue
		}
		for _, repo := range repos {
			if detail.Repo == repo.Name || detail.Repo == repo.Prefix {
				matched = append(matched, detail.Message)
				break
			}
		}
	}
	return matched
}

// matchingReloadErrors returns reload error messages that pertain to scope
// (or to any repository already matched for scope). It prefers structured
// ErrorDetails when present and falls back to matching the full admitted
// repository identity inside legacy Errors strings.
func matchingReloadErrors(result daemonReloadResult, scope string, repos []daemon.TrackedRepoStatus, allRepos []daemon.TrackedRepoStatus) []string {
	if scope == "" {
		return result.Errors
	}
	if len(result.ErrorDetails) > 0 {
		var matched []string
		for _, detail := range result.ErrorDetails {
			if reloadDetailMatchesPath(detail, scope, repos) {
				matched = append(matched, detail.Message)
				continue
			}
			if detail.Repo != "" {
				if reloadErrorTargetMatches(detail.Repo, scope, repos) {
					matched = append(matched, detail.Message)
				}
				continue
			}
			if target := reloadErrorTarget(detail.Message, allRepos); target != "" && reloadErrorTargetMatches(target, scope, repos) {
				matched = append(matched, detail.Message)
			}
		}
		return matched
	}
	if len(result.Errors) == 0 {
		return nil
	}
	var matched []string
	for _, msg := range result.Errors {
		target := reloadErrorTarget(msg, allRepos)
		if target == "" {
			continue
		}
		if reloadErrorTargetMatches(target, scope, repos) {
			matched = append(matched, msg)
		}
	}
	return matched
}

func reloadErrorTargetMatches(target, scope string, repos []daemon.TrackedRepoStatus) bool {
	if target == scope {
		return true
	}
	for _, repo := range repos {
		if target == repo.Name || target == repo.Prefix {
			return true
		}
	}
	return false
}

var reloadErrorPrefixes = []string{
	"recover configured bare repository ",
	"reconcile recovered bare repository ",
	"stage configured bare repository ",
	"read tracking intents of ",
	"read checkout of ",
	"retire ",
	"recover ",
}

func reloadErrorTarget(msg string, knownRepos []daemon.TrackedRepoStatus) string {
	trimmed := strings.TrimSpace(msg)
	for _, verb := range reloadErrorPrefixes {
		if rest, found := strings.CutPrefix(trimmed, verb); found {
			trimmed = strings.TrimSpace(rest)
			break
		}
	}
	// Match the longest admitted repository identity first so names containing
	// colons (e.g. "team:app") are not truncated at the first colon.
	best := ""
	for _, repo := range knownRepos {
		for _, id := range []string{repo.Prefix, repo.Name} {
			if id == "" || len(id) <= len(best) {
				continue
			}
			if trimmed == id || strings.HasPrefix(trimmed, id+":") {
				best = id
			}
		}
	}
	if best != "" {
		return best
	}
	head, _, ok := strings.Cut(trimmed, ":")
	if !ok {
		return ""
	}
	return strings.TrimSpace(head)
}

// waitForReloadReady polls the daemon until the graph for scope is ready or
// the wait runs out. It returns only once the graph is ready; a timeout or an
// indexing failure is returned as an error, which the command turns into a
// nonzero exit.
func waitForReloadReady(out io.Writer, wait time.Duration, scope string, result daemonReloadResult) error {
	what := "every tracked repository"
	if scope != "" {
		what = scope
	}
	fmt.Fprintf(out, "[gortex daemon] waiting up to %s for %s to be ready\n", wait.Round(time.Second), what)
	deadline := time.Now().Add(wait)
	var last *reloadNotReady
	for {
		remaining := time.Until(deadline)
		if remaining <= 0 {
			break
		}
		timeout := remaining
		if controlTimeout := daemon.ControlTimeoutFor(daemon.ControlStatus); controlTimeout > 0 && timeout > controlTimeout {
			timeout = controlTimeout
		}
		st, err := fetchDaemonStatusWithTimeout(timeout)
		if err != nil {
			if !time.Now().Before(deadline) {
				last = &reloadNotReady{reason: err.Error()}
				break
			}
			return fmt.Errorf("reload applied, but status failed: %w", err)
		}
		if matched := matchingReloadErrors(result, scope, reloadScopeRepos(st, scope), st.TrackedRepos); len(matched) > 0 {
			return fmt.Errorf("reload applied, but repository errors occurred for %s: %s", scope, strings.Join(matched, "; "))
		}
		pending := reloadScopeReady(st, scope)
		if !time.Now().Before(deadline) {
			if pending != nil {
				if pending.failed {
					return fmt.Errorf("reload applied, but indexing failed: %s", pending.reason)
				}
				last = pending
			} else {
				last = &reloadNotReady{reason: "status returned after wait deadline"}
			}
			break
		}
		if pending == nil {
			fmt.Fprintln(out, "[gortex daemon] ready")
			return nil
		}
		if pending.failed {
			return fmt.Errorf("reload applied, but indexing failed: %s", pending.reason)
		}
		last = pending
		if !time.Now().Before(deadline) {
			break
		}
		time.Sleep(min(loadingWaitPoll, time.Until(deadline)))
	}
	reason := "deadline exceeded"
	if last != nil {
		reason = last.reason
	}
	return fmt.Errorf("reload applied, but %s was not ready after %s: %s", what, wait.Round(time.Second), reason)
}
