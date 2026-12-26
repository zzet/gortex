package zed

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/zzet/gortex/internal/agents"
	"github.com/zzet/gortex/internal/agents/agentstest"
)

// TestZedUsesContextServersKey verifies Zed's idiosyncratic schema:
// top-level key is "context_servers" (not mcpServers or servers).
// A regression here would silently break the integration.
func TestZedUsesContextServersKey(t *testing.T) {
	env, _ := agentstest.NewEnv(t)
	// Detection: create the per-OS settings dir so Detect() succeeds.
	p := userSettingsPath(env.Home)
	if p == "" {
		t.Skip("unsupported OS for zed test")
	}
	if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
		t.Fatal(err)
	}

	a := New()
	res, err := a.Apply(env, agents.ApplyOpts{})
	if err != nil {
		t.Fatalf("apply: %v", err)
	}
	// Two creates: Zed's settings.json for the context_servers stanza
	// plus the project-root .rules file the Agent panel reads on
	// every turn.
	agentstest.AssertCountsByAction(t, res, map[agents.ActionKind]int{agents.ActionCreate: 2})

	cfg := agentstest.ReadJSON(t, p)
	if _, ok := cfg["mcpServers"]; ok {
		t.Fatalf("should not write mcpServers — Zed uses context_servers: %v", cfg)
	}
	servers, ok := cfg["context_servers"].(map[string]any)
	if !ok {
		t.Fatalf("missing context_servers key: %v", cfg)
	}
	gortex, ok := servers["gortex"].(map[string]any)
	if !ok {
		t.Fatalf("gortex entry missing: %v", servers)
	}
	if gortex["source"] != "custom" {
		t.Fatalf("expected source=custom, got %v", gortex["source"])
	}
}

func TestZedSettingsPaths(t *testing.T) {
	home := filepath.Join("/", "home", "user")
	cases := []struct {
		name string
		goos string
		xdg  string
		want string
	}{
		{
			name: "macOS uses config dir",
			goos: "darwin",
			want: filepath.Join(home, ".config", "zed", "settings.json"),
		},
		{
			name: "macOS honors XDG_CONFIG_HOME",
			goos: "darwin",
			xdg:  "/xdg",
			want: filepath.Join("/xdg", "zed", "settings.json"),
		},
		{
			name: "Linux honors XDG_CONFIG_HOME",
			goos: "linux",
			xdg:  "/xdg",
			want: filepath.Join("/xdg", "zed", "settings.json"),
		},
		{
			name: "Windows keeps AppData path",
			goos: "windows",
			want: filepath.Join(home, "AppData", "Roaming", "Zed", "settings.json"),
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := settingsPathForOS(tc.goos, home, tc.xdg); got != tc.want {
				t.Fatalf("settingsPathForOS = %q, want %q", got, tc.want)
			}
		})
	}
	if got := legacySettingsPathForOS("darwin", home); got != filepath.Join(home, "Library", "Application Support", "Zed", "settings.json") {
		t.Fatalf("legacySettingsPathForOS(darwin) = %q", got)
	}
	if got := legacySettingsPathForOS("linux", home); got != "" {
		t.Fatalf("legacySettingsPathForOS(linux) = %q, want empty", got)
	}
}

func TestZedApplyPreservesExistingSettingsAndComments(t *testing.T) {
	t.Setenv("XDG_CONFIG_HOME", "")
	cases := []struct {
		name     string
		original string
	}{
		{
			name: "comments and no context_servers",
			original: `// Zed settings
{
  // My theme
  "theme": "One Dark",
  "vim_mode": true,
  "note": "a, // not a comment"
}
`,
		},
		{
			name: "existing context_servers and comments",
			original: `/* Zed's first-run settings include comments */
{
  "theme": "One Dark",
  "context_servers": {
    // keep this server too
    "other": {
      "source": "custom",
      "command": "other"
    }
  },
  "terminal": {
    "font_size": 14
  }
}
`,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			env, _ := agentstest.NewEnv(t)
			p := userSettingsPath(env.Home)
			if p == "" {
				t.Skip("unsupported OS for zed test")
			}
			if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(p, []byte(tc.original), 0o644); err != nil {
				t.Fatal(err)
			}

			if _, err := New().Apply(env, agents.ApplyOpts{}); err != nil {
				t.Fatalf("apply: %v", err)
			}
			raw, err := os.ReadFile(p)
			if err != nil {
				t.Fatal(err)
			}
			got := string(raw)
			want := []string{"// Zed settings", "// My theme", "One Dark", "vim_mode", "not a comment"}
			if tc.name == "existing context_servers and comments" {
				want = []string{"Zed's first-run settings include comments", "keep this server too", "One Dark", "\"other\"", "font_size"}
			}
			for _, w := range want {
				if !strings.Contains(got, w) {
					t.Fatalf("existing content/comment %q was lost:\n%s", w, got)
				}
			}

			var cfg map[string]any
			if err := json.Unmarshal(agents.StripJSONComments(raw), &cfg); err != nil {
				t.Fatalf("merged settings are not valid JSONC: %v\n%s", err, got)
			}
			servers, ok := cfg["context_servers"].(map[string]any)
			if !ok {
				t.Fatalf("missing context_servers: %v", cfg)
			}
			if _, ok := servers["gortex"].(map[string]any); !ok {
				t.Fatalf("gortex entry missing: %v", servers)
			}
		})
	}
}

func TestZedLegacySettingsCleanup(t *testing.T) {
	t.Run("deletes file when only gortex remains", func(t *testing.T) {
		dir := t.TempDir()
		legacy := filepath.Join(dir, "settings.json")
		agentstest.WriteJSON(t, legacy, map[string]any{
			"context_servers": map[string]any{
				"gortex": map[string]any{"source": "custom", "command": "gortex", "args": []string{"mcp"}},
			},
		})
		action, err := cleanupLegacySettings(nil, legacy, agents.ApplyOpts{})
		if err != nil {
			t.Fatalf("cleanup: %v", err)
		}
		if action == nil || action.Action != agents.ActionDelete {
			t.Fatalf("action = %+v, want delete", action)
		}
		if _, err := os.Stat(legacy); !os.IsNotExist(err) {
			t.Fatalf("legacy file still exists: %v", err)
		}
	})

	t.Run("keeps other settings and comments", func(t *testing.T) {
		dir := t.TempDir()
		legacy := filepath.Join(dir, "settings.json")
		original := `// keep this comment
{
  "theme": "One Dark",
  "context_servers": {
    "gortex": {
      "source": "custom",
      "command": "gortex",
      "args": ["mcp"]
    },
    "other": {
      "source": "custom",
      "command": "other"
    }
  }
}
`
		if err := os.WriteFile(legacy, []byte(original), 0o644); err != nil {
			t.Fatal(err)
		}
		action, err := cleanupLegacySettings(nil, legacy, agents.ApplyOpts{})
		if err != nil {
			t.Fatalf("cleanup: %v", err)
		}
		if action == nil || action.Action != agents.ActionMerge {
			t.Fatalf("action = %+v, want merge", action)
		}
		raw, err := os.ReadFile(legacy)
		if err != nil {
			t.Fatal(err)
		}
		got := string(raw)
		if !strings.Contains(got, "keep this comment") || !strings.Contains(got, "One Dark") || !strings.Contains(got, "other") {
			t.Fatalf("legacy cleanup lost unrelated content:\n%s", got)
		}
		var cfg map[string]any
		if err := json.Unmarshal(agents.StripJSONComments(raw), &cfg); err != nil {
			t.Fatalf("legacy file is not valid JSONC: %v\n%s", err, got)
		}
		servers, _ := cfg["context_servers"].(map[string]any)
		if _, ok := servers["gortex"]; ok {
			t.Fatalf("gortex entry still present in legacy file: %v", servers)
		}
		if _, ok := servers["other"]; !ok {
			t.Fatalf("unrelated context server was removed: %v", servers)
		}
	})
}
