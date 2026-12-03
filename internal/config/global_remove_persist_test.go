package config

import (
	"errors"
	"os"
	"path/filepath"
	"testing"
	"time"
)

func TestRemoveRepoAndSaveIfPresentRetainsIntentUntilAtomicWriteSucceeds(t *testing.T) {
	repoRoot := t.TempDir()
	otherRoot := t.TempDir()
	configPath := filepath.Join(t.TempDir(), "config.yaml")
	cfg := &GlobalConfig{
		Repos: []RepoEntry{
			{Path: repoRoot, Name: "retryable"},
			{Path: otherRoot, Name: "retained"},
		},
		Projects: map[string]ProjectConfig{
			"mixed": {Repos: []RepoEntry{
				{Path: repoRoot, Name: "project-retryable"},
				{Path: otherRoot, Name: "project-retained"},
			}},
			"target-only": {Repos: []RepoEntry{{Path: repoRoot, Name: "project-only"}}},
		},
	}
	cfg.SetConfigPath(configPath)
	if err := cfg.Save(); err != nil {
		t.Fatalf("save initial config: %v", err)
	}
	before, err := os.ReadFile(configPath)
	if err != nil {
		t.Fatalf("read initial config: %v", err)
	}

	writeErr := errors.New("injected atomic config write failure")
	originalWriter := globalConfigWriteFile
	globalConfigWriteFile = func(string, []byte, os.FileMode) error { return writeErr }
	removed, err := cfg.RemoveRepoAndSaveIfPresent(repoRoot)
	globalConfigWriteFile = originalWriter
	if !errors.Is(err, writeErr) {
		t.Fatalf("remove error = %v, want injected failure", err)
	}
	if removed {
		t.Fatal("failed durable removal reported success")
	}
	if len(cfg.Repos) != 2 || cfg.Repos[0].Path != repoRoot || cfg.Repos[1].Path != otherRoot {
		t.Fatalf("top-level intent changed after failed write: %+v", cfg.Repos)
	}
	if got := cfg.Projects["mixed"].Repos; len(got) != 2 || got[0].Path != repoRoot || got[1].Path != otherRoot {
		t.Fatalf("mixed project intent changed after failed write: %+v", got)
	}
	if got := cfg.Projects["target-only"].Repos; len(got) != 1 || got[0].Path != repoRoot {
		t.Fatalf("target-only project intent changed after failed write: %+v", got)
	}
	afterFailure, err := os.ReadFile(configPath)
	if err != nil {
		t.Fatalf("read config after failure: %v", err)
	}
	if string(afterFailure) != string(before) {
		t.Fatalf("on-disk config changed after failed write\nbefore: %s\nafter: %s", before, afterFailure)
	}

	removed, err = cfg.RemoveRepoAndSaveIfPresent(repoRoot)
	if err != nil {
		t.Fatalf("retry durable removal: %v", err)
	}
	if !removed {
		t.Fatal("retry did not remove configured repository")
	}
	if len(cfg.Repos) != 1 || cfg.Repos[0].Path != otherRoot {
		t.Fatalf("in-memory top-level removal changed unrelated intent: %+v", cfg.Repos)
	}
	if got := cfg.Projects["mixed"].Repos; len(got) != 1 || got[0].Path != otherRoot {
		t.Fatalf("in-memory project removal changed unrelated intent: %+v", got)
	}
	if got := cfg.Projects["target-only"].Repos; len(got) != 0 {
		t.Fatalf("in-memory project target remains after successful retry: %+v", got)
	}
	reloaded, err := LoadGlobal(configPath)
	if err != nil {
		t.Fatalf("reload config: %v", err)
	}
	if len(reloaded.Repos) != 1 || reloaded.Repos[0].Path != otherRoot {
		t.Fatalf("on-disk top-level removal changed unrelated intent: %+v", reloaded.Repos)
	}
	if got := reloaded.Projects["mixed"].Repos; len(got) != 1 || got[0].Path != otherRoot {
		t.Fatalf("on-disk project removal changed unrelated intent: %+v", got)
	}
	if got := reloaded.Projects["target-only"].Repos; len(got) != 0 {
		t.Fatalf("on-disk project target remains after successful retry: %+v", got)
	}
}

// TestRepoReadersDoNotWaitOnDurableWrite parks a durable removal inside its
// config write, with globalConfigMu held, and requires the hot-path readers to
// answer from the published view: the pre-removal list until the write lands,
// the new one after.
func TestRepoReadersDoNotWaitOnDurableWrite(t *testing.T) {
	keep, drop := t.TempDir(), t.TempDir()
	cfg := &GlobalConfig{
		Repos:         []RepoEntry{{Path: keep, Name: "keep"}, {Path: drop, Name: "drop"}},
		Projects:      map[string]ProjectConfig{"p": {Repos: []RepoEntry{{Path: drop, Name: "p-drop"}}}},
		ActiveProject: "p",
	}
	cfg.SetConfigPath(filepath.Join(t.TempDir(), "config.yaml"))
	if err := cfg.Save(); err != nil {
		t.Fatalf("save initial config: %v", err)
	}

	entered, release := make(chan struct{}), make(chan struct{})
	originalWriter := globalConfigWriteFile
	globalConfigWriteFile = func(path string, data []byte, perm os.FileMode) error {
		close(entered)
		<-release
		return originalWriter(path, data, perm)
	}
	t.Cleanup(func() { globalConfigWriteFile = originalWriter })
	released := false
	releaseWrite := func() {
		if !released {
			released = true
			close(release)
		}
	}
	t.Cleanup(releaseWrite)

	removeDone := make(chan error, 1)
	go func() {
		_, err := cfg.RemoveRepoAndSaveIfPresent(drop)
		removeDone <- err
	}()
	<-entered

	type observed struct {
		repos, all int
		project    string
		found      bool
	}
	read := make(chan observed, 1)
	go func() {
		_ = cfg.ProjectNames()
		_, _ = cfg.ResolveRepos("p")
		read <- observed{
			repos:   len(cfg.ReposSnapshot()),
			all:     len(cfg.AllRepoEntries()),
			project: cfg.ActiveProjectName(),
			found:   cfg.FindRepoByPath(drop) != nil,
		}
	}()
	select {
	case got := <-read:
		if got.repos != 2 || got.all != 3 || got.project != "p" || !got.found {
			t.Fatalf("readers during the write saw %+v, want the published pre-removal view", got)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("repo readers blocked behind the durable config write")
	}

	releaseWrite()
	if err := <-removeDone; err != nil {
		t.Fatalf("durable removal: %v", err)
	}
	if got := len(cfg.ReposSnapshot()); got != 1 {
		t.Fatalf("top-level repos after the write = %d, want 1", got)
	}
	if got := len(cfg.AllRepoEntries()); got != 1 {
		t.Fatalf("all repo entries after the write = %d, want 1", got)
	}
	if cfg.FindRepoByPath(drop) != nil {
		t.Fatal("removed repository still resolves after the write")
	}
}
