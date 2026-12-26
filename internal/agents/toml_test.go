package agents

import (
	"bytes"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"

	toml "github.com/pelletier/go-toml/v2"
)

func TestMergeTOMLPreservesUntouchedSections(t *testing.T) {
	const userPrefix = `# User settings
model = "fixture-model" # preserve the model spelling
instructions = """
This resembles a table header but is part of the string.
[mcp_servers.gortex]
"""

`
	const userTrust = `[projects."/fixture/repo"] # folder trust
trust_level = "trusted" # preserve the user's comment

["projects.extra"]
note = "a quoted key containing a dot"
`
	const managed = `[mcp_servers.gortex]
command = 'gortex'
args = ['mcp']
`
	for _, test := range []struct {
		name    string
		seed    string
		lineEnd string
		mutate  func(map[string]any)
		check   func(*testing.T, map[string]any)
	}{
		{
			name: "append first install after CRLF settings",
			seed: userPrefix + userTrust, lineEnd: "\r\n",
			mutate: func(root map[string]any) {
				root["mcp_servers"] = map[string]any{"gortex": map[string]any{"command": "gortex"}}
			},
			check: func(t *testing.T, root map[string]any) {
				t.Helper()
				if root["mcp_servers"].(map[string]any)["gortex"].(map[string]any)["command"] != "gortex" {
					t.Fatal("missing new Gortex command")
				}
			},
		},
		{
			name: "upgrade existing stanza",
			seed: userPrefix + managed + "\n" + userTrust, lineEnd: "\n",
			mutate: func(root map[string]any) {
				root["mcp_servers"].(map[string]any)["gortex"].(map[string]any)["env_vars"] = []string{"XDG_RUNTIME_DIR"}
			},
			check: func(t *testing.T, root map[string]any) {
				t.Helper()
				server := root["mcp_servers"].(map[string]any)["gortex"].(map[string]any)
				if got := server["env_vars"].([]any); len(got) != 1 || got[0] != "XDG_RUNTIME_DIR" {
					t.Fatalf("updated allowlist = %v", got)
				}
			},
		},
		{
			name: "uninstall managed stanza",
			seed: userPrefix + userTrust + "\n" + managed, lineEnd: "\n",
			mutate: func(root map[string]any) {
				delete(root, "mcp_servers")
			},
			check: func(t *testing.T, root map[string]any) {
				t.Helper()
				if _, present := root["mcp_servers"]; present {
					t.Fatal("uninstalled MCP server is still present")
				}
			},
		},
	} {
		t.Run(test.name, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "config.toml")
			if err := os.WriteFile(path, []byte(strings.ReplaceAll(test.seed, "\n", test.lineEnd)), 0o600); err != nil {
				t.Fatal(err)
			}
			action, err := MergeTOML(io.Discard, path, func(root map[string]any, _ bool) (bool, error) {
				test.mutate(root)
				return true, nil
			}, ApplyOpts{})
			if err != nil || action.Action != ActionMerge {
				t.Fatalf("merge = %#v %v", action, err)
			}
			result, err := os.ReadFile(path)
			if err != nil {
				t.Fatal(err)
			}
			if !bytes.HasPrefix(result, []byte(strings.ReplaceAll(userPrefix, "\n", test.lineEnd))) ||
				!bytes.Contains(result, []byte(strings.ReplaceAll(userTrust, "\n", test.lineEnd))) {
				t.Fatalf("user config changed:\n%s", result)
			}
			var root map[string]any
			if err := toml.Unmarshal(result, &root); err != nil {
				t.Fatal(err)
			}
			test.check(t, root)
		})
	}
}

func TestMergeTOMLPreservesSeparateChildTables(t *testing.T) {
	const user = `[mcp_servers."other"] # retain adjacent server
command = "another-server"

[features] # user feature choices
hooks = true

[hooks.state."/fixture/hooks.json:session_start:0:0"]
trusted_hash = "fixture-trust" # retain the approval
`
	path := filepath.Join(t.TempDir(), "config.toml")
	if err := os.WriteFile(path, []byte(user), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := MergeTOML(io.Discard, path, func(root map[string]any, _ bool) (bool, error) {
		root["mcp_servers"].(map[string]any)["gortex"] = map[string]any{"command": "gortex"}
		root["features"].(map[string]any)["code_mode"] = map[string]any{"direct_only_tool_namespaces": []string{"gortex"}}
		root["hooks"].(map[string]any)["Stop"] = []map[string]any{{"hooks": []map[string]any{{"type": "command", "command": "gortex hook"}}}}
		return true, nil
	}, ApplyOpts{}); err != nil {
		t.Fatal(err)
	}
	result, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.HasPrefix(result, []byte(user)) {
		t.Fatalf("rewrote a separately declared user setting:\n%s", result)
	}
}

func TestMergeTOMLRewritesOnlyTheChangedInlineNamespace(t *testing.T) {
	const user = `[projects."/fixture/repo"] # keep this trust table
trust_level = "trusted"
`
	path := filepath.Join(t.TempDir(), "config.toml")
	seed := `features = { hooks = true, code_mode = { enabled = false } }` + "\n\n" + user
	if err := os.WriteFile(path, []byte(seed), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := MergeTOML(io.Discard, path, func(root map[string]any, _ bool) (bool, error) {
		root["features"].(map[string]any)["code_mode"].(map[string]any)["direct_only_tool_namespaces"] = []string{"gortex"}
		return true, nil
	}, ApplyOpts{}); err != nil {
		t.Fatal(err)
	}
	result, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Contains(result, []byte(user)) {
		t.Fatalf("rewrote the unrelated project table:\n%s", result)
	}
	var root map[string]any
	if err := toml.Unmarshal(result, &root); err != nil {
		t.Fatal(err)
	}
	features := root["features"].(map[string]any)
	codeMode := features["code_mode"].(map[string]any)
	if features["hooks"] != true || codeMode["enabled"] != false || codeMode["direct_only_tool_namespaces"] == nil {
		t.Fatalf("unexpected merged features: %#v", features)
	}
}

func TestMergeTOML_BackupDoesNotReplaceOlderBackup(t *testing.T) {
	path := filepath.Join(t.TempDir(), "config.toml")
	add := func(root map[string]any, _ bool) (bool, error) {
		root["model"] = "ok"
		return true, nil
	}
	for _, broken := range []string{"[mcp_servers\n", "=broken\n"} {
		if err := os.WriteFile(path, []byte(broken), 0o644); err != nil {
			t.Fatal(err)
		}
		if _, err := MergeTOML(io.Discard, path, add, ApplyOpts{}); err != nil {
			t.Fatalf("merge %q: %v", broken, err)
		}
	}
	for backup, want := range map[string]string{".bak": "[mcp_servers\n", ".bak.1": "=broken\n"} {
		got, err := os.ReadFile(path + backup)
		if err != nil || string(got) != want {
			t.Fatalf("%s = %q (err=%v), want %q", backup, got, err, want)
		}
	}
}
