//go:build !gortex_mcp_sharded || gortex_mcp_shard2

package mcp

import (
	"encoding/json"
	"fmt"
	"strconv"
	"strings"
	"testing"
	"unicode/utf8"

	wire "github.com/gortexhq/gcx-go"
	"github.com/stretchr/testify/require"
	toon "github.com/toon-format/toon-go"

	"github.com/zzet/gortex/internal/graphview"
)

func readPatchText(t *testing.T, args map[string]any, wantError bool) string {
	t.Helper()
	res, err := (&Server{}).handleReviewPatch(t.Context(), makeReq("review_patch", args))
	require.NoError(t, err)
	require.Equal(t, wantError, res.IsError, toolText(res))
	return toolText(res)
}

func TestReviewPatchCanonicalSelection(t *testing.T) {
	const header = "--- a/src/partial.rs\n+++ b/src/partial.rs\n"
	const first = "@@ -48 +48 @@ fn apply\n-guard();\n+check();\n"
	const second = "@@ -104 +104 @@ fn apply\n-guard();\n+check();\n"
	const third = "@@ -143 +143 @@\n-fn apply(charge, conditional, screen) {}\n+fn apply(cost, condition, screen) {}\n"
	const rename = "diff --git a/docs/before.md b/notes/after.md\nsimilarity index 100%\nrename from docs/before.md\nrename to notes/after.md\n"
	const raw = header + first + second + third + rename + "--- a/src/sub/app.cfg\n+++ b/src/sub/app.cfg\n@@ -1 +1 @@\n-# old\n+# new\n"
	call := func(args map[string]any) patchPage {
		t.Helper()
		args["diff"] = raw
		args["format"] = "json"
		var p patchPage
		require.NoError(t, json.Unmarshal([]byte(readPatchText(t, args, false)), &p))
		require.True(t, p.Patch.Complete)
		require.Empty(t, p.NextCursor)
		return p
	}
	all := call(map[string]any{})
	require.Equal(t, 3, all.Patch.TotalFiles)
	require.Equal(t, 4, all.Patch.TotalHunks)
	require.Equal(t, "not_requested", all.Graph.Status)
	f := all.Patch.Files[0]
	require.Equal(t, header, f.Header)
	require.Len(t, f.Hunks, 3)
	for i, diff := range []string{first, second, third} {
		require.Equal(t, diff, f.Hunks[i].Diff)
		require.NotEmpty(t, f.Hunks[i].ID)
	}
	require.NotEqual(t, f.Hunks[0].ID, f.Hunks[1].ID)
	require.Equal(t, 104, f.Hunks[1].Old.Start)
	require.Equal(t, 1, f.Hunks[1].New.Count)
	only := call(map[string]any{"paths": []any{"src/*.rs"}, "hunk_ids": []string{f.Hunks[1].ID, f.Hunks[1].ID, all.Patch.Files[2].Hunks[0].ID}})
	require.Equal(t, all.ChangesetID, only.ChangesetID)
	require.Equal(t, 1, only.Patch.TotalHunks)
	require.Len(t, only.Patch.Files, 1)
	require.Equal(t, f.Hunks[1:2], only.Patch.Files[0].Hunks)
	for _, selector := range []string{"docs/before.md", "notes/**", "**/after.md"} {
		page := call(map[string]any{"paths": []string{selector}})
		require.Equal(t, 1, page.Patch.ReturnedFiles)
		require.Zero(t, page.Patch.TotalHunks)
		require.Equal(t, rename, page.Patch.Files[0].Header)
		require.Equal(t, "docs/before.md", page.Patch.Files[0].OldPath)
	}
	excluded := call(map[string]any{"paths": []string{"docs/**", "src/**"}, "exclude_paths": []string{"notes/**", "**/sub/**"}})
	require.Equal(t, []patchFile{f}, excluded.Patch.Files)
	for _, pattern := range []string{"src", "src/*", "*.cfg"} {
		p := call(map[string]any{"paths": []string{pattern}})
		require.Contains(t, p.Patch.Files, all.Patch.Files[2], pattern)
	}
	byBase := call(map[string]any{"exclude_paths": []string{"*.cfg", "docs"}})
	require.Equal(t, []patchFile{f}, byBase.Patch.Files)
	empty := call(map[string]any{"paths": []string{"*.missing"}})
	require.Empty(t, empty.Patch.Files)
	require.Zero(t, empty.Patch.TotalFiles)
	for _, bad := range []map[string]any{
		{"paths": []string{"../outside"}}, {"paths": []string{"/abs"}}, {"paths": []string{"C:/repo"}},
		{"paths": []string{"bad["}}, {"exclude_paths": []any{12}}, {"hunk_ids": []string{"h_stale"}},
		{"cursor": "malformed"}, {"cursor": encodeResumeCursor(2, "unrelated")}, {"max_bytes": 1},
	} {
		bad["diff"] = raw
		readPatchText(t, bad, true)
	}
}

func TestReviewPatchWholeHunksAndCursorBinding(t *testing.T) {
	const header = "--- a/only.txt\n+++ b/only.txt\n"
	var hunks []string
	for i := 1; i < 20; i += 2 {
		hunks = append(hunks, fmt.Sprintf("@@ -%d +%d @@\n-old\n+%s\n", i, i, strings.Repeat("x", 220)))
	}
	raw := header + strings.Join(hunks, "")
	args := map[string]any{"diff": raw, "paths": []string{"*.txt", "only.txt"}, "format": "json", "max_bytes": 1300}
	var got []string
	for i := 0; i < len(hunks); i++ {
		var p patchPage
		body := readPatchText(t, args, false)
		require.LessOrEqual(t, len(body), 1300)
		require.NoError(t, json.Unmarshal([]byte(body), &p))
		require.Equal(t, len(hunks), p.Patch.TotalHunks)
		require.Equal(t, 1, p.Patch.ReturnedFiles)
		require.Equal(t, header, p.Patch.Files[0].Header)
		require.Positive(t, p.Patch.ReturnedHunks)
		require.Len(t, p.Patch.Files[0].Hunks, p.Patch.ReturnedHunks)
		for _, hunk := range p.Patch.Files[0].Hunks {
			got = append(got, hunk.Diff)
		}
		if i == 0 {
			require.NotEmpty(t, p.NextCursor)
			for _, bad := range []map[string]any{
				{"diff": strings.Replace(raw, "old", "OLD", 1), "paths": args["paths"]},
				{"diff": raw, "paths": []string{"only.txt"}},
				{"diff": raw, "paths": args["paths"], "exclude_paths": []string{"*.md"}},
			} {
				bad["cursor"] = p.NextCursor
				require.Contains(t, readPatchText(t, bad, true), "cursor")
			}
			args["paths"] = []any{"only.txt", "*.txt", "*.txt"}
		}
		require.Equal(t, p.NextCursor == "", p.Patch.Complete)
		if p.Patch.Complete {
			break
		}
		args["cursor"] = p.NextCursor
	}
	require.Equal(t, hunks, got)
}

// Read through all three encodings on one cursor chain. The test reconstructs
// the source text from the wire, not from parsed spans or a second encoder.
func TestReviewPatchRoutedWireContinuation(t *testing.T) {
	const header = "--- a/long.txt\r\n+++ b/long.txt\r\n"
	hunk := "@@ -1 +1 @@ heading\r\n-old \t\r\n+" + strings.Repeat("λ<&>\t", 1700) + "\r\n\\ No newline at end of file\r\n"
	srv := &Server{}
	view := &requestView{rider: &graphview.ViewRider{RequestedView: "worktree:test", ActualView: "worktree:test", CheckoutID: "test", Exact: true}}
	ctx := withRequestView(t.Context(), view)
	var reconstructed strings.Builder
	var cursor, id string
	for i := 0; i < 60; i++ {
		format := []string{"json", "gcx", "toon"}[i%3]
		args := map[string]any{"diff": header + hunk, "format": format, "max_tokens": 600, "max_bytes": 1800 + i*25}
		if cursor != "" {
			args["cursor"] = cursor
		}
		req := makeReq("review_patch", args)
		res, err := srv.handleReviewPatch(ctx, req)
		require.NoError(t, err)
		res = srv.attachViewRider(ctx, res)
		res = srv.fitToolFreshnessBudgetForServer(ctx, req, res)
		body := toolText(res)
		require.False(t, res.IsError, body)
		require.LessOrEqual(t, len(body), min(tokensToBytes(600), 1800+i*25))
		require.True(t, utf8.ValidString(body))
		var chunk, next, hid string
		var off, total, finished int
		var complete bool
		if format == "gcx" {
			prefix, section, ok := strings.Cut(body, "\nGCX1 ")
			require.True(t, ok, body)
			dec := wire.NewDecoder(strings.NewReader(prefix + "\n"))
			meta, err := dec.Header()
			require.NoError(t, err)
			require.Equal(t, "test", meta.Meta["checkout_id"])
			files, err := dec.All()
			require.NoError(t, err)
			decode := func(text, quoted string) string {
				if quoted == "true" {
					var raw string
					require.NoError(t, json.Unmarshal([]byte(text), &raw))
					return raw
				}
				return text
			}
			require.Equal(t, header, decode(files[0]["header"], files[0]["json_quoted"]))
			next = meta.Meta["next_cursor"]
			complete = meta.Meta["complete"] == "true"
			finished, err = strconv.Atoi(meta.Meta["returned_hunks"])
			require.NoError(t, err)
			dec = wire.NewDecoder(strings.NewReader("GCX1 " + section))
			h, err := dec.Header()
			require.NoError(t, err)
			hid = h.Meta["hunk_id"]
			off, err = strconv.Atoi(h.Meta["offset"])
			require.NoError(t, err)
			total, err = strconv.Atoi(h.Meta["total_bytes"])
			require.NoError(t, err)
			rows, err := dec.All()
			require.NoError(t, err)
			for j, row := range rows {
				chunk += decode(row["diff"], h.Meta["json_quoted"])
				if j < len(rows)-1 || h.Meta["ends_with_lf"] == "true" {
					chunk += "\n"
				}
			}
		} else {
			data := []byte(body)
			if format == "toon" {
				doc, err := toon.Decode(data, toon.WithStrictMode(true))
				require.NoError(t, err)
				data, err = json.Marshal(doc)
				require.NoError(t, err)
			}
			var p struct {
				Next  string `json:"next_cursor"`
				Patch struct {
					Complete bool `json:"complete"`
					Finished int  `json:"returned_hunks"`
					Files    []struct {
						Header string `json:"header"`
						Hunks  []struct {
							ID      string `json:"hunk_id"`
							Partial bool   `json:"partial"`
							Offset  int    `json:"offset"`
							Total   int    `json:"total_bytes"`
							Diff    string `json:"diff"`
						} `json:"hunks"`
					} `json:"files"`
				} `json:"patch"`
			}
			require.NoError(t, json.Unmarshal(data, &p))
			require.Len(t, p.Patch.Files, 1)
			require.Equal(t, header, p.Patch.Files[0].Header)
			require.Len(t, p.Patch.Files[0].Hunks, 1)
			h := p.Patch.Files[0].Hunks[0]
			require.True(t, h.Partial)
			off, total, chunk, hid = h.Offset, h.Total, h.Diff, h.ID
			next, finished, complete = p.Next, p.Patch.Finished, p.Patch.Complete
		}
		if i == 0 {
			id = hid
			require.NotEmpty(t, id)
		}
		require.Equal(t, id, hid)
		require.Equal(t, len(hunk), total)
		require.Equal(t, reconstructed.Len(), off)
		require.NotEmpty(t, chunk)
		reconstructed.WriteString(chunk)
		if complete {
			require.Empty(t, next)
			require.Equal(t, 1, finished)
			break
		}
		require.Zero(t, finished)
		require.NotEmpty(t, next)
		require.NotEqual(t, cursor, next)
		cursor = next
	}
	require.Equal(t, hunk, reconstructed.String())
}

func TestReviewPatchOversizedHeaderAndFileOnlyEntries(t *testing.T) {
	// A long diff -u timestamp and a short path make the header itself the
	// oversized item, not the file identity needed on each page.
	header := "--- a/readme\t" + strings.Repeat("1", 3000) + "\n+++ b/readme\t2\n"
	const hunk = "@@ -1 +1 @@\n-hello\n+world\n"
	const modeOnly = "diff --git a/build b/build\nold mode 100644\nnew mode 100755\n"
	const binary = "diff --git a/img b/img\nindex 1111111..2222222 100644\nBinary files a/img and b/img differ\n"
	args := map[string]any{"diff": header + hunk + modeOnly + binary, "format": "json", "max_bytes": 990}
	var got strings.Builder
	var finished int
	for i := 0; i < 20; i++ {
		body := readPatchText(t, args, false)
		require.LessOrEqual(t, len(body), 990)
		var p struct {
			Next  string `json:"next_cursor"`
			Patch struct {
				Complete      bool
				TotalFiles    int `json:"total_files"`
				TotalHunks    int `json:"total_hunks"`
				ReturnedHunks int `json:"returned_hunks"`
				Files         []struct {
					Header, File    string
					Partial, Binary bool
					Mode            bool `json:"mode_change"`
					Offset          int
					Total           int `json:"total_bytes"`
					Hunks           []struct{ Diff string }
				}
			}
		}
		require.NoError(t, json.Unmarshal([]byte(body), &p))
		require.Equal(t, 3, p.Patch.TotalFiles)
		require.Equal(t, 1, p.Patch.TotalHunks)
		finished += p.Patch.ReturnedHunks
		for _, file := range p.Patch.Files {
			if file.Partial {
				require.Equal(t, got.Len(), file.Offset)
				require.Equal(t, len(header), file.Total)
			}
			if file.File == "build" {
				require.True(t, file.Mode)
				require.Empty(t, file.Hunks)
			}
			if file.File == "img" {
				require.True(t, file.Binary)
				require.Empty(t, file.Hunks)
			}
			got.WriteString(file.Header)
			for _, h := range file.Hunks {
				got.WriteString(h.Diff)
			}
		}
		if p.Patch.Complete {
			require.Empty(t, p.Next)
			break
		}
		require.NotEmpty(t, p.Next)
		args["cursor"] = p.Next
	}
	require.Equal(t, 1, finished)
	require.Equal(t, header+hunk+modeOnly+binary, got.String())
}

func TestReviewPatchLateRiderNeverCutsCommittedPage(t *testing.T) {
	const raw = "--- a/test\n+++ b/test\n@@ -1 +1 @@\n-removed\n+added\n"
	for _, format := range []string{"json", "gcx"} {
		srv := &Server{}
		req := makeReq("review_patch", map[string]any{"diff": raw, "format": format, "max_bytes": 1500})
		res, err := srv.handleReviewPatch(t.Context(), req)
		require.NoError(t, err)
		require.False(t, res.IsError, toolText(res))
		ctx := withRequestView(t.Context(), &requestView{rider: &graphview.ViewRider{RequestedView: "auto", ActualView: strings.Repeat("v", 1500), Exact: true}})
		res = srv.fitToolFreshnessBudgetForServer(ctx, req, srv.attachViewRider(ctx, res))
		require.True(t, res.IsError, "late %s trimming must not report a complete patch with missing data", format)
		require.Contains(t, toolText(res), "budget")
	}
}

func TestReviewPatchUnavailableCoverageAndFilters(t *testing.T) {
	const header = "diff --git a/lib/item.go b/lib/item.go\n--- a/lib/item.go\n+++ b/lib/item.go\n"
	const bad = "diff --git a/broken b/broken\nunknown file annotation\n"
	hunk := "@@ -1 +1 @@\n-old\n+" + strings.Repeat("z", 580) + "\n"
	raw := header + hunk + bad + header + hunk
	call := func(args map[string]any) patchPage {
		t.Helper()
		args["diff"] = raw
		args["format"] = "json"
		var p patchPage
		require.NoError(t, json.Unmarshal([]byte(readPatchText(t, args, false)), &p))
		return p
	}
	full := call(map[string]any{})
	require.Empty(t, full.NextCursor)
	require.False(t, full.Patch.Complete)
	require.Equal(t, 1, full.Patch.UnavailableFiles)
	require.Equal(t, 3, full.Patch.TotalFiles)
	require.Equal(t, 2, full.Patch.TotalHunks)
	require.Len(t, full.Patch.Files, 3)
	middle := full.Patch.Files[1]
	require.Equal(t, "broken", middle.File)
	require.Contains(t, middle.UnavailableReason, "metadata")
	require.Empty(t, middle.Header)
	require.Empty(t, middle.Hunks)
	readable := []patchFile{full.Patch.Files[0], full.Patch.Files[2]}
	require.Equal(t, 2, readable[1].FileIndex)
	require.NotEqual(t, readable[0].Hunks[0].ID, readable[1].Hunks[0].ID)
	for _, args := range []map[string]any{
		{"paths": []string{"*.go"}}, {"exclude_paths": []string{"broken"}},
		{"hunk_ids": []string{readable[0].Hunks[0].ID, readable[1].Hunks[0].ID}},
	} {
		filtered := call(args)
		require.True(t, filtered.Patch.Complete)
		require.Zero(t, filtered.Patch.UnavailableFiles)
		require.Equal(t, readable, filtered.Patch.Files)
	}
	// Resume immediately before an entry that carries no raw bytes.
	first := call(map[string]any{"max_bytes": 1310})
	require.Len(t, first.Patch.Files, 1)
	require.Equal(t, readable[0], first.Patch.Files[0])
	require.NotEmpty(t, first.NextCursor)
	last := call(map[string]any{"cursor": first.NextCursor})
	require.Equal(t, full.Patch.Files[1:], last.Patch.Files)
	require.Empty(t, last.NextCursor)
	require.False(t, last.Patch.Complete)
	for _, format := range []string{"gcx", "toon"} {
		text := readPatchText(t, map[string]any{"diff": raw, "format": format}, false)
		for _, want := range []string{"broken", "unavailable_reason", "unavailable_files", "unsupported diff metadata", readable[1].Hunks[0].ID} {
			require.Contains(t, text, want)
		}
		require.NotContains(t, text, "unknown file annotation")
	}
}

func TestReviewPatchPreambleGuidance(t *testing.T) {
	for _, prefix := range []string{"commit 123\nAuthor: A\n\n", "From 123 Mon Sep 17 00:00:00 2001\nSubject: [PATCH] body\n\n"} {
		msg := readPatchText(t, map[string]any{"diff": prefix + "diff --git a/a b/a\nold mode 100644\nnew mode 100755\n"}, true)
		require.Contains(t, msg, "diff --git")
		require.Contains(t, msg, "---")
	}
}
