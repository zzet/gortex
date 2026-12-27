package mcp

import (
	"bytes"
	"context"
	"slices"
	"strings"
	"unicode/utf8"

	"github.com/zzet/gortex/internal/analysis"
	"github.com/zzet/gortex/internal/astquery"
	"github.com/zzet/gortex/internal/review"
	"github.com/zzet/gortex/internal/secretredact"
)

// redactDiffs is redactForRead for unified diff text. Every tool that serves
// diff text goes through it. Text without a withheld value comes back
// unchanged, and hunk ranges and line counts always stay as they were.
// repoRoot is the repository git made the diffs in, or "" for a pasted diff.
// A section the patch reader cannot split into hunks (a merge conflict) is
// withheld for a config file, or left alone when skipBroken is set because
// the caller does not serve such sections.
func (s *Server) redactDiffs(ctx context.Context, repoRoot string, skipBroken bool, texts ...string) []string {
	out := slices.Clone(texts)
	if !s.redactConfigSecretsEnabled("") {
		return out
	}
	var all []analysis.UnifiedFileDiff
	patches := make([]func(map[string]oldVersion) string, len(texts))
	for i, text := range texts {
		clean := patchText(text)
		files, err := analysis.ParseReviewPatch(clean, nil)
		switch {
		case err == nil:
			all = append(all, files...)
			patches[i] = func(old map[string]oldVersion) string {
				return s.redactPatch(repoRoot, text, clean, files, old, skipBroken)
			}
		case repoRoot == "":
			out[i] = s.redactForRead("", "", text)
		default:
			out[i] = secretredact.Placeholder + "\n"
		}
	}
	old := s.oldVersions(ctx, repoRoot, all)
	for i, redact := range patches {
		if redact != nil {
			out[i] = redact(old)
		}
	}
	return out
}

func (s *Server) redactDiff(ctx context.Context, repoRoot, text string, skipBroken bool) string {
	return s.redactDiffs(ctx, repoRoot, skipBroken, text)[0]
}

// patchText returns text with a "?" for each byte that is not text, which the
// patch reader refuses. The offsets in both strings are equal.
func patchText(text string) string {
	if utf8.ValidString(text) && strings.IndexByte(text, 0) < 0 {
		return text
	}
	clean := []byte(text)
	for i := 0; i < len(text); {
		r, size := utf8.DecodeRuneInString(text[i:])
		if r == 0 || (r == utf8.RuneError && size == 1) {
			clean[i] = '?'
		}
		i += size
	}
	return string(clean)
}

// redactPatch redacts one diff. clean is text as patchText returns it.
func (s *Server) redactPatch(repoRoot, text, clean string, files []analysis.UnifiedFileDiff, old map[string]oldVersion, skipBroken bool) string {
	var out strings.Builder
	pos, broken := 0, []string(nil)
	flush := func(end int) {
		section := text[pos:end]
		switch {
		case len(broken) == 0 || skipBroken:
		case slices.ContainsFunc(broken, s.isConfigDiffPath):
			first, _, _ := strings.Cut(section, "\n")
			section = first + "\n" + secretredact.Placeholder + "\n"
		default:
			section = s.redactForRead("", broken[0], section)
		}
		out.WriteString(section)
		pos, broken = end, nil
	}
	for _, f := range files {
		if f.RawHeader == "" {
			broken = append(broken, f.OldPath, f.NewPath)
			continue
		}
		flush(pos + strings.Index(clean[pos:], f.RawHeader))
		out.WriteString(text[pos : pos+len(f.RawHeader)])
		pos += len(f.RawHeader)
		f.Hunks = slices.Clone(f.Hunks)
		for i := range f.Hunks {
			end := pos + len(f.Hunks[i].RawDiff)
			f.Hunks[i].RawDiff = text[pos:end]
			pos = end
		}
		before := oldVersion{read: true}
		if id := oldObjectID(f.RawHeader); repoRoot != "" && strings.Trim(id, "0") != "" {
			before = old[id]
		}
		for _, hunk := range s.redactHunks(f, before) {
			out.WriteString(hunk)
		}
	}
	flush(len(text))
	return out.String()
}

// isConfigDiffPath reports whether read_file gives the file the config
// redaction.
func (s *Server) isConfigDiffPath(path string) bool {
	return isConfigLeafContent(s.detectLanguageForContent(path, nil), path, "")
}

// oldVersion is a file as it was before the diff. lines is set only when the
// hunks alone do not show which values to withhold: in a config file, and in
// any file with a private key. read is false when git could not return it.
type oldVersion struct {
	read  bool
	lines []string
}

const (
	maxOldVersionBytes = 32 << 20
	keyBlockMarker     = "-----BEGIN" // the marker secretredact.NeedsWholeFileRedaction looks for
)

// oldObjectID returns the object ID of the old version in a file's diff header.
func oldObjectID(header string) string {
	for line := range strings.Lines(header) {
		if ids, ok := strings.CutPrefix(line, "index "); ok {
			id, _, _ := strings.Cut(ids, "..")
			return id
		}
	}
	return ""
}

// oldVersions reads the old version of every file with hunks, by object ID.
func (s *Server) oldVersions(ctx context.Context, repoRoot string, files []analysis.UnifiedFileDiff) map[string]oldVersion {
	if repoRoot == "" {
		return nil
	}
	whole := map[string]bool{}
	var ids []string
	for _, f := range files {
		id := oldObjectID(f.RawHeader)
		if len(f.Hunks) == 0 || strings.Trim(id, "0") == "" {
			continue
		}
		if _, seen := whole[id]; !seen {
			ids = append(ids, id)
		}
		whole[id] = whole[id] || s.isConfigDiffPath(f.OldPath) || s.isConfigDiffPath(f.NewPath) ||
			slices.ContainsFunc(f.Hunks, func(h analysis.UnifiedHunk) bool { return strings.Contains(h.RawDiff, keyBlockMarker) })
	}
	old := make(map[string]oldVersion, len(ids))
	// On an error the files that were not read are withheld.
	_ = analysis.ReadGitBlobs(ctx, repoRoot, ids, maxOldVersionBytes, func(i int, content []byte) {
		need := whole[ids[i]] || bytes.Contains(content, []byte(keyBlockMarker))
		if content == nil || (need && len(content) > astquery.DefaultMaxFileSize) {
			return
		}
		v := oldVersion{read: true}
		if need {
			v.lines = strings.Split(string(content), "\n")
		}
		old[ids[i]] = v
	})
	return old
}

// diffSide is one version of a file: its lines and what redaction does to them.
type diffSide struct {
	path  string
	lines []string
	fr    fileRedaction
}

func (d *diffSide) withheld(line int) (string, bool) {
	if d.fr.all {
		return secretredact.Placeholder, true
	}
	red, ok := d.fr.lines[line]
	return red, ok
}

// redactHunks returns the file's hunks with secret values withheld. A value
// can depend on a line outside the hunk (a YAML list below its key, the lines
// of a private key), so where that is possible the file is redacted as a
// whole: the hunks turn the old version into the new one.
func (s *Server) redactHunks(f analysis.UnifiedFileDiff, old oldVersion) []string {
	before := old.lines
	was, now := diffSide{path: f.OldPath}, diffSide{path: f.NewPath}
	hunks := make([][]string, len(f.Hunks))
	starts := make([]int, len(f.Hunks))
	next := 0 // the first line of before that is not in was yet
	copyTo := func(end int) {
		if end = min(end, len(before)); end > next {
			was.lines, now.lines = append(was.lines, before[next:end]...), append(now.lines, before[next:end]...)
			next = end
		}
	}
	for i, h := range f.Hunks {
		hunks[i] = strings.Split(h.RawDiff, "\n")
		if h.OldCount > 0 {
			copyTo(h.OldStart - 1)
		} else {
			copyTo(h.OldStart)
		}
		starts[i] = len(was.lines)
		for _, line := range hunks[i][1:] {
			if line == "" || line[0] == '\\' {
				continue
			}
			if line[0] != '+' {
				was.lines = append(was.lines, line[1:])
				next++
			}
			if line[0] != '-' {
				now.lines = append(now.lines, line[1:])
			}
		}
	}
	copyTo(len(before))
	for _, side := range []*diffSide{&was, &now} {
		side.fr = s.computeFileRedaction(s.detectLanguageForContent(side.path, nil), side.path, []byte(strings.Join(side.lines, "\n")))
		side.fr.all = side.fr.all || !old.read
	}

	oldLine, newLine := 0, 0
	out := make([]string, len(hunks))
	for i, lines := range hunks {
		newLine += starts[i] - oldLine
		oldLine = starts[i]
		lines[0] = s.redactHunkHeader(lines[0], &was, oldLine)
		for j, line := range lines[1:] {
			if line == "" || line[0] == '\\' {
				continue
			}
			red, hit := "", false
			if line[0] != '+' {
				oldLine++
				red, hit = was.withheld(oldLine)
			}
			if line[0] != '-' {
				newLine++
				if !hit {
					red, hit = now.withheld(newLine)
				}
			}
			if hit {
				if strings.HasSuffix(line, "\r") {
					red += "\r"
				}
				lines[j+1] = line[:1] + red
			}
		}
		out[i] = strings.Join(lines, "\n")
	}
	return out
}

// redactHunkHeader withholds a value in the text git puts behind the ranges
// of a hunk header: an earlier line of the old version, cut to 80 bytes.
func (s *Server) redactHunkHeader(header string, was *diffSide, before int) string {
	ranges, section, ok := strings.Cut(header, " @@ ")
	if !ok || strings.TrimSpace(section) == "" {
		return header
	}
	red := s.redactForRead(s.detectLanguageForContent(was.path, nil), was.path, section)
	for i := before; i > 0; i-- {
		if strings.HasPrefix(was.lines[i-1], strings.TrimSuffix(section, "\r")) {
			if whole, hit := was.withheld(i); hit {
				red = whole
			}
			break
		}
	}
	if was.fr.all {
		red = secretredact.Placeholder
	}
	return ranges + " @@ " + red
}

// packViewFor returns the view a review pack is rendered from: the same
// change with secret values withheld in the diff and in every source file.
func (s *Server) packViewFor(ctx context.Context, repoRoot, diffText string, view *review.ChangeView) func() *review.ChangeView {
	return func() *review.ChangeView {
		return view.Redacted(s.redactDiff(ctx, repoRoot, diffText, false), func(path, content string) string {
			red := s.redactForRead(s.detectLanguageForContent(path, nil), path, content)
			if strings.Count(red, "\n") != strings.Count(content, "\n") {
				return secretredact.Placeholder
			}
			return red
		})
	}
}
