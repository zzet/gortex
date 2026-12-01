package analysis

import (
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
type UnifiedHunk struct {
	Header         string
	OldStart       int
	OldCount       int
	NewStart       int
	NewCount       int
	Lines          []UnifiedDiffLine
	OldNoNewline   bool
	NewNoNewline   bool
	EditedOldSpans []MatchSpan
	EditedNewSpans []MatchSpan
	ReportHunks    []DiffHunk
}

// UnifiedFileDiff is one parsed file entry from a unified diff (either git diff
// or plain diff -u).
type UnifiedFileDiff struct {
	OldPath       string
	NewPath       string
	Kind          FileChangeKind
	Binary        bool
	UnsafeOldPath bool
	UnsafeNewPath bool
	Hunks         []UnifiedHunk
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
	gitFallbackRaw string
	renameFromRaw  string
	renameToRaw    string
	hasRenameFrom  bool
	hasRenameTo    bool
	rawOldHeader   string
	rawNewHeader   string
	hasMinusHeader bool
	hasPlusHeader  bool
	added          bool
	deleted        bool
	renamed        bool
	binary         bool
	hunks          []UnifiedHunk
}

// ParseUnifiedDiff parses git diff and plain `diff -u` unified diff text in a
// single zero-copy line pass without bufio.Scanner line-length caps.
//
// Trailing blank context lines and whitespace-only added lines are preserved
// verbatim (never calling strings.TrimSpace on raw diff input).
func ParseUnifiedDiff(text string) []UnifiedFileDiff {
	if text == "" {
		return nil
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
		out          []UnifiedFileDiff
		cur          *unifiedEntryBuilder
		curHunk      *UnifiedHunk
		oldLine      int
		newLine      int
		oldRem       int
		newRem       int
		lastLineKind byte
	)

	finishHunk := func() {
		curHunk = nil
		oldLine, newLine = 0, 0
		oldRem, newRem = 0, 0
		lastLineKind = 0
	}

	flushEntry := func() {
		finishHunk()
		if cur == nil {
			return
		}
		if fd, ok := finalizeUnifiedEntry(cur); ok {
			out = append(out, fd)
		}
		cur = nil
	}

	startHunk := func(line string, oldStart, oldCount, newStart, newCount int) {
		cur.hunks = append(cur.hunks, UnifiedHunk{
			Header:   line,
			OldStart: oldStart,
			OldCount: oldCount,
			NewStart: newStart,
			NewCount: newCount,
		})
		curHunk = &cur.hunks[len(cur.hunks)-1]
		oldLine = oldStart
		newLine = newStart
		oldRem = oldCount
		newRem = newCount
		lastLineKind = 0
	}

	for {
		line, ok := nextLine()
		if !ok {
			break
		}

		// Rule 2: `diff --git ` always terminates any active hunk and entry.
		if strings.HasPrefix(line, "diff --git ") {
			flushEntry()
			cur = &unifiedEntryBuilder{
				gitFallbackRaw: parseDiffGitRawPath(line),
			}
			continue
		}

		// Rule 2: a valid `@@ -... +... @@` header terminates any active hunk
		// (supports short/hand-edited hunks at EOF or between hunks).
		if cur != nil && strings.HasPrefix(line, "@@ ") {
			if os, oc, ns, nc, valid := parseUnifiedHunkHeader(line); valid {
				startHunk(line, os, oc, ns, nc)
				continue
			}
		}

		// Rule 3: locale-agnostic `\ ` EOF no-newline marker, accepted both
		// mid-hunk and immediately after oldRem == 0 && newRem == 0.
		if curHunk != nil && lastLineKind != 0 && strings.HasPrefix(line, `\ `) {
			switch lastLineKind {
			case '-':
				curHunk.OldNoNewline = true
			case '+':
				curHunk.NewNoNewline = true
			case ' ':
				curHunk.OldNoNewline = true
				curHunk.NewNoNewline = true
			}
			continue
		}

		// Rule 1: while inside an active hunk with remaining counts, consume
		// body lines so deleted `-- ` (`--- `) or added `++ ` (`+++ `) lines
		// never hijack file headers.
		if curHunk != nil && (oldRem > 0 || newRem > 0) {
			if line == "" {
				// Rule 2: bare blank line treated as blank context line while
				// both oldRem > 0 && newRem > 0.
				if oldRem > 0 && newRem > 0 {
					curHunk.Lines = append(curHunk.Lines, UnifiedDiffLine{
						Kind:    ' ',
						Text:    "",
						OldLine: oldLine,
						NewLine: newLine,
					})
					oldLine++
					newLine++
					oldRem--
					newRem--
					lastLineKind = ' '
				}
				continue
			}
			switch line[0] {
			case ' ':
				curHunk.Lines = append(curHunk.Lines, UnifiedDiffLine{
					Kind:    ' ',
					Text:    line[1:],
					OldLine: oldLine,
					NewLine: newLine,
				})
				oldLine++
				newLine++
				if oldRem > 0 {
					oldRem--
				}
				if newRem > 0 {
					newRem--
				}
				lastLineKind = ' '
				continue
			case '+':
				curHunk.Lines = append(curHunk.Lines, UnifiedDiffLine{
					Kind:    '+',
					Text:    line[1:],
					NewLine: newLine,
				})
				newLine++
				if newRem > 0 {
					newRem--
				}
				lastLineKind = '+'
				continue
			case '-':
				curHunk.Lines = append(curHunk.Lines, UnifiedDiffLine{
					Kind:    '-',
					Text:    line[1:],
					OldLine: oldLine,
				})
				oldLine++
				if oldRem > 0 {
					oldRem--
				}
				lastLineKind = '-'
				continue
			}
			// Non-hunk-body line closes a short/hand-edited hunk and falls
			// through to header detection.
			finishHunk()
		} else if curHunk != nil && oldRem == 0 && newRem == 0 {
			finishHunk()
		}

		// Outside any active hunk body (oldRem == 0 && newRem == 0).

		// Plain `diff -u` entry detection (or a new entry starting after a
		// finished hunk/header pair): requires `--- ` immediately followed by
		// `+++ ` on the very next line so stray prose or YAML frontmatter
		// `--- ` never parses as a diff entry.
		if strings.HasPrefix(line, "--- ") {
			if cur != nil && !cur.hasMinusHeader && !cur.hasPlusHeader && len(cur.hunks) == 0 {
				rawOld := stripDiffTimestamp(strings.TrimPrefix(line, "--- "))
				cur.hasMinusHeader = true
				cur.rawOldHeader = rawOld
				if rawOld == "/dev/null" {
					cur.added = true
				}
				continue
			}
			if next, hasNext := peekLine(); hasNext && strings.HasPrefix(next, "+++ ") {
				flushEntry()
				_, _ = nextLine()
				rawOld := stripDiffTimestamp(strings.TrimPrefix(line, "--- "))
				rawNew := stripDiffTimestamp(strings.TrimPrefix(next, "+++ "))
				cur = &unifiedEntryBuilder{
					hasMinusHeader: true,
					rawOldHeader:   rawOld,
					hasPlusHeader:  true,
					rawNewHeader:   rawNew,
					added:          rawOld == "/dev/null",
					deleted:        rawNew == "/dev/null",
				}
				continue
			}
			continue
		}

		if cur == nil {
			continue
		}

		switch {
		case strings.HasPrefix(line, "+++ "):
			if !cur.hasPlusHeader && len(cur.hunks) == 0 {
				rawNew := stripDiffTimestamp(strings.TrimPrefix(line, "+++ "))
				cur.hasPlusHeader = true
				cur.rawNewHeader = rawNew
				if rawNew == "/dev/null" {
					cur.deleted = true
				}
			}
		case strings.HasPrefix(line, "new file mode "):
			cur.added = true
		case strings.HasPrefix(line, "deleted file mode "):
			cur.deleted = true
		case strings.HasPrefix(line, "rename from "):
			cur.renamed = true
			cur.hasRenameFrom = true
			cur.renameFromRaw = strings.TrimPrefix(line, "rename from ")
		case strings.HasPrefix(line, "rename to "):
			cur.renamed = true
			cur.hasRenameTo = true
			cur.renameToRaw = strings.TrimPrefix(line, "rename to ")
		case strings.HasPrefix(line, "Binary files ") || line == "GIT binary patch":
			cur.binary = true
		}
	}

	flushEntry()
	return out
}

func finalizeUnifiedEntry(st *unifiedEntryBuilder) (UnifiedFileDiff, bool) {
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
			if strings.HasPrefix(oldHdr, "a/") {
				oldHdr = oldHdr[2:]
			}
			if strings.HasPrefix(newHdr, "b/") {
				newHdr = newHdr[2:]
			}
		}
	}

	// Determine the final winning raw path for each side strictly before
	// cleanDiffPath so path-safety detection sees uncollapsed `..` segments
	// and leading whitespace.
	rawOld := st.gitFallbackRaw
	rawNew := st.gitFallbackRaw
	if st.hasRenameFrom {
		rawOld = st.renameFromRaw
	}
	if st.hasRenameTo {
		rawNew = st.renameToRaw
	}
	if st.hasMinusHeader {
		if st.rawOldHeader == "/dev/null" {
			rawOld = ""
		} else {
			rawOld = oldHdr
		}
	}
	if st.hasPlusHeader {
		if st.rawNewHeader == "/dev/null" {
			rawNew = ""
		} else {
			rawNew = newHdr
		}
	}

	var kind FileChangeKind
	switch {
	case st.renamed:
		kind = FileRenamed
	case st.deleted:
		kind = FileDeleted
		rawNew = ""
	case st.added:
		kind = FileAdded
		rawOld = ""
	default:
		kind = FileModified
	}

	unsafeOld := isUnsafeDiffPath(rawOld)
	unsafeNew := isUnsafeDiffPath(rawNew)

	oldPath := cleanDiffPath(rawOld)
	newPath := cleanDiffPath(rawNew)

	if kind == FileDeleted {
		if oldPath == "" {
			return UnifiedFileDiff{}, false
		}
	} else {
		if newPath == "" {
			return UnifiedFileDiff{}, false
		}
	}

	fd := UnifiedFileDiff{
		OldPath:       oldPath,
		NewPath:       newPath,
		Kind:          kind,
		Binary:        st.binary,
		UnsafeOldPath: unsafeOld,
		UnsafeNewPath: unsafeNew,
		Hunks:         st.hunks,
	}
	computeFileDiffSpans(&fd)
	return fd, true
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

// parseUnifiedHunkHeader parses "@@ -oldStart[,oldCount] +newStart[,newCount] @@".
func parseUnifiedHunkHeader(line string) (oldStart, oldCount, newStart, newCount int, ok bool) {
	if !strings.HasPrefix(line, "@@ ") {
		return 0, 0, 0, 0, false
	}
	rest := line[3:]
	end := strings.Index(rest, " @@")
	if end < 0 {
		return 0, 0, 0, 0, false
	}
	headerBody := strings.TrimSpace(rest[:end])
	var gotOld, gotNew bool
	for _, field := range strings.Fields(headerBody) {
		switch {
		case strings.HasPrefix(field, "-") && !gotOld:
			s, c, valid := parseHunkRange(field[1:])
			if !valid {
				return 0, 0, 0, 0, false
			}
			oldStart, oldCount, gotOld = s, c, true
		case strings.HasPrefix(field, "+") && !gotNew:
			s, c, valid := parseHunkRange(field[1:])
			if !valid {
				return 0, 0, 0, 0, false
			}
			newStart, newCount, gotNew = s, c, true
		}
	}
	if !gotOld || !gotNew {
		return 0, 0, 0, 0, false
	}
	return oldStart, oldCount, newStart, newCount, true
}

func parseHunkRange(spec string) (start, count int, ok bool) {
	if spec == "" {
		return 0, 0, false
	}
	startStr := spec
	countStr := ""
	if i := strings.IndexByte(spec, ','); i >= 0 {
		startStr = spec[:i]
		countStr = spec[i+1:]
	}
	s, err := strconv.Atoi(startStr)
	if err != nil || s < 0 {
		return 0, 0, false
	}
	if countStr == "" {
		return s, 1, true
	}
	c, err := strconv.Atoi(countStr)
	if err != nil || c < 0 {
		return 0, 0, false
	}
	return s, c, true
}
