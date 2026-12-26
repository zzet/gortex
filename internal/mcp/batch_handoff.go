package mcp

import (
	"context"
	"encoding/json"
	"strings"
	"unicode/utf8"

	"github.com/mark3labs/mcp-go/mcp"

	"github.com/zzet/gortex/internal/localizationauth"
)

const batchHandoffMeta = "gortex/commit_evidence"
const batchHandoffV1 = "v1"
const batchHandoffV2 = "v2"
const batchReplacementLimit = 1024
const batchCRLFMaskLimit = 64 << 10

func batchEvidenceOption() mcp.ToolOption {
	return mcp.WithString("commit_evidence", mcp.Enum(batchHandoffV1, batchHandoffV2))
}

type batchReplacement struct {
	EditIndex     int    `json:"edit_index"`
	Offset        int    `json:"offset"`
	InsertedBytes int    `json:"inserted_bytes"`
	EOL           string `json:"eol,omitempty"`
	CRLFMask      []byte `json:"crlf_mask,omitempty"`
}

type batchHandoffFile struct {
	Path         string             `json:"path"`
	Pre          string             `json:"before_sha256"`
	Post         string             `json:"after_sha256"`
	Replacements []batchReplacement `json:"replacements,omitempty"`
	Reason       string             `json:"reason,omitempty"`
}

// A transaction is scoped to one checkout. Share its identity across all files.
type batchHandoff struct {
	Version     string             `json:"version"`
	CheckoutID  string             `json:"checkout_id,omitempty"`
	Incarnation string             `json:"checkout_incarnation,omitempty"`
	Root        string             `json:"checkout_root,omitempty"`
	Transaction string             `json:"transaction_id"`
	DiskStatus  string             `json:"disk_status"`
	GraphStatus string             `json:"graph_status,omitempty"`
	Files       []batchHandoffFile `json:"files"`
}

// This lives only on the executing request, never in the transaction or manifest.
type batchHandoffSlot struct {
	version   string
	files     map[string]*batchHandoffFile
	used      int
	maskBytes int
	data      *batchHandoff
}

type batchHandoffKey struct{}
type batchReceiptKey struct{}

// Only the outer deadline frame writes this note, after selecting a result.
// A detached worker never participates in deciding which reply was returned.
type batchReplyWindow struct{ late bool }

func (w *batchReplyWindow) publishBatchReceipt(ctx context.Context, claim *localizationauth.BatchClaim, result *mcp.CallToolResult) {
	if w.late || receiptDeadlineExpired(ctx) || result == nil || result.IsError || result.Meta == nil {
		return
	}
	handoff, _ := result.Meta.AdditionalFields[batchHandoffMeta].(*batchHandoff)
	if handoff == nil || handoff.DiskStatus != "committed" || len(handoff.Files) == 0 {
		return
	}
	if evidence, err := json.Marshal(handoff); err == nil {
		claim.Publish(evidence)
	}
}

func requestBatchHandoff(ctx context.Context, req mcp.CallToolRequest) (context.Context, *batchHandoffSlot) {
	version, _ := req.GetArguments()["commit_evidence"].(string)
	if version == "" {
		return ctx, nil
	}
	slot := &batchHandoffSlot{version: version, files: make(map[string]*batchHandoffFile)}
	return context.WithValue(ctx, batchHandoffKey{}, slot), slot
}

// Match spans are relative to the input of one operation. Report each occurrence
// relative to the bytes left by the preceding occurrence, not the original file.
func (s *batchHandoffSlot) record(plan *plannedBatchEdit, matches eolMatches, base int, input, old, replacement string) {
	f := s.files[plan.absPath]
	if f == nil {
		f = &batchHandoffFile{}
		s.files[plan.absPath] = f
	}
	if f.Reason != "" {
		return
	}
	count := len(matches.spans)
	if count == 0 {
		// An empty needle inserts at every UTF-8 boundary, including the end.
		count = utf8.RuneCountInString(input) + 1
	}
	if matches.normalized && s.version != batchHandoffV2 {
		f.Reason = "eol_normalized"
	} else if count > batchReplacementLimit-s.used {
		f.Reason = "replacement_limit"
	}
	if f.Reason != "" {
		f.Replacements = nil // a partial inverse must never be replayed
		return
	}
	s.used += count
	inserted := len(replacement)
	if len(matches.spans) == 0 {
		add := func(offset int) {
			f.Replacements = append(f.Replacements, batchReplacement{EditIndex: plan.idx, Offset: base + offset, InsertedBytes: inserted})
		}
		for offset := range input {
			add(offset)
			base += inserted
		}
		add(len(input))
		return
	}
	// Count the two possible widths of adaptToDominantEOL once per edit.
	var newlines int
	if matches.normalized {
		inserted -= strings.Count(replacement, "\r\n")
		newlines = strings.Count(replacement, "\n")
	}
	for _, span := range matches.spans {
		r := batchReplacement{EditIndex: plan.idx, Offset: base + span.start, InsertedBytes: inserted}
		if matches.normalized {
			if !r.describeEOL(input[span.start:span.end], old, newlines, batchCRLFMaskLimit-s.maskBytes) {
				f.Reason, f.Replacements = "eol_normalized", nil
				return
			}
			s.maskBytes += len(r.CRLFMask)
		}
		f.Replacements = append(f.Replacements, r)
		base += r.InsertedBytes - (span.end - span.start)
	}
}

// Verify the inverse line by line without retaining or copying source text.
// Stripping exactly one CR before each LF preserves lone CRs, even in CRCRLF.
func (r *batchReplacement) describeEOL(removed, old string, newlines, maskBudget int) bool {
	n := strings.Count(removed, "\n")
	crlf := strings.Count(removed, "\r\n")
	switch {
	case n == 0:
		return false
	case crlf == 0:
		r.EOL = "lf"
	case crlf == n:
		r.EOL = "crlf"
	default:
		size := (n + 7) / 8
		if size > maskBudget {
			return false
		}
		r.EOL = "mixed"
		r.CRLFMask = make([]byte, size) // JSON encodes []byte as padded standard Base64.
	}
	if crlf > n-crlf {
		r.InsertedBytes += newlines
	}
	for i := 0; i < n; i++ {
		line, rest, _ := strings.Cut(removed, "\n")
		line, hasCR := strings.CutSuffix(line, "\r")
		want, next, ok := strings.Cut(old, "\n")
		if !ok || line != strings.TrimSuffix(want, "\r") {
			return false
		}
		if hasCR && r.CRLFMask != nil {
			r.CRLFMask[i/8] |= 1 << (i % 8)
		}
		removed, old = rest, next
	}
	return removed == old
}

// Called only after all writes and durability steps succeed, before publication.
func captureBatchHandoff(slot *batchHandoffSlot, r batchTransactionReceipt, buffers map[string]*batchFileBuffer) {
	if slot == nil {
		return
	}
	h := &batchHandoff{
		Version: slot.version, CheckoutID: r.CheckoutID, Incarnation: r.Incarnation, Root: r.CheckoutRoot,
		Transaction: r.TransactionID, DiskStatus: r.DiskStatus, Files: make([]batchHandoffFile, 0, len(r.Files)),
	}
	for _, f := range r.Files {
		if f.BeforeSHA256 == f.AfterSHA256 {
			continue
		}
		file := batchHandoffFile{Path: f.Path, Pre: f.BeforeSHA256, Post: f.AfterSHA256}
		switch {
		case f.BeforeAbsent || f.AfterAbsent:
			file.Reason = "whole_file"
		case buffers[f.Path].fileMode.Type() != 0:
			file.Reason = "non_regular_file"
		default:
			if entry := slot.files[f.Path]; entry != nil {
				file.Replacements, file.Reason = entry.Replacements, entry.Reason
			} else {
				file.Reason = "missing_replacements"
			}
		}
		h.Files = append(h.Files, file)
	}
	slot.files = nil
	slot.data = h
}

func (s *batchHandoffSlot) attach(result *mcp.CallToolResult) *mcp.CallToolResult {
	if s == nil || s.data == nil {
		return result
	}
	data := s.data
	s.data = nil // a graph settler may still hold the request context
	if result == nil || result.IsError {
		return result
	}
	if result.Meta == nil {
		result.Meta = &mcp.Meta{}
	}
	if result.Meta.AdditionalFields == nil {
		result.Meta.AdditionalFields = make(map[string]any)
	}
	result.Meta.AdditionalFields[batchHandoffMeta] = data
	return result
}
