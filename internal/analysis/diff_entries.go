package analysis

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"math"
	"os/exec"
	"strconv"
	"strings"
	"time"

	"github.com/zzet/gortex/internal/gitcmd"
	"github.com/zzet/gortex/internal/graph"
)

// gitObjectTimeout bounds each git call below, like the diff's own cap.
const gitObjectTimeout = 30 * time.Second

// GitGitlinkMode is the mode of a submodule entry, whose object names a commit
// of another repository rather than content of this one.
const GitGitlinkMode = "160000"

// DiffEntry is one path a diff changes, by object identity rather than by
// line. NewOID is all zeros when the new side is a working file git has not
// hashed. Renames are not detected: a move is a deletion and an addition, so a
// path keeps its identity whatever similarity git would report.
type DiffEntry struct {
	Path             string
	Status           byte // A, D, M, T or U
	OldMode, NewMode string
	OldOID, NewOID   string
}

// Portable reports whether the path is spelled exactly as the diff parser
// spells it, so the two describe the same file.
func (e DiffEntry) Portable() bool {
	return !isUnsafeDiffPath(e.Path) && cleanDiffPath(e.Path) == e.Path
}

// GitDiffEntries lists the tracked paths a diff of scope changes, using the
// same comparison as GitDiffArgs.
func GitDiffEntries(ctx context.Context, repoRoot, scope, baseRef string) ([]DiffEntry, error) {
	if err := gitcmd.ValidateRef(baseRef); err != nil {
		return nil, err
	}
	ctx, cancel := context.WithTimeout(ctx, gitObjectTimeout)
	defer cancel()
	args := append(gitDiffScopeArgs(scope, baseRef), "--raw", "-z", "--no-abbrev", "--no-renames", "--relative")
	out, err := gitcmd.Run(gitcmd.WithClass(ctx, gitcmd.Interactive), repoRoot, args...)
	if err != nil {
		return nil, gitDiffFailure(ctx, repoRoot, err)
	}
	return parseRawDiff(string(out))
}

func parseRawDiff(out string) ([]DiffEntry, error) {
	var entries []DiffEntry
	for out != "" {
		meta, rest, ok := strings.Cut(out, "\x00")
		path, tail, pathOK := strings.Cut(rest, "\x00")
		fields := strings.Fields(strings.TrimPrefix(meta, ":"))
		if !ok || !pathOK || !strings.HasPrefix(meta, ":") || len(fields) != 5 || path == "" {
			return nil, errors.New("unexpected git diff --raw record")
		}
		entries = append(entries, DiffEntry{
			Path: path, Status: fields[4][0],
			OldMode: fields[0], NewMode: fields[1], OldOID: fields[2], NewOID: fields[3],
		})
		out = tail
	}
	return entries, nil
}

// GitDiffEndpoints resolves the commits a scope compares: HEAD for every
// scope, and the merge base a compare diff starts from. A ref can move while
// both stay the same, and then the diff is the same too.
func GitDiffEndpoints(ctx context.Context, repoRoot, scope, baseRef string) (head, base string, err error) {
	if err := gitcmd.ValidateRef(baseRef); err != nil {
		return "", "", err
	}
	ctx, cancel := context.WithTimeout(gitcmd.WithClass(ctx, gitcmd.Interactive), gitObjectTimeout)
	defer cancel()
	head, err = gitcmd.Output(ctx, repoRoot, "rev-parse", "--verify", "HEAD^{commit}")
	if err != nil {
		return "", "", gitDiffFailure(ctx, repoRoot, err)
	}
	if scope != "compare" {
		return head, "", nil
	}
	if base, err = gitcmd.Output(ctx, repoRoot, "merge-base", baseRef, head); err != nil {
		return "", "", gitDiffFailure(ctx, repoRoot, err)
	}
	return head, base, nil
}

// gitBlobBatch is how many blobs one git process returns.
const gitBlobBatch = 32

// ReadGitBlobs calls visit with the content of each blob, in order, and with
// nil for one that is larger than maxBytes or that this repository does not
// hold. Sizes are asked for first, so at most maxBytes of content is held at a
// time. An object ID may be abbreviated as in a diff header. It never fetches.
func ReadGitBlobs(ctx context.Context, repoRoot string, oids []string, maxBytes int64, visit func(i int, content []byte)) error {
	if len(oids) == 0 {
		return nil
	}
	sizes, err := gitBlobSizes(ctx, repoRoot, oids)
	if err != nil {
		return err
	}
	readable := func(i int) bool { return sizes[i] >= 0 && sizes[i] <= maxBytes }
	for start := 0; start < len(oids); {
		end, held := start, int64(0)
		var batch []string
		for ; end < len(oids) && len(batch) < gitBlobBatch; end++ {
			if !readable(end) {
				continue
			}
			if held+sizes[end] > maxBytes {
				break
			}
			held += sizes[end]
			batch = append(batch, oids[end])
		}
		var out []byte
		if len(batch) > 0 {
			if out, err = gitCatFile(ctx, repoRoot, "--batch", batch); err != nil {
				return err
			}
		}
		for i := start; i < end; i++ {
			if !readable(i) {
				visit(i, nil)
				continue
			}
			header, rest, ok := bytes.Cut(out, []byte("\n"))
			size := int(sizes[i])
			if !ok || !bytes.HasPrefix(header, []byte(oids[i])) || !bytes.HasSuffix(header, fmt.Appendf(nil, " blob %d", size)) || len(rest) <= size {
				return errors.New("unexpected git cat-file response")
			}
			visit(i, rest[:size:size])
			out = rest[size+1:]
		}
		start = end
	}
	return nil
}

// gitBlobSizes returns the size of each object, or -1 when it is missing or
// not a blob.
func gitBlobSizes(ctx context.Context, repoRoot string, oids []string) ([]int64, error) {
	out, err := gitCatFile(ctx, repoRoot, "--batch-check", oids)
	if err != nil {
		return nil, err
	}
	lines := strings.Split(strings.TrimSuffix(string(out), "\n"), "\n")
	if len(lines) != len(oids) {
		return nil, errors.New("unexpected git cat-file response")
	}
	sizes := make([]int64, len(oids))
	for i, line := range lines {
		sizes[i] = -1
		if fields := strings.Fields(line); len(fields) == 3 && fields[1] == "blob" {
			if sizes[i], err = strconv.ParseInt(fields[2], 10, 64); err != nil {
				return nil, errors.New("unexpected git cat-file response")
			}
		}
	}
	return sizes, nil
}

func gitCatFile(ctx context.Context, repoRoot, mode string, oids []string) ([]byte, error) {
	var stdout, stderr bytes.Buffer
	err := gitcmd.RunCommand(gitcmd.WithClass(ctx, gitcmd.Interactive), repoRoot,
		[]string{"cat-file", mode}, func(cmd *exec.Cmd) {
			cmd.Env = append(cmd.Environ(), "GIT_NO_LAZY_FETCH=1")
			cmd.Stdin = strings.NewReader(strings.Join(oids, "\n") + "\n")
			cmd.Stdout, cmd.Stderr = &stdout, &stderr
		})
	if err != nil {
		return nil, fmt.Errorf("git cat-file: %w: %s", err, bytes.TrimSpace(stderr.Bytes()))
	}
	return stdout.Bytes(), nil
}

// Narrow returns the part of a file-only diff that touches keep, with the
// files in whole covered from the first line to the last. A file that whole
// names is added even when the diff no longer mentions it: content that went
// back to the compared version has no hunk, and still changed.
func (d *DiffResult) Narrow(keep map[string]bool, whole []FileChange) *DiffResult {
	out := &DiffResult{UntrackedTruncated: d.UntrackedTruncated, UntrackedAtLeast: d.UntrackedAtLeast}
	covered := make(map[string]bool, len(whole))
	for _, fc := range whole {
		covered[fc.Path] = true
	}
	kept := make(map[string]bool, len(keep))
	for _, fc := range d.FileChanges {
		if !keep[fc.Path] && (fc.PreviousPath == "" || !keep[fc.PreviousPath]) {
			continue
		}
		out.FileChanges = append(out.FileChanges, fc)
		kept[fc.Path] = true
	}
	for _, h := range d.Hunks {
		if kept[h.FilePath] {
			out.Hunks = append(out.Hunks, h)
		}
	}
	spans := d.matchSpans
	if len(spans) == 0 {
		spans = spansFromHunks(d.Hunks)
	}
	for _, span := range spans {
		if kept[span.FilePath] && !covered[span.FilePath] {
			out.matchSpans = append(out.matchSpans, span)
		}
	}
	for _, fc := range whole {
		if !kept[fc.Path] {
			out.FileChanges = append(out.FileChanges, fc)
		}
		if fc.Kind != FileDeleted && !fc.Untracked {
			out.matchSpans = append(out.matchSpans, MatchSpan{FilePath: fc.Path, StartLine: 1, EndLine: math.MaxInt})
		}
	}
	files := make(map[string]bool)
	for _, fc := range out.FileChanges {
		files[fc.Path] = true
		if fc.PreviousPath != "" {
			files[fc.PreviousPath] = true
		}
	}
	out.ChangedFiles = sortedKeys(files)
	return out
}

// SignatureMatch is how a declaration's indexed signature relates to a
// proposed one.
type SignatureMatch string

const (
	SignatureSame       SignatureMatch = "same"       // equal text, ignoring white space
	SignatureParameters SignatureMatch = "parameters" // equal parameters; names or results differ or were not compared
	SignatureDifferent  SignatureMatch = "different"
	SignatureUnknown    SignatureMatch = "unknown" // one side is missing or cannot be parsed
)

// CompareSignature compares a proposal with the indexed declaration, using the
// parameter rules of VerifyChanges. It reads no callers.
func CompareSignature(g graph.Reader, node *graph.Node, proposed string) SignatureMatch {
	if HasRustTypeShape(node) {
		return compareRustShape(node, proposed)
	}
	stored, _ := node.Meta["signature"].(string)
	// Rust line comments end at a newline. Collapsing whitespace before
	// parsing can hide parameters, or equate two different literal values.
	stored, proposed = strings.TrimSpace(stored), strings.TrimSpace(proposed)
	if stored == "" || proposed == "" {
		return SignatureUnknown
	}
	if stored == proposed {
		return SignatureSame
	}
	if node.Language != "rust" || (!strings.ContainsAny(stored, `/"!`) && !strings.ContainsAny(proposed, `/"!`)) {
		if strings.Join(strings.Fields(stored), " ") == strings.Join(strings.Fields(proposed), " ") {
			return SignatureSame
		}
	}
	var scratch VerifyResult
	imports := rustContractImports(g, node, rustImportCache{})
	have, haveOK := scratch.contractSignature(node, stored, "indexed", imports)
	want, wantOK := scratch.contractSignature(node, proposed, "proposed", imports)
	if !haveOK || !wantOK {
		return SignatureUnknown
	}
	if !have.sameParams(&want) || have.receiverKind != "" && want.receiverKind != "" && have.receiverKind != want.receiverKind {
		return SignatureDifferent
	}
	return SignatureParameters
}

// SameParameters reports whether two indexed declarations take the same
// parameters, whatever their receivers. It is false when either signature is
// missing or cannot be parsed.
func SameParameters(g graph.Reader, a, b *graph.Node) bool {
	aText, _ := a.Meta["signature"].(string)
	bText, _ := b.Meta["signature"].(string)
	if strings.TrimSpace(aText) == "" || strings.TrimSpace(bText) == "" {
		return false
	}
	var scratch VerifyResult
	cache := rustImportCache{}
	aSig, aOK := scratch.contractSignature(a, aText, "indexed", rustContractImports(g, a, cache))
	bSig, bOK := scratch.contractSignature(b, bText, "indexed", rustContractImports(g, b, cache))
	return aOK && bOK && aSig.sameParams(&bSig)
}

func (s *parsedSignature) sameParams(other *parsedSignature) bool {
	if !s.sameArity(other) {
		return false
	}
	for i := range s.Params {
		if !s.sameParam(i, other) {
			return false
		}
	}
	return true
}
