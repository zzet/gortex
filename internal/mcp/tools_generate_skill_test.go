//go:build !gortex_mcp_sharded || gortex_mcp_shard2

package mcp

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestGenerateSkill_HappyPath(t *testing.T) {
	s := newGenerateSkillTestServer(t)
	srcDir := seedSkillSource(t)
	outDir := t.TempDir()

	out := callGenerateSkill(t, s, map[string]any{
		"directory":  srcDir,
		"output_dir": outDir,
	})

	skillPath := out["skill_path"].(string)
	require.FileExists(t, skillPath)
	body, _ := os.ReadFile(skillPath)
	assert.Contains(t, string(body), "name:", "frontmatter present")
	assert.Contains(t, string(body), "description:", "frontmatter present")
	assert.Contains(t, string(body), "## References", "reference section present")

	// References tree exists with the source files but not node_modules.
	assert.FileExists(t, filepath.Join(outDir, "references", "main.go"))
	assert.FileExists(t, filepath.Join(outDir, "references", "helpers.go"))
	assert.NoFileExists(t, filepath.Join(outDir, "references", "node_modules", "junk.js"))
}

func TestGenerateSkill_SluggifiesDefaultName(t *testing.T) {
	s := newGenerateSkillTestServer(t)
	// Directory with spaces and special chars.
	parent := t.TempDir()
	srcDir := filepath.Join(parent, "My Demo Project!")
	require.NoError(t, os.MkdirAll(srcDir, 0o755))
	require.NoError(t, os.WriteFile(filepath.Join(srcDir, "x.go"), []byte("package x\n"), 0o644))

	out := callGenerateSkill(t, s, map[string]any{
		"directory":  srcDir,
		"output_dir": filepath.Join(t.TempDir(), "out"),
	})
	assert.Equal(t, "my-demo-project", out["skill_name"])
}

func TestGenerateSkill_IncludeFilter(t *testing.T) {
	s := newGenerateSkillTestServer(t)
	srcDir := seedSkillSource(t)
	outDir := t.TempDir()

	out := callGenerateSkill(t, s, map[string]any{
		"directory":        srcDir,
		"output_dir":       outDir,
		"include_patterns": "*.go",
	})

	refs, _ := out["references"].([]any)
	assert.NotEmpty(t, refs)
	for _, r := range refs {
		m := r.(map[string]any)
		assert.True(t, strings.HasSuffix(m["rel_path"].(string), ".go"))
	}
}

func TestGenerateSkill_IgnoreFilter(t *testing.T) {
	s := newGenerateSkillTestServer(t)
	srcDir := seedSkillSource(t)
	outDir := t.TempDir()

	out := callGenerateSkill(t, s, map[string]any{
		"directory":       srcDir,
		"output_dir":      outDir,
		"ignore_patterns": "helpers.go",
	})

	refs, _ := out["references"].([]any)
	for _, r := range refs {
		m := r.(map[string]any)
		assert.NotEqual(t, "helpers.go", m["rel_path"])
	}
}

func TestGenerateSkill_DryRunWritesNothing(t *testing.T) {
	s := newGenerateSkillTestServer(t)
	srcDir := seedSkillSource(t)
	outDir := filepath.Join(t.TempDir(), "out")

	out := callGenerateSkill(t, s, map[string]any{
		"directory":  srcDir,
		"output_dir": outDir,
		"dry_run":    true,
	})

	assert.Equal(t, true, out["dry_run"])
	_, statErr := os.Stat(outDir)
	assert.True(t, os.IsNotExist(statErr), "dry_run must not create output dir")

	refs, _ := out["references"].([]any)
	assert.NotEmpty(t, refs, "dry_run still reports the candidate references")
}

func TestGenerateSkill_CompressBraceBodies(t *testing.T) {
	s := newGenerateSkillTestServer(t)
	srcDir := seedSkillSource(t)
	outDir := t.TempDir()

	out := callGenerateSkill(t, s, map[string]any{
		"directory":  srcDir,
		"output_dir": outDir,
		"compress":   true,
	})

	body, _ := os.ReadFile(filepath.Join(outDir, "references", "main.go"))
	assert.Contains(t, string(body), "lines elided", "Run's body should be elided")
	assert.Contains(t, string(body), "func Run()", "signature kept")

	// At least one reference should report compressed=true.
	refs, _ := out["references"].([]any)
	hasCompressed := false
	for _, r := range refs {
		if r.(map[string]any)["compressed"] == true {
			hasCompressed = true
			break
		}
	}
	assert.True(t, hasCompressed)
}

// TestGenerateSkill_CompressPythonBodies is the regression for #3199:
// `compress` is documented as eliding bodies for Go / TS / JS / Python,
// but .py was not in the compressible extension list, so Python
// reference files were written in full. Compression now runs through
// the parser-based elider, which stubs the indented Python body.
func TestGenerateSkill_CompressPythonBodies(t *testing.T) {
	s := newGenerateSkillTestServer(t)
	srcDir := t.TempDir()
	pySrc := "CONFIG = {\n" +
		"    \"retries\": 3,\n" +
		"    \"timeout\": 30,\n" +
		"}\n" +
		"\n" +
		"def run(n):\n" +
		"    total = 0\n" +
		"    for i in range(n):\n" +
		"        total += i\n" +
		"    return total\n"
	require.NoError(t, os.WriteFile(filepath.Join(srcDir, "worker.py"), []byte(pySrc), 0o644))
	outDir := t.TempDir()

	out := callGenerateSkill(t, s, map[string]any{
		"directory":  srcDir,
		"output_dir": outDir,
		"compress":   true,
	})

	body, err := os.ReadFile(filepath.Join(outDir, "references", "worker.py"))
	require.NoError(t, err)
	assert.Contains(t, string(body), "def run(n):", "signature kept")
	assert.Contains(t, string(body), "lines elided", "run's body should be elided")
	assert.NotContains(t, string(body), "total += i", "body statements dropped")
	// A dict literal is data, not a body: the brace-balanced stripper
	// would have collapsed CONFIG into a fake "elided" comment.
	assert.Contains(t, string(body), `"retries": 3`, "dict literal survives")
	assert.Contains(t, string(body), `"timeout": 30`, "dict literal survives")

	compressed := map[string]bool{}
	for _, r := range out["references"].([]any) {
		m := r.(map[string]any)
		compressed[m["rel_path"].(string)] = m["compressed"] == true
	}
	assert.True(t, compressed["worker.py"], "python reference must report compressed=true")

	// compress=false must leave the Python file verbatim.
	plainDir := t.TempDir()
	callGenerateSkill(t, s, map[string]any{
		"directory":  srcDir,
		"output_dir": plainDir,
	})
	plain, err := os.ReadFile(filepath.Join(plainDir, "references", "worker.py"))
	require.NoError(t, err)
	assert.Equal(t, pySrc, string(plain), "uncompressed run writes the file verbatim")
}

func TestGenerateSkill_MaxReferencesCap(t *testing.T) {
	s := newGenerateSkillTestServer(t)
	srcDir := t.TempDir()
	for i := range 10 {
		require.NoError(t, os.WriteFile(filepath.Join(srcDir, "f"+string(rune('A'+i))+".go"),
			[]byte("package x\n"), 0o644))
	}

	out := callGenerateSkill(t, s, map[string]any{
		"directory":      srcDir,
		"output_dir":     t.TempDir(),
		"max_references": 3,
	})
	refs, _ := out["references"].([]any)
	assert.LessOrEqual(t, len(refs), 3)
	assert.GreaterOrEqual(t, out["skipped"].(float64), 7.0)
}

func TestGenerateSkill_DefaultsToClaudeSkillsPath(t *testing.T) {
	s := newGenerateSkillTestServer(t)
	// Init a git repo so repoRootContaining resolves the root.
	dir := t.TempDir()
	require.NoError(t, os.MkdirAll(filepath.Join(dir, ".git"), 0o755))
	srcDir := filepath.Join(dir, "src")
	require.NoError(t, os.MkdirAll(srcDir, 0o755))
	require.NoError(t, os.WriteFile(filepath.Join(srcDir, "a.go"), []byte("package x\n"), 0o644))

	out := callGenerateSkill(t, s, map[string]any{
		"directory":  srcDir,
		"skill_name": "demo",
	})

	expectedSkillDir := filepath.Join(dir, ".claude", "skills", "demo")
	assert.Equal(t, expectedSkillDir, out["output_dir"])
	assert.FileExists(t, filepath.Join(expectedSkillDir, "SKILL.md"))
}

func TestGenerateSkill_RejectsMissingDirectory(t *testing.T) {
	s := newGenerateSkillTestServer(t)
	out := callGenerateSkill(t, s, map[string]any{})
	assert.True(t, out["is_error"] == true)
}

func TestGenerateSkill_RejectsNonDirectory(t *testing.T) {
	s := newGenerateSkillTestServer(t)
	dir := t.TempDir()
	file := filepath.Join(dir, "not_a_dir.txt")
	require.NoError(t, os.WriteFile(file, []byte("x"), 0o644))
	out := callGenerateSkill(t, s, map[string]any{"directory": file})
	assert.True(t, out["is_error"] == true)
}

// Unit-level checks for the helpers.

func TestSluggify(t *testing.T) {
	cases := map[string]string{
		"my-skill":     "my-skill",
		"My Skill":     "my-skill",
		"my!skill!":    "my-skill",
		"  spaces  ":   "spaces",
		"My_skill.123": "my-skill-123",
	}
	for in, want := range cases {
		assert.Equal(t, want, sluggify(in), "sluggify(%q)", in)
	}
}

func TestCompressSkillReferenceIgnoresBracesInLiteralsAndComments(t *testing.T) {
	cases := map[string]string{
		"a.go": "package a\n\nvar open = \"{\"\n\n// a lone { in a comment\nvar r = '{'\n\n" +
			"func Later() {\n\tdoWork()\n\tdoWork()\n}\n\nconst Last = 1\n",
		"a.ts": "const open = '{';\n\nfunction Later() {\n  doWork();\n  doWork();\n}\n\nconst Last = 1;\n",
		"a.rs": "fn f<'a>(x: &'a str) {\n    doWork();\n}\n\nconst OPEN: char = '{';\n\n" +
			"fn Later() {\n    doWork();\n}\n\nconst Last: i32 = 1;\n",
		"a.h": "const char *open = \"{\";\n\nvoid Later() {\n  doWork();\n  doWork();\n}\n\nint Last = 1;\n",
	}
	for name, src := range cases {
		t.Run(name, func(t *testing.T) {
			out, compressed := compressSkillReference(name, []byte(src))
			require.True(t, compressed)
			assert.Contains(t, string(out), "lines elided")
			assert.Contains(t, string(out), "Later()")
			assert.Contains(t, string(out), "Last")
			assert.NotContains(t, string(out), "doWork")
		})
	}
}

func TestMatchPathPattern(t *testing.T) {
	assert.True(t, matchPathPattern("*.go", "foo.go"))
	assert.True(t, matchPathPattern("*.go", "sub/foo.go"))
	assert.True(t, matchPathPattern("vendor", "vendor/x.go"))
	assert.True(t, matchPathPattern("vendor/*", "vendor/x.go"))
	assert.False(t, matchPathPattern("*.ts", "foo.go"))
}

func TestValidateSkillNameComponent(t *testing.T) {
	valid := []string{"gortex-explore", "a", "skill_1", ".hidden", "-leading-dash"}
	for _, name := range valid {
		require.NoError(t, validateSkillNameComponent(name), "%q should be a valid component", name)
	}

	invalid := []string{
		"",
		"..",
		".",
		"../escape",
		"../../../../etc/gortex",
		"nested/skill",
		"trailing/",
		`back\slash`,
		"/absolute",
		// Windows strips a trailing dot, so these name a different directory there.
		"...",
		"skill.",
	}
	for _, name := range invalid {
		require.Error(t, validateSkillNameComponent(name), "%q must be refused", name)
	}
}

// TestGenerateSkill_SkipsLinksOutOfRepo: a link in the source tree whose
// target leaves the indexed repository is not copied into the bundle, while
// a link that stays inside still is.
func TestGenerateSkill_SkipsLinksOutOfRepo(t *testing.T) {
	outside := filepath.Join(t.TempDir(), "secret.txt")
	require.NoError(t, os.WriteFile(outside, []byte("GENERATE-SKILL-OUTSIDE-CANARY\n"), 0o600))
	repo := t.TempDir()
	require.NoError(t, os.WriteFile(filepath.Join(repo, "main.go"), []byte("package main\n"), 0o644))
	if err := os.Symlink(outside, filepath.Join(repo, "pwn.go")); err != nil {
		t.Skipf("symlinks unavailable on this host: %v", err)
	}
	require.NoError(t, os.Symlink(filepath.Join(repo, "main.go"), filepath.Join(repo, "alias.go")))
	s := newReadGuardServer(t, repo)

	out := callGenerateSkill(t, s, map[string]any{
		"directory":  repo,
		"output_dir": filepath.Join(repo, ".skills", "demo"),
		"dry_run":    true,
	})
	require.NotEqual(t, true, out["is_error"], "%v", out)
	var rels []string
	for _, r := range out["references"].([]any) {
		rels = append(rels, r.(map[string]any)["rel_path"].(string))
	}
	assert.Contains(t, rels, "main.go")
	assert.Contains(t, rels, "alias.go", "an in-repo link is still bundled")
	assert.NotContains(t, rels, "pwn.go", "a link out of the repository is not bundled")
}
