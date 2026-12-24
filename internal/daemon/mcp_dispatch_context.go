package daemon

import (
	"context"
	"encoding/json"
	"errors"
	"sync/atomic"
	"time"
)

type mcpDispatchRequestContextKey struct{}
type mcpDispatchRequestInfo struct {
	class    MCPDispatchClass
	session  string
	protocol bool
	occupant mcpDispatchOccupant
	// tool, budget and received describe a tools/call: its wire name, its
	// budget class and when the transport handed it over. A long mutating
	// call is admitted outside the mutation reserve.
	tool     string
	budget   MCPToolBudget
	received time.Time
}

// mcpToolCallPreparation carries a tools/call's decoded arguments and budget
// class from the socket reader, which needs the budget before it can start the
// request lifetime, to admission, so the frame is decoded and lowered once.
type mcpToolCallPreparationKey struct{}
type mcpToolCallPreparation struct {
	arguments map[string]any
	budget    MCPToolBudget
}

func withMCPToolCallPreparation(ctx context.Context, prepared mcpToolCallPreparation) context.Context {
	return context.WithValue(ctx, mcpToolCallPreparationKey{}, prepared)
}

// prepareMCPToolCall decodes a tools/call's arguments and classifies its
// budget through the dispatcher's lowering when it has one.
func prepareMCPToolCall(envelope mcpRequestEnvelope, classifier any) mcpToolCallPreparation {
	var arguments map[string]any
	_ = json.Unmarshal(envelope.Params.Arguments, &arguments)
	return mcpToolCallPreparation{arguments: arguments, budget: classifyMCPToolBudget(classifier, envelope.Params.Name, arguments)}
}

var mcpDispatchConnectionSequence atomic.Uint64

func isMCPInitializationRequest(method string) bool {
	return method == "initialize" || method == "server/discover"
}

func withMCPDispatchRequest(ctx context.Context, info mcpDispatchRequestInfo) context.Context {
	return context.WithValue(ctx, mcpDispatchRequestContextKey{}, info)
}
func mcpDispatchRequestForContext(ctx context.Context) mcpDispatchRequestInfo {
	info, _ := ctx.Value(mcpDispatchRequestContextKey{}).(mcpDispatchRequestInfo)
	return info
}
func prepareMCPDispatchContext(ctx context.Context, session string, envelope mcpRequestEnvelope, classifier MCPDispatchClassifier) context.Context {
	if _, prepared := ctx.Value(mcpDispatchRequestContextKey{}).(mcpDispatchRequestInfo); prepared {
		return ctx
	}
	// The table proves only known canonical local names. Unknown/qualified
	// remote tools remain fast; the shared total cap and session fairness still
	// apply. Do not invent remote effects from a spelling or claim census parity.
	class, _ := ToolDispatchClass(envelope.Params.Name)
	var occupant mcpDispatchOccupant
	info := mcpDispatchRequestInfo{session: session, protocol: isMCPInitializationRequest(envelope.Method) || len(envelope.ID) == 0 && envelope.Method != ""}
	if envelope.Method == "tools/call" {
		prepared, decoded := ctx.Value(mcpToolCallPreparationKey{}).(mcpToolCallPreparation)
		if !decoded {
			prepared = prepareMCPToolCall(envelope, classifier)
		}
		if classifier != nil {
			class = classifier.DispatchClass(envelope.Params.Name, prepared.arguments)
		}
		if mcpDispatchProcess.observeOccupancy {
			occupant = mcpDispatchOccupantFor(envelope.Params.Name, prepared.arguments)
		}
		info.tool, info.budget, info.received = envelope.Params.Name, prepared.budget, time.Now()
	}
	if envelope.Method != "tools/call" {
		class = MCPDispatchFast
	}
	info.class, info.occupant = class, occupant
	ctx = withMCPDispatchRequest(ctx, info)
	if isLongLivedMCPRequest(envelope.Method) || isMCPCancellation(envelope.Method) {
		ctx = withMCPDispatchUnbounded(ctx)
	}
	return ctx
}

// isMCPCancellation marks the one notification that must not wait for a slot.
// It only gives capacity back, so queueing it behind a full pool would keep
// that capacity held exactly when it is needed. The Unix reader cancels in
// place and never dispatches it; HTTP hands it to the MCP server, which owns
// the in-flight request it cancels.
func isMCPCancellation(method string) bool {
	return method == "notifications/cancelled"
}

// DispatchMCPFrame is the shared admission/replay entry for the daemon's Unix
// and HTTP transports. Their ordering, cancellation and framing stay with the
// transport; replay hits and in-flight followers never acquire a second slot.
func DispatchMCPFrame(ctx context.Context, sess *Session, frame []byte, dispatcher MCPDispatcher) ([]byte, error) {
	var envelope mcpRequestEnvelope
	if _, prepared := ctx.Value(mcpDispatchRequestContextKey{}).(mcpDispatchRequestInfo); !prepared {
		_ = json.Unmarshal(frame, &envelope) // Public dispatch retains normal validation.
		id := ""
		if sess != nil {
			id = sess.ID
		}
		classifier, _ := dispatcher.(MCPDispatchClassifier)
		ctx = prepareMCPDispatchContext(ctx, id, envelope, classifier)
	}
	if mcpDispatchSlotLeaseForContext(ctx) == nil && len(envelope.ID) > 0 {
		ctx = withMCPDispatchSlotLease(ctx)
	}
	reply, _, err := sess.dispatchMCPOnceContext(ctx, frame, func() ([]byte, error) {
		reply, err := dispatcher.Dispatch(ctx, sess, frame)
		if ctxErr := ctx.Err(); ctxErr != nil && (!isMCPDispatchUnbounded(ctx) || err != nil || len(reply) == 0) {
			return nil, ctxErr
		}
		return reply, err
	})
	if errors.Is(err, errMCPDispatchSaturated) {
		// The call never reached a tool handler, so the tool firewall cannot
		// record it. Both transports end their busy refusals here.
		reportRefusedMCPToolCall(ctx)
	}
	return reply, err
}

func reportRefusedMCPToolCall(ctx context.Context) {
	info := mcpDispatchRequestForContext(ctx)
	if info.tool == "" {
		return
	}
	var elapsed time.Duration
	if !info.received.IsZero() {
		elapsed = time.Since(info.received)
	}
	reportMCPToolOutcome(MCPToolOutcome{Tool: info.tool, Outcome: MCPToolOutcomeRefused, Elapsed: elapsed, Budget: info.budget, Session: StatusSessionID(info.session)})
}

// MCPDispatchBusyResponse gives HTTP the same retryable JSON-RPC refusal as
// Unix without turning dispatch errors into generic transport errors. It is
// nil for notifications or non-admission failures; those keep transport policy.
func MCPDispatchBusyResponse(frame []byte, err error) []byte {
	if !errors.Is(err, errMCPDispatchSaturated) {
		return nil
	}
	var envelope mcpRequestEnvelope
	if json.Unmarshal(frame, &envelope) != nil || len(envelope.ID) == 0 {
		return nil
	}
	if _, valid := canonicalMCPRequestID(envelope.ID); !valid {
		return nil
	}
	return mcpDispatchBusyResponse(envelope.ID, envelope.Method, err)
}
func mcpDispatchBusyResponse(id json.RawMessage, method string, err error) []byte {
	data := map[string]any{"outcome": "server_busy", "retryable": true, "retry_after_ms": mcpDispatchBusyRetryAfter.Milliseconds()}
	if method == "tools/call" {
		data["delivery_unknown"] = false
	}
	var busy *mcpDispatchBusyError
	if errors.As(err, &busy) {
		data["queue_wait_ms"] = busy.waited.Milliseconds()
		if busy.occupancy != nil {
			data["dispatch_occupancy"] = busy.occupancy.wire(busy.lane)
		}
		retry := busy.retryAfter
		if retry <= 0 {
			retry = mcpDispatchBusyRetryAfter
		}
		data["retry_after_ms"] = retry.Milliseconds()
	}
	return mcpErrorResponse(id, -32002, "MCP dispatcher is busy", data)
}
