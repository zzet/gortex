package codex

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestHomesListsEveryCodexFolderOnce(t *testing.T) {
	home := t.TempDir()
	folder := func(name, config string) string {
		dir := filepath.Join(home, name)
		require.NoError(t, os.MkdirAll(dir, 0o700))
		require.NoError(t, os.WriteFile(filepath.Join(dir, "config.toml"), []byte(config), 0o600))
		return dir
	}
	const wired = "[mcp_servers.gortex]\ncommand = \"gortex\"\nargs = [\"mcp\"]\n"
	standard := folder(".codex", "")
	work := folder(".codex-work2", wired)
	plain := folder(".codex-plain", "model = \"x\"\n")
	folder("codex-elsewhere", wired)
	require.NoError(t, os.WriteFile(filepath.Join(home, ".codex.json"), []byte("{}"), 0o600))

	require.Equal(t, []string{standard, work}, Homes(home, standard))
	require.Equal(t, []string{work, standard}, Homes(home, work), "the active folder comes first")
	require.Equal(t, []string{plain, standard, work}, Homes(home, plain),
		"the active folder counts without a gortex entry")
	require.Equal(t, []string{standard, work}, Homes(home, filepath.Join(home, "missing")))
	require.Equal(t, []string{work}, Homes("", work))
	require.Empty(t, Homes(t.TempDir(), ""))
}

func TestHomesSeesThroughALink(t *testing.T) {
	home := t.TempDir()
	standard := filepath.Join(home, ".codex")
	require.NoError(t, os.MkdirAll(standard, 0o700))
	link := filepath.Join(home, "link")
	if err := os.Symlink(standard, link); err != nil {
		t.Skipf("no symlinks here: %v", err)
	}
	require.Equal(t, []string{standard}, Homes(home, link))
}

func TestHomesFindsAFolderThatHasOnlyHooks(t *testing.T) {
	home := t.TempDir()
	work := filepath.Join(home, ".codex-work2")
	require.NoError(t, os.MkdirAll(work, 0o700))
	body := `{"hooks":{"PreToolUse":[{"hooks":[{"type":"command","command":"gortex hook --agent=codex"}]}]}}`
	require.NoError(t, os.WriteFile(filepath.Join(work, "hooks.json"), []byte(body), 0o600))
	require.Equal(t, []string{work}, Homes(home, filepath.Join(home, ".codex")))
}
