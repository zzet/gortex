package mcp

import (
	"context"
	"fmt"

	"github.com/mark3labs/mcp-go/mcp"
)

type batchMode uint8

const (
	batchStatus batchMode = iota
	batchPreview
	batchExecute
)

// The deadline, checkout selection and handler share one decision. In
// particular, facade lowering cannot turn a preview into an execution.
type batchRequest struct {
	mode             batchMode
	id               string
	edits            []batchEditItem
	textOnly         bool
	allowParseErrors bool
}

type batchRequestKey struct{}

func batchRequestFromContext(ctx context.Context) *batchRequest {
	batch, _ := ctx.Value(batchRequestKey{}).(*batchRequest)
	return batch
}

func (s *Server) withBatchRequest(ctx context.Context, req *mcp.CallToolRequest) (context.Context, *batchRequest, *mcp.CallToolResult) {
	if batch := batchRequestFromContext(ctx); batch != nil {
		return ctx, batch, nil
	}
	batch, refusal := s.decodeBatchRequest(ctx, req)
	if refusal != nil {
		return ctx, nil, refusal
	}
	return context.WithValue(ctx, batchRequestKey{}, batch), batch, nil
}

func batchControlError(field, message string) *mcp.CallToolResult {
	return NewStructuredErrorResult(StructuredError{
		ErrorCode: ErrCodeInvalidArgument, Message: message, Data: map[string]any{"field": field},
	})
}

// Check original spellings before normalizeFacadeArguments merges containers.
// A legacy call has no such lowering: accepting a nested dry_run there would
// silently ignore the caller's request not to write.
func validateBatchControls(req *mcp.CallToolRequest) *mcp.CallToolResult {
	args := req.GetArguments()
	for _, container := range facadeContainerKeys {
		if value, present := args[container]; present && value != nil {
			if _, ok := value.(map[string]any); !ok {
				return batchControlError(container, container+" must be an object")
			}
		}
	}
	seen := make(map[string]any)
	return forEachFacadeRequestField(args, func(container, field, path string, value any) *mcp.CallToolResult {
		switch field {
		case requireCompleteArgName, requiredCapabilitiesArgName, optionalCapabilitiesArgName:
			if container != "" {
				return batchControlError(path, fmt.Sprintf("%s is misplaced; pass %s at the top level", path, field))
			}
			return nil
		case "dry_run", "status_only":
			if _, ok := value.(bool); !ok {
				return batchControlError(path, path+" must be a boolean")
			}
		case "transaction_id":
			if _, ok := value.(string); !ok {
				return batchControlError(path, path+" must be a string")
			}
		case "commit_evidence":
			if value != batchHandoffV1 && value != batchHandoffV2 {
				return NewStructuredErrorResult(StructuredError{
					ErrorCode: ErrCodeInvalidArgument, Message: "unsupported commit_evidence version",
					Data: map[string]any{"field": path, "accepted_values": []string{batchHandoffV1, batchHandoffV2}},
				})
			}
		default:
			return nil
		}
		if container != "" && req.Params.Name != "edit" {
			return batchControlError(path, fmt.Sprintf("%s is misplaced; pass %s at the top level", path, field))
		}
		if prior, ok := seen[field]; ok && prior != value {
			return batchControlError(path, fmt.Sprintf("%s conflicts with another %s value", path, field))
		}
		seen[field] = value
		return nil
	})
}

func (s *Server) decodeBatchRequest(ctx context.Context, req *mcp.CallToolRequest) (*batchRequest, *mcp.CallToolResult) {
	if refusal := validateBatchControls(req); refusal != nil {
		return nil, refusal
	}
	args := req.GetArguments()
	if req.Params.Name == "edit" {
		// The deadline boundary runs before facade dispatch. Preserve its
		// selector errors and public field names before selecting authority.
		if spec, ok := s.viewFacadeOperation(req); ok {
			if refusal := s.rejectInertFacadeSelector(ctx, spec, args); refusal != nil {
				return nil, refusal
			}
			normalized := normalizeFacadeArguments(spec, args)
			if refusal := validateFacadeEditArguments(spec.Operation, normalized, nil); refusal != nil {
				return nil, refusal
			}
			args = normalized
		}
	}
	batch := &batchRequest{id: batchRequestID(args)}
	if batch.id != "" {
		if err := validateBatchTransactionID(batch.id); err != nil {
			return nil, batchControlError("transaction_id", err.Error())
		}
	}
	raw, supplied := args["edits"]
	if args["status_only"] == true || !supplied {
		if batch.id == "" {
			return nil, batchControlError("transaction_id", "transaction_id is required for status")
		}
		return batch, nil
	}
	edits, err := parseBatchEdits(raw)
	if err != nil {
		return nil, batchEditInvalidArgumentResult(err)
	}
	batch.edits, batch.textOnly = edits, true
	batch.allowParseErrors, _ = args["allow_parse_errors"].(bool)
	for _, edit := range edits {
		if edit.Op != "edit_file" {
			batch.textOnly = false
			break
		}
	}
	if args["dry_run"] == true {
		batch.mode = batchPreview
		return batch, nil
	}
	batch.mode = batchExecute
	if batch.id == "" {
		batch.id, err = normalizeBatchTransactionID("")
		if err != nil {
			return nil, mcp.NewToolResultError(err.Error())
		}
	}
	return batch, nil
}
