//go:build windows

package mcp

import (
	"os"
	"path/filepath"
	"testing"
	"unsafe"

	"github.com/stretchr/testify/require"
	"golang.org/x/sys/windows"
)

func TestUserConfigCanonicalTargetAliases(t *testing.T) {
	base := t.TempDir()
	configParent := filepath.Join(base, "cfg")
	configDir := filepath.Join(configParent, "gortex")
	require.NoError(t, os.MkdirAll(configDir, 0o755))
	mustJunction(t, configParent, filepath.Join(base, "alias"))

	for _, tc := range []struct {
		name, candidate string
		wantMatch       bool
	}{
		{"plain inside", filepath.Join(configDir, "config.yaml"), true},
		{"missing leaf inside", filepath.Join(configDir, "nested", "new.yaml"), true},
		{"case variant inside", filepath.Join(base, "CFG", "GORTEX", "config.yaml"), true},
		{"junction alias inside", filepath.Join(base, "alias", "gortex", "config.yaml"), true},
		{"sibling outside", filepath.Join(configParent, "other", "config.yaml"), false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			matched, decided := userConfigCanonicalTarget([]string{tc.candidate}, configDir)
			require.True(t, decided)
			if tc.wantMatch {
				require.Equal(t, tc.candidate, matched)
			} else {
				require.Empty(t, matched)
			}
		})
	}
}

func TestVolumePathHandleAllowsRename(t *testing.T) {
	path := filepath.Join(t.TempDir(), "source.go")
	require.NoError(t, os.WriteFile(path, []byte("package p\n"), 0o600))
	h, err := openVolumePath(path)
	require.NoError(t, err)
	defer func() { require.NoError(t, windows.CloseHandle(h)) }()
	require.NoError(t, os.Rename(path, path+".renamed"))
}

func TestVolumePathWithinDefersCaseOnlyMatches(t *testing.T) {
	// Exercise the ambiguous spelling even on hosts that cannot create
	// case-sensitive directories.
	match, decided := volumePathWithin(`C:\repo\Cfg`, `C:\repo\cfg\a.go`)
	require.False(t, match)
	require.False(t, decided)
}

func TestUserConfigJunctionCaseSensitiveSibling(t *testing.T) {
	parent := t.TempDir()
	name, err := windows.UTF16PtrFromString(parent)
	require.NoError(t, err)
	h, err := windows.CreateFile(name, windows.FILE_WRITE_ATTRIBUTES,
		windows.FILE_SHARE_READ|windows.FILE_SHARE_WRITE|windows.FILE_SHARE_DELETE,
		nil, windows.OPEN_EXISTING, windows.FILE_FLAG_BACKUP_SEMANTICS, 0)
	require.NoError(t, err)
	// FILE_CASE_SENSITIVE_INFORMATION requires a DWORD-aligned buffer.
	flags := uint32(windows.FILE_CS_FLAG_CASE_SENSITIVE_DIR)
	err = windows.SetFileInformationByHandle(h, windows.FileCaseSensitiveInfo, (*byte)(unsafe.Pointer(&flags)), uint32(unsafe.Sizeof(flags)))
	require.NoError(t, windows.CloseHandle(h))
	switch err {
	case windows.ERROR_NOT_SUPPORTED, windows.ERROR_INVALID_PARAMETER, windows.ERROR_ACCESS_DENIED, windows.ERROR_PRIVILEGE_NOT_HELD:
		t.Skipf("case-sensitive directories unavailable: %v", err)
	}
	require.NoError(t, err)
	cfg, sibling := filepath.Join(parent, "Cfg"), filepath.Join(parent, "cfg")
	require.NoError(t, os.Mkdir(cfg, 0o755))
	require.NoError(t, os.Mkdir(sibling, 0o755))
	home := t.TempDir()
	mustJunction(t, cfg, filepath.Join(home, "gortex"))
	t.Setenv("XDG_CONFIG_HOME", home)
	for _, dir := range []string{cfg, sibling} {
		path := filepath.Join(dir, "a.go")
		require.NoError(t, os.WriteFile(path, []byte("package p\n"), 0o600))
		_, protected := userConfigTarget(resolveWriteGuardPath(path))
		require.Equal(t, dir == cfg, protected, path)
	}
}
