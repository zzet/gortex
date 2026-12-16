package config

import (
	"os"
	"path/filepath"

	"gopkg.in/yaml.v3"
)

// Repo-local contracts ignore list.
//
// `.gortex/contracts-ignore.yaml` names contract IDs (as globs) whose orphan
// reports a repository expects, such as a call to a third-party API whose host
// arrives as a parameter. Unlike the temporal allow-list it needs no env gate:
// it can only hide diagnostics, never change what is indexed or where requests
// go, and every response that hides one reports an `ignored` count. It is meant
// to be committed so a team shares the list.

// contractsIgnoreFile is the on-disk shape.
type contractsIgnoreFile struct {
	Ignore []string `yaml:"ignore"`
}

// LoadContractsIgnore returns the contract-ID globs declared in the
// `.gortex/contracts-ignore.yaml` of the repository rooted at repoPath, or
// nil. Fail-soft: a missing or malformed file yields nil, so every orphan is
// reported as before. The file is read on each call, so edits apply without a
// re-index.
func LoadContractsIgnore(repoPath string) []string {
	raw, err := os.ReadFile(filepath.Join(repoPath, ".gortex", "contracts-ignore.yaml"))
	if err != nil {
		return nil
	}
	var f contractsIgnoreFile
	if err := yaml.Unmarshal(raw, &f); err != nil {
		return nil
	}
	return f.Ignore
}
