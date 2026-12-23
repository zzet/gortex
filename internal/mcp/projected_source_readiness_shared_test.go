package mcp

import (
	"context"
	"encoding/json"
	"fmt"
	"time"

	mcplib "github.com/mark3labs/mcp-go/mcp"
)

type sourceReadinessEvidence struct {
	Attempts     int
	Refusals     int
	FirstOutcome string
	FirstRefusal string
}

// This is a fixture client, not a product retry or first-response oracle. Its
// caller supplies ONE existing absolute fixture deadline shared across values.
// Only the documented data-free read-only source deferral permits another call.
func sourceReadinessPending(result *mcplib.CallToolResult) bool {
	if !metadataTransientRefusal(result) || result.StructuredContent != nil || len(result.Content) != 1 {
		return false
	}
	text, ok := singleTextContent(result)
	if !ok {
		return false
	}
	var body StructuredError
	var fields map[string]json.RawMessage
	if json.Unmarshal([]byte(text), &body) != nil || json.Unmarshal([]byte(text), &fields) != nil {
		return false
	}
	for name := range fields {
		if name != "error_code" && name != "message" && name != "retriable" && name != "data" {
			return false
		}
	}
	if len(body.Data) != 3 {
		return false
	}
	return body.ErrorCode == ErrCodeFileViewPending && body.Data["reason"] == "projection_deferred"
}

func sourceWhenReady(ctx context.Context, invoke func(context.Context) (*mcplib.CallToolResult, error)) (*mcplib.CallToolResult, sourceReadinessEvidence, error) {
	evidence := sourceReadinessEvidence{FirstOutcome: "UNOBSERVED"}
	for {
		if err := ctx.Err(); err != nil {
			return nil, evidence, err
		}
		result, err := invoke(ctx)
		evidence.Attempts++
		if err != nil {
			if evidence.Attempts == 1 {
				evidence.FirstOutcome = "ERROR"
			}
			return nil, evidence, err
		}
		if result == nil {
			if evidence.Attempts == 1 {
				evidence.FirstOutcome = "NO_RESPONSE"
			}
			return nil, evidence, fmt.Errorf("source readiness returned no response")
		}
		pending := sourceReadinessPending(result)
		if evidence.Attempts == 1 {
			evidence.FirstOutcome = "NONERROR_REPLY"
			if result.IsError {
				evidence.FirstOutcome = "REFUSAL"
			}
		}
		if pending {
			evidence.Refusals++
			if evidence.FirstRefusal == "" {
				raw, marshalErr := json.Marshal(result)
				if marshalErr != nil {
					return nil, evidence, marshalErr
				}
				evidence.FirstRefusal = string(raw)
			}
		}
		if err := ctx.Err(); err != nil {
			return nil, evidence, err
		}
		if !result.IsError {
			return result, evidence, nil
		}
		if !pending {
			return nil, evidence, fmt.Errorf("source readiness refused: %s", resultText(result))
		}
		// Existing test polling cadence; this yields between public client
		// attempts and never creates or resets a request/fixture deadline.
		timer := time.NewTimer(time.Millisecond)
		select {
		case <-ctx.Done():
			timer.Stop()
			return nil, evidence, ctx.Err()
		case <-timer.C:
		}
	}
}
