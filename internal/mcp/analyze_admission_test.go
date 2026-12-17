package mcp

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/mark3labs/mcp-go/mcp"
)

func resetExpensiveAnalysisSlots(t *testing.T) {
	t.Helper()
	for {
		select {
		case <-expensiveAnalysisSlots:
		default:
			return
		}
	}
}

func TestAcquireAnalyzeAdmissionRejectsConcurrentExpensiveWork(t *testing.T) {
	resetExpensiveAnalysisSlots(t)
	t.Cleanup(func() { resetExpensiveAnalysisSlots(t) })

	s := &Server{}
	release, err := s.acquireAnalyzeAdmission(context.Background(), "dead_code")
	if err != nil {
		t.Fatalf("first admission: %v", err)
	}
	defer release()

	if _, err := s.acquireAnalyzeAdmission(context.Background(), "cycles"); !errors.Is(err, errAnalysisBusy) {
		t.Fatalf("second expensive admission error = %v, want %v", err, errAnalysisBusy)
	}
}

func TestAcquireAnalyzeAdmissionDoesNotGateLightweightKinds(t *testing.T) {
	resetExpensiveAnalysisSlots(t)
	t.Cleanup(func() { resetExpensiveAnalysisSlots(t) })

	s := &Server{}
	release, err := s.acquireAnalyzeAdmission(context.Background(), "dead_code")
	if err != nil {
		t.Fatalf("expensive admission: %v", err)
	}
	defer release()

	lightRelease, err := s.acquireAnalyzeAdmission(context.Background(), "todos")
	if err != nil {
		t.Fatalf("lightweight admission: %v", err)
	}
	lightRelease()
}

func TestAcquireAnalyzeAdmissionHonorsCancelledContext(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	cancel()

	if _, err := (&Server{}).acquireAnalyzeAdmission(ctx, "dead_code"); !errors.Is(err, context.Canceled) {
		t.Fatalf("admission error = %v, want %v", err, context.Canceled)
	}
}

func TestAbandonedExpensiveAnalysisReleasesAdmission(t *testing.T) {
	resetExpensiveAnalysisSlots(t)
	t.Cleanup(func() { resetExpensiveAnalysisSlots(t) })

	s := &Server{ToolCallTimeout: 50 * time.Millisecond}
	scanFinished := make(chan struct{})
	t.Cleanup(func() { close(scanFinished) })
	handler := s.boundToolHandler(func(ctx context.Context, _ mcp.CallToolRequest) (*mcp.CallToolResult, error) {
		release, err := s.acquireAnalyzeAdmission(ctx, "cycles")
		if err != nil {
			return nil, err
		}
		defer release()
		<-scanFinished // a whole-graph scan that does not observe ctx
		return mcp.NewToolResultText("done"), nil
	})

	result, err := handler(context.Background(), mcp.CallToolRequest{})
	if err != nil || result == nil || !result.IsError {
		t.Fatalf("abandoned call = %v, %v; want a deadline tool error", result, err)
	}
	release, err := s.acquireAnalyzeAdmission(context.Background(), "wcc")
	if err != nil {
		t.Fatalf("admission after the caller's deadline: %v", err)
	}
	release()
}
