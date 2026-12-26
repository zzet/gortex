package analysis

import (
	"fmt"
	"path/filepath"
	"strconv"
	"strings"
)

// MatchSpan describes a line range or pure-insertion/deletion gap for matching
// AST findings or graph symbols without encoding inverted StartLine > EndLine
// ranges.
//
// When StrictInsertAfter > 0, the span represents the zero-width gap strictly
// between lines StrictInsertAfter and StrictInsertAfter+1: it matches only
// ranges [start, end] that strictly enclose the gap (start <= N && end >= N+1),
// never adjacent neighbors ending at N or starting at N+1.
//
// When StrictInsertAfter == 0, the span represents the inclusive 1-based line
// range [StartLine, EndLine] (requires StartLine > 0 && EndLine >= StartLine).
type MatchSpan struct {
	FilePath          string
	StartLine         int
	EndLine           int
	StrictInsertAfter int
	Deleted           bool
}

// Overlaps reports whether a 1-based inclusive line range [start, end] overlaps
// this MatchSpan.
func (s MatchSpan) Overlaps(start, end int) bool {
	if s.StrictInsertAfter > 0 {
		return start > 0 && start <= s.StrictInsertAfter && end >= s.StrictInsertAfter+1
	}
	if s.StartLine <= 0 || s.EndLine < s.StartLine {
		return false
	}
	return start <= s.EndLine && end >= s.StartLine
}

// UnifiedDiffLine is a single body line inside a UnifiedHunk.
type UnifiedDiffLine struct {
	Kind    byte   // ' ', '+', '-'
	Text    string // line content without leading prefix or trailing CR/LF
	OldLine int    // 1-based old-side line number (0 for '+' lines)
	NewLine int    // 1-based new-side line number (0 for '-' lines)
}

// UnifiedHunk is a parsed @@ -oldStart[,oldCount] +newStart[,newCount] @@ hunk
// together with its tight -U0-equivalent edited spans on both sides.
//
// OldLinesSeen/NewLinesSeen count the body lines actually observed for each
// side. A hunk whose observed counts differ from its declared counts (short,
// truncated or over-long body) is Malformed, with MalformedReason saying why.
type UnifiedHunk struct {
	RawDiff         string `json:"-"` // original @@ header and body, only for ParseReviewPatch
	Header          string
	OldStart        int
	OldCount        int
	NewStart        int
	NewCount        int
	OldLinesSeen    int
	NewLinesSeen    int
	Lines           []UnifiedDiffLine
	OldNoNewline    bool
	NewNoNewline    bool
	Malformed       bool
	MalformedReason string
	EditedOldSpans  []MatchSpan
	EditedNewSpans  []MatchSpan
	ReportHunks     []DiffHunk
}

func (h *UnifiedHunk) markMalformed(reason string) {
	h.Malformed = true
	if h.MalformedReason == "" {
		h.MalformedReason = reason
	}
}

// UnifiedFileDiff is one parsed file entry from a unified diff (either git diff
// or plain diff -u).
//
// Malformed reports that the entry is not a complete, well-formed patch (an
// invalid hunk header, a hunk body that disagrees with its declared counts,
// body lines without a hunk header, a zero-hunk modification without mode
// metadata, an invalid quoted path, ...). Consumers that turn a patch into a
// verdict must refuse a Malformed entry rather than treat it as complete.
type UnifiedFileDiff struct {
	RawHeader       string `json:"-"` // original file header and metadata, only for ParseReviewPatch
	OldPath         string
	NewPath         string
	Kind            FileChangeKind
	Binary          bool
	ModeChange      bool // both "old mode " and "new mode " headers were present
	Copied          bool // both "copy from " and "copy to " headers were present (git diff -C)
	IsSubmodule     bool // gitlink mode 160000 header observed before any hunks
	NewIndexOID     string
	UnsafeOldPath   bool
	UnsafeNewPath   bool
	Malformed       bool
	MalformedReason string
	Hunks           []UnifiedHunk
}

// Path returns the primary path for this file entry: NewPath, or OldPath for a
// deleted file.
func (f UnifiedFileDiff) Path() string {
	if f.Kind == FileDeleted {
		return f.OldPath
	}
	return f.NewPath
}

// FileChange projects the parsed file entry onto the canonical FileChange
// record, setting SkipGraphJoin whenever an unsafe path must not query the
// graph in the vanished-symbol join loop.
func (f UnifiedFileDiff) FileChange() FileChange {
	switch f.Kind {
	case FileRenamed:
		return FileChange{
			Path:          f.NewPath,
			PreviousPath:  f.OldPath,
			Kind:          FileRenamed,
			SkipGraphJoin: f.UnsafeOldPath || f.UnsafeNewPath,
		}
	case FileDeleted:
		return FileChange{
			Path:          f.OldPath,
			Kind:          FileDeleted,
			SkipGraphJoin: f.UnsafeOldPath,
		}
	case FileAdded:
		return FileChange{
			Path:          f.NewPath,
			Kind:          FileAdded,
			SkipGraphJoin: f.UnsafeNewPath,
		}
	default:
		return FileChange{
			Path:          f.NewPath,
			Kind:          FileModified,
			SkipGraphJoin: f.UnsafeNewPath,
		}
	}
}

type unifiedEntryBuilder struct {
	fromDiffGit        bool
	diffGitValid       bool
	gitFallbackOldRaw  string
	gitFallbackNewRaw  string
	renameFromRaw      string
	renameToRaw        string
	hasRenameFrom      bool
	hasRenameTo        bool
	copyFromRaw        string
	copyToRaw          string
	hasCopyFrom        bool
	hasCopyTo          bool
	hasOldMode         bool
	hasNewMode         bool
	hasNewFileMode     bool
	hasDeletedFileMode bool
	isSubmodule        bool
	newIndexOID        string
	rawOldHeader       string
	rawNewHeader       string
	hasMinusHeader     bool
	hasPlusHeader      bool
	added              bool
	deleted            bool
	renamed            bool
	binary             bool
	malformed          bool
	malformedReason    string
	hunks              []UnifiedHunk
}

// markMalformed flags the entry, keeping the first non-empty reason.
func (b *unifiedEntryBuilder) markMalformed(reason string) {
	b.malformed = true
	if b.malformedReason == "" {
		b.malformedReason = reason
	}
}

// headerPath decodes a git C-quoted path from a ---/+++/rename/copy header and
// flags the entry malformed on invalid quoting or an empty path.
func (b *unifiedEntryBuilder) headerPath(raw string) string {
	if strings.HasPrefix(raw, `"`) {
		dec, ok := unquoteGitPath(raw)
		if !ok {
			b.markMalformed("invalid quoted file path")
			return raw
		}
		raw = dec
	}
	if strings.TrimSpace(raw) == "" {
		b.markMalformed("empty file header path")
	}
	return raw
}

// isHunkBodyLine reports whether a non-empty line has the shape of a hunk body
// line (context, addition or deletion) rather than a file header.
func isHunkBodyLine(line string) bool {
	switch line[0] {
	case ' ':
		return true
	case '+':
		return !strings.HasPrefix(line, "+++ ")
	case '-':
		return !strings.HasPrefix(line, "--- ")
	}
	return false
}

// isMboxFromLine reports whether line is the mbox separator git format-patch
// writes at the top of every patch email ("From <sha> Mon Sep 17 00:00:00 2001").
func isMboxFromLine(line string) bool {
	rest, ok := strings.CutPrefix(line, "From ")
	if !ok {
		return false
	}
	sha, _, ok := strings.Cut(rest, " ")
	if !ok || (len(sha) != 40 && len(sha) != 64) {
		return false
	}
	for i := 0; i < len(sha); i++ {
		c := sha[i]
		if (c < '0' || c > '9') && (c < 'a' || c > 'f') {
			return false
		}
	}
	return true
}

// ParseUnifiedDiff parses git diff and plain `diff -u` unified diff text in a
// single zero-copy line pass without bufio.Scanner line-length caps.
//
// Trailing blank context lines and whitespace-only added lines are preserved
// verbatim (never calling strings.TrimSpace on raw diff input).
//
// The parser never fails: anything that makes an entry an incomplete or
// ill-formed patch is recorded on UnifiedFileDiff.Malformed (and on
// UnifiedHunk.Malformed for count mismatches) so callers can refuse it.
func ParseUnifiedDiff(text string) []UnifiedFileDiff {
	files, _ := parseUnifiedDiff(text, nil)
	return files
}

func parseUnifiedDiff(text string, patch *reviewPatchEntry) ([]UnifiedFileDiff, error) {
	if text == "" {
		return nil, nil
	}

	rest := text
	nextLine := func() (string, bool) {
		if len(rest) == 0 {
			return "", false
		}
		var line string
		if i := strings.IndexByte(rest, '\n'); i >= 0 {
			line = rest[:i]
			rest = rest[i+1:]
		} else {
			line = rest
			rest = ""
		}
		if len(line) > 0 && line[len(line)-1] == '\r' {
			line = line[:len(line)-1]
		}
		return line, true
	}
	peekLine := func() (string, bool) {
		if len(rest) == 0 {
			return "", false
		}
		var line string
		if i := strings.IndexByte(rest, '\n'); i >= 0 {
			line = rest[:i]
		} else {
			line = rest
		}
		if len(line) > 0 && line[len(line)-1] == '\r' {
			line = line[:len(line)-1]
		}
		return line, true
	}

	var (
		out       []UnifiedFileDiff
		cur       *unifiedEntryBuilder
		lineStart int
		// curHunk is the hunk whose body is still being read: non-nil only
		// while oldRem > 0 || newRem > 0.
		curHunk *UnifiedHunk
		// lastFinishedHunk is the hunk whose declared counts were just met;
		// it stays set only until the next non-body line so that over-long
		// bodies and trailing `\ ` markers attach to it.
		lastFinishedHunk *UnifiedHunk
		oldLine          int
		newLine          int
		oldRem           int // signed: negative means more old-side lines than declared
		newRem           int // signed: negative means more new-side lines than declared
		oldSeen          int
		newSeen          int
		lastLineKind     byte
		hasEdits         bool
	)

	resetHunkState := func() {
		curHunk = nil
		oldLine, newLine = 0, 0
		oldRem, newRem = 0, 0
		oldSeen, newSeen = 0, 0
	}

	// recordCounts stores the observed counts on h and flags a mismatch
	// against the declared counts.
	recordCounts := func(h *UnifiedHunk, reason string) {
		h.OldLinesSeen = oldSeen
		h.NewLinesSeen = newSeen
		if oldSeen != h.OldCount || newSeen != h.NewCount {
			h.markMalformed(reason)
			cur.markMalformed(h.MalformedReason)
		}
	}

	// closeActiveHunk ends a hunk whose body stopped before its declared
	// counts were met.
	closeActiveHunk := func(reason string) {
		if curHunk == nil {
			return
		}
		recordCounts(curHunk, reason)
		resetHunkState()
		lastLineKind = 0
	}

	// completeHunkIfDone ends a hunk once both declared counts are consumed,
	// keeping lastLineKind so an immediate `\ ` marker still attaches.
	completeHunkIfDone := func() {
		if curHunk == nil || oldRem > 0 || newRem > 0 {
			return
		}
		recordCounts(curHunk, "hunk line count mismatch")
		if patch != nil && !hasEdits {
			cur.markMalformed("context-only hunk")
		}
		lastFinishedHunk = curHunk
		resetHunkState()
	}

	overflow := func() {
		curHunk.markMalformed("hunk line count mismatch")
		cur.markMalformed(curHunk.MalformedReason)
	}

	flushEntry := func() error {
		closeActiveHunk("truncated hunk body")
		lastFinishedHunk = nil
		lastLineKind = 0
		if cur == nil {
			return nil
		}
		if patch != nil {
			patch.finishSection(cur, text, lineStart)
		}
		fd, ok := finalizeUnifiedEntry(cur, patch)
		if patch != nil {
			if err := patch.finishFile(&fd, text[patch.fileStart:lineStart]); err != nil {
				return err
			}
			*patch = reviewPatchEntry{wantSpans: patch.wantSpans, fileStart: lineStart, start: lineStart}
		}
		if ok {
			out = append(out, fd)
		}
		cur = nil
		return nil
	}

	startHunk := func(line string, oldStart, oldCount, newStart, newCount int) {
		if patch != nil {
			patch.finishSection(cur, text, lineStart)
			if !cur.hasMinusHeader || !cur.hasPlusHeader {
				cur.markMalformed("hunk without file header pair")
			} else if len(cur.hunks) == 0 && patch.wantSpans != nil {
				patch.withSpans = patch.wantSpans(cur.fileHeaderPaths())
			}
		}
		cur.hunks = append(cur.hunks, UnifiedHunk{
			Header:   line,
			OldStart: oldStart,
			OldCount: oldCount,
			NewStart: newStart,
			NewCount: newCount,
		})
		curHunk = &cur.hunks[len(cur.hunks)-1]
		hasEdits = false
		oldLine = oldStart
		newLine = newStart
		oldRem = oldCount
		newRem = newCount
		oldSeen, newSeen = 0, 0
		lastLineKind = 0
	}

	readMode := func(mode string, seen *bool) {
		if patch != nil && (*seen || !validReviewMode(mode)) {
			cur.markMalformed("invalid or duplicate file mode")
		}
		*seen = true
		if len(cur.hunks) == 0 && strings.TrimSpace(mode) == "160000" {
			cur.isSubmodule = true
		}
	}
	readMovePath := func(raw string, seen *bool, inOrder bool) string {
		if patch != nil && (*seen || !inOrder) {
			cur.markMalformed("invalid or duplicate rename or copy header")
		}
		*seen = true
		return cur.headerPath(raw)
	}

	for {
		lineStart = len(text) - len(rest)
		line, ok := nextLine()
		if !ok {
			break
		}

		// `diff --git ` always terminates any active hunk and entry.
		if strings.HasPrefix(line, "diff --git ") {
			if err := flushEntry(); err != nil {
				return nil, err
			}
			oldRaw, newRaw, valid := parseDiffGitFallbackRaw(line)
			if patch != nil {
				patch.gitPaths = strings.TrimPrefix(line, "diff --git ")
			}
			cur = &unifiedEntryBuilder{
				fromDiffGit:       true,
				diffGitValid:      valid,
				gitFallbackOldRaw: oldRaw,
				gitFallbackNewRaw: newRaw,
			}
			if !valid {
				cur.markMalformed("invalid diff --git header")
			}
			continue
		}

		if patch != nil {
			if name := conflictPath(line); name != "" {
				if err := flushEntry(); err != nil {
					return nil, err
				}
				patch.conflict = true
				cur = &unifiedEntryBuilder{}
				name = cur.headerPath(name)
				cur.gitFallbackOldRaw, cur.gitFallbackNewRaw = name, name
				continue
			}
			if patch.conflict {
				continue
			}
		}

		// Any column-0 `@@` inside an entry is a hunk header: it ends the
		// active hunk, and one that does not parse (combined `@@@`, bad
		// counts, trailing tokens) makes the entry malformed instead of
		// being skipped together with its body.
		if cur != nil && strings.HasPrefix(line, "@@") {
			closeActiveHunk("truncated hunk body")
			lastFinishedHunk = nil
			lastLineKind = 0
			if !cur.binary {
				if os, oc, ns, nc, valid := parseUnifiedHunkHeader(line); valid {
					startHunk(line, os, oc, ns, nc)
					continue
				}
			}
			cur.markMalformed("invalid hunk header")
			continue
		}

		// Locale-agnostic `\ ` EOF no-newline marker, accepted both mid-hunk
		// and immediately after the hunk's counts are met.
		if strings.HasPrefix(line, `\ `) {
			target := curHunk
			if target == nil {
				target = lastFinishedHunk
			}
			if target != nil && lastLineKind != 0 {
				if patch != nil && (line != "\\ No newline at end of file" ||
					lastLineKind != '+' && oldRem > 0 || lastLineKind != '-' && newRem > 0) {
					cur.markMalformed("invalid no-newline marker")
					continue
				}
				switch lastLineKind {
				case '-':
					target.OldNoNewline = true
				case '+':
					target.NewNoNewline = true
				case ' ':
					target.OldNoNewline = true
					target.NewNoNewline = true
				}
				if patch != nil {
					lastLineKind = 0
				}
				continue
			}
		}

		// While inside an active hunk with remaining counts, consume body
		// lines so deleted `-- ` (`--- `) or added `++ ` (`+++ `) lines never
		// hijack file headers.
		if curHunk != nil {
			// A bare blank is context only while both sides still need a line.
			kind, content := byte(0), ""
			if line != "" {
				kind, content = line[0], line[1:]
			} else if oldRem > 0 && newRem > 0 {
				kind = ' '
			}
			if kind == ' ' || kind == '+' || kind == '-' {
				// Plain patch reads only need counts and byte boundaries.
				if patch == nil || patch.withSpans {
					record := UnifiedDiffLine{Kind: kind, Text: content}
					if kind != '+' {
						record.OldLine = oldLine
					}
					if kind != '-' {
						record.NewLine = newLine
					}
					curHunk.Lines = append(curHunk.Lines, record)
				}
				if kind != '+' {
					oldLine++
					oldRem--
					oldSeen++
				}
				if kind != '-' {
					newLine++
					newRem--
					newSeen++
				}
				hasEdits = hasEdits || kind != ' '
				lastLineKind = kind
				if oldRem < 0 || newRem < 0 {
					overflow()
				}
				completeHunkIfDone()
				continue
			}
			closeActiveHunk("truncated hunk body")
		}

		// Outside any active hunk body.

		// Only the permissive parser skips format-patch trailers and mbox
		// separators. A review patch must account for the entire input.
		if patch == nil && (line == "-- " || cur != nil && isMboxFromLine(line)) {
			_ = flushEntry()
			continue
		}

		// Body lines right after a hunk met its declared counts mean the
		// header under-declared the body.
		if lastFinishedHunk != nil {
			if line != "" && isHunkBodyLine(line) {
				switch line[0] {
				case ' ':
					lastFinishedHunk.OldLinesSeen++
					lastFinishedHunk.NewLinesSeen++
				case '+':
					lastFinishedHunk.NewLinesSeen++
				case '-':
					lastFinishedHunk.OldLinesSeen++
				}
				lastFinishedHunk.markMalformed("hunk body exceeds declared line count")
				cur.markMalformed(lastFinishedHunk.MalformedReason)
				continue
			}
			lastFinishedHunk = nil
			lastLineKind = 0
		}

		// Plain `diff -u` entry detection (or a new entry starting after a
		// finished hunk/header pair): requires `--- ` immediately followed by
		// `+++ ` on the very next line so stray prose or YAML frontmatter
		// `--- ` never parses as a diff entry.
		if strings.HasPrefix(line, "--- ") {
			// A 100% rename or copy is already complete. In a pasted series
			// the next plain ---/+++ pair belongs to a different entry.
			completeMove := patch != nil && patch.scoreKind == "similarity" && !patch.partial &&
				cur != nil && (cur.hasRenameTo || cur.hasCopyTo)
			if cur != nil && !cur.hasMinusHeader && !cur.hasPlusHeader && len(cur.hunks) == 0 && (patch == nil || !cur.binary && !completeMove) {
				rawOld := cur.headerPath(stripDiffTimestamp(strings.TrimPrefix(line, "--- ")))
				cur.hasMinusHeader = true
				cur.rawOldHeader = rawOld
				if rawOld == "/dev/null" {
					cur.added = true
				}
				continue
			}
			if next, hasNext := peekLine(); hasNext && strings.HasPrefix(next, "+++ ") {
				if err := flushEntry(); err != nil {
					return nil, err
				}
				_, _ = nextLine()
				b := &unifiedEntryBuilder{hasMinusHeader: true, hasPlusHeader: true}
				b.rawOldHeader = b.headerPath(stripDiffTimestamp(strings.TrimPrefix(line, "--- ")))
				b.rawNewHeader = b.headerPath(stripDiffTimestamp(strings.TrimPrefix(next, "+++ ")))
				b.added = b.rawOldHeader == "/dev/null"
				b.deleted = b.rawNewHeader == "/dev/null"
				cur = b
				continue
			}
			if patch != nil {
				return nil, fmt.Errorf("orphaned --- header at byte %d; expected a +++ header on the following line", lineStart)
			}
			if cur != nil && !cur.binary {
				cur.markMalformed("orphaned file header")
			}
			continue
		}

		if patch != nil {
			// After +++ or a binary notice only a hunk or a new file can
			// follow. Those boundaries were handled above.
			if cur == nil {
				return nil, fmt.Errorf("expected diff --git or --- header at byte %d", lineStart)
			}
			if cur.binary || cur.hasPlusHeader || cur.hasMinusHeader != strings.HasPrefix(line, "+++ ") {
				cur.markMalformed("unexpected text outside a hunk")
				continue
			}
		}
		if cur == nil {
			continue
		}

		switch {
		case strings.HasPrefix(line, "+++ "):
			if !cur.hasPlusHeader && len(cur.hunks) == 0 {
				rawNew := cur.headerPath(stripDiffTimestamp(strings.TrimPrefix(line, "+++ ")))
				cur.hasPlusHeader = true
				cur.rawNewHeader = rawNew
				if rawNew == "/dev/null" {
					cur.deleted = true
				}
			} else if !cur.binary {
				cur.markMalformed("unexpected file header")
			}
		case strings.HasPrefix(line, "index "):
			if len(cur.hunks) == 0 {
				fields := strings.Fields(strings.TrimPrefix(line, "index "))
				if patch != nil {
					patch.readIndex(cur, fields)
				}
				if len(fields) > 0 {
					if _, after, ok := strings.Cut(fields[0], ".."); ok && strings.Trim(after, "0") != "" {
						cur.newIndexOID = strings.ToLower(after)
					}
				}
				if len(fields) > 1 && fields[1] == "160000" {
					cur.isSubmodule = true
				}
			}
		case strings.HasPrefix(line, "old mode "):
			mode := strings.TrimPrefix(line, "old mode ")
			readMode(mode, &cur.hasOldMode)
			if patch != nil {
				patch.oldMode = mode
			}
		case strings.HasPrefix(line, "new mode "):
			mode := strings.TrimPrefix(line, "new mode ")
			if patch != nil && (!cur.hasOldMode || patch.oldMode == mode) {
				cur.markMalformed("invalid mode change")
			}
			readMode(mode, &cur.hasNewMode)
		case strings.HasPrefix(line, "new file mode "):
			cur.added = true
			readMode(strings.TrimPrefix(line, "new file mode "), &cur.hasNewFileMode)
		case strings.HasPrefix(line, "deleted file mode "):
			cur.deleted = true
			readMode(strings.TrimPrefix(line, "deleted file mode "), &cur.hasDeletedFileMode)
		case strings.HasPrefix(line, "rename from "):
			cur.renamed = true
			cur.renameFromRaw = readMovePath(strings.TrimPrefix(line, "rename from "), &cur.hasRenameFrom, true)
		case strings.HasPrefix(line, "rename to "):
			cur.renamed = true
			cur.renameToRaw = readMovePath(strings.TrimPrefix(line, "rename to "), &cur.hasRenameTo, cur.hasRenameFrom)
		case strings.HasPrefix(line, "copy from "):
			cur.copyFromRaw = readMovePath(strings.TrimPrefix(line, "copy from "), &cur.hasCopyFrom, true)
		case strings.HasPrefix(line, "copy to "):
			cur.copyToRaw = readMovePath(strings.TrimPrefix(line, "copy to "), &cur.hasCopyTo, cur.hasCopyFrom)
		case strings.HasPrefix(line, "Binary files ") || line == "GIT binary patch":
			cur.binary = true
			if patch != nil {
				paths, ok := strings.CutSuffix(strings.TrimPrefix(line, "Binary files "), " differ")
				if !ok || paths == "" {
					cur.markMalformed("invalid or unsupported binary patch")
				}
				patch.binaryPaths = paths
			}
		case patch != nil && (strings.HasPrefix(line, "similarity index ") || strings.HasPrefix(line, "dissimilarity index ")):
			patch.readSimilarity(cur, line)
		case !cur.binary && line != "" && line != "---" && (line[0] == '+' || line[0] == '-'):
			// Body lines with no hunk header in front of them, whether
			// before the first hunk or after a blank line that ended one.
			cur.markMalformed("diff body line without hunk header")
		case patch != nil:
			cur.markMalformed("unsupported diff metadata")
		}
	}

	if err := flushEntry(); err != nil {
		return nil, err
	}
	return out, nil
}

func (st *unifiedEntryBuilder) fileHeaderPaths() (string, string) {
	oldHdr := st.rawOldHeader
	newHdr := st.rawNewHeader

	// Strip a/ and b/ prefixes ONLY when the ---/+++ pair matches a paired
	// git prefix shape so `git diff --no-prefix` on a literal `a/` directory
	// is never corrupted.
	if st.hasMinusHeader || st.hasPlusHeader {
		stripAB := false
		switch {
		case strings.HasPrefix(oldHdr, "a/") && strings.HasPrefix(newHdr, "b/"):
			stripAB = true
		case oldHdr == "/dev/null" && strings.HasPrefix(newHdr, "b/"):
			stripAB = true
		case strings.HasPrefix(oldHdr, "a/") && newHdr == "/dev/null":
			stripAB = true
		case !st.hasMinusHeader && strings.HasPrefix(newHdr, "b/"):
			stripAB = true
		case !st.hasPlusHeader && strings.HasPrefix(oldHdr, "a/"):
			stripAB = true
		}
		if stripAB {
			oldHdr = strings.TrimPrefix(oldHdr, "a/")
			newHdr = strings.TrimPrefix(newHdr, "b/")
		}
	}
	if st.rawOldHeader == "/dev/null" {
		oldHdr = ""
	}
	if st.rawNewHeader == "/dev/null" {
		newHdr = ""
	}
	return oldHdr, newHdr
}

func finalizeUnifiedEntry(st *unifiedEntryBuilder, patch *reviewPatchEntry) (UnifiedFileDiff, bool) {
	oldHdr, newHdr := st.fileHeaderPaths()

	// Determine the final winning raw path for each side strictly before
	// cleanDiffPath so path-safety detection sees uncollapsed `..` segments
	// and leading whitespace.
	rawOld := st.gitFallbackOldRaw
	rawNew := st.gitFallbackNewRaw
	if patch != nil && st.fromDiffGit && rawOld == "" && rawNew == "" && !st.hasMinusHeader && !st.renamed && !st.hasCopyFrom {
		// With no file or move headers, differing Git paths cannot prove a
		// change. A unique a/... b/... split still identifies the file for
		// diagnostics and filtering. Never guess between multiple splits.
		left, right, split := strings.Cut(patch.gitPaths, " b/")
		if split && strings.HasPrefix(left, "a/") && !strings.Contains(right, " b/") {
			rawOld, rawNew = left[2:], right
			st.markMalformed("different Git paths without file or move headers")
		}
	}
	if st.hasCopyFrom {
		rawOld = st.copyFromRaw
	}
	if st.hasCopyTo {
		rawNew = st.copyToRaw
	}
	if st.hasRenameFrom {
		rawOld = st.renameFromRaw
	}
	if st.hasRenameTo {
		rawNew = st.renameToRaw
	}
	if st.hasMinusHeader {
		rawOld = oldHdr
	}
	if st.hasPlusHeader {
		rawNew = newHdr
	}

	copied := st.hasCopyFrom && st.hasCopyTo
	var kind FileChangeKind
	switch {
	case st.renamed:
		kind = FileRenamed
	case st.deleted:
		kind = FileDeleted
		rawNew = ""
	case copied:
		// A copy is a new file at the destination; keep the source path.
		kind = FileAdded
	case st.added:
		kind = FileAdded
		rawOld = ""
	default:
		kind = FileModified
	}
	modeChange := st.hasOldMode && st.hasNewMode

	validateUnifiedEntry(st, kind, copied, modeChange)

	unsafeOld := isUnsafeDiffPath(rawOld)
	unsafeNew := isUnsafeDiffPath(rawNew)

	oldPath, newPath := rawOld, rawNew
	if patch == nil {
		oldPath = cleanDiffPath(rawOld)
		newPath = cleanDiffPath(rawNew)
	} else {
		// Path filters must see the actual name, not a trimmed graph key.
		patch.validate(st, rawOld, rawNew)
	}

	requiredPath := newPath
	if kind == FileDeleted {
		requiredPath = oldPath
	}
	if requiredPath == "" {
		switch {
		case st.malformed:
			return UnifiedFileDiff{Kind: kind, Malformed: true, MalformedReason: st.malformedReason}, true
		case len(st.hunks) > 0:
			return UnifiedFileDiff{Kind: kind, Malformed: true, MalformedReason: "missing file path"}, true
		default:
			// A valid zero-hunk git entry whose paths cannot be recovered
			// without guessing (distinct unquoted paths, no rename/copy
			// headers) carries nothing to review.
			return UnifiedFileDiff{}, false
		}
	}

	fd := UnifiedFileDiff{
		OldPath:         oldPath,
		NewPath:         newPath,
		Kind:            kind,
		Binary:          st.binary,
		ModeChange:      modeChange,
		Copied:          copied,
		IsSubmodule:     st.isSubmodule,
		NewIndexOID:     st.newIndexOID,
		UnsafeOldPath:   unsafeOld,
		UnsafeNewPath:   unsafeNew,
		Malformed:       st.malformed,
		MalformedReason: st.malformedReason,
		Hunks:           st.hunks,
	}
	if patch == nil || patch.withSpans && !fd.Malformed {
		computeFileDiffSpans(&fd)
	}
	return fd, true
}

// validateUnifiedEntry records entry-level inconsistencies: unpaired headers,
// zero-hunk entries that are not pure metadata changes, and hunks whose sides
// contradict the file kind.
func validateUnifiedEntry(st *unifiedEntryBuilder, kind FileChangeKind, copied, modeChange bool) {
	if st.hasMinusHeader != st.hasPlusHeader {
		st.markMalformed("incomplete file header pair")
	}
	if st.hasRenameFrom != st.hasRenameTo {
		st.markMalformed("incomplete rename header pair")
	}
	if st.hasCopyFrom != st.hasCopyTo {
		st.markMalformed("incomplete copy header pair")
	}

	if !st.binary && len(st.hunks) == 0 {
		noFileHeaders := !st.hasMinusHeader && !st.hasPlusHeader
		switch kind {
		case FileModified:
			if !modeChange || !noFileHeaders {
				st.markMalformed("modified file has no hunks or mode change")
			}
		case FileAdded:
			if (!st.hasNewFileMode && !copied) || !noFileHeaders {
				st.markMalformed("added file has no hunks")
			}
		case FileDeleted:
			if !st.hasDeletedFileMode || !noFileHeaders {
				st.markMalformed("deleted file has no hunks")
			}
		case FileRenamed:
			if !st.hasRenameFrom || !st.hasRenameTo || !noFileHeaders {
				st.markMalformed("renamed file header has no hunks")
			}
		}
	}

	for i := range st.hunks {
		h := &st.hunks[i]
		if h.Malformed {
			st.markMalformed(h.MalformedReason)
		}
		// A partial copy (git diff -C below 100%) diffs against the copy
		// source, so old-side lines are legitimate there.
		if kind == FileAdded && !copied && (h.OldCount > 0 || h.OldLinesSeen > 0) {
			h.markMalformed("added file hunk contains old-side lines")
			st.markMalformed(h.MalformedReason)
		}
		if kind == FileDeleted && (h.NewCount > 0 || h.NewLinesSeen > 0) {
			h.markMalformed("deleted file hunk contains new-side lines")
			st.markMalformed(h.MalformedReason)
		}
	}
}

func computeFileDiffSpans(fd *UnifiedFileDiff) {
	oldFile := fd.OldPath
	if oldFile == "" {
		oldFile = fd.NewPath
	}
	newFile := fd.NewPath

	for i := range fd.Hunks {
		h := &fd.Hunks[i]
		if len(h.Lines) == 0 {
			// Synthetic header-only hunk (no body lines): fall back to header
			// range so ParseDiffHunks compatibility holds.
			if fd.Kind == FileDeleted {
				if oldFile != "" {
					count := h.OldCount
					if count == 0 {
						count = 1
					}
					end := h.OldStart + count - 1
					if h.OldStart > 0 && end >= h.OldStart {
						h.EditedOldSpans = append(h.EditedOldSpans, MatchSpan{
							FilePath:  oldFile,
							StartLine: h.OldStart,
							EndLine:   end,
							Deleted:   true,
						})
					}
					h.ReportHunks = append(h.ReportHunks, DiffHunk{
						FilePath:  oldFile,
						StartLine: h.OldStart,
						EndLine:   end,
						Deleted:   true,
					})
				}
			} else if newFile != "" {
				count := h.NewCount
				if count == 0 {
					count = 1
				}
				end := h.NewStart + count - 1
				if h.NewCount == 0 {
					if h.NewStart > 0 {
						h.EditedNewSpans = append(h.EditedNewSpans, MatchSpan{
							FilePath:          newFile,
							StrictInsertAfter: h.NewStart,
						})
					}
					h.ReportHunks = append(h.ReportHunks, DiffHunk{
						FilePath:  newFile,
						StartLine: h.NewStart,
						EndLine:   h.NewStart,
					})
				} else {
					if h.NewStart > 0 && end >= h.NewStart {
						h.EditedNewSpans = append(h.EditedNewSpans, MatchSpan{
							FilePath:  newFile,
							StartLine: h.NewStart,
							EndLine:   end,
						})
					}
					h.ReportHunks = append(h.ReportHunks, DiffHunk{
						FilePath:  newFile,
						StartLine: h.NewStart,
						EndLine:   end,
					})
				}
			}
			continue
		}

		prevOld := h.OldStart
		if h.OldCount > 0 {
			prevOld = h.OldStart - 1
		}
		prevNew := h.NewStart
		if h.NewCount > 0 {
			prevNew = h.NewStart - 1
		}

		idx := 0
		for idx < len(h.Lines) {
			if h.Lines[idx].Kind == ' ' {
				prevOld = h.Lines[idx].OldLine
				prevNew = h.Lines[idx].NewLine
				idx++
				continue
			}

			minOld, maxOld := 0, 0
			minNew, maxNew := 0, 0
			for idx < len(h.Lines) && h.Lines[idx].Kind != ' ' {
				l := h.Lines[idx]
				switch l.Kind {
				case '-':
					if minOld == 0 {
						minOld = l.OldLine
					}
					maxOld = l.OldLine
				case '+':
					if minNew == 0 {
						minNew = l.NewLine
					}
					maxNew = l.NewLine
				}
				idx++
			}

			// Old-side tight edit span.
			if oldFile != "" {
				if minOld > 0 {
					h.EditedOldSpans = append(h.EditedOldSpans, MatchSpan{
						FilePath:  oldFile,
						StartLine: minOld,
						EndLine:   maxOld,
						Deleted:   fd.Kind == FileDeleted,
					})
				} else if minNew > 0 && prevOld > 0 {
					h.EditedOldSpans = append(h.EditedOldSpans, MatchSpan{
						FilePath:          oldFile,
						StrictInsertAfter: prevOld,
					})
				}
			}

			// New-side tight edit span & clean report hunk.
			if fd.Kind == FileDeleted {
				if minOld > 0 && oldFile != "" {
					h.ReportHunks = append(h.ReportHunks, DiffHunk{
						FilePath:  oldFile,
						StartLine: minOld,
						EndLine:   maxOld,
						Deleted:   true,
					})
				}
			} else if newFile != "" {
				if minNew > 0 {
					h.EditedNewSpans = append(h.EditedNewSpans, MatchSpan{
						FilePath:  newFile,
						StartLine: minNew,
						EndLine:   maxNew,
					})
					h.ReportHunks = append(h.ReportHunks, DiffHunk{
						FilePath:  newFile,
						StartLine: minNew,
						EndLine:   maxNew,
					})
				} else if minOld > 0 {
					// Pure deletion sub-block: emit strict gap for matching
					// and a non-inverted anchor DiffHunk{prevNew, prevNew}
					// (or {0, 0} at top-of-file) for reportHunks.
					if prevNew > 0 {
						h.EditedNewSpans = append(h.EditedNewSpans, MatchSpan{
							FilePath:          newFile,
							StrictInsertAfter: prevNew,
						})
					}
					anchor := prevNew
					if anchor < 0 {
						anchor = 0
					}
					h.ReportHunks = append(h.ReportHunks, DiffHunk{
						FilePath:  newFile,
						StartLine: anchor,
						EndLine:   anchor,
					})
				}
			}

			if maxOld > 0 {
				prevOld = maxOld
			}
			if maxNew > 0 {
				prevNew = maxNew
			}
		}
	}
}

// ReportHunksAndChanges projects parsed UnifiedFileDiff entries onto clean,
// non-inverted report DiffHunks and FileChanges across all entries.
func ReportHunksAndChanges(files []UnifiedFileDiff) ([]DiffHunk, []FileChange) {
	var (
		hunks   []DiffHunk
		changes []FileChange
	)
	for _, f := range files {
		if fc := f.FileChange(); fc.Path != "" {
			changes = append(changes, fc)
		}
		for _, h := range f.Hunks {
			hunks = append(hunks, h.ReportHunks...)
		}
	}
	return hunks, changes
}

// MatchSpansFromParsed collects tight -U0-equivalent MatchSpans for on-disk
// diffs: EditedNewSpans for non-deleted files and EditedOldSpans for deleted
// files (skipping unsafe paths).
func MatchSpansFromParsed(files []UnifiedFileDiff) []MatchSpan {
	var spans []MatchSpan
	for _, f := range files {
		if f.Kind == FileDeleted {
			if f.UnsafeOldPath {
				continue
			}
			for _, h := range f.Hunks {
				spans = append(spans, h.EditedOldSpans...)
			}
			continue
		}
		if f.UnsafeNewPath {
			continue
		}
		for _, h := range f.Hunks {
			spans = append(spans, h.EditedNewSpans...)
		}
	}
	return spans
}

// NewSideLinesFromParsed extracts the per-file new-side (added + context) lines
// from parsed UnifiedFileDiff entries. Keys match DiffHunk.FilePath.
func NewSideLinesFromParsed(files []UnifiedFileDiff) map[string][]HunkLine {
	lines := make(map[string][]HunkLine)
	for _, f := range files {
		if f.Kind == FileDeleted || f.NewPath == "" {
			continue
		}
		for _, h := range f.Hunks {
			for _, l := range h.Lines {
				if l.Kind == '-' || l.NewLine <= 0 {
					continue
				}
				side := " "
				if l.Kind == '+' {
					side = "+"
				}
				lines[f.NewPath] = append(lines[f.NewPath], HunkLine{
					NewLine: l.NewLine,
					Side:    side,
					Text:    l.Text,
				})
			}
		}
	}
	return lines
}

// stripDiffTimestamp splits optional `diff -u` timestamps strictly on '\t'
// (never spaces, preserving filenames containing spaces) before /dev/null checks.
func stripDiffTimestamp(s string) string {
	if i := strings.IndexByte(s, '\t'); i >= 0 {
		return s[:i]
	}
	return s
}

// isUnsafeDiffPath evaluates platform-independent path-safety hazards on both
// raw and strings.TrimSpace(raw) strictly before cleanDiffPath can collapse
// traversal segments or strip leading whitespace.
func isUnsafeDiffPath(raw string) bool {
	if raw == "" {
		return false
	}
	return checkUnsafeDiffPath(raw) || checkUnsafeDiffPath(strings.TrimSpace(raw))
}

func checkUnsafeDiffPath(p string) bool {
	if p == "" {
		return false
	}
	if strings.IndexByte(p, 0) >= 0 {
		return true
	}
	if p[0] == '/' || p[0] == '\\' {
		return true
	}
	if filepath.IsAbs(p) || filepath.VolumeName(p) != "" {
		return true
	}
	if len(p) >= 2 && isASCIIAlpha(p[0]) && p[1] == ':' {
		return true
	}
	start := 0
	for i := 0; i <= len(p); i++ {
		if i == len(p) || p[i] == '/' || p[i] == '\\' {
			if p[start:i] == ".." {
				return true
			}
			start = i + 1
		}
	}
	return false
}

func isASCIIAlpha(b byte) bool {
	return (b >= 'a' && b <= 'z') || (b >= 'A' && b <= 'Z')
}

// parseUnifiedHunkHeader parses "@@ -oldStart[,oldCount] +newStart[,newCount] @@"
// strictly: exactly one old range then one new range, unsigned decimal fields,
// and nothing but optional section text (after a space or tab) past the
// closing "@@". Combined-diff "@@@" headers, empty counts ("-1,"), and an
// empty "0,0" hunk are rejected.
func parseUnifiedHunkHeader(line string) (oldStart, oldCount, newStart, newCount int, ok bool) {
	if !strings.HasPrefix(line, "@@ ") {
		return 0, 0, 0, 0, false
	}
	rest := line[3:]
	end := strings.Index(rest, " @@")
	if end <= 0 {
		return 0, 0, 0, 0, false
	}
	if tail := rest[end+3:]; tail != "" && tail[0] != ' ' && tail[0] != '\t' {
		return 0, 0, 0, 0, false
	}
	fields := strings.Fields(rest[:end])
	if len(fields) != 2 || !strings.HasPrefix(fields[0], "-") || !strings.HasPrefix(fields[1], "+") {
		return 0, 0, 0, 0, false
	}
	var valid bool
	if oldStart, oldCount, valid = parseHunkRange(fields[0][1:]); !valid {
		return 0, 0, 0, 0, false
	}
	if newStart, newCount, valid = parseHunkRange(fields[1][1:]); !valid {
		return 0, 0, 0, 0, false
	}
	if oldCount == 0 && newCount == 0 {
		return 0, 0, 0, 0, false
	}
	return oldStart, oldCount, newStart, newCount, true
}

// parseHunkRange parses "start[,count]" with unsigned decimal fields. A
// missing count means 1; a zero start is only valid with an explicit zero
// count.
func parseHunkRange(spec string) (start, count int, ok bool) {
	startStr, countStr, hasComma := strings.Cut(spec, ",")
	if !isASCIIDigits(startStr) || (hasComma && !isASCIIDigits(countStr)) {
		return 0, 0, false
	}
	s, err := strconv.Atoi(startStr)
	if err != nil {
		return 0, 0, false
	}
	c := 1
	if hasComma {
		if c, err = strconv.Atoi(countStr); err != nil {
			return 0, 0, false
		}
	}
	if s == 0 && c > 0 {
		return 0, 0, false
	}
	return s, c, true
}

func isASCIIDigits(s string) bool {
	if s == "" {
		return false
	}
	for i := 0; i < len(s); i++ {
		if s[i] < '0' || s[i] > '9' {
			return false
		}
	}
	return true
}

// parseGitQuotedToken decodes one leading git C-quoted token ("...") from s
// and returns the decoded bytes and the text after the closing quote. Only
// the escapes git writes are accepted: \" \ \t \n \r \a \b \f \v and
// three-digit octal \ooo up to \377. Unknown escapes, out-of-range octal and
// unterminated quotes fail.
func parseGitQuotedToken(s string) (decoded, rest string, ok bool) {
	if len(s) < 2 || s[0] != '"' {
		return "", "", false
	}
	buf := make([]byte, 0, len(s))
	for i := 1; i < len(s); i++ {
		c := s[i]
		switch c {
		case '"':
			return string(buf), s[i+1:], true
		case '\\':
			i++
			if i >= len(s) {
				return "", "", false
			}
			switch e := s[i]; e {
			case '"', '\\':
				buf = append(buf, e)
			case 't':
				buf = append(buf, '\t')
			case 'n':
				buf = append(buf, '\n')
			case 'r':
				buf = append(buf, '\r')
			case 'a':
				buf = append(buf, '\a')
			case 'b':
				buf = append(buf, '\b')
			case 'f':
				buf = append(buf, '\f')
			case 'v':
				buf = append(buf, '\v')
			case '0', '1', '2', '3':
				if i+2 >= len(s) || !isOctalDigit(s[i+1]) || !isOctalDigit(s[i+2]) {
					return "", "", false
				}
				buf = append(buf, (e-'0')<<6|(s[i+1]-'0')<<3|(s[i+2]-'0'))
				i += 2
			default:
				return "", "", false
			}
		default:
			buf = append(buf, c)
		}
	}
	return "", "", false
}

func isOctalDigit(b byte) bool { return b >= '0' && b <= '7' }

// unquoteGitPath decodes a path that is exactly one git C-quoted token.
func unquoteGitPath(raw string) (string, bool) {
	dec, tail, ok := parseGitQuotedToken(raw)
	if !ok || tail != "" {
		return "", false
	}
	return dec, true
}

// stripPairedAB removes a/ and b/ from a diff --git token pair only when both
// carry them, so --no-prefix paths under a literal a/ directory survive.
func stripPairedAB(left, right string) (string, string) {
	if strings.HasPrefix(left, "a/") && strings.HasPrefix(right, "b/") {
		return left[2:], right[2:]
	}
	return left, right
}

// parseDiffGitFallbackRaw recovers the raw old/new paths from a diff --git
// header and reports whether the header has a valid shape. Quoted tokens
// (core.quotePath) are decoded; distinct unquoted paths are valid but return
// empty paths, because a space-split guess could be wrong and the exact paths
// come from rename/copy/---/+++ headers.
func parseDiffGitFallbackRaw(line string) (oldRaw, newRaw string, validHeader bool) {
	if p := parseDiffGitRawPath(line); p != "" {
		return p, p, true
	}
	rest := strings.TrimPrefix(line, "diff --git ")
	if rest == "" {
		return "", "", false
	}

	if rest[0] == '"' {
		left, afterLeft, ok := parseGitQuotedToken(rest)
		if !ok || len(afterLeft) < 2 || afterLeft[0] != ' ' {
			return "", "", false
		}
		rightRaw := afterLeft[1:]
		var right string
		if rightRaw[0] == '"' {
			dec, tail, ok := parseGitQuotedToken(rightRaw)
			if !ok || tail != "" {
				return "", "", false
			}
			right = dec
		} else {
			if strings.TrimSpace(rightRaw) == "" || strings.Contains(rightRaw, `"`) {
				return "", "", false
			}
			right = rightRaw
		}
		left, right = stripPairedAB(left, right)
		return left, right, true
	}

	if idx := strings.Index(rest, ` "`); idx > 0 {
		left := rest[:idx]
		if strings.TrimSpace(left) == "" || strings.Contains(left, `"`) {
			return "", "", false
		}
		right, tail, ok := parseGitQuotedToken(rest[idx+1:])
		if !ok || tail != "" {
			return "", "", false
		}
		left, right = stripPairedAB(left, right)
		return left, right, true
	}

	if strings.Contains(rest, `"`) {
		return "", "", false
	}
	// --no-prefix with the same path on both sides.
	if half := len(rest) / 2; len(rest) >= 3 && len(rest)%2 == 1 && rest[half] == ' ' && rest[:half] == rest[half+1:] {
		return rest[:half], rest[:half], true
	}
	// Distinct paths, possibly containing spaces (which git does not quote).
	if strings.HasPrefix(rest, "a/") && strings.Contains(rest[2:], " b/") {
		return "", "", true
	}
	if idx := strings.IndexByte(rest, ' '); idx > 0 && idx < len(rest)-1 &&
		strings.TrimSpace(rest[:idx]) != "" && strings.TrimSpace(rest[idx+1:]) != "" {
		return "", "", true
	}
	return "", "", false
}
