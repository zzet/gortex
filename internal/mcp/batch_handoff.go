package mcp

import (
	"context"
	"unicode/utf8"

	"github.com/mark3labs/mcp-go/mcp"
)

const batchHandoffMeta = "gortex/commit_evidence"
const batchHandoffVersion = "v1"
const batchReplacementLimit = 1024

func batchEvidenceOption() mcp.ToolOption {
	return mcp.WithString("commit_evidence", mcp.Enum(batchHandoffVersion), mcp.Description("Batch only: committed byte offsets and digests in _meta."))
}

type batchReplacement struct {
	EditIndex     int `json:"edit_index"`
	Offset        int `json:"offset"`
	InsertedBytes int `json:"inserted_bytes"`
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
	Files       []batchHandoffFile `json:"files"`
}

// This lives only on the executing request, never in the transaction or manifest.
type batchHandoffSlot struct {
	files map[string]*batchHandoffFile
	used  int
	data  *batchHandoff
}

type batchHandoffKey struct{}

func requestBatchHandoff(ctx context.Context, req mcp.CallToolRequest) (context.Context, *batchHandoffSlot) {
	if req.GetArguments()["commit_evidence"] != batchHandoffVersion {
		return ctx, nil
	}
	slot := &batchHandoffSlot{files: make(map[string]*batchHandoffFile)}
	return context.WithValue(ctx, batchHandoffKey{}, slot), slot
}

// Match spans are relative to the input of one operation. Report each occurrence
// relative to the bytes left by the preceding occurrence, not the original file.
func (s *batchHandoffSlot) record(plan *plannedBatchEdit, matches eolMatches, base, inserted int, input string) {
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
	if matches.normalized {
		f.Reason = "eol_normalized"
	} else if count > batchReplacementLimit-s.used {
		f.Reason = "replacement_limit"
	}
	if f.Reason != "" {
		f.Replacements = nil // a partial inverse must never be replayed
		return
	}
	s.used += count
	add := func(offset int) {
		f.Replacements = append(f.Replacements, batchReplacement{EditIndex: plan.idx, Offset: base + offset, InsertedBytes: inserted})
	}
	if len(matches.spans) == 0 {
		for offset := range input {
			add(offset)
			base += inserted
		}
		add(len(input))
		return
	}
	for _, span := range matches.spans {
		add(span.start)
		base += inserted - (span.end - span.start)
	}
}

// Called only after all writes and durability steps succeed, before publication.
func captureBatchHandoff(slot *batchHandoffSlot, r batchTransactionReceipt, buffers map[string]*batchFileBuffer) {
	if slot == nil {
		return
	}
	h := &batchHandoff{
		Version: batchHandoffVersion, CheckoutID: r.CheckoutID, Incarnation: r.Incarnation, Root: r.CheckoutRoot,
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
