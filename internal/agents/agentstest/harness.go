// Package agentstest provides shared helpers for writing
// golden-fixture-style tests against Adapter implementations.
// Every adapter test follows the same three-phase contract:
//
//  1. Create — Apply into an empty tmpdir. Expect N file creations.
//  2. Idempotent — Apply a second time into the same tmpdir. Expect
//     N skip actions (no writes, no merges).
//  3. Merge — Apply into a tmpdir that already contains a user file
//     with unrelated keys. Expect our content to be added without
//     clobbering the user's keys.
//
// The harness asserts on the agents.Result each phase returns so
// behaviour regressions surface with clear diffs rather than byte-
// level noise about map ordering.
package agentstest

import (
	"bytes"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/zzet/gortex/internal/agents"
	yaml "gopkg.in/yaml.v3"
)

// NewEnv returns an Env pointed at a temporary Root and Home.
// Stderr is a bytes.Buffer so tests can assert on progress lines;
// HookCommand is fixed so hook-writing adapters produce deterministic
// output.
func NewEnv(t *testing.T) (agents.Env, *bytes.Buffer) {
	t.Helper()
	root := t.TempDir()
	home := t.TempDir()
	buf := &bytes.Buffer{}
	return agents.Env{
		Root:         root,
		Home:         home,
		HookCommand:  "/tmp/test-gortex hook",
		Mode:         agents.ModeProject,
		InstallHooks: true,
		// Hermetic instruction-profile dir: global installs generate
		// profile files and read the active profile from here instead
		// of the developer's real ~/.gortex.
		InstructionsDir: filepath.Join(home, ".gortex", "instructions"),
		// SkillsRouting + GeneratedSkills are seeded so per-adapter
		// tests exercise the community-routing write path — which
		// is the only reason adapters touch per-repo instructions
		// files now. A real `gortex init` run sets these after
		// community generation; NewEnv fakes them with minimal
		// stubs so every adapter's test path stays realistic.
		SkillsRouting: StubSkillsRouting,
		GeneratedSkills: []agents.GeneratedSkill{{
			CommunityID: "test",
			Label:       "stub",
			DirName:     "gortex-stub",
			Content:     "---\nname: gortex-stub\ndescription: test stub\n---\n# Stub community\n",
		}},
		Stderr: buf,
	}, buf
}

// StubSkillsRouting is the fake routing payload NewEnv seeds. Kept
// small but with the marker-guarded wrapper contract preserved so
// tests that grep for the block shape stay realistic.
const StubSkillsRouting = `## Gortex Community Skills (test stub)

- stub: routes to gortex-stub/
`

// AssertCountsByAction fails the test when the result's action
// counts differ from the expected map. Used to declare "phase 1
// should produce 7 creates" in a readable way.
func AssertCountsByAction(t *testing.T, res *agents.Result, want map[agents.ActionKind]int) {
	t.Helper()
	got := make(map[agents.ActionKind]int)
	for _, f := range res.Files {
		got[f.Action]++
	}
	if len(got) != len(want) {
		t.Fatalf("unexpected action kinds: got %v, want %v", got, want)
	}
	for k, v := range want {
		if got[k] != v {
			t.Fatalf("%s: got %d, want %d (full: got %v, want %v)", k, got[k], v, got, want)
		}
	}
}

// AssertIdempotent re-runs Apply against the same env and checks
// that every returned action is a skip. This is the contract every
// adapter must honour: re-running `gortex init` never rewrites files
// that are already configured.
func AssertIdempotent(t *testing.T, a agents.Adapter, env agents.Env) {
	t.Helper()
	res, err := a.Apply(env, agents.ApplyOpts{})
	if err != nil {
		t.Fatalf("second Apply: %v", err)
	}
	for _, f := range res.Files {
		if f.Action != agents.ActionSkip {
			t.Fatalf("expected all skips on re-run, got %s for %s", f.Action, f.Path)
		}
	}
}

// AssertCommentedConfigKept checks an adapter whose program reads its JSON
// settings with comments: what the user has in the file at path stays, gortex
// is added to the object under keys, the original is kept as a backup, and
// later runs change nothing and make no further backup.
func AssertCommentedConfigKept(t *testing.T, a agents.Adapter, env agents.Env, path string, keys ...string) {
	t.Helper()
	original := "// my settings\n{\n  \"theme\": \"dark\", /* at night */\n  \"page\": \"https://example.com/a//b,}\",\n" +
		"  \"hooks\": {\"SessionStart\": [{\"hooks\": [{\"type\": \"command\", \"command\": \"my-hook\"}]}]}, // my hook\n  \"" +
		strings.Join(keys, `": {"`) + `": {"mine": {"command": "my-server"},}` + strings.Repeat("}", len(keys)-1) + ",\n}\n"
	writeFile(t, path, original)
	if _, err := a.Apply(env, agents.ApplyOpts{}); err != nil {
		t.Fatalf("apply: %v", err)
	}
	root := ReadJSON(t, path)
	servers := root
	for _, key := range keys {
		servers, _ = servers[key].(map[string]any)
	}
	mine, _ := servers["mine"].(map[string]any)
	if root["theme"] != "dark" || root["page"] != "https://example.com/a//b,}" || mine["command"] != "my-server" {
		t.Errorf("the user's settings are not all there: %v", root)
	}
	hooks, _ := root["hooks"].(map[string]any)
	if groups, _ := hooks["SessionStart"].([]any); len(groups) == 0 || fmt.Sprint(groups[0]) != "map[hooks:[map[command:my-hook type:command]]]" {
		t.Errorf("the user's hook is not there: %v", root)
	}
	if servers["gortex"] == nil {
		t.Errorf("no gortex entry: %v", root)
	}
	backups, _ := filepath.Glob(path + ".bak*")
	if len(backups) != 1 || readFile(t, backups[0]) != original {
		t.Fatalf("want one backup with the original, got %v", backups)
	}
	if log, ok := env.Stderr.(*bytes.Buffer); !ok || !strings.Contains(log.String(), "had comments, which are not kept; backup saved to "+backups[0]) {
		t.Errorf("the log does not name the backup:\n%v", env.Stderr)
	}

	merged := readFile(t, path)
	for _, opts := range []agents.ApplyOpts{{}, {Force: true}} {
		if _, err := a.Apply(env, opts); err != nil {
			t.Fatalf("apply again: %v", err)
		}
		if again, _ := filepath.Glob(path + ".bak*"); len(again) != 1 || readFile(t, path) != merged {
			t.Errorf("a later run (force %v) must change nothing, got backups %v and:\n%s", opts.Force, again, readFile(t, path))
		}
	}
}

// AssertBrokenConfigBackedUp checks that a broken settings file at path is
// replaced only once its backup is written.
func AssertBrokenConfigBackedUp(t *testing.T, a agents.Adapter, env agents.Env, path string) {
	t.Helper()
	broken := "{\"theme\": \"dark\", // the end is missing\n"
	writeFile(t, path, broken)
	if err := os.Mkdir(path+".bak", 0o755); err != nil {
		t.Fatal(err)
	}
	if _, err := a.Apply(env, agents.ApplyOpts{}); err == nil || readFile(t, path) != broken {
		t.Errorf("a broken file must stay when its backup fails, got (err=%v):\n%s", err, readFile(t, path))
	}
	if err := os.Remove(path + ".bak"); err != nil {
		t.Fatal(err)
	}
	if _, err := a.Apply(env, agents.ApplyOpts{}); err != nil {
		t.Fatalf("apply: %v", err)
	}
	if readFile(t, path+".bak") != broken || !strings.Contains(readFile(t, path), `"gortex"`) {
		t.Errorf("a broken file must be backed up and replaced, got:\n%s", readFile(t, path))
	}
}

func writeFile(t *testing.T, path, content string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
}

func readFile(t *testing.T, path string) string {
	t.Helper()
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	return string(data)
}

// ReadJSON parses a JSON file into a map — convenience for golden
// tests that want to assert on top-level keys without wrestling
// with the any type.
func ReadJSON(t *testing.T, path string) map[string]any {
	t.Helper()
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read %s: %v", path, err)
	}
	var out map[string]any
	if err := json.Unmarshal(data, &out); err != nil {
		t.Fatalf("parse %s: %v", path, err)
	}
	return out
}

// WriteJSON writes a pretty-printed map to path — for seeding
// "pre-populated" scenarios in merge tests.
func WriteJSON(t *testing.T, path string, obj map[string]any) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatalf("mkdir: %v", err)
	}
	data, err := json.MarshalIndent(obj, "", "  ")
	if err != nil {
		t.Fatalf("marshal: %v", err)
	}
	if err := os.WriteFile(path, data, 0o644); err != nil {
		t.Fatalf("write: %v", err)
	}
}

// ReadYAML parses a YAML file into a map — the YAML cousin of
// ReadJSON for adapters whose config lives in YAML (Hermes, Aider).
func ReadYAML(t *testing.T, path string) map[string]any {
	t.Helper()
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read %s: %v", path, err)
	}
	var out map[string]any
	if err := yaml.Unmarshal(data, &out); err != nil {
		t.Fatalf("parse %s: %v", path, err)
	}
	return out
}

// WriteYAML writes obj to path as YAML — for seeding "pre-populated"
// scenarios in merge tests.
func WriteYAML(t *testing.T, path string, obj map[string]any) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatalf("mkdir: %v", err)
	}
	data, err := yaml.Marshal(obj)
	if err != nil {
		t.Fatalf("marshal: %v", err)
	}
	if err := os.WriteFile(path, data, 0o644); err != nil {
		t.Fatalf("write: %v", err)
	}
}

// AssertRejectsWrongTypedMCPServers drives a real adapter through Apply with
// list, string and number values for mcpServers. Each must fail with an error
// naming the file and the setting, and leave the file byte-for-byte unchanged.
func AssertRejectsWrongTypedMCPServers(t *testing.T, a agents.Adapter, env agents.Env, path string, opts agents.ApplyOpts) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatalf("mkdir %s: %v", filepath.Dir(path), err)
	}
	for _, raw := range []string{`["mine"]`, `"mine"`, `42`} {
		t.Run("mcpServers="+raw, func(t *testing.T) {
			before := `{"mcpServers":` + raw + `,"other":"x"}`
			if err := os.WriteFile(path, []byte(before), 0o644); err != nil {
				t.Fatalf("seed %s: %v", path, err)
			}
			_, err := a.Apply(env, opts)
			if err == nil {
				t.Fatalf("Apply accepted mcpServers=%s", raw)
			}
			if !strings.Contains(err.Error(), path) {
				t.Errorf("error does not name the file %s: %v", path, err)
			}
			if !strings.Contains(err.Error(), "mcpServers") {
				t.Errorf("error does not name mcpServers: %v", err)
			}
			after, readErr := os.ReadFile(path)
			if readErr != nil {
				t.Fatalf("read %s: %v", path, readErr)
			}
			if string(after) != before {
				t.Errorf("%s was rewritten to %s", path, after)
			}
			if _, statErr := os.Stat(path + ".bak"); !os.IsNotExist(statErr) {
				t.Errorf("refusal wrote a backup at %s.bak", path)
			}
		})
	}
}
