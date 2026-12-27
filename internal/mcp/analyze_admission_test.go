//go:build !gortex_mcp_sharded || gortex_mcp_shard1

package mcp

import (
	"context"
	"errors"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/mark3labs/mcp-go/mcp"

	"github.com/zzet/gortex/internal/graph"
)

func TestAcquireAnalyzeAdmissionRejectsConcurrentExpensiveWork(t *testing.T) {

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

	s := &Server{ToolCallTimeout: 50 * time.Millisecond}
	scanFinished := make(chan struct{})
	scanReturned := make(chan struct{})
	t.Cleanup(func() {
		close(scanFinished)
		<-scanReturned
	})
	handler := s.boundToolHandler(func(ctx context.Context, _ mcp.CallToolRequest) (*mcp.CallToolResult, error) {
		defer close(scanReturned)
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

func TestAnalysisBusyReplyNamesARetryTime(t *testing.T) {
	s := &Server{}
	for _, tc := range []struct {
		name  string
		limit time.Duration
		want  []string
	}{
		{"its own limit when that is near", 30 * time.Second, []string{"retry after 29s", "retry after 30s"}},
		{"a minute when the limit is far away", 15 * time.Minute, []string{"retry after 60s"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(t.Context(), tc.limit)
			defer cancel()
			release, err := s.acquireAnalyzeAdmission(ctx, "cycles")
			if err != nil {
				t.Fatalf("first admission: %v", err)
			}
			defer release()

			_, err = s.acquireAnalyzeAdmission(t.Context(), "wcc")
			if !errors.Is(err, errAnalysisBusy) {
				t.Fatalf("second admission error = %v, want %v", err, errAnalysisBusy)
			}
			named := func(want string) bool { return strings.HasSuffix(err.Error(), want) }
			if !strings.Contains(err.Error(), `"cycles"`) || !slices.ContainsFunc(tc.want, named) {
				t.Fatalf("busy reply = %q; want the running kind and one of %q", err, tc.want)
			}
		})
	}
}

func TestAcquireAnalyzeAdmissionBoundsCancelledHandlers(t *testing.T) {
	for exit, name := range []string{"older exits first", "newer exits first"} {
		t.Run(name, func(t *testing.T) {
			s := &Server{}
			var finish [2]func()
			for i := range finish {
				ctx, cancel := context.WithCancel(t.Context())
				release, err := s.acquireAnalyzeAdmission(ctx, "cycles")
				cancel()
				if err != nil {
					t.Fatal(err)
				}
				defer release()
				finish[i] = release
			}
			if release, err := s.acquireAnalyzeAdmission(t.Context(), "wcc"); !errors.Is(err, errAnalysisBusy) {
				if release != nil {
					release()
				}
				t.Fatalf("third analysis with two cancelled handlers still running: %v", err)
			}
			finish[exit]()
			release, err := s.acquireAnalyzeAdmission(t.Context(), "wcc")
			if err != nil {
				t.Fatalf("admission after one handler returned: %v", err)
			}
			release()
		})
	}
}

type cancellingScanStore struct {
	graph.Store
	cancel context.CancelFunc
	bound  context.Context
}

func (s *cancellingScanStore) BindReadContext(ctx context.Context) graph.Reader {
	s.bound = ctx
	return s
}

func (s *cancellingScanStore) AllNodes() []*graph.Node {
	s.cancel() // the caller's deadline fires mid-scan; a bound store returns what it read so far
	return nil
}

func TestExpensiveAnalyzeBindsReadsAndRefusesACancelledScan(t *testing.T) {

	srv, _ := setupTestServer(t)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	store := &cancellingScanStore{Store: srv.graph, cancel: cancel}
	srv.graph = store

	result, err := srv.handleAnalyze(ctx, makeReq("analyze", map[string]any{"kind": "drupal_hooks"}))
	if err != nil {
		t.Fatalf("handleAnalyze: %v", err)
	}
	if store.bound == nil {
		t.Fatal("expensive analysis read through an unbound reader")
	}
	if !result.IsError || !strings.Contains(toolResultText(result), context.Canceled.Error()) {
		t.Fatalf("result = %s; want a cancellation error, not a partial scan", toolResultText(result))
	}
}

func TestCancelledHolderCannotReleaseSuccessor(t *testing.T) {
	s := &Server{}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	first, err := s.acquireAnalyzeAdmission(ctx, "cycles")
	if err != nil {
		t.Fatal(err)
	}
	defer first()
	cancel()
	second, err := s.acquireAnalyzeAdmission(context.Background(), "wcc")
	if err != nil {
		t.Fatal(err)
	}
	defer second()
	first()
	if release, err := s.acquireAnalyzeAdmission(context.Background(), "cycles"); !errors.Is(err, errAnalysisBusy) {
		if release != nil {
			release()
		}
		t.Fatalf("late release lost the successor: %v", err)
	}
}
