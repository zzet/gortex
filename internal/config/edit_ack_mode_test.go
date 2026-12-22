package config

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestInvalidEditAckConfigurationRefusesLoading(t *testing.T) {
	path := filepath.Join(t.TempDir(), "config.yaml")
	require.NoError(t, os.WriteFile(path, []byte("edit:\n  ack: immediate\n"), 0o600))
	t.Run("workspace", func(t *testing.T) {
		_, err := Load(path)
		require.ErrorContains(t, err, "edit.ack")
	})
	t.Run("global", func(t *testing.T) {
		_, err := LoadGlobal(path)
		require.ErrorContains(t, err, "edit.ack")
	})
}

func TestEditAckDefaultsToLocalAndHonoursExplicitFull(t *testing.T) {
	for _, tc := range []struct {
		name string
		body string
		want EditAckMode
	}{
		{name: "unset", body: "", want: EditAckLocal},
		{name: "explicit full", body: "edit:\n  ack: full\n", want: EditAckFull},
	} {
		t.Run(tc.name, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "config.yaml")
			require.NoError(t, os.WriteFile(path, []byte(tc.body), 0o600))
			workspace, err := Load(path)
			require.NoError(t, err)
			mode, err := workspace.Edit.AckMode()
			require.NoError(t, err)
			require.Equal(t, tc.want, mode)
			global, err := LoadGlobal(path)
			require.NoError(t, err)
			mode, err = global.Edit.AckMode()
			require.NoError(t, err)
			require.Equal(t, tc.want, mode)
		})
	}
}
