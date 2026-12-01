package main

import (
	"context"

	"github.com/zzet/gortex/internal/churn"
	"github.com/zzet/gortex/internal/gitcmd"
)

// gitCommitHash returns the HEAD commit hash for the repository at dir,
// or an empty string if git is unavailable or the directory is not a repo.
func gitCommitHash(dir string) string {
	out, err := gitcmd.Output(context.Background(), dir, "rev-parse", "HEAD")
	if err != nil {
		return ""
	}
	return out
}

// gitBranch returns the current branch name for the repository at dir.
// It returns an empty string when git is unavailable, the directory is
// not a repo, or HEAD is detached.
func gitBranch(dir string) string {
	branch, err := gitcmd.Output(context.Background(), dir, "rev-parse", "--abbrev-ref", "HEAD")
	if err != nil {
		return ""
	}
	if branch == "HEAD" {
		return "" // detached HEAD — no branch to key on
	}
	return branch
}

// gitDefaultBranch returns the repository's default branch as a
// rev-parseable reference. Thin wrapper over churn.DefaultBranch so
// the CLI, daemon controller, and MCP tool resolve the same branch
// the same way.
func gitDefaultBranch(dir string) string {
	return churn.DefaultBranch(dir)
}
