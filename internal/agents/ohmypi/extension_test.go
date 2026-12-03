package ohmypi

import (
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"github.com/zzet/gortex/internal/agents"
	"github.com/zzet/gortex/internal/agents/agentstest"
)

func TestExtension_RuntimeExecutionWithBun(t *testing.T) {
	bunPath, err := exec.LookPath("bun")
	if err != nil {
		t.Skip("bun not on PATH; skipping gortex.ts runtime execution test")
	}

	env, _ := agentstest.NewEnv(t)
	env.Mode = agents.ModeGlobal
	env.InstallHooks = true

	binDir := t.TempDir()
	callLog := filepath.Join(binDir, "calls.log")
	fakeGortex := filepath.Join(binDir, "gortex")
	fakeScript := `#!/usr/bin/env bash
set -euo pipefail
echo "$*" >> ` + callLog + `
if [[ "${1:-}" == "hook" ]]; then
  payload="$(cat)"
  if [[ "$payload" == *'"event":"session_start"'* ]]; then
    if [[ "$payload" == *'untracked'* ]]; then
      echo '{"orientation":"cwd /tmp/untracked is not covered by any tracked repo."}'
    else
      echo '{"orientation":"Gortex ready"}'
    fi
  elif [[ "$payload" == *'"event":"prompt"'* ]]; then
    echo '{"additional_context":"Symbol: Serve"}'
  elif [[ "$payload" == *'"event":"tool_call"'* ]]; then
    if [[ "$payload" == *'blocked.go'* ]]; then
      echo '{"block":true,"reason":"Use Gortex read"}'
    else
      echo '{"additional_context":"Tip: use read.source"}'
    fi
  elif [[ "$payload" == *'"event":"stop"'* ]]; then
    if [[ "$payload" == *'"stop_hook_active":false'* ]]; then
      echo '{"block":true,"reason":"Verify tests before finishing"}'
    else
      echo '{}'
    fi
  else
    echo '{}'
  fi
  exit 0
fi
if [[ "${1:-}" == "call" && "${2:-}" == "read" ]]; then
  echo '{"nodes":[{"id":"a.go::a.go","name":"a.go","kind":"file","start_line":1},{"id":"a.go::Serve","name":"Serve","kind":"function","start_line":42}]}'
  exit 0
fi
if [[ "${1:-}" == "call" && "${2:-}" == "index_health" ]]; then
  echo '{"ready":true,"nodes":42}'
  exit 0
fi
echo '{}'
`
	if err := os.WriteFile(fakeGortex, []byte(fakeScript), 0o755); err != nil {
		t.Fatal(err)
	}

	env.HookCommand = fakeGortex + " hook"
	if err := os.MkdirAll(filepath.Join(env.Home, ".omp"), 0o755); err != nil {
		t.Fatal(err)
	}
	if _, err := New().Apply(env, agents.ApplyOpts{}); err != nil {
		t.Fatalf("apply: %v", err)
	}

	// Seed a sibling MCP server so we can verify /gortex mcp remove preserves it.
	if _, err := agents.MergeJSON(nil, GlobalMCPPath(env.Home), func(root map[string]any, _ bool) (bool, error) {
		servers := root["mcpServers"].(map[string]any)
		servers["sibling"] = map[string]any{"command": "sibling-mcp"}
		return true, nil
	}, agents.ApplyOpts{}); err != nil {
		t.Fatal(err)
	}

	extPath := ExtensionPath(env.Home)
	driver := `
import mod from ` + jsonLiteral(extPath) + `;

const handlers = new Map();
const commands = new Map();
const sent = [];
const notices = [];
mod({
  setLabel() {},
  logger: { info() {} },
  on(ev, fn) {
    const list = handlers.get(ev) ?? [];
    list.push(fn);
    handlers.set(ev, list);
  },
  registerCommand(name, opts) { commands.set(name, opts); },
  async sendUserMessage(text) { sent.push(text); },
});

const ctx = { cwd: ` + jsonLiteral(env.Root) + `, hasUI: true, ui: { notify(msg) { notices.push(msg); } } };
for (const fn of handlers.get("session_start") ?? []) await fn({ type: "session_start" }, ctx);
const promptRes = await handlers.get("before_agent_start")[0]({ type: "before_agent_start", reason: "prompt", prompt: "hi", systemPrompt: [] }, ctx);
const blocked = await handlers.get("tool_call")[0]({ type: "tool_call", toolCallId: "1", toolName: "read", input: { path: "blocked.go" } }, ctx);
await handlers.get("tool_call")[0]({ type: "tool_call", toolCallId: "2", toolName: "read", input: { path: "a.go" } }, ctx);
const tr = await handlers.get("tool_result")[0]({
  type: "tool_result",
  toolCallId: "2",
  toolName: "read",
  input: { path: "a.go" },
  content: [{ type: "text", text: "original" }],
  isError: false,
}, ctx);

// 1. First agent_end triggers continuation.
await handlers.get("agent_end")[0]({ type: "agent_end", messages: [] }, ctx);
// 2. Duplicate agent_end in same turn is ignored.
await handlers.get("agent_end")[0]({ type: "agent_end", messages: [] }, ctx);
// 3. Synthetic continuation turn completes cleanly (decision.block !== true) -> resets stopHookActive!
await handlers.get("before_agent_start")[0]({ type: "before_agent_start", reason: "prompt", prompt: "Verify tests before finishing", systemPrompt: [] }, ctx);
await handlers.get("agent_end")[0]({ type: "agent_end", messages: [] }, ctx);
// 4. Subsequent turn can trigger continuation again without being stuck in stopHookActive=true.
await handlers.get("before_agent_start")[0]({ type: "before_agent_start", reason: "prompt", prompt: "next task", systemPrompt: [] }, ctx);
await handlers.get("agent_end")[0]({ type: "agent_end", messages: [] }, ctx);

// 5. Exercise /gortex status, /gortex mcp remove, /gortex mcp sync.
await commands.get("gortex").handler("status", ctx);
await commands.get("gortex").handler("mcp remove", ctx);
await commands.get("gortex").handler("mcp sync", ctx);

// 6. Untracked repo skips tool_result gortex call.
for (const fn of handlers.get("session_start") ?? []) await fn({ type: "session_start" }, { cwd: "/tmp/untracked", hasUI: false });
const trUntracked = await handlers.get("tool_result")[0]({
  type: "tool_result",
  toolCallId: "3",
  toolName: "read",
  input: { path: "a.go" },
  content: [{ type: "text", text: "raw" }],
  isError: false,
}, { cwd: "/tmp/untracked", hasUI: false });

console.log(JSON.stringify({ promptRes, blocked, tr, trUntracked, sent, notices }));
`
	cmd := exec.Command(bunPath, "-e", driver)
	cmd.Env = append(os.Environ(),
		"HOME="+env.Home,
		"PI_CODING_AGENT_DIR=~/.omp/agent",
		"GORTEX_BIN="+fakeGortex,
		"GORTEX_HOOK_MODE=",
	)
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("bun execution failed: %v\n%s", err, string(out))
	}

	var res struct {
		PromptRes struct {
			Message struct {
				Content string `json:"content"`
			} `json:"message"`
		} `json:"promptRes"`
		Blocked struct {
			Block  bool   `json:"block"`
			Reason string `json:"reason"`
		} `json:"blocked"`
		Tr struct {
			Content []struct {
				Type string `json:"type"`
				Text string `json:"text"`
			} `json:"content"`
		} `json:"tr"`
		TrUntracked any      `json:"trUntracked"`
		Sent        []string `json:"sent"`
		Notices     []string `json:"notices"`
	}
	if err := json.Unmarshal(out, &res); err != nil {
		t.Fatalf("parse driver output: %v\n%s", err, string(out))
	}

	if !strings.Contains(res.PromptRes.Message.Content, "Gortex ready") || !strings.Contains(res.PromptRes.Message.Content, "Symbol: Serve") {
		t.Fatalf("unexpected prompt orientation/context: %+v", res.PromptRes)
	}
	if !res.Blocked.Block || res.Blocked.Reason != "Use Gortex read" {
		t.Fatalf("expected blocked read, got %+v", res.Blocked)
	}
	if len(res.Tr.Content) != 3 || !strings.Contains(res.Tr.Content[2].Text, "function Serve:42") {
		t.Fatalf("expected 3 content items with Serve:42, got %+v", res.Tr.Content)
	}
	if res.TrUntracked != nil {
		t.Fatalf("untracked repo should skip augmentation, got %+v", res.TrUntracked)
	}
	if len(res.Sent) != 2 {
		t.Fatalf("expected 2 stop continuations (1st turn + next task after clean reset), got %+v", res.Sent)
	}
	if len(res.Notices) < 3 {
		t.Fatalf("expected status + mcp remove + mcp sync notices, got %+v", res.Notices)
	}
	for _, want := range []string{"- bin:", "- hook mode:", "- tracked repo", "- user mcp", "- project mcp", "- daemon health:"} {
		if !strings.Contains(res.Notices[0], want) {
			t.Fatalf("/gortex status missing %q:\n%s", want, res.Notices[0])
		}
	}
	mcpAfter := agentstest.ReadJSON(t, GlobalMCPPath(env.Home))
	servers := mcpAfter["mcpServers"].(map[string]any)
	if _, ok := servers["sibling"]; !ok {
		t.Fatalf("sibling MCP server lost after /gortex mcp remove+sync: %v", servers)
	}
	if _, ok := servers["gortex"]; !ok {
		t.Fatalf("gortex MCP server missing after /gortex mcp sync: %v", servers)
	}

	logBytes, _ := os.ReadFile(callLog)
	if strings.Contains(string(logBytes), "/tmp/untracked") && strings.Contains(string(logBytes), "call read --index /tmp/untracked") {
		t.Fatalf("gortex call read should not spawn for untracked repo:\n%s", string(logBytes))
	}
}

func TestExtension_PerCwdTrackingCacheAndDaemonRecovery(t *testing.T) {
	bunPath, err := exec.LookPath("bun")
	if err != nil {
		t.Skip("bun not on PATH; skipping per-cwd tracking cache test")
	}

	env, _ := agentstest.NewEnv(t)
	env.Mode = agents.ModeGlobal
	env.InstallHooks = true

	binDir := t.TempDir()
	callLog := filepath.Join(binDir, "calls.log")
	daemonDownFile := filepath.Join(binDir, "daemon_down")
	repoA := filepath.Join(binDir, "repo-a")
	repoB := filepath.Join(binDir, "repo-b")
	repoC := filepath.Join(binDir, "repo-c")
	untracked := filepath.Join(binDir, "untracked")
	for _, d := range []string{repoA, repoB, repoC, untracked} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatal(err)
		}
	}

	fakeGortex := filepath.Join(binDir, "gortex")
	fakeScript := `#!/usr/bin/env bash
set -euo pipefail
echo "$*" >> ` + callLog + `
if [[ "${1:-}" == "call" && "${2:-}" == "workspace" ]]; then
  if [[ -f ` + daemonDownFile + ` ]]; then
    exit 1
  fi
  if [[ "$*" == *"untracked"* ]]; then
    echo '{"error":"repo_not_tracked"}'
  else
    echo '{"workspace":"ok"}'
  fi
  exit 0
fi
if [[ "${1:-}" == "call" && "${2:-}" == "read" ]]; then
  if [[ "$*" == *"repo-a"* ]]; then
    echo '{"nodes":[{"id":"a.go::Alpha","name":"Alpha","kind":"function","start_line":10}]}'
  elif [[ "$*" == *"repo-b"* ]]; then
    echo '{"nodes":[{"id":"b.go::Beta","name":"Beta","kind":"function","start_line":20}]}'
  elif [[ "$*" == *"repo-c"* ]]; then
    echo '{"nodes":[{"id":"c.go::Gamma","name":"Gamma","kind":"function","start_line":30}]}'
  else
    echo '{}'
  fi
  exit 0
fi
echo '{}'
`
	if err := os.WriteFile(fakeGortex, []byte(fakeScript), 0o755); err != nil {
		t.Fatal(err)
	}

	env.HookCommand = fakeGortex + " hook"
	if err := os.MkdirAll(filepath.Join(env.Home, ".omp"), 0o755); err != nil {
		t.Fatal(err)
	}
	if _, err := New().Apply(env, agents.ApplyOpts{}); err != nil {
		t.Fatalf("apply: %v", err)
	}

	extPath := ExtensionPath(env.Home)
	driver := `
import { rmSync, writeFileSync } from "node:fs";
import mod from ` + jsonLiteral(extPath) + `;

const handlers = new Map();
mod({
  setLabel() {},
  logger: { info() {} },
  on(ev, fn) {
    const list = handlers.get(ev) ?? [];
    list.push(fn);
    handlers.set(ev, list);
  },
  registerCommand() {},
  async sendUserMessage() {},
});

const toolResult = handlers.get("tool_result")[0];
const readEvent = (id, file) => ({
  type: "tool_result",
  toolCallId: id,
  toolName: "read",
  input: { filePath: file },
  content: [{ type: "text", text: "raw" }],
  isError: false,
});

// 1. Tracked repo A -> enriches with Alpha.
const trA = await toolResult(readEvent("1", "a.go"), { cwd: ` + jsonLiteral(repoA) + ` });
// 2. Switch to untracked repo -> skips enrichment without poisoning repo A.
const trU = await toolResult(readEvent("2", "u.go"), { cwd: ` + jsonLiteral(untracked) + ` });
// 3. Switch to tracked repo B -> enriches with Beta.
const trB = await toolResult(readEvent("3", "b.go"), { cwd: ` + jsonLiteral(repoB) + ` });
// 4. Transient daemon failure on repo C -> fails open without caching false.
writeFileSync(` + jsonLiteral(daemonDownFile) + `, "down");
const trCDown = await toolResult(readEvent("4", "c.go"), { cwd: ` + jsonLiteral(repoC) + ` });
// 5. Daemon recovers -> repo C re-probes and enriches with Gamma.
rmSync(` + jsonLiteral(daemonDownFile) + `, { force: true });
const trCRecovered = await toolResult(readEvent("5", "c.go"), { cwd: ` + jsonLiteral(repoC) + ` });

console.log(JSON.stringify({ trA, trU, trB, trCDown, trCRecovered }));
`
	cmd := exec.Command(bunPath, "-e", driver)
	cmd.Env = append(os.Environ(),
		"HOME="+env.Home,
		"PI_CODING_AGENT_DIR=~/.omp/agent",
		"GORTEX_BIN="+fakeGortex,
		"GORTEX_HOOK_MODE=",
	)
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("bun execution failed: %v\n%s", err, string(out))
	}

	var res struct {
		TrA          *struct{ Content []struct{ Text string } } `json:"trA"`
		TrU          any                                        `json:"trU"`
		TrB          *struct{ Content []struct{ Text string } } `json:"trB"`
		TrCDown      any                                        `json:"trCDown"`
		TrCRecovered *struct{ Content []struct{ Text string } } `json:"trCRecovered"`
	}
	if err := json.Unmarshal(out, &res); err != nil {
		t.Fatalf("parse driver output: %v\n%s", err, string(out))
	}

	if res.TrA == nil || len(res.TrA.Content) != 2 || !strings.Contains(res.TrA.Content[1].Text, "Alpha:10") {
		t.Fatalf("expected repo A enrichment with Alpha:10, got %+v", res.TrA)
	}
	if res.TrU != nil {
		t.Fatalf("expected untracked repo to skip enrichment, got %+v", res.TrU)
	}
	if res.TrB == nil || len(res.TrB.Content) != 2 || !strings.Contains(res.TrB.Content[1].Text, "Beta:20") {
		t.Fatalf("expected repo B enrichment with Beta:20, got %+v", res.TrB)
	}
	if res.TrCDown != nil {
		t.Fatalf("expected repo C to fail open while daemon down, got %+v", res.TrCDown)
	}
	if res.TrCRecovered == nil || len(res.TrCRecovered.Content) != 2 || !strings.Contains(res.TrCRecovered.Content[1].Text, "Gamma:30") {
		t.Fatalf("expected repo C to recover after daemon returned, got %+v", res.TrCRecovered)
	}
}

func TestExtension_McpPermissionsPreserved(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("POSIX file modes are not enforced on Windows")
	}
	bunPath, err := exec.LookPath("bun")
	if err != nil {
		t.Skip("bun not on PATH; skipping gortex.ts MCP permission test")
	}

	env, _ := agentstest.NewEnv(t)
	env.Mode = agents.ModeGlobal
	env.InstallHooks = true
	if err := os.MkdirAll(filepath.Join(env.Home, ".omp"), 0o755); err != nil {
		t.Fatal(err)
	}
	if _, err := New().Apply(env, agents.ApplyOpts{}); err != nil {
		t.Fatalf("apply: %v", err)
	}
	mcpPath := GlobalMCPPath(env.Home)
	if err := os.Remove(mcpPath); err != nil {
		t.Fatal(err)
	}

	extPath := ExtensionPath(env.Home)
	driver := `
import { chmodSync, statSync, writeFileSync } from "node:fs";
import mod from ` + jsonLiteral(extPath) + `;

const commands = new Map();
mod({
  setLabel() {},
  logger: { info() {} },
  on() {},
  registerCommand(name, opts) { commands.set(name, opts); },
  async sendUserMessage() {},
});

const ctx = { cwd: ` + jsonLiteral(env.Root) + `, hasUI: false };
const mcpPath = ` + jsonLiteral(mcpPath) + `;
const cmd = commands.get("gortex");

// 1. Fresh sync creates mcp.json with 0o600.
await cmd.handler("mcp sync", ctx);
const modeAfterCreate = statSync(mcpPath).mode & 0o777;

// 2. Existing 0o600 file with sibling server preserves 0o600 across sync & remove.
writeFileSync(mcpPath, JSON.stringify({ mcpServers: { sibling: { command: "x" } } }, null, 2) + "\n", { mode: 0o600 });
chmodSync(mcpPath, 0o600);
await cmd.handler("mcp sync", ctx);
const modeAfterSync600 = statSync(mcpPath).mode & 0o777;
await cmd.handler("mcp remove", ctx);
const modeAfterRemove600 = statSync(mcpPath).mode & 0o777;

// 3. Existing 0o640 file preserves 0o640 across sync & remove.
chmodSync(mcpPath, 0o640);
await cmd.handler("mcp sync", ctx);
const modeAfterSync640 = statSync(mcpPath).mode & 0o777;
await cmd.handler("mcp remove", ctx);
const modeAfterRemove640 = statSync(mcpPath).mode & 0o777;

console.log(JSON.stringify({
  modeAfterCreate,
  modeAfterSync600,
  modeAfterRemove600,
  modeAfterSync640,
  modeAfterRemove640,
}));
`
	cmd := exec.Command(bunPath, "-e", driver)
	cmd.Env = append(os.Environ(),
		"HOME="+env.Home,
		"PI_CODING_AGENT_DIR=~/.omp/agent",
		"GORTEX_BIN=gortex",
		"GORTEX_HOOK_MODE=",
	)
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("bun execution failed: %v\n%s", err, string(out))
	}

	var res struct {
		ModeAfterCreate    os.FileMode `json:"modeAfterCreate"`
		ModeAfterSync600   os.FileMode `json:"modeAfterSync600"`
		ModeAfterRemove600 os.FileMode `json:"modeAfterRemove600"`
		ModeAfterSync640   os.FileMode `json:"modeAfterSync640"`
		ModeAfterRemove640 os.FileMode `json:"modeAfterRemove640"`
	}
	if err := json.Unmarshal(out, &res); err != nil {
		t.Fatalf("parse output: %v\n%s", err, string(out))
	}
	if res.ModeAfterCreate != 0o600 {
		t.Fatalf("modeAfterCreate = %04o, want 0600", res.ModeAfterCreate)
	}
	if res.ModeAfterSync600 != 0o600 {
		t.Fatalf("modeAfterSync600 = %04o, want 0600", res.ModeAfterSync600)
	}
	if res.ModeAfterRemove600 != 0o600 {
		t.Fatalf("modeAfterRemove600 = %04o, want 0600", res.ModeAfterRemove600)
	}
	if res.ModeAfterSync640 != 0o640 {
		t.Fatalf("modeAfterSync640 = %04o, want 0640", res.ModeAfterSync640)
	}
	if res.ModeAfterRemove640 != 0o640 {
		t.Fatalf("modeAfterRemove640 = %04o, want 0640", res.ModeAfterRemove640)
	}
}
