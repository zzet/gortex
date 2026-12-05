package main

import (
	"bytes"
	"os"
	"path/filepath"
	"testing"

	"github.com/spf13/cobra"
	"github.com/stretchr/testify/require"
	"gopkg.in/yaml.v3"

	"github.com/zzet/gortex/internal/config"
)

func TestFileGrantCommandInspectsWithoutProfileHooks(t *testing.T) {
	note := filepath.Join(t.TempDir(), "note.md")
	require.NoError(t, os.WriteFile(note, []byte("disposable note"), 0600))
	root := &cobra.Command{Use: "gortex",
		PersistentPreRun:  func(*cobra.Command, []string) { t.Fatal("inspection invoked profile startup") },
		PersistentPostRun: func(*cobra.Command, []string) { t.Fatal("inspection invoked telemetry") },
	}
	root.AddCommand(newFileGrantCmd())
	var out bytes.Buffer
	root.SetOut(&out)
	root.SetArgs([]string{"file-grant", note})
	require.NoError(t, root.Execute())
	var grants []config.FileGrant
	require.NoError(t, yaml.Unmarshal(out.Bytes(), &grants))
	want, err := config.InspectFileGrant(note)
	require.NoError(t, err)
	require.Equal(t, []config.FileGrant{want}, grants)
}
