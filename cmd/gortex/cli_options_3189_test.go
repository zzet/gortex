package main

import (
	"bytes"
	"encoding/json"
	"strings"
	"testing"

	"github.com/spf13/cobra"
)

func TestTailLinesNegativeReturnsAll(t *testing.T) {
	lines, err := tailLines(strings.NewReader("a\nb\nc\n"), -1)
	if err != nil {
		t.Fatal(err)
	}
	if len(lines) != 3 {
		t.Fatalf("tailLines(-1) returned %d lines (%v), want 3", len(lines), lines)
	}
}

func TestSystemdExecArgQuoting(t *testing.T) {
	if got := systemdExecArg("/usr/local/bin/gortex"); got != "/usr/local/bin/gortex" {
		t.Fatalf("plain path changed: %q", got)
	}
	if got := systemdExecArg("/home/u/my dir/gortex"); got != `"/home/u/my dir/gortex"` {
		t.Fatalf("space path not quoted: %q", got)
	}
	if got := systemdExecArg("/opt/100%d/gortex"); got != "/opt/100%%d/gortex" {
		t.Fatalf("percent path not escaped: %q", got)
	}
}

func TestRenderMemoryRecallText(t *testing.T) {
	var buf bytes.Buffer
	cmd := &cobra.Command{}
	cmd.SetOut(&buf)
	raw := json.RawMessage(`{"total":1,"memories":[{"id":"m1","kind":"fact","title":"Cache","body":"Keep entries bounded","tags":["perf"]}]}`)
	if err := renderMemoryRecallText(cmd, raw); err != nil {
		t.Fatal(err)
	}
	out := buf.String()
	if !strings.Contains(out, "1 memory(ies)") || !strings.Contains(out, "m1") || !strings.Contains(out, "Cache") || !strings.Contains(out, "[perf]") {
		t.Fatalf("unexpected memory text output: %q", out)
	}
}

func TestRunAuditBadgeFalseUsesText(t *testing.T) {
	origDaemon := auditDaemonTool
	origBadge, origFormat := auditBadge, auditFormat
	t.Cleanup(func() {
		auditDaemonTool = origDaemon
		auditBadge, auditFormat = origBadge, origFormat
	})
	auditDaemonTool = func(_, _ string, _ map[string]any) (json.RawMessage, error) {
		return json.RawMessage(`{"symbol_count":3,"mean_score":91.2,"grade":"A"}`), nil
	}
	auditBadge = false
	auditFormat = "svg"
	var buf bytes.Buffer
	cmd := &cobra.Command{}
	cmd.SetOut(&buf)
	if err := runAudit(cmd, nil); err != nil {
		t.Fatal(err)
	}
	out := buf.String()
	if strings.Contains(out, "<svg") || !strings.Contains(out, "A · 91.2") {
		t.Fatalf("expected text summary instead of svg, got: %q", out)
	}
}
