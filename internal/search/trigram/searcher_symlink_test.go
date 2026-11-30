package trigram

import (
	"context"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
)

// TestSearcherRefusesSymlinkOutOfRoot is the read-time half of the symlink
// confinement. The indexer walk already keeps an escaping link out of the
// corpus, so this test deliberately hands Build a relative path that IS one
// — modelling a corpus assembled by some other route (a persisted file list
// from an older index, a caller building its own paths). Neither the index
// build nor either scan loop may read through it.
func TestSearcherRefusesSymlinkOutOfRoot(t *testing.T) {
	outside := t.TempDir()
	secret := filepath.Join(outside, "secret.txt")
	const marker = "TRIGRAM-OUT-OF-ROOT-CANARY"
	if err := os.WriteFile(secret, []byte(marker+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	root := t.TempDir()
	if err := os.WriteFile(filepath.Join(root, "main.go"),
		[]byte("package app\n\nfunc Hello() {}\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(secret, filepath.Join(root, "pwn.go")); err != nil {
		t.Fatal(err)
	}

	s := Build(root, []string{"main.go", "pwn.go"})

	if got := s.Grep(marker, 0); len(got) != 0 {
		t.Fatalf("Grep read through a symlink out of the root: %+v", got)
	}
	if got := s.GrepRegexp(regexp.MustCompile("OUT-OF-ROOT"), nil, "", 0); len(got) != 0 {
		t.Fatalf("GrepRegexp read through a symlink out of the root: %+v", got)
	}
	// GrepRegexp with no usable literal falls back to scanning every doc,
	// which is the path that bypasses the trigram candidate filter entirely.
	if got := s.GrepRegexp(regexp.MustCompile("."), nil, "", 0); len(got) == 0 {
		t.Fatal("expected the in-root file to still match")
	} else {
		for _, m := range got {
			if m.Path == "pwn.go" {
				t.Fatalf("full scan read through a symlink out of the root: %+v", m)
			}
		}
	}

	// The legitimate file is unaffected.
	if got := s.Grep("func Hello", 0); len(got) != 1 || got[0].Path != "main.go" {
		t.Fatalf("in-root search regressed: %+v", got)
	}
}

// TestSearcherFollowsInRepoSymlink pins that confinement is about leaving
// the root, not about symlinks as such.
func TestSearcherFollowsInRepoSymlink(t *testing.T) {
	root := t.TempDir()
	const marker = "TRIGRAM_IN_ROOT_MARKER"
	if err := os.WriteFile(filepath.Join(root, "shared.go"),
		[]byte("package app\n// "+marker+"\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(root, "pkg"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(filepath.Join(root, "shared.go"),
		filepath.Join(root, "pkg", "linked.go")); err != nil {
		t.Fatal(err)
	}

	s := Build(root, []string{"shared.go", "pkg/linked.go"})
	got := s.Grep(marker, 0)
	if len(got) != 2 {
		t.Fatalf("an in-root symlink must stay searchable; got %+v", got)
	}
}

// TestSearcherRefusesDirectorySwappedOutOfRootAfterBuild covers a corpus that
// outlives its walk: the index was built from a regular directory, which was
// later replaced by a link to a directory outside the root holding a
// same-named file. Neither the warm scans nor the cold bounded scans may read
// through it.
func TestSearcherRefusesDirectorySwappedOutOfRootAfterBuild(t *testing.T) {
	const marker = "TRIGRAM_SWAPPED_DIR_CANARY"
	outside := t.TempDir()
	if err := os.WriteFile(filepath.Join(outside, "x.go"), []byte("needle "+marker+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	root := t.TempDir()
	pkg := filepath.Join(root, "pkg")
	if err := os.MkdirAll(pkg, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(pkg, "x.go"), []byte("needle inside\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	s := Build(root, []string{"pkg/x.go"})
	if err := os.RemoveAll(pkg); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(outside, pkg); err != nil {
		t.Skipf("symlinks unavailable on this host: %v", err)
	}

	ctx := context.Background()
	paths := []string{"pkg/x.go"}
	for name, got := range map[string][]Match{
		"Grep":                    s.Grep("needle", 0),
		"GrepRegexp":              s.GrepRegexp(regexp.MustCompile("needle"), nil, "", 0),
		"GrepRegexp_full_scan":    s.GrepRegexp(regexp.MustCompile("."), nil, "", 0),
		"GrepPathsBounded":        boundedMatches(GrepPathsBounded(ctx, root, paths, "needle", 0, 0)),
		"GrepLiteralPathsBounded": boundedMatches(GrepLiteralPathsBounded(ctx, root, paths, "needle", 0, 0, nil)),
		"GrepRegexpPathsBounded":  boundedMatches(GrepRegexpPathsBounded(ctx, root, paths, regexp.MustCompile("needle"), "", 0, 0)),
	} {
		for _, m := range got {
			if strings.Contains(m.Text, marker) {
				t.Fatalf("%s read through a directory swapped out of the root: %+v", name, m)
			}
		}
	}
	// A refused file is skipped, not an unreadable one: the bounded scans
	// must not report every search incomplete because of one swapped link.
	if _, stats := GrepPathsBounded(ctx, root, paths, "needle", 0, 0); stats.Incomplete {
		t.Fatalf("GrepPathsBounded reported a refused file as an incomplete search: %+v", stats)
	}
	if _, stats := GrepLiteralPathsBounded(ctx, root, paths, "needle", 0, 0, nil); stats.Incomplete {
		t.Fatalf("GrepLiteralPathsBounded reported a refused file as an incomplete search: %+v", stats)
	}
	s.Update("pkg/x.go")
	if got := s.Grep("needle", 0); len(got) != 0 {
		t.Fatalf("Update re-indexed a file reached through an outward directory link: %+v", got)
	}
}

func boundedMatches(m []Match, _ BoundedSearchStats) []Match { return m }
