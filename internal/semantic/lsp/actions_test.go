package lsp

import (
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"sort"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// TestApplyEditsToContent_SingleEdit verifies replacing a substring
// inside a single-line file.
func TestApplyEditsToContent_SingleEdit(t *testing.T) {
	src := []byte("hello world\n")
	edits := []TextEdit{{
		Range:   Range{Start: Position{Line: 0, Character: 6}, End: Position{Line: 0, Character: 11}},
		NewText: "Earth",
	}}
	got, err := applyEditsToContent(src, edits)
	require.NoError(t, err)
	require.Equal(t, "hello Earth\n", string(got))
}

// TestApplyEditsToContent_MultipleEditsReverseOrder verifies that
// independent edits are applied in reverse position order so earlier
// offsets aren't invalidated.
func TestApplyEditsToContent_MultipleEditsReverseOrder(t *testing.T) {
	src := []byte("aaa\nbbb\nccc\n")
	edits := []TextEdit{
		{Range: Range{Start: Position{Line: 0, Character: 0}, End: Position{Line: 0, Character: 3}}, NewText: "AAA"},
		{Range: Range{Start: Position{Line: 2, Character: 0}, End: Position{Line: 2, Character: 3}}, NewText: "CCC"},
	}
	got, err := applyEditsToContent(src, edits)
	require.NoError(t, err)
	require.Equal(t, "AAA\nbbb\nCCC\n", string(got))
}

// TestApplyEditsToContent_Insertion (start==end).
func TestApplyEditsToContent_Insertion(t *testing.T) {
	src := []byte("foo\nbaz\n")
	edits := []TextEdit{{
		Range:   Range{Start: Position{Line: 1, Character: 0}, End: Position{Line: 1, Character: 0}},
		NewText: "bar\n",
	}}
	got, err := applyEditsToContent(src, edits)
	require.NoError(t, err)
	require.Equal(t, "foo\nbar\nbaz\n", string(got))
}

// TestApplyEditsToContent_UnicodeOffsets verifies UTF-16 unit math —
// `é` is one code unit in UTF-16 but two bytes in UTF-8.
func TestApplyEditsToContent_UnicodeOffsets(t *testing.T) {
	src := []byte("café\n") // 5 bytes, 4 UTF-16 code units in 'café'
	edits := []TextEdit{{
		Range:   Range{Start: Position{Line: 0, Character: 4}, End: Position{Line: 0, Character: 4}},
		NewText: "!",
	}}
	got, err := applyEditsToContent(src, edits)
	require.NoError(t, err)
	require.Equal(t, "café!\n", string(got))
}

// TestApplyEditsToContent_PastEOFClamps reproduces a bug pattern
// servers occasionally emit (range past EOF for a "newline at end"
// fix). Should clamp gracefully.
func TestApplyEditsToContent_PastEOFClamps(t *testing.T) {
	src := []byte("only\n")
	edits := []TextEdit{{
		Range:   Range{Start: Position{Line: 99, Character: 0}, End: Position{Line: 99, Character: 0}},
		NewText: "tail",
	}}
	got, err := applyEditsToContent(src, edits)
	require.NoError(t, err)
	require.Equal(t, "only\ntail", string(got))
}

// TestWriteWorkspaceEdit_DocumentChanges writes via the modern
// documentChanges form.
func TestWriteWorkspaceEdit_DocumentChanges(t *testing.T) {
	dir := t.TempDir()
	p := filepath.Join(dir, "x.txt")
	require.NoError(t, os.WriteFile(p, []byte("old\n"), 0o644))

	// pathToURI, not `"file://" + p`: the naive concatenation puts a Windows
	// drive letter in the URI authority ("file://C:\dir\x.txt"), which
	// uriToAbsPath rejects — WriteWorkspaceEdit would then write nothing and
	// report no files.
	edit := WorkspaceEdit{
		DocumentChanges: []TextDocumentEdit{{
			TextDocument: VersionedTextDocumentIdentifier{URI: pathToURI(p), Version: 1},
			Edits: []TextEdit{{
				Range:   Range{Start: Position{Line: 0, Character: 0}, End: Position{Line: 0, Character: 3}},
				NewText: "new",
			}},
		}},
	}
	files, err := WriteWorkspaceEdit(edit)
	require.NoError(t, err)
	require.Equal(t, []string{p}, files)
	got, err := os.ReadFile(p)
	require.NoError(t, err)
	require.Equal(t, "new\n", string(got))
}

// TestWriteWorkspaceEdit_LegacyChanges writes via the legacy
// `changes` map form.
func TestWriteWorkspaceEdit_LegacyChanges(t *testing.T) {
	dir := t.TempDir()
	p := filepath.Join(dir, "y.txt")
	require.NoError(t, os.WriteFile(p, []byte("a b c\n"), 0o644))

	// Same reason as the documentChanges case: the URI has to be built by
	// pathToURI so a Windows drive letter lands inside the path.
	edit := WorkspaceEdit{
		Changes: map[string][]TextEdit{
			pathToURI(p): {{
				Range:   Range{Start: Position{Line: 0, Character: 2}, End: Position{Line: 0, Character: 3}},
				NewText: "X",
			}},
		},
	}
	files, err := WriteWorkspaceEdit(edit)
	require.NoError(t, err)
	require.Equal(t, []string{p}, files)
	got, err := os.ReadFile(p)
	require.NoError(t, err)
	require.Equal(t, "a X c\n", string(got))
}

// TestSortActions confirms preferred actions float to the top.
func TestSortActions(t *testing.T) {
	actions := []CodeActionOrCommand{
		{Title: "Refactor X", Kind: CodeActionKindRefactorExtract},
		{Title: "Fix Y", Kind: CodeActionKindQuickFix},
		{Title: "Preferred", Kind: CodeActionKindRefactor, IsPreferred: true},
		{Title: "Organize", Kind: CodeActionKindSourceOrganizeImports},
	}
	sortActions(actions)
	if actions[0].Title != "Preferred" {
		t.Fatalf("preferred should sort first; got %v", actions[0].Title)
	}
	// Quickfix should beat OrganizeImports which should beat
	// refactor.extract.
	titles := make([]string, 0, len(actions))
	for _, a := range actions {
		titles = append(titles, a.Title)
	}
	want := []string{"Preferred", "Fix Y", "Organize", "Refactor X"}
	assert.Equal(t, want, titles)
}

// TestCodeActionOrCommand_AsCodeAction projects the union into the
// canonical CodeAction form for both legacy and literal shapes.
func TestCodeActionOrCommand_AsCodeAction(t *testing.T) {
	legacyJSON := `{"title":"L","command":"editor.action","arguments":[1,2]}`
	literalJSON := `{"title":"R","kind":"refactor","edit":{"changes":{"file:///tmp/a":[]}}}`
	var legacy, literal CodeActionOrCommand
	require.NoError(t, json.Unmarshal([]byte(legacyJSON), &legacy))
	require.NoError(t, json.Unmarshal([]byte(literalJSON), &literal))
	require.True(t, legacy.IsCommand())
	require.False(t, literal.IsCommand())
	la := legacy.AsCodeAction()
	require.NotNil(t, la.Command)
	require.Equal(t, "editor.action", la.Command.Command)
	ra := literal.AsCodeAction()
	require.NotNil(t, ra.Edit)
}

// TestUriToAbsPath rejects non-file URIs and parses well-formed ones.
// uriToAbsPath returns an OS-NATIVE path, so the expectation is spelled
// natively too (on Windows "file:///abs/path.go" is `\abs\path.go`). The
// per-platform URI literals — including the drive-letter shapes — are
// table-tested in internal/lspuri; here the wrapper's delegation plus a
// lossless round trip through a real native absolute path is what matters.
func TestUriToAbsPath(t *testing.T) {
	cases := []struct {
		uri  string
		want string
	}{
		{"file:///abs/path.go", filepath.FromSlash("/abs/path.go")},
		{"http://example.com/x", ""},
		{"", ""},
	}
	for _, c := range cases {
		if got := uriToAbsPath(c.uri); got != c.want {
			t.Errorf("uriToAbsPath(%q) = %q, want %q", c.uri, got, c.want)
		}
	}

	native := filepath.Join(t.TempDir(), "round trip.go")
	if got := uriToAbsPath(pathToURI(native)); got != native {
		t.Errorf("round trip of %q = %q", native, got)
	}
}

// TestApplyEditsToContent_Stable ensures applyEditsToContent doesn't
// mutate the input slice.
func TestApplyEditsToContent_Stable(t *testing.T) {
	src := []byte("aaa\n")
	srcCopy := make([]byte, len(src))
	copy(srcCopy, src)
	edits := []TextEdit{{
		Range:   Range{Start: Position{Line: 0, Character: 0}, End: Position{Line: 0, Character: 3}},
		NewText: "BBB",
	}}
	if _, err := applyEditsToContent(src, edits); err != nil {
		t.Fatal(err)
	}
	if string(src) != string(srcCopy) {
		t.Fatalf("input mutated: %q vs %q", src, srcCopy)
	}
}

// TestSortActionsIsStable verifies that ties (same kind, same
// preference) preserve original order.
func TestSortActionsIsStable(t *testing.T) {
	actions := []CodeActionOrCommand{
		{Title: "First", Kind: CodeActionKindQuickFix},
		{Title: "Second", Kind: CodeActionKindQuickFix},
		{Title: "Third", Kind: CodeActionKindQuickFix},
	}
	sortActions(actions)
	titles := make([]string, 0, 3)
	for _, a := range actions {
		titles = append(titles, a.Title)
	}
	sort.Strings(titles)
	require.Equal(t, []string{"First", "Second", "Third"}, titles)
}

// TestWholeFileEnd regresses the fix-all "line number 1073741824 out
// of range" panic — gopls validates End.Line against actual file
// length, so wholeFileEnd must return real positions, not a 1<<30
// sentinel.
func TestWholeFileEnd(t *testing.T) {
	tests := []struct {
		name     string
		content  string
		wantLine int
		wantChar int
	}{
		{name: "empty file", content: "", wantLine: 0, wantChar: 0},
		{name: "single line no newline", content: "package main", wantLine: 0, wantChar: 12},
		{name: "single line with trailing newline", content: "package main\n", wantLine: 1, wantChar: 0},
		{name: "two lines no trailing newline", content: "a\nbb", wantLine: 1, wantChar: 2},
		{name: "two lines trailing newline", content: "a\nbb\n", wantLine: 2, wantChar: 0},
		{name: "many lines", content: "line1\nline2\nline3\nline4\n", wantLine: 4, wantChar: 0},
		{name: "blank lines", content: "\n\n\n", wantLine: 3, wantChar: 0},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			f := filepath.Join(t.TempDir(), "x.go")
			require.NoError(t, os.WriteFile(f, []byte(tt.content), 0o644))
			line, char := wholeFileEnd(f)
			require.Equal(t, tt.wantLine, line, "line for %q", tt.content)
			require.Equal(t, tt.wantChar, char, "char for %q", tt.content)
		})
	}
}

// TestWholeFileEnd_NonexistentFallsBackBounded — read errors must
// return a bounded fallback rather than the old 1<<30 sentinel.
func TestWholeFileEnd_NonexistentFallsBackBounded(t *testing.T) {
	line, char := wholeFileEnd(filepath.Join(t.TempDir(), "does-not-exist.go"))
	require.Equal(t, 1_000_000, line, "should fall back to a million-line bound, not 1<<30")
	require.Equal(t, 0, char)
}

// TestApplyCodeActionGuardedRefusesWholeEdit checks that a guard refusing any
// one target of a workspace edit leaves every target unwritten.
func TestApplyCodeActionGuardedRefusesWholeEdit(t *testing.T) {
	dir := t.TempDir()
	allowed := filepath.Join(dir, "a.go")
	refused := filepath.Join(dir, "b.go")
	require.NoError(t, os.WriteFile(allowed, []byte("package a\n"), 0o644))
	require.NoError(t, os.WriteFile(refused, []byte("package b\n"), 0o644))
	edit := WorkspaceEdit{Changes: map[string][]TextEdit{
		pathToURI(allowed): {{Range: Range{Start: Position{Line: 0, Character: 8}, End: Position{Line: 0, Character: 9}}, NewText: "x"}},
		pathToURI(refused): {{Range: Range{Start: Position{Line: 0, Character: 8}, End: Position{Line: 0, Character: 9}}, NewText: "y"}},
	}}
	require.ElementsMatch(t, []string{allowed, refused}, WorkspaceEditPaths(edit))
	guard := func(p string) error {
		if p == refused {
			return errors.New("refused target")
		}
		return nil
	}
	p := &Provider{}
	_, err := p.ApplyCodeActionGuarded(CodeActionOrCommand{Title: "t", Edit: &edit}, guard)
	require.ErrorContains(t, err, "refused target")
	for path, want := range map[string]string{allowed: "package a\n", refused: "package b\n"} {
		got, rerr := os.ReadFile(path)
		require.NoError(t, rerr)
		require.Equal(t, want, string(got))
	}
}

// TestApplyEditsToContent_SamePosition checks that edits sharing a start
// position land in the order the server listed them, with an insertion kept in
// front of a replacement whichever of the two came first.
func TestApplyEditsToContent_SamePosition(t *testing.T) {
	at := Position{Line: 1, Character: 0}
	insert := func(text string) TextEdit { return TextEdit{Range: Range{Start: at, End: at}, NewText: text} }
	replace := TextEdit{Range: Range{Start: at, End: Position{Line: 1, Character: 3}}, NewText: "BBB"}
	for name, tc := range map[string]struct {
		edits []TextEdit
		want  string
	}{
		"insertions":        {[]TextEdit{insert("one\n"), insert("two\n"), insert("three\n")}, "aaa\none\ntwo\nthree\nbbb\n"},
		"insertion first":   {[]TextEdit{insert("one\n"), replace}, "aaa\none\nBBB\n"},
		"replacement first": {[]TextEdit{replace, insert("one\n")}, "aaa\none\nBBB\n"},
	} {
		t.Run(name, func(t *testing.T) {
			got, err := applyEditsToContent([]byte("aaa\nbbb\n"), tc.edits)
			require.NoError(t, err)
			require.Equal(t, tc.want, string(got))
		})
	}
}

// TestWriteWorkspaceEdit_KeepsFileMode checks that an edited file keeps its
// permission bits instead of taking the temporary file's 0600.
func TestWriteWorkspaceEdit_KeepsFileMode(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("Windows has no permission bits to keep")
	}
	for _, mode := range []os.FileMode{0o644, 0o755} {
		p := filepath.Join(t.TempDir(), "run.py")
		require.NoError(t, os.WriteFile(p, []byte("old\n"), 0o600))
		require.NoError(t, os.Chmod(p, mode))
		_, err := WriteWorkspaceEdit(WorkspaceEdit{Changes: map[string][]TextEdit{
			pathToURI(p): {{Range: Range{End: Position{Character: 3}}, NewText: "new"}},
		}})
		require.NoError(t, err)
		info, err := os.Stat(p)
		require.NoError(t, err)
		require.Equal(t, mode, info.Mode().Perm())
	}
}

// fixAllAgainst runs FixAllInFile on a file holding content, with a server
// that answers every code-action request from the text then on disk.
func fixAllAgainst(t *testing.T, content string, actions func(text, uri string) []CodeActionOrCommand) (string, *FixAllResult) {
	t.Helper()
	got, res, err := fixAllWhileSaving(t, content, actions, nil)
	require.NoError(t, err)
	return got, res
}

// fixAllWhileSaving is fixAllAgainst with a server that calls save with the
// text on disk before it answers codeAction/resolve, and stores what it
// returns: an editor that saves the file in the middle of a round.
func fixAllWhileSaving(t *testing.T, content string, actions func(text, uri string) []CodeActionOrCommand, save func(text string) string) (string, *FixAllResult, error) {
	t.Helper()
	dir := t.TempDir()
	src := filepath.Join(dir, "main.go")
	require.NoError(t, os.WriteFile(src, []byte(content), 0o644))
	server := newFakeLSPServer()
	server.handle("textDocument/codeAction", func(json.RawMessage) (any, *jsonRPCError) {
		text, err := os.ReadFile(src)
		if err != nil {
			return nil, &jsonRPCError{Message: err.Error()}
		}
		return actions(string(text), pathToURI(src)), nil
	})
	server.handle("codeAction/resolve", func(action json.RawMessage) (any, *jsonRPCError) {
		text, err := os.ReadFile(src)
		if err == nil {
			err = os.WriteFile(src, []byte(save(string(text))), 0o644)
		}
		if err != nil {
			return nil, &jsonRPCError{Message: err.Error()}
		}
		return action, nil
	})
	p, cleanup := providerWithFakeServer(t, server, []string{"go"})
	defer cleanup()
	res, err := p.FixAllInFile(FixAllOptions{AbsPath: src, DiagnosticTimeout: time.Millisecond})
	got, readErr := os.ReadFile(src)
	require.NoError(t, readErr)
	return string(got), res, err
}

// quickFix is an action replacing [start, end) of one line, or inserting when
// the two are equal.
func quickFix(uri, title string, line, start, end int, text string) CodeActionOrCommand {
	return CodeActionOrCommand{Title: title, Kind: CodeActionKindQuickFix, Edit: &WorkspaceEdit{
		Changes: map[string][]TextEdit{uri: {{
			Range:   Range{Start: Position{Line: line, Character: start}, End: Position{Line: line, Character: end}},
			NewText: text,
		}}},
	}}
}

// TestFixAllInFile_ActionsShareOneText checks that the actions of one answer
// are all applied to the text they were computed for. Applying them one after
// the other let an added import shift the lines under the next fix, which then
// overwrote unrelated code.
func TestFixAllInFile_ActionsShareOneText(t *testing.T) {
	const before = "package main\n\nfunc main() {\n\tkeep()\n\tfmt.Printn()\n\tfmt.Printn()\n}\n"
	const after = "package main\n\nimport \"fmt\"\nfunc main() {\n\tkeep()\n\tfmt.Println()\n\tfmt.Println()\n}\n"
	got, res := fixAllAgainst(t, before, func(text, uri string) []CodeActionOrCommand {
		var out []CodeActionOrCommand
		if !strings.Contains(text, "import") {
			out = append(out, quickFix(uri, "Add import", 2, 0, 0, "import \"fmt\"\n"))
		}
		for i, line := range strings.Split(text, "\n") {
			if strings.HasSuffix(line, "Printn()") {
				out = append(out, quickFix(uri, "Change to Println", i, 5, 11, "Println"))
			}
		}
		return out
	})
	require.Equal(t, after, got)
	require.Equal(t, 3, res.AppliedActions)
	require.Equal(t, 2, res.Iterations, "one round of fixes and one that finds nothing left")
	require.Len(t, res.FilesTouched, 1)
}

// TestFixAllInFile_OverlappingActions checks that of several actions for one
// place only the first is applied; the server is asked again about the others.
func TestFixAllInFile_OverlappingActions(t *testing.T) {
	t.Run("alternatives", func(t *testing.T) {
		got, res := fixAllAgainst(t, "package main\nvar _ = rand.Int\n", func(text, uri string) []CodeActionOrCommand {
			if strings.Contains(text, "import") {
				return nil
			}
			return []CodeActionOrCommand{
				quickFix(uri, "Import crypto/rand", 1, 0, 0, "import \"crypto/rand\"\n"),
				quickFix(uri, "Import math/rand", 1, 0, 0, "import \"math/rand\"\n"),
			}
		})
		require.Equal(t, "package main\nimport \"crypto/rand\"\nvar _ = rand.Int\n", got)
		require.Equal(t, 1, res.AppliedActions)
	})
	t.Run("both needed", func(t *testing.T) {
		got, res := fixAllAgainst(t, "alpha beta\n", func(text, uri string) []CodeActionOrCommand {
			var out []CodeActionOrCommand
			if i := strings.Index(text, "alpha beta"); i >= 0 {
				out = append(out, quickFix(uri, "1. Swap", 0, i, i+10, "beta alpha"))
			}
			if i := strings.Index(text, "beta"); i >= 0 {
				out = append(out, quickFix(uri, "2. Rename beta", 0, i, i+4, "gamma"))
			}
			return out
		})
		require.Equal(t, "gamma alpha\n", got)
		require.Equal(t, 2, res.AppliedActions)
	})
}

// TestFixAllInFile_EmptyEditConverges checks that an action whose edit changes
// nothing ends the run instead of using up every iteration.
func TestFixAllInFile_EmptyEditConverges(t *testing.T) {
	_, res := fixAllAgainst(t, "package main\n", func(_, uri string) []CodeActionOrCommand {
		return []CodeActionOrCommand{{
			Title: "Organize Imports", Kind: CodeActionKindSourceOrganizeImports,
			Edit: &WorkspaceEdit{Changes: map[string][]TextEdit{uri: {}}},
		}}
	})
	require.Equal(t, 1, res.Iterations)
	require.Zero(t, res.AppliedActions)
	require.Empty(t, res.FilesTouched)
}

// TestFixAllInFile_NoOpDoesNotBlock checks that an action that leaves the text
// as it is neither counts as applied nor keeps a real fix away from its place.
func TestFixAllInFile_NoOpDoesNotBlock(t *testing.T) {
	edit := func(start, end int, text string) TextEdit {
		return TextEdit{Range: Range{Start: Position{Character: start}, End: Position{Character: end}}, NewText: text}
	}
	for name, edits := range map[string][]TextEdit{
		"empty insertion":        {edit(0, 0, "")},
		"same text":              {edit(0, 1, "a")},
		"edits that cancel out":  {edit(0, 2, "abcd"), edit(2, 4, "")},
		"same text and a change": {edit(0, 1, "a"), edit(3, 4, "D")},
	} {
		t.Run(name, func(t *testing.T) {
			want, applied := "Abcd", 1
			if name == "same text and a change" {
				want, applied = "AbcD", 2
			}
			got, res := fixAllAgainst(t, "abcd", func(text, uri string) []CodeActionOrCommand {
				var out []CodeActionOrCommand
				if text != want {
					out = append(out, CodeActionOrCommand{
						Title: "A", Kind: CodeActionKindQuickFix,
						Edit: &WorkspaceEdit{Changes: map[string][]TextEdit{uri: edits}},
					}, quickFix(uri, "B", 0, 0, 1, "A"))
				}
				return out
			})
			require.Equal(t, want, got)
			require.Equal(t, applied, res.AppliedActions)
			require.Equal(t, 2, res.Iterations)
		})
	}
}

// TestFixAllInFile_DocumentVersions checks that edits which name different
// versions of a file are not written as edits of one text.
func TestFixAllInFile_DocumentVersions(t *testing.T) {
	entry := func(uri string, version, start, end int, text string) TextDocumentEdit {
		return TextDocumentEdit{
			TextDocument: VersionedTextDocumentIdentifier{URI: uri, Version: version},
			Edits:        []TextEdit{{Range: Range{Start: Position{Character: start}, End: Position{Character: end}}, NewText: text}},
		}
	}
	action := func(title string, docs ...TextDocumentEdit) CodeActionOrCommand {
		return CodeActionOrCommand{Title: title, Kind: CodeActionKindQuickFix, Edit: &WorkspaceEdit{DocumentChanges: docs}}
	}
	t.Run("in one action", func(t *testing.T) {
		for _, tc := range []struct {
			versions [2]int
			want     string
		}{
			{[2]int{1, 2}, "abc"},
			{[2]int{1, 1}, "XaBc"},
			{[2]int{0, 1}, "XaBc"},
		} {
			got, res, err := fixAllWhileSaving(t, "abc", func(text, uri string) []CodeActionOrCommand {
				if text != "abc" {
					return nil
				}
				return []CodeActionOrCommand{action("A", entry(uri, tc.versions[0], 0, 0, "X"), entry(uri, tc.versions[1], 1, 2, "B"))}
			}, nil)
			require.Equal(t, tc.want, got, "versions %v", tc.versions)
			if tc.want == "abc" {
				require.ErrorIs(t, err, errOtherVersion)
				require.Zero(t, res.AppliedActions)
			} else {
				require.NoError(t, err)
			}
		}
	})
	t.Run("in two actions", func(t *testing.T) {
		got, res := fixAllAgainst(t, "abc", func(text, uri string) []CodeActionOrCommand {
			switch text {
			case "abc":
				return []CodeActionOrCommand{action("A", entry(uri, 1, 0, 0, "X")), action("B", entry(uri, 2, 1, 2, "B"))}
			case "Xabc":
				return []CodeActionOrCommand{action("B", entry(uri, 2, 2, 3, "B"))}
			}
			return nil
		})
		require.Equal(t, "XaBc", got)
		require.Equal(t, 3, res.Iterations, "the second action waits for the next answer")
	})
}

// TestFixAllInFile_KeepsConcurrentSave checks that a file saved while the
// fixes are being collected keeps what the user saved: the edits are for the
// text before, so they are dropped and the server is asked again.
func TestFixAllInFile_KeepsConcurrentSave(t *testing.T) {
	fixes := func(text, uri string) []CodeActionOrCommand {
		for i, line := range strings.Split(text, "\n") {
			if line == "drop" {
				return []CodeActionOrCommand{
					quickFix(uri, "A", i, 0, 4, "keep"),
					{Title: "B", Kind: CodeActionKindQuickFix, Data: "resolve me"},
				}
			}
		}
		return nil
	}
	t.Run("once", func(t *testing.T) {
		saves := 0
		got, res, err := fixAllWhileSaving(t, "drop\nkeep\n", fixes, func(text string) string {
			if saves++; saves == 1 {
				return "user\n" + text
			}
			return text
		})
		require.NoError(t, err)
		require.Equal(t, "user\nkeep\nkeep\n", got)
		require.Equal(t, 1, res.AppliedActions)
	})
	t.Run("in every round", func(t *testing.T) {
		got, res, err := fixAllWhileSaving(t, "drop\nkeep\n", fixes, func(text string) string { return "user\n" + text })
		require.ErrorContains(t, err, "changed")
		require.Equal(t, strings.Repeat("user\n", res.Iterations)+"drop\nkeep\n", got)
		require.Zero(t, res.AppliedActions)
		require.Empty(t, res.FilesTouched)
	})
}

// TestFixAllInFile_OtherOpenFileChanged checks that edits of a second file are
// not applied to a newer text than the one the server has for it.
func TestFixAllInFile_OtherOpenFileChanged(t *testing.T) {
	dir := t.TempDir()
	src, other := filepath.Join(dir, "main.go"), filepath.Join(dir, "other.go")
	require.NoError(t, os.WriteFile(src, []byte("main\n"), 0o644))
	require.NoError(t, os.WriteFile(other, []byte("drop\nkeep\n"), 0o644))
	server := newFakeLSPServer()
	p, cleanup := providerWithFakeServer(t, server, []string{"go"})
	defer cleanup()
	server.handle("textDocument/codeAction", func(json.RawMessage) (any, *jsonRPCError) {
		text, _ := p.sentText(other)
		for i, line := range strings.Split(string(text), "\n") {
			if line == "drop" {
				return []CodeActionOrCommand{quickFix(pathToURI(other), "A", i, 0, 4, "keep")}, nil
			}
		}
		return nil, nil
	})
	require.NoError(t, p.EnsureFileOpen(dir, "other.go"))
	require.NoError(t, os.WriteFile(other, []byte("user\ndrop\nkeep\n"), 0o644))
	res, err := p.FixAllInFile(FixAllOptions{AbsPath: src, DiagnosticTimeout: time.Millisecond})
	require.NoError(t, err)
	require.Equal(t, []string{other}, res.FilesTouched)
	got, err := os.ReadFile(other)
	require.NoError(t, err)
	require.Equal(t, "user\nkeep\nkeep\n", string(got))
}

// TestFixAllInFile_ActionsThatCancelOut checks that actions which only
// together leave the text as it is are not applied together.
func TestFixAllInFile_ActionsThatCancelOut(t *testing.T) {
	got, res := fixAllAgainst(t, "abcd", func(text, uri string) []CodeActionOrCommand {
		if text != "abcd" {
			return nil
		}
		return []CodeActionOrCommand{quickFix(uri, "A", 0, 0, 1, ""), quickFix(uri, "B", 0, 1, 1, "a"), quickFix(uri, "C", 0, 0, 1, "A")}
	})
	require.Equal(t, "bcd", got)
	require.Equal(t, 1, res.AppliedActions)
	require.Equal(t, 2, res.Iterations)
}

// TestWriteWorkspaceEdit_ChangedText checks that no file is written when one
// of them no longer holds the text its edits refer to.
func TestWriteWorkspaceEdit_ChangedText(t *testing.T) {
	dir := t.TempDir()
	first, second := filepath.Join(dir, "a.go"), filepath.Join(dir, "b.go")
	edit := WorkspaceEdit{}
	texts := map[string][]byte{}
	for _, path := range []string{first, second} {
		texts[path] = []byte("old\n")
		require.NoError(t, os.WriteFile(path, texts[path], 0o644))
		edit.DocumentChanges = append(edit.DocumentChanges, TextDocumentEdit{
			TextDocument: VersionedTextDocumentIdentifier{URI: pathToURI(path)},
			Edits:        []TextEdit{{Range: Range{End: Position{Character: 3}}, NewText: "new"}},
		})
	}
	require.NoError(t, os.WriteFile(second, []byte("saved\n"), 0o644))
	files, err := writeWorkspaceEdit(edit, texts, nil)
	require.ErrorIs(t, err, errTextChanged)
	require.Empty(t, files)
	for path, want := range map[string]string{first: "old\n", second: "saved\n"} {
		got, err := os.ReadFile(path)
		require.NoError(t, err)
		require.Equal(t, want, string(got))
	}
}

// An action requested for one document can edit only a different document.
// Discard the answer if the requested document changed while resolving it.
func TestFixAllInFile_RequestChangedBeforeEditingAnotherFile(t *testing.T) {
	other := filepath.Join(t.TempDir(), "other.go")
	require.NoError(t, os.WriteFile(other, []byte("abc"), 0o644))
	_, res, err := fixAllWhileSaving(t, "old", func(text, _ string) []CodeActionOrCommand {
		if text != "old" {
			return nil
		}
		return []CodeActionOrCommand{
			quickFix(pathToURI(other), "A", 0, 0, 3, "new"),
			{Title: "B", Kind: CodeActionKindQuickFix, Data: "resolve"},
		}
	}, func(string) string { return "saved" })
	require.NoError(t, err)
	got, err := os.ReadFile(other)
	require.NoError(t, err)
	require.Equal(t, "abc", string(got))
	require.Zero(t, res.AppliedActions)
}

// TestFixAllInFile_ErrorKeepsTouchedFiles checks that a run which ends with an
// error after it changed files still says which ones.
func TestFixAllInFile_ErrorKeepsTouchedFiles(t *testing.T) {
	setup := func(t *testing.T, answer func(src, other string) ([]CodeActionOrCommand, *jsonRPCError)) (p *Provider, src, other string) {
		dir := t.TempDir()
		src, other = filepath.Join(dir, "main.go"), filepath.Join(dir, "other.go")
		for _, path := range []string{src, other} {
			require.NoError(t, os.WriteFile(path, []byte("old\n"), 0o644))
		}
		server := newFakeLSPServer()
		server.handle("textDocument/codeAction", func(json.RawMessage) (any, *jsonRPCError) {
			actions, err := answer(src, other)
			if err != nil {
				return nil, err
			}
			return actions, nil
		})
		p, cleanup := providerWithFakeServer(t, server, []string{"go"})
		t.Cleanup(cleanup)
		return p, src, other
	}
	t.Run("server fails in the second round", func(t *testing.T) {
		rounds := 0
		p, src, _ := setup(t, func(src, _ string) ([]CodeActionOrCommand, *jsonRPCError) {
			if rounds++; rounds > 1 {
				return nil, &jsonRPCError{Message: "server gave up"}
			}
			return []CodeActionOrCommand{quickFix(pathToURI(src), "A", 0, 0, 3, "new")}, nil
		})
		res, err := p.FixAllInFile(FixAllOptions{AbsPath: src, DiagnosticTimeout: time.Millisecond})
		require.ErrorContains(t, err, "server gave up")
		require.Equal(t, []string{src}, res.FilesTouched)
		require.Equal(t, 1, res.AppliedActions)
	})
	t.Run("save after the first file of a round", func(t *testing.T) {
		p, src, other := setup(t, func(src, other string) ([]CodeActionOrCommand, *jsonRPCError) {
			return []CodeActionOrCommand{
				quickFix(pathToURI(src), "A", 0, 0, 3, "new"),
				quickFix(pathToURI(other), "B", 0, 0, 3, "new"),
			}, nil
		})
		res, err := p.FixAllInFile(FixAllOptions{
			AbsPath: src, MaxIterations: 1, DiagnosticTimeout: time.Millisecond,
			PathGuard: func(path string) error {
				// The guard runs once more right before each file is written.
				if text, _ := os.ReadFile(src); filepath.Base(path) == "other.go" && string(text) == "new\n" {
					return os.WriteFile(other, []byte("saved\n"), 0o644)
				}
				return nil
			},
		})
		require.ErrorIs(t, err, errTextChanged)
		require.Equal(t, []string{src}, res.FilesTouched)
		require.Zero(t, res.AppliedActions)
		got, readErr := os.ReadFile(other)
		require.NoError(t, readErr)
		require.Equal(t, "saved\n", string(got))
	})
}

// TestFixAllInFile_SimulatedTextWhileAsking checks that edits the server
// computed for a simulated text (preview_edit, simulate_chain) are not written
// to the file, which still holds the text from before.
func TestFixAllInFile_SimulatedTextWhileAsking(t *testing.T) {
	for _, tc := range []struct {
		name       string
		edited     string
		takenBack  bool
		everyRound bool
	}{
		{name: "requested file", edited: "main.go"},
		{name: "requested file, taken back", edited: "main.go", takenBack: true},
		{name: "another open file, taken back", edited: "other.go", takenBack: true},
		{name: "in every round", edited: "main.go", takenBack: true, everyRound: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			const text, simulated = "drop\nkeep\n", "// simulated\ndrop\nkeep\n"
			dir := t.TempDir()
			edited := filepath.Join(dir, tc.edited)
			for _, name := range []string{"main.go", "other.go"} {
				require.NoError(t, os.WriteFile(filepath.Join(dir, name), []byte(text), 0o644))
			}
			server := newFakeLSPServer()
			server.readsOn = true
			p, cleanup := providerWithFakeServer(t, server, []string{"go"})
			defer cleanup()
			push := func(content string) { assert.NoError(t, p.changeDocument(edited, content)) }
			asked := 0
			server.handle("textDocument/codeAction", func(json.RawMessage) (any, *jsonRPCError) {
				answerFor, _ := p.sentText(edited)
				newText := "keep"
				if asked++; asked == 1 || tc.everyRound {
					push(simulated)
					answerFor, newText = []byte(simulated), "harm"
					if tc.takenBack {
						push(text)
					}
				}
				for i, line := range strings.Split(string(answerFor), "\n") {
					if line == "drop" {
						return []CodeActionOrCommand{quickFix(pathToURI(edited), "A", i, 0, 4, newText)}, nil
					}
				}
				return nil, nil
			})
			require.NoError(t, p.EnsureFileOpen(dir, tc.edited))
			res, err := p.FixAllInFile(FixAllOptions{AbsPath: filepath.Join(dir, "main.go"), DiagnosticTimeout: time.Millisecond})
			got, readErr := os.ReadFile(edited)
			require.NoError(t, readErr)
			require.NotContains(t, string(got), "harm", "an edit made for the simulated text was written to the file")
			if tc.everyRound {
				require.ErrorIs(t, err, errOtherVersion)
				require.Equal(t, text, string(got))
				require.Empty(t, res.FilesTouched)
				return
			}
			require.NoError(t, err)
			require.Equal(t, "keep\nkeep\n", string(got))
			require.Equal(t, 1, res.AppliedActions)
		})
	}
}

// TestFixAllInFile_NamesOtherVersion checks that edits naming another version
// than the server was sent are left out, and that a run which could write none
// of its edits for that reason does not pass for a clean file.
func TestFixAllInFile_NamesOtherVersion(t *testing.T) {
	fix := func(uri string, version int) CodeActionOrCommand {
		return CodeActionOrCommand{Title: "A", Kind: CodeActionKindQuickFix, Edit: &WorkspaceEdit{DocumentChanges: []TextDocumentEdit{{
			TextDocument: VersionedTextDocumentIdentifier{URI: uri, Version: version},
			Edits:        []TextEdit{{Range: Range{End: Position{Character: 3}}, NewText: "new"}},
		}}}}
	}
	t.Run("once", func(t *testing.T) {
		asked := 0
		got, res := fixAllAgainst(t, "old\n", func(text, uri string) []CodeActionOrCommand {
			if text != "old\n" {
				return nil
			}
			if asked++; asked == 1 {
				return []CodeActionOrCommand{fix(uri, 7)}
			}
			return []CodeActionOrCommand{fix(uri, 1)}
		})
		require.Equal(t, "new\n", got)
		require.Equal(t, 1, res.AppliedActions)
		require.Equal(t, 3, res.Iterations)
	})
	t.Run("always", func(t *testing.T) {
		got, res, err := fixAllWhileSaving(t, "old\n", func(_, uri string) []CodeActionOrCommand {
			return []CodeActionOrCommand{fix(uri, 7)}
		}, nil)
		require.ErrorIs(t, err, errOtherVersion)
		require.Equal(t, "old\n", got)
		require.Zero(t, res.AppliedActions)
	})
}
