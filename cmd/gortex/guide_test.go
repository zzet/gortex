package main

import (
	"bytes"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// TestGuideCmd_PrintsRelocatedReference verifies the `gortex guide` verb
// returns the relocated reference content — the CLI path for harnesses
// without MCP-resource support.
func TestGuideCmd_PrintsRelocatedReference(t *testing.T) {
	run := func(args ...string) string {
		var buf bytes.Buffer
		guideCmd.SetOut(&buf)
		guideCmd.SetErr(&buf)
		guideCmd.Run(guideCmd, args)
		return buf.String()
	}

	full := run()
	if !strings.Contains(full, "# Gortex Guide") {
		t.Error("full guide missing header")
	}
	if !strings.Contains(full, "bedrock` / `deepseek` / `requesty`") {
		t.Error("full guide missing the provider matrix")
	}

	providers := run("providers")
	if !strings.Contains(providers, "AWS Bedrock Converse") {
		t.Error("`gortex guide providers` missing provider detail")
	}

	analyze := run("analyze")
	if !strings.Contains(analyze, "analyze") {
		t.Error("`gortex guide analyze` missing the analyze catalog")
	}
}

// TestGuideCmd_ViewsTopicMatchesCLIReference pins the views topic across
// the three surfaces a shell-only caller can reach: the `gortex guide`
// help text, the rendered views section, and docs/cli.md's strict call
// example. If one drifts, the others fail here.
func TestGuideCmd_ViewsTopicMatchesCLIReference(t *testing.T) {
	if !strings.Contains(guideCmd.Long, "gortex guide views") {
		t.Error("guide help does not list the views topic example")
	}
	var buf bytes.Buffer
	guideCmd.SetOut(&buf)
	guideCmd.SetErr(&buf)
	guideCmd.Run(guideCmd, []string{"views"})
	views := buf.String()
	for _, cue := range []string{
		"`change.impact`", "`relations.callers`", "`relations.usages`",
		"`relations.references`", "`relations.dependencies`", "`relations.dependents`",
		"`relations.implementations`", "`trace.call_chain`", "`trace.walk`",
		"TierAuthority", "strict_relation_fallback_reason", "--require-fresh",
		"dispatch only",
	} {
		if !strings.Contains(views, cue) {
			t.Errorf("`gortex guide views` missing %q", cue)
		}
	}

	body, err := os.ReadFile(filepath.Join(repoRootForDocs(t), "docs", "cli.md"))
	if err != nil {
		t.Fatalf("read docs/cli.md: %v", err)
	}
	for _, cue := range []string{
		"gortex guide views",
		"--arg view=",
		"strict_relation_fallback_reason",
		"dispatch only",
		"relations.callers",
		"trace.walk",
	} {
		if !strings.Contains(string(body), cue) {
			t.Errorf("docs/cli.md missing %q; keep it in step with `gortex guide views`", cue)
		}
	}
}
