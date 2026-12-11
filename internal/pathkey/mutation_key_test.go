package pathkey

import (
	"os"
	"path/filepath"
	"runtime"
	"testing"
)

func TestMutationKeyJoinsAliasSpellings(t *testing.T) {
	base := t.TempDir()
	realDir := filepath.Join(base, "real")
	if err := os.MkdirAll(realDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(realDir, "a.go"), []byte("package a\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	aliasDir := filepath.Join(base, "alias")
	if err := os.Symlink(realDir, aliasDir); err != nil {
		t.Skipf("symlinks unavailable: %v", err)
	}

	same := []struct {
		name string
		a, b string
	}{
		{name: "symlinked directory", a: filepath.Join(realDir, "a.go"), b: filepath.Join(aliasDir, "a.go")},
		{name: "file not created yet", a: filepath.Join(realDir, "new.go"), b: filepath.Join(aliasDir, "new.go")},
		{name: "dot segments", a: filepath.Join(realDir, "a.go"), b: realDir + string(filepath.Separator) + "." + string(filepath.Separator) + "a.go"},
	}
	if runtime.GOOS == "darwin" {
		same = append(same, struct {
			name string
			a, b string
		}{name: "tmp alias", a: "/tmp/gortex-mutation-key/a.go", b: "/private/tmp/gortex-mutation-key/a.go"})
	}
	for _, tc := range same {
		t.Run(tc.name, func(t *testing.T) {
			if ka, kb := MutationKey(tc.a), MutationKey(tc.b); ka != kb {
				t.Fatalf("MutationKey(%q) = %q, MutationKey(%q) = %q; want one key", tc.a, ka, tc.b, kb)
			}
		})
	}

	t.Run("case variant on a case-insensitive volume", func(t *testing.T) {
		prev := CaseInsensitivePaths
		CaseInsensitivePaths = true
		t.Cleanup(func() { CaseInsensitivePaths = prev })
		a := filepath.Join(realDir, "a.go")
		for _, b := range []string{filepath.Join(realDir, "A.go"), filepath.Join(base, "REAL", "a.go"), filepath.Join(aliasDir, "A.GO")} {
			if ka, kb := MutationKey(a), MutationKey(b); ka != kb {
				t.Fatalf("MutationKey(%q) = %q, MutationKey(%q) = %q; want one key", a, ka, b, kb)
			}
		}
	})

	t.Run("leaf symlink is its own file", func(t *testing.T) {
		link := filepath.Join(realDir, "link.go")
		if err := os.Symlink(filepath.Join(realDir, "a.go"), link); err != nil {
			t.Skipf("symlinks unavailable: %v", err)
		}
		if MutationKey(link) == MutationKey(filepath.Join(realDir, "a.go")) {
			t.Fatalf("MutationKey followed the leaf symlink %q", link)
		}
	})
}

func TestMutationKeyBatchRejectsRetargetedParent(t *testing.T) {
	base := t.TempDir()
	first := filepath.Join(base, "first")
	second := filepath.Join(base, "second")
	for _, dir := range []string{first, second} {
		if err := os.Mkdir(dir, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	alias := filepath.Join(base, "alias")
	if err := os.Symlink(first, alias); err != nil {
		t.Skipf("symlinks unavailable: %v", err)
	}
	var batch MutationKeyBatch
	for _, file := range []string{"a.go", "b.go", "c.go"} {
		if key, want := batch.Key(filepath.Join(alias, file)), MutationKey(filepath.Join(first, file)); key != want {
			t.Fatalf("key for %s through alias = %q, want %q", file, key, want)
		}
	}
	if !batch.Validate() {
		t.Fatal("an unchanged alias must validate")
	}
	if err := os.Remove(alias); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(second, alias); err != nil {
		t.Fatal(err)
	}
	if batch.Validate() {
		t.Fatal("keys selected under the old parent must not validate after it moves")
	}
	var fresh MutationKeyBatch
	for _, file := range []string{"a.go", "b.go", "c.go"} {
		if key, want := fresh.Key(filepath.Join(alias, file)), MutationKey(filepath.Join(second, file)); key != want {
			t.Fatalf("key for %s through retargeted alias = %q, want %q", file, key, want)
		}
	}
	if !fresh.Validate() {
		t.Fatal("a new batch must accept the new stable parent")
	}
}

func TestMutationKeyAndRootPreservesCanonicalIdentity(t *testing.T) {
	root := NormalizeVolume(t.TempDir())
	realRoot, err := filepath.EvalSymlinks(root)
	if err != nil {
		t.Fatal(err)
	}
	nested := filepath.Join(root, "nested")
	if err := os.Mkdir(nested, 0o755); err != nil {
		t.Fatal(err)
	}
	missing := filepath.Join(root, "offline")
	for _, tc := range []struct{ name, path, root, wantRoot string }{
		{"absolute path normalization", filepath.Join(root, "future.go. "), root, filepath.Clean(realRoot)},
		{"different parent", filepath.Join(nested, "future.go"), root, ""},
		{"missing parent", filepath.Join(missing, "future.go"), missing, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			key, gotRoot := MutationKeyAndRoot(tc.path, tc.root)
			if want := MutationKey(tc.path); key != want {
				t.Errorf("source key = %q, mutation key = %q", key, want)
			}
			if gotRoot != tc.wantRoot {
				t.Errorf("shared root = %q, want %q", gotRoot, tc.wantRoot)
			}
		})
	}
}
