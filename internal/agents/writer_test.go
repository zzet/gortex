package agents

import (
	"bytes"
	"encoding/json"
	"io"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/zzet/gortex/internal/platform"
)

// TestWriteIfNotExistsCreatesAndSkips covers both the create and
// skip branches of the helper plus the DryRun prediction. Golden
// fixtures don't exercise DryRun, so we test it explicitly here.
func TestWriteIfNotExistsCreatesAndSkips(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "nested", "file.txt")

	var buf bytes.Buffer

	// 1. First call creates the file.
	a, err := WriteIfNotExists(&buf, path, "hello", ApplyOpts{})
	if err != nil {
		t.Fatalf("create: %v", err)
	}
	if a.Action != ActionCreate {
		t.Fatalf("expected create, got %q", a.Action)
	}
	got, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read back: %v", err)
	}
	if string(got) != "hello" {
		t.Fatalf("content: got %q want %q", got, "hello")
	}

	// 2. Second call finds the file and skips.
	a, err = WriteIfNotExists(&buf, path, "different", ApplyOpts{})
	if err != nil {
		t.Fatalf("skip: %v", err)
	}
	if a.Action != ActionSkip {
		t.Fatalf("expected skip, got %q", a.Action)
	}
	// Content must be unchanged — skip is never overwrite.
	got, _ = os.ReadFile(path)
	if string(got) != "hello" {
		t.Fatalf("skip must not overwrite: got %q", got)
	}

	// 3. DryRun on a missing file reports would-create, doesn't write.
	missing := filepath.Join(dir, "new.txt")
	a, err = WriteIfNotExists(&buf, missing, "x", ApplyOpts{DryRun: true})
	if err != nil {
		t.Fatalf("dry-run: %v", err)
	}
	if a.Action != ActionWouldCreate {
		t.Fatalf("expected would-create, got %q", a.Action)
	}
	if _, err := os.Stat(missing); !os.IsNotExist(err) {
		t.Fatalf("dry-run wrote file: %v", err)
	}
}

// TestMergeJSONCreatesMergesAndSkipsIdempotent covers the three
// transitions the MCP installer relies on: fresh file, merge into
// existing, and no-op on re-run. This is the behavioural contract
// golden tests will compare against byte-for-byte.
// TestMergeJSON_DryRunNeverWritesBackup guards the regression where a
// dry-run over a malformed (or empty) existing file still dropped a
// .bak sibling on disk — dry-run must touch nothing.
func TestMergeJSON_DryRunNeverWritesBackup(t *testing.T) {
	dir := t.TempDir()
	add := func(root map[string]any, _ bool) (bool, error) {
		return UpsertMCPServer(root, "gortex", DefaultGortexMCPEntry(), ApplyOpts{}), nil
	}

	// A malformed existing file under dry-run.
	mal := filepath.Join(dir, "malformed.json")
	if err := os.WriteFile(mal, []byte("{not json"), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := MergeJSON(io.Discard, mal, add, ApplyOpts{DryRun: true}); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(mal + ".bak"); !os.IsNotExist(err) {
		t.Errorf("dry-run must not write a .bak (err=%v)", err)
	}

	// An empty file is treated as an empty object, not malformed: no
	// backup even on a real write.
	empty := filepath.Join(dir, "empty.json")
	if err := os.WriteFile(empty, []byte(""), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := MergeJSON(io.Discard, empty, add, ApplyOpts{}); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(empty + ".bak"); !os.IsNotExist(err) {
		t.Errorf("an empty file must not be treated as malformed / backed up (err=%v)", err)
	}

	// A genuinely malformed file on the real write path still gets a .bak.
	mal2 := filepath.Join(dir, "malformed2.json")
	if err := os.WriteFile(mal2, []byte("garbage{"), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := MergeJSON(io.Discard, mal2, add, ApplyOpts{}); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(mal2 + ".bak"); err != nil {
		t.Errorf("a real merge over a malformed file should keep a .bak: %v", err)
	}
}

// TestMergeJSON_FailedBackupKeepsMalformedFile: the only copy of a malformed
// config must survive when its backup cannot be written (#3105).
func TestMergeJSON_FailedBackupKeepsMalformedFile(t *testing.T) {
	path := filepath.Join(t.TempDir(), "mcp.json")
	original := []byte(`{"mcpServers": {"mine": {"command": "my-server"}},}`)
	if err := os.WriteFile(path, original, 0o644); err != nil {
		t.Fatal(err)
	}
	// A directory in the backup's place makes the backup write fail.
	if err := os.Mkdir(path+".bak", 0o755); err != nil {
		t.Fatal(err)
	}
	add := func(root map[string]any, _ bool) (bool, error) {
		return UpsertMCPServer(root, "gortex", DefaultGortexMCPEntry(), ApplyOpts{}), nil
	}

	var logs bytes.Buffer
	if _, err := MergeJSON(&logs, path, add, ApplyOpts{}); err == nil {
		t.Error("a failed backup must be returned as an error")
	}
	if got, err := os.ReadFile(path); err != nil || !bytes.Equal(got, original) {
		t.Errorf("the malformed file must be left alone, got %q (err=%v)", got, err)
	}
	if strings.Contains(logs.String(), "backup saved") {
		t.Errorf("the log claims a backup that does not exist: %s", logs.String())
	}
}

// TestMergeJSON_NullFileIsAnEmptyObject: a file holding only `null` decodes
// to a nil map, and merging into it panicked with "assignment to entry in
// nil map". It is merged like an empty file, without a backup.
func TestMergeJSON_NullFileIsAnEmptyObject(t *testing.T) {
	path := filepath.Join(t.TempDir(), "mcp.json")
	if err := os.WriteFile(path, []byte("null\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	add := func(root map[string]any, _ bool) (bool, error) {
		return UpsertMCPServer(root, "gortex", DefaultGortexMCPEntry(), ApplyOpts{}), nil
	}
	a, err := MergeJSON(io.Discard, path, add, ApplyOpts{})
	if err != nil || a.Action != ActionMerge {
		t.Fatalf("merge into a null file: action %q, err %v", a.Action, err)
	}
	if _, err := os.Stat(path + ".bak"); !os.IsNotExist(err) {
		t.Errorf("a null file must not be backed up as malformed (err=%v)", err)
	}
}

func TestMergeJSONCreatesMergesAndSkipsIdempotent(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "mcp.json")

	var buf bytes.Buffer

	addGortex := func(root map[string]any, existed bool) (bool, error) {
		return UpsertMCPServer(root, "gortex", DefaultGortexMCPEntry(), ApplyOpts{}), nil
	}

	// 1. Missing file -> create.
	a, err := MergeJSON(&buf, path, addGortex, ApplyOpts{})
	if err != nil {
		t.Fatalf("create: %v", err)
	}
	if a.Action != ActionCreate {
		t.Fatalf("expected create, got %q", a.Action)
	}

	// 2. Re-run -> skip (idempotent).
	a, err = MergeJSON(&buf, path, addGortex, ApplyOpts{})
	if err != nil {
		t.Fatalf("skip: %v", err)
	}
	if a.Action != ActionSkip {
		t.Fatalf("expected skip, got %q", a.Action)
	}

	// 3. Pre-populate with an unrelated MCP server, merge adds ours
	//    without clobbering theirs.
	existing := map[string]any{
		"mcpServers": map[string]any{
			"other": map[string]any{"command": "other"},
		},
	}
	data, _ := json.MarshalIndent(existing, "", "  ")
	fresh := filepath.Join(dir, "mcp-pre.json")
	if err := os.WriteFile(fresh, data, 0o644); err != nil {
		t.Fatal(err)
	}
	a, err = MergeJSON(&buf, fresh, addGortex, ApplyOpts{})
	if err != nil {
		t.Fatalf("merge: %v", err)
	}
	if a.Action != ActionMerge {
		t.Fatalf("expected merge, got %q", a.Action)
	}
	content, _ := os.ReadFile(fresh)
	var out map[string]any
	if err := json.Unmarshal(content, &out); err != nil {
		t.Fatal(err)
	}
	servers := out["mcpServers"].(map[string]any)
	if _, ok := servers["other"]; !ok {
		t.Fatalf("merge clobbered existing 'other' server: %v", servers)
	}
	if _, ok := servers["gortex"]; !ok {
		t.Fatalf("merge didn't add 'gortex': %v", servers)
	}
}

// TestStripJSONComments covers the JSONC sanitiser: comments and
// trailing commas are removed, but `//`, `/* */`, and commas inside
// string literals are preserved.
func TestStripJSONComments(t *testing.T) {
	in := `{
  // a line comment
  "url": "https://example.com/path", /* block */
  "note": "a, b, c // not a comment",
  "list": [1, 2, 3,],
  "obj": { "k": "v", },
}`
	got := stripJSONComments([]byte(in))
	var out map[string]any
	if err := json.Unmarshal(got, &out); err != nil {
		t.Fatalf("sanitised JSONC did not parse: %v\n---\n%s", err, got)
	}
	if out["url"] != "https://example.com/path" {
		t.Fatalf("`//` inside a string was stripped: %v", out["url"])
	}
	if out["note"] != "a, b, c // not a comment" {
		t.Fatalf("comment/comma inside a string was altered: %v", out["note"])
	}
	if list, ok := out["list"].([]any); !ok || len(list) != 3 {
		t.Fatalf("trailing comma handling broke the array: %v", out["list"])
	}
}

// TestMergeJSON_JSONCMergesInsteadOfClobbering guards the OpenCode
// path: merging into an existing `.jsonc` with comments must preserve
// the user's data keys (not back the file up as malformed and start
// fresh).
func TestMergeJSON_JSONCMergesInsteadOfClobbering(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "opencode.jsonc")
	if err := os.WriteFile(path, []byte(`{
  // user config
  "theme": "dark",
}`), 0o644); err != nil {
		t.Fatal(err)
	}
	add := func(root map[string]any, _ bool) (bool, error) {
		root["added"] = true
		return true, nil
	}
	a, err := MergeJSON(io.Discard, path, add, ApplyOpts{})
	if err != nil {
		t.Fatalf("merge: %v", err)
	}
	if a.Action != ActionMerge {
		t.Fatalf("expected merge, got %q", a.Action)
	}
	if _, err := os.Stat(path + ".bak"); err == nil {
		t.Fatalf("a valid commented .jsonc must not be backed up as malformed")
	}
	var out map[string]any
	data, _ := os.ReadFile(path)
	if err := json.Unmarshal(data, &out); err != nil {
		t.Fatalf("re-marshalled output not valid JSON: %v", err)
	}
	if out["theme"] != "dark" {
		t.Fatalf("merge dropped the user's data key: %v", out)
	}
	if out["added"] != true {
		t.Fatalf("merge didn't apply the mutation: %v", out)
	}
}

// TestMergeJSONC_BackupOnlyForComments: the original is kept when comments
// are lost, not when it only has trailing commas or a "//" in a string, and
// an older backup stays.
func TestMergeJSONC_BackupOnlyForComments(t *testing.T) {
	for name, tc := range map[string]struct {
		content string
		backups int
	}{
		"plain":           {`{"url": "https://example.com/* a */"}`, 0},
		"trailing commas": {`{"url": "https://example.com", "list": [1, 2,],}`, 0},
		"line comment":    {"{\"url\": \"https://example.com\"} // mine\n", 1},
		"block comment":   {`{/* mine */ "url": "https://example.com",}`, 1},
	} {
		t.Run(name, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "settings.json")
			for file, content := range map[string]string{path: tc.content, path + ".bak": "older"} {
				if err := os.WriteFile(file, []byte(content), 0o644); err != nil {
					t.Fatal(err)
				}
			}
			if _, err := MergeJSONC(io.Discard, path, func(root map[string]any, _ bool) (bool, error) {
				return UpsertMCPServer(root, "gortex", DefaultGortexMCPEntry(), ApplyOpts{}), nil
			}, ApplyOpts{}); err != nil {
				t.Fatal(err)
			}
			backups, _ := filepath.Glob(path + ".bak-*")
			if len(backups) != tc.backups {
				t.Errorf("got backups %v, want %d", backups, tc.backups)
			}
			for _, backup := range backups {
				if got, err := os.ReadFile(backup); err != nil || string(got) != tc.content {
					t.Errorf("backup = %s (err=%v), want the original", got, err)
				}
			}
			if got, err := os.ReadFile(path + ".bak"); err != nil || string(got) != "older" {
				t.Errorf("the older backup was changed: %s (err=%v)", got, err)
			}
		})
	}
}

// TestRegistryFilterValidatesNames ensures we hard-error on typos
// rather than silently dropping them — a key UX requirement from the
// init plan.
func TestRegistryFilterValidatesNames(t *testing.T) {
	r := NewRegistry()
	r.Register(stubAdapter{name: "alpha"})
	r.Register(stubAdapter{name: "beta"})

	if _, err := r.Filter("alpha,gamma", ""); err == nil {
		t.Fatal("expected error on unknown 'gamma', got nil")
	}
	got, err := r.Filter("alpha", "beta")
	if err != nil {
		t.Fatalf("filter: %v", err)
	}
	if len(got) != 1 || got[0].Name() != "alpha" {
		t.Fatalf("filter returned %v, want [alpha]", names(got))
	}
	// auto + skip should yield everything minus the skipped.
	got, err = r.Filter("auto", "alpha")
	if err != nil {
		t.Fatalf("auto+skip: %v", err)
	}
	if len(got) != 1 || got[0].Name() != "beta" {
		t.Fatalf("auto+skip returned %v, want [beta]", names(got))
	}
}

type stubAdapter struct{ name string }

func (s stubAdapter) Name() string                          { return s.name }
func (s stubAdapter) DocsURL() string                       { return "" }
func (s stubAdapter) Detect(Env) (bool, error)              { return true, nil }
func (s stubAdapter) Plan(Env) (*Plan, error)               { return &Plan{}, nil }
func (s stubAdapter) Apply(Env, ApplyOpts) (*Result, error) { return &Result{Name: s.name}, nil }

func names(as []Adapter) []string {
	out := make([]string, 0, len(as))
	for _, a := range as {
		out = append(out, a.Name())
	}
	return out
}

// TestAtomicWriteFileCreatesAndOverwrites guards the core write path every
// MCP file tool funnels through (write_file, edit_file, move, ...): a
// fresh write lands the content and a second write atomically replaces it,
// leaving no stray *.gortex.tmp-* file behind. This is also the
// happy path for platform.ReplaceFile — its retry loop must be
// transparent when the rename succeeds first try.
func TestAtomicWriteFileCreatesAndOverwrites(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "sub", "file.txt")

	if err := AtomicWriteFile(path, []byte("first"), 0o644); err != nil {
		t.Fatalf("create: %v", err)
	}
	if got, _ := os.ReadFile(path); string(got) != "first" {
		t.Fatalf("content: got %q want %q", got, "first")
	}

	// Overwrite must replace, not append or corrupt.
	if err := AtomicWriteFile(path, []byte("second"), 0o644); err != nil {
		t.Fatalf("overwrite: %v", err)
	}
	if got, _ := os.ReadFile(path); string(got) != "second" {
		t.Fatalf("overwrite content: got %q want %q", got, "second")
	}

	// Success must not leave the sibling temp file behind.
	if leftovers, _ := filepath.Glob(filepath.Join(filepath.Dir(path), "*.gortex.tmp-*")); len(leftovers) != 0 {
		t.Fatalf("leftover temp files: %v", leftovers)
	}
}

// TestAtomicWriteFileReturnsNonRetryableRenameErr checks that a rename failure
// which isn't a transient sharing violation (here: a missing source) is
// surfaced immediately rather than retried — the retry budget is reserved
// for the Windows lock race, not for masking genuine errors. On every
// platform ERROR_FILE_NOT_FOUND / ENOENT is non-retryable, so this holds
// cross-platform.
func TestAtomicWriteFileReturnsNonRetryableRenameErr(t *testing.T) {
	dir := t.TempDir()
	if err := platform.ReplaceFile(filepath.Join(dir, "does-not-exist"), filepath.Join(dir, "dest")); err == nil {
		t.Fatal("expected an error renaming a missing source, got nil")
	}
}

// TestAtomicWriteFileReapsStaleTempOrphans guards the cleanup of temp
// files a crashed write orphaned ("not cleared"): a *.gortex.tmp-*
// stranded when a process died between CreateTemp and the rename must be
// reaped by a later AtomicWriteFile — but a temp still in flight (fresh
// mtime) and any unrelated file must be left untouched.
func TestAtomicWriteFileReapsStaleTempOrphans(t *testing.T) {
	dir := t.TempDir()

	// A stale orphan from a write that crashed long ago.
	stale := filepath.Join(dir, "config.json"+tempInfix+"123456")
	if err := os.WriteFile(stale, []byte("half-written"), 0o644); err != nil {
		t.Fatal(err)
	}
	old := time.Now().Add(-2 * staleTempAge)
	if err := os.Chtimes(stale, old, old); err != nil {
		t.Fatal(err)
	}

	// A temp another write is still filling in — fresh mtime, must survive.
	fresh := filepath.Join(dir, "other.json"+tempInfix+"987654")
	if err := os.WriteFile(fresh, []byte("in flight"), 0o644); err != nil {
		t.Fatal(err)
	}

	// A real, unrelated file must never be swept.
	keep := filepath.Join(dir, "keep.txt")
	if err := os.WriteFile(keep, []byte("keep me"), 0o644); err != nil {
		t.Fatal(err)
	}

	// Any AtomicWriteFile into the directory sweeps it first.
	target := filepath.Join(dir, "config.json")
	if err := AtomicWriteFile(target, []byte("new content"), 0o644); err != nil {
		t.Fatalf("write: %v", err)
	}

	if _, err := os.Stat(stale); !os.IsNotExist(err) {
		t.Errorf("stale temp orphan must be reaped (stat err=%v)", err)
	}
	if _, err := os.Stat(fresh); err != nil {
		t.Errorf("in-flight temp (fresh mtime) must be preserved: %v", err)
	}
	if _, err := os.Stat(keep); err != nil {
		t.Errorf("unrelated file must be untouched: %v", err)
	}
	if got, _ := os.ReadFile(target); string(got) != "new content" {
		t.Errorf("target content: got %q want %q", got, "new content")
	}
}

func TestMergeJSON_PreservesRestrictivePermsAndPrivateBackups(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("POSIX file modes are not enforced on Windows")
	}
	dir := t.TempDir()
	add := func(root map[string]any, _ bool) (bool, error) {
		root["gortex"] = true
		return true, nil
	}

	// 1. MergePrivateJSON creates a brand-new file with 0o600.
	newPrivate := filepath.Join(dir, "new-mcp.json")
	if _, err := MergePrivateJSON(io.Discard, newPrivate, add, ApplyOpts{}); err != nil {
		t.Fatalf("MergePrivateJSON create: %v", err)
	}
	if info, err := os.Stat(newPrivate); err != nil {
		t.Fatalf("stat new private file: %v", err)
	} else if got := info.Mode().Perm(); got != 0o600 {
		t.Fatalf("new private file perm = %04o, want 0600", got)
	}

	// 2. Existing 0o600 file stays 0o600 through both MergeJSON and MergePrivateJSON.
	privPath := filepath.Join(dir, "priv-mcp.json")
	if err := os.WriteFile(privPath, []byte(`{"existing":1}`), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(privPath, 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := MergeJSON(io.Discard, privPath, add, ApplyOpts{}); err != nil {
		t.Fatalf("MergeJSON on 0600: %v", err)
	}
	if info, err := os.Stat(privPath); err != nil {
		t.Fatalf("stat privPath after MergeJSON: %v", err)
	} else if got := info.Mode().Perm(); got != 0o600 {
		t.Fatalf("MergeJSON widened 0600 file to %04o", got)
	}
	addSecond := func(root map[string]any, _ bool) (bool, error) {
		root["second"] = true
		return true, nil
	}
	if _, err := MergePrivateJSON(io.Discard, privPath, addSecond, ApplyOpts{}); err != nil {
		t.Fatalf("MergePrivateJSON on 0600: %v", err)
	}
	if info, err := os.Stat(privPath); err != nil {
		t.Fatalf("stat privPath after MergePrivateJSON: %v", err)
	} else if got := info.Mode().Perm(); got != 0o600 {
		t.Fatalf("MergePrivateJSON widened 0600 file to %04o", got)
	}

	// 3. Existing 0o640 file stays 0o640 through MergePrivateJSON.
	groupPath := filepath.Join(dir, "group-mcp.json")
	if err := os.WriteFile(groupPath, []byte(`{"existing":1}`), 0o640); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(groupPath, 0o640); err != nil {
		t.Fatal(err)
	}
	if _, err := MergePrivateJSON(io.Discard, groupPath, add, ApplyOpts{}); err != nil {
		t.Fatalf("MergePrivateJSON on 0640: %v", err)
	}
	if info, err := os.Stat(groupPath); err != nil {
		t.Fatalf("stat groupPath: %v", err)
	} else if got := info.Mode().Perm(); got != 0o640 {
		t.Fatalf("MergePrivateJSON altered 0640 file to %04o", got)
	}

	// 4. Malformed file backup is always private (0o600), even if original was 0o644,
	// while an older 0o644 backup is preserved under .bak.
	badPath := filepath.Join(dir, "bad-mcp.json")
	if err := os.WriteFile(badPath, []byte("{malformed"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(badPath, 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(badPath+".bak", []byte("stale"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(badPath+".bak", 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := MergePrivateJSON(io.Discard, badPath, add, ApplyOpts{}); err != nil {
		t.Fatalf("MergePrivateJSON malformed: %v", err)
	}
	if got, err := os.ReadFile(badPath + ".bak"); err != nil || string(got) != "stale" {
		t.Fatalf("older backup was replaced: %q (err=%v)", got, err)
	}
	if info, err := os.Stat(badPath + ".bak.1"); err != nil {
		t.Fatalf("stat malformed backup: %v", err)
	} else if got := info.Mode().Perm(); got != 0o600 {
		t.Fatalf("malformed backup perm = %04o, want 0600", got)
	}

	// 5. MergePrivateJSONC parses commented JSONC without clobbering siblings
	// and preserves 0o600 permissions.
	jsoncPath := filepath.Join(dir, "jsonc-mcp.json")
	if err := os.WriteFile(jsoncPath, []byte("{\n  // comment\n  \"sibling\": 1,\n}\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(jsoncPath, 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := MergePrivateJSONC(io.Discard, jsoncPath, add, ApplyOpts{}); err != nil {
		t.Fatalf("MergePrivateJSONC: %v", err)
	}
	if info, err := os.Stat(jsoncPath); err != nil {
		t.Fatalf("stat jsoncPath: %v", err)
	} else if got := info.Mode().Perm(); got != 0o600 {
		t.Fatalf("MergePrivateJSONC perm = %04o, want 0600", got)
	}
	if raw, err := os.ReadFile(jsoncPath); err != nil || !bytes.Contains(raw, []byte(`"sibling"`)) || !bytes.Contains(raw, []byte(`"gortex"`)) {
		t.Fatalf("MergePrivateJSONC lost sibling or gortex key: %s (err=%v)", raw, err)
	}
}

func TestMergeJSON_BackupDoesNotReplaceOlderBackup(t *testing.T) {
	path := filepath.Join(t.TempDir(), "mcp.json")
	add := func(root map[string]any, _ bool) (bool, error) {
		root["gortex"] = true
		return true, nil
	}
	for _, broken := range []string{"{first", "{second"} {
		if err := os.WriteFile(path, []byte(broken), 0o644); err != nil {
			t.Fatal(err)
		}
		if _, err := MergeJSON(io.Discard, path, add, ApplyOpts{}); err != nil {
			t.Fatalf("merge %q: %v", broken, err)
		}
	}
	for backup, want := range map[string]string{".bak": "{first", ".bak.1": "{second"} {
		got, err := os.ReadFile(path + backup)
		if err != nil || string(got) != want {
			t.Fatalf("%s = %q (err=%v), want %q", backup, got, err, want)
		}
	}
}
