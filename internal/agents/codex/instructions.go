package codex

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"github.com/zzet/gortex/internal/agents"
	"github.com/zzet/gortex/internal/profiles"
)

// RefreshLegacyGlobalInstructions updates an exact shipped copy in the
// installer-owned Codex file, keeping the profile that Codex actually reads.
func RefreshLegacyGlobalInstructions(home string) (bool, error) {
	path := GlobalInstructionsPath(home)
	dir := filepath.Dir(path)
	if customHome := os.Getenv("CODEX_HOME"); customHome != "" {
		configured, err := filepath.Abs(customHome)
		if err != nil || configured != dir {
			return false, nil
		}
	}
	dirInfo, err := os.Lstat(dir)
	if errors.Is(err, os.ErrNotExist) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	if !dirInfo.IsDir() {
		return false, nil
	}
	override := filepath.Join(dir, codexGlobalInstructionsOverrideFile)
	if _, err := os.Lstat(override); err == nil {
		return false, nil
	} else if !errors.Is(err, os.ErrNotExist) {
		return false, err
	}

	info, err := os.Lstat(path)
	if errors.Is(err, os.ErrNotExist) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	if !info.Mode().IsRegular() {
		return false, nil
	}
	data, err := os.ReadFile(path)
	if err != nil {
		return false, err
	}
	next, changed := refreshLegacyInlineBody(string(data))
	if !changed {
		return false, nil
	}

	// Skip a file that changed while its ownership was being checked.
	current, err := os.Lstat(path)
	if err != nil {
		return false, err
	}
	if !os.SameFile(info, current) || info.Mode() != current.Mode() ||
		info.Size() != current.Size() || !info.ModTime().Equal(current.ModTime()) {
		return false, nil
	}
	if err := agents.AtomicWriteFile(path, []byte(next), info.Mode().Perm()); err != nil {
		return false, fmt.Errorf("refresh %s: %w", path, err)
	}
	return true, nil
}

func refreshLegacyInlineBody(text string) (string, bool) {
	const startMarker, endMarker = agents.GlobalRulesStartMarker, agents.GlobalRulesEndMarker
	if strings.Count(text, startMarker) != 1 || strings.Count(text, endMarker) != 1 {
		return text, false
	}
	start, end := strings.Index(text, startMarker), strings.Index(text, endMarker)
	bodyStart := start + len(startMarker)
	if end < bodyStart || (start > 0 && text[start-1] != '\n') {
		return text, false
	}
	after := text[end+len(endMarker):]
	if after != "" && !strings.HasPrefix(after, "\n") && !strings.HasPrefix(after, "\r\n") {
		return text, false
	}

	// The installer emits LF, with one extra newline on either side of the
	// generated profile body. Remove those exact bytes before fingerprinting.
	body, ok := strings.CutPrefix(text[bodyStart:end], "\n")
	if !ok || !strings.HasSuffix(body, "\n\n") {
		return text, false
	}
	profile, ok := profiles.LegacyGeneratedProfile([]byte(strings.TrimSuffix(body, "\n")))
	if !ok {
		return text, false
	}
	current := "\n" + strings.TrimRight(profile.Body(), "\n") + "\n\n"
	if current == text[bodyStart:end] {
		return text, false
	}
	return text[:bodyStart] + current + text[end:], true
}
