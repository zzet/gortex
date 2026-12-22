package config

import (
	"bufio"
	"os"
	"path/filepath"
	"strings"
	"unicode/utf8"
)

// gitignoreFileName is the ignore file git keeps per directory. The other
// gitignore-syntax sources Gortex reads — `$GIT_DIR/info/exclude` and
// `core.excludesFile`, see gitignore_excludes.go — name their own files and
// reach loadIgnoreFile directly.
const gitignoreFileName = ".gitignore"

// loadRepoGitignore reads the `.gitignore` file in dir and returns its
// entries as gitignore-syntax patterns ready to feed into the excludes
// matcher. Blank lines and `#` comments are stripped.
//
// Callers pass one directory at a time. gitignoreChain assembles the
// upward chain — every `.gitignore` from the enclosing git root down to
// the tracked root — and re-anchors ancestor patterns; this function only
// parses one file.
//
// We deliberately do NOT walk *downward* into per-directory `.gitignore`
// files here:
//   - The files at and above the tracked root already cover ~95% of the
//     value (build output, dependency caches, generated code).
//   - Users with sub-directory ignores can list them in `.gortex.yaml`
//     `excludes` until/unless we add downward hierarchy support.
//
// Returns nil when the file is absent or unreadable — gitignore reading
// is a convenience, never a hard requirement, so a missing or
// permission-denied file silently no-ops.
func loadRepoGitignore(dir string) []string {
	if dir == "" {
		return nil
	}
	return loadIgnoreFile(filepath.Join(dir, gitignoreFileName))
}

// loadIgnoreFile reads one gitignore-syntax file and returns its entries as
// patterns ready to feed into the excludes matcher. It is the single scanner
// behind every gitignore-syntax source Gortex reads: the `.gitignore` chain,
// `$GIT_DIR/info/exclude` and `core.excludesFile` all share its blank-line,
// comment, over-long-line and non-UTF-8 handling, so a fix here is a fix for
// all three.
//
// Returns nil when the file is absent or unreadable, on the same terms as
// loadRepoGitignore.
func loadIgnoreFile(path string) []string {
	if path == "" {
		return nil
	}
	f, err := os.Open(path)
	if err != nil {
		return nil
	}
	defer f.Close()

	var patterns []string
	scanner := bufio.NewScanner(f)
	// Tolerate pathologically long lines (a DLP-encrypted or otherwise
	// non-text .gitignore) instead of aborting the whole read on the
	// default 64 KiB scanner limit.
	scanner.Buffer(make([]byte, 0, 64*1024), 4*1024*1024)
	for scanner.Scan() {
		line := strings.TrimSpace(scanner.Text())
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		// A non-UTF-8 line is not a valid gitignore pattern — feeding it to
		// the matcher would mis-scan. Skip it defensively so a corrupt or
		// encrypted .gitignore can never poison exclusion.
		if !utf8.ValidString(line) {
			continue
		}
		patterns = append(patterns, line)
	}
	// A read error (a still-too-long line, a transient I/O fault) must not
	// discard the patterns already read — gitignore loading is best-effort,
	// never a hard failure.
	return patterns
}
