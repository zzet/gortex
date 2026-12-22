package lsp

import (
	"encoding/json"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap"
)

// TestBuildGateSpecs pins which registry servers carry build trust rules, and
// that every rule names its own trust variable.
func TestBuildGateSpecs(t *testing.T) {
	gated := map[string]bool{}
	for i := range Servers {
		s := &Servers[i]
		if gatesBuild(s) {
			gated[s.Name] = true
			assert.True(t, strings.HasPrefix(s.TrustBuildEnv, "GORTEX_LSP_") && strings.HasSuffix(s.TrustBuildEnv, "_TRUST_BUILD"),
				"%s: trust variable %q", s.Name, s.TrustBuildEnv)
		}
	}
	for _, name := range []string{
		"sourcekit-lsp", "kotlin-language-server", "omnisharp", "ruby-lsp", "zls", "ocamllsp",
		"lua-language-server", "haskell-language-server", "elixir-ls", "pyrefly",
	} {
		assert.True(t, gated[name], "%s runs the project's build and must be off by default", name)
	}
	// These stay on, in their build-free modes.
	for _, name := range []string{"rust-analyzer", "phpactor", "jdtls", "pyright", "gopls", "clangd", "tsgo", "typescript-language-server"} {
		assert.False(t, gated[name], "%s must stay on", name)
	}
	for _, name := range []string{"haskell-language-server", "elixir-ls"} {
		assert.True(t, SpecByName(name).RunsProjectSource, name)
	}
}

// TestBuildTrustRefusalNamesServerWithoutSpec covers a provider configured
// without a registry spec: its languages select the rules.
func TestBuildTrustRefusalNamesServerWithoutSpec(t *testing.T) {
	clearBuildTrustEnv(t)
	root := gitRepo(t, map[string]string{"Sources/A/a.swift": testSource})
	writeFiles(t, root, map[string]string{"Package.swift": testManifest})
	p := NewProvider("my-swift-launcher", nil, []string{"swift"}, true, 2, zap.NewNop())
	reason, err := p.localBuildServerRefusal(root)
	require.Error(t, err)
	assert.True(t, errors.Is(err, ErrUntrustedBuild))
	assert.Contains(t, reason, "sourcekit-lsp is off")

	t.Setenv(SwiftTrustBuildEnv, "1")
	reason, err = p.localBuildServerRefusal(root)
	require.Error(t, err)
	assert.Contains(t, reason, "Package.swift")

	// A server that runs no project build code is never gated.
	goProvider := NewProvider("gopls", nil, []string{"go"}, true, 2, zap.NewNop())
	_, err = goProvider.localBuildServerRefusal(root)
	assert.NoError(t, err)
}

// TestBuildTrustOutsideGitWorkTree: outside a work tree nothing is committed,
// so any build file on the document's chain refuses it, while a directory with
// no build file is unaffected.
func TestBuildTrustOutsideGitWorkTree(t *testing.T) {
	root, err := filepath.EvalSymlinks(t.TempDir())
	require.NoError(t, err)
	writeFiles(t, root, map[string]string{"loose/a.swift": testSource, "pkg/Sources/P/p.swift": testSource, "pkg/Package.swift": testManifest})
	patterns := SpecByName("sourcekit-lsp").BuildFiles
	assert.Empty(t, untrustedBuildFile(root, filepath.Join(root, "loose", "a.swift"), patterns))
	assert.Equal(t, "pkg/Package.swift", untrustedBuildFile(root, filepath.Join(root, "pkg", "Sources", "P", "p.swift"), patterns))
}

// TestBuildTrustVerdictCache: a "not committed" verdict on an unchanged file
// is reused only for buildTrustNegativeTTL, so committing it is noticed, and
// any change to a trusted file is noticed at once.
func TestBuildTrustVerdictCache(t *testing.T) {
	resetBuildTrustCache()
	t.Cleanup(resetBuildTrustCache)
	now := time.Now()
	buildTrust.now = func() time.Time { return now }
	t.Cleanup(func() { buildTrust.now = time.Now })

	root := gitRepo(t, map[string]string{"Package.swift": testManifest})
	f := filepath.Join(root, "Package.swift")
	oid := headOIDFor(f)
	require.Len(t, oid, 40)
	assert.True(t, buildTrust.fileTrusted(f, oid, nil))
	assert.False(t, buildTrust.fileTrusted(f, "", nil), "no committed copy")

	// Rewrite with other bytes: the verdict flips at once.
	require.NoError(t, os.WriteFile(f, []byte(testManifest+"// x\n"), 0o644))
	assert.False(t, buildTrust.fileTrusted(f, oid, nil))
	// Restore the committed bytes: trusted again, even inside the TTL.
	require.NoError(t, os.WriteFile(f, []byte(testManifest), 0o644))
	assert.True(t, buildTrust.fileTrusted(f, oid, nil))
	// A checkout with CRLF line endings matches the LF blob.
	require.NoError(t, os.WriteFile(f, []byte(strings.ReplaceAll(testManifest, "\n", "\r\n")), 0o644))
	assert.True(t, buildTrust.fileTrusted(f, oid, nil))
}

// TestBlobIDMatchesGit checks the in-process blob id against git's own.
func TestBlobIDMatchesGit(t *testing.T) {
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git not on PATH")
	}
	data := []byte("let x = 1\n")
	cmd := exec.Command("git", "hash-object", "--stdin")
	cmd.Stdin = strings.NewReader(string(data))
	out, err := cmd.Output()
	require.NoError(t, err)
	assert.Equal(t, strings.TrimSpace(string(out)), blobID(data, 40))
	assert.Len(t, blobID(data, 64), 64)
	assert.Empty(t, blobID(data, 12))
}

// TestConfigurationReplyCarriesSafeOptions: a settings pull for the server's
// own section gets the effective (safe) options, not a null that would reset
// it to its build-running defaults; other sections stay null, one per item.
func TestConfigurationReplyCarriesSafeOptions(t *testing.T) {
	clearBuildTrustEnv(t)
	p := &Provider{spec: SpecByName("rust-analyzer")}
	params := json.RawMessage(`{"items":[{"section":"rust-analyzer"},{"section":"files"}]}`)
	got := p.configurationReply("/repo", params)
	require.Len(t, got, 2)
	raw, ok := got[0].(json.RawMessage)
	require.True(t, ok)
	assert.JSONEq(t, rustSafeInitOptions, string(raw))
	assert.Nil(t, got[1])

	other := &Provider{spec: SpecByName("gopls")}
	assert.Equal(t, []any{nil}, other.configurationReply("/repo", json.RawMessage(`{"items":[{"section":"gopls"}]}`)))
}

// TestEffectiveInitializationOptionsTrustVariables covers the safe and
// trusted variants of each server shipped with both.
func TestEffectiveInitializationOptionsTrustVariables(t *testing.T) {
	clearBuildTrustEnv(t)
	t.Setenv(JdtlsTrustBuildEnv, "")
	assert.JSONEq(t, `{"composer.enable": false}`, string(effectiveInitializationOptions(SpecByName("phpactor"), "")))
	assert.Contains(t, string(effectiveInitializationOptions(SpecByName("jdtls"), "")), `"autobuild": {"enabled": false}`)

	t.Setenv(TrustAllBuildsEnv, "true")
	assert.JSONEq(t, `{"composer.enable": true}`, string(effectiveInitializationOptions(SpecByName("phpactor"), "")))
	assert.Contains(t, string(effectiveInitializationOptions(SpecByName("jdtls"), "")), `"autobuild": {"enabled": true}`)
	assert.JSONEq(t, rustBuildInitOptions, string(effectiveInitializationOptions(SpecByName("rust-analyzer"), "")))
}

// BenchmarkBuildTrustOpenCheck measures the per-document check on the read
// path once its caches are warm: a Swift file three directories below a
// committed manifest, in a repository with a handful of packages.
func BenchmarkBuildTrustOpenCheck(b *testing.B) {
	if _, err := exec.LookPath("git"); err != nil {
		b.Skip("git not on PATH")
	}
	root, err := filepath.EvalSymlinks(b.TempDir())
	if err != nil {
		b.Fatal(err)
	}
	files := map[string]string{"Package.swift": testManifest, "Sources/App/Deep/Er/a.swift": testSource}
	for _, pkg := range []string{"A", "B", "C", "D", "E"} {
		files["Packages/"+pkg+"/Package.swift"] = testManifest
	}
	for rel, content := range files {
		p := filepath.Join(root, filepath.FromSlash(rel))
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			b.Fatal(err)
		}
		if err := os.WriteFile(p, []byte(content), 0o644); err != nil {
			b.Fatal(err)
		}
	}
	for _, args := range [][]string{{"init", "-q"}, {"add", "-A"}, {"-c", "user.name=t", "-c", "user.email=t@example.invalid", "-c", "commit.gpgsign=false", "commit", "-q", "-m", "init"}} {
		cmd := exec.Command("git", args...)
		cmd.Dir = root
		if out, err := cmd.CombinedOutput(); err != nil {
			b.Fatalf("git %v: %v: %s", args, err, out)
		}
	}
	patterns := SpecByName("sourcekit-lsp").BuildFiles
	doc := filepath.Join(root, "Sources", "App", "Deep", "Er", "a.swift")
	resetBuildTrustCache()
	start := time.Now()
	if rel := untrustedBuildFile(root, doc, patterns); rel != "" {
		b.Fatalf("committed workspace refused: %s", rel)
	}
	cold := time.Since(start)
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		if rel := untrustedBuildFile(root, doc, patterns); rel != "" {
			b.Fatalf("refused: %s", rel)
		}
	}
	b.StopTimer()
	// The first check of a workspace lists it with git; later ones reuse the
	// listing and the per-file verdicts.
	b.ReportMetric(float64(cold.Microseconds()), "cold-us")
}

// TestTrustRootIgnoresCallerDirectory: the on-demand tools pass the file's
// own directory as the root; the gate must still walk up to the workspace the
// server serves and list it, or a config above the file is never seen.
func TestTrustRootIgnoresCallerDirectory(t *testing.T) {
	clearBuildTrustEnv(t)
	t.Setenv(SwiftTrustBuildEnv, "1")
	root := gitRepo(t, map[string]string{"Package.swift": testManifest, "Sources/App/a.swift": testSource})
	writeFiles(t, root, map[string]string{".sourcekit-lsp/config.json": `{}`})
	p, server := sourceKitProvider(t)
	p.setBoundRoot(root)
	doc := filepath.Join(root, "Sources", "App", "a.swift")

	err := p.EnsureFileOpen(filepath.Dir(doc), filepath.Base(doc))
	require.Error(t, err)
	assert.Contains(t, err.Error(), ".sourcekit-lsp/config.json")
	assert.False(t, server.wasOpened(pathToURI(doc)))

	// Without a bound root, the enclosing work tree is used, not the caller's
	// directory.
	unbound, _ := sourceKitProvider(t)
	require.Error(t, unbound.EnsureFileOpen(filepath.Dir(doc), filepath.Base(doc)))
	assert.Equal(t, root, enclosingWorkTree(doc))
}

// TestCommittedSymlinkManifest: a manifest committed as a symbolic link is
// trusted while the link and what it points at are the committed ones.
func TestCommittedSymlinkManifest(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("symbolic links need privileges on Windows")
	}
	clearBuildTrustEnv(t)
	resetBuildTrustCache()
	t.Cleanup(resetBuildTrustCache)
	root, err := filepath.EvalSymlinks(t.TempDir())
	require.NoError(t, err)
	writeFiles(t, root, map[string]string{"shared/Package.base.swift": testManifest, "Sources/App/a.swift": testSource})
	require.NoError(t, os.Symlink("shared/Package.base.swift", filepath.Join(root, "Package.swift")))
	runGitIn(t, root, "init", "-q")
	runGitIn(t, root, "add", "-A")
	runGitIn(t, root, "-c", "user.name=t", "-c", "user.email=t@example.invalid", "-c", "commit.gpgsign=false", "commit", "-q", "-m", "init")
	patterns := SpecByName("sourcekit-lsp").BuildFiles
	doc := filepath.Join(root, "Sources", "App", "a.swift")
	assert.Empty(t, untrustedBuildFile(root, doc, patterns), "a committed link to a committed file is trusted")

	// The target changes: the link alone no longer vouches for it.
	require.NoError(t, os.WriteFile(filepath.Join(root, "shared", "Package.base.swift"), []byte(testManifest+"// x\n"), 0o644))
	assert.Equal(t, "Package.swift", untrustedBuildFile(root, doc, patterns))
}

// TestSnapshotRefreshIsSingleFlight: concurrent checks of one workspace share
// one git listing.
func TestSnapshotRefreshIsSingleFlight(t *testing.T) {
	resetBuildTrustCache()
	t.Cleanup(resetBuildTrustCache)
	root := gitRepo(t, map[string]string{"Package.swift": testManifest})
	patterns := SpecByName("sourcekit-lsp").BuildFiles
	var wg sync.WaitGroup
	snaps := make([]*buildTrustSnapshot, 16)
	for i := range snaps {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			snaps[i] = buildTrust.snapshot(root, patterns, 0)
		}(i)
	}
	wg.Wait()
	distinct := map[*buildTrustSnapshot]bool{}
	for _, s := range snaps {
		require.NotNil(t, s)
		distinct[s] = true
	}
	assert.Less(t, len(distinct), len(snaps), "concurrent refreshes must share a listing")
}
