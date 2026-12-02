package gitstate

import (
	"bufio"
	"bytes"
	"os"
	"path/filepath"
	"strings"
)

// maxGitConfigBytes bounds the config read below. A repository config is a
// few hundred bytes; anything far larger is not one worth parsing here.
const maxGitConfigBytes = 1 << 20

// IsBareGitDir reports whether gitDir is a bare repository: core.bare is true
// in its own `config`, or — when extensions.worktreeConfig is enabled — in its
// `config.worktree`. It runs no git subprocess, so it is cheap enough for path
// classification on hot paths.
//
// The layout it exists for is a bare clone named `.git` with its worktrees
// beside it (`git clone --bare <url> repo/.git`, then `git worktree add
// repo/main`). There the shared git directory is called `.git` like a normal
// checkout's, and only core.bare says that `repo/` is nobody's working copy.
//
// With extensions.worktreeConfig, git moves core.bare out of the common
// config into the main worktree's `config.worktree` — which, for the common
// directory itself, is the bare repository's own setting (`git sparse-checkout`
// run in a worktree of a bare repository does this). The worktree file is read
// after the common one, so its value wins, as in git. Include directives and a
// linked worktree's own `worktrees/<name>/config.worktree` are not followed:
// those describe a worktree, not the repository. An unreadable or missing
// config reports false.
func IsBareGitDir(gitDir string) bool {
	if gitDir == "" {
		return false
	}
	common, ok := readGitConfig(filepath.Join(gitDir, "config"))
	if !ok {
		return false
	}
	bare, _ := configBool(common, "core", "bare")
	if worktreeConfig, _ := configBool(common, "extensions", "worktreeconfig"); worktreeConfig {
		if own, ok := readGitConfig(filepath.Join(gitDir, "config.worktree")); ok {
			if value, set := configBool(own, "core", "bare"); set {
				bare = value
			}
		}
	}
	return bare
}

func readGitConfig(path string) ([]byte, bool) {
	info, err := os.Stat(path)
	if err != nil || !info.Mode().IsRegular() || info.Size() > maxGitConfigBytes {
		return nil, false
	}
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, false
	}
	return data, true
}

// configCoreBare extracts core.bare from git config text (false when unset).
func configCoreBare(data []byte) bool {
	bare, _ := configBool(data, "core", "bare")
	return bare
}

// configBool extracts a boolean key from git config text. It understands the
// subset git writes for simple keys: `[section]` headers (case-insensitive;
// any subsection disqualifies), `key = <bool>` (case-insensitive key,
// optional spaces, trailing comments), and a bare `key` line meaning true.
// The last assignment wins, as in git; set reports whether any was seen.
func configBool(data []byte, section, key string) (value, set bool) {
	inSection := false
	sc := bufio.NewScanner(bytes.NewReader(data))
	sc.Buffer(make([]byte, 0, 4096), maxGitConfigBytes)
	for sc.Scan() {
		line := strings.TrimSpace(sc.Text())
		if line == "" || line[0] == '#' || line[0] == ';' {
			continue
		}
		if line[0] == '[' {
			end := strings.IndexByte(line, ']')
			if end < 0 {
				inSection = false
				continue
			}
			inSection = strings.EqualFold(strings.TrimSpace(line[1:end]), section)
			// A key may follow the header on the same line: `[core] bare = true`.
			line = strings.TrimSpace(line[end+1:])
			if line == "" {
				continue
			}
		}
		if !inSection {
			continue
		}
		name, raw, hasValue := strings.Cut(line, "=")
		if !strings.EqualFold(strings.TrimSpace(name), key) {
			continue
		}
		if !hasValue {
			value, set = true, true
			continue
		}
		raw = strings.Trim(strings.TrimSpace(stripConfigComment(raw)), `"`)
		switch strings.ToLower(raw) {
		case "true", "yes", "on", "1":
			value, set = true, true
		case "false", "no", "off", "0", "":
			value, set = false, true
		}
	}
	return value, set
}

// stripConfigComment drops an unquoted trailing `#` or `;` comment.
func stripConfigComment(value string) string {
	quoted := false
	for i := 0; i < len(value); i++ {
		switch value[i] {
		case '"':
			quoted = !quoted
		case '#', ';':
			if !quoted {
				return value[:i]
			}
		}
	}
	return value
}
