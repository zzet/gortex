//go:build !gortex_mcp_sharded || gortex_mcp_shard1

package mcp

import (
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/mark3labs/mcp-go/mcp"
	"go.uber.org/zap"
)

type enrichmentTestNotificationSender struct{}

func (enrichmentTestNotificationSender) SendNotificationToSpecificClient(string, string, map[string]any) error {
	return nil
}

func serverAtEnrichmentPhase(phase string, ready, enriched bool) *Server {
	b := newReadinessBroadcaster(enrichmentTestNotificationSender{}, zap.NewNop())
	payload := map[string]any{
		"phase": phase,
		"ready": ready,
	}
	if enriched {
		payload["enriched"] = true
	}
	b.publish(payload)
	return &Server{
		readinessBroadcaster: b,
		ToolCallTimeout:      -1,
	}
}

func TestWarmupStateDistinguishesQueryableFromEnriched(t *testing.T) {
	tests := []struct {
		name       string
		snapshot   map[string]any
		incomplete bool
	}{
		{name: "embedded server has no warmup", snapshot: nil, incomplete: false},
		{name: "parsing", snapshot: map[string]any{"phase": "parallel_parse", "ready": false}, incomplete: true},
		{name: "queryable", snapshot: map[string]any{"phase": "ready", "ready": true}, incomplete: true},
		{name: "post-ready derived pass", snapshot: map[string]any{"phase": "end_batch", "ready": true}, incomplete: true},
		{name: "terminal phase implies enriched", snapshot: map[string]any{"phase": "enrichment_complete", "ready": true}, incomplete: false},
		{name: "explicit enriched flag", snapshot: map[string]any{"phase": "future_terminal", "ready": true, "enriched": true}, incomplete: false},
		{name: "terminal incomplete stops waiting", snapshot: map[string]any{"phase": "warmup_incomplete", "ready": true, "enriched": false}, incomplete: false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := warmupStateFromSnapshot(tt.snapshot).enrichmentIncomplete()
			if got != tt.incomplete {
				t.Fatalf("enrichmentIncomplete() = %v, want %v", got, tt.incomplete)
			}
		})
	}
}

// A warmup that ended incomplete publishes no later enrichment phase, so
// expensive analyses must run instead of waiting for one, without the
// snapshot claiming enrichment succeeded.
func TestAnalyzeAdmissionAfterWarmupIncomplete(t *testing.T) {
	s := serverAtEnrichmentPhase("warmup_incomplete", true, false)
	if s.warmupSnapshot().enriched {
		t.Fatal("warmup_incomplete must not read as enriched")
	}
	release, err := s.acquireAnalyzeAdmission(context.Background(), "hotspots")
	if err != nil {
		t.Fatalf("hotspots after warmup_incomplete: %v", err)
	}
	defer release()
	if _, err := s.acquireAnalyzeAdmission(context.Background(), "cycles"); !errors.Is(err, errAnalysisBusy) {
		t.Fatalf("second analysis = %v, want errAnalysisBusy: a terminal warmup must not bypass the concurrency limit", err)
	}
}

func TestAnalyzeAdmissionDefersOnlyExpensiveKindsUntilEnriched(t *testing.T) {
	warming := serverAtEnrichmentPhase("end_batch", true, false)
	if release, err := warming.acquireAnalyzeAdmission(context.Background(), "hotspots"); !errors.Is(err, errAnalysisWarmup) {
		if release != nil {
			release()
		}
		t.Fatalf("hotspots admission error = %v, want %v", err, errAnalysisWarmup)
	}

	releaseLight, err := warming.acquireAnalyzeAdmission(context.Background(), "todos")
	if err != nil {
		t.Fatalf("lightweight analysis was deferred during enrichment: %v", err)
	}
	releaseLight()

	enriched := serverAtEnrichmentPhase("enrichment_complete", true, true)
	release, err := enriched.acquireAnalyzeAdmission(context.Background(), "hotspots")
	if err != nil {
		t.Fatalf("hotspots remained deferred after enrichment: %v", err)
	}
	release()
}

// A file watcher can degrade at any time, including after warmup finished.
// The daemon announces it as the `degraded` readiness phase; that phase
// describes watcher health and must keep the warmup state already reached,
// or expensive analyses are refused with "retry after enrichment_complete"
// until the daemon restarts.
func TestWatchDegradedKeepsWarmupState(t *testing.T) {
	mustAdmit := func(t *testing.T, s *Server, when string) {
		t.Helper()
		release, err := s.acquireAnalyzeAdmission(context.Background(), "hotspots")
		if err != nil {
			t.Fatalf("hotspots %s: %v", when, err)
		}
		release()
	}
	degrade := func(s *Server, reason string) {
		// The daemon's watcher callback publishes exactly this.
		s.PublishReadiness("degraded", true, map[string]any{"watch_degraded": reason})
	}

	for _, tt := range []struct {
		terminal string
		enriched bool
	}{
		{terminal: "enrichment_complete", enriched: true},
		{terminal: "warmup_incomplete", enriched: false},
	} {
		t.Run(tt.terminal, func(t *testing.T) {
			s := serverAtEnrichmentPhase(tt.terminal, true, tt.enriched)
			degrade(s, "inotify watch limit reached")
			degrade(s, "file descriptor limit reached")
			mustAdmit(t, s, "after watcher degraded")

			snap := s.readinessBroadcaster.snapshot()
			if snap["phase"] != "degraded" || snap["watch_degraded"] != "file descriptor limit reached" {
				t.Fatalf("degraded payload lost the watcher report: %v", snap)
			}
			if snap["warmup_phase"] != tt.terminal {
				t.Fatalf("warmup_phase = %v, want %q: %v", snap["warmup_phase"], tt.terminal, snap)
			}
			if phase, _ := s.ReadinessPhase(); phase != tt.terminal {
				t.Fatalf("ReadinessPhase() = %q, want %q: the handshake ack's warmup_phase must match the payload's", phase, tt.terminal)
			}
			if got, _ := snap["enriched"].(bool); got != tt.enriched {
				t.Fatalf("published enriched = %v, want %v: %v", got, tt.enriched, snap)
			}
			if got := s.warmupSnapshot().enriched; got != tt.enriched {
				t.Fatalf("warmup state enriched = %v, want %v", got, tt.enriched)
			}

			// A later warmup phase still replaces the degraded state: here a
			// successful catch-up retry completes enrichment.
			s.PublishReadiness("enrichment_complete", true, map[string]any{"enriched": true})
			if !s.warmupSnapshot().enriched {
				t.Fatal("enrichment_complete after degraded did not read as enriched")
			}
			mustAdmit(t, s, "after enrichment_complete followed degraded")
		})
	}

	t.Run("during warmup", func(t *testing.T) {
		s := serverAtEnrichmentPhase("end_batch", true, false)
		degrade(s, "inotify watch limit reached")
		if _, err := s.acquireAnalyzeAdmission(context.Background(), "hotspots"); !errors.Is(err, errAnalysisWarmup) {
			t.Fatalf("hotspots while warmup still running = %v, want %v", err, errAnalysisWarmup)
		}
	})
}

func TestAnalyzerResourcesAreDeferredBeforeHandlerStarts(t *testing.T) {
	warming := serverAtEnrichmentPhase("end_batch", true, false)
	for uri := range enrichmentDeferredResources {
		t.Run(uri, func(t *testing.T) {
			called := false
			h := warming.boundResourceHandler(uri, func(context.Context, mcp.ReadResourceRequest) ([]mcp.ResourceContents, error) {
				called = true
				return nil, nil
			})
			contents, err := h(context.Background(), mcp.ReadResourceRequest{})
			if err != nil {
				t.Fatalf("resource gate error = %v", err)
			}
			if len(contents) != 1 {
				t.Fatalf("resource gate returned %d contents, want 1", len(contents))
			}
			text, ok := contents[0].(mcp.TextResourceContents)
			if !ok || !strings.Contains(text.Text, `"retriable":true`) || !strings.Contains(text.Text, "enrichment_complete") {
				t.Fatalf("resource gate = %#v, want retriable enrichment envelope", contents)
			}
			if called {
				t.Fatal("whole-graph resource handler started during enrichment")
			}
		})
	}

	calledLight := false
	light := warming.boundResourceHandler("gortex://index-health", func(context.Context, mcp.ReadResourceRequest) ([]mcp.ResourceContents, error) {
		calledLight = true
		return nil, nil
	})
	if _, err := light(context.Background(), mcp.ReadResourceRequest{}); err != nil {
		t.Fatalf("lightweight resource was deferred: %v", err)
	}
	if !calledLight {
		t.Fatal("lightweight resource handler did not run")
	}

	enriched := serverAtEnrichmentPhase("enrichment_complete", true, true)
	calledHeavy := false
	heavy := enriched.boundResourceHandler("gortex://report", func(context.Context, mcp.ReadResourceRequest) ([]mcp.ResourceContents, error) {
		calledHeavy = true
		return nil, nil
	})
	if _, err := heavy(context.Background(), mcp.ReadResourceRequest{}); err != nil {
		t.Fatalf("whole-graph resource remained deferred after enrichment: %v", err)
	}
	if !calledHeavy {
		t.Fatal("whole-graph resource handler did not run after enrichment")
	}
}

func TestWakeupDefersBeforeTouchingGraphDuringEnrichment(t *testing.T) {
	s := serverAtEnrichmentPhase("end_batch", true, false)
	res, err := s.handleGortexWakeup(context.Background(), mcp.CallToolRequest{})
	if err != nil {
		t.Fatalf("handleGortexWakeup() error = %v", err)
	}
	text, ok := singleTextContent(res)
	if !ok {
		t.Fatalf("handleGortexWakeup() result = %#v, want text", res)
	}
	if !strings.Contains(text, `"retriable":true`) || !strings.Contains(text, "enrichment_complete") {
		t.Fatalf("wakeup gate = %s, want retriable enrichment response", text)
	}
}
