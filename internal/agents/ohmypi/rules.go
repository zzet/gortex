package ohmypi

import (
	"errors"
	"os"
	"path/filepath"
	"strings"

	"github.com/zzet/gortex/internal/agents"
	"github.com/zzet/gortex/internal/profiles"
)

const ruleFileName = "gortex.md"
const ruleFrontmatter = "---\ndescription: \"MANDATORY Gortex MCP graph-first workflow and worktree routing.\"\n---\n"

// RulePath resolves OMP's global rule file so install, profile switch, refresh,
// and uninstall target the same path.
func RulePath(home string) string {
	dir := AgentDir(home)
	if dir == "" {
		return ""
	}
	return filepath.Join(dir, "rules", ruleFileName)
}

func renderRule(env agents.Env) string {
	return ruleFrontmatter +
		agents.GlobalRulesStartMarker + "\n" +
		agents.GlobalInlineBody(agents.InstructionsDir(env)) + "\n" +
		agents.GlobalRulesEndMarker + "\n"
}

type ruleBlockSpan struct {
	start     int
	bodyStart int
	end       int
	blockEnd  int
}

// locateManagedRuleBlock finds a single well-formed Gortex rule block whose
// markers sit on line boundaries. Missing, inverted, or duplicated markers
// fail closed so malformed files are never silently rewritten or deleted.
func locateManagedRuleBlock(text string) (ruleBlockSpan, bool) {
	const startMarker, endMarker = agents.GlobalRulesStartMarker, agents.GlobalRulesEndMarker
	if strings.Count(text, startMarker) != 1 || strings.Count(text, endMarker) != 1 {
		return ruleBlockSpan{}, false
	}
	start := strings.Index(text, startMarker)
	end := strings.Index(text, endMarker)
	bodyStart := start + len(startMarker)
	if end < bodyStart || (start > 0 && text[start-1] != '\n') {
		return ruleBlockSpan{}, false
	}
	afterEnd := end + len(endMarker)
	after := text[afterEnd:]
	var blockEnd int
	switch {
	case after == "":
		blockEnd = afterEnd
	case strings.HasPrefix(after, "\n"):
		blockEnd = afterEnd + 1
	case strings.HasPrefix(after, "\r\n"):
		blockEnd = afterEnd + 2
	default:
		return ruleBlockSpan{}, false
	}
	return ruleBlockSpan{start: start, bodyStart: bodyStart, end: end, blockEnd: blockEnd}, true
}

// isShippedRuleBody reports whether the bytes between the rule markers match
// an exact Gortex-shipped profile body (current or legacy). Marker presence
// alone never proves ownership.
func isShippedRuleBody(rawBetweenMarkers string) bool {
	body, ok := strings.CutPrefix(rawBetweenMarkers, "\n")
	if !ok || !strings.HasSuffix(body, "\n\n") {
		return false
	}
	trimmed := strings.TrimSuffix(body, "\n")
	for _, p := range profiles.Table() {
		if trimmed == strings.TrimRight(p.Body(), "\n")+"\n" {
			return true
		}
	}
	_, ok = profiles.LegacyGeneratedProfile([]byte(trimmed))
	return ok
}

func replaceShippedRuleMarkedBlock(existing, body string) (string, bool) {
	span, ok := locateManagedRuleBlock(existing)
	if !ok || !isShippedRuleBody(existing[span.bodyStart:span.end]) {
		return existing, false
	}
	endPos := span.end + len(agents.GlobalRulesEndMarker)
	block := agents.GlobalRulesStartMarker + "\n" + body + "\n" + agents.GlobalRulesEndMarker
	return existing[:span.start] + block + existing[endPos:], true
}

// stripShippedRuleBlock removes an unmodified Gortex-shipped managed block
// while preserving surrounding user content byte-for-byte. deleteFile is true
// only when nothing beyond the shipped frontmatter and whitespace remains.
func stripShippedRuleBlock(existing string) (next string, deleteFile bool, changed bool) {
	span, ok := locateManagedRuleBlock(existing)
	if !ok || !isShippedRuleBody(existing[span.bodyStart:span.end]) {
		return existing, false, false
	}
	next = existing[:span.start] + existing[span.blockEnd:]
	if strings.TrimSpace(next) == "" ||
		(strings.HasPrefix(next, ruleFrontmatter) && strings.TrimSpace(strings.TrimPrefix(next, ruleFrontmatter)) == "") {
		return "", true, true
	}
	return next, false, true
}

// SyncRuleForProfileSwitch updates the managed block in <agentDir>/rules/gortex.md
// to the active profile in instructionsDir, preserving surrounding user content.
// Files whose managed block was edited by the user or whose markers are malformed
// are preserved untouched (skippedCustom == true).
func SyncRuleForProfileSwitch(home, instructionsDir string) (updated bool, skippedCustom bool, err error) {
	path := RulePath(home)
	if path == "" {
		return false, false, nil
	}
	info, err := os.Lstat(path)
	if errors.Is(err, os.ErrNotExist) {
		return false, false, nil
	}
	if err != nil {
		return false, false, err
	}
	if !info.Mode().IsRegular() {
		return false, true, nil
	}
	existing, err := os.ReadFile(path)
	if err != nil {
		return false, false, err
	}
	next, recognized := replaceShippedRuleMarkedBlock(string(existing), agents.GlobalInlineBody(instructionsDir))
	if !recognized {
		return false, true, nil
	}
	if next == string(existing) {
		return false, false, nil
	}
	if err := agents.AtomicWriteFile(path, []byte(next), info.Mode().Perm()); err != nil {
		return false, false, err
	}
	return true, false, nil
}

func planRule(env agents.Env) []agents.FileAction {
	if env.Mode != agents.ModeGlobal || !env.InstallGlobalInstructions || env.Home == "" {
		return nil
	}
	path := RulePath(env.Home)
	if path == "" {
		return nil
	}
	return []agents.FileAction{{Path: path, Action: agents.ActionWouldCreate}}
}

func applyRule(env agents.Env, opts agents.ApplyOpts) ([]agents.FileAction, error) {
	if !env.InstallGlobalInstructions || env.Home == "" {
		return nil, nil
	}
	path := RulePath(env.Home)
	if path == "" {
		return nil, nil
	}
	info, statErr := os.Lstat(path)
	if errors.Is(statErr, os.ErrNotExist) {
		action, err := agents.WriteOwnedFile(env.Stderr, path, renderRule(env), opts)
		if err != nil {
			return nil, err
		}
		return []agents.FileAction{action}, nil
	}
	if statErr != nil {
		return nil, statErr
	}
	if !info.Mode().IsRegular() {
		// Symlinks (e.g. dotfiles) must not be silently replaced with a regular file.
		return []agents.FileAction{{Path: path, Action: agents.ActionSkip, Reason: "customized"}}, nil
	}
	existing, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	if next, recognized := replaceShippedRuleMarkedBlock(string(existing), agents.GlobalInlineBody(agents.InstructionsDir(env))); recognized {
		if next == string(existing) {
			return []agents.FileAction{{Path: path, Action: agents.ActionSkip, Reason: "unchanged"}}, nil
		}
		if opts.DryRun {
			return []agents.FileAction{{Path: path, Action: agents.ActionWouldMerge}}, nil
		}
		if err := agents.AtomicWriteFile(path, []byte(next), info.Mode().Perm()); err != nil {
			return nil, err
		}
		return []agents.FileAction{{Path: path, Action: agents.ActionMerge}}, nil
	}
	if opts.Force {
		action, err := agents.WriteOwnedFile(env.Stderr, path, renderRule(env), opts)
		if err != nil {
			return nil, err
		}
		return []agents.FileAction{action}, nil
	}
	return []agents.FileAction{{Path: path, Action: agents.ActionSkip, Reason: "customized"}}, nil
}

func ruleOwnedFile(env agents.Env) agents.OwnedFile {
	body := agents.GlobalInlineBody(agents.InstructionsDir(env))
	return agents.OwnedFile{
		Path: RulePath(env.Home),
		Render: func(existing []byte) (string, bool) {
			return replaceShippedRuleMarkedBlock(string(existing), body)
		},
		Note: keptArtifactNote,
	}
}
