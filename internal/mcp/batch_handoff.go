package mcp

import (
	"bytes"
	"context"
	"unicode/utf8"

	"github.com/mark3labs/mcp-go/mcp"
)

const batchHandoffMeta = "io.github.zzet.gortex/commit-evidence"
const batchHandoffVersion = "v1"
const batchHandoffImageLimit = 4 << 20

func batchEvidenceOption() mcp.ToolOption {
	return mcp.WithString("commit_evidence", mcp.Enum(batchHandoffVersion), mcp.Description("Batch only: request private, original-commit file evidence in result metadata."))
}

type batchHandoffFile struct {
	Path   string  `json:"path"`
	Before *string `json:"before"`
	Pre    string  `json:"before_sha256"`
	Post   string  `json:"after_sha256"`
}

type batchHandoff struct {
	Version     string             `json:"version"`
	CheckoutID  string             `json:"checkout_id,omitempty"`
	Root        string             `json:"checkout_root,omitempty"`
	Transaction string             `json:"transaction_id"`
	DiskStatus  string             `json:"disk_status"`
	Files       []batchHandoffFile `json:"files"`
	Omitted     int                `json:"omitted,omitempty"`
}

// Only the tools/call that performed the disk commit receives these preimages.
// Publication, transaction state and the durable manifest never carry them.
type batchHandoffSlot struct{ data *batchHandoff }
type batchHandoffKey struct{}

func requestBatchHandoff(ctx context.Context, req mcp.CallToolRequest) (context.Context, *batchHandoffSlot) {
	if req.GetArguments()["commit_evidence"] != batchHandoffVersion {
		return ctx, nil
	}
	slot := new(batchHandoffSlot)
	return context.WithValue(ctx, batchHandoffKey{}, slot), slot
}

func captureBatchHandoff(ctx context.Context, r batchTransactionReceipt, buffers map[string]*batchFileBuffer) {
	slot, _ := ctx.Value(batchHandoffKey{}).(*batchHandoffSlot)
	if slot == nil {
		return
	}
	h := &batchHandoff{Version: batchHandoffVersion, CheckoutID: r.CheckoutID, Root: r.CheckoutRoot, Transaction: r.TransactionID, DiskStatus: r.DiskStatus, Files: make([]batchHandoffFile, 0, len(r.Files))}
	remaining := 2 * batchHandoffImageLimit
	for _, f := range r.Files {
		b := buffers[f.Path]
		if f.BeforeSHA256 == f.AfterSHA256 {
			continue
		}
		if len(b.original) > remaining || !handoffText(b.original) || !handoffText(b.content) || b.fileMode.Type() != 0 {
			h.Omitted++
			continue
		}
		file := batchHandoffFile{Path: f.Path, Pre: f.BeforeSHA256, Post: f.AfterSHA256}
		if !f.BeforeAbsent {
			text := string(b.original)
			file.Before = &text
			remaining -= len(b.original)
		}
		h.Files = append(h.Files, file)
	}
	slot.data = h
}

func handoffText(b []byte) bool {
	return len(b) <= batchHandoffImageLimit && bytes.IndexByte(b, 0) < 0 && utf8.Valid(b)
}

func (s *batchHandoffSlot) attach(result *mcp.CallToolResult) *mcp.CallToolResult {
	if s != nil && s.data != nil {
		if result != nil && !result.IsError {
			if result.Meta == nil {
				result.Meta = &mcp.Meta{}
			}
			if result.Meta.AdditionalFields == nil {
				result.Meta.AdditionalFields = make(map[string]any)
			}
			result.Meta.AdditionalFields[batchHandoffMeta] = s.data
		}
		s.data = nil // a graph settler may still hold the request context
	}
	return result
}
