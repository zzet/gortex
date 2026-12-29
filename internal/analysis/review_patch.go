package analysis

import (
	"fmt"
	"math"
	"strconv"
	"strings"
	"unicode/utf8"
)

// ParseReviewPatch preserves and validates every raw section. A non-nil
// wantSpans selects files that also need per-line records and edited spans;
// it receives the decoded, repository-relative paths before the first hunk.
// A malformed file with a safe identity is a file-only record: callers can
// filter it out and still read its neighbors. Never return its partial text.
func ParseReviewPatch(text string, wantSpans func(oldPath, newPath string) bool) ([]UnifiedFileDiff, error) {
	if text != "" && !strings.HasPrefix(text, "diff --git ") && !strings.HasPrefix(text, "--- ") && conflictPath(text) == "" {
		return nil, fmt.Errorf("a pasted patch must start at a diff --git or --- header; remove commit messages and mail headers")
	}
	return parseUnifiedDiff(text, &reviewPatchEntry{wantSpans: wantSpans})
}

// Combined diffs have multiple parents and cannot be described by one old
// range. Keep their slot in Git's order without treating their ---/+++ pair
// as an ordinary two-sided diff. Git also emits a one-line unmerged notice.
func conflictPath(line string) string {
	for _, prefix := range []string{"diff --cc ", "diff --combined ", "* Unmerged path "} {
		if name, ok := strings.CutPrefix(line, prefix); ok {
			return name
		}
	}
	return ""
}

func (p *reviewPatchEntry) finishFile(fd *UnifiedFileDiff, raw string) error {
	if fd.Path() == "" || fd.UnsafeOldPath || fd.UnsafeNewPath || !validReviewPath(fd.OldPath) || !validReviewPath(fd.NewPath) {
		return fmt.Errorf("missing, unsafe or invalid file path at byte %d; supply a diff with repository-relative paths", p.fileStart)
	}
	switch {
	case p.conflict:
		fd.MalformedReason = "combined or unmerged diff; resolve the conflict or select another scope"
	case !utf8.ValidString(raw):
		fd.MalformedReason = "non-UTF-8 diff; convert the file to UTF-8 or exclude it"
	case strings.IndexByte(raw, 0) >= 0:
		fd.MalformedReason = "NUL byte in diff; supply a text diff or exclude this file"
	case fd.Malformed:
		fd.MalformedReason += "; supply a complete unified diff or exclude this file"
	default:
		fd.RawHeader = p.header
		return nil
	}
	fd.Malformed = true
	fd.Hunks = nil
	return nil
}

// reviewPatchEntry holds only the strict reader's state. A section starts
// at a file boundary or @@ line and ends immediately before the next one.
// This includes markers after the declared body counts have been met.
type reviewPatchEntry struct {
	wantSpans             func(oldPath, newPath string) bool
	withSpans             bool
	start, fileStart      int
	conflict              bool
	header                string
	gitPaths, binaryPaths string
	oldOID, newOID        string
	scoreKind             string
	oldMode               string
	partial               bool
}

func (p *reviewPatchEntry) finishSection(st *unifiedEntryBuilder, text string, end int) {
	raw := text[p.start:end]
	if n := len(st.hunks); n == 0 {
		p.header = raw
	} else {
		st.hunks[n-1].RawDiff = raw
	}
	p.start = end
}

func validReviewMode(mode string) bool {
	switch mode {
	case "100644", "100664", "100755", "120000", "160000":
		return true
	}
	return false
}

// Only trust a well-formed index when deciding whether a body is missing.
func (p *reviewPatchEntry) readIndex(st *unifiedEntryBuilder, fields []string) {
	if p.oldOID != "" || len(fields) == 0 || len(fields) > 2 || len(fields) == 2 && !validReviewMode(fields[1]) {
		st.markMalformed("invalid or duplicate index header")
		return
	}
	p.oldOID, p.newOID, _ = strings.Cut(fields[0], "..")
	for _, oid := range []string{p.oldOID, p.newOID} {
		if oid == "" || len(oid) > 64 || strings.Trim(oid, "0123456789abcdef") != "" {
			st.markMalformed("invalid index object ID")
		}
	}
}

// A partial rename or copy must carry the changed text as well as the paths.
func (p *reviewPatchEntry) readSimilarity(st *unifiedEntryBuilder, line string) {
	kind, score, _ := strings.Cut(line, " index ")
	number, ok := strings.CutSuffix(score, "%")
	n, err := strconv.Atoi(number)
	if p.scoreKind != "" || !ok || !isASCIIDigits(number) || err != nil || n > 100 {
		st.markMalformed("invalid or duplicate similarity header")
		return
	}
	p.scoreKind = kind
	p.partial = kind == "dissimilarity" || n < 100
}

func validReviewPath(path string) bool {
	return path == "" || utf8.ValidString(path) && strings.TrimSpace(path) != "" &&
		path != "." && !strings.HasSuffix(path, "/") && !strings.HasSuffix(path, "/.") &&
		!strings.Contains(path, "//") && !strings.Contains(path, "/./")
}

// A path may contain the delimiter itself. Match the names we already
// resolved rather than guessing where an unquoted name ends.
func reviewBinaryPathsMatch(pair, oldPath, newPath string) bool {
	consume := func(text, name string) (string, bool) {
		if strings.HasPrefix(text, "\"") {
			decoded, tail, ok := parseGitQuotedToken(text)
			return tail, ok && decoded == name
		}
		return strings.CutPrefix(text, name)
	}
	match := func(left, right string) bool {
		tail, ok := consume(pair, left)
		if !ok || !strings.HasPrefix(tail, " and ") {
			return false
		}
		tail, ok = consume(tail[len(" and "):], right)
		return ok && tail == ""
	}
	prefixed := func(prefix, name string) string {
		if name == "" {
			return "/dev/null"
		}
		return prefix + name
	}
	return match(prefixed("a/", oldPath), prefixed("b/", newPath)) ||
		match(prefixed("", oldPath), prefixed("", newPath))
}

// Check all path declarations, even those superseded by ---/+++ headers.
func (p *reviewPatchEntry) pathsMatch(st *unifiedEntryBuilder, oldPath, newPath string) bool {
	if (oldPath == "") != st.added || (newPath == "") != st.deleted ||
		st.hasMinusHeader && ((st.rawOldHeader == "/dev/null") != st.added || (st.rawNewHeader == "/dev/null") != st.deleted) ||
		st.renamed && (st.renameFromRaw != oldPath || st.renameToRaw != newPath) ||
		st.hasCopyFrom && (st.copyFromRaw != oldPath || st.copyToRaw != newPath) ||
		st.binary && !reviewBinaryPathsMatch(p.binaryPaths, oldPath, newPath) {
		return false
	}
	if !st.fromDiffGit {
		return true
	}
	if oldPath == "" {
		oldPath = newPath
	} else if newPath == "" {
		newPath = oldPath
	}
	if st.gitFallbackOldRaw != "" || st.gitFallbackNewRaw != "" {
		return st.gitFallbackOldRaw == oldPath && st.gitFallbackNewRaw == newPath
	}
	// Distinct, unquoted names are ambiguous until rename/copy headers.
	return p.gitPaths == "a/"+oldPath+" b/"+newPath || p.gitPaths == oldPath+" "+newPath
}

// Conflicting metadata can associate a raw section with the wrong path filter.
func (p *reviewPatchEntry) validate(st *unifiedEntryBuilder, oldPath, newPath string) {
	moved := st.renamed || st.hasCopyFrom
	if st.added && st.deleted || st.hasOldMode != st.hasNewMode || st.renamed && st.hasCopyFrom ||
		(st.added || st.deleted) && (moved || st.hasOldMode) ||
		p.scoreKind == "similarity" && !moved || moved && oldPath == newPath {
		st.markMalformed("inconsistent file metadata")
	}
	if !p.pathsMatch(st, oldPath, newPath) {
		st.markMalformed("missing or conflicting file paths")
	}
	if len(st.hunks) == 0 && !st.binary {
		// An index naming nonempty content or a partial rename/copy is
		// evidence of a missing body, not a metadata-only change.
		if p.partial || p.oldOID != "" && !p.metadataOnlyIndex(st) {
			st.markMalformed("missing patch body")
		}
		return
	}
	// Overlapping ranges or text after an EOF marker would double-count edits.
	var oldEnd, newEnd int
	for i := range st.hunks {
		h := &st.hunks[i]
		oldBefore, newBefore := h.OldStart, h.NewStart
		if h.OldCount > 0 {
			oldBefore--
		}
		if h.NewCount > 0 {
			newBefore--
		}
		if oldBefore > math.MaxInt-h.OldCount || newBefore > math.MaxInt-h.NewCount ||
			oldBefore < oldEnd || newBefore < newEnd ||
			st.added && (oldBefore != 0 || newBefore != newEnd) || st.deleted && (newBefore != 0 || oldBefore != oldEnd) ||
			i > 0 && (st.hunks[i-1].OldNoNewline || st.hunks[i-1].NewNoNewline) {
			st.markMalformed("invalid or incomplete hunk ranges")
			return
		}
		oldEnd = oldBefore + h.OldCount
		newEnd = newBefore + h.NewCount
	}
}

func (p *reviewPatchEntry) metadataOnlyIndex(st *unifiedEntryBuilder) bool {
	if !st.added && !st.deleted {
		return p.oldOID == p.newOID
	}
	missing, blob := p.oldOID, p.newOID
	if st.deleted {
		missing, blob = blob, missing
	}
	// Git abbreviates the empty blob ID according to core.abbrev.
	return strings.Trim(missing, "0") == "" &&
		(strings.HasPrefix("e69de29bb2d1d6434b8b29ae775ad8c2e48c5391", blob) ||
			strings.HasPrefix("473a0f4c3be8a93681a267e3b1e9a7dcda1185436fe141f7749120a303721813", blob))
}
