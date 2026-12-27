package mcp

import (
	"cmp"
	"context"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"os/exec"
	"path/filepath"
	"strings"
	"time"

	"github.com/mark3labs/mcp-go/mcp"
	"github.com/zeebo/blake3"

	"github.com/zzet/gortex/internal/analysis"
	"github.com/zzet/gortex/internal/gitcmd"
)

const reviewPatchInputLimit = 32 << 20

var errReviewPatchTooLarge = fmt.Errorf("patch exceeds the %d-byte input limit; provide a smaller diff", reviewPatchInputLimit)

type reviewPatchSelection struct {
	scope, base, head string
	contextLines      int
}

// A supplied diff is the whole source. Unlike review(pack), blank or null
// input must never turn a paste into a request for working-copy contents.
func parseReviewPatchSource(req mcp.CallToolRequest) (reviewPatchSelection, string, error) {
	var sel reviewPatchSelection
	args := req.GetArguments()
	if _, present := args["diff"]; present {
		text, ok := args["diff"].(string)
		if len(text) > reviewPatchInputLimit {
			return sel, "", errReviewPatchTooLarge
		}
		if !ok || strings.TrimSpace(text) == "" {
			return sel, "", errors.New("source.diff must be a nonblank unified diff string")
		}
		// cmp.Or keeps the first refusal in this order. Each key is named
		// at the call so the argument lint can check it against the schema.
		if err := cmp.Or(
			pastedDiffConflict(req, "scope"),
			pastedDiffConflict(req, "base"),
			pastedDiffConflict(req, "base_ref"),
			pastedDiffConflict(req, "head"),
			pastedDiffConflict(req, "context_lines"),
		); err != nil {
			return sel, "", err
		}
		sel.scope = "pasted"
		return sel, text, nil
	}

	if err := cmp.Or(
		requireNonblankArg(req, "scope"),
		requireNonblankArg(req, "base"),
		requireNonblankArg(req, "base_ref"),
		requireNonblankArg(req, "head"),
	); err != nil {
		return sel, "", err
	}
	requested := req.GetString("scope", "")
	if requested != "" && !gitDiffScopes[requested] {
		return sel, "", fmt.Errorf("unknown scope %q; use unstaged, staged, all, or compare", requested)
	}
	if base := req.GetString("base", ""); base != "" {
		if req.GetString("base_ref", "") != "" {
			return sel, "", errors.New("specify only one of base and base_ref")
		}
		if requested != "" && requested != "compare" {
			return sel, "", errors.New("base requires scope=compare or omitted scope")
		}
	}
	scope, base, err := siblingDiffScope(req)
	if err != nil {
		return sel, "", err
	}
	sel.scope = scope
	if scope == "compare" {
		sel.base, sel.head = base, req.GetString("head", "HEAD")
		if err := gitcmd.ValidateRef(sel.base); err != nil {
			return sel, "", fmt.Errorf("base: %w", err)
		}
		if err := gitcmd.ValidateRef(sel.head); err != nil {
			return sel, "", fmt.Errorf("head: %w", err)
		}
	} else if _, present := args["head"]; present {
		return sel, "", errors.New("head requires a base, base_ref, or scope=compare")
	}
	sel.contextLines = 3
	if value, present := args["context_lines"]; present {
		switch value {
		case 0, int32(0), int64(0), float32(0), float64(0), json.Number("0"):
			sel.contextLines = 0
		default:
			n, ok := facadePositiveInt(value)
			if !ok || n > math.MaxInt32 {
				return sel, "", errors.New("context_lines must be a nonnegative 32-bit integer")
			}
			sel.contextLines = n
		}
	}
	return sel, "", nil
}

// pastedDiffConflict refuses the Git selector key when the caller supplied
// it next to a pasted diff.
func pastedDiffConflict(req mcp.CallToolRequest, key string) error {
	if requestHasArg(req, key) {
		return fmt.Errorf("source.diff cannot be combined with %s", key)
	}
	return nil
}

// requireNonblankArg refuses key when the caller supplied it as anything but
// a nonblank string. An absent key is fine.
func requireNonblankArg(req mcp.CallToolRequest, key string) error {
	if requestHasArg(req, key) && strings.TrimSpace(req.GetString(key, "")) == "" {
		return fmt.Errorf("%s must be a nonblank string", key)
	}
	return nil
}

type patchCapture struct {
	text, id, scope string
	root, prefix    string
	extraRoot       string
}

func (s *Server) reviewPatchSource(ctx context.Context, req mcp.CallToolRequest) (patchCapture, error) {
	if err := ctx.Err(); err != nil {
		return patchCapture{}, err
	}
	sel, text, err := parseReviewPatchSource(req)
	if err != nil {
		return patchCapture{}, err
	}
	repo := strings.TrimSpace(req.GetString("repo", ""))
	if _, present := req.GetArguments()["repo"]; present && repo == "" {
		return patchCapture{}, errors.New("repo must be a nonblank string")
	}
	view := requestViewFromContext(ctx)
	bound := viewRepoPrefix(view)
	if bound == "" {
		bound = baseNarrowedRepoPrefix(view)
	}
	var root, prefix, extraRoot string
	if sel.scope == "pasted" || (repo == "" && bound != "") {
		// With a paste only the request's repository metadata matters. Do
		// not discover a checkout, open a root or reread any source files.
		if repo == "" {
			repo = bound
		}
		root, prefix = s.diffRepoScope(ctx, repo)
	} else {
		root, prefix, extraRoot, err = s.resolveDiffRepoRoot(ctx, req, false)
		if err != nil {
			return patchCapture{}, err
		}
	}
	_, allowed, disk, err := s.reviewAccessPolicy(ctx, req, root, prefix)
	if err != nil {
		return patchCapture{}, err
	}
	if !allowed || (bound != "" && prefix != bound) {
		return patchCapture{}, errors.New("repository is not accessible in the selected scope or view; select an authorized repo")
	}
	// pickRepoRoot can return a standalone indexer's sole entry even for
	// an unknown selector. Never silently substitute it for another repo.
	if s.multiIndexer == nil && repo != "" && repo != "." && repo != prefix && filepath.Clean(repo) != root {
		return patchCapture{}, errors.New("repo does not name the selected repository")
	}
	var baseOID, headOID string
	if sel.scope != "pasted" {
		if requestReadsCommittedTree(ctx) {
			return patchCapture{}, errViewHasNoWorkingCopy
		}
		if !disk {
			return patchCapture{}, errors.New("could not resolve a repository root for the patch; specify repo")
		}
		// A pending route is usable only when resolveDiffRepoRoot found
		// and authorized the requested checkout itself, not its primary.
		if view != nil && (view.routeless || (view.rider != nil && !view.rider.Exact && extraRoot == "")) {
			return patchCapture{}, errors.New("requested checkout is unavailable; refusing to diff a fallback view")
		}
		confine, err := s.openDiffDiskConfine(ctx, root, extraRoot)
		if err != nil {
			return patchCapture{}, fmt.Errorf("cannot open patch repository: %w", err)
		}
		defer confine.Close()
		root = confine.root.Name()
		text, baseOID, headOID, err = sel.captureGit(ctx, root)
		if err != nil {
			return patchCapture{}, err
		}
	}

	// Only source identity belongs here. Graph generations, path filters,
	// budgets and output formats must not renumber the same captured hunks.
	h := blake3.New()
	fmt.Fprintf(h, "review.patch/v1\x00%q\x00%d\x00", []string{root, prefix, requestViewPathRoot(ctx).root, sel.scope, sel.base, sel.head, baseOID, headOID}, sel.contextLines)
	if view != nil && view.rider != nil {
		r := view.rider
		fmt.Fprintf(h, "%q\x00", []string{r.RequestedView, r.GraphID, r.CheckoutID, r.ResolvedCommit})
	}
	if view != nil && view.answerIdentity != nil {
		fmt.Fprintf(h, "%q\x00", view.answerIdentity.incarnation)
	}
	_, _ = io.WriteString(h, text)
	diffRoot := root
	if sel.scope == "pasted" {
		diffRoot = ""
	}
	id := "cs_" + hex.EncodeToString(h.Sum(nil)[:16])
	return patchCapture{s.redactDiff(ctx, diffRoot, text, true), id, sel.scope, root, prefix, extraRoot}, nil
}

func resolvePatchCommit(ctx context.Context, root, ref string) (string, error) {
	oid, err := gitcmd.Output(ctx, root, "rev-parse", "--verify", ref+"^{commit}")
	if err != nil {
		return "", fmt.Errorf("cannot resolve git revision %q: %w", ref, err)
	}
	if !isFullGitOID(oid) {
		return "", fmt.Errorf("git revision %q did not resolve to one commit", ref)
	}
	return oid, nil
}

func (sel reviewPatchSelection) captureGit(ctx context.Context, root string) (text, baseOID, headOID string, err error) {
	if _, ok := ctx.Deadline(); !ok {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, 30*time.Second)
		defer cancel()
	}
	ctx = gitcmd.WithClass(ctx, gitcmd.Interactive)
	var args []string
	if sel.scope == "compare" {
		// Pin both refs before the diff. Start with the shared revision-free
		// argv: the ordinary compare builder hardcodes a moving HEAD.
		baseOID, err = resolvePatchCommit(ctx, root, sel.base)
		if err != nil {
			return "", "", "", fmt.Errorf("base: %w", err)
		}
		headOID, err = resolvePatchCommit(ctx, root, sel.head)
		if err != nil {
			return "", "", "", fmt.Errorf("head: %w", err)
		}
		args = append(analysis.GitDiffArgs("unstaged", "", sel.contextLines), baseOID+"..."+headOID)
	} else {
		args = analysis.GitDiffArgs(sel.scope, "", sel.contextLines)
	}
	// Always capture full blob IDs: symbol proofs must not change the patch.
	args = append(args, "--full-index", "--no-color", "--src-prefix=a/", "--dst-prefix=b/", "--")
	var out reviewPatchBuffer
	var stderr strings.Builder
	err = gitcmd.RunCommand(ctx, root, args, func(cmd *exec.Cmd) {
		cmd.Stdout, cmd.Stderr = &out, &stderr
	})
	if out.tooLarge {
		return "", "", "", errReviewPatchTooLarge
	}
	if err != nil {
		if ctx.Err() != nil {
			return "", "", "", ctx.Err()
		}
		return "", "", "", fmt.Errorf("git diff failed: %w: %s", err, strings.TrimSpace(stderr.String()))
	}
	return out.String(), baseOID, headOID, nil
}

// Stop the Git stdout pipe at the input limit, before allocating the rest
// of an oversized patch. A broken pipe can mask the writer's own error.
type reviewPatchBuffer struct {
	strings.Builder
	tooLarge bool
}

func (b *reviewPatchBuffer) Write(p []byte) (int, error) {
	if len(p) > reviewPatchInputLimit-b.Len() {
		b.tooLarge = true
		return 0, errReviewPatchTooLarge
	}
	return b.Builder.Write(p)
}
