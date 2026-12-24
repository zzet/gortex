//go:build linux

package fswatcher

import (
	"os"
	"path/filepath"
	"testing"

	"golang.org/x/sys/unix"
)

type skipDirFilter struct {
	skip string
}

func (f *skipDirFilter) ShouldSkipDir(path string) bool {
	return filepath.Clean(path) == filepath.Clean(f.skip)
}

func (f *skipDirFilter) ShouldInclude(string) bool { return true }

func TestInotifyAddWatchSkipsExcludedSubdirs(t *testing.T) {
	root := t.TempDir()
	keepDir := filepath.Join(root, "src")
	skipDir := filepath.Join(root, "corpus_mirror")
	skipChild := filepath.Join(skipDir, "nested")
	for _, d := range []string{keepDir, skipChild} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatalf("mkdir %s: %v", d, err)
		}
	}

	p, err := newInotify()
	if err != nil {
		t.Fatalf("newInotify: %v", err)
	}
	defer func() { _ = unix.Close(p.fd) }()

	w := &watcher{
		filter: &skipDirFilter{skip: skipDir},
	}
	wp := &WatchPath{Path: root, Depth: WatchNested}
	if err := p.addWatch(w, wp); err != nil {
		t.Fatalf("addWatch: %v", err)
	}

	p.mu.RLock()
	defer p.mu.RUnlock()
	if node := p.trie.findNode(keepDir); node == nil || node.wd == -1 {
		t.Errorf("expected keepDir %s to be watched", keepDir)
	}
	if node := p.trie.findNode(skipDir); node != nil && node.wd != -1 {
		t.Errorf("expected excluded dir %s NOT to be watched", skipDir)
	}
	if node := p.trie.findNode(skipChild); node != nil && node.wd != -1 {
		t.Errorf("expected child %s under excluded dir NOT to be watched", skipChild)
	}
}
