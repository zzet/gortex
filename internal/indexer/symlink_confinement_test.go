package indexer

import (
	"os"
	"path/filepath"
	"testing"

	"go.uber.org/zap"

	"github.com/zzet/gortex/internal/config"
	"github.com/zzet/gortex/internal/excludes"
	"github.com/zzet/gortex/internal/graph"
	"github.com/zzet/gortex/internal/parser"
	"github.com/zzet/gortex/internal/parser/languages"
)

// symlinkFixture builds a repo holding one ordinary file, one link that
// escapes the repo, and one link that stays inside it.
type symlinkFixture struct {
	repo     string
	ordinary string
	escaping string
	internal string
}

func newSymlinkFixture(t *testing.T) symlinkFixture {
	t.Helper()
	outside := t.TempDir()
	secret := filepath.Join(outside, "secret.txt")
	if err := os.WriteFile(secret, []byte("SECRET\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	repo := t.TempDir()
	ordinary := filepath.Join(repo, "main.go")
	if err := os.WriteFile(ordinary, []byte("package app\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(repo, "pkg"), 0o755); err != nil {
		t.Fatal(err)
	}
	escaping := filepath.Join(repo, "pwn.go")
	if err := os.Symlink(secret, escaping); err != nil {
		t.Fatal(err)
	}
	internal := filepath.Join(repo, "pkg", "linked.go")
	if err := os.Symlink(ordinary, internal); err != nil {
		t.Fatal(err)
	}
	return symlinkFixture{repo: repo, ordinary: ordinary, escaping: escaping, internal: internal}
}

func newSymlinkTestIndexer(t *testing.T, root string) *Indexer {
	t.Helper()
	reg := parser.NewRegistry()
	reg.Register(languages.NewGoExtractor())
	idx := New(graph.New(), reg, config.Default().Index, zap.NewNop())
	idx.storeRootPath(root)
	return idx
}

// TestShouldExcludeRefusesSymlinkOutOfRepo covers the cold-index admission
// gate. shouldExclude is the single predicate every walk and every explicit
// -path incremental site consults, so a link that escapes the repo must be
// refused there and nowhere else needs to know about symlinks.
func TestShouldExcludeRefusesSymlinkOutOfRepo(t *testing.T) {
	fx := newSymlinkFixture(t)
	idx := newSymlinkTestIndexer(t, fx.repo)

	if idx.shouldExclude(fx.escaping, fx.repo, false) != true {
		t.Fatal("a symlink whose target escapes the repo must be excluded")
	}
	if idx.shouldExclude(fx.ordinary, fx.repo, false) != false {
		t.Fatal("an ordinary in-repo file must stay indexed")
	}
	if idx.shouldExclude(fx.internal, fx.repo, false) != false {
		t.Fatal("a symlink that stays inside the repo must stay indexed")
	}
}

// TestShouldExcludeRefusesEscapingAgentConfigSymlink pins the ordering of
// the check. The agent-config branch deliberately re-includes MCP config
// files that the builtin excludes drop, so a symlink test placed after it
// would let `.claude/mcp.json -> ~/.aws/credentials` back in.
func TestShouldExcludeRefusesEscapingAgentConfigSymlink(t *testing.T) {
	outside := t.TempDir()
	secret := filepath.Join(outside, "credentials")
	if err := os.WriteFile(secret, []byte("SECRET\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	repo := t.TempDir()
	if err := os.MkdirAll(filepath.Join(repo, ".claude"), 0o755); err != nil {
		t.Fatal(err)
	}
	link := filepath.Join(repo, ".claude", "mcp.json")
	if err := os.Symlink(secret, link); err != nil {
		t.Fatal(err)
	}

	idx := newSymlinkTestIndexer(t, repo)
	if !idx.shouldExclude(link, repo, false) {
		t.Fatal("an escaping symlink must be refused even on the re-included agent-config path")
	}
}

// TestWatcherIsExcludedRefusesSymlinkOutOfRepo covers the live-edit path.
// The watcher does not consult shouldExclude, so a fix applied only to the
// cold walk would hold at startup and regress the moment the link were
// created or touched under a running daemon.
func TestWatcherIsExcludedRefusesSymlinkOutOfRepo(t *testing.T) {
	fx := newSymlinkFixture(t)
	idx := newSymlinkTestIndexer(t, fx.repo)

	// Built directly rather than via NewWatcher: this asserts on the
	// admission predicate, and standing up real filesystem watching would
	// add goroutines and shutdown sequencing the assertion does not need.
	w := &Watcher{indexer: idx, excludes: excludes.New(excludes.Builtin)}

	if !w.isExcluded(fx.escaping) {
		t.Fatal("the watcher must refuse a symlink whose target escapes the repo")
	}
	if w.isExcluded(fx.ordinary) {
		t.Fatal("the watcher must keep watching ordinary in-repo files")
	}
	if w.isExcluded(fx.internal) {
		t.Fatal("the watcher must keep watching symlinks that stay inside the repo")
	}
}

// TestIndexSkipsSymlinkOutOfRepo is the end-to-end cold-index assertion:
// after a real index pass the escaping link is absent from the corpus that
// every content-serving tool reads, while legitimate files remain.
func TestIndexSkipsSymlinkOutOfRepo(t *testing.T) {
	fx := newSymlinkFixture(t)
	reg := parser.NewRegistry()
	reg.Register(languages.NewGoExtractor())
	idx := New(graph.New(), reg, config.Default().Index, zap.NewNop())
	if _, err := idx.Index(fx.repo); err != nil {
		t.Fatalf("Index: %v", err)
	}

	idx.mtimeMu.RLock()
	defer idx.mtimeMu.RUnlock()
	for rel := range idx.fileMtimes {
		if filepath.ToSlash(rel) == "pwn.go" {
			t.Fatal("the indexed corpus contains a symlink out of the repo")
		}
	}
	if _, ok := idx.fileMtimes["main.go"]; !ok {
		t.Fatalf("the ordinary file dropped out of the corpus: %v", idx.fileMtimes)
	}
}

func graphHasName(idx *Indexer, name string) bool {
	for _, n := range idx.graph.AllNodes() {
		if n.Name == name {
			return true
		}
	}
	return false
}

// dirSwapFixture indexes a repository with sub/a.go (Inside), then replaces
// sub with a link to a directory outside the repository holding a same-named
// file (OutsideSecretFn). alias is an in-repo directory link to shared/,
// which must keep working through explicit paths.
func dirSwapFixture(t *testing.T) (*Indexer, string) {
	t.Helper()
	outside := t.TempDir()
	if err := os.WriteFile(filepath.Join(outside, "a.go"), []byte("package sub\n\nfunc OutsideSecretFn() {}\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	repo := t.TempDir()
	for rel, src := range map[string]string{
		"main.go":     "package app\n\nfunc Main() {}\n",
		"sub/a.go":    "package sub\n\nfunc Inside() {}\n",
		"shared/b.go": "package shared\n\nfunc SharedFn() {}\n",
	} {
		abs := filepath.Join(repo, filepath.FromSlash(rel))
		if err := os.MkdirAll(filepath.Dir(abs), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(abs, []byte(src), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	reg := parser.NewRegistry()
	reg.Register(languages.NewGoExtractor())
	idx := New(graph.New(), reg, config.Default().Index, zap.NewNop())
	if _, err := idx.Index(repo); err != nil {
		t.Fatal(err)
	}
	if !graphHasName(idx, "Inside") {
		t.Fatal("fixture must index Inside")
	}
	if err := os.RemoveAll(filepath.Join(repo, "sub")); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(outside, filepath.Join(repo, "sub")); err != nil {
		t.Skipf("symlinks unavailable on this host: %v", err)
	}
	if err := os.Symlink(filepath.Join(repo, "shared"), filepath.Join(repo, "alias")); err != nil {
		t.Fatal(err)
	}
	return idx, repo
}

// TestDirectorySwappedForOutsideLinkNeverEntersGraph covers the point
// admission sites that take a path from stored state rather than from the
// cold walk: once an indexed directory has been replaced by a link out of the
// repository, no reindex may admit the outside file's symbols, and the stale
// rows of the file that used to be there are purged.
func TestDirectorySwappedForOutsideLinkNeverEntersGraph(t *testing.T) {
	cases := []struct {
		name string
		run  func(t *testing.T, idx *Indexer, repo string)
	}{
		{"IndexFile", func(t *testing.T, idx *Indexer, repo string) {
			if err := idx.IndexFile(filepath.Join(repo, "sub", "a.go")); err == nil {
				t.Fatal("IndexFile must refuse a file reached through an outward directory link")
			}
		}},
		{"IncrementalReindexPaths_file", func(t *testing.T, idx *Indexer, repo string) {
			if _, err := idx.IncrementalReindexPaths(repo, []string{filepath.Join(repo, "sub", "a.go")}); err != nil {
				t.Fatal(err)
			}
			if graphHasName(idx, "Inside") {
				t.Fatal("the stale rows of the swapped file must be purged")
			}
		}},
		{"IncrementalReindexPaths_dir", func(t *testing.T, idx *Indexer, repo string) {
			if _, err := idx.IncrementalReindexPaths(repo, []string{filepath.Join(repo, "sub")}); err != nil {
				t.Fatal(err)
			}
			if graphHasName(idx, "Inside") {
				t.Fatal("the stale rows under the swapped directory must be purged")
			}
		}},
		{"Index", func(t *testing.T, idx *Indexer, repo string) {
			if _, err := idx.Index(repo); err != nil {
				t.Fatal(err)
			}
		}},
		{"StructuralSymbols", func(t *testing.T, idx *Indexer, repo string) {
			if syms, ok := idx.StructuralSymbols(filepath.Join(repo, "sub", "a.go")); ok {
				t.Fatalf("StructuralSymbols read through an outward directory link: %v", syms)
			}
		}},
		{"watcher", func(t *testing.T, idx *Indexer, repo string) {
			w := &Watcher{indexer: idx, excludes: excludes.New(excludes.Builtin)}
			path := filepath.Join(repo, "sub", "a.go")
			if !w.isExcluded(path) {
				t.Fatal("the watcher must not admit a file reached through an outward directory link")
			}
			if got := w.reconcileKindWithDisk(path, ChangeModified); got != ChangeDeleted {
				t.Fatalf("a file reached through an outward directory link reconciles as %q, want %q", got, ChangeDeleted)
			}
			if w.isExcluded(filepath.Join(repo, "alias", "b.go")) {
				t.Fatal("the watcher must keep admitting a file under an in-repo directory link")
			}
		}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			idx, repo := dirSwapFixture(t)
			tc.run(t, idx, repo)
			if graphHasName(idx, "OutsideSecretFn") {
				t.Fatalf("%s admitted a symbol from outside the repository", tc.name)
			}
		})
	}

	// An in-repo directory link keeps working through an explicit path.
	idx, repo := dirSwapFixture(t)
	if _, err := idx.IncrementalReindexPaths(repo, []string{filepath.Join(repo, "alias", "b.go")}); err != nil {
		t.Fatal(err)
	}
	if len(idx.graph.GetFileNodes("alias/b.go")) == 0 {
		t.Fatal("a file under an in-repo directory link must stay indexable")
	}
}
