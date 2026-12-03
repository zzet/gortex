// Gortex native TypeScript extension for Oh My Pi (OMP).
//
// Bridges OMP lifecycle events (`session_start`, `before_agent_start`,
// `tool_call`, `tool_result`, `agent_end`, `session_shutdown`) to
// `gortex hook --agent=oh-my-pi` via Gortex's BridgeEvent/BridgeDecision
// protocol, appends bounded graph context on `tool_result` for
// read/grep/glob/find in tracked repos, and exposes `/gortex` for
// status, mode switching, and MCP configuration management.
//
// Zero external runtime dependencies — uses Node/Bun built-ins only.
// Templated at install time via two JSON-literal sentinels:
//   GORTEX_BIN        -> string: resolved `gortex` binary path
//   GORTEX_HOOK_ARGV  -> array:  full hook argv, argv[0] included

import { execFile, execFileSync } from "node:child_process";
import { randomUUID } from "node:crypto";
import { chmodSync, mkdirSync, readFileSync, renameSync, rmSync, statSync, writeFileSync } from "node:fs";
import { homedir } from "node:os";
import path from "node:path";

const GORTEX_BIN = {{GORTEX_BIN}};
const HOOK_ARGV = {{GORTEX_HOOK_ARGV}};

type HookMode = "deny" | "enrich" | "consult-unlock" | "nudge";

interface SidecarConfig {
  hookMode?: HookMode;
}

interface BridgeDecision {
  block?: boolean;
  reason?: string;
  additional_context?: string;
  orientation?: string;
}

interface ContentPart {
  type: string;
  text?: string;
}

interface ExtensionContext {
  cwd?: string;
  hasUI?: boolean;
  ui?: { notify(message: string, level?: string): void };
}

interface ExtensionAPI {
  setLabel?(label: string): void;
  logger?: { info?(msg: string, meta?: Record<string, unknown>): void };
  on(event: string, handler: (event: any, ctx: ExtensionContext) => Promise<any> | any): void;
  registerCommand(
    name: string,
    opts: { description: string; handler: (args: string, ctx: ExtensionContext) => Promise<void> },
  ): void;
  sendUserMessage(content: string): Promise<void>;
}

const HOOK_TIMEOUT_MS = 3000;
const CALL_TIMEOUT_MS = 1500;
const APPEND_LIMIT_BYTES = 4096;
const MAX_PARKED_TIPS = 256;
const MAX_TRACKED_CACHE = 64;
const QUERY_TOKEN_LIMIT = 4;
const IDENTIFIER_RE = /[A-Za-z_][A-Za-z0-9_]{2,}/g;
const ENCODER = new TextEncoder();

const AUGMENTABLE_TOOLS = new Set(["read", "grep", "glob", "find"]);
const VALID_MODES = new Set<HookMode>(["deny", "enrich", "consult-unlock", "nudge"]);

/** Resolves OMP's active agent directory, matching Go's ohmypi.AgentDir semantics. */
function resolveAgentDir(): string {
  const home = homedir();
  const explicit = process.env.PI_CODING_AGENT_DIR?.trim();
  if (explicit) {
    let expanded = explicit;
    if (explicit === "~") expanded = home;
    else if (explicit.startsWith("~/")) expanded = path.join(home, explicit.slice(2));
    return path.resolve(expanded);
  }
  const configDir = process.env.PI_CONFIG_DIR?.trim() || ".omp";
  const ompProfile = process.env.OMP_PROFILE;
  const profile = (ompProfile !== undefined ? ompProfile : process.env.PI_PROFILE)?.trim() ?? "";
  const root = path.join(home, configDir);
  return profile ? path.join(root, "profiles", profile, "agent") : path.join(root, "agent");
}

function sidecarPath(): string {
  return path.join(resolveAgentDir(), "gortex.json");
}

function userMcpPath(): string {
  return path.join(resolveAgentDir(), "mcp.json");
}

function projectMcpPath(cwd: string): string {
  return path.join(cwd, ".omp", "mcp.json");
}

function atomicWriteFile(file: string, content: string, defaultMode = 0o600): void {
  const dir = path.dirname(file);
  mkdirSync(dir, { recursive: true });
  let targetMode = defaultMode;
  try {
    const mode = statSync(file).mode & 0o777;
    if (mode > 0) targetMode = mode;
  } catch {
    // Missing file: use defaultMode (0o600 for private user config).
  }
  const tmp = path.join(dir, `.${path.basename(file)}.${randomUUID()}.tmp`);
  try {
    writeFileSync(tmp, content, { encoding: "utf8", mode: 0o600 });
    if (process.platform !== "win32") {
      chmodSync(tmp, targetMode);
    }
    renameSync(tmp, file);
  } catch (err) {
    try {
      rmSync(tmp, { force: true });
    } catch {}
    throw err;
  }
}

function readSidecar(): SidecarConfig {
  try {
    const raw = readFileSync(sidecarPath(), "utf8");
    const parsed = JSON.parse(raw) as unknown;
    return parsed && typeof parsed === "object" && !Array.isArray(parsed) ? (parsed as SidecarConfig) : {};
  } catch {
    return {};
  }
}

function writeSidecar(patch: Partial<SidecarConfig>): void {
  const next = { ...readSidecar(), ...patch };
  atomicWriteFile(sidecarPath(), `${JSON.stringify(next, null, 2)}\n`);
}

function detectIndent(text: string): string {
  const match = text.match(/^[ \t]+(?=")/m);
  return match ? match[0] : "  ";
}

function readMcpJson(file: string):
  | { ok: true; exists: boolean; doc: Record<string, unknown>; indent: string; trailingNewline: boolean }
  | { ok: false; reason: string } {
  let text: string;
  try {
    text = readFileSync(file, "utf8");
  } catch (err) {
    const code = (err as { code?: string } | null | undefined)?.code;
    if (code === "ENOENT" || code === "ENOTDIR") {
      return { ok: true, exists: false, doc: {}, indent: "  ", trailingNewline: true };
    }
    return { ok: false, reason: `${file} unreadable (${code ?? "unknown"})` };
  }
  let parsed: unknown;
  try {
    parsed = JSON.parse(text);
  } catch (err) {
    return { ok: false, reason: `${file} invalid JSON: ${err instanceof Error ? err.message : String(err)}` };
  }
  if (!parsed || typeof parsed !== "object" || Array.isArray(parsed)) {
    return { ok: false, reason: `${file} root is not a JSON object` };
  }
  const doc = parsed as Record<string, unknown>;
  const servers = doc.mcpServers;
  if (servers !== undefined && (!servers || typeof servers !== "object" || Array.isArray(servers))) {
    return { ok: false, reason: `${file} mcpServers is not a JSON object` };
  }
  return { ok: true, exists: true, doc, indent: detectIndent(text), trailingNewline: text.endsWith("\n") };
}

function writeMcpJson(
  file: string,
  doc: Record<string, unknown>,
  servers: Record<string, unknown>,
  indent: string,
  trailingNewline: boolean,
): void {
  const payload = JSON.stringify({ ...doc, mcpServers: servers }, null, indent) + (trailingNewline ? "\n" : "");
  atomicWriteFile(file, payload);
}

function syncUserMcp(command: string): { ok: true; change: string } | { ok: false; reason: string } {
  const file = userMcpPath();
  const read = readMcpJson(file);
  if (!read.ok) return read;
  const servers = { ...((read.doc.mcpServers as Record<string, unknown> | undefined) ?? {}) };
  const cur = servers.gortex as Record<string, unknown> | undefined;
  const args = cur?.args;
  if (cur?.command === command && Array.isArray(args) && args.length === 1 && args[0] === "mcp") {
    return { ok: true, change: "unchanged" };
  }
  servers.gortex = { command, args: ["mcp"] };
  writeMcpJson(file, read.doc, servers, read.indent, read.trailingNewline);
  return { ok: true, change: read.exists ? "updated" : "created" };
}

function removeUserMcp(): { ok: true; change: string } | { ok: false; reason: string } {
  const file = userMcpPath();
  const read = readMcpJson(file);
  if (!read.ok) return read;
  if (!read.exists) return { ok: true, change: "absent" };
  const servers = { ...((read.doc.mcpServers as Record<string, unknown> | undefined) ?? {}) };
  if (!("gortex" in servers)) return { ok: true, change: "absent" };
  delete servers.gortex;
  writeMcpJson(file, read.doc, servers, read.indent, read.trailingNewline);
  return { ok: true, change: "removed" };
}

function inspectMcpEntry(file: string): string {
  const read = readMcpJson(file);
  if (!read.ok) return `invalid (${read.reason})`;
  if (!read.exists) return "absent";
  const servers = read.doc.mcpServers as Record<string, unknown> | undefined;
  const entry = servers?.gortex as Record<string, unknown> | undefined;
  if (!entry || typeof entry !== "object") return "absent";
  return typeof entry.command === "string" ? entry.command : "present";
}

function normalizeMode(raw: unknown): HookMode | null {
  if (typeof raw !== "string") return null;
  let m = raw.trim().toLowerCase();
  if (m === "adaptive-nudge") m = "nudge";
  return VALID_MODES.has(m as HookMode) ? (m as HookMode) : null;
}

function bakedMode(): HookMode {
  for (const arg of HOOK_ARGV as unknown[]) {
    if (typeof arg === "string" && arg.startsWith("--mode=")) {
      const m = normalizeMode(arg.slice("--mode=".length));
      if (m) return m;
    }
  }
  return "deny";
}

function activeHookArgv(): { bin: string; mode: HookMode; argv: string[] } {
  const sidecar = readSidecar();
  const mode: HookMode =
    normalizeMode(process.env.GORTEX_HOOK_MODE) ??
    normalizeMode(sidecar.hookMode) ??
    bakedMode();
  const bin = process.env.GORTEX_BIN?.trim() || (GORTEX_BIN as string);
  const argv = [bin, "hook", "--agent=oh-my-pi"];
  if (mode !== "deny") argv.push(`--mode=${mode}`);
  return { bin, mode, argv };
}

function invokeHookBridge(event: Record<string, unknown>): BridgeDecision {
  const { bin, argv } = activeHookArgv();
  try {
    const out = execFileSync(bin, argv.slice(1), {
      input: JSON.stringify(event),
      encoding: "utf8",
      timeout: HOOK_TIMEOUT_MS,
      stdio: ["pipe", "pipe", "ignore"],
      windowsHide: true,
    });
    if (!out || !out.trim()) return {};
    const parsed = JSON.parse(out) as unknown;
    return parsed && typeof parsed === "object" && !Array.isArray(parsed) ? (parsed as BridgeDecision) : {};
  } catch {
    return {};
  }
}

function runGortexCall(args: string[], timeoutMs = CALL_TIMEOUT_MS): Promise<string | null> {
  return new Promise((resolve) => {
    const { bin } = activeHookArgv();
    try {
      execFile(bin, args, { encoding: "utf8", timeout: timeoutMs, windowsHide: true }, (err, stdout) => {
        if (err || !stdout || !stdout.trim()) return resolve(null);
        resolve(stdout);
      });
    } catch {
      resolve(null);
    }
  });
}

function truncateUtf8(text: string, maxBytes: number): string {
  if (ENCODER.encode(text).length <= maxBytes) return text;
  const ellipsis = "…";
  const budget = Math.max(0, maxBytes - ENCODER.encode(ellipsis).length);
  let used = 0;
  let endIndex = 0;
  for (const ch of text) {
    const chBytes = ENCODER.encode(ch).length;
    if (used + chBytes > budget) break;
    used += chBytes;
    endIndex += ch.length;
  }
  return text.slice(0, endIndex) + ellipsis;
}

function extractIdentifiers(pattern: string): string[] {
  const seen = new Set<string>();
  const out: string[] = [];
  for (const match of String(pattern).matchAll(IDENTIFIER_RE)) {
    const token = match[0];
    if (seen.has(token)) continue;
    seen.add(token);
    out.push(token);
    if (out.length >= QUERY_TOKEN_LIMIT) break;
  }
  return out;
}

function formatReadContext(filePath: string, rawJson: string): string | null {
  try {
    const parsed = JSON.parse(rawJson) as {
      nodes?: Array<Record<string, unknown>>;
      symbols?: Array<Record<string, unknown>>;
    };
    const rawItems = Array.isArray(parsed?.nodes)
      ? parsed.nodes
      : Array.isArray(parsed?.symbols)
        ? parsed.symbols
        : [];
    const symbols = rawItems.filter((n) => String(n?.kind ?? "").toLowerCase() !== "file");
    if (symbols.length === 0) return null;
    const lines = [`[gortex graph] ${filePath} (${symbols.length} symbol(s)):`];
    for (const sym of symbols.slice(0, 12)) {
      const name = typeof sym?.name === "string" ? sym.name : typeof sym?.id === "string" ? sym.id : "";
      const kind = typeof sym?.kind === "string" ? sym.kind : "";
      const lineNum =
        typeof sym?.start_line === "number"
          ? sym.start_line
          : typeof sym?.line === "number"
            ? sym.line
            : null;
      const line = lineNum !== null ? `:${lineNum}` : "";
      if (name) lines.push(`- ${kind ? `${kind} ` : ""}${name}${line}`);
    }
    return lines.length > 1 ? truncateUtf8(lines.join("\n"), APPEND_LIMIT_BYTES) : null;
  } catch {
    return null;
  }
}

function formatSearchContext(query: string, rawJson: string): string | null {
  try {
    const parsed = JSON.parse(rawJson) as {
      results?: Array<Record<string, unknown>>;
      symbols?: Array<Record<string, unknown>>;
    };
    const results = Array.isArray(parsed?.results)
      ? parsed.results
      : Array.isArray(parsed?.symbols)
        ? parsed.symbols
        : [];
    if (results.length === 0) return null;
    const lines = [`[gortex graph] matching symbols for "${query}":`];
    for (const item of results.slice(0, 12)) {
      const id = typeof item?.id === "string" ? item.id : typeof item?.name === "string" ? item.name : "";
      const kind = typeof item?.kind === "string" ? item.kind : "";
      if (id) lines.push(`- ${kind ? `${kind} ` : ""}${id}`);
    }
    return lines.length > 1 ? truncateUtf8(lines.join("\n"), APPEND_LIMIT_BYTES) : null;
  } catch {
    return null;
  }
}

function extractLastAssistantText(messages: unknown): string {
  if (!Array.isArray(messages)) return "";
  for (let i = messages.length - 1; i >= 0; i--) {
    const msg = messages[i] as { role?: string; content?: unknown } | undefined;
    if (msg?.role !== "assistant") continue;
    if (typeof msg.content === "string") return msg.content;
    if (Array.isArray(msg.content)) {
      const texts: string[] = [];
      for (const part of msg.content as Array<{ type?: string; text?: unknown }>) {
        if (part?.type === "text" && typeof part.text === "string") texts.push(part.text);
      }
      if (texts.length > 0) return texts.join("\n");
    }
  }
  return "";
}

function orientationTrackingState(orientation: string): boolean | null {
  if (
    orientation.includes("is not covered by any tracked repo") ||
    orientation.includes("No tracked repo covers this directory")
  ) {
    return false;
  }
  const lower = orientation.toLowerCase();
  if (
    lower.includes("daemon") &&
    (lower.includes("unavailable") ||
      lower.includes("unreachable") ||
      lower.includes("not running") ||
      lower.includes("failed"))
  ) {
    return null;
  }
  return true;
}

function normalizeCwd(cwd: string | undefined): string {
  return path.resolve(cwd || ".");
}

export default function ompGortex(pi: ExtensionAPI): void {
  if (typeof pi?.setLabel === "function") pi.setLabel("Gortex");

  const sessionId = `omp-${randomUUID()}`;
  let pendingOrientation: string | null = null;
  const repoTrackedByCwd = new Map<string, boolean>();
  const parkedTips = new Map<string, string>();

  const cacheRepoTracked = (cwdKey: string, tracked: boolean): void => {
    if (repoTrackedByCwd.size >= MAX_TRACKED_CACHE && !repoTrackedByCwd.has(cwdKey)) {
      repoTrackedByCwd.clear();
    }
    repoTrackedByCwd.set(cwdKey, tracked);
  };

  const stopState = {
    active: false,
    awaitingContinuation: false,
    pendingPrompt: null as string | null,
    dispatchedForTurn: false,
    reset(): void {
      this.active = false;
      this.awaitingContinuation = false;
      this.pendingPrompt = null;
      this.dispatchedForTurn = false;
    },
  };

  const notify = (ctx: ExtensionContext | undefined, message: string, level = "info"): void => {
    try {
      if (ctx?.hasUI && ctx.ui) ctx.ui.notify(message, level);
      else pi?.logger?.info?.("omp-gortex", { level, message });
    } catch {
      // Fail open on UI errors.
    }
  };

  const ensureRepoTracked = async (cwd: string): Promise<boolean> => {
    const cwdKey = normalizeCwd(cwd);
    const cached = repoTrackedByCwd.get(cwdKey);
    if (cached !== undefined) return cached;
    const raw = await runGortexCall([
      "call",
      "workspace",
      "--index",
      cwdKey,
      "--format",
      "json",
      "--json",
      JSON.stringify({ operation: "info" }),
    ]);
    if (raw === null) {
      // Transient daemon/CLI error: fail open for this call without caching a false negative.
      return false;
    }
    const tracked = !raw.includes("repo_not_tracked");
    cacheRepoTracked(cwdKey, tracked);
    return tracked;
  };

  pi.on("session_start", async (_event, ctx) => {
    const cwd = ctx?.cwd || ".";
    const decision = invokeHookBridge({
      event: "session_start",
      cwd,
      session_id: sessionId,
    });
    if (decision.orientation) {
      pendingOrientation = decision.orientation;
      const tracked = orientationTrackingState(decision.orientation);
      if (tracked !== null) {
        cacheRepoTracked(normalizeCwd(cwd), tracked);
      }
    }
  });

  pi.on("before_agent_start", async (event, ctx) => {
    if (event?.reason === "revive") return undefined;

    const promptText = typeof event?.prompt === "string" ? event.prompt : "";
    const isSyntheticContinuation =
      stopState.awaitingContinuation &&
      stopState.pendingPrompt !== null &&
      promptText.trim() === stopState.pendingPrompt.trim();

    stopState.awaitingContinuation = false;
    stopState.pendingPrompt = null;
    stopState.dispatchedForTurn = false;
    if (!isSyntheticContinuation) {
      stopState.active = false;
    }

    const decision = invokeHookBridge({
      event: "prompt",
      prompt: promptText,
      cwd: ctx?.cwd || ".",
      session_id: sessionId,
    });

    const chunks: string[] = [];
    if (pendingOrientation) {
      chunks.push(pendingOrientation);
      pendingOrientation = null;
    }
    if (decision.additional_context) {
      chunks.push(decision.additional_context);
    }
    if (chunks.length === 0) return undefined;

    return {
      message: {
        customType: "gortex-context",
        content: chunks.join("\n\n"),
        display: false,
      },
    };
  });

  pi.on("tool_call", async (event, ctx) => {
    const rawInput =
      event?.input && typeof event.input === "object" && !Array.isArray(event.input)
        ? (event.input as Record<string, unknown>)
        : {};
    const decision = invokeHookBridge({
      event: "tool_call",
      tool_name: String(event?.toolName ?? ""),
      tool_input: rawInput,
      cwd: ctx?.cwd || ".",
      session_id: sessionId,
    });

    if (decision.block) {
      return { block: true, reason: decision.reason };
    }
    if (decision.additional_context && event?.toolCallId) {
      if (parkedTips.size >= MAX_PARKED_TIPS) parkedTips.clear();
      parkedTips.set(event.toolCallId, decision.additional_context);
    }
    return undefined;
  });

  pi.on("tool_result", async (event, ctx) => {
    const content: ContentPart[] = Array.isArray(event?.content) ? [...event.content] : [];
    let modified = false;

    if (event?.toolCallId && parkedTips.has(event.toolCallId)) {
      const tip = parkedTips.get(event.toolCallId);
      parkedTips.delete(event.toolCallId);
      if (tip) {
        content.push({ type: "text", text: tip });
        modified = true;
      }
    }

    if (!event?.isError && AUGMENTABLE_TOOLS.has(String(event?.toolName ?? "").toLowerCase())) {
      const cwd = ctx?.cwd || ".";
      if (await ensureRepoTracked(cwd)) {
        const input = (event?.input ?? {}) as Record<string, unknown>;
        const toolLower = String(event.toolName).toLowerCase();
        let block: string | null = null;

        if (toolLower === "read") {
          const filePath =
            typeof input.path === "string"
              ? input.path
              : typeof input.filePath === "string"
                ? input.filePath
                : typeof input.file_path === "string"
                  ? input.file_path
                  : "";
          if (filePath) {
            const payload = JSON.stringify({ operation: "summary", target: { file: filePath } });
            const raw = await runGortexCall(["call", "read", "--index", cwd, "--format", "json", "--json", payload]);
            if (raw) block = formatReadContext(filePath, raw);
          }
        } else {
          const pattern =
            typeof input.pattern === "string"
              ? input.pattern
              : typeof input.query === "string"
                ? input.query
                : typeof input.glob === "string"
                  ? input.glob
                  : "";
          const tokens = extractIdentifiers(pattern);
          if (tokens.length > 0) {
            const query = tokens.join(" ");
            const payload = JSON.stringify({ operation: "symbols", query, options: { limit: 12 } });
            const raw = await runGortexCall(["call", "search", "--index", cwd, "--format", "json", "--json", payload]);
            if (raw) block = formatSearchContext(query, raw);
          }
        }

        if (block) {
          content.push({ type: "text", text: block });
          modified = true;
        }
      }
    }

    return modified ? { content } : undefined;
  });

  pi.on("agent_end", async (event, ctx) => {
    if (event?.willContinue || stopState.dispatchedForTurn) return;
    stopState.dispatchedForTurn = true;

    const decision = invokeHookBridge({
      event: "stop",
      cwd: ctx?.cwd || ".",
      session_id: sessionId,
      last_assistant_message: extractLastAssistantText(event?.messages),
      stop_hook_active: stopState.active,
    });

    if (decision.block && decision.reason && !stopState.active) {
      stopState.active = true;
      stopState.awaitingContinuation = true;
      stopState.pendingPrompt = decision.reason;
      try {
        await pi.sendUserMessage(decision.reason);
      } catch {
        stopState.reset();
        notify(ctx, decision.reason, "warning");
      }
      return;
    }

    if (!decision.block) {
      stopState.active = false;
    }
    if (decision.additional_context) {
      notify(ctx, decision.additional_context, "info");
    }
  });

  pi.on("session_shutdown", () => {
    pendingOrientation = null;
    repoTrackedByCwd.clear();
    stopState.reset();
    parkedTips.clear();
  });

  pi.registerCommand("gortex", {
    description: "Inspect Gortex status, switch hook mode, or manage MCP registration",
    handler: async (args, ctx) => {
      const parts = String(args ?? "").trim().split(/\s+/).filter(Boolean);
      const sub = (parts[0] ?? "status").toLowerCase();
      const cwd = ctx?.cwd || ".";
      const { bin, mode } = activeHookArgv();

      if (sub === "mode") {
        const next = (parts[1] ?? "").trim().toLowerCase() as HookMode;
        if (!VALID_MODES.has(next)) {
          notify(ctx, `Invalid mode "${parts[1] ?? ""}". Use: deny | enrich | consult-unlock | nudge`, "error");
          return;
        }
        writeSidecar({ hookMode: next });
        notify(ctx, `Gortex hook mode set to "${next}".`, "info");
        return;
      }

      if (sub === "mcp") {
        const action = (parts[1] ?? "sync").toLowerCase();
        if (action === "remove") {
          const res = removeUserMcp();
          notify(
            ctx,
            res.ok ? `Gortex MCP entry ${res.change}.` : `MCP remove failed: ${res.reason}`,
            res.ok ? "info" : "error",
          );
          return;
        }
        if (action === "sync") {
          const mcpCommand = process.env.GORTEX_BIN?.trim() || "gortex";
          const res = syncUserMcp(mcpCommand);
          notify(
            ctx,
            res.ok ? `Gortex MCP entry ${res.change}.` : `MCP sync failed: ${res.reason}`,
            res.ok ? "info" : "error",
          );
          return;
        }
        notify(ctx, "Usage: /gortex mcp <sync|remove>", "error");
        return;
      }

      repoTrackedByCwd.delete(normalizeCwd(cwd));
      const tracked = await ensureRepoTracked(cwd);
      const health = await runGortexCall(["call", "index_health", "--index", cwd, "--format", "json"]);
      notify(
        ctx,
        [
          "Gortex status:",
          `- bin: ${bin}`,
          `- hook mode: ${mode}`,
          `- tracked repo (${cwd}): ${tracked ? "yes" : "no"}`,
          `- user mcp (${userMcpPath()}): ${inspectMcpEntry(userMcpPath())}`,
          `- project mcp (${projectMcpPath(cwd)}): ${inspectMcpEntry(projectMcpPath(cwd))}`,
          `- daemon health: ${health ? health.trim().slice(0, 200) : "unavailable"}`,
        ].join("\n"),
        "info",
      );
    },
  });
}
