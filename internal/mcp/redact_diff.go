package mcp

import (
	"cmp"
	"context"
	"path"
	"slices"
	"strconv"
	"strings"
	"sync"

	"github.com/zzet/gortex/internal/analysis"
	"github.com/zzet/gortex/internal/astquery"
	"github.com/zzet/gortex/internal/review"
	"github.com/zzet/gortex/internal/secretredact"
)

const (
	maxOldVersionBytes = 32 << 20
	keyBlockMarker     = "-----BEGIN" // the marker secretredact.NeedsWholeFileRedaction looks for
)

// redactDiffs is redactForRead for unified diff text: a line has the values
// withheld that read_file withholds in the old or the new version of the file.
// Lines are replaced one by one, so hunk ranges, line counts and all other
// lines stay as they were, whatever the files are called. repoRoot is the
// repository git made the diffs in, or "" for a pasted diff, of which only the
// lines it shows are known.
func (s *Server) redactDiffs(ctx context.Context, repoRoot string, texts ...string) []string {
	out := slices.Clone(texts)
	if !s.redactConfigSecretsEnabled("") {
		return out
	}
	lines := make([][]string, len(texts))
	waiting := map[string][]*diffFile{} // by the object ID of the old version
	var ids []string
	for i, text := range texts {
		lines[i] = strings.SplitAfter(text, "\n")
		for _, f := range s.splitDiff(lines[i]) {
			if len(f.hunks) == 0 {
				continue
			}
			f.old = make([]oldVersion, len(f.oldIDs))
			for _, id := range f.oldIDs {
				if repoRoot == "" || f.submodule || strings.Trim(id, "0") == "" {
					continue
				}
				if waiting[id] == nil {
					ids = append(ids, id)
				}
				waiting[id] = append(waiting[id], f)
				f.missing++
			}
			if f.missing == 0 {
				s.redactDiffFile(f, repoRoot == "" || f.submodule)
			}
		}
	}
	// Each file is redacted as soon as its old version is read, so the
	// contents are not all held at once.
	arrived := func(id string, v oldVersion) {
		for _, f := range waiting[id] {
			for i := range f.old {
				if f.oldIDs[i] == id {
					f.old[i] = v
				}
			}
			if f.missing--; f.missing == 0 {
				s.redactDiffFile(f, false)
			}
		}
		delete(waiting, id)
	}
	_ = analysis.ReadGitBlobs(ctx, repoRoot, ids, maxOldVersionBytes, func(i int, content []byte) {
		if content != nil && isGitBlob(content, ids[i]) {
			arrived(ids[i], oldVersion{read: true, content: string(content)})
		}
	})
	// What git did not return as announced is unread.
	for _, id := range ids {
		arrived(id, oldVersion{})
	}
	for i := range texts {
		out[i] = strings.Join(lines[i], "")
	}
	return out
}

func (s *Server) redactDiff(ctx context.Context, repoRoot, text string) string {
	return s.redactDiffs(ctx, repoRoot, text)[0]
}

// redactPatch is redactDiffs for files ParseReviewPatch returned.
func (s *Server) redactPatch(ctx context.Context, repoRoot string, files []*analysis.UnifiedFileDiff) {
	texts := make([]string, len(files))
	for i, f := range files {
		var b strings.Builder
		b.WriteString(f.RawHeader)
		for _, h := range f.Hunks {
			b.WriteString(h.RawDiff)
		}
		texts[i] = b.String()
	}
	for i, red := range s.redactDiffs(ctx, repoRoot, texts...) {
		if red == texts[i] {
			continue
		}
		rest := strings.SplitAfter(red, "\n")[strings.Count(files[i].RawHeader, "\n"):]
		for j := range files[i].Hunks {
			h := &files[i].Hunks[j]
			n := len(strings.SplitAfter(strings.TrimSuffix(h.RawDiff, "\n"), "\n"))
			h.RawDiff, rest = strings.Join(rest[:n], ""), rest[n:]
		}
	}
}

// previewDiff is unifiedDiff for the answer of a dry run, with the values
// withheld that read_file withholds in either version of the file.
func (s *Server) previewDiff(preview map[string]any, path, before, after string) {
	raw := unifiedDiff(path, before, after)
	preview["diff"] = raw
	if raw == "" || !s.redactConfigSecretsEnabled(path) {
		return
	}
	lines := strings.SplitAfter(raw, "\n")
	for _, f := range s.splitDiff(lines) {
		f.oldPath, f.newPath, f.old = path, path, []oldVersion{{read: true, content: before}}
		s.redactDiffFile(f, false)
	}
	if red := strings.Join(lines, ""); red != raw {
		preview["diff"] = red
		preview["omissions"] = []map[string]any{omission("secrets_withheld",
			"secret-shaped values are withheld in this diff only; the edit itself is unchanged")}
	}
}

// oldVersion is a file as it was before the diff. read is false when git did
// not return all of it.
type oldVersion struct {
	read    bool
	content string
}

func isGitBlob(content []byte, id string) bool {
	return strings.HasPrefix(gitBlobOID(content, false), id) || strings.HasPrefix(gitBlobOID(content, true), id)
}

// diffFile is one file of a diff. lines are all lines of the diff, with their
// line ends; redaction replaces them in place.
type diffFile struct {
	lines            []string
	oldPath, newPath string
	oldIDs           []string // one, or one for each parent of a merge
	old              []oldVersion
	missing          int // old versions not read yet
	merge, submodule bool
	loose            bool // a hunk header cannot be read: its lines are not header lines
	hunks            []diffHunk
}

// diffHunk is lines[start:end]; the first is the @@ line.
type diffHunk struct {
	start, end         int
	oldStart, oldCount int
}

// above returns how many lines of the old version are above the hunk.
func (h diffHunk) above() int {
	if h.oldCount > 0 {
		return max(0, h.oldStart-1)
	}
	return h.oldStart
}

// splitDiff finds the files and hunks in the lines of a diff. It refuses
// nothing: lines that belong to no hunk are redacted here, one by one.
func (s *Server) splitDiff(lines []string) []*diffFile {
	var files []*diffFile
	var f *diffFile
	begin := func() {
		f = &diffFile{lines: lines}
		files = append(files, f)
	}
	for i := 0; i < len(lines); i++ {
		line := strings.TrimRight(lines[i], "\r\n")
		switch {
		case strings.HasPrefix(line, "diff --git "):
			begin()
			// Usually the --- and +++ lines name the file, a pasted diff can lack
			// them.
			if at := strings.LastIndex(line, " b/"); at > 0 {
				f.newPath = diffHeaderPath("+++" + line[at:])
				f.oldPath = f.newPath
			}
			continue
		case strings.HasPrefix(line, "diff --cc "), strings.HasPrefix(line, "diff --combined "):
			begin()
			f.merge = true
			continue
		case strings.HasPrefix(line, "Submodule "), strings.HasPrefix(line, "* Unmerged path "):
			f = nil
		case strings.HasPrefix(line, "--- ") && i+1 < len(lines) && strings.HasPrefix(lines[i+1], "+++ "):
			if f == nil || len(f.hunks) > 0 || f.loose {
				begin()
			}
			f.oldPath, f.newPath = diffHeaderPath(line), diffHeaderPath(strings.TrimRight(lines[i+1], "\r\n"))
			i++
			continue
		case strings.HasPrefix(line, "@@"):
			if f == nil {
				begin()
			}
			h, ok := readHunk(lines, i, f.merge)
			if ok {
				f.hunks = append(f.hunks, h)
				i = h.end - 1
				continue
			}
			f.loose = true
		case f != nil && len(f.hunks) == 0 && !f.loose && (line == "" || !strings.ContainsRune("+- ", rune(line[0]))):
			// Header lines: modes, object IDs, names.
			if ids, ok := strings.CutPrefix(line, "index "); ok {
				old, rest, _ := strings.Cut(ids, "..")
				f.oldIDs = strings.Split(old, ",")
				f.submodule = strings.HasSuffix(rest, " "+analysis.GitGitlinkMode)
			}
			f.submodule = f.submodule || strings.HasSuffix(line, " file mode "+analysis.GitGitlinkMode)
			continue
		}
		if line == "" {
			continue
		}
		name := ""
		if f != nil {
			name = f.path()
		}
		if f != nil && strings.ContainsRune("+- ", rune(line[0])) && (s.isConfigDiffPath(f.oldPath) || s.isConfigDiffPath(f.newPath)) {
			f.withhold(i, 1, secretredact.Placeholder)
			continue
		}
		if red := s.redactForRead("", name, line); red != line {
			lines[i] = red + lines[i][len(line):]
		}
	}
	return files
}

// path returns the name the file has now, or had before it was removed.
func (f *diffFile) path() string { return cmp.Or(f.newPath, f.oldPath) }

// readHunk reads the hunk at lines[start]. Its counts say where it ends: a
// removed line can look like a header. The lines of a merge can not.
func readHunk(lines []string, start int, merge bool) (diffHunk, bool) {
	h := diffHunk{start: start, end: start + 1}
	if merge {
		for h.end < len(lines) && lines[h.end] != "" && strings.IndexByte("+- \\\r\n", lines[h.end][0]) >= 0 {
			h.end++
		}
		return h, strings.HasPrefix(lines[start], "@@@")
	}
	ranges, ok := strings.CutPrefix(lines[start], "@@ -")
	if !ok {
		return h, false
	}
	ranges, _, ok = strings.Cut(ranges, " @@")
	before, after, two := strings.Cut(ranges, " +")
	var newCount int
	var okOld, okNew bool
	h.oldStart, h.oldCount, okOld = diffRange(before)
	_, newCount, okNew = diffRange(after)
	if !ok || !two || !okOld || !okNew {
		return h, false
	}
	for oldLeft := h.oldCount; h.end < len(lines) && lines[h.end] != ""; h.end++ {
		kind := lines[h.end][0]
		if kind == '\\' {
			continue
		}
		if oldLeft <= 0 && newCount <= 0 {
			break
		}
		switch kind {
		case '-':
			oldLeft--
		case '+':
			newCount--
		case ' ', '\r', '\n':
			oldLeft--
			newCount--
		default:
			return h, true
		}
	}
	return h, true
}

func diffRange(text string) (start, count int, ok bool) {
	first, second, two := strings.Cut(text, ",")
	start, err := strconv.Atoi(first)
	if err != nil || start < 0 {
		return 0, 0, false
	}
	if !two {
		return start, 1, true
	}
	count, err = strconv.Atoi(second)
	return start, count, err == nil && count >= 0
}

// diffHeaderPath returns the name in a "--- a/name" or "+++ b/name" line, or
// "" for no file.
func diffHeaderPath(line string) string {
	name, _, _ := strings.Cut(line[len("--- "):], "\t")
	if strings.HasPrefix(name, `"`) {
		plain, err := strconv.Unquote(name)
		if err != nil {
			plain = strings.Trim(name, `"`)
		}
		name = plain
	}
	if name == "/dev/null" {
		return ""
	}
	if len(name) > 2 && name[1] == '/' {
		return name[2:]
	}
	return path.Clean(name)
}

// isConfigDiffPath reports whether read_file gives the file the config
// redaction.
func (s *Server) isConfigDiffPath(path string) bool {
	return path != "" && isConfigLeafContent(s.detectLanguageForContent(path, nil), path, "")
}

// withhold replaces lines[i] behind its first keep bytes.
func (f *diffFile) withhold(i, keep int, red string) {
	text := strings.TrimRight(f.lines[i], "\r\n")
	f.lines[i] = text[:min(keep, len(text))] + red + f.lines[i][len(text):]
}

// withholdAll replaces every line of the file's hunks. merge lines have one
// mark for each parent.
func (f *diffFile) withholdAll() {
	for _, h := range f.hunks {
		f.setSection(h, secretredact.Placeholder)
		for i := h.start + 1; i < h.end; i++ {
			switch text := strings.TrimRight(f.lines[i], "\r\n"); {
			case text == "" || text[0] == '\\':
			case f.merge:
				f.withhold(i, max(1, len(f.oldIDs)), secretredact.Placeholder)
			default:
				f.withhold(i, 1, secretredact.Placeholder)
			}
		}
	}
}

// section returns the text behind the ranges in the @@ line of a hunk.
func (f *diffFile) section(h diffHunk) string {
	line := strings.TrimRight(f.lines[h.start], "\r\n")
	at := line[:len(line)-len(strings.TrimLeft(line, "@"))]
	_, text, _ := strings.Cut(line[len(at):], " "+at+" ")
	return text
}

// setSection replaces what section returns.
func (f *diffFile) setSection(h diffHunk, red string) {
	if text := f.section(h); text != red && strings.TrimSpace(text) != "" {
		f.withhold(h.start, len(strings.TrimRight(f.lines[h.start], "\r\n"))-len(text), red)
	}
}

// diffSide is one version of a file and what redaction does to its lines.
type diffSide struct {
	path, language string
	fr             fileRedaction
}

func (s *Server) newDiffSide(path string, lines []string) diffSide {
	d := diffSide{path: path, language: s.detectLanguageForContent(path, nil)}
	d.fr = s.computeFileRedaction(d.language, path, []byte(strings.Join(lines, "\n")))
	return d
}

// redactDiffFile withholds values in the hunks of one file. A value can depend
// on a line the diff does not show (a YAML list below its key, the lines of a
// private key), so both versions are redacted as a whole: the hunks turn the
// old version into the new one. When the old version is not known to be the
// one the diff was made from, no line of the file is served. partial is set
// for a diff without a repository.
func (s *Server) redactDiffFile(f *diffFile, partial bool) {
	whole := s.isConfigDiffPath(f.oldPath) || s.isConfigDiffPath(f.newPath)
	for _, old := range f.old {
		whole = whole || strings.Contains(old.content, keyBlockMarker)
	}
	for _, h := range f.hunks {
		for _, line := range f.lines[h.start+1 : h.end] {
			whole = whole || strings.Contains(line, keyBlockMarker)
		}
	}
	readable := partial || len(f.old) > 0
	if !partial {
		for i, old := range f.old {
			empty := strings.Trim(f.idAt(i), "0") == ""
			readable = readable && (old.read || empty) && (!whole || len(old.content) <= astquery.DefaultMaxFileSize)
		}
	}
	switch {
	case !readable, f.merge && whole:
		f.withholdAll()
		return
	case f.merge:
		s.redactMergeFile(f, partial)
		return
	}

	var before []string
	if !partial {
		before = strings.Split(f.old[0].content, "\n")
	}
	shown, ok := f.shownLines(before)
	if !ok && !partial {
		if whole {
			f.withholdAll()
			return
		}
		// A converter made this text from the file. No value in the file
		// spans lines, so the shown lines are enough.
		before = nil
	}
	whole = whole && !partial
	var oldLines, newLines []string
	starts := make([]int, len(f.hunks)) // lines of the old version before a hunk
	next := 0
	for i, h := range f.hunks {
		if at := h.above(); whole {
			oldLines, newLines = append(oldLines, before[next:at]...), append(newLines, before[next:at]...)
			next = at + len(shown[i].old)
		}
		starts[i] = len(oldLines)
		oldLines, newLines = append(oldLines, shown[i].old...), append(newLines, shown[i].now...)
	}
	if whole {
		oldLines, newLines = append(oldLines, before[next:]...), append(newLines, before[next:]...)
	}
	was, now := s.newDiffSide(f.oldPath, oldLines), s.newDiffSide(f.newPath, newLines)
	s.redactSections(f, before, &was, whole, partial)

	oldLine, newLine := 0, 0
	for i, h := range f.hunks {
		newLine += starts[i] - oldLine
		oldLine = starts[i]
		for at := h.start + 1; at < h.end; at++ {
			text := strings.TrimSuffix(f.lines[at], "\n")
			if text != "" && text[0] == '\\' {
				continue
			}
			mark := byte(' ')
			if text != "" && text[0] != '\r' {
				mark = text[0]
			}
			red, hit := "", false
			if mark != '+' {
				oldLine++
				red, hit = was.fr.withheld(oldLine)
			}
			if mark != '-' {
				newLine++
				if after, also := now.fr.withheld(newLine); also {
					if hit && after != red {
						after = secretredact.Placeholder // each version withholds another part
					}
					red, hit = after, true
				}
			}
			if hit {
				f.withhold(at, 1, red)
			}
		}
	}
}

func (f *diffFile) idAt(i int) string {
	if i < len(f.oldIDs) {
		return f.oldIDs[i]
	}
	return "unknown"
}

// withheld returns what is served for a line that holds a value. The later
// lines of a private key are empty in a whole file, below the placeholder. A
// diff can show them alone, so each is marked.
func (fr fileRedaction) withheld(line int) (string, bool) {
	red, ok := fr.lines[line]
	if fr.all || ok && red == "" {
		return secretredact.Placeholder, true
	}
	return red, ok
}

type shownHunk struct{ old, now []string }

// shownLines returns the lines each hunk shows of the two versions. ok is
// false when they are not where the hunks say in before, the old version.
func (f *diffFile) shownLines(before []string) (shown []shownHunk, ok bool) {
	shown, ok = make([]shownHunk, len(f.hunks)), true
	next := 0
	for i, h := range f.hunks {
		for _, line := range f.lines[h.start+1 : h.end] {
			line = strings.TrimSuffix(line, "\n")
			mark, text := byte(' '), line
			if line != "" && line[0] != '\r' {
				mark, text = line[0], line[1:]
			}
			if mark == ' ' || mark == '-' {
				shown[i].old = append(shown[i].old, text)
			}
			if mark == ' ' || mark == '+' {
				shown[i].now = append(shown[i].now, text)
			}
		}
		at := h.above()
		end := at + len(shown[i].old)
		ok = ok && at >= next && end <= len(before) && slices.Equal(before[at:end], shown[i].old)
		next = end
	}
	return shown, ok
}

// redactSections withholds a value in the text git puts behind the ranges of
// a hunk: the start of a line of the old version above the hunk, cut to 80
// bytes. A cut value no longer looks like one, so the line itself decides.
func (s *Server) redactSections(f *diffFile, before []string, was *diffSide, whole, partial bool) {
	from, last, lastRed := 0, "", ""
	for _, h := range f.hunks {
		to := min(h.above(), len(before))
		text := f.section(h)
		red := text
		switch {
		case strings.TrimSpace(text) == "":
		case was.fr.all:
			red = secretredact.Placeholder
		case before == nil:
			red = s.redactForRead(was.language, was.path, text)
			if !partial && len(text) == 80 {
				red = secretredact.Placeholder
			}
		case text == last && lastRed != last:
			red = lastRed
		default:
			// Git searches up to the hunk before, and repeats the text of
			// that one if it finds nothing.
			found := text == last
			for i := to; i > from && red == text; i-- {
				at := strings.Index(before[i-1], text)
				if at < 0 {
					continue
				}
				found = true
				if whole {
					if line, hit := was.fr.withheld(i); hit {
						red = cutSection(line, at, text)
					}
				} else if line := s.redactForRead(was.language, was.path, before[i-1]); line != before[i-1] {
					red = cutSection(line, at, text)
				}
			}
			if !found {
				red = secretredact.Placeholder
			}
		}
		f.setSection(h, red)
		if text != "" {
			last, lastRed = text, red
		}
		from = to
	}
}

// cutSection returns what is left of text, which is found at a byte of a line,
// when redaction turns that line into red.
func cutSection(red string, at int, text string) string {
	value := strings.Index(red, secretredact.Placeholder)
	if value < at {
		return secretredact.Placeholder
	}
	kept := red[at:min(value, at+len(text))]
	switch {
	case kept == text:
		return text
	case strings.HasPrefix(text, kept):
		return kept + secretredact.Placeholder
	}
	return secretredact.Placeholder
}

// redactMergeFile redacts the diff of a merge line by line. No version of the
// file holds a key of several lines.
func (s *Server) redactMergeFile(f *diffFile, partial bool) {
	name, marks := f.path(), max(1, len(f.oldIDs))
	language := s.detectLanguageForContent(name, nil)
	for _, h := range f.hunks {
		if text := f.section(h); text != "" {
			// Git cuts this text too, and it can be from any version.
			red, found := s.redactForRead(language, name, text), partial
			for _, old := range f.old {
				for line := range strings.Lines(old.content) {
					if strings.Contains(line, text) {
						found = true
						if s.redactForRead(language, name, line) != line {
							red = secretredact.Placeholder
						}
					}
				}
			}
			if !found {
				red = secretredact.Placeholder
			}
			f.setSection(h, red)
		}
		for i := h.start + 1; i < h.end; i++ {
			text := strings.TrimRight(f.lines[i], "\r\n")
			if len(text) <= marks || text[0] == '\\' {
				continue
			}
			if red := s.redactForRead(language, name, text[marks:]); red != text[marks:] {
				f.withhold(i, marks, red)
			}
		}
	}
}

// packViewFor returns the view a review pack is rendered from, and a model
// reads: the same change with secret values withheld in the diff and in every
// source file.
func (s *Server) packViewFor(ctx context.Context, repoRoot, diffText string, view *review.ChangeView) func() *review.ChangeView {
	return sync.OnceValue(func() *review.ChangeView {
		return view.Redacted(s.redactDiff(ctx, repoRoot, diffText), func(path, content string) string {
			red := s.redactForRead(s.detectLanguageForContent(path, nil), path, content)
			if strings.Count(red, "\n") != strings.Count(content, "\n") {
				return secretredact.Placeholder
			}
			return red
		})
	})
}
