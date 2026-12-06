package config

import (
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestDeclaredContextMaxConfigParsingAndValidation(t *testing.T) {
	t.Run("yaml parse and json omitempty", func(t *testing.T) {
		dir := t.TempDir()

		setPath := filepath.Join(dir, "set.yaml")
		if err := os.WriteFile(setPath, []byte("index:\n  declared_context_max: 2048\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		parsed, err := ParseWorkspaceFile(setPath)
		if err != nil {
			t.Fatalf("ParseWorkspaceFile(set): %v", err)
		}
		if parsed.Index.DeclaredContextMax != 2048 {
			t.Fatalf("ParseWorkspaceFile DeclaredContextMax = %d, want 2048", parsed.Index.DeclaredContextMax)
		}
		loaded, err := Load(setPath)
		if err != nil {
			t.Fatalf("Load(set): %v", err)
		}
		if loaded.Index.DeclaredContextMax != 2048 {
			t.Fatalf("Load DeclaredContextMax = %d, want 2048", loaded.Index.DeclaredContextMax)
		}

		unsetPath := filepath.Join(dir, "unset.yaml")
		if err := os.WriteFile(unsetPath, []byte("index:\n  workers: 2\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		unsetParsed, err := ParseWorkspaceFile(unsetPath)
		if err != nil {
			t.Fatalf("ParseWorkspaceFile(unset): %v", err)
		}
		if unsetParsed.Index.DeclaredContextMax != 0 {
			t.Fatalf("unset DeclaredContextMax = %d, want 0", unsetParsed.Index.DeclaredContextMax)
		}

		rawZero, err := json.Marshal(IndexConfig{})
		if err != nil {
			t.Fatalf("json.Marshal(zero): %v", err)
		}
		if strings.Contains(string(rawZero), "declared_context_max") {
			t.Fatalf("zero IndexConfig JSON unexpectedly carries declared_context_max: %s", rawZero)
		}

		rawSet, err := json.Marshal(IndexConfig{DeclaredContextMax: 2048})
		if err != nil {
			t.Fatalf("json.Marshal(set): %v", err)
		}
		var decoded map[string]any
		if err := json.Unmarshal(rawSet, &decoded); err != nil {
			t.Fatalf("json.Unmarshal(set): %v", err)
		}
		if got, ok := decoded["declared_context_max"].(float64); !ok || int(got) != 2048 {
			t.Fatalf("set IndexConfig JSON declared_context_max = %v (raw %s), want 2048", decoded["declared_context_max"], rawSet)
		}
	})

	t.Run("repo overlay rejects negative and keeps last good parse", func(t *testing.T) {
		root := t.TempDir()
		globalPath := filepath.Join(root, "global.yaml")
		repoDir := filepath.Join(root, "repo")
		if err := os.MkdirAll(repoDir, 0o750); err != nil {
			t.Fatal(err)
		}
		workspacePath := filepath.Join(repoDir, ".gortex.yaml")
		if err := os.WriteFile(workspacePath, []byte("index:\n  declared_context_max: 2048\n"), 0o600); err != nil {
			t.Fatal(err)
		}

		cm, err := NewConfigManager(globalPath)
		if err != nil {
			t.Fatalf("NewConfigManager: %v", err)
		}
		cm.LoadWorkspaceConfig("repo", repoDir)
		if got := cm.GetRepoConfig("repo").Index.DeclaredContextMax; got != 2048 {
			t.Fatalf("initial GetRepoConfig DeclaredContextMax = %d, want 2048", got)
		}

		if err := os.WriteFile(workspacePath, []byte("index:\n  declared_context_max: -1\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		cm.LoadWorkspaceConfig("repo", repoDir)
		if got := cm.GetRepoConfig("repo").Index.DeclaredContextMax; got != 2048 {
			t.Fatalf("after negative reload GetRepoConfig DeclaredContextMax = %d, want last good 2048", got)
		}

		err = ParseWorkspaceFileInto(workspacePath, Default())
		if err == nil {
			t.Fatal("ParseWorkspaceFileInto accepted negative declared_context_max")
		}
		var pe *workspaceParseError
		if !errors.As(err, &pe) {
			t.Fatalf("ParseWorkspaceFileInto error = %T (%v), want *workspaceParseError", err, err)
		}
		if !strings.Contains(err.Error(), "declared_context_max") {
			t.Fatalf("ParseWorkspaceFileInto error %q does not name declared_context_max", err.Error())
		}
	})

	t.Run("global Load and validateWorkspaceSchema reject negative", func(t *testing.T) {
		cfg := Default()
		cfg.Index.DeclaredContextMax = -1
		err := cfg.validateWorkspaceSchema()
		if err == nil {
			t.Fatal("validateWorkspaceSchema accepted negative DeclaredContextMax")
		}
		if !strings.Contains(err.Error(), "declared_context_max") {
			t.Fatalf("validateWorkspaceSchema error %q does not name declared_context_max", err.Error())
		}

		negPath := filepath.Join(t.TempDir(), "neg.yaml")
		if err := os.WriteFile(negPath, []byte("index:\n  declared_context_max: -1\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		if _, err := Load(negPath); err == nil {
			t.Fatal("Load accepted negative index.declared_context_max")
		} else if !strings.Contains(err.Error(), "declared_context_max") {
			t.Fatalf("Load error %q does not name declared_context_max", err.Error())
		}
	})
}
