package main

import (
	"context"
	"fmt"
	"io"

	"github.com/spf13/cobra"

	"github.com/zzet/gortex/internal/indexer"
)

// commandContext returns cmd's context, or Background when cobra ran the
// command without one (a direct RunE call from a test).
func commandContext(cmd *cobra.Command) context.Context {
	if cmd != nil {
		if ctx := cmd.Context(); ctx != nil {
			return ctx
		}
	}
	return context.Background()
}

// mapBareRoot maps a bare repository root to the worktree an operator
// command acts on in its place, returning absRoot unchanged for every other
// directory.
//
// A bare root holds no source of its own; walking it admits every worktree
// the repository owns, and registering it gives the daemon a root no checkout
// serves. The worktree with the repository's HEAD branch checked out (or the
// only worktree) stands in for it, with a one-line notice on w naming the
// substitution. A bare root that maps to no single worktree is refused with
// the list of worktrees and the command to run in one.
func mapBareRoot(ctx context.Context, absRoot string, w io.Writer, verb string) (string, error) {
	res, err := indexer.ResolveBareRootWorktree(ctx, absRoot)
	if err != nil {
		return "", err
	}
	if res == nil {
		return absRoot, nil
	}
	how := "its only worktree"
	if res.MatchedHEAD {
		how = "the worktree on its HEAD branch"
	}
	branch := res.Branch
	if branch == "" {
		branch = "detached"
	}
	fmt.Fprintf(w, "[%s] %s is a bare git repository; using %s, %s (%s) — the same as `cd %s && %s`\n",
		verb, absRoot, how, res.Worktree, branch, res.Worktree, verb)
	return res.Worktree, nil
}
