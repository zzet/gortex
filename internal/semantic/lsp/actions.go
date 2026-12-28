package lsp

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"sort"
	"strings"
	"time"

	"github.com/zzet/gortex/internal/platform"
)

// wholeFileEnd returns the (line, character) position of the end of
// the file at absPath, suitable for a full-file LSP Range. Position
// is 0-based and exclusive — line N where the file has N+1 lines, or
// line N character C when the last line has C characters before EOL.
//
// gopls (and other strict servers) reject `Position{Line: 1<<30}` as
// "line number out of range"; this helper returns a real bound so the
// fix-all loop survives strict validators. On stat / read errors we
// fall back to a bounded-but-still-large sentinel — better to ask for
// "the first ~1M lines" than to fail the whole pass on a transient
// read error.
func wholeFileEnd(absPath string) (line, character int) {
	data, err := os.ReadFile(absPath)
	if err != nil {
		return 1_000_000, 0
	}
	if len(data) == 0 {
		return 0, 0
	}
	// Trailing newline → last "line" is empty. LSP positions are
	// 0-based and an "End" pointing at the start of an empty line N
	// is the canonical way to span everything before it.
	lineCount := bytes.Count(data, []byte{'\n'})
	lastNL := bytes.LastIndexByte(data, '\n')
	tail := data[lastNL+1:]
	if len(tail) == 0 {
		return lineCount, 0
	}
	return lineCount, len(tail)
}

// FixAllOptions controls FixAllInFile behaviour.
type FixAllOptions struct {
	// AbsPath is the absolute path to the file under repair.
	AbsPath string
	// Kinds restricts which CodeAction kinds are eligible. Empty
	// defaults to {quickfix, source.organizeImports}.
	Kinds []string
	// MaxIterations bounds how many round-trips the loop performs;
	// each iteration applies at most one batch of actions that don't
	// overlap and re-collects diagnostics. Zero defaults to 5.
	MaxIterations int
	// MaxActionsPerIter caps the number of actions applied per
	// iteration. Zero defaults to 50.
	MaxActionsPerIter int
	// DiagnosticTimeout is how long to wait for the server to publish
	// updated diagnostics after each apply. Zero defaults to 5s.
	DiagnosticTimeout time.Duration
	// PathGuard, when set, vets every file a workspace edit would write; an
	// edit naming any refused file is not applied and the run stops with
	// that error.
	PathGuard func(absPath string) error
	// Context, when set, ends each diagnostics wait early once it is
	// done, so a cancelled caller stops waiting on the server.
	Context context.Context
}

// FixAllResult summarises a fix-all run.
type FixAllResult struct {
	// Iterations is the number of apply/re-diagnose cycles run.
	Iterations int
	// AppliedActions is the total number of actions written to disk. An
	// iteration that stopped after writing some of its files adds none.
	AppliedActions int
	// FilesTouched lists the absolute paths whose contents changed.
	FilesTouched []string
	// FinalDiagnostics is the diagnostics list after the last apply.
	FinalDiagnostics []Diagnostic
}

// FixAllInFile loops codeAction → apply → re-collect-diagnostics until
// no further changes are produced or the iteration cap is reached.
// Modelled on agent-lsp's `/lsp-fix-all` workflow.
//
// The actions of one answer all give positions in the same text, so an
// iteration collects their edits and writes them together. An action that
// overlaps one already collected is left out; the next iteration asks the
// server about it again. If a save is detected in the initial
// check, the batch is skipped. A later save may stop a batch after earlier
// files were written. The next iteration retries from disk. A save detected
// on the last iteration is reported as an error.
//
// The edits also have to be for the text this iteration asked about. If the
// server was sent another text of one of the files before the answers were in
// (preview_edit and simulate_chain do that without touching disk), the batch is
// skipped. An action whose edits name another version of a file is left out.
//
// An error can come after files were changed, by an earlier iteration or
// earlier in the same one. The result returned with it lists them.
//
// The provider must have been initialised (EnsureClient + the file
// opened — FixAllInFile will open the file itself if necessary).
//
// FixAllInFile is conservative: when a CodeAction has no Edit and
// only a Command (legacy) form, the command is *not* executed by
// default — most servers route those through workspace/applyEdit
// which Gortex doesn't follow up on by default. Enable explicit
// command execution by setting FixAllOptions.Kinds to include
// "source.fixAll" or by calling ExecuteCommand directly.
func (p *Provider) FixAllInFile(opts FixAllOptions) (*FixAllResult, error) {
	if p.Client() == nil {
		return nil, errors.New("LSP client not initialized")
	}
	if opts.AbsPath == "" {
		return nil, errors.New("AbsPath is required")
	}
	if opts.MaxIterations <= 0 {
		opts.MaxIterations = 5
	}
	if opts.MaxActionsPerIter <= 0 {
		opts.MaxActionsPerIter = 50
	}
	if opts.Context == nil {
		opts.Context = context.Background()
	}
	if opts.DiagnosticTimeout <= 0 {
		opts.DiagnosticTimeout = 5 * time.Second
	}
	kinds := opts.Kinds
	if len(kinds) == 0 {
		kinds = []string{
			CodeActionKindQuickFix,
			CodeActionKindSourceOrganizeImports,
		}
	}

	// Open if needed.
	repoRoot := p.trustRoot(opts.AbsPath)
	if err := p.openDocument(repoRoot, relForOpen(repoRoot, opts.AbsPath)); err != nil && !errors.Is(err, os.ErrNotExist) {
		// Already-open is a no-op; only abort on non-trivial errors.
		return nil, fmt.Errorf("open document: %w", err)
	}

	result := &FixAllResult{}
	touched := make(map[string]bool)
	defer func() { // also when an error ends the run
		result.FilesTouched = slices.Sorted(maps.Keys(touched))
		if d, ok := p.LastDiagnostics(opts.AbsPath); ok {
			result.FinalDiagnostics = d
		}
	}()
	var changed error // set when the last iteration's edits were for another text

	for iter := 0; iter < opts.MaxIterations; iter++ {
		result.Iterations = iter + 1
		if p.sendSaved(opts.AbsPath) {
			_ = p.WaitForDiagnostics(opts.Context, opts.AbsPath, opts.DiagnosticTimeout)
		}
		batch := workspaceEditBatch{versions: p.sentVersions(), sent: p.sentText, texts: map[string][]byte{}}
		batch.text(opts.AbsPath) // before the request, as the answer is for this text
		// Snapshot diagnostics for this iteration.
		diags, _ := p.LastDiagnostics(opts.AbsPath)

		// Build the request — full-file range, restricted to the
		// caller's allowed kinds. We can't pass an unbounded sentinel
		// (1 << 30 etc.) because gopls and a few other servers
		// validate End.Line against the file's real line count and
		// reject with `line number N out of range 0-M`. Read the
		// file's actual line count once per iteration so re-edits
		// during fix-all stay in sync.
		endLine, endChar := wholeFileEnd(opts.AbsPath)
		req := CodeActionsRequest{
			AbsPath:     opts.AbsPath,
			Range:       Range{Start: Position{Line: 0, Character: 0}, End: Position{Line: endLine, Character: endChar}},
			Diagnostics: diags,
			Only:        kinds,
		}
		actions, err := p.GetCodeActions(req)
		if err != nil {
			return result, fmt.Errorf("get code actions: %w", err)
		}
		// Sort: preferred → by kind → by title — keeps results
		// deterministic across servers.
		sortActions(actions)

		applied := 0
		for _, a := range actions {
			if applied >= opts.MaxActionsPerIter {
				break
			}
			if a.Disabled != nil {
				continue
			}
			edit := a.Edit
			if edit == nil && a.Data != nil {
				resolved, err := p.ResolveCodeAction(a)
				if err == nil {
					edit = resolved.Edit
				}
			}
			if edit == nil {
				// Legacy Command-form. Skip unless it's a source.* kind
				// where the server commits the changes itself.
				if a.IsCommand() && (a.Kind == CodeActionKindSourceOrganizeImports || a.Kind == CodeActionKindSourceFixAll) {
					_, _ = p.ExecuteCommand(Command{Command: a.Command, Arguments: a.Arguments, Title: a.Title})
					applied++
				}
				continue
			}
			if err := guardWorkspaceEdit(*edit, opts.PathGuard); err != nil {
				return result, err
			}
			if batch.add(*edit) {
				applied++
			}
		}
		var files []string
		err = p.sameVersions(&batch)
		if err == nil {
			files, err = writeWorkspaceEdit(batch.workspaceEdit(), batch.texts, opts.PathGuard)
		}
		for _, f := range files {
			touched[f] = true
			_ = p.changeDocument(f, mustReadFile(f))
		}
		changed = nil
		if errors.Is(err, errTextChanged) || errors.Is(err, errOtherVersion) {
			changed = err
			for path := range batch.texts {
				p.sendSaved(path)
			}
		} else if err != nil {
			return result, fmt.Errorf("apply workspace edit: %w", err)
		} else if applied == 0 && batch.refused != nil {
			// Ask again instead of calling the file clean. Nothing was sent, so
			// there are no new diagnostics to wait for.
			changed = batch.refused
			continue
		} else if applied == 0 {
			// No work this iteration — converge.
			break
		} else {
			result.AppliedActions += applied
		}
		// Wait for the server to refresh diagnostics so the next
		// iteration sees the new state. Best-effort; if no waiter
		// fires we move on with the cached snapshot.
		_ = p.WaitForDiagnostics(opts.Context, opts.AbsPath, opts.DiagnosticTimeout)
	}
	return result, changed
}

// sentText returns the text of a file the server was sent last, if any. That is
// the text its answers are for.
func (p *Provider) sentText(absPath string) ([]byte, bool) {
	p.docMu.RLock()
	defer p.docMu.RUnlock()
	text, ok := p.sourceCache[absPath]
	return text, ok
}

// sentVersions returns the version of every open document as the server was
// sent it last.
func (p *Provider) sentVersions() map[string]int {
	p.docMu.RLock()
	defer p.docMu.RUnlock()
	return maps.Clone(p.docVersions)
}

// sameVersions returns an error if the server was sent another text of a file
// in the batch since batch.versions was taken, even one that was taken back
// since. A file opened in between (version 1) was sent as it is on disk.
func (p *Provider) sameVersions(batch *workspaceEditBatch) error {
	now := p.sentVersions()
	for _, path := range slices.Sorted(maps.Keys(batch.texts)) {
		if before, open := batch.versions[path]; now[path] != before && (open || now[path] > 1) {
			return fmt.Errorf("%s: %w", path, errOtherVersion)
		}
	}
	return nil
}

// sendSaved sends the server the text of a file it knows if the file holds
// something else by now, and reports whether it did.
func (p *Provider) sendSaved(absPath string) bool {
	sent, ok := p.sentText(absPath)
	text, err := os.ReadFile(absPath)
	return ok && err == nil && !bytes.Equal(sent, text) && p.changeDocument(absPath, string(text)) == nil
}

// workspaceEditBatch collects the edits of several code actions that were
// computed for the same text, so they can be written in one step.
type workspaceEditBatch struct {
	versions map[string]int                      // Provider.sentVersions before the request
	sent     func(absPath string) ([]byte, bool) // see Provider.sentText
	files    map[string]TextDocumentEdit         // absPath → the edits taken so far
	texts    map[string][]byte                   // absPath → the text the edits refer to
	refused  error                               // set when an action named another version of a file
}

// add takes all edits of one action into the batch. It takes none and returns
// false when the action changes no text, alone or together with the batch, when
// one of its edits overlaps an edit already in the batch, or when the edits of
// one file name different document versions, because their positions then refer
// to different texts. The same goes for an edit that names another version than
// the server had been sent when it was asked.
func (b *workspaceEditBatch) add(edit WorkspaceEdit) bool {
	docs := edit.DocumentChanges
	if len(docs) == 0 {
		for uri, edits := range edit.Changes {
			docs = append(docs, TextDocumentEdit{
				TextDocument: VersionedTextDocumentIdentifier{URI: uri},
				Edits:        edits,
			})
		}
	}
	own := map[string]TextDocumentEdit{}
	for _, doc := range docs {
		path := uriToAbsPath(doc.TextDocument.URI)
		if path == "" {
			continue
		}
		doc.Edits = b.realEdits(path, doc.Edits)
		if len(doc.Edits) == 0 {
			continue
		}
		if _, ok := commonVersion(b.versions[path], doc.TextDocument.Version); !ok {
			b.refused = fmt.Errorf("%s: %w", path, errOtherVersion)
			return false
		}
		joined, ok := joinEdits(own[path], doc)
		if !ok {
			return false
		}
		own[path] = joined
	}
	if !b.changesText(own) {
		return false
	}
	all := maps.Clone(b.files)
	if all == nil {
		all = map[string]TextDocumentEdit{}
	}
	for path, doc := range own {
		for _, taken := range all[path].Edits {
			for _, e := range doc.Edits {
				if rangesConflict(taken.Range, e.Range) {
					return false
				}
			}
		}
		joined, ok := joinEdits(all[path], doc)
		if !ok {
			return false
		}
		all[path] = joined
	}
	if !b.changesText(all) {
		return false
	}
	b.files = all
	return true
}

// workspaceEdit returns everything taken into the batch.
func (b *workspaceEditBatch) workspaceEdit() WorkspaceEdit {
	var edit WorkspaceEdit
	for _, path := range slices.Sorted(maps.Keys(b.files)) {
		edit.DocumentChanges = append(edit.DocumentChanges, b.files[path])
	}
	return edit
}

// text returns the text the edits of a file refer to: what the server was sent
// or, for a file it reads itself, what the file held when the batch first
// needed it. It returns false if that can't be read; writing then reports why.
func (b *workspaceEditBatch) text(path string) ([]byte, bool) {
	if text, ok := b.texts[path]; ok {
		return text, true
	}
	text, ok := b.sent(path)
	if !ok {
		var err error
		if text, err = os.ReadFile(path); err != nil {
			return nil, false
		}
	}
	b.texts[path] = text
	return text, true
}

// realEdits leaves out the edits that put back the text they replace. They
// would otherwise keep other actions away from their place in every iteration.
func (b *workspaceEditBatch) realEdits(path string, edits []TextEdit) []TextEdit {
	text, ok := b.text(path)
	if !ok {
		return edits
	}
	var out []TextEdit
	for _, e := range edits {
		start, _ := lspPositionToOffset(text, e.Range.Start)
		end, _ := lspPositionToOffset(text, e.Range.End)
		if start > end || string(text[start:end]) != e.NewText {
			out = append(out, e)
		}
	}
	return out
}

// changesText reports whether the edits together change any file.
func (b *workspaceEditBatch) changesText(files map[string]TextDocumentEdit) bool {
	for path, doc := range files {
		text, ok := b.text(path)
		if !ok {
			return true
		}
		after, err := applyEditsToContent(text, doc.Edits)
		if err != nil || !bytes.Equal(after, text) {
			return true
		}
	}
	return false
}

// joinEdits puts the edits of b after those of a, or returns false when the
// two name different versions of the document. The zero value joins with any.
func joinEdits(a, b TextDocumentEdit) (TextDocumentEdit, bool) {
	version, ok := commonVersion(a.TextDocument.Version, b.TextDocument.Version)
	b.TextDocument.Version = version
	b.Edits = slices.Concat(a.Edits, b.Edits)
	return b, ok
}

// commonVersion returns the document version two edits both refer to, or false
// when they name different ones. 0 counts as none, like null: the documents
// opened here start at 1.
func commonVersion(a, b int) (int, bool) {
	if a == 0 {
		return b, true
	}
	return a, b == 0 || a == b
}

// rangesConflict reports whether two edits of one text can't both be applied:
// their ranges overlap, or they start at the same position, where the result
// would depend on their order.
func rangesConflict(a, b Range) bool {
	if a.Start == b.Start {
		return true
	}
	return positionBefore(a.Start, b.End) && positionBefore(b.Start, a.End)
}

func positionBefore(a, b Position) bool {
	if a.Line != b.Line {
		return a.Line < b.Line
	}
	return a.Character < b.Character
}

// ApplyCodeAction is the single-action analogue of FixAllInFile.
// Resolves the action if its Edit is nil, then applies the resulting
// WorkspaceEdit. Returns the list of touched files.
func (p *Provider) ApplyCodeAction(action CodeActionOrCommand) ([]string, error) {
	return p.ApplyCodeActionGuarded(action, nil)
}

// ApplyCodeActionGuarded is ApplyCodeAction with a check on every file the
// action's workspace edit would write: if guard refuses any of them, nothing
// is written.
func (p *Provider) ApplyCodeActionGuarded(action CodeActionOrCommand, guard func(absPath string) error) ([]string, error) {
	edit := action.Edit
	if edit == nil && (action.Data != nil || action.Title != "") {
		// Try to resolve.
		resolved, err := p.ResolveCodeAction(action)
		if err == nil && resolved.Edit != nil {
			edit = resolved.Edit
		}
	}
	if edit == nil && action.IsCommand() {
		_, err := p.ExecuteCommand(Command{Command: action.Command, Arguments: action.Arguments, Title: action.Title})
		return nil, err
	}
	if edit == nil {
		return nil, errors.New("code action has no applicable edit or command")
	}
	if err := guardWorkspaceEdit(*edit, guard); err != nil {
		return nil, err
	}
	files, err := writeWorkspaceEdit(*edit, nil, guard)
	if err != nil {
		return nil, err
	}
	for _, f := range files {
		_ = p.changeDocument(f, mustReadFile(f))
	}
	return files, nil
}

// WorkspaceEditPaths returns the absolute path of every file a WorkspaceEdit
// would write, in the order WriteWorkspaceEdit visits them.
func WorkspaceEditPaths(edit WorkspaceEdit) []string {
	var out []string
	if len(edit.DocumentChanges) > 0 {
		for _, dc := range edit.DocumentChanges {
			if path := uriToAbsPath(dc.TextDocument.URI); path != "" {
				out = append(out, path)
			}
		}
		return out
	}
	for uri := range edit.Changes {
		if path := uriToAbsPath(uri); path != "" {
			out = append(out, path)
		}
	}
	return out
}

// guardWorkspaceEdit runs guard over every file edit would write and returns
// the first refusal, before any of them is written.
func guardWorkspaceEdit(edit WorkspaceEdit, guard func(absPath string) error) error {
	if guard == nil {
		return nil
	}
	for _, path := range WorkspaceEditPaths(edit) {
		if err := guard(path); err != nil {
			return fmt.Errorf("workspace edit refused: %w", err)
		}
	}
	return nil
}

// WriteWorkspaceEdit applies a WorkspaceEdit to disk. Both the legacy
// `changes` field and the modern `documentChanges` field are
// supported. Returns the absolute paths of files whose contents
// changed.
//
// Edits within a single file are applied in reverse position order so
// earlier edits don't shift the offsets of later ones.
func WriteWorkspaceEdit(edit WorkspaceEdit) ([]string, error) {
	return writeWorkspaceEdit(edit, nil, nil)
}

// errTextChanged says that a file no longer holds the text the edits were
// computed for. Files written before that was noticed stay changed.
var errTextChanged = errors.New("the file changed while edits were being collected, so the rest of them were not written")

// errOtherVersion says that the server computed edits for another text of a file
// than the one it was asked about.
var errOtherVersion = errors.New("the edits are for another version of the file, so they were not written")

// writeWorkspaceEdit is WriteWorkspaceEdit with guard, when non-nil, run
// again on each file immediately before it is written — on the file's
// symlink-resolved parent plus its name — and the bytes written to that
// resolved path. guardWorkspaceEdit vets every target before the first write;
// this repeats the check at the write so a parent directory swapped for a
// link in between cannot carry it elsewhere.
//
// texts holds the text the edits of a file refer to, where the caller knows
// it. A change detected before the first write skips the batch.
// A later mismatch returns the files already written and errTextChanged.
func writeWorkspaceEdit(edit WorkspaceEdit, texts map[string][]byte, guard func(absPath string) error) ([]string, error) {
	type fileEdit struct {
		path  string
		edits []TextEdit
	}
	var grouped []fileEdit
	if len(edit.DocumentChanges) > 0 {
		for _, dc := range edit.DocumentChanges {
			path := uriToAbsPath(dc.TextDocument.URI)
			if path == "" {
				continue
			}
			grouped = append(grouped, fileEdit{path: path, edits: dc.Edits})
		}
	} else {
		for uri, edits := range edit.Changes {
			path := uriToAbsPath(uri)
			if path == "" {
				continue
			}
			grouped = append(grouped, fileEdit{path: path, edits: edits})
		}
	}

	unchanged := func(path string) error {
		text, ok := texts[path]
		if !ok {
			return nil
		}
		content, err := os.ReadFile(path)
		if err != nil {
			return fmt.Errorf("read %s: %w", path, err)
		}
		if !bytes.Equal(content, text) {
			return fmt.Errorf("%s: %w", path, errTextChanged)
		}
		return nil
	}
	// An answer can edit another file without editing the file the
	// request was made for. Check that source snapshot as well.
	for _, path := range slices.Sorted(maps.Keys(texts)) {
		if err := unchanged(path); err != nil {
			return nil, err
		}
	}

	touched := make([]string, 0, len(grouped))
	for _, fe := range grouped {
		content, err := os.ReadFile(fe.path)
		if err != nil {
			return touched, fmt.Errorf("read %s: %w", fe.path, err)
		}
		newContent, err := applyEditsToContent(content, fe.edits)
		if err != nil {
			return touched, fmt.Errorf("apply edits to %s: %w", fe.path, err)
		}
		target := fe.path
		if guard != nil {
			target = filepath.Join(resolvedDir(filepath.Dir(fe.path)), filepath.Base(fe.path))
			if err := guard(target); err != nil {
				return touched, fmt.Errorf("workspace edit refused: %w", err)
			}
		}
		info, err := os.Stat(target)
		if err != nil {
			return touched, err
		}
		// Atomic write: temp + rename, keeping the file's permission bits.
		tmp, err := os.CreateTemp(filepath.Dir(target), ".gortex-edit-*")
		if err != nil {
			return touched, err
		}
		if _, err := tmp.Write(newContent); err != nil {
			_ = tmp.Close()
			_ = os.Remove(tmp.Name())
			return touched, err
		}
		if err := tmp.Chmod(info.Mode().Perm()); err != nil {
			_ = tmp.Close()
			_ = os.Remove(tmp.Name())
			return touched, err
		}
		if err := tmp.Close(); err != nil {
			_ = os.Remove(tmp.Name())
			return touched, err
		}
		// Again right before the file is replaced.
		if err := unchanged(fe.path); err != nil {
			_ = os.Remove(tmp.Name())
			return touched, err
		}
		if err := platform.ReplaceFile(tmp.Name(), target); err != nil {
			_ = os.Remove(tmp.Name())
			return touched, err
		}
		touched = append(touched, fe.path)
	}
	return touched, nil
}

// applyEditsToContent walks the edits in reverse-position order and
// returns the resulting bytes. Position arithmetic is line/char in
// UTF-16 units per LSP — for the ASCII-only common case this matches
// byte offsets; for unicode-heavy code it underestimates UTF-16 units
// (a known LSP/Go interop wart, present across major LSP clients).
func applyEditsToContent(content []byte, edits []TextEdit) ([]byte, error) {
	if len(edits) == 0 {
		return content, nil
	}
	// Sort edits by start position descending so applying one
	// doesn't invalidate the offsets of the next. At one position a
	// replacement goes before the insertions, and those go last to
	// first, because LSP wants them in the text in the order listed.
	sorted := slices.Clone(edits)
	slices.Reverse(sorted)
	sort.SliceStable(sorted, func(i, j int) bool {
		a, b := sorted[i].Range, sorted[j].Range
		if a.Start != b.Start {
			return positionBefore(b.Start, a.Start)
		}
		return positionBefore(b.End, a.End)
	})

	out := make([]byte, len(content))
	copy(out, content)
	for _, e := range sorted {
		startOff, err := lspPositionToOffset(out, e.Range.Start)
		if err != nil {
			return nil, err
		}
		endOff, err := lspPositionToOffset(out, e.Range.End)
		if err != nil {
			return nil, err
		}
		if startOff > endOff || startOff < 0 || endOff > len(out) {
			return nil, fmt.Errorf("invalid edit range: start=%d end=%d len=%d", startOff, endOff, len(out))
		}
		newBytes := []byte(e.NewText)
		merged := make([]byte, 0, len(out)-(endOff-startOff)+len(newBytes))
		merged = append(merged, out[:startOff]...)
		merged = append(merged, newBytes...)
		merged = append(merged, out[endOff:]...)
		out = merged
	}
	return out, nil
}

// lspPositionToOffset converts an LSP Position (line, char) into a
// byte offset within content. Treats char as UTF-16 code units only
// when the line contains non-ASCII bytes; for ASCII-only lines it's
// equivalent to a byte index — the common case.
func lspPositionToOffset(content []byte, pos Position) (int, error) {
	off := 0
	line := 0
	for off < len(content) && line < pos.Line {
		if content[off] == '\n' {
			line++
		}
		off++
	}
	if line < pos.Line {
		// Position past EOF — clamp to len(content).
		return len(content), nil
	}
	// Walk Character UTF-16 code units within the line.
	col := 0
	for off < len(content) && col < pos.Character {
		b := content[off]
		if b == '\n' {
			break
		}
		// ASCII fast path.
		if b < 0x80 {
			off++
			col++
			continue
		}
		// UTF-8 multi-byte sequence.
		size := utf8RuneSize(b)
		if size <= 0 {
			size = 1
		}
		if off+size > len(content) {
			break
		}
		// One UTF-16 code unit for BMP, two for supplementary.
		r := decodeUTF8(content[off : off+size])
		if r >= 0x10000 {
			col += 2
		} else {
			col++
		}
		off += size
	}
	return off, nil
}

func utf8RuneSize(b byte) int {
	switch {
	case b&0x80 == 0:
		return 1
	case b&0xE0 == 0xC0:
		return 2
	case b&0xF0 == 0xE0:
		return 3
	case b&0xF8 == 0xF0:
		return 4
	}
	return 1
}

// decodeUTF8 returns the rune for the given byte slice (assumed to
// start a valid UTF-8 sequence).
func decodeUTF8(b []byte) int32 {
	switch len(b) {
	case 1:
		return int32(b[0])
	case 2:
		return int32(b[0]&0x1F)<<6 | int32(b[1]&0x3F)
	case 3:
		return int32(b[0]&0x0F)<<12 | int32(b[1]&0x3F)<<6 | int32(b[2]&0x3F)
	case 4:
		return int32(b[0]&0x07)<<18 | int32(b[1]&0x3F)<<12 | int32(b[2]&0x3F)<<6 | int32(b[3]&0x3F)
	}
	return 0
}

// sortActions stabilises code-action ordering across servers: prefer
// IsPreferred, then by kind specificity (quickfix first, then
// organizeImports, then refactor, then source), then by title.
func sortActions(actions []CodeActionOrCommand) {
	rank := func(k string) int {
		switch k {
		case CodeActionKindQuickFix:
			return 0
		case CodeActionKindSourceOrganizeImports:
			return 1
		case CodeActionKindSourceFixAll:
			return 2
		case CodeActionKindRefactor, CodeActionKindRefactorExtract,
			CodeActionKindRefactorInline, CodeActionKindRefactorRewrite:
			return 3
		case CodeActionKindSource:
			return 4
		}
		return 5
	}
	sort.SliceStable(actions, func(i, j int) bool {
		a, b := actions[i], actions[j]
		if a.IsPreferred != b.IsPreferred {
			return a.IsPreferred
		}
		ra, rb := rank(a.Kind), rank(b.Kind)
		if ra != rb {
			return ra < rb
		}
		return a.Title < b.Title
	})
}

// relForOpen returns abs minus the leading repoRoot — so openDocument
// can join them back together. Used when the caller has only the
// absolute path. Returns the original absolute path when it isn't
// under repoRoot (openDocument tolerates absolute paths via
// filepath.Join's semantics: when relPath is absolute it overrides
// the prefix).
func relForOpen(repoRoot, abs string) string {
	if rel, err := filepath.Rel(repoRoot, abs); err == nil && !strings.HasPrefix(rel, "..") {
		return rel
	}
	return abs
}

// mustReadFile reads the entire file as a string. Returns the empty
// string on error so the caller's didChange notify still has a
// well-formed payload.
func mustReadFile(abs string) string {
	b, err := os.ReadFile(abs)
	if err != nil {
		return ""
	}
	return string(b)
}
