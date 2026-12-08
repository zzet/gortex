package config

import (
	"fmt"
	"path/filepath"
	"sync"
	"testing"
)

func TestGlobalConfigConcurrentAddRepoPreservesUniqueEntries(t *testing.T) {
	gc := &GlobalConfig{}
	root := t.TempDir()
	const repoCount = 32

	var workers sync.WaitGroup
	errors := make(chan error, repoCount)
	for i := 0; i < repoCount; i++ {
		i := i
		workers.Add(1)
		go func() {
			defer workers.Done()
			errors <- gc.AddRepo(RepoEntry{Path: filepath.Join(root, fmt.Sprintf("repo-%02d", i))})
		}()
	}
	workers.Wait()
	close(errors)
	for err := range errors {
		if err != nil {
			t.Fatal(err)
		}
	}
	if got := len(gc.Repos); got != repoCount {
		t.Fatalf("repositories = %d, want %d", got, repoCount)
	}

	seen := make(map[string]struct{}, repoCount)
	for _, repo := range gc.Repos {
		if _, duplicate := seen[repo.Path]; duplicate {
			t.Fatalf("duplicate repository path %q", repo.Path)
		}
		seen[repo.Path] = struct{}{}
	}
}

// SetConfigPath must not race a Save running on another goroutine.
func TestSetConfigPathDoesNotRaceSave(t *testing.T) {
	dir := t.TempDir()
	gc := &GlobalConfig{}
	gc.SetConfigPath(filepath.Join(dir, "a.yaml"))
	var wg sync.WaitGroup
	wg.Add(3)
	go func() {
		defer wg.Done()
		for range 20 {
			_ = gc.ConfigPath()
		}
	}()
	go func() {
		defer wg.Done()
		for i := range 20 {
			gc.SetConfigPath(filepath.Join(dir, fmt.Sprintf("b%d.yaml", i%2)))
		}
	}()
	go func() {
		defer wg.Done()
		for range 20 {
			if err := gc.Save(); err != nil {
				t.Errorf("save: %v", err)
				return
			}
		}
	}()
	wg.Wait()
}
