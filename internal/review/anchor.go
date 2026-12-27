package review

import (
	"context"
	"fmt"
	"os"
	"path"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/zzet/gortex/internal/analysis"
	"github.com/zzet/gortex/internal/gitcmd"
	"github.com/zzet/gortex/internal/graph"
	"github.com/zzet/gortex/internal/pathguard"
)

// Anchor-method labels record which resolver tier located a snippet. They ride
// on Finding.Anchor so a caller can tell an exact hunk hit from a fuzzy or LLM
// re-location. An unresolved anchor carries Line == 0 so callers drop it.
const (
	AnchorExactHunk  = "exact_hunk" // matched a new-side hunk/context line
	AnchorOldSide    = "old_side"   // matched a removed (old-side) line
	AnchorFullFile   = "full_file"  // matched the post-change file on disk
	AnchorLLM        = "llm"        // re-located by the LLM fallback seam
	AnchorUnresolved = "unresolved" // nothing matched
)

const (
	sideRight = "RIGHT" // new-side
	sideLeft  = "LEFT"  // old-side
)

// DiffLine is one line carried out of a unified diff for snippet anchoring.
// For new-side lines NewLine is the post-change line number and Added marks an
// inserted line (vs a context line). For old-side lines NewLine is the line's
// position in the pre-change file and Added is false.
type DiffLine struct {
	NewLine int    `json:"new_line"`
	Text    string `json:"text"`
	Added   bool   `json:"added"`
}

// FileChange is the per-file view a reviewer grounds against: the new-side
// (post-change) lines a finding anchors to, plus the removed old-side lines so
// a snippet that survives only in the pre-change text can still be located.
type FileChange struct {
	Path     string     `json:"path"`
	Lines    []DiffLine `json:"lines"`               // new-side: added + context
	OldLines []DiffLine `json:"old_lines,omitempty"` // removed (old-side)
}

// ChangeView is the per-PR/diff view a reviewer grounds against: every changed
// file with its new-side and old-side lines, keyed by cleaned relative path.
type ChangeView struct {
	RepoRoot   string
	RepoPrefix string
	ByFile     map[string]*FileChange
	// Sources holds in-memory reconstructed post-change file bytes keyed by
	// cleaned repo-relative path (bounded by the request retention cap).
	Sources map[string][]byte
	// ReadFile, when non-nil, is the exclusive confined regular-file reader for
	// files not present in Sources; readFile never falls back to raw os.ReadFile
	// when ReadFile is set.
	ReadFile func(relPath string) ([]byte, bool)
	// LineMaps holds per-file pre-patch -> post-patch edit-block mappings for
	// Tier 2a unapplied patches.
	LineMaps map[string]*LineMap
	// PackView, when set, returns the view a review pack is rendered from and a
	// model is shown: this one with secret values withheld. The rules read the
	// original.
	PackView func() *ChangeView
}

func (v *ChangeView) packView() *ChangeView {
	if v != nil && v.PackView != nil {
		return v.PackView()
	}
	return v
}

// Redacted returns the view with the lines of diffText, the redacted text of
// the same diff, and with redact applied to every source file it reads.
func (v *ChangeView) Redacted(diffText string, redact func(path, content string) string) *ChangeView {
	out := ChangeViewFromDiff("", diffText)
	out.RepoPrefix, out.LineMaps = v.RepoPrefix, v.LineMaps
	out.ReadFile = func(path string) ([]byte, bool) {
		data, ok := v.readFile(path)
		return []byte(redact(path, string(data))), ok
	}
	return out
}

// EditBlock describes one contiguous replacement, deletion, or pure insertion
// mapping pre-patch lines onto post-patch lines in a Tier 2a unapplied diff.
type EditBlock struct {
	OldStart       int
	OldCount       int
	NewStart       int
	NewCount       int
	CumDeltaBefore int
}

func (b EditBlock) oldEnd() int {
	if b.OldCount > 0 {
		return b.OldStart + b.OldCount - 1
	}
	return b.OldStart
}

// LineMap maps pre-patch (old-side) line numbers and spans onto post-patch
// (new-side) coordinates in O(log H) time via binary search over sorted
// non-overlapping EditBlocks.
type LineMap struct {
	blocks []EditBlock
}

// NewLineMap builds a LineMap from the monotonic hunks of one UnifiedFileDiff.
func NewLineMap(hunks []analysis.UnifiedHunk) *LineMap {
	var blocks []EditBlock
	for _, h := range hunks {
		if len(h.Lines) == 0 {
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
			minOld, oldCount := 0, 0
			minNew, newCount := 0, 0
			for idx < len(h.Lines) && h.Lines[idx].Kind != ' ' {
				l := h.Lines[idx]
				switch l.Kind {
				case '-':
					if minOld == 0 {
						minOld = l.OldLine
					}
					oldCount++
				case '+':
					if minNew == 0 {
						minNew = l.NewLine
					}
					newCount++
				}
				idx++
			}
			b := EditBlock{OldCount: oldCount, NewCount: newCount}
			if oldCount > 0 {
				b.OldStart = minOld
				prevOld = minOld + oldCount - 1
			} else {
				b.OldStart = prevOld
			}
			if newCount > 0 {
				b.NewStart = minNew
				prevNew = minNew + newCount - 1
			} else {
				b.NewStart = prevNew
			}
			blocks = append(blocks, b)
		}
	}
	if len(blocks) == 0 {
		return nil
	}
	sort.Slice(blocks, func(i, j int) bool {
		if blocks[i].OldStart != blocks[j].OldStart {
			return blocks[i].OldStart < blocks[j].OldStart
		}
		return blocks[i].OldCount > blocks[j].OldCount
	})
	cum := 0
	for i := range blocks {
		blocks[i].CumDeltaBefore = cum
		cum += blocks[i].NewCount - blocks[i].OldCount
	}
	return &LineMap{blocks: blocks}
}

// MapSpan maps a pre-patch inclusive line span [oldStart, oldEnd] onto the
// corresponding post-patch span [newStart, newEnd]. Returns ok == false when
// every line in [oldStart, oldEnd] was deleted with no replacement.
func (lm *LineMap) MapSpan(oldStart, oldEnd int) (newStart, newEnd int, ok bool) {
	if oldStart <= 0 {
		return 0, 0, false
	}
	if oldEnd < oldStart {
		oldEnd = oldStart
	}
	if lm == nil || len(lm.blocks) == 0 {
		return oldStart, oldEnd, true
	}

	// firstIdx: first block not strictly before oldStart.
	firstIdx := sort.Search(len(lm.blocks), func(i int) bool {
		return lm.blocks[i].oldEnd() >= oldStart
	})
	var deltaBefore int
	if firstIdx < len(lm.blocks) {
		deltaBefore = lm.blocks[firstIdx].CumDeltaBefore
	} else {
		last := lm.blocks[len(lm.blocks)-1]
		deltaBefore = last.CumDeltaBefore + (last.NewCount - last.OldCount)
		return oldStart + deltaBefore, oldEnd + deltaBefore, true
	}

	// afterIdx: first block strictly after oldEnd.
	afterIdx := firstIdx + sort.Search(len(lm.blocks)-firstIdx, func(i int) bool {
		b := lm.blocks[firstIdx+i]
		if b.OldCount == 0 {
			return b.OldStart >= oldEnd
		}
		return b.OldStart > oldEnd
	})
	if firstIdx == afterIdx {
		return oldStart + deltaBefore, oldEnd + deltaBefore, true
	}

	haveNew := false
	newMin, newMax := 0, 0
	include := func(lo, hi int) {
		if lo <= 0 || hi < lo {
			return
		}
		if !haveNew {
			newMin, newMax = lo, hi
			haveNew = true
			return
		}
		if lo < newMin {
			newMin = lo
		}
		if hi > newMax {
			newMax = hi
		}
	}

	// 1. First surviving original line in [oldStart, oldEnd].
	cand := oldStart
	idx := firstIdx
	for cand <= oldEnd && idx < afterIdx {
		b := lm.blocks[idx]
		if b.OldCount == 0 {
			if b.OldStart < cand {
				idx++
				continue
			}
			break
		}
		if b.OldStart > cand {
			break
		}
		if b.oldEnd() >= cand {
			cand = b.oldEnd() + 1
		}
		idx++
	}
	if cand <= oldEnd {
		var delta int
		if idx < len(lm.blocks) {
			delta = lm.blocks[idx].CumDeltaBefore
		} else {
			last := lm.blocks[len(lm.blocks)-1]
			delta = last.CumDeltaBefore + (last.NewCount - last.OldCount)
		}
		line := cand + delta
		include(line, line)
	}

	// 2. Last surviving original line in [oldStart, oldEnd].
	cand = oldEnd
	idx = afterIdx - 1
	for cand >= oldStart && idx >= firstIdx {
		b := lm.blocks[idx]
		if b.OldCount == 0 {
			if b.OldStart >= cand {
				idx--
				continue
			}
			break
		}
		if b.oldEnd() < cand {
			break
		}
		if b.OldStart <= cand {
			cand = b.OldStart - 1
		}
		idx--
	}
	if cand >= oldStart {
		var delta int
		if idx+1 < len(lm.blocks) {
			delta = lm.blocks[idx+1].CumDeltaBefore
		} else {
			last := lm.blocks[len(lm.blocks)-1]
			delta = last.CumDeltaBefore + (last.NewCount - last.OldCount)
		}
		line := cand + delta
		include(line, line)
	}

	// 3. Replacement / inserted lines across touching blocks.
	for i := firstIdx; i < afterIdx; i++ {
		b := lm.blocks[i]
		if b.NewCount > 0 {
			include(b.NewStart, b.NewStart+b.NewCount-1)
		}
	}

	if !haveNew {
		return 0, 0, false
	}
	return newMin, newMax, true
}

// OldToNewSortLine maps a pre-patch line number onto the post-patch axis so
// removed '-' lines interleave cleanly with '+' and context lines in
// renderSpanHunk.
func (lm *LineMap) OldToNewSortLine(oldLine int) int {
	if lm == nil || len(lm.blocks) == 0 || oldLine <= 0 {
		return oldLine
	}
	idx := sort.Search(len(lm.blocks), func(i int) bool {
		return lm.blocks[i].oldEnd() >= oldLine
	})
	if idx == len(lm.blocks) {
		last := lm.blocks[len(lm.blocks)-1]
		return oldLine + last.CumDeltaBefore + (last.NewCount - last.OldCount)
	}
	b := lm.blocks[idx]
	if b.OldCount > 0 && oldLine >= b.OldStart {
		return b.NewStart
	}
	return oldLine + b.CumDeltaBefore
}

// Anchor is a resolved (file,line) location for a free-text snippet, plus the
// confidence of the match and the resolver tier (Method) that produced it. A
// Method of AnchorUnresolved carries Line == 0 so callers drop the finding.
type Anchor struct {
	File       string  `json:"file"`
	Line       int     `json:"line"`
	Confidence float64 `json:"confidence"`
	Method     string  `json:"method"`
	Side       string  `json:"side,omitempty"`
}

// BuildChangeView builds the diff view for a scope via a single `git diff -U3`
// spawn parsed once by analysis.ParseUnifiedDiff.
func BuildChangeView(_ graph.Reader, repoRoot, repoPrefix, scope, baseRef string) (*ChangeView, error) {
	if err := gitcmd.ValidateRef(baseRef); err != nil {
		return nil, err
	}
	ctx, cancel := context.WithTimeout(gitcmd.WithClass(context.Background(), gitcmd.Interactive), 30*time.Second)
	defer cancel()
	out, err := gitcmd.Run(ctx, repoRoot, analysis.GitDiffArgs(scope, baseRef, 3)...)
	if err != nil {
		return nil, fmt.Errorf("git diff failed: %w", err)
	}
	return ChangeViewFromParsed(repoRoot, repoPrefix, analysis.ParseUnifiedDiff(string(out))), nil
}

// ChangeViewFromParsed builds a ChangeView from already-parsed unified diff
// entries without re-parsing diff text or spawning git. Deleted files populate
// OldLines so symbolHunk and old-side snippet anchoring work on deletions.
func ChangeViewFromParsed(repoRoot, repoPrefix string, files []analysis.UnifiedFileDiff) *ChangeView {
	view := &ChangeView{
		RepoRoot:   repoRoot,
		RepoPrefix: repoPrefix,
		ByFile:     map[string]*FileChange{},
	}
	for _, f := range files {
		if f.Kind == analysis.FileDeleted {
			p := cleanPath(f.OldPath)
			if p == "" || p == "." {
				continue
			}
			fc := view.fileChange(p)
			for _, h := range f.Hunks {
				for _, l := range h.Lines {
					if l.Kind == '-' && l.OldLine > 0 {
						fc.OldLines = append(fc.OldLines, DiffLine{NewLine: l.OldLine, Text: l.Text, Added: false})
					}
				}
			}
			continue
		}
		p := cleanPath(f.NewPath)
		if p == "" || p == "." {
			continue
		}
		fc := view.fileChange(p)
		for _, h := range f.Hunks {
			for _, l := range h.Lines {
				switch l.Kind {
				case '+':
					if l.NewLine > 0 {
						fc.Lines = append(fc.Lines, DiffLine{NewLine: l.NewLine, Text: l.Text, Added: true})
					}
				case ' ':
					if l.NewLine > 0 {
						fc.Lines = append(fc.Lines, DiffLine{NewLine: l.NewLine, Text: l.Text, Added: false})
					}
				case '-':
					if l.OldLine > 0 {
						fc.OldLines = append(fc.OldLines, DiffLine{NewLine: l.OldLine, Text: l.Text, Added: false})
					}
				}
			}
		}
	}
	return view
}

// ChangeViewFromDiff builds a ChangeView from raw unified-diff text — the
// pasted-diff (off-disk) path and the deterministic test seam.
func ChangeViewFromDiff(repoRoot, diffText string) *ChangeView {
	return ChangeViewFromParsed(repoRoot, "", analysis.ParseUnifiedDiff(diffText))
}

func (v *ChangeView) fileChange(file string) *FileChange {
	file = cleanPath(file)
	fc := v.ByFile[file]
	if fc == nil {
		fc = &FileChange{Path: file}
		v.ByFile[file] = fc
	}
	return fc
}

// LocateSnippet resolves a free-text snippet to an exact (file,line) using the
// deterministic tiers, stopping at the first that matches:
//
//  1. new-side hunk lines (reuses analysis.LineGrounder scoring)
//  2. removed old-side lines
//  3. the full post-change file on disk
//
// A miss returns Anchor{Method: AnchorUnresolved, Line: 0}. LocateSnippetWithLLM
// wraps this with the optional tier-4 LLM re-location fallback.
func LocateSnippet(view *ChangeView, file, snippet string) Anchor {
	if view == nil {
		return unresolved(file)
	}
	file = cleanPath(file)
	fc := view.ByFile[file]
	if fc == nil {
		return unresolved(file)
	}

	// Tier 1: new-side hunk lines, scored by the landed grounder.
	if hit, ok := scoreNewSide(fc, file, snippet); ok {
		return Anchor{File: file, Line: hit.line, Confidence: hit.conf, Method: AnchorExactHunk, Side: sideRight}
	}

	// Tier 2: removed old-side lines.
	if line, conf, ok := matchDiffLines(fc.OldLines, snippet); ok {
		return Anchor{File: file, Line: line, Confidence: conf, Method: AnchorOldSide, Side: sideLeft}
	}

	// Tier 3: the full post-change file on disk.
	if body, ok := view.readFile(file); ok {
		if line, conf, ok := matchFullFile(string(body), snippet); ok {
			return Anchor{File: file, Line: line, Confidence: conf, Method: AnchorFullFile, Side: sideRight}
		}
	}

	return unresolved(file)
}

// LocateSnippetWithLLM runs the deterministic LocateSnippet tiers and, on a
// miss, falls back to the optional LLM re-location seam (tier 4). A nil gen
// (disabled seam) simply yields the unresolved anchor — never an error.
func LocateSnippetWithLLM(ctx context.Context, gen LLMGen, view *ChangeView, file, snippet string) Anchor {
	a := LocateSnippet(view, file, snippet)
	if a.Method != AnchorUnresolved {
		return a
	}
	return ReLocateWithLLM(ctx, gen, view, file, snippet)
}

// ReLocateWithLLM is the tier-4 fallback: it asks the LLM to map a snippet to a
// new-side line number among the file's candidate lines. The seam is optional —
// a nil gen, an empty file, an LLM error, or an out-of-range answer all yield an
// unresolved anchor rather than an error.
func ReLocateWithLLM(ctx context.Context, gen LLMGen, view *ChangeView, file, snippet string) Anchor {
	if gen == nil || view == nil {
		return unresolved(file)
	}
	file = cleanPath(file)
	fc := view.ByFile[file]
	if fc == nil || len(fc.Lines) == 0 {
		return unresolved(file)
	}

	prompt := relocatePrompt(file, snippet, fc.Lines)
	out, err := gen(ctx, prompt, 16)
	if err != nil {
		return unresolved(file)
	}
	n, ok := parseLineAnswer(out)
	if !ok {
		return unresolved(file)
	}
	// Validate the answer against the candidate new-side lines.
	for _, dl := range fc.Lines {
		if dl.NewLine == n {
			return Anchor{File: file, Line: n, Confidence: 0.4, Method: AnchorLLM, Side: sideRight}
		}
	}
	return unresolved(file)
}

// LLMGen is the optional LLM re-location seam: a closure over Service.Generate
// (or any (ctx,prompt,maxTokens)->string). Keeping it a func leaves
// internal/review free of an llm/svc import and lets tests stub it. A nil seam
// means the LLM tier is disabled and yields AnchorUnresolved rather than erroring.
type LLMGen func(ctx context.Context, prompt string, maxTokens int) (string, error)

func unresolved(file string) Anchor {
	return Anchor{File: cleanPath(file), Line: 0, Confidence: 0, Method: AnchorUnresolved}
}

// Located reports whether the anchor resolved to a real line.
func (a Anchor) Located() bool { return a.Method != AnchorUnresolved && a.Line > 0 }

// Apply writes the resolved location onto a Finding: File, single-line
// Line/StartLine/EndLine, Side, and the tier in Anchor. The Confidence is set
// only when the anchor improves on a finding's existing confidence so an
// upstream rule confidence is not clobbered by a weaker anchor score.
func (a Anchor) Apply(f *Finding) {
	if f == nil {
		return
	}
	f.File = a.File
	f.Anchor = a.Method
	if !a.Located() {
		return
	}
	f.Line = a.Line
	f.StartLine = a.Line
	f.EndLine = a.Line
	f.Side = a.Side
	if f.Confidence == 0 {
		f.Confidence = a.Confidence
	}
}

// LocateFinding resolves a finding's snippet (from its Message/Body via the
// caller) onto an exact location and writes it back. It is the convenience entry
// the review flow uses: deterministic tiers plus the optional LLM fallback.
func LocateFinding(ctx context.Context, gen LLMGen, view *ChangeView, f *Finding, snippet string) Anchor {
	if f == nil {
		return unresolved("")
	}
	a := LocateSnippetWithLLM(ctx, gen, view, f.File, snippet)
	a.Apply(f)
	return a
}

// --- tier-1 grounder reuse ---

type lineHit struct {
	line int
	conf float64
}

// scoreNewSide resolves a snippet against the file's new-side lines using the
// landed analysis.LineGrounder scoring (exact / whitespace-normalised /
// token-overlap). ok is false when the file has no new-side lines or nothing
// matches. An empty snippet anchors to the first added line (grounder default).
func scoreNewSide(fc *FileChange, file, snippet string) (lineHit, bool) {
	if fc == nil || len(fc.Lines) == 0 {
		return lineHit{}, false
	}
	hunkLines := make([]analysis.HunkLine, 0, len(fc.Lines))
	for _, dl := range fc.Lines {
		side := " "
		if dl.Added {
			side = "+"
		}
		hunkLines = append(hunkLines, analysis.HunkLine{NewLine: dl.NewLine, Side: side, Text: dl.Text})
	}
	// nil graph: GroundFinding with an empty symbol id scans every file line and
	// never needs a symbol-span lookup.
	grounder := analysis.NewLineGrounder(nil, map[string][]analysis.HunkLine{file: hunkLines})
	hit, ok := grounder.GroundFinding(file, "", snippet)
	if !ok {
		return lineHit{}, false
	}
	return lineHit{line: hit.Line, conf: hit.Confidence}, true
}

// --- old-side / full-file deterministic matching ---

// matchDiffLines does exact then whitespace-normalised substring matching over a
// set of diff lines, returning the matched line number and a confidence.
func matchDiffLines(lines []DiffLine, snippet string) (int, float64, bool) {
	snip := strings.TrimSpace(snippet)
	if snip == "" || len(lines) == 0 {
		return 0, 0, false
	}
	for _, dl := range lines {
		if strings.Contains(dl.Text, snip) {
			return dl.NewLine, 1.0, true
		}
	}
	normSnip := normalizeWS(snip)
	if normSnip != "" {
		for _, dl := range lines {
			if strings.Contains(normalizeWS(dl.Text), normSnip) {
				return dl.NewLine, 0.7, true
			}
		}
	}
	return 0, 0, false
}

// matchFullFile does exact then whitespace-normalised substring matching over
// the post-change file, returning a 1-based line number.
func matchFullFile(body, snippet string) (int, float64, bool) {
	snip := strings.TrimSpace(snippet)
	if snip == "" {
		return 0, 0, false
	}
	fileLines := strings.Split(body, "\n")
	for i, l := range fileLines {
		if strings.Contains(l, snip) {
			return i + 1, 1.0, true
		}
	}
	normSnip := normalizeWS(snip)
	if normSnip != "" {
		for i, l := range fileLines {
			if strings.Contains(normalizeWS(l), normSnip) {
				return i + 1, 0.7, true
			}
		}
	}
	return 0, 0, false
}

func normalizeWS(s string) string { return strings.Join(strings.Fields(s), " ") }

// --- LLM prompt + answer parsing ---

func relocatePrompt(file, snippet string, lines []DiffLine) string {
	var b strings.Builder
	fmt.Fprintf(&b, "Map the snippet to the single best matching line number in %s.\n", file)
	fmt.Fprintf(&b, "Snippet:\n%s\n\nCandidate lines (number: text):\n", snippet)
	for _, dl := range lines {
		fmt.Fprintf(&b, "%d: %s\n", dl.NewLine, dl.Text)
	}
	b.WriteString("\nRespond with only the integer line number.")
	return b.String()
}

// parseLineAnswer extracts the first integer from a model reply.
func parseLineAnswer(out string) (int, bool) {
	out = strings.TrimSpace(out)
	if out == "" {
		return 0, false
	}
	var digits strings.Builder
	started := false
	for _, r := range out {
		if r >= '0' && r <= '9' {
			digits.WriteRune(r)
			started = true
			continue
		}
		if started {
			break
		}
	}
	if digits.Len() == 0 {
		return 0, false
	}
	n, err := strconv.Atoi(digits.String())
	if err != nil || n <= 0 {
		return 0, false
	}
	return n, true
}

// cleanPath normalises a path the same way the diff parser keys files, so a
// caller-supplied path joins the ChangeView map.
//
// Review paths are a '/'-separated contract end to end: they come out of a
// git diff header, they key the ChangeView, and they are rendered verbatim
// into finding rows, the verification command and forge comment APIs. The
// clean is therefore path.Clean over the slash spelling — filepath.Clean
// would rewrite "internal/svc/handler.go" to "internal\svc\handler.go" on
// Windows and both split the map keys and leak backslashes into the report.
// filepath.ToSlash is the identity on POSIX, where a backslash is an
// ordinary filename byte.
func cleanPath(p string) string {
	p = strings.TrimPrefix(p, "./")
	return path.Clean(filepath.ToSlash(p))
}

// readFile returns the post-change file content from in-memory Sources first,
// then via the confined ReadFile callback exclusively when set (never falling
// back to raw os.ReadFile), and only falls back to RepoRoot for direct callers
// with ReadFile == nil.
func (v *ChangeView) readFile(file string) ([]byte, bool) {
	file = cleanPath(file)
	if v.Sources != nil {
		if b, ok := v.Sources[file]; ok {
			return b, true
		}
	}
	if v.ReadFile != nil {
		return v.ReadFile(file)
	}
	if v.RepoRoot == "" {
		return nil, false
	}
	abs := filepath.Join(v.RepoRoot, filepath.FromSlash(file))
	if pathguard.RealPathEscapes(abs, v.RepoRoot) {
		return nil, false
	}
	b, err := os.ReadFile(abs)
	if err != nil {
		return nil, false
	}
	return b, true
}
