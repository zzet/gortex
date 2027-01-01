//go:build windows && (!gortex_mcp_sharded || gortex_mcp_shard2)

package mcp

import (
	"os"
	"os/exec"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

func TestDedicatedFreshExternalJunction(t *testing.T) {
	stack, call := nativeRelationFixture(t)
	alias := filepath.Join(filepath.Dir(stack.repoRoot), "outside-junction")
	out, err := exec.Command("cmd.exe", "/d", "/c", "mklink", "/J", alias, stack.repoRoot).CombinedOutput()
	require.NoError(t, err, string(out))
	t.Cleanup(func() { require.NoError(t, os.Remove(alias)) })
	before := call(5 * time.Second)
	require.False(t, before.IsError, resultText(before))
	require.EqualValues(t, 0, resultJSON(t, before)["total_affected"])
	require.NoError(t, os.WriteFile(filepath.Join(alias, "keep.go"), []byte("package repo\nfunc ViaJunction() { Old() }\n"), 0644))
	after := call(5 * time.Second)
	require.False(t, after.IsError, resultText(after))
	require.Contains(t, resultText(after), "repo/keep.go::ViaJunction")
	require.Equal(t, true, resultFreshness(t, after)["fresh"])
}
