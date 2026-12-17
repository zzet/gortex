// Package ghcli provides an isolated GitHub CLI login for forge and MCP tests.
package ghcli

import (
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"testing"

	"github.com/zzet/gortex/internal/testutil/reporoot"
)

// Install puts only the fixture on PATH and returns its requested hostnames.
// Build a standalone executable: re-executing the CGO test binary without
// the developer's PATH fails to load the compiler's runtime DLLs on Windows.
func Install(t *testing.T) func() string {
	t.Helper()
	bin, config := t.TempDir(), t.TempDir()
	name := "gh"
	if runtime.GOOS == "windows" {
		name += ".exe"
	}
	src := reporoot.Path(t, "internal", "testutil", "ghcli", "testdata", "gh.go")
	cmd := exec.CommandContext(t.Context(), "go", "build", "-trimpath", "-buildvcs=false", "-o", filepath.Join(bin, name), src)
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("build gh fixture: %v: %s", err, out)
	}
	t.Setenv("PATH", bin)
	t.Setenv("GH_CONFIG_DIR", config)
	for _, key := range []string{"GH_TOKEN", "GITHUB_TOKEN", "GH_HOST", "GITHUB_API_URL", "GORTEX_GH_PATH"} {
		t.Setenv(key, "")
	}
	t.Setenv("GORTEX_USE_GH_AUTH", "1")
	return func() string {
		t.Helper()
		data, err := os.ReadFile(filepath.Join(config, "calls"))
		if err != nil && !os.IsNotExist(err) {
			t.Fatal(err)
		}
		return string(data)
	}
}
