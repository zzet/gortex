package mcp

import (
	"bytes"
	"encoding/json"
	"strconv"
	"strings"

	wire "github.com/gortexhq/gcx-go"
	toon "github.com/toon-format/toon-go"
)

// The pager fits the final encoding, not an estimate of the JSON shape.
// Generic response trimmers must never move a committed cursor past lost rows.
func encodePatch(page patchPage, gcx, asTOON bool) ([]byte, error) {
	if gcx {
		return encodePatchGCX(page)
	}
	data, err := json.Marshal(page)
	if err != nil || !asTOON {
		return data, err
	}
	// As in returnTOON, JSON tags define field names in both formats.
	var value any
	if err := json.Unmarshal(data, &value); err != nil {
		return nil, err
	}
	return toon.Marshal(value)
}

// GCX1 strips every carriage return, including bare CRs inside a line.
// Label affected records and quote their text fields as JSON strings so
// ordinary patches stay readable and no source byte is lost.
func patchGCXText(text string, quoted bool) string {
	if !quoted {
		return text
	}
	data, _ := json.Marshal(text)
	return string(data)
}

func encodePatchGCX(page patchPage) ([]byte, error) {
	var buf bytes.Buffer
	p := page.Patch
	meta := []string{
		"changeset_id", page.ChangesetID, "scope", page.Scope, "graph", page.Graph.Status,
		"complete", strconv.FormatBool(p.Complete), "unavailable_files", strconv.Itoa(p.UnavailableFiles),
		"total_files", strconv.Itoa(p.TotalFiles), "returned_files", strconv.Itoa(p.ReturnedFiles),
		"total_hunks", strconv.Itoa(p.TotalHunks), "returned_hunks", strconv.Itoa(p.ReturnedHunks),
	}
	if page.Graph.Complete != nil {
		meta = append(meta, "graph_complete", strconv.FormatBool(*page.Graph.Complete))
		if len(page.Graph.Reasons) > 0 {
			meta = append(meta, "graph_reasons", strings.Join(page.Graph.Reasons, ","))
		}
	}
	if page.UntrackedExcluded {
		meta = append(meta, "untracked_excluded", "true")
	}
	if page.NextCursor != "" {
		meta = append(meta, "next_cursor", page.NextCursor)
	}
	files := newGCX(&buf, "review_patch.files", []string{
		"file_index", "file", "old_path", "kind", "binary", "submodule", "copied", "mode_change",
		"unavailable_reason", "header_on_previous_page", "partial", "offset", "total_bytes", "json_quoted", "header",
	}, meta...)
	for _, file := range p.Files {
		var offset, total int
		if file.patchFragment != nil {
			offset, total = file.Offset, file.TotalBytes
		}
		quote := strings.Contains(file.Header, "\r") || strings.Contains(file.File, "\r") || strings.Contains(file.OldPath, "\r")
		if err := files.WriteRow(file.FileIndex, patchGCXText(file.File, quote), patchGCXText(file.OldPath, quote),
			string(file.Kind), file.Binary, file.Submodule, file.Copied, file.ModeChange, file.UnavailableReason, file.HeaderOnPreviousPage,
			file.patchFragment != nil, offset, total, quote, patchGCXText(file.Header, quote)); err != nil {
			return nil, err
		}
	}
	if err := files.Close(); err != nil {
		return nil, err
	}
	for _, file := range p.Files {
		for _, hunk := range file.Hunks {
			if err := writePatchHunk(&buf, file.FileIndex, hunk); err != nil {
				return nil, err
			}
		}
	}
	if page.Graph.Complete == nil {
		return buf.Bytes(), nil
	}
	// IDs can contain spaces and commas. Keep them out of GCX header tokens.
	var symbols *wire.Encoder
	for _, file := range p.Files {
		for _, hunk := range file.Hunks {
			for _, id := range hunk.Symbols {
				if symbols == nil {
					symbols = newGCX(&buf, "review_patch.symbols", []string{"hunk_id", "symbol", "json_quoted"})
				}
				quote := strings.Contains(id, "\r")
				if err := symbols.WriteRow(hunk.ID, patchGCXText(id, quote), quote); err != nil {
					return nil, err
				}
			}
		}
	}
	if symbols != nil {
		if err := symbols.Close(); err != nil {
			return nil, err
		}
	}
	return buf.Bytes(), nil
}

func writePatchHunk(buf *bytes.Buffer, fileIndex int, h patchHunk) error {
	meta := []string{"file_index", strconv.Itoa(fileIndex), "hunk_id", h.ID,
		"old_start", strconv.Itoa(h.Old.Start), "old_count", strconv.Itoa(h.Old.Count),
		"new_start", strconv.Itoa(h.New.Start), "new_count", strconv.Itoa(h.New.Count),
		"ends_with_lf", strconv.FormatBool(strings.HasSuffix(h.Diff, "\n"))}
	if h.Symbols != nil {
		meta = append(meta, "symbol_count", strconv.Itoa(len(h.Symbols)))
	}
	offset := 0
	if h.patchFragment != nil {
		offset = h.Offset
		meta = append(meta, "partial", "true", "offset", strconv.Itoa(offset), "total_bytes", strconv.Itoa(h.TotalBytes))
	}
	quote := strings.Contains(h.Diff, "\r")
	if quote {
		meta = append(meta, "json_quoted", "true")
	}
	// Leading byte positions keep arbitrary continuation text (including a
	// literal GCX header or comment) inside a data row. Only strip the LF.
	rows := newGCX(buf, "review_patch.hunk", []string{"byte", "diff"}, meta...)
	for line := range strings.SplitAfterSeq(h.Diff, "\n") {
		if line == "" {
			continue
		}
		if err := rows.WriteRow(offset, patchGCXText(strings.TrimSuffix(line, "\n"), quote)); err != nil {
			return err
		}
		offset += len(line)
	}
	return rows.Close()
}
