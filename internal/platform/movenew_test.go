package platform

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sync"
	"sync/atomic"
	"testing"
)

func TestMoveToNewFile(t *testing.T) {
	dir := t.TempDir()
	source, target := filepath.Join(dir, "source"), filepath.Join(dir, "target")
	write := func(path, content string) {
		t.Helper()
		if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	write(source, "mine")
	if err := MoveToNewFile(source, target); err != nil {
		t.Fatal(err)
	}
	if got, err := os.ReadFile(target); err != nil || string(got) != "mine" {
		t.Fatalf("target = %q, %v", got, err)
	}
	if _, err := os.Lstat(source); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("source still there: %v", err)
	}

	write(source, "second")
	if err := MoveToNewFile(source, target); !errors.Is(err, os.ErrExist) {
		t.Fatalf("move onto a file = %v, want os.ErrExist", err)
	}
	if err := os.Mkdir(filepath.Join(dir, "folder"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := MoveToNewFile(source, filepath.Join(dir, "folder")); !errors.Is(err, os.ErrExist) {
		t.Fatalf("move onto a directory = %v, want os.ErrExist", err)
	}
	if err := os.Symlink("nowhere", filepath.Join(dir, "dangling")); err == nil {
		if err := MoveToNewFile(source, filepath.Join(dir, "dangling")); !errors.Is(err, os.ErrExist) {
			t.Fatalf("move onto a dangling symlink = %v, want os.ErrExist", err)
		}
	}
	for path, want := range map[string]string{source: "second", target: "mine"} {
		if got, err := os.ReadFile(path); err != nil || string(got) != want {
			t.Fatalf("%s = %q, %v", path, got, err)
		}
	}
}

func TestMoveToNewFileHasOneWinner(t *testing.T) {
	dir := t.TempDir()
	target := filepath.Join(dir, "target")
	var wins atomic.Int64
	var winner atomic.Value
	var wg sync.WaitGroup
	for i := range 16 {
		source, content := filepath.Join(dir, fmt.Sprintf("source-%d", i)), fmt.Sprintf("writer %d", i)
		if err := os.WriteFile(source, []byte(content), 0o600); err != nil {
			t.Fatal(err)
		}
		wg.Go(func() {
			switch err := MoveToNewFile(source, target); {
			case err == nil:
				wins.Add(1)
				winner.Store(content)
			case !errors.Is(err, os.ErrExist):
				t.Errorf("loser failed with %v, want os.ErrExist", err)
			}
		})
	}
	wg.Wait()
	if wins.Load() != 1 {
		t.Fatalf("%d writers won", wins.Load())
	}
	if got, err := os.ReadFile(target); err != nil || string(got) != winner.Load() {
		t.Fatalf("target = %q, %v; the winner wrote %q", got, err, winner.Load())
	}
}
