package claudecode

import (
	"context"
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"
)

// pluginCLIEnv names the Claude Code binary TestPluginOnClaudeCode drives. The
// skill-drift workflow points it at the version in tools/claude-cli-min. To check
// the oldest version the plugin supports, point it at a 2.1.139 binary.
const pluginCLIEnv = "GORTEX_TEST_CLAUDE_CLI"

// TestPluginOnClaudeCode installs and updates the generated plugin with a real
// Claude Code, then starts a session and checks what the plugin's MCP server and
// hooks receive. `claude plugin update` reports success even when the new
// manifest does not load, so only a session shows that the update worked.
//
// Each case has its own profile. The sessions reach no model: the API address
// is a closed local port, and the server and hooks start before the first
// request.
func TestPluginOnClaudeCode(t *testing.T) {
	claude := os.Getenv(pluginCLIEnv)
	if claude == "" {
		t.Skipf("set %s to a claude binary to run this", pluginCLIEnv)
	}
	if runtime.GOOS == "windows" {
		t.Skip("the stand-in gortex is a shell script")
	}

	cases := []struct {
		name, settings, wantTools, wantMode string
		update                              bool
	}{
		// Claude Code fills in the default of an unset option in .mcp.json, but
		// passes hooks no variable for it. gortex hook then uses its own default.
		{name: "install, unset", wantTools: "default", wantMode: "unset"},
		{name: "install, valid", settings: `{"tools_preset":"full","hook_mode":"enrich"}`, wantTools: "full", wantMode: "enrich"},
		// Claude Code passes free text on as it is. TestPluginToolPreset and
		// TestPluginHookModeSetting check that gortex then uses its defaults.
		{name: "install, malformed", settings: `{"tools_preset":"ful","hook_mode":"bogus"}`, wantTools: "ful", wantMode: "bogus"},
		{name: "update, unset", update: true, wantTools: "default", wantMode: "unset"},
		{name: "update, valid", update: true, settings: `{"tools_preset":"full","hook_mode":"enrich"}`, wantTools: "full", wantMode: "enrich"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			p := newClaudeProfile(t, claude)
			market := filepath.Join(p.home, "marketplace")
			emit := func(version string) {
				if _, err := EmitMarketplace(PluginBundleSpec{TargetDir: market, Version: version}); err != nil {
					t.Fatal(err)
				}
			}
			ref := pluginName + "@" + marketplaceName

			emit("0.1.0")
			if tc.update {
				dropPluginSettings(t, filepath.Join(market, filepath.FromSlash(marketplacePluginSource)))
			}
			p.run("plugin", "marketplace", "add", market)
			p.run("plugin", "install", ref)
			if tc.update {
				emit("0.2.0")
				p.run("plugin", "marketplace", "update", marketplaceName)
				p.run("plugin", "update", ref)
			}
			if tc.settings != "" {
				p.configure(ref, tc.settings)
			}

			mcp, hook := p.session()
			if want := "tools=" + tc.wantTools; !strings.Contains(mcp, want) {
				t.Errorf("gortex mcp got %q, want %s", mcp, want)
			}
			if want := "mode=" + tc.wantMode; !strings.Contains(hook, want) {
				t.Errorf("gortex hook got %q, want %s", hook, want)
			}
		})
	}
}

// dropPluginSettings turns a bundle into one from before the plugin had settings.
func dropPluginSettings(t *testing.T, plugin string) {
	t.Helper()
	editJSON(t, filepath.Join(plugin, PluginManifestPath()), func(m map[string]any) { delete(m, "userConfig") })
	editJSON(t, filepath.Join(plugin, PluginMCPPath()), func(m map[string]any) {
		delete(m["gortex"].(map[string]any), "env")
	})
}

func editJSON(t *testing.T, path string, edit func(map[string]any)) {
	t.Helper()
	body, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	var m map[string]any
	if err := json.Unmarshal(body, &m); err != nil {
		t.Fatal(err)
	}
	edit(m)
	if body, err = json.Marshal(m); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, body, 0o644); err != nil {
		t.Fatal(err)
	}
}

// claudeProfile is a Claude Code home of its own, with a stand-in gortex on PATH
// that logs its arguments and the settings it was given.
type claudeProfile struct {
	t                     *testing.T
	claude, home, project string
	log                   string
	env                   []string
}

func newClaudeProfile(t *testing.T, claude string) *claudeProfile {
	t.Helper()
	home := t.TempDir()
	p := &claudeProfile{t: t, claude: claude, home: home, project: filepath.Join(home, "project"), log: filepath.Join(home, "gortex.log")}
	bin := filepath.Join(home, "bin")
	for _, dir := range []string{bin, p.project} {
		if err := os.MkdirAll(dir, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	stub := "#!/bin/sh\necho \"$1 tools=${" + PluginToolsEnv + "-unset} mode=${CLAUDE_PLUGIN_OPTION_HOOK_MODE-unset}\" >> '" + p.log + "'\n"
	if err := os.WriteFile(filepath.Join(bin, "gortex"), []byte(stub), 0o755); err != nil {
		t.Fatal(err)
	}
	p.env = []string{
		"HOME=" + home,
		"PATH=" + bin + string(os.PathListSeparator) + os.Getenv("PATH"),
		"DISABLE_AUTOUPDATER=1",
		"CLAUDE_CODE_DISABLE_NONESSENTIAL_TRAFFIC=1",
		"ANTHROPIC_BASE_URL=http://127.0.0.1:9",
		"ANTHROPIC_API_KEY=not-a-key",
	}
	return p
}

func (p *claudeProfile) command(ctx context.Context, args ...string) *exec.Cmd {
	cmd := exec.CommandContext(ctx, p.claude, args...)
	cmd.Dir, cmd.Env, cmd.WaitDelay = p.project, p.env, 5*time.Second
	return cmd
}

func (p *claudeProfile) run(args ...string) {
	p.t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()
	if out, err := p.command(ctx, args...).CombinedOutput(); err != nil {
		p.t.Fatalf("claude %s: %v\n%s", strings.Join(args, " "), err, out)
	}
}

// configure stores the plugin's options where Claude Code does.
func (p *claudeProfile) configure(ref, options string) {
	p.t.Helper()
	editJSON(p.t, filepath.Join(p.home, ".claude", "settings.json"), func(m map[string]any) {
		m["pluginConfigs"] = map[string]any{ref: map[string]any{"options": json.RawMessage(options)}}
	})
}

// session starts a session and returns what the stand-in logged first for
// `gortex mcp` and for `gortex hook`. It stops the session once it has both.
func (p *claudeProfile) session() (mcp, hook string) {
	p.t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()
	cmd := p.command(ctx, "-p", "hi")
	var out strings.Builder
	cmd.Stdout, cmd.Stderr = &out, &out
	if err := cmd.Start(); err != nil {
		p.t.Fatal(err)
	}
	done := make(chan struct{})
	go func() { _ = cmd.Wait(); close(done) }()

	for ended := false; ; {
		log, _ := os.ReadFile(p.log)
		for _, line := range strings.Split(string(log), "\n") {
			if mcp == "" && strings.HasPrefix(line, "mcp ") {
				mcp = line
			}
			if hook == "" && strings.HasPrefix(line, "hook ") {
				hook = line
			}
		}
		if (mcp != "" && hook != "") || ended {
			cancel()
			<-done
			if mcp == "" || hook == "" {
				p.t.Fatalf("the session started gortex mcp: %t, gortex hook: %t\n%s", mcp != "", hook != "", out.String())
			}
			return mcp, hook
		}
		select {
		case <-done:
			ended = true
		case <-time.After(100 * time.Millisecond):
		}
	}
}
