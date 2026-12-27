package main

import (
	"bytes"
	"encoding/json"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"unicode/utf8"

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
	if got := systemdExecArg("/opt/$HOME/my dir/gortex"); got != `"/opt/$$HOME/my dir/gortex"` {
		t.Fatalf("dollar+space path not escaped/quoted: %q", got)
	}
	unit, err := renderSystemdUnit("/opt/100%d/$app dir/gortex", "/tmp/daemon.log", nil)
	if err != nil {
		t.Fatal(err)
	}
	wantLine := `ExecStart="/opt/100%%d/$$app dir/gortex" daemon start`
	if !strings.Contains(unit, wantLine) {
		t.Fatalf("unit missing expected ExecStart line %q:\n%s", wantLine, unit)
	}
}

func TestParseEvalSwebenchArgs(t *testing.T) {
	cases := []struct {
		name            string
		args            []string
		wantScript      string
		wantPython      string
		wantPassthrough []string
	}{
		{
			name:            "script then python",
			args:            []string{"--script", "a.py", "--python", "py312", "--limit", "5"},
			wantScript:      "a.py",
			wantPython:      "py312",
			wantPassthrough: []string{"--limit", "5"},
		},
		{
			name:            "python then script",
			args:            []string{"--python", "py312", "--script", "a.py", "--limit", "5"},
			wantScript:      "a.py",
			wantPython:      "py312",
			wantPassthrough: []string{"--limit", "5"},
		},
		{
			name:            "inline equals",
			args:            []string{"--script=b.py", "--python=py311", "--flag"},
			wantScript:      "b.py",
			wantPython:      "py311",
			wantPassthrough: []string{"--flag"},
		},
		{
			name:            "trailing script without value left for harness",
			args:            []string{"--limit", "1", "--script"},
			wantScript:      "eval/run_eval.py",
			wantPython:      "",
			wantPassthrough: []string{"--limit", "1", "--script"},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			gotScript, gotPython, gotPass := parseEvalSwebenchArgs(tc.args, "eval/run_eval.py", "")
			if gotScript != tc.wantScript || gotPython != tc.wantPython || !reflect.DeepEqual(gotPass, tc.wantPassthrough) {
				t.Fatalf("got (%q, %q, %v), want (%q, %q, %v)",
					gotScript, gotPython, gotPass, tc.wantScript, tc.wantPython, tc.wantPassthrough)
			}
		})
	}
}

func TestGainUsesPrivateTempDirAndCleansUp(t *testing.T) {
	tmpRoot := t.TempDir()
	t.Setenv("TMPDIR", tmpRoot)
	sharedTokens := filepath.Join(tmpRoot, "tokens.json")
	const sentinel = `{"sentinel":true}`
	if err := os.WriteFile(sharedTokens, []byte(sentinel), 0o644); err != nil {
		t.Fatal(err)
	}

	origRun := gainBenchTokensRun
	origResult, origNoHistory, origJSON := gainBenchResult, gainNoHistory, gainJSON
	t.Cleanup(func() {
		gainBenchTokensRun = origRun
		gainBenchResult, gainNoHistory, gainJSON = origResult, origNoHistory, origJSON
	})
	gainBenchResult = ""
	gainNoHistory = true
	gainJSON = true

	// Run from a clean directory so findLatestBenchTokens does not auto-discover a repo artifact.
	t.Chdir(t.TempDir())
	var capturedDir string
	gainBenchTokensRun = func(outPath string) error {
		capturedDir = filepath.Dir(outPath)
		if capturedDir == tmpRoot {
			t.Fatalf("gain wrote directly into shared TMPDIR %q", tmpRoot)
		}
		return os.WriteFile(outPath, []byte(`{"entries":[]}`), 0o644)
	}

	var buf bytes.Buffer
	cmd := &cobra.Command{}
	cmd.SetOut(&buf)
	cmd.SetErr(&bytes.Buffer{})
	_ = runGain(cmd, nil)

	if capturedDir == "" {
		t.Fatal("expected gainBenchTokensRun to be called")
	}
	if _, err := os.Stat(capturedDir); !os.IsNotExist(err) {
		t.Fatalf("private temp dir %q was not cleaned up: err=%v", capturedDir, err)
	}
	got, err := os.ReadFile(sharedTokens)
	if err != nil {
		t.Fatal(err)
	}
	if string(got) != sentinel {
		t.Fatalf("shared tokens.json was modified: got %q", string(got))
	}
}

func TestRenderMemoryRecallText(t *testing.T) {
	var buf bytes.Buffer
	cmd := &cobra.Command{}
	cmd.SetOut(&buf)
	raw := json.RawMessage(`{"total":1,"memories":[{"id":"m1","kind":"fact","title":"Cache","body":"Keep entries bounded","tags":["perf"],"untrusted":true,"origin":{"workspace":"other-ws"},"trust_note":"written in another workspace"}]}`)
	if err := renderMemoryRecallText(cmd, raw); err != nil {
		t.Fatal(err)
	}
	out := buf.String()
	for _, want := range []string{"1 memory(ies)", "m1", "Cache", "[perf]", "from workspace other-ws", "written in another workspace"} {
		if !strings.Contains(out, want) {
			t.Fatalf("memory text output missing %q: %q", want, out)
		}
	}
}

func TestRenderMemoryExcerptRunesAndExtraSections(t *testing.T) {
	longUTF8 := strings.Repeat("é", memoryTextWidth+10)
	got := memoryExcerpt(longUTF8)
	if !utf8.ValidString(got) {
		t.Fatalf("memoryExcerpt produced invalid UTF-8: %q", got)
	}
	if len([]rune(got)) != memoryTextWidth {
		t.Fatalf("memoryExcerpt rune length = %d, want %d", len([]rune(got)), memoryTextWidth)
	}

	var distillBuf bytes.Buffer
	dCmd := &cobra.Command{}
	dCmd.SetOut(&distillBuf)
	if err := renderMemoryDistillText(dCmd, json.RawMessage(`{"note_count":1,"decisions":[{"id":"n1","body":"ship option A"}]}`)); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(distillBuf.String(), "decisions:") || !strings.Contains(distillBuf.String(), "ship option A") {
		t.Fatalf("distill text missing decisions section: %q", distillBuf.String())
	}

	var surfBuf bytes.Buffer
	sCmd := &cobra.Command{}
	sCmd.SetOut(&surfBuf)
	if err := renderMemorySurfaceText(sCmd, json.RawMessage(`{"total":0,"anchor_diagnostic":"stale anchors"}`)); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(surfBuf.String(), "stale anchors") {
		t.Fatalf("surface text missing anchor_diagnostic: %q", surfBuf.String())
	}

	surfBuf.Reset()
	if err := renderMemorySurfaceText(sCmd, json.RawMessage(`{"total":2,"truncated":true,"memories":[{"id":"m1","score":1.5,"body":"hi"}]}`)); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(surfBuf.String(), "truncated") {
		t.Fatalf("surface text missing truncated marker: %q", surfBuf.String())
	}
}

func TestRunMemoryToolDefaultJSONAndTextOptIn(t *testing.T) {
	origDaemon := memoryDaemonTool
	origFormat := memoryFormat
	t.Cleanup(func() {
		memoryDaemonTool = origDaemon
		memoryFormat = origFormat
	})
	const sample = `{"total":1,"memories":[{"id":"m1","kind":"fact","body":"hello"}]}`
	memoryDaemonTool = func(_, _ string, _ map[string]any) (json.RawMessage, error) {
		return json.RawMessage(sample), nil
	}

	// Default flag value must remain json.
	if def := memoryCmd.PersistentFlags().Lookup("format").DefValue; def != "json" {
		t.Fatalf("memory --format default = %q, want json", def)
	}

	var jsonBuf bytes.Buffer
	jsonCmd := &cobra.Command{}
	jsonCmd.SetOut(&jsonBuf)
	memoryFormat = "json"
	if err := runMemoryTool(jsonCmd, "query_memories", nil, renderMemoryRecallText); err != nil {
		t.Fatal(err)
	}
	var parsed map[string]any
	if err := json.Unmarshal(jsonBuf.Bytes(), &parsed); err != nil {
		t.Fatalf("default memory output is not JSON: %q (%v)", jsonBuf.String(), err)
	}

	var textBuf bytes.Buffer
	textCmd := &cobra.Command{}
	textCmd.SetOut(&textBuf)
	memoryFormat = "text"
	if err := runMemoryTool(textCmd, "query_memories", nil, renderMemoryRecallText); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(textBuf.String(), "1 memory(ies)") {
		t.Fatalf("opt-in text output unexpected: %q", textBuf.String())
	}
}

func TestRunAuditBadgeTrueWithJSONFormatConflicts(t *testing.T) {
	origDaemon := auditDaemonTool
	origBadge, origFormat := auditBadge, auditFormat
	t.Cleanup(func() {
		auditDaemonTool = origDaemon
		auditBadge, auditFormat = origBadge, origFormat
	})
	auditDaemonTool = func(_, _ string, _ map[string]any) (json.RawMessage, error) {
		return json.RawMessage(`{"symbol_count":3,"mean_score":91.2,"grade":"A"}`), nil
	}
	cmd := &cobra.Command{}
	cmd.Flags().BoolVar(&auditBadge, "badge", true, "")
	cmd.Flags().StringVar(&auditFormat, "format", "svg", "")
	if err := cmd.Flags().Parse([]string{"--badge=true", "--format=json"}); err != nil {
		t.Fatal(err)
	}
	err := runAudit(cmd, nil)
	if err == nil || !strings.Contains(err.Error(), "--badge") {
		t.Fatalf("expected conflict error for --badge=true --format=json, got: %v", err)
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
