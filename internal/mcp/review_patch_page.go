package mcp

import (
	"errors"
	"strings"
	"unicode/utf8"

	"github.com/zzet/gortex/internal/analysis"
)

type patchPage struct {
	ChangesetID       string        `json:"changeset_id"`
	Scope             string        `json:"scope"`
	UntrackedExcluded bool          `json:"untracked_excluded,omitempty"`
	Patch             patchCoverage `json:"patch"`
	Graph             patchGraph    `json:"graph"`
	NextCursor        string        `json:"next_cursor,omitempty"`
}
type patchCoverage struct {
	Complete         bool        `json:"complete"`
	TotalFiles       int         `json:"total_files"`
	UnavailableFiles int         `json:"unavailable_files"`
	ReturnedFiles    int         `json:"returned_files"`
	TotalHunks       int         `json:"total_hunks"`
	ReturnedHunks    int         `json:"returned_hunks"`
	Files            []patchFile `json:"files"`
}
type patchFile struct {
	FileIndex            int                     `json:"file_index"`
	File                 string                  `json:"file"`
	OldPath              string                  `json:"old_path,omitempty"`
	Kind                 analysis.FileChangeKind `json:"kind"`
	Binary               bool                    `json:"binary,omitempty"`
	Submodule            bool                    `json:"submodule,omitempty"`
	Copied               bool                    `json:"copied,omitempty"`
	ModeChange           bool                    `json:"mode_change,omitempty"`
	UnavailableReason    string                  `json:"unavailable_reason,omitempty"`
	Header               string                  `json:"header"`
	HeaderOnPreviousPage bool                    `json:"header_on_previous_page,omitempty"`
	*patchFragment
	Hunks []patchHunk `json:"hunks"`
}
type patchHunk struct {
	ID      string     `json:"hunk_id"`
	Old     patchRange `json:"old"`
	New     patchRange `json:"new"`
	Diff    string     `json:"diff"`
	Symbols []string   `json:"symbols,omitzero"`
	*patchFragment
}
type patchRange struct {
	Start int `json:"start"`
	Count int `json:"count"`
}
type patchFragment struct {
	Partial    bool `json:"partial"`
	Offset     int  `json:"offset"`
	TotalBytes int  `json:"total_bytes"`
}

// page materializes only [start,end). The cursor, coverage and bytes always
// come from the same window, including when a page ends inside a single line.
func (s patchStream) page(start, end patchPosition, omitHeader bool) patchPage {
	page := patchPage{ChangesetID: s.id, Scope: s.scope, UntrackedExcluded: s.scope == "unstaged" || s.scope == "all", NextCursor: s.cursor(end)}
	page.Graph = s.graph
	if page.Graph.Status == "" {
		page.Graph.Status = "not_requested"
	}
	p := &page.Patch
	// End of pagination is not proof that all selected text was readable.
	p.UnavailableFiles = s.unavailable
	p.Complete = page.NextCursor == "" && s.unavailable == 0
	p.TotalFiles, p.TotalHunks = s.files, s.hunks
	p.Files = []patchFile{}
	var f *patchFile
	for i := start.item; i < end.item || (i == end.item && end.offset > 0); i++ {
		item := s.items[i]
		if f == nil || f.FileIndex != item.index {
			src := item.file
			p.Files = append(p.Files, patchFile{
				FileIndex: item.index, File: src.Path(), Kind: src.Kind, Binary: src.Binary,
				Submodule: src.IsSubmodule, ModeChange: src.ModeChange, Copied: src.Copied,
				UnavailableReason: src.MalformedReason, Hunks: []patchHunk{},
			})
			f = &p.Files[len(p.Files)-1]
			if src.OldPath != f.File {
				f.OldPath = src.OldPath
			}
			if item.hunk != nil {
				// Repeat the header for a file spanning pages unless the header
				// itself prevents even one rune of the next hunk from fitting.
				if omitHeader {
					f.HeaderOnPreviousPage = true
				} else {
					f.Header = src.RawHeader
				}
			}
		}
		text := item.text()
		from, to := 0, len(text)
		if i == start.item {
			from = start.offset
		}
		if i == end.item {
			to = end.offset
		}
		var frag *patchFragment
		if from != 0 || to != len(text) {
			frag = &patchFragment{true, from, len(text)}
		}
		if h := item.hunk; h != nil {
			row := patchHunk{ID: item.id, Old: patchRange{h.OldStart, h.OldCount}, New: patchRange{h.NewStart, h.NewCount}, Diff: text[from:to], patchFragment: frag}
			if s.omitSymbols {
				page.Graph.incomplete("annotations_omitted")
			} else if s.includeSymbols {
				row.Symbols = item.symbols
				if row.Symbols == nil {
					row.Symbols = []string{}
				}
			}
			f.Hunks = append(f.Hunks, row)
			if to == len(text) {
				p.ReturnedHunks++
			}
		} else {
			f.Header, f.patchFragment = text[from:to], frag
		}
	}
	p.ReturnedFiles = len(p.Files)
	return page
}

// Try the full window first: the last page loses its cursor and can be
// smaller than the preceding prefix. Search only when the actual wire bytes
// exceed the cap, never marshal a growing prefix after every added hunk.
func fitPatchPrefix(limit, budget int, render func(int) ([]byte, error)) ([]byte, int, error) {
	var best []byte
	lo, hi := 0, limit
	for n := hi; lo < hi; n = lo + (hi-lo+1)/2 {
		body, err := render(n)
		if err != nil {
			return nil, 0, err
		}
		if len(body) <= budget {
			best, lo = body, n
		} else {
			hi = n - 1
		}
	}
	return best, lo, nil
}

func (s patchStream) render(start patchPosition, budget int, encode func(patchPage) ([]byte, error)) ([]byte, error) {
	end := patchPosition{item: len(s.items)}
	if budget == 0 {
		return encode(s.page(start, end, false))
	}
	if len(s.items) == 0 {
		data, err := encode(s.page(start, end, false))
		if err != nil || len(data) <= budget {
			return data, err
		}
		return nil, errPatchBudget
	}
	// Raw text is a lower bound for each wire format. Bound candidate work
	// by the page budget even if the remaining patch is many megabytes.
	remaining := budget + start.offset
	var ends []int
	var symbolBytes, annotatedEnds int
	for i := start.item; i < len(s.items); i++ {
		remaining -= len(s.items[i].text())
		if s.items[i].hunk == nil {
			remaining -= len(s.items[i].file.MalformedReason)
		}
		if remaining < 0 {
			break
		}
		// Avoid expanding repeated IDs in any encoder once even the raw
		// text and IDs together would exceed the budget.
		if s.includeSymbols && symbolBytes <= remaining {
			for _, id := range s.items[i].symbols {
				symbolBytes += len(id)
				if symbolBytes > remaining {
					break
				}
			}
		}
		if s.items[i].hunk != nil || i+1 == len(s.items) || s.items[i+1].hunk == nil {
			ends = append(ends, i+1)
			if s.includeSymbols && symbolBytes <= remaining {
				annotatedEnds = len(ends)
			}
		}
	}
	first := s.items[start.item]
	repeatTooLarge := first.hunk != nil && len(first.file.RawHeader) > budget
	// Prefer the largest whole annotated page. Only shed annotations if
	// the first item itself doesn't fit; keep trying whole text before
	// fragmenting it. These flags affect this page, not its cursor.
	whole := func(limit int) ([]byte, error) {
		body, _, err := fitPatchPrefix(limit, budget, func(n int) ([]byte, error) {
			return encode(s.page(start, patchPosition{item: ends[n-1]}, false))
		})
		return body, err
	}
	if !repeatTooLarge && annotatedEnds > 0 {
		if body, err := whole(annotatedEnds); err != nil || body != nil {
			return body, err
		}
	}
	s.omitSymbols = s.includeSymbols
	if !repeatTooLarge {
		if body, err := whole(len(ends)); err != nil || body != nil {
			return body, err
		}
	}
	// No whole item fit. Keep the header with the first hunk if possible.
	// Otherwise page the header by itself before continuing into the hunk.
	if first.hunk == nil && start.item+1 < len(s.items) && s.items[start.item+1].hunk != nil && len(first.text())-start.offset <= budget {
		body, err := s.fragment(start, start.item+1, false, budget, encode)
		if err != nil || body != nil {
			return body, err
		}
	}
	if !repeatTooLarge {
		body, err := s.fragment(start, start.item, false, budget, encode)
		if err != nil || body != nil {
			return body, err
		}
	}
	if first.hunk != nil {
		body, err := s.fragment(start, start.item, true, budget, encode)
		if err != nil || body != nil {
			return body, err
		}
	}
	return nil, errPatchBudget
}

var errPatchBudget = errors.New("patch page does not fit the output budget; increase max_bytes or max_tokens and retry the same cursor")

func (s patchStream) fragment(start patchPosition, index int, omitHeader bool, budget int, encode func(patchPage) ([]byte, error)) ([]byte, error) {
	text := s.items[index].text()
	offset := 0
	if index == start.item {
		offset = start.offset
	}
	text = text[offset:]
	render := func(n int) ([]byte, error) {
		for n < len(text) && n > 0 && !utf8.RuneStart(text[n]) {
			n--
		}
		if n == 0 {
			return nil, nil
		}
		end := patchPosition{index, offset + n}
		if n == len(text) {
			end = patchPosition{item: index + 1}
		}
		return encode(s.page(start, end, omitHeader))
	}
	body, n, err := fitPatchPrefix(min(len(text), budget), budget, render)
	if err != nil || body == nil || n == len(text) {
		return body, err
	}
	// Prefer a line boundary. Never split a rune on a very long line.
	if cut := strings.LastIndexByte(text[:n], '\n') + 1; cut > 0 && cut < n {
		line, err := render(cut)
		if err != nil || len(line) <= budget {
			return line, err
		}
	}
	return body, nil
}
