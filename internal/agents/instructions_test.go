package agents

import (
	"io"
	"os"
	"path"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"

	"github.com/zzet/gortex/internal/profiles"
	"github.com/zzet/gortex/internal/toolref"
)

// TestCursorMDCFrontmatter proves the MDC wrapper emits the two keys
// Cursor needs — `description` so users can see the rule in the UI
// and `alwaysApply: true` so it attaches to every chat turn. Without
// alwaysApply Cursor gates rules on keyword heuristics and the
// Gortex-preference block would fire only sporadically.
func TestCursorMDCFrontmatter(t *testing.T) {
	out := CursorMDCFrontmatter("BODY")
	assert.True(t, strings.HasPrefix(out, "---\n"),
		"MDC file must start with YAML frontmatter fence")
	assert.Contains(t, out, "alwaysApply: true",
		"MDC block must opt into always-apply so Cursor attaches it on every turn")
	assert.Contains(t, out, "description:")
	assert.Contains(t, out, "BODY")
}

// Single-home markers: content that must live in exactly one place. These
// strings anchor the reference blocks that were relocated OUT of the CLAUDE.md
// sections into the guide (provider matrix, analyze catalog) or the server
// instructions (wire-format deep-dive). Their absence from the slim bodies is
// the enforcement side of the single-home principle; their presence in the
// guide / server-instructions is asserted in the mcp package.
const (
	providerMatrixMarker = "`local` / `anthropic` / `openai` / `azure` / `ollama` / `claudecli` / `codex` / `copilot` / `cursor` / `opencode` / `gemini` / `bedrock` / `deepseek`"
	analyzeCatalogMarker = "Tarjan's SCC" // from the analyze `cycles` kind doc
	formatDeepDiveMarker = "compact tabular text, lossy"
)

// TestInstructionsBody_PolicyCoreAndSingleHome locks the compact public
// workflow and its native-MCP failure posture. Agent-facing rules must not leak transport
// versions, legacy implementation aliases, or the relocated long reference.
func TestInstructionsBody_PolicyCoreAndSingleHome(t *testing.T) {
	for _, token := range []string{
		"explore", "search", "read", "relations", "trace", "change",
		"edit", "refactor", "capabilities", "recall", "remember",
		toolref.TransportClause(), toolref.DegradedModeLine(), `operation:"verify"`,
	} {
		if !strings.Contains(InstructionsBody, token) {
			t.Errorf("InstructionsBody no longer mentions %q — policy core regression", token)
		}
	}
	for _, banned := range []string{
		providerMatrixMarker, analyzeCatalogMarker, formatDeepDiveMarker,
		"facade-v1", "search_symbols", "get_symbol_source", "tools_search",
		"gortex call ", "daemon start", "while these tools are available",
	} {
		if strings.Contains(InstructionsBody, banned) {
			t.Errorf("InstructionsBody re-carries relocated content %q — single-home violation", banned)
		}
	}
	if got := strings.Count(InstructionsBody, profiles.WorktreeBranchRoutingPolicy); got != 1 {
		t.Fatalf("InstructionsBody embeds canonical worktree policy %d times, want once", got)
	}
	if len(InstructionsBody) > 3_584 {
		t.Fatalf("InstructionsBody grew to %d bytes; keep ambient agent guidance lean", len(InstructionsBody))
	}
}

func TestInstructionsBodyContinuesDuringTransientFailures(t *testing.T) {
	for _, body := range []string{InstructionsBody, nativeMCPRules} {
		for _, sentence := range []string{toolref.TransportClause(), toolref.DegradedModeLine()} {
			if !strings.Contains(body, sentence) {
				t.Fatalf("shared instructions lost %q", sentence)
			}
		}
		if strings.Contains(body, "integration failure and stop") {
			t.Fatal("shared instructions still abandon a transient step")
		}
	}
}

func TestBashInstructionsBodyUsesOnlyExplicitCLIMirror(t *testing.T) {
	for _, want := range []string{"no native MCP transport", "gortex call <tool>", "gortex call explore", "gortex call change"} {
		if !strings.Contains(BashInstructionsBody, want) {
			t.Errorf("BashInstructionsBody missing %q", want)
		}
	}
	if strings.Contains(BashInstructionsBody, "Native Gortex MCP is mandatory") {
		t.Error("Bash-only instructions must not claim a native MCP transport")
	}
	if got := strings.Count(BashInstructionsBody, profiles.WorktreeBranchRoutingPolicy); got != 1 {
		t.Fatalf("BashInstructionsBody embeds canonical worktree policy %d times, want once", got)
	}
}

// TestGlobalPointerBody_ShapeAndSentinel locks in the thin pointer
// block `gortex install` writes into ~/.claude/CLAUDE.md: it must keep
// the mandatory-rule heading (the cross-adapter idempotency sentinel),
// @-include the active profile copy from the given directory, name the
// switch verb with its next-session caveat, and stay tiny — the full
// policy body lives in the profile file, not here.
func TestGlobalPointerBody_ShapeAndSentinel(t *testing.T) {
	const dir = "/home/user/.gortex/instructions"
	body := GlobalPointerBody(dir)
	// path.Join, not filepath.Join: the @-include is document content and
	// stays '/'-spelled on every OS. Building the expectation with
	// filepath.Join would assert the native mangling on Windows and pass
	// there whether or not the renderer normalises.
	activePath := path.Join(dir, "active.md")

	if !strings.Contains(body, InstructionsSentinel) {
		t.Error("pointer block lost the idempotency sentinel heading")
	}
	if !strings.Contains(body, "@"+activePath) {
		t.Errorf("pointer block does not @-include the active profile: %q", body)
	}
	if !strings.Contains(body, "gortex instructions switch") {
		t.Error("pointer block lost the switch verb")
	}
	if !strings.Contains(body, "NEW sessions only") {
		t.Error("pointer block lost the next-session caveat")
	}
	if strings.Contains(body, "@~") {
		t.Error("pointer block must embed a resolved path, not a ~ shorthand")
	}
	const pointerByteCeiling = 512
	if len(body) > pointerByteCeiling {
		t.Errorf("pointer block is %d bytes, over the %d ceiling — the body belongs in the profile file", len(body), pointerByteCeiling)
	}
}

func TestRenderedSharedCommandScopesNativeRestrictionsToAvailableSteps(t *testing.T) {
	body, ok := SlashCommands["gortex-explore.md"]
	if !ok || !strings.Contains(body, nativeMCPRules) {
		t.Fatal("explore command did not render its shared policy")
	}
	for _, required := range []string{toolref.DegradedModeLine(), toolref.TransportClause(),
		"When Gortex can serve the step, do not substitute shell reads",
		"When Gortex can serve the step, use `change` before a mutation and again after it. Write only through"} {
		if !strings.Contains(body, required) {
			t.Fatalf("rendered combined guidance lost %q", required)
		}
	}
	if strings.Contains(body, "- Do not substitute shell reads, file search, or Git plumbing.") {
		t.Fatal("unconditional native restriction negates the degraded exception")
	}
	if !strings.Contains(InstructionsBody, "When Gortex can serve the step:\n\n1.") {
		t.Fatal("shared instruction workflow is not scoped to an available step")
	}
}

func TestUpsertMarkedBlockUsesAtomicWriteAndPreservesPerm(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root bypasses directory permissions")
	}
	dir := t.TempDir()
	path := filepath.Join(dir, "AGENTS.md")
	const before = "user text\n" + CommunitiesStartMarker + "\nold\n" + CommunitiesEndMarker + "\n"
	if err := os.WriteFile(path, []byte(before), 0o600); err != nil {
		t.Fatal(err)
	}
	action, err := UpsertMarkedBlock(io.Discard, path, "new", CommunitiesStartMarker, CommunitiesEndMarker, ApplyOpts{})
	if err != nil {
		t.Fatal(err)
	}
	if action.Action != ActionMerge {
		t.Fatalf("action = %v, want merge", action.Action)
	}
	info, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	if perm := info.Mode().Perm(); runtime.GOOS != "windows" && perm != 0o600 {
		t.Errorf("mode = %o, want 600", perm)
	}
	body, _ := os.ReadFile(path)
	if !strings.Contains(string(body), "new") || !strings.Contains(string(body), "user text") {
		t.Errorf("unexpected content: %s", body)
	}

	// With the directory unwritable an atomic write must fail without
	// truncating the existing file; a plain os.WriteFile would succeed.
	// os.Chmod(0o555) does not prevent file creation on Windows.
	if runtime.GOOS == "windows" {
		return
	}
	if err := os.Chmod(dir, 0o555); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(dir, 0o755) })
	if _, err := UpsertMarkedBlock(io.Discard, path, "changed-again", CommunitiesStartMarker, CommunitiesEndMarker, ApplyOpts{}); err == nil {
		t.Fatal("expected atomic write to fail in read-only directory")
	}
	after, _ := os.ReadFile(path)
	if string(after) != string(body) {
		t.Fatalf("file was modified despite failed write: %s", after)
	}
}

func TestUpsertMarkedBlockPreservesSymlink(t *testing.T) {
	dir := t.TempDir()
	target := filepath.Join(dir, "AGENTS.md")
	link := filepath.Join(dir, "CLAUDE.md")
	if err := os.WriteFile(target, []byte("shared instructions\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(target, link); err != nil {
		t.Skipf("symlinks unavailable: %v", err)
	}
	if _, err := UpsertMarkedBlock(io.Discard, link, "community", CommunitiesStartMarker, CommunitiesEndMarker, ApplyOpts{}); err != nil {
		t.Fatal(err)
	}
	info, err := os.Lstat(link)
	if err != nil {
		t.Fatal(err)
	}
	if info.Mode()&os.ModeSymlink == 0 {
		t.Fatalf("%s was replaced instead of keeping the symlink", link)
	}
	got, err := os.ReadFile(target)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(got), "shared instructions") || !strings.Contains(string(got), "community") {
		t.Fatalf("target missing expected content: %s", got)
	}
}
