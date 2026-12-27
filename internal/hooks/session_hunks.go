package hooks

import (
	"bytes"
	"context"
	"crypto/sha256"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/zzet/gortex/internal/analysis"
	"github.com/zzet/gortex/internal/gitcmd"
)

// Stop only inspects the intersection of verified paths and the daemon's dirty
// list. A large file, diff or session must not crowd out the diagnostics.
const (
	hunkReportFiles = 6
	hunkFileBytes   = 2 << 20
	hunkDiffBytes   = 512 << 10
)

type hunkReport struct {
	text     string
	timedOut bool
}

// renderSessionHunks is independent of graph publication. The daemon supplies
// the tree and file list; only disk, Git and the verified chain decide which
// hunks belong to the session. No source leaves this invocation.
func renderSessionHunks(repoRoot string, attr attribution) hunkReport {
	if len(attr.verified) == 0 {
		return hunkReport{}
	}
	deadline := hookCallDeadline(detectChangesBudget)
	ctx, cancel := context.WithDeadline(context.Background(), deadline)
	defer cancel()

	var root *os.Root
	timedOut := time.Until(deadline) < hookCallMinBudget
	if !timedOut && filepath.IsAbs(repoRoot) {
		root, _ = os.OpenRoot(repoRoot)
		if root != nil {
			defer root.Close()
		}
	}

	type row struct {
		path    string
		data    []byte
		summary string
	}
	var rows []row
	var paths []string
	for _, path := range attr.OwnedFiles {
		chain := attr.verified[path]
		if len(chain) == 0 {
			continue
		}
		r := row{path: path, summary: "unverified (checkout or time budget unavailable)"}
		if root != nil && ctx.Err() == nil {
			r.data, r.summary = readHunkFile(root, path, chain)
			if r.summary == "" {
				paths = append(paths, path)
			}
		}
		rows = append(rows, r)
		if len(rows) == hunkReportFiles {
			break
		}
	}

	var diff []analysis.UnifiedFileDiff
	if len(paths) > 0 {
		timedOut = time.Until(deadline) < hookCallMinBudget
		if !timedOut {
			diff = sessionDiff(ctx, repoRoot, paths)
		}
	}
	var out strings.Builder
	out.WriteString("### Batch hunks vs HEAD\n\n")
	for _, r := range rows {
		if r.summary == "" {
			r.summary = "unverified (no usable tracked diff)"
			for i := range diff {
				file := &diff[i]
				if file.Path() == r.path && !file.Malformed && !file.Binary && !file.IsSubmodule &&
					!file.UnsafeNewPath && !file.UnsafeOldPath && len(file.Hunks) > 0 && ctx.Err() == nil {
					r.summary = summarizeHunks(r.data, attr.verified[r.path], file.Hunks)
					break
				}
			}
		}
		fmt.Fprintf(&out, "- `%s` — %s\n", hookLabel(r.path), r.summary)
	}
	if more := len(attr.verified) - len(rows); more > 0 {
		fmt.Fprintf(&out, "- (+%d more files not checked)\n", more)
	}
	out.WriteByte('\n')
	return hunkReport{text: out.String(), timedOut: timedOut || ctx.Err() != nil}
}

func readHunkFile(root *os.Root, path string, chain []*verifiedBatchFile) ([]byte, string) {
	for i, batch := range chain {
		if len(batch.Edits) == 0 || i > 0 && batch.BeforeSHA256 != chain[i-1].AfterSHA256 {
			return nil, "unverified (broken evidence chain)"
		}
	}
	path = filepath.FromSlash(path)
	info, err := root.Lstat(path)
	if os.IsNotExist(err) {
		return nil, "unverified (file deleted)"
	}
	if err != nil || !info.Mode().IsRegular() || info.Size() > hunkFileBytes {
		return nil, "unverified (file unavailable or too large)"
	}
	file, err := root.Open(path)
	if err != nil {
		return nil, "unverified (file unavailable)"
	}
	defer file.Close()
	data, err := io.ReadAll(io.LimitReader(file, hunkFileBytes+1))
	if err != nil || len(data) > hunkFileBytes || batchDigest(data) != chain[len(chain)-1].AfterSHA256 {
		return nil, "unverified (stale evidence)"
	}
	return data, ""
}

type hunkDiffBuffer struct{ strings.Builder }

func (b *hunkDiffBuffer) Write(p []byte) (int, error) {
	if b.Len()+len(p) > hunkDiffBytes {
		return 0, io.ErrShortWrite
	}
	return b.Builder.Write(p)
}

func sessionDiff(ctx context.Context, root string, paths []string) []analysis.UnifiedFileDiff {
	// Never let an inherited repository selector redirect a checkout-scoped diff.
	for _, key := range []string{"GIT_DIR", "GIT_WORK_TREE", "GIT_COMMON_DIR", "GIT_INDEX_FILE"} {
		if os.Getenv(key) != "" {
			return nil
		}
	}
	args := analysis.GitDiffArgs(postTaskDiffScope, "", 0)
	args = append(args, "--no-color", "--no-renames", "--ignore-submodules=all", "--inter-hunk-context=0", "--")
	for _, path := range paths {
		args = append(args, ":(literal)"+path)
	}
	var patch hunkDiffBuffer
	err := gitcmd.RunCommand(gitcmd.WithClass(ctx, gitcmd.Interactive), root, args, func(cmd *exec.Cmd) {
		cmd.Stdout = &patch
	})
	if err != nil || ctx.Err() != nil || strings.Count(patch.String(), "\n") > 8192 {
		return nil
	}
	return analysis.ParseUnifiedDiff(patch.String())
}

// Splice offsets are local to the step that produced them. Walk backwards
// until the current hunk intersects a replacement or reaches the preimage.
// A pure removal leaves a gap, not an inserted byte or a neighboring line.
func sessionTouchesHunk(lo, hi int, chain []*verifiedBatchFile) bool {
	for _, batch := range slices.Backward(chain) {
		for _, edit := range slices.Backward(batch.Edits) {
			if edit.Inserted == 0 && lo <= edit.Offset && edit.Offset <= hi {
				return true
			}
			if edit.Offset+edit.Inserted <= lo {
				lo += edit.Removed - edit.Inserted
				hi += edit.Removed - edit.Inserted
			} else if edit.Offset < hi {
				return true
			}
		}
	}
	return false
}

// An intersection alone cannot establish ownership, even of one changed
// line. Undo just the intersecting Git hunks into a hash, keeping all other
// dirty bytes intact. Only an exact match to the first verified preimage
// proves this partition. A user edit inside a hunk invalidates that proof.
func summarizeHunks(data []byte, chain []*verifiedBatchFile, hunks []analysis.UnifiedHunk) string {
	if len(hunks) > 128 {
		return "unverified (too many hunks)"
	}
	before := sha256.New()
	var touched, other []string
	line, pos, kept := 1, 0, 0
	for _, h := range hunks {
		start := h.NewStart
		if h.NewCount == 0 {
			start++ // Git numbers a deletion by the line before the gap.
		}
		for line < start && pos < len(data) {
			pos += nextLineBytes(data[pos:])
			line++
		}
		if line != start {
			return "unverified (diff and file disagree)"
		}
		lo := pos
		for _, l := range h.Lines {
			if l.Kind == '-' {
				continue
			}
			end := pos + nextLineBytes(data[pos:])
			if end == pos || string(bytes.TrimSuffix(bytes.TrimSuffix(data[pos:end], []byte("\n")), []byte("\r"))) != l.Text {
				return "unverified (diff and file disagree)"
			}
			pos = end
			line++
		}
		label := hunkLines(h.NewStart, h.NewCount)
		if h.NewCount == 0 {
			label = "deletion (old " + hunkLines(h.OldStart, h.OldCount) + ")"
		}
		if !sessionTouchesHunk(lo, pos, chain) {
			other = append(other, label)
			continue
		}
		touched = append(touched, label)
		before.Write(data[kept:lo])
		kept = pos
		// ParseUnifiedDiff strips CR. Restore the checkout's line ending;
		// an ambiguous mixed-EOL reconstruction must still pass the digest.
		eol := []byte("\n")
		if bytes.Contains(data[lo:pos], []byte("\r\n")) {
			eol = []byte("\r\n")
		}
		for _, l := range h.Lines {
			if l.Kind == '+' {
				continue
			}
			_, _ = io.WriteString(before, l.Text)
			if !h.OldNoNewline || l.OldLine < h.OldStart+h.OldCount-1 {
				before.Write(eol)
			}
		}
	}
	var parts []string
	if len(touched) > 0 {
		before.Write(data[kept:])
		label := "session overlap (mixed/unverified)"
		if fmt.Sprintf("%x", before.Sum(nil)) == chain[0].BeforeSHA256 {
			label = "verified session"
		}
		parts = append(parts, label+": "+hunkList(touched))
	}
	if len(other) > 0 {
		parts = append(parts, "other/unverified: "+hunkList(other))
	}
	return strings.Join(parts, "; ")
}

func nextLineBytes(data []byte) int {
	if n := bytes.IndexByte(data, '\n'); n >= 0 {
		return n + 1
	}
	return len(data)
}

func hunkLines(start, count int) string {
	if count > 1 {
		return fmt.Sprintf("L%d-%d", start, start+count-1)
	}
	return fmt.Sprintf("L%d", start)
}

func hunkList(labels []string) string {
	const show = 6
	if len(labels) > show {
		return strings.Join(labels[:show], ", ") + fmt.Sprintf(" (+%d more)", len(labels)-show)
	}
	return strings.Join(labels, ", ")
}
