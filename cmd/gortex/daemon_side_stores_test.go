package main

import (
	"encoding/json"
	"errors"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"
	"go.uber.org/zap"

	"github.com/zzet/gortex/internal/persistence"
	"github.com/zzet/gortex/internal/platform"
)

// The daemon runs in the folder of whoever starts it, such as an agent
// session. What it has saved must not depend on that.
func TestDaemonFindsWhatItSavedFromAnotherFolder(t *testing.T) {
	startupPublicationEnv(t)
	type call func(tool string, args map[string]any) string
	daemonIn := func(folder string, use func(call)) {
		t.Chdir(folder)
		state, err := buildDaemonState(zap.NewNop())
		require.NoError(t, err)
		defer func() { require.NoError(t, state.shared.Close()) }()
		use(func(tool string, args map[string]any) string {
			state.mcpServer.EnsureToolPromoted(tool)
			frame, err := json.Marshal(map[string]any{
				"jsonrpc": "2.0", "id": 1, "method": "tools/call",
				"params": map[string]any{"name": tool, "arguments": args},
			})
			require.NoError(t, err)
			reply, err := json.Marshal(state.mcpServer.MCPServer().HandleMessage(t.Context(), frame))
			require.NoError(t, err)
			require.NotContains(t, string(reply), `"isError":true`)
			require.NotContains(t, string(reply), `"error":{`)
			return string(reply)
		})
	}

	// Rows that an earlier version saved while it ran in two other folders.
	saveEarlier := func(dir, name string, save func(s *persistence.SidecarStore, key, folder string) error) {
		path := persistence.DefaultSidecarPath(dir)
		sidecar, err := persistence.OpenSidecar(path)
		require.NoError(t, err)
		for _, folder := range []string{"first", "second"} {
			key := persistence.RepoCacheKey(filepath.Join(t.TempDir(), name))
			require.NoError(t, save(sidecar, key, folder))
		}
		require.NoError(t, persistence.CloseSidecar(path))
	}
	saveEarlier(platform.DataDir(), "daemon", func(s *persistence.SidecarStore, key, folder string) error {
		return errors.Join(
			s.UpsertNote(key, persistence.NoteEntry{ID: folder, Body: "a note from the " + folder + " folder"}),
			s.UpsertMemory(key, persistence.MemoryEntry{ID: folder, Kind: "gotcha", Body: "a memory from the " + folder + " folder"}),
			s.UpsertSuppression(key, persistence.SuppressionEntry{IdentityKey: folder, Reason: "a finding from the " + folder + " folder"}))
	})
	saveEarlier(platform.MemoriesDir(), "global", func(s *persistence.SidecarStore, key, folder string) error {
		return s.UpsertMemory(key, persistence.MemoryEntry{ID: folder, Kind: "gotcha", Body: "a global memory from the " + folder + " folder"})
	})

	check := func(call call) {
		for what, reply := range map[string]string{
			"a note":          call("query_notes", nil),
			"a memory":        call("query_memories", nil),
			"a global memory": call("query_memories", map[string]any{"scope": "global"}),
			"a finding":       call("suppress_finding", map[string]any{"action": "list"}),
		} {
			for _, folder := range []string{"first", "second", "third"} {
				require.Contains(t, reply, what+" from the "+folder+" folder")
			}
		}
	}
	daemonIn(t.TempDir(), func(call call) {
		call("save_note", map[string]any{"body": "a note from the third folder"})
		call("store_memory", map[string]any{"body": "a memory from the third folder", "kind": "gotcha"})
		call("store_memory", map[string]any{"body": "a global memory from the third folder", "kind": "gotcha", "scope": "global"})
		call("suppress_finding", map[string]any{
			"rule": "no-panic", "file": "main.go", "reason": "a finding from the third folder",
		})
		check(call)
	})
	daemonIn(t.TempDir(), check)
}
