package analysis

import (
	"context"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/zzet/gortex/internal/graph"
)

func TestParseUnifiedDiff_ReviewPatchRawSlices(t *testing.T) {
	header := "diff --git \"a/caf\\303\\251 file\" \"b/caf\\303\\251 file\"\r\n" +
		"index a01..b02 100644\r\n--- \"a/caf\\303\\251 file\"\r\n+++ \"b/caf\\303\\251 file\"\r\n"
	first := "@@ -1,3 +1,3 @@ heading  \r\n \t  \r\n--- old separator\r\n+++ new separator\r\n \r\n"
	second := "@@ -9 +9 @@\n-\t \r\n\\ No newline at end of file\n+   \n\\ No newline at end of file\r\n"
	repeated := "--- café file\t2026-01-01\n+++ café file\t2026-01-02\n"
	last := "@@ -6,0 +7 @@\n+no line terminator  "
	text := header + first + second + repeated + last

	files, err := ParseReviewPatch(text, nil)
	require.NoError(t, err)
	require.Len(t, files, 2)
	require.Equal(t, "café file", files[0].Path())
	require.Equal(t, header, files[0].RawHeader)
	require.Len(t, files[0].Hunks, 2)
	require.Equal(t, first, files[0].Hunks[0].RawDiff)
	require.Equal(t, second, files[0].Hunks[1].RawDiff)
	require.True(t, files[0].Hunks[1].OldNoNewline)
	require.True(t, files[0].Hunks[1].NewNoNewline)
	require.Equal(t, "café file", files[1].Path())
	require.Equal(t, repeated, files[1].RawHeader)
	require.Len(t, files[1].Hunks, 1)
	h := files[1].Hunks[0]
	require.Equal(t, last, h.RawDiff)
	require.Equal(t, []int{6, 0, 7, 1}, []int{h.OldStart, h.OldCount, h.NewStart, h.NewCount})

	// Existing analysis callers don't request or serialize the raw sections.
	legacy := ParseUnifiedDiff(text)
	require.Empty(t, legacy[0].RawHeader)
	require.Empty(t, legacy[0].Hunks[0].RawDiff)
}

func TestParseUnifiedDiff_ReviewPatchSelectedSpans(t *testing.T) {
	const first = "--- a/skip.go\n+++ b/skip.go\n@@ -1 +1 @@\n-old\n+new\n"
	const change = "@@ -1 +1 @@\n-before\n+after\n"
	const rename = "diff --git a/old.go b/new.go\nsimilarity index 50%\nrename from old.go\nrename to new.go\n--- a/old.go\n+++ b/new.go\n" + change
	const deletion = "--- a/drop.go\n+++ /dev/null\n@@ -1 +0,0 @@\n-removed\n"
	files, err := ParseReviewPatch(first+rename+deletion+first, func(old, new string) bool {
		return old == "old.go" && new == "new.go" || old == "drop.go" && new == ""
	})
	require.NoError(t, err)
	require.Len(t, files, 4)
	for _, i := range []int{0, 3} {
		h := files[i].Hunks[0]
		require.Equal(t, first, files[i].RawHeader+h.RawDiff)
		require.Nil(t, h.Lines)
		require.Nil(t, h.EditedNewSpans)
	}
	require.Equal(t, change, files[1].Hunks[0].RawDiff)
	require.Equal(t, []MatchSpan{{FilePath: "new.go", StartLine: 1, EndLine: 1}}, files[1].Hunks[0].EditedNewSpans)
	require.Equal(t, []MatchSpan{{FilePath: "drop.go", StartLine: 1, EndLine: 1, Deleted: true}}, files[2].Hunks[0].EditedOldSpans)
}

func TestParseUnifiedDiff_ReviewPatchMetadata(t *testing.T) {
	files, err := ParseReviewPatch("", nil)
	require.NoError(t, err)
	require.Empty(t, files)

	headers := []string{
		"diff --git a/bin b/bin\nindex a..f 100644\nBinary files a/bin and b/bin differ\n",
		"diff --git a/empty b/empty\nnew file mode 100644\nindex 0000000..e69de29\n",
		"diff --git a/tool b/tool\r\nold mode 100644\r\nnew mode 100755\r\n",
		"diff --git a/old name b/new name\nsimilarity index 100%\nrename from old name\nrename to new name\n",
		"diff --git a/src b/dst\ncopy from src\ncopy to dst\n",
		"diff --git a/empty b/empty\ndeleted file mode 100644\nindex e69de29..0000000\n",
		"diff --git \"a/caf\\303\\251.png\" \"b/caf\\303\\251.png\"\nnew file mode 100644\nBinary files /dev/null and \"b/caf\\303\\251.png\" differ",
	}
	files, err = ParseReviewPatch(strings.Join(headers, ""), nil)
	require.NoError(t, err)
	require.Len(t, files, len(headers))
	for i, header := range headers {
		require.Equal(t, header, files[i].RawHeader)
		require.Empty(t, files[i].Hunks)
	}
	require.True(t, files[0].Binary)
	require.Equal(t, FileAdded, files[1].Kind)
	require.True(t, files[2].ModeChange)
	require.Equal(t, FileRenamed, files[3].Kind)
	require.Equal(t, "old name", files[3].OldPath)
	require.Equal(t, "new name", files[3].NewPath)
	require.True(t, files[4].Copied)
	require.Equal(t, "src", files[4].OldPath)
	require.Equal(t, "dst", files[4].NewPath)
	require.Equal(t, FileDeleted, files[5].Kind)
	require.True(t, files[6].Binary)
	require.Equal(t, "café.png", files[6].Path())
}

func TestParseUnifiedDiff_ReviewPatchMetadataWithHunks(t *testing.T) {
	copyHeader := "diff --git a/src b/dst\nsimilarity index 80%\ncopy from src\ncopy to dst\nindex 1..2 100644\n--- a/src\n+++ b/dst\n"
	copyHunk := "@@ -8 +8 @@\n-old\n+new\n"
	gitlink := "diff --git a/sub b/sub\nindex aba..bab 160000\n--- a/sub\n+++ b/sub\n"
	gitlinkHunk := "@@ -1 +1 @@\n-Subproject commit aba\n+Subproject commit bab\n"
	deleted := "--- a/file\n+++ /dev/null\n"
	deletion := "@@ -1 +0,0 @@\n-old\n"
	files, err := ParseReviewPatch(copyHeader+copyHunk+gitlink+gitlinkHunk+deleted+deletion, nil)
	require.NoError(t, err)
	require.Len(t, files, 3)
	require.True(t, files[0].Copied)
	require.True(t, files[1].IsSubmodule)
	require.Equal(t, FileDeleted, files[2].Kind)
	for i, pair := range [][2]string{{copyHeader, copyHunk}, {gitlink, gitlinkHunk}, {deleted, deletion}} {
		require.Equal(t, pair[0], files[i].RawHeader)
		require.Len(t, files[i].Hunks, 1)
		require.Equal(t, pair[1], files[i].Hunks[0].RawDiff)
	}
}

func TestParseUnifiedDiff_ReviewPatchRejectsUnframedOrUnsafeInput(t *testing.T) {
	const header = "--- a/x\n+++ b/x\n"
	const hunk = "@@ -1 +1 @@\n-a\n+b\n"
	const valid = header + hunk
	for name, text := range map[string]string{
		"blank":                "\n",
		"preamble":             "unrelated text\n" + valid,
		"orphan":               valid + "--- a/y\n",
		"unsafe old":           "--- a/../old\n+++ b/x\n" + hunk,
		"unsafe new":           "--- a/x\n+++ b/C:/outside\n" + hunk,
		"unsafe quoted":        "--- \"a/\\056\\056/old\"\n+++ b/x\n" + hunk,
		"ambiguous split":      "diff --git a/x b/y b/z\nold mode 100644\nnew mode 100755\n",
		"invalid decoded path": "--- \"a/\\377.txt\"\n+++ \"b/\\377.txt\"\n" + hunk,
	} {
		t.Run(name, func(t *testing.T) {
			files, err := ParseReviewPatch(text, nil)
			require.Error(t, err)
			require.Nil(t, files, "must not expose a partial result")
		})
	}
}

func TestParseUnifiedDiff_ReviewPatchIsolatesUnreadableFiles(t *testing.T) {
	const git = "diff --git a/x b/x\n"
	const header = "--- a/x\n+++ b/x\n"
	const hunk = "@@ -1 +1 @@\n-a\n+b\n"
	const valid = header + hunk
	for name, text := range map[string]string{
		"trailer":                     valid + "-- \n2.42\n",
		"unsupported entry":           valid + "diff --cc y\n" + valid,
		"missing headers":             git + hunk,
		"nonadjacent headers":         git + "--- a/x\nindex 1..2\n+++ b/x\n" + hunk,
		"truncated entry":             valid + git,
		"truncated hunk":              valid + header + "@@ -1 +1 @@\n-a\n",
		"overlong hunk":               valid + "+unexpected\n",
		"unknown hunk text":           valid + "omitted lines\n" + hunk,
		"misplaced metadata":          valid + "new file mode 100644\n",
		"overlap":                     valid + hunk,
		"context only":                header + "@@ -1 +1 @@\n x\n",
		"incomplete addition":         "--- /dev/null\n+++ b/x\n@@ -0,0 +3 @@\n+tail\n",
		"false marker":                valid + "\\ not a newline marker\n",
		"early marker":                header + "@@ -1,2 +1 @@\n-a\n\\ No newline at end of file\n-b\n+c\n",
		"doubled marker":              valid + strings.Repeat("\\ No newline at end of file\n", 2),
		"unknown metadata":            git + "mystery metadata\n" + valid,
		"invalid mode":                git + "new file mode nonsense\n",
		"duplicate mode":              git + strings.Repeat("new file mode 100644\n", 2),
		"unpaired mode":               git + "old mode 100644\n" + valid,
		"bad index":                   git + "index 123..456 100644 extra\n" + valid,
		"nonempty blob without body":  git + "new file mode 100644\nindex 0000000..0123456\n",
		"partial rename without body": "diff --git a/x b/y\nsimilarity index 90%\nrename from x\nrename to y\n",
		"distinct paths without move": "diff --git a/x b/y\nold mode 100644\nnew mode 100755\n",
		"binary payload":              git + "GIT binary patch\nliteral 4\n",
		"binary trailer":              git + "Binary files a/x and b/x differ\ntrailer\n",
		"binary mismatch":             git + "Binary files a/x and b/../y differ\n",
		"shadowed git path":           "diff --git a/../x b/x\n" + valid,
		"shadowed copy path":          git + "copy from ../x\ncopy to x\n" + valid,
		"invalid UTF-8":               header + "@@ -1 +1 @@\n-a\n+\xff\n",
		"no mode change":              git + "old mode 100644\nnew mode 100644\n",
		"NUL":                         header + "@@ -1 +1 @@\n-a\n+b\x00\n",
	} {
		t.Run(name, func(t *testing.T) {
			files, err := ParseReviewPatch(text, nil)
			require.NoError(t, err)
			require.NotEmpty(t, files)
			f := files[len(files)-1]
			require.True(t, f.Malformed)
			require.NotEmpty(t, f.MalformedReason)
			require.NotEmpty(t, f.Path())
			require.Empty(t, f.RawHeader)
			require.Empty(t, f.Hunks, "unreadable entries must not expose any partial text")
		})
	}
}

func TestParseUnifiedDiff_ReviewPatchKeepsNeighbors(t *testing.T) {
	const header = "diff --git a/a b/a\nindex abc..def 100664\n--- a/a\n+++ b/a\n"
	const hunk = "@@ -1 +1 @@\n-old\n+new\n"
	const good = header + hunk
	for _, tc := range []struct{ entry, reason string }{
		{"diff --cc bad\nindex 123,456..000\n--- a/bad\n+++ b/bad\n@@@ -1 -1 +1 @@@\n++conflict\n", "resolve the conflict"},
		{"diff --combined \"bad\"\n--- a/bad\n+++ b/bad\n", "combined"},
		{"* Unmerged path bad\n", "unmerged"},
		{"--- a/bad\n+++ b/bad\n@@ -1 +1 @@\n-old\n+\xe9\n", "UTF-8"},
		{"diff --git a/bad b/bad\nunexpected metadata\n", "metadata"},
		{"diff --git a/bad b/bad\n--- a/bad\n+++ b/bad\n@@ -1 +1 @@\n-old\n", "truncated"},
	} {
		files, err := ParseReviewPatch(good+tc.entry+good, nil)
		require.NoError(t, err)
		require.Len(t, files, 3)
		require.Equal(t, "bad", files[1].Path())
		require.Contains(t, files[1].MalformedReason, tc.reason)
		for _, i := range []int{0, 2} {
			require.Equal(t, header, files[i].RawHeader)
			require.Len(t, files[i].Hunks, 1)
			require.Equal(t, hunk, files[i].Hunks[0].RawDiff)
			require.Empty(t, files[i].Hunks[0].Lines)
		}
	}
	require.Len(t, ParseUnifiedDiff(good)[0].Hunks[0].Lines, 2)
}

func TestParseUnifiedDiff_PlainDiffUAndSpacesAndNoPrefix(t *testing.T) {
	t.Run("plain_diff_u_with_tab_timestamps_and_spaces", func(t *testing.T) {
		diff := "--- my dir/foo bar.go\t2026-01-01 00:00:00 +0000\n" +
			"+++ my dir/foo bar.go\t2026-01-02 00:00:00 +0000\n" +
			"@@ -1,3 +1,4 @@\n" +
			" package p\n" +
			" \n" +
			"+var X = 1\n" +
			" func F() {}\n"
		parsed := ParseUnifiedDiff(diff)
		require.Len(t, parsed, 1)
		f := parsed[0]
		require.Equal(t, FileModified, f.Kind)
		require.Equal(t, "my dir/foo bar.go", f.OldPath)
		require.Equal(t, "my dir/foo bar.go", f.NewPath)
		require.False(t, f.UnsafeOldPath)
		require.False(t, f.UnsafeNewPath)
		require.Len(t, f.Hunks, 1)
		require.Equal(t, []MatchSpan{{FilePath: "my dir/foo bar.go", StrictInsertAfter: 2}}, f.Hunks[0].EditedOldSpans)
		require.Equal(t, []MatchSpan{{FilePath: "my dir/foo bar.go", StartLine: 3, EndLine: 3}}, f.Hunks[0].EditedNewSpans)
	})

	t.Run("dev_null_with_tab_timestamp", func(t *testing.T) {
		diff := "--- /dev/null\t1970-01-01 00:00:00 +0000\n" +
			"+++ b/new file.go\t2026-01-02 00:00:00 +0000\n" +
			"@@ -0,0 +1,2 @@\n" +
			"+package p\n" +
			"+var X = 1\n"
		parsed := ParseUnifiedDiff(diff)
		require.Len(t, parsed, 1)
		require.Equal(t, FileAdded, parsed[0].Kind)
		require.Equal(t, "", parsed[0].OldPath)
		require.Equal(t, "new file.go", parsed[0].NewPath)
	})

	t.Run("git_diff_no_prefix_literal_a_dir", func(t *testing.T) {
		diff := "diff --git a/foo.go a/foo.go\n" +
			"index 111..222 100644\n" +
			"--- a/foo.go\n" +
			"+++ a/foo.go\n" +
			"@@ -1,2 +1,3 @@\n" +
			" package a\n" +
			"+var X = 1\n" +
			" func F() {}\n"
		parsed := ParseUnifiedDiff(diff)
		require.Len(t, parsed, 1)
		require.Equal(t, "a/foo.go", parsed[0].OldPath, "paired stripping must not corrupt literal a/ dir under --no-prefix")
		require.Equal(t, "a/foo.go", parsed[0].NewPath)
	})

	t.Run("stray_yaml_frontmatter_and_non_adjacent_prose_rejected", func(t *testing.T) {
		cases := []string{
			"---\ntitle: doc\n---\n\nbody\n",
			"--- notes.md\nsome prose in between\n+++ notes.md\n@@ -1,1 +1,1 @@\n-a\n+b\n",
			"--- \nnot a diff\n",
		}
		for _, tc := range cases {
			require.Empty(t, ParseUnifiedDiff(tc), "prose/YAML must yield 0 entries: %q", tc)
		}
	})
}

func TestParseUnifiedDiff_BodyHeaderSafetyShortHunksAndEOFMarkers(t *testing.T) {
	t.Run("body_triple_dash_and_plus_never_hijack_headers", func(t *testing.T) {
		diff := "diff --git a/doc.md b/doc.md\n" +
			"--- a/doc.md\n" +
			"+++ b/doc.md\n" +
			"@@ -1,3 +1,3 @@\n" +
			" title\n" +
			"--- old separator\n" +
			"+++ new separator\n" +
			" end\n"
		parsed := ParseUnifiedDiff(diff)
		require.Len(t, parsed, 1)
		require.Equal(t, "doc.md", parsed[0].NewPath)
		require.Len(t, parsed[0].Hunks, 1)
		require.Len(t, parsed[0].Hunks[0].Lines, 4)
		require.Equal(t, byte('-'), parsed[0].Hunks[0].Lines[1].Kind)
		require.Equal(t, "-- old separator", parsed[0].Hunks[0].Lines[1].Text)
		require.Equal(t, byte('+'), parsed[0].Hunks[0].Lines[2].Kind)
		require.Equal(t, "++ new separator", parsed[0].Hunks[0].Lines[2].Text)
	})

	t.Run("short_hand_edited_hunks_and_bare_blanks_and_trailing_blank", func(t *testing.T) {
		diff := "diff --git a/a.go b/a.go\n" +
			"--- a/a.go\n" +
			"+++ b/a.go\n" +
			"@@ -1,6 +1,7 @@\n" +
			" package a\n" +
			"\n" +
			"+var X = 1\n" +
			"+   \n" +
			" \n"
		parsed := ParseUnifiedDiff(diff)
		require.Len(t, parsed, 1)
		require.Len(t, parsed[0].Hunks, 1)
		lines := parsed[0].Hunks[0].Lines
		require.Len(t, lines, 5)
		require.Equal(t, UnifiedDiffLine{Kind: ' ', Text: "", OldLine: 2, NewLine: 2}, lines[1])
		require.Equal(t, UnifiedDiffLine{Kind: '+', Text: "   ", NewLine: 4}, lines[3], "whitespace-only added line preserved")
		require.Equal(t, UnifiedDiffLine{Kind: ' ', Text: "", OldLine: 3, NewLine: 5}, lines[4], "trailing blank context line preserved")
		require.True(t, parsed[0].Malformed, "a hunk shorter than its header declares is not a complete patch")
		require.True(t, parsed[0].Hunks[0].Malformed)
		require.Equal(t, 3, parsed[0].Hunks[0].OldLinesSeen)
		require.Equal(t, 5, parsed[0].Hunks[0].NewLinesSeen)
	})

	t.Run("crlf_and_locale_agnostic_eof_markers", func(t *testing.T) {
		diff := "diff --git a/x.go b/x.go\r\n" +
			"--- a/x.go\r\n" +
			"+++ b/x.go\r\n" +
			"@@ -1,2 +1,2 @@\r\n" +
			" package x\r\n" +
			"-var A = 1\r\n" +
			"\\ Kein Zeilenumbruch am Dateiende\r\n" +
			"+var A = 2\r\n" +
			"\\ Pas de fin de ligne\r\n"
		parsed := ParseUnifiedDiff(diff)
		require.Len(t, parsed, 1)
		h := parsed[0].Hunks[0]
		require.True(t, h.OldNoNewline)
		require.True(t, h.NewNoNewline)
		require.Equal(t, "package x", h.Lines[0].Text)
		require.Equal(t, "var A = 1", h.Lines[1].Text)
		require.Equal(t, "var A = 2", h.Lines[2].Text)

		// Context-side EOF marker sets both sides.
		ctxDiff := "--- a/y.go\n+++ b/y.go\n@@ -1,2 +1,2 @@\n-old\n+new\n tail\n\\ No newline at end of file\n"
		p2 := ParseUnifiedDiff(ctxDiff)
		require.Len(t, p2, 1)
		require.True(t, p2[0].Hunks[0].OldNoNewline)
		require.True(t, p2[0].Hunks[0].NewNoNewline)
	})

	t.Run("over_16MiB_minified_line_zero_truncation", func(t *testing.T) {
		huge := strings.Repeat("a", 17*1024*1024)
		diff := "diff --git a/min.js b/min.js\n" +
			"--- a/min.js\n" +
			"+++ b/min.js\n" +
			"@@ -1,2 +1,2 @@\n" +
			" " + huge + "\n" +
			"-old\n" +
			"+new\n"
		parsed := ParseUnifiedDiff(diff)
		require.Len(t, parsed, 1)
		require.Len(t, parsed[0].Hunks, 1)
		require.Len(t, parsed[0].Hunks[0].Lines, 3)
		require.Equal(t, len(huge), len(parsed[0].Hunks[0].Lines[0].Text))
		require.Equal(t, "new", parsed[0].Hunks[0].Lines[2].Text)
	})
}

func TestParseUnifiedDiff_UnsafePathDetectionPlatformIndependent(t *testing.T) {
	cases := []struct {
		name      string
		diff      string
		unsafeOld bool
		unsafeNew bool
		skipJoin  bool
	}{
		{
			name:      "posix_abs",
			diff:      "--- /etc/passwd\n+++ /etc/passwd\n@@ -1,1 +1,1 @@\n-a\n+b\n",
			unsafeOld: true, unsafeNew: true, skipJoin: true,
		},
		{
			name:      "leading_space_abs",
			diff:      "diff --git a/x b/x\n--- a/ /etc/passwd\n+++ b/ /etc/passwd\n@@ -1,1 +1,1 @@\n-a\n+b\n",
			unsafeOld: true, unsafeNew: true, skipJoin: true,
		},
		{
			name:      "leading_space_dotdot",
			diff:      "diff --git a/x b/x\n--- a/ ..\n+++ b/ ..\n@@ -1,1 +1,1 @@\n-a\n+b\n",
			unsafeOld: true, unsafeNew: true, skipJoin: true,
		},
		{
			name:      "windows_drive_prefix",
			diff:      "--- C:/Windows/win.ini\n+++ C:/Windows/win.ini\n@@ -1,1 +1,1 @@\n-a\n+b\n",
			unsafeOld: true, unsafeNew: true, skipJoin: true,
		},
		{
			name:      "backslash_traversal",
			diff:      "--- a/a\\..\\..\\secret.go\n+++ b/a\\..\\..\\secret.go\n@@ -1,1 +1,1 @@\n-a\n+b\n",
			unsafeOld: true, unsafeNew: true, skipJoin: true,
		},
		{
			name:      "collapsed_by_path_clean_traversal",
			diff:      "diff --git a/a/b/../../pkg/secret.go b/a/b/../../pkg/secret.go\n--- a/a/b/../../pkg/secret.go\n+++ b/a/b/../../pkg/secret.go\n@@ -1,1 +1,1 @@\n-a\n+b\n",
			unsafeOld: true, unsafeNew: true, skipJoin: true,
		},
		{
			name:      "deleted_collapsed_traversal_skip_graph_join",
			diff:      "diff --git a/a/b/../../pkg/secret.go b/a/b/../../pkg/secret.go\ndeleted file mode 100644\n--- a/a/b/../../pkg/secret.go\n+++ /dev/null\n@@ -1,1 +0,0 @@\n-a\n",
			unsafeOld: true, unsafeNew: false, skipJoin: true,
		},
		{
			name:      "rename_from_unsafe",
			diff:      "diff --git a/old b/new\nrename from a/b/../../pkg/secret.go\nrename to pkg/ok.go\n",
			unsafeOld: true, unsafeNew: false, skipJoin: true,
		},
		{
			name:      "diff_git_fallback_mode_only_unsafe",
			diff:      "diff --git a/a/b/../../pkg/secret.go b/a/b/../../pkg/secret.go\nold mode 100644\nnew mode 100755\n",
			unsafeOld: true, unsafeNew: true, skipJoin: true,
		},
		{
			name:      "nul_byte_in_path",
			diff:      "--- a/foo\x00bar.go\n+++ b/foo\x00bar.go\n@@ -1,1 +1,1 @@\n-a\n+b\n",
			unsafeOld: true, unsafeNew: true, skipJoin: true,
		},
		{
			name:      "safe_normal_path",
			diff:      "diff --git a/pkg/..config/ok.go b/pkg/..config/ok.go\n--- a/pkg/..config/ok.go\n+++ b/pkg/..config/ok.go\n@@ -1,1 +1,1 @@\n-a\n+b\n",
			unsafeOld: false, unsafeNew: false, skipJoin: false,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			parsed := ParseUnifiedDiff(tc.diff)
			require.Len(t, parsed, 1)
			require.Equal(t, tc.unsafeOld, parsed[0].UnsafeOldPath, "UnsafeOldPath")
			require.Equal(t, tc.unsafeNew, parsed[0].UnsafeNewPath, "UnsafeNewPath")
			require.Equal(t, tc.skipJoin, parsed[0].FileChange().SkipGraphJoin, "SkipGraphJoin")
		})
	}
}

func TestMatchSpan_StrictInsertAfterAndPureDeletionAnchor(t *testing.T) {
	// Pure insertion between lines 5 and 6.
	gap := MatchSpan{FilePath: "a.go", StrictInsertAfter: 5}
	require.False(t, gap.Overlaps(1, 5), "neighbor ending at N must not match")
	require.False(t, gap.Overlaps(6, 10), "neighbor starting at N+1 must not match")
	require.False(t, gap.Overlaps(5, 5), "single line at N must not match")
	require.False(t, gap.Overlaps(0, 0), "zero span must not match")
	require.True(t, gap.Overlaps(3, 8), "enclosing span must match")
	require.True(t, gap.Overlaps(5, 6), "minimal enclosing span must match")

	// Pure deletion inside a -U3 hunk emits StrictInsertAfter on EditedNewSpans
	// AND a clean non-inverted anchor DiffHunk{prevNew, prevNew} on ReportHunks.
	diff := "diff --git a/a.go b/a.go\n" +
		"--- a/a.go\n+++ b/a.go\n" +
		"@@ -3,6 +3,4 @@\n" +
		" line3\n" +
		" line4\n" +
		" line5\n" +
		"-del6\n" +
		"-del7\n" +
		" line8\n"
	parsed := ParseUnifiedDiff(diff)
	require.Len(t, parsed, 1)
	h := parsed[0].Hunks[0]
	require.Equal(t, []MatchSpan{{FilePath: "a.go", StartLine: 6, EndLine: 7}}, h.EditedOldSpans)
	require.Equal(t, []MatchSpan{{FilePath: "a.go", StrictInsertAfter: 5}}, h.EditedNewSpans)
	require.Equal(t, []DiffHunk{{FilePath: "a.go", StartLine: 5, EndLine: 5}}, h.ReportHunks)

	// Pure deletion at top of file (line 1) emits anchor {0, 0} on ReportHunks
	// and empty EditedNewSpans.
	topDel := "diff --git a/a.go b/a.go\n" +
		"--- a/a.go\n+++ b/a.go\n" +
		"@@ -1,2 +1,1 @@\n" +
		"-del1\n" +
		" keep2\n"
	pTop := ParseUnifiedDiff(topDel)
	require.Empty(t, pTop[0].Hunks[0].EditedNewSpans)
	require.Equal(t, []DiffHunk{{FilePath: "a.go", StartLine: 0, EndLine: 0}}, pTop[0].Hunks[0].ReportHunks)
}

type countingFileNodesReader struct {
	graph.Reader
	calls map[string]int
}

func (r *countingFileNodesReader) GetFileNodesContext(_ context.Context, file string) []*graph.Node {
	if r.calls == nil {
		r.calls = map[string]int{}
	}
	r.calls[file]++
	return r.GetFileNodes(file)
}

func TestMapDiffSpansContext_MemoizesAndReturnsLookedUpIndexedAndSkipGraphJoin(t *testing.T) {
	g := graph.New()
	g.AddNode(&graph.Node{ID: "repo/a.go::F1", Kind: graph.KindFunction, Name: "F1", FilePath: "repo/a.go", StartLine: 1, EndLine: 5})
	g.AddNode(&graph.Node{ID: "repo/a.go::F2", Kind: graph.KindFunction, Name: "F2", FilePath: "repo/a.go", StartLine: 20, EndLine: 25})
	g.AddNode(&graph.Node{ID: "repo/secret.go::Secret", Kind: graph.KindFunction, Name: "Secret", FilePath: "repo/secret.go", StartLine: 1, EndLine: 5})

	reader := &countingFileNodesReader{Reader: g}
	spans := []MatchSpan{
		{FilePath: "a.go", StartLine: 2, EndLine: 3},
		{FilePath: "a.go", StartLine: 21, EndLine: 22},
		{FilePath: "unindexed.go", StartLine: 1, EndLine: 2},
	}
	reportHunks := []DiffHunk{
		{FilePath: "a.go", StartLine: 2, EndLine: 3},
		{FilePath: "a.go", StartLine: 21, EndLine: 22},
		{FilePath: "unindexed.go", StartLine: 1, EndLine: 2},
	}
	files := []FileChange{
		{Path: "a.go", Kind: FileModified},
		{Path: "unindexed.go", Kind: FileModified},
		{Path: "secret.go", Kind: FileDeleted, SkipGraphJoin: true},
	}

	res, lookedUp, err := MapDiffSpansContext(t.Context(), reader, "repo", spans, reportHunks, files)
	require.NoError(t, err)
	require.Equal(t, 1, reader.calls["repo/a.go"], "multi-hunk file must be queried once")
	require.Equal(t, 1, reader.calls["repo/unindexed.go"])
	require.Equal(t, 0, reader.calls["repo/secret.go"], "SkipGraphJoin must prevent graph query")

	require.True(t, lookedUp["a.go"])
	val, present := lookedUp["unindexed.go"]
	require.True(t, present, "queried-and-absent file must appear in lookedUpIndexed")
	require.False(t, val)
	_, secretPresent := lookedUp["secret.go"]
	require.False(t, secretPresent)

	require.Len(t, res.ChangedSymbols, 2)
	require.Contains(t, res.ChangedFiles, "secret.go", "SkipGraphJoin keeps file visible in ChangedFiles")
}

func TestParseUnifiedDiff_ExistingValidDiffsAreNotMalformed(t *testing.T) {
	cases := map[string]string{
		"plain_diff_u":    "--- my dir/foo bar.go\t2026-01-01\n+++ my dir/foo bar.go\t2026-01-02\n@@ -1,3 +1,4 @@\n package p\n \n+var X = 1\n func F() {}\n",
		"git_diff":        "diff --git a/doc.md b/doc.md\n--- a/doc.md\n+++ b/doc.md\n@@ -1,3 +1,3 @@\n title\n--- old separator\n+++ new separator\n end\n",
		"no_prefix":       "diff --git a/foo.go a/foo.go\nindex 111..222 100644\n--- a/foo.go\n+++ a/foo.go\n@@ -1,2 +1,3 @@\n package a\n+var X = 1\n func F() {}\n",
		"crlf_eof_marker": "diff --git a/x.go b/x.go\r\n--- a/x.go\r\n+++ b/x.go\r\n@@ -1,2 +1,2 @@\r\n package x\r\n-var A = 1\r\n\\ No newline\r\n+var A = 2\r\n\\ No newline\r\n",
		"multi_hunk":      "diff --git a/a.go b/a.go\n--- a/a.go\n+++ b/a.go\n@@ -1,2 +1,2 @@\n-a\n+b\n c\n@@ -10 +10 @@\n-x\n+y\n",
	}
	for name, diff := range cases {
		t.Run(name, func(t *testing.T) {
			parsed := ParseUnifiedDiff(diff)
			require.Len(t, parsed, 1)
			require.False(t, parsed[0].Malformed, "reason: %s", parsed[0].MalformedReason)
			for _, h := range parsed[0].Hunks {
				require.False(t, h.Malformed)
				require.Equal(t, h.OldCount, h.OldLinesSeen)
				require.Equal(t, h.NewCount, h.NewLinesSeen)
			}
		})
	}
}

func TestParseUnifiedDiff_ValidityModeMetadataQuotedAndCopies(t *testing.T) {
	const gitHdr = "diff --git a/a.go b/a.go\n--- a/a.go\n+++ b/a.go\n"

	requireMalformed := func(t *testing.T, diff string) UnifiedFileDiff {
		t.Helper()
		parsed := ParseUnifiedDiff(diff)
		require.NotEmpty(t, parsed, "malformed entry must still be reported")
		for _, f := range parsed {
			if f.Malformed {
				require.NotEmpty(t, f.MalformedReason)
				return f
			}
		}
		require.Failf(t, "expected a malformed entry", "%q", diff)
		return UnifiedFileDiff{}
	}
	requireValid := func(t *testing.T, diff string) []UnifiedFileDiff {
		t.Helper()
		parsed := ParseUnifiedDiff(diff)
		require.NotEmpty(t, parsed)
		for _, f := range parsed {
			require.False(t, f.Malformed, "%q: %s", f.Path(), f.MalformedReason)
		}
		return parsed
	}

	t.Run("invalid_hunk_headers", func(t *testing.T) {
		for _, hdr := range []string{
			"@@ -bad +1,2 @@",
			"@@ -1, +1,1 @@",
			"@@ -0 +1,1 @@",
			"@@ -+1,+1 ++1,+1 @@",
			"@@ -1,1 +1,1 extra @@",
			"@@ -0,0 +0,0 @@",
			"@@@ -1,1 -1,1 +1,2 @@@",
			"@@ -1,1 +1,1 @@@",
		} {
			t.Run(hdr, func(t *testing.T) {
				requireMalformed(t, gitHdr+hdr+"\n-a\n+b\n")
			})
		}
	})

	t.Run("short_hunk_bodies", func(t *testing.T) {
		cases := map[string]string{
			"eof":            gitHdr + "@@ -1,3 +1,3 @@\n a\n-b\n+c\n",
			"next_hunk":      gitHdr + "@@ -1,3 +1,3 @@\n a\n-b\n+c\n@@ -10,1 +10,1 @@\n-x\n+y\n",
			"next_diff_git":  gitHdr + "@@ -1,3 +1,3 @@\n a\n-b\n+c\ndiff --git a/b.go b/b.go\n--- a/b.go\n+++ b/b.go\n@@ -1 +1 @@\n-x\n+y\n",
			"blank_on_added": "diff --git a/n.go b/n.go\nnew file mode 100644\n--- /dev/null\n+++ b/n.go\n@@ -0,0 +1,3 @@\n+package n\n\n+var X = 1\n",
		}
		for name, diff := range cases {
			t.Run(name, func(t *testing.T) {
				f := requireMalformed(t, diff)
				require.NotEmpty(t, f.Hunks)
				require.True(t, f.Hunks[0].Malformed)
			})
		}
	})

	t.Run("over_count_hunk_bodies", func(t *testing.T) {
		f := requireMalformed(t, gitHdr+"@@ -1,1 +1,1 @@\n-a\n+b\n+extra\n")
		require.Greater(t, f.Hunks[0].NewLinesSeen, f.Hunks[0].NewCount)

		mixed := requireMalformed(t, gitHdr+"@@ -1,2 +1,2 @@\n-a\n-b\n-c\n+d\n+e\n+f\n")
		require.Equal(t, 3, mixed.Hunks[0].OldLinesSeen)
		require.Equal(t, 3, mixed.Hunks[0].NewLinesSeen)
		require.True(t, mixed.Hunks[0].Malformed)
	})

	t.Run("headerless_body_lines", func(t *testing.T) {
		requireMalformed(t, gitHdr+"@@ -1 +1 @@\n-a\n+b\n\n+s := v.(string)\n")
		requireMalformed(t, gitHdr+"-a\n+b\n")
	})

	t.Run("zero_hunk_modified_needs_mode_change", func(t *testing.T) {
		for _, diff := range []string{
			"diff --git a/a.go b/a.go\n",
			gitHdr,
			"diff --git a/a.go b/a.go\nold mode 100644\n",
		} {
			f := requireMalformed(t, diff)
			require.False(t, f.ModeChange)
		}
		for _, diff := range []string{
			"diff --git a/a.go b/a.go\nold mode 100644\nnew mode 100755\n",
			"diff --git pkg/a.go pkg/a.go\nold mode 100644\nnew mode 100755\n",
		} {
			parsed := requireValid(t, diff)
			require.True(t, parsed[0].ModeChange)
			require.Equal(t, FileModified, parsed[0].Kind)
		}
	})

	t.Run("added_file_consistency", func(t *testing.T) {
		requireMalformed(t, "diff --git a/n.go b/n.go\nnew file mode 100644\n--- /dev/null\n+++ b/n.go\n@@ -1,1 +1,2 @@\n x\n+y\n")
		requireMalformed(t, "diff --git a/n.go b/n.go\nnew file mode 100644\n--- /dev/null\n+++ b/n.go\n")
	})

	t.Run("unpaired_rename_and_copy", func(t *testing.T) {
		requireMalformed(t, "diff --git a/o.go b/n.go\nrename from o.go\n")
		requireMalformed(t, "diff --git a/o.go b/n.go\ncopy from o.go\n--- a/o.go\n+++ b/n.go\n@@ -1 +1 @@\n-a\n+b\n")
	})

	t.Run("copies", func(t *testing.T) {
		full := requireValid(t, "diff --git a/src.go b/dst.go\nsimilarity index 100%\ncopy from src.go\ncopy to dst.go\n")
		require.Equal(t, FileAdded, full[0].Kind)
		require.True(t, full[0].Copied)
		require.Equal(t, "src.go", full[0].OldPath)
		require.Equal(t, "dst.go", full[0].NewPath)

		partial := requireValid(t, "diff --git a/src.go b/dst.go\nsimilarity index 80%\ncopy from src.go\ncopy to dst.go\nindex 1..2 100644\n--- a/src.go\n+++ b/dst.go\n@@ -1,3 +1,3 @@\n package p\n-var A = 1\n+var B = 2\n func F() {}\n")
		require.Equal(t, FileAdded, partial[0].Kind)
		require.True(t, partial[0].Copied)
		require.Equal(t, "src.go", partial[0].OldPath)
	})

	t.Run("unquoted_distinct_paths_with_spaces", func(t *testing.T) {
		parsed := requireValid(t, "diff --git a/my dir/old.go b/my dir/new.go\nsimilarity index 100%\nrename from my dir/old.go\nrename to my dir/new.go\n")
		require.Equal(t, FileRenamed, parsed[0].Kind)
		require.Equal(t, "my dir/old.go", parsed[0].OldPath)
		require.Equal(t, "my dir/new.go", parsed[0].NewPath)
	})

	t.Run("quoted_non_ascii_paths", func(t *testing.T) {
		bin := requireValid(t, "diff --git \"a/caf\\303\\251.png\" \"b/caf\\303\\251.png\"\nindex 1..2 100644\nBinary files \"a/caf\\303\\251.png\" and \"b/caf\\303\\251.png\" differ\n")
		require.Equal(t, "café.png", bin[0].NewPath)
		require.True(t, bin[0].Binary)

		empty := requireValid(t, "diff --git \"a/caf\\303\\251.txt\" \"b/caf\\303\\251.txt\"\nnew file mode 100644\nindex 0000000..e69de29\n")
		require.Equal(t, FileAdded, empty[0].Kind)
		require.Equal(t, "café.txt", empty[0].NewPath)

		r1 := requireValid(t, "diff --git \"a/caf\\303\\251.go\" b/plain.go\nsimilarity index 100%\nrename from \"caf\\303\\251.go\"\nrename to plain.go\n")
		require.Equal(t, "café.go", r1[0].OldPath)
		require.Equal(t, "plain.go", r1[0].NewPath)

		r2 := requireValid(t, "diff --git a/plain.go \"b/caf\\303\\251.go\"\nsimilarity index 100%\nrename from plain.go\nrename to \"caf\\303\\251.go\"\n")
		require.Equal(t, "plain.go", r2[0].OldPath)
		require.Equal(t, "café.go", r2[0].NewPath)

		hunked := requireValid(t, "diff --git \"a/caf\\303\\251.go\" \"b/caf\\303\\251.go\"\n--- \"a/caf\\303\\251.go\"\n+++ \"b/caf\\303\\251.go\"\n@@ -1 +1 @@\n-a\n+b\n")
		require.Equal(t, "café.go", hunked[0].NewPath)
	})

	t.Run("malformed_quoted_paths", func(t *testing.T) {
		for _, diff := range []string{
			"diff --git \"a/x\\456.go\" \"b/x\\456.go\"\nnew file mode 100644\n",
			"diff --git \"a/x\\999.go\" \"b/x\\999.go\"\nnew file mode 100644\n",
			"diff --git \"a/unterminated b/x.go\nnew file mode 100644\n",
			"diff --git a/x.go b/x.go\n--- \"a/unterminated\n+++ b/x.go\n@@ -1 +1 @@\n-a\n+b\n",
			"diff --git a/x.go b/x.go\n--- \"a/x\\q.go\"\n+++ b/x.go\n@@ -1 +1 @@\n-a\n+b\n",
		} {
			requireMalformed(t, diff)
		}
		trav := ParseUnifiedDiff("diff --git \"a/\\056\\056/evil.go\" \"b/\\056\\056/evil.go\"\n--- \"a/\\056\\056/evil.go\"\n+++ \"b/\\056\\056/evil.go\"\n@@ -1 +1 @@\n-a\n+b\n")
		require.Len(t, trav, 1)
		require.True(t, trav[0].UnsafeNewPath, "octal-escaped traversal must be checked after decoding")
	})

	t.Run("empty_header_paths", func(t *testing.T) {
		requireMalformed(t, "diff --git a/x.go b/x.go\n--- \n+++ b/x.go\n@@ -1 +1 @@\n-a\n+b\n")
		requireMalformed(t, "diff --git a/x.go b/x.go\nrename from \nrename to y.go\n")
	})

	t.Run("invalid_diff_git_header", func(t *testing.T) {
		requireMalformed(t, "diff --git broken\n--- a/x.go\n+++ b/x.go\n@@ -1 +1 @@\n-a\n+b\n")
	})

	t.Run("valid_metadata_only_and_mail_formats", func(t *testing.T) {
		added := requireValid(t, "diff --git a/e.txt b/e.txt\nnew file mode 100644\nindex 0000000..e69de29\n")
		require.Equal(t, FileAdded, added[0].Kind)
		deleted := requireValid(t, "diff --git a/e.txt b/e.txt\ndeleted file mode 100644\nindex e69de29..0000000\n")
		require.Equal(t, FileDeleted, deleted[0].Kind)
		renamed := requireValid(t, "diff --git a/o.go b/n.go\nsimilarity index 100%\nrename from o.go\nrename to n.go\n")
		require.Equal(t, FileRenamed, renamed[0].Kind)

		formatPatch := "From 0123456789abcdef0123456789abcdef01234567 Mon Sep 17 00:00:00 2001\n" +
			"From: Dev <dev@example.com>\nSubject: [PATCH 1/2] one\n\n- bullet in message\n---\n a.go | 2 +-\n 1 file changed\n\n" +
			gitHdr + "@@ -1 +1 @@\n-a\n+b\n-- \n2.43.0\n\n" +
			"From 89abcdef0123456789abcdef0123456789abcdef Mon Sep 17 00:00:00 2001\n" +
			"From: Dev <dev@example.com>\nSubject: [PATCH 2/2] two\n\n+1 to this idea\n---\n" +
			"diff --git a/b.go b/b.go\n--- a/b.go\n+++ b/b.go\n@@ -1 +1 @@\n-x\n+y\n-- \n2.43.0\n"
		require.Len(t, requireValid(t, formatPatch), 2)

		noSig := "From 0123456789abcdef0123456789abcdef01234567 Mon Sep 17 00:00:00 2001\nSubject: one\n\n" +
			gitHdr + "@@ -1 +1 @@\n-a\n+b\n" +
			"From 89abcdef0123456789abcdef0123456789abcdef Mon Sep 17 00:00:00 2001\nSubject: two\n\n- unindented bullet\n---\n" +
			"diff --git a/b.go b/b.go\n--- a/b.go\n+++ b/b.go\n@@ -1 +1 @@\n-x\n+y\n"
		require.Len(t, requireValid(t, noSig), 2)

		logP := "commit 0123456789abcdef0123456789abcdef01234567\nAuthor: Dev <dev@example.com>\nDate:   Mon Jan 1 00:00:00 2026 +0000\n\n    - indented message\n\n" +
			gitHdr + "@@ -1 +1 @@\n-a\n+b\n\n" +
			"commit 89abcdef0123456789abcdef0123456789abcdef\nAuthor: Dev <dev@example.com>\nDate:   Mon Jan 1 00:00:00 2026 +0000\n\n    + another\n\n" +
			"diff --git a/b.go b/b.go\n--- a/b.go\n+++ b/b.go\n@@ -1 +1 @@\n-x\n+y\n"
		require.Len(t, requireValid(t, logP), 2)
	})
}
