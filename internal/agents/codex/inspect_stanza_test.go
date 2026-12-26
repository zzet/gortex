package codex

import (
	"os"
	"path/filepath"
	"runtime"
	"testing"

	toml "github.com/pelletier/go-toml/v2"

	"github.com/zzet/gortex/internal/agents"
)

// fakeGortexOnPath puts an executable named gortex first on PATH and returns
// its path, so the installer pins a command that exists.
func fakeGortexOnPath(t *testing.T) string {
	t.Helper()
	dir := t.TempDir()
	name := "gortex"
	if runtime.GOOS == "windows" {
		name += ".exe"
	}
	path := filepath.Join(dir, name)
	if err := os.WriteFile(path, []byte("#!/bin/sh\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", dir)
	return path
}

func writeCodexConfig(t *testing.T, home string, root map[string]any) {
	t.Helper()
	body, err := toml.Marshal(root)
	if err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(home, ".codex", "config.toml")
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, body, 0o600); err != nil {
		t.Fatal(err)
	}
}

// Doctor tells a current Gortex MCP entry from one an upgrade left behind:
// authorship first (an entry Gortex did not write is never current), then
// whether its command still exists, then whether installing from this
// binary would change it.
func TestInspectCodexMCPStanzaStatus(t *testing.T) {
	fakeGortexOnPath(t)
	installed := func(t *testing.T) map[string]any {
		t.Helper()
		root := map[string]any{}
		if changed, err := upsertCodexMCPServer(root, agents.ApplyOpts{}); err != nil || !changed {
			t.Fatalf("installer wrote nothing into an empty config: changed=%v err=%v", changed, err)
		}
		return root
	}
	for _, tc := range []struct {
		name string
		root func(t *testing.T) map[string]any
		want string
	}{
		{name: "current", root: installed, want: MCPStanzaCurrent},
		{name: "stale", want: MCPStanzaStale, root: func(t *testing.T) map[string]any {
			root := installed(t)
			delete(root["mcp_servers"].(map[string]any)["gortex"].(map[string]any), "env_vars")
			return root
		}},
		{name: "stale command missing", want: MCPStanzaStaleCommandMissing, root: func(t *testing.T) map[string]any {
			root := installed(t)
			root["mcp_servers"].(map[string]any)["gortex"].(map[string]any)["command"] = filepath.Join(t.TempDir(), "removed", "gortex")
			return root
		}},
		{name: "missing", want: MCPStanzaMissing, root: func(*testing.T) map[string]any {
			return map[string]any{"model": "o3"}
		}},
		{name: "foreign", want: MCPStanzaForeign, root: func(*testing.T) map[string]any {
			return map[string]any{"mcp_servers": map[string]any{"gortex": map[string]any{
				"command": "/usr/local/bin/my-wrapper", "args": []string{"--serve"},
			}}}
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			home := t.TempDir()
			writeCodexConfig(t, home, tc.root(t))
			state := Inspect(home)
			if state.MCPStanza != tc.want {
				t.Fatalf("MCPStanza = %q, want %q", state.MCPStanza, tc.want)
			}
			if got := Inspect(home); got.MCPStanza != tc.want {
				t.Fatalf("a second Inspect saw %q: the check changed the config it read", got.MCPStanza)
			}
		})
	}
	if got := Inspect(t.TempDir()).MCPStanza; got != MCPStanzaMissing {
		t.Fatalf("MCPStanza without a config = %q, want missing", got)
	}
}
