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

// IsBareGitDir reports whether gitDir is a bare repository: its own `config`
// sets core.bare to true. It runs no git subprocess, so it is cheap enough
// for path classification on hot paths.
//
// The layout it exists for is a bare clone named `.git` with its worktrees
// beside it (`git clone --bare <url> repo/.git`, then `git worktree add
// repo/main`). There the shared git directory is called `.git` like a normal
// checkout's, and only core.bare says that `repo/` is nobody's working copy.
//
// Only the repository's own config file is read: include directives and the
// per-worktree config.worktree are not followed. A linked worktree of a bare
// repository may set core.bare=false in its config.worktree; that describes
// the worktree, not the repository, so the common config is the right
// authority. An unreadable or missing config reports false.
func IsBareGitDir(gitDir string) bool {
	if gitDir == "" {
		return false
	}
	path := filepath.Join(gitDir, "config")
	info, err := os.Stat(path)
	if err != nil || !info.Mode().IsRegular() || info.Size() > maxGitConfigBytes {
		return false
	}
	data, err := os.ReadFile(path)
	if err != nil {
		return false
	}
	return configCoreBare(data)
}

// configCoreBare extracts core.bare from git config text. It understands the
// subset git writes for this key: `[core]` sections (case-insensitive, any
// subsection disqualifies), `bare = <bool>` (case-insensitive key, optional
// spaces, trailing comments), and a bare `bare` line meaning true. The last
// assignment wins, as in git.
func configCoreBare(data []byte) bool {
	bare := false
	inCore := false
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
				inCore = false
				continue
			}
			section := strings.TrimSpace(line[1:end])
			inCore = strings.EqualFold(section, "core")
			// A key may follow the header on the same line: `[core] bare = true`.
			line = strings.TrimSpace(line[end+1:])
			if line == "" {
				continue
			}
		}
		if !inCore {
			continue
		}
		key, value, hasValue := strings.Cut(line, "=")
		key = strings.TrimSpace(key)
		if !strings.EqualFold(key, "bare") {
			continue
		}
		if !hasValue {
			bare = true
			continue
		}
		value = strings.TrimSpace(stripConfigComment(value))
		value = strings.Trim(value, `"`)
		switch strings.ToLower(value) {
		case "true", "yes", "on", "1":
			bare = true
		case "false", "no", "off", "0", "":
			bare = false
		}
	}
	return bare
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
