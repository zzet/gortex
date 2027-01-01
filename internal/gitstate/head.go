package gitstate

import (
	"context"
	"errors"
	"fmt"
	"os/exec"
	"strings"

	"github.com/zzet/gortex/internal/gitcmd"
)

// HEADState is a point-in-time sample of what HEAD points at in one
// working tree.
type HEADState struct {
	// Ref is the full ref HEAD symbolically points at
	// ("refs/heads/main"), empty when HEAD is detached.
	Ref string
	// Detached is true when HEAD names a commit directly instead of a
	// ref.
	Detached bool
	// Unborn is true when HEAD points at a ref that does not exist yet
	// — a fresh repository before its first commit. Ref is set in that
	// case; CommitOID and TreeOID are not.
	Unborn bool
	// CommitOID is the commit HEAD resolves to, empty when unborn.
	CommitOID string
	// TreeOID is that commit's tree, empty when unborn or unresolvable.
	TreeOID string
}

// SampleHEAD reports what HEAD points at in the working tree at dir.
//
// It distinguishes the three states a HEAD can be in: attached to a ref
// that resolves, attached to a ref that does not exist yet (unborn),
// and detached at a commit. A directory that is not a git working tree
// yields ErrHEADUnavailable.
//
// Every object id it returns is checked against git's own object-id
// syntax first, so a diagnostic line can never be handed back as an OID.
func SampleHEAD(ctx context.Context, dir string) (HEADState, error) {
	abs, err := absDir(dir)
	if err != nil {
		return HEADState{}, fmt.Errorf("gitstate: resolve %q: %w: %w", dir, ErrHEADUnavailable, err)
	}
	// Ask Git for the fully resolved ref as well as both object IDs. Reading
	// HEAD directly would stop at the first link of a symbolic-ref chain.
	out, err := gitcmd.Output(ctx, abs, "rev-parse", "HEAD^{commit}", "HEAD^{tree}", "--symbolic-full-name", "HEAD")
	if err == nil {
		commit, rest, _ := strings.Cut(out, "\n")
		tree, ref, _ := strings.Cut(rest, "\n")
		commit = strings.TrimSuffix(commit, "\r")
		tree = strings.TrimSuffix(tree, "\r")
		if isOID(commit) && !isZeroOID(commit) && isOID(tree) && !isZeroOID(tree) {
			switch {
			case ref == "HEAD":
				return HEADState{Detached: true, CommitOID: commit, TreeOID: tree}, nil
			case validPackedRefName([]byte(ref)):
				return HEADState{Ref: ref, CommitOID: commit, TreeOID: tree}, nil
			}
		}
	} else if ctx.Err() != nil {
		return HEADState{}, fmt.Errorf("gitstate: read HEAD in %s: %w: %w", abs, ErrHEADUnavailable, ctx.Err())
	}

	// Resolve separately on ambiguous output or a failed lookup. An unborn
	// branch has a ref but no commit; a detached commit can lack its tree.
	var state HEADState
	ref, err := gitcmd.Output(ctx, abs, "symbolic-ref", "-q", "HEAD")
	switch {
	case err == nil:
		state.Ref = ref
	case exitCode(err) == 1:
		// `symbolic-ref -q` exits 1, silently, exactly when HEAD is not
		// a symbolic ref — that is the detached case, not a failure.
		state.Detached = true
	default:
		return HEADState{}, fmt.Errorf("gitstate: read HEAD in %s: %w: %w", abs, ErrHEADUnavailable, err)
	}

	commit, commitErr := gitcmd.Output(ctx, abs, "rev-parse", "--verify", "-q", "HEAD^{commit}")
	switch {
	case commitErr == nil && isOID(commit) && !isZeroOID(commit):
		state.CommitOID = commit
	case state.Detached:
		// A detached HEAD names a commit by definition; if it will not
		// resolve, the repository is not in a state worth reporting.
		return HEADState{}, fmt.Errorf("gitstate: resolve detached HEAD in %s: %w", abs, ErrHEADUnavailable)
	default:
		state.Unborn = true
	}

	if state.CommitOID != "" {
		tree, treeErr := gitcmd.Output(ctx, abs, "rev-parse", "--verify", "-q", "HEAD^{tree}")
		if treeErr == nil && isOID(tree) && !isZeroOID(tree) {
			state.TreeOID = tree
		}
	}
	return state, nil
}

// exitCode returns the process exit status behind a git error, or -1
// when the error did not come from a process that ran to completion
// (a cancelled context, a missing binary).
func exitCode(err error) int {
	var exitErr *exec.ExitError
	if errors.As(err, &exitErr) {
		return exitErr.ExitCode()
	}
	return -1
}

// SampleListedHEAD reports a worktree's HEAD as the inventory listing that
// produced record saw it, adding only the tree of that same commit. Ref and
// commit therefore come from one moment, and the tree always belongs to the
// commit beside it, even when a commit lands while discovery runs. It costs
// one Git process, none for an unborn branch.
func SampleListedHEAD(ctx context.Context, dir string, record WorktreeRecord) (HEADState, error) {
	if record.Bare {
		return HEADState{}, fmt.Errorf("gitstate: bare record %s has no HEAD: %w", record.Path, ErrHEADUnavailable)
	}
	state := HEADState{Ref: record.HEADRef, Detached: record.Detached}
	if record.HEADOID == "" {
		state.Unborn = true
		return state, nil
	}
	abs, err := absDir(dir)
	if err != nil {
		return HEADState{}, fmt.Errorf("gitstate: resolve %q: %w: %w", dir, ErrHEADUnavailable, err)
	}
	state.CommitOID = record.HEADOID
	tree, err := gitcmd.Output(ctx, abs, "rev-parse", "--verify", "-q", record.HEADOID+"^{tree}")
	if err != nil || !isOID(tree) || isZeroOID(tree) {
		return HEADState{}, fmt.Errorf("gitstate: resolve tree of %s in %s: %w: %v", record.HEADOID, abs, ErrHEADUnavailable, err)
	}
	state.TreeOID = tree
	return state, nil
}
