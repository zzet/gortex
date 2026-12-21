//go:build windows

package mcp

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"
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
