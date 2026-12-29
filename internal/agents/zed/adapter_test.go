package zed

import (
	"bytes"
	"encoding/json"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"github.com/zzet/gortex/internal/agents"
	"github.com/zzet/gortex/internal/agents/agentstest"
)

// TestZedUsesContextServersKey verifies Zed's idiosyncratic schema:
// top-level key is "context_servers" (not mcpServers or servers).
// A regression here would silently break the integration.
func TestZedUsesContextServersKey(t *testing.T) {
	t.Setenv("XDG_CONFIG_HOME", "")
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
			name: "macOS ignores XDG_CONFIG_HOME",
			goos: "darwin",
			xdg:  "/xdg",
			want: filepath.Join(home, ".config", "zed", "settings.json"),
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

// TestZedApplyKeepsBOMAndCRLF: a leading UTF-8 BOM must not make the
// file look broken, and a CRLF file keeps its line endings.
func TestZedApplyKeepsBOMAndCRLF(t *testing.T) {
	t.Setenv("XDG_CONFIG_HOME", "")
	env, _ := agentstest.NewEnv(t)
	p := userSettingsPath(env.Home)
	if p == "" {
		t.Skip("unsupported OS for zed test")
	}
	if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
		t.Fatal(err)
	}
	bom := []byte{0xEF, 0xBB, 0xBF}
	original := append(append([]byte{}, bom...), []byte("{\r\n  \"theme\": \"One Dark\"\r\n}\r\n")...)
	if err := os.WriteFile(p, original, 0o644); err != nil {
		t.Fatal(err)
	}

	if _, err := New().Apply(env, agents.ApplyOpts{}); err != nil {
		t.Fatalf("apply: %v", err)
	}
	raw, err := os.ReadFile(p)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.HasPrefix(raw, bom) {
		t.Fatalf("leading BOM was dropped:\n%q", raw)
	}
	if lfs, crlfs := bytes.Count(raw, []byte("\n")), bytes.Count(raw, []byte("\r\n")); lfs != crlfs {
		t.Fatalf("lone LFs were mixed into a CRLF file (%d LF, %d CRLF):\n%q", lfs, crlfs, raw)
	}
	if _, err := os.Stat(p + ".bak"); err == nil {
		t.Fatal("a BOM'd CRLF file should have merged in place, not been backed up and rewritten")
	}
	var cfg map[string]any
	if err := json.Unmarshal(agents.StripJSONComments(bytes.TrimPrefix(raw, bom)), &cfg); err != nil {
		t.Fatalf("merged settings are not valid JSONC: %v\n%s", err, raw)
	}
	servers, ok := cfg["context_servers"].(map[string]any)
	if !ok {
		t.Fatalf("missing context_servers: %v", cfg)
	}
	if _, ok := servers["gortex"].(map[string]any); !ok {
		t.Fatalf("gortex entry missing: %v", servers)
	}
}

// TestZedBackupBeforeCommentDroppingRewrite covers the two paths that
// cannot keep the user's bytes: a file that is not valid JSONC at all,
// and a file that parses but whose root cannot be spliced into. Both
// are rewritten as plain JSON, so both must leave settings.json.bak.
func TestZedBackupBeforeCommentDroppingRewrite(t *testing.T) {
	t.Setenv("XDG_CONFIG_HOME", "")
	cases := []struct {
		name     string
		original string
	}{
		{
			name:     "file is not valid JSONC",
			original: "{\n  // my theme\n  \"theme\": \"One Dark\",\n",
		},
		{
			// Valid JSON, but there is no object to splice into, so the
			// in-place editor gives up and rewrites it.
			name:     "root is not an object",
			original: "null",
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
			bak, err := os.ReadFile(p + ".bak")
			if err != nil {
				t.Fatalf("missing backup: %v", err)
			}
			if string(bak) != tc.original {
				t.Fatalf("backup = %q, want the original %q", bak, tc.original)
			}
			cfg := agentstest.ReadJSON(t, p)
			servers, ok := cfg["context_servers"].(map[string]any)
			if !ok {
				t.Fatalf("missing context_servers after the rewrite: %v", cfg)
			}
			if _, ok := servers["gortex"].(map[string]any); !ok {
				t.Fatalf("gortex entry missing: %v", servers)
			}
		})
	}
}

// TestZedFailedBackupLeavesFileUntouched: a backup that cannot be
// written must abort the merge rather than drop the original.
func TestZedFailedBackupLeavesFileUntouched(t *testing.T) {
	t.Setenv("XDG_CONFIG_HOME", "")
	env, _ := agentstest.NewEnv(t)
	p := userSettingsPath(env.Home)
	if p == "" {
		t.Skip("unsupported OS for zed test")
	}
	if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
		t.Fatal(err)
	}
	original := "{\n  // my theme\n  \"theme\": \"One Dark\",\n"
	if err := os.WriteFile(p, []byte(original), 0o644); err != nil {
		t.Fatal(err)
	}
	// A directory where the backup should go makes that write fail.
	if err := os.Mkdir(p+".bak", 0o755); err != nil {
		t.Fatal(err)
	}

	if _, err := New().Apply(env, agents.ApplyOpts{}); err == nil {
		t.Fatal("apply succeeded even though the backup could not be written")
	}
	raw, err := os.ReadFile(p)
	if err != nil {
		t.Fatal(err)
	}
	if string(raw) != original {
		t.Fatalf("settings file was modified despite the failed backup:\n%s", raw)
	}
}

func TestZedLegacySettingsCleanup(t *testing.T) {
	t.Setenv("XDG_CONFIG_HOME", "")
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

	t.Run("keeps a file whose only other content is a comment", func(t *testing.T) {
		dir := t.TempDir()
		legacy := filepath.Join(dir, "settings.json")
		original := `// my notes about this file
{
  "context_servers": {
    "gortex": {
      "source": "custom",
      "command": "gortex",
      "args": ["mcp"]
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
			t.Fatalf("action = %+v, want merge (the comment keeps the file alive)", action)
		}
		raw, err := os.ReadFile(legacy)
		if err != nil {
			t.Fatalf("legacy file was deleted along with its comment: %v", err)
		}
		got := string(raw)
		if !strings.Contains(got, "my notes about this file") {
			t.Fatalf("the comment was lost:\n%s", got)
		}
		if strings.Contains(got, "gortex") {
			t.Fatalf("gortex entry still present in legacy file:\n%s", got)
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

func TestZedLeavesUnexpectedContextServers(t *testing.T) {
	t.Setenv("XDG_CONFIG_HOME", "")
	env, _ := agentstest.NewEnv(t)
	p := userSettingsPath(env.Home)
	if p == "" {
		t.Skip("unsupported OS for zed test")
	}
	if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
		t.Fatal(err)
	}
	for _, before := range []string{
		`{"context_servers":["existing"]}`,
		"{\n  // mine\n  \"context_servers\": \"existing\",\n}\n",
	} {
		for _, force := range []bool{false, true} {
			if err := os.WriteFile(p, []byte(before), 0o644); err != nil {
				t.Fatal(err)
			}
			if _, err := New().Apply(env, agents.ApplyOpts{Force: force}); err == nil {
				t.Errorf("expected error for non-object context_servers in %s", before)
			}
			if after, _ := os.ReadFile(p); string(after) != before {
				t.Errorf("file changed: %s", after)
			}
		}
	}
}

// TestZedKeepsCommentedSettings: Zed's own first settings.json starts with
// comments. Setup only inserts its entry and keeps every other byte, so it
// needs no backup, and a later run changes nothing.
func TestZedKeepsCommentedSettings(t *testing.T) {
	t.Setenv("XDG_CONFIG_HOME", "")
	const mine = "\"mine\": {\"command\": \"my-server\", \"args\": [\"a, // b\"]}"
	for name, original := range map[string]string{
		"around the servers":            "// my settings\n{\n  \"theme\": \"dark\", /* at night */\n  \"context_servers\": {\n    " + mine + ",\n  }, // servers\n}\n",
		"in front of a server":          "{\n  \"context_servers\": {\n    // mine\n    " + mine + "\n  }\n}\n",
		"behind the last server":        "{\n  \"context_servers\": {\n    " + mine + " // mine\n    // end\n  }\n}\n",
		"behind the last server, comma": "{\n  \"context_servers\": {\n    " + mine + ", // mine\n    /* end */\n  },\n}\n",
		"in front of the comma":         "{\n  \"context_servers\": {\n    " + mine + " /* mine */,\n  }\n}\n",
		"no server yet":                 "{\n  \"theme\": \"dark\",\n  \"context_servers\": {\n    // none yet\n  }\n}\n",
		"no servers":                    "{\n  \"theme\": \"dark\" // at night\n  // end\n}\n",
		"no servers, comma":             "{\n  \"theme\": \"dark\", // at night\n  // end\n}\n// after\n",
		"on one line":                   "{\"theme\": \"dark\", \"context_servers\": {" + mine + " /* end */}}",
		"only comments":                 "// my settings\n{\n  // none yet\n}\n",
	} {
		t.Run(name, func(t *testing.T) {
			env, _ := agentstest.NewEnv(t)
			path := userSettingsPath(env.Home)
			if path == "" {
				t.Skip("unsupported OS for zed test")
			}
			if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(path, []byte(original), 0o644); err != nil {
				t.Fatal(err)
			}
			settings := func(raw string) map[string]any {
				t.Helper()
				var root map[string]any
				if err := json.Unmarshal(agents.StripJSONComments([]byte(raw)), &root); err != nil {
					t.Fatalf("not valid: %v\n%s", err, raw)
				}
				if root["context_servers"] == nil {
					root["context_servers"] = map[string]any{}
				}
				return root
			}
			want := settings(original)
			want["context_servers"].(map[string]any)["gortex"] = map[string]any{
				"source": "custom", "command": "gortex", "args": []any{"mcp"},
			}
			merged := ""
			for _, opts := range []agents.ApplyOpts{{}, {}, {Force: true}} {
				if _, err := New().Apply(env, opts); err != nil {
					t.Fatalf("apply: %v", err)
				}
				raw, err := os.ReadFile(path)
				if err != nil {
					t.Fatal(err)
				}
				if merged == "" {
					merged = string(raw)
				} else if string(raw) != merged {
					t.Errorf("a later run (force %v) must change nothing, got:\n%s", opts.Force, raw)
				}
			}
			if got := settings(merged); !reflect.DeepEqual(got, want) {
				t.Errorf("settings are %v, want %v", got, want)
			}
			// Without one inserted piece, the file is the original.
			same := 0
			for same < len(original) && merged[same] == original[same] {
				same++
			}
			if !strings.HasSuffix(merged, original[same:]) || len(merged) <= len(original) {
				t.Errorf("a byte of the original is gone:\n%s", merged)
			}
			if backups, _ := filepath.Glob(path + ".bak*"); len(backups) != 0 {
				t.Errorf("nothing is lost, so no backup is needed: %v", backups)
			}
		})
	}

	env, _ := agentstest.NewEnv(t)
	if path := userSettingsPath(env.Home); path != "" {
		agentstest.AssertBrokenConfigBackedUp(t, New(), env, path)
	}
}
