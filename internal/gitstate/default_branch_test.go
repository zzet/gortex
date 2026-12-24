package gitstate

import (
	"os"
	"path/filepath"
	"testing"
)

func writeGitFile(t *testing.T, path, body string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(body), 0o644); err != nil {
		t.Fatal(err)
	}
}

// The default branch comes from the bare repository's HEAD, else from
// origin/HEAD; a non-bare common directory's own HEAD is only what the main
// checkout has checked out, and an unknown default stays empty.
func TestDefaultBranchRef(t *testing.T) {
	for _, tc := range []struct {
		name  string
		files map[string]string
		want  string
	}{
		{
			name: "bare HEAD",
			files: map[string]string{
				"config": "[core]\n\tbare = true\n",
				"HEAD":   "ref: refs/heads/trunk\n",
			},
			want: "refs/heads/trunk",
		},
		{
			name: "bare HEAD wins over origin HEAD",
			files: map[string]string{
				"config":                   "[core]\n\tbare = true\n",
				"HEAD":                     "ref: refs/heads/trunk\n",
				"refs/remotes/origin/HEAD": "ref: refs/remotes/origin/main\n",
			},
			want: "refs/heads/trunk",
		},
		{
			name: "detached bare HEAD falls back to origin HEAD",
			files: map[string]string{
				"config":                   "[core]\n\tbare = true\n",
				"HEAD":                     "0123456789abcdef0123456789abcdef01234567\n",
				"refs/remotes/origin/HEAD": "ref: refs/remotes/origin/main\n",
			},
			want: "refs/heads/main",
		},
		{
			name: "origin HEAD in a normal repository",
			files: map[string]string{
				"config":                   "[core]\n\tbare = false\n",
				"HEAD":                     "ref: refs/heads/feature-x\n",
				"refs/remotes/origin/HEAD": "ref: refs/remotes/origin/main\n",
			},
			want: "refs/heads/main",
		},
		{
			name: "normal repository HEAD is not the default",
			files: map[string]string{
				"config": "[core]\n\tbare = false\n",
				"HEAD":   "ref: refs/heads/feature-x\n",
			},
			want: "",
		},
		{
			name: "origin HEAD that is not a symbolic ref",
			files: map[string]string{
				"config":                   "[core]\n\tbare = false\n",
				"refs/remotes/origin/HEAD": "0123456789abcdef0123456789abcdef01234567\n",
			},
			want: "",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			for rel, body := range tc.files {
				writeGitFile(t, filepath.Join(dir, filepath.FromSlash(rel)), body)
			}
			if got := DefaultBranchRef(dir); got != tc.want {
				t.Fatalf("DefaultBranchRef = %q, want %q", got, tc.want)
			}
		})
	}
	if got := DefaultBranchRef(""); got != "" {
		t.Fatalf("DefaultBranchRef(\"\") = %q, want empty", got)
	}
}

// CheckoutHEADRef follows a linked worktree's gitdir file to its own HEAD and
// reports the shared common directory; a main checkout reads its .git dir.
func TestCheckoutHEADRef(t *testing.T) {
	tmp := t.TempDir()
	common := filepath.Join(tmp, "main", ".git")
	writeGitFile(t, filepath.Join(common, "HEAD"), "ref: refs/heads/main\n")
	admin := filepath.Join(common, "worktrees", "feature")
	writeGitFile(t, filepath.Join(admin, "HEAD"), "ref: refs/heads/feature\n")
	writeGitFile(t, filepath.Join(admin, "commondir"), "../..\n")
	linked := filepath.Join(tmp, "feature")
	writeGitFile(t, filepath.Join(linked, ".git"), "gitdir: "+admin+"\n")

	head, gotCommon := CheckoutHEADRef(filepath.Join(tmp, "main"))
	if head != "refs/heads/main" || filepath.Clean(gotCommon) != filepath.Clean(common) {
		t.Fatalf("main checkout = (%q, %q), want (refs/heads/main, %q)", head, gotCommon, common)
	}
	head, gotCommon = CheckoutHEADRef(linked)
	if head != "refs/heads/feature" || filepath.Clean(gotCommon) != filepath.Clean(common) {
		t.Fatalf("linked checkout = (%q, %q), want (refs/heads/feature, %q)", head, gotCommon, common)
	}
	if head, gotCommon = CheckoutHEADRef(filepath.Join(tmp, "absent")); head != "" || gotCommon != "" {
		t.Fatalf("missing checkout = (%q, %q), want empty", head, gotCommon)
	}
}
