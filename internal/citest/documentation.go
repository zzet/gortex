package citest

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"os"
	"path"
	"path/filepath"
	"strings"
	"unicode/utf8"
)

// Only admit directories audited for readers outside the Go import graph.
// A new bench package needs that review even if go list finds an owner.
func benchmarkReadmeDir(name string) string {
	dir, ok := strings.CutSuffix(name, "/README.md")
	if !ok {
		return ""
	}
	switch dir {
	case "bench/baselines", "bench/check-budgets", "bench/daemon-latency",
		"bench/daemon-mcp-replay", "bench/index-perf", "bench/load", "bench/perf",
		"bench/receiptproof", "bench/release-gate", "bench/token-efficiency", "bench/wire-format":
		return dir
	}
	return ""
}

// Without -test, go list reports test embed patterns but not their resolved
// files. Only a direct match can embed this README: packages in any ancestor
// directory already disqualify it. Treat invalid patterns as uncertain.
func (p *goPackage) testEmbedsReadme() bool {
	for _, patterns := range [][]string{p.TestEmbedPatterns, p.XTestEmbedPatterns} {
		for _, pattern := range patterns {
			if match, err := path.Match(strings.TrimPrefix(pattern, "all:"), "README.md"); err != nil || match {
				return true
			}
		}
	}
	return false
}

func ordinaryDocumentationPath(name string) bool {
	if benchmarkReadmeDir(name) != "" {
		return true
	}
	if !strings.HasPrefix(name, "docs/") || !strings.HasSuffix(name, ".md") || strings.ContainsAny(name, "\\\x00\t\r\n:") || filepath.ToSlash(filepath.Clean(filepath.FromSlash(name))) != name {
		return false
	}
	for _, part := range strings.Split(name, "/") {
		if strings.HasPrefix(part, ".") {
			return false
		}
	}
	return true
}

// Git's mode remains authoritative on platforms checking out tracked symlinks
// as ordinary files. Literal pathspecs and the exact returned name prevent a
// wildcard-shaped name from qualifying some other checkout entry.
func (p *Planner) checkTrackedBlob(ctx context.Context, head, name string) error {
	out, err := p.exec(ctx, p.Env, "git", "--literal-pathspecs", "ls-tree", "-z", head, "--", name)
	if err != nil {
		return err
	}
	header, exact := strings.CutSuffix(out, "\t"+name+"\x00")
	fields := strings.Fields(header)
	if !exact || len(fields) != 3 || fields[0] != "100644" || fields[1] != "blob" || !commitSHA.MatchString(fields[2]) {
		return fmt.Errorf("input is not an ordinary tracked blob: %s", name)
	}
	return nil
}

func (p *Planner) documentationInputs(ctx context.Context, head string, changes []Change, g Graph) (map[string]string, error) {
	verified := map[string]string{}
	for _, change := range changes {
		name := change.Paths[0] // Plan has already checked ordinaryChange.
		if !ordinaryDocumentationPath(name) {
			continue
		}
		if err := p.checkTrackedBlob(ctx, head, name); err != nil {
			return nil, err
		}
		// The path in the tested merge and the file validated below must
		// describe the same input, not a dirty or untracked replacement.
		if _, err := p.exec(ctx, p.Env, "git", "--literal-pathspecs", "diff", "--quiet", "--no-ext-diff", head, "--", name); err != nil {
			return nil, fmt.Errorf("cannot verify documentation against the tested merge: %s: %w", name, err)
		}
		owner := ""
		if dir := benchmarkReadmeDir(name); dir != "" {
			pkg := g.packageDirs[dir]
			if pkg.owner == "" || pkg.builds != g.builds {
				return nil, fmt.Errorf("benchmark README has no consistent package owner across targets and race builds: %s", name)
			}
			owner = pkg.owner
		}
		verified[name] = owner
	}
	return verified, nil
}

// Called after Select has qualified every input. An owned README or a
// document read directly by CLI tests cannot waive product jobs.
func (g Graph) onlyProductIndependentDocs(changes []Change) bool {
	if len(changes) == 0 || len(g.documentation) != len(changes) {
		return false
	}
	for name, owner := range g.documentation {
		if owner != "" || !strings.HasPrefix(name, "docs/") || cliAuditInput(name) {
			return false
		}
	}
	return true
}

// Only the verified README owner may contain Go files. All other ancestors,
// including the containing directory of ordinary docs, must be unowned.
func (g Graph) validateDocumentation(root, name string) error {
	owner, verified := g.documentation[name]
	if !verified || g.packageDirs == nil || len(g.owners[name]) != 0 {
		return fmt.Errorf("documentation has unknown, embedded or build input ownership: %s", name)
	}
	root, err := filepath.Abs(root)
	if err != nil {
		return err
	}
	root, err = filepath.EvalSymlinks(root)
	if err != nil {
		return err
	}
	var checked []struct {
		path string
		info os.FileInfo
	}
	parts := strings.Split(name, "/")
	for i := 0; i < len(parts); i++ {
		rel := filepath.Join(parts[:i]...)
		if rel == "" {
			rel = "."
		}
		dir := filepath.Join(root, rel)
		info, err := os.Lstat(dir)
		ownerDir := owner != "" && i == len(parts)-1
		if err != nil || !info.IsDir() || info.Mode()&os.ModeSymlink != 0 || !ownerDir && g.packageDirs[filepath.ToSlash(rel)].builds != 0 {
			return fmt.Errorf("documentation has unsupported ancestor/package ownership: %s", name)
		}
		checked = append(checked, struct {
			path string
			info os.FileInfo
		}{dir, info})
		entries, err := os.ReadDir(dir)
		if err != nil {
			return err
		}
		for _, entry := range entries {
			input := entry.Name()
			if !ownerDir && strings.HasSuffix(input, ".go") || i > 0 && (input == "go.mod" || input == "go.sum" || input == "go.work" || input == "go.work.sum") {
				return fmt.Errorf("documentation has uncertain package/module inputs: %s", name)
			}
		}
	}
	file := filepath.Join(root, filepath.FromSlash(name))
	before, err := os.Lstat(file)
	if err != nil || !before.Mode().IsRegular() {
		return fmt.Errorf("documentation is not a regular checkout file: %s", name)
	}
	f, err := os.Open(file)
	if err != nil {
		return err
	}
	opened, statErr := f.Stat()
	data, readErr := io.ReadAll(f)
	closeErr := f.Close()
	if statErr != nil || readErr != nil || closeErr != nil || !os.SameFile(before, opened) || !utf8.Valid(data) || bytes.IndexByte(data, 0) >= 0 {
		return fmt.Errorf("documentation changed identity or is not valid UTF-8: %s", name)
	}
	checked = append(checked, struct {
		path string
		info os.FileInfo
	}{file, before})
	for _, entry := range checked {
		after, err := os.Lstat(entry.path)
		if err != nil || after.Mode()&os.ModeSymlink != 0 || !os.SameFile(entry.info, after) {
			return fmt.Errorf("documentation changed checkout identity: %s", name)
		}
	}
	return nil
}
