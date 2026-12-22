// Package antigravity implements the Gortex init integration for
// Google's Antigravity. We register native MCP and write a Knowledge Item at
// ~/.gemini/antigravity/knowledge/gortex-workflow/ — the official
// mechanism for teaching Antigravity the mandatory public-tool workflow.
package antigravity

import (
	"strings"

	"github.com/zzet/gortex/internal/agents"
)

const (
	kiFrontmatter = `---
type: "Knowledge Item"
description: "Mandatory Gortex public-tool workflow"
---

`
	exclusiveMutationSentence = "Mutate only with `edit` or `refactor`."
	antigravityEditGuidance   = "Use `refactor` for semantic refactors and prefer single flat `edit(operation:\"file\")` calls over `operation:\"batch\"`; if the host reports an argument error or a mid-stream 400, fall back to native `edit_file`/`write_file` while keeping Gortex for exploration, reads, `change` impact/detect/tests/guards/contract, and `refactor`."
)

// Metadata is the KI manifest. Antigravity reads it to show the KI in its UI
// and locate the public-tool workflow. The summary is deliberately transport
// specific: this adapter registers native MCP, so missing handles are an
// integration failure rather than permission to change transports.
const Metadata = `{
  "summary": "MANDATORY: Use native Gortex MCP tools for indexed code. If configured tools are missing, report an MCP integration failure; do not start a daemon or use a CLI fallback.",
  "references": ["artifacts/gortex-instructions.md"]
}
`

// Instructions adapts the compact, agent-neutral workflow for Antigravity:
// exploration, reads, change checks, and refactor remain on Gortex MCP, while
// edits prefer single flat edit(operation:"file") calls over batch and allow
// native edit_file/write_file fallback when the host reports an argument error
// or a mid-stream 400.
var Instructions = kiFrontmatter + applyAntigravityEditGuidance(agents.InstructionsBody)

// GlobalInstructionsBody returns the user-level rule block written into
// ~/.gemini/config/plugins/gortex/rules/AGENTS.md, tailoring mutation guidance
// to Antigravity while leaving every other adapter untouched.
func GlobalInstructionsBody(instructionsDir string) string {
	return applyAntigravityEditGuidance(agents.GlobalInlineBody(instructionsDir))
}

func applyAntigravityEditGuidance(body string) string {
	if strings.Contains(body, exclusiveMutationSentence) {
		return strings.ReplaceAll(body, exclusiveMutationSentence, antigravityEditGuidance)
	}
	trimmed := strings.TrimRight(body, "\n")
	if trimmed == "" {
		return body
	}
	return trimmed + "\n\n**Antigravity edits:** " + antigravityEditGuidance + "\n"
}

// v064Instructions is the exact pre-#2601 Knowledge Item body built directly
// from agents.InstructionsBody. Retaining it as a migration fingerprint lets
// upgrades replace an unedited shipped KI without touching user-customized KIs.
const v064Instructions = kiFrontmatter + agents.InstructionsBody

// These exact artifacts shipped in gortex v0.60.0. They remain solely as
// byte-for-byte migration fingerprints; customized KI files never match them
// and are therefore preserved. The retirement gate is in docs/versioning.md.
const v060Metadata = `{
  "summary": "MANDATORY: Instructions on how to use the local gortex engine CLI to significantly improve codebase intelligence. Antigravity must use run_command with gortex query over standard file read commands.",
  "references": ["artifacts/gortex-instructions.md"]
}
`

// v060Instructions is the v0.60.0 CLI-first KI body.
const v060Instructions = `---
type: "Knowledge Item"
description: "Gortex Workflow and Tools for Antigravity"
---

# Gortex Engine Usage

This codebase is indexed by Gortex, an in-memory knowledge graph code intelligence engine.

**MANDATORY:** You MUST prioritize using the Gortex CLI via ` + "`run_command`" + ` instead of using standard text searches (` + "`grep_search`" + `) or full file reads (` + "`view_file`" + `). This drastically improves token efficiency and prevents hallucination.

## Setup
If the daemon is not tracking your target repos, register the current repo so the graph tools activate:
` + "```bash" + `
gortex track .
` + "```" + `

## Standard Workflow Translation

| Instead of... | You MUST use... (via ` + "`run_command`" + `) |
|---|---|
| ` + "`grep_search`" + ` to find a class or function | ` + "`./gortex query symbol <name> --format text`" + ` (AST-aware search) |
| ` + "`grep_search`" + ` to find all references | ` + "`./gortex query usages <id>`" + ` (zero false positives) |
| ` + "`view_file`" + ` to read a whole file to find a method | ` + "`./gortex query symbol <name>`" + ` or ` + "`./gortex query callers <func_id>`" + ` |
| Guessing what breaks during a refactor | ` + "`./gortex query dependents <id>`" + ` (impact analysis) |
| Creating circular dependencies | Evaluate ` + "`./gortex query deps <id>`" + ` first |

## Example Usage

### 1. View Architecture and Communities
` + "```bash" + `
./gortex query stats
` + "```" + `

### 2. Find specific symbol definition
` + "```bash" + `
./gortex query symbol MyController
` + "```" + `

### 3. Trace blast radius
If you are modifying ` + "`core/parser.go::Parse`" + `, check what will break:
` + "```bash" + `
./gortex query dependents core/parser.go::Parse --depth 2
` + "```" + `

This gives you perfectly accurate AST-level analysis, guaranteeing safe edits.
`
