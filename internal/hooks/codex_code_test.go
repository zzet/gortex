package hooks

import (
	"strconv"
	"strings"
	"testing"
)

func TestCodeModeShellCommands(t *testing.T) {
	tests := []struct {
		source string
		want   []string
	}{
		{`text(await tools.exec_command({cmd: "rg TODO ."}));`, []string{"rg TODO ."}},
		{`tools.exec_command({cmd: 'sed -n \'1,20p\' internal/x.go', workdir: "/repo"})`, []string{"sed -n '1,20p' internal/x.go"}},
		{`tools.exec_command({"cmd": "cat internal/x.go"})`, []string{"cat internal/x.go"}},
		{"await Promise.allSettled([tools.exec_command({cmd:\"rg TODO .\"}), tools.exec_command({cmd:\"go build ./...\"})])", []string{"rg TODO .", "go build ./..."}},
		{"tools.exec_command({cmd: `ls src`})", []string{"ls src"}},
		{"tools.exec_command({cmd: `rg ${q}`})", nil},
		{`["rg Foo"].map((cmd) => tools.exec_command({cmd}))`, nil},
		{"// tools.exec_command({cmd: \"rg hidden\"})\nconst note = \"exec_command({cmd: \\\"rg hidden\\\"})\";\ntools.exec_command({cmd: \"go test ./...\"})", []string{"go test ./..."}},
		{`not_exec_command({cmd: "rg hidden"}); tools.exec_command({cmd: "ls"})`, []string{"ls"}},
	}
	for _, tt := range tests {
		got := CodeModeShellCommands(tt.source)
		if strings.Join(got, "\n") != strings.Join(tt.want, "\n") {
			t.Fatalf("source %s\ngot %#v want %#v", tt.source, got, tt.want)
		}
	}
}

func codeModePayload(tool, script string) []byte {
	return []byte(`{"hook_event_name":"PreToolUse","tool_name":` + strconv.Quote(tool) +
		`,"session_id":"codex-shape","cwd":"/repo","tool_input":{"command":` + strconv.Quote(script) + `}}`)
}

func TestRunCodexCodeModeReusesBashHandling(t *testing.T) {
	withDaemonReachable(t, true)
	script := `tools.exec_command({cmd: "rg Foo"})`
	for _, tc := range []struct {
		name string
		err  error
	}{
		{"miss", nil},
		{"probe unavailable", errDaemonUnreachable},
	} {
		t.Run(tc.name, func(t *testing.T) {
			stubProbe(t, nil, tc.err)
			if out := captureStdout(t, func() { runCodex(codexBashPayload("rg Foo"), 0) }); out != "" {
				t.Fatalf("Bash emitted guidance without evidence: %s", out)
			}
			for _, tool := range []string{"exec", "code_mode_exec"} {
				if out := captureStdout(t, func() { runCodex(codeModePayload(tool, script), 0) }); out != "" {
					t.Fatalf("%s emitted guidance without evidence: %s", tool, out)
				}
			}
		})
	}

	stubProbe(t, []grepSymbolHit{{Name: "Foo", FilePath: "internal/a.go", Line: 7}}, nil)
	bash := captureStdout(t, func() { runCodex(codexBashPayload("rg Foo"), 0) })
	want := decodeHookOutput(t, bash).HookSpecificOutput
	if want == nil || want.PermissionDecision != "" || !strings.Contains(want.AdditionalContext, "Foo — internal/a.go:7") {
		t.Fatalf("missing Bash symbol evidence: %s", bash)
	}
	for _, tool := range []string{"exec", "code_mode_exec"} {
		out := captureStdout(t, func() { runCodex(codeModePayload(tool, script), 0) })
		hso := decodeHookOutput(t, out).HookSpecificOutput
		if hso == nil || hso.AdditionalContext != want.AdditionalContext || hso.PermissionDecision != "" {
			t.Fatalf("%s output=%s", tool, out)
		}
	}

	stubFileIndexScopeBy(t, func(_, path string) fileIndexStatus {
		if path == "internal/a.go" {
			return indexedStatus(3)
		}
		return indexedStatus(0)
	})
	cat := `tools.exec_command({cmd: "cat internal/a.go"})`
	denied := captureStdout(t, func() { runCodex(codexBashPayload("cat internal/a.go"), 0, CodexModeDeny) })
	execDenied := captureStdout(t, func() { runCodex(codeModePayload("exec", cat), 0, CodexModeDeny) })
	bashDeny := decodeHookOutput(t, denied).HookSpecificOutput
	execDeny := decodeHookOutput(t, execDenied).HookSpecificOutput
	if bashDeny == nil || execDeny == nil || execDeny.PermissionDecision != "deny" || execDeny.PermissionDecisionReason != bashDeny.PermissionDecisionReason {
		t.Fatalf("bash=%s exec=%s", denied, execDenied)
	}
	rewritten := captureStdout(t, func() { runCodex(codeModePayload("exec", cat), 0, CodexModeRewrite) })
	hso := decodeHookOutput(t, rewritten).HookSpecificOutput
	if hso == nil || hso.PermissionDecision != "" || hso.UpdatedInput != nil || hso.AdditionalContext == "" {
		t.Fatalf("rewrite mode must stay advisory: %s", rewritten)
	}
}
