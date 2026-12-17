package forge

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/zzet/gortex/internal/testenv"
	"github.com/zzet/gortex/internal/testutil/ghcli"
)

const fixtureToken = "synthetic-cli-credential"

func installTestGH(t *testing.T) func() string {
	t.Helper()
	calls := ghcli.Install(t)
	testenv.Sandbox(t)
	checkout := t.TempDir()
	t.Chdir(checkout)
	if err := os.Mkdir(".git", 0o700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("GIT_DIR", filepath.Join(checkout, ".git"))
	return calls
}

// Exercise the SDK's real authentication transport without a network or a
// remote. Only the owner/repo and final HTTP round trip are fixtures.
type authTransport func(*http.Request) (*http.Response, error)

func (f authTransport) RoundTrip(req *http.Request) (*http.Response, error) { return f(req) }

func TestGHAuthClient(t *testing.T) {
	calls := installTestGH(t)
	var wantHost, wantToken string
	redirect := false
	previous := http.DefaultTransport
	t.Cleanup(func() { http.DefaultTransport = previous })
	http.DefaultTransport = authTransport(func(req *http.Request) (*http.Response, error) {
		if req.URL.Scheme != "https" || req.URL.Host != wantHost || req.Header.Get("Authorization") != "Bearer "+wantToken {
			t.Error("credential or origin mismatch")
		}
		if strings.Contains(fmt.Sprintf("%v %+v %#v", req.Context(), req.Context(), req.Context()), wantToken) {
			t.Error("credential exposed by request context")
		}
		resp := &http.Response{StatusCode: 200, Header: make(http.Header), Body: io.NopCloser(strings.NewReader(prListJSON)), Request: req}
		if redirect {
			resp.StatusCode = http.StatusFound
			resp.Header.Set("Location", "https://unrelated.example/repos/octo/gortex/pulls")
		}
		return resp, nil
	})
	check := func(ctx context.Context, host, token string) {
		t.Helper()
		wantHost, wantToken = host, token
		gh, err := authenticatedClient(ctx)
		if err != nil {
			t.Fatal("could not resolve client")
		}
		c := ghClient{gh: gh, owner: "octo", repo: "gortex"}
		prs, err := c.ListPRs(ctx, ListOpts{})
		if redirect {
			if err == nil {
				t.Fatal("unexpectedly followed a cross-origin redirect")
			}
		} else if err != nil || len(prs) != 1 || prs[0].Number != 7 {
			t.Fatal("failed to list fixture PRs")
		}
	}

	for _, disabled := range []string{"", "0", "true"} {
		t.Setenv("GORTEX_USE_GH_AUTH", disabled)
		if Available(t.Context()) {
			t.Fatal("used a local login without explicit opt-in")
		}
	}
	t.Setenv("GORTEX_USE_GH_AUTH", "1")
	t.Setenv("GH_TOKEN", " first ")
	t.Setenv("GITHUB_TOKEN", "second")
	check(t.Context(), "api.github.com", "first")
	t.Setenv("GH_TOKEN", " ")
	check(t.Context(), "api.github.com", "second")
	t.Setenv("GITHUB_TOKEN", "")
	ctx := WithAuthCache(t.Context())
	if calls() != "" {
		t.Fatal("gh ran before it was needed")
	}
	var wg sync.WaitGroup
	for range 8 {
		wg.Go(func() {
			if !Available(ctx) {
				t.Error("preflight failed with gh enabled")
			}
		})
	}
	wg.Wait()
	// Changing the operator's destination must never move a cached token.
	t.Setenv("GH_HOST", "rotated.example")
	check(ctx, "api.github.com", fixtureToken)
	redirect = true
	check(ctx, "api.github.com", fixtureToken)
	redirect = false
	check(WithAuthCache(t.Context()), "rotated.example", "rotated-credential")
	t.Setenv("GITHUB_API_URL", "https://ghe.example:8443/api/v3")
	check(WithAuthCache(t.Context()), "ghe.example:8443", fixtureToken)
	if calls() != "github.com\nrotated.example\nghe.example:8443\n" {
		t.Fatal("unexpected gh lookup count or host")
	}
}

func TestGHAuthUnavailable(t *testing.T) {
	calls := installTestGH(t)
	for _, host := range []string{"fail.example", "blank.example", "malformed.example", "oversize.example"} {
		t.Run(host, func(t *testing.T) {
			t.Setenv("GH_HOST", host)
			ctx := WithAuthCache(t.Context())
			_, err := newGHClient(ctx, ".")
			if !errors.Is(err, ErrNotAuthenticated) || strings.Contains(err.Error(), fixtureToken) || Available(ctx) {
				t.Fatal("gh failure did not produce a safe unauthenticated result")
			}
		})
	}
	if calls() != "fail.example\nblank.example\nmalformed.example\noversize.example\n" {
		t.Fatal("failed credential lookups should run once per operation")
	}
	t.Setenv("PATH", t.TempDir())
	if _, err := newGHClient(t.Context(), "."); !errors.Is(err, ErrNotAuthenticated) {
		t.Fatal("missing gh must leave the client unauthenticated")
	}
}

func TestGHAuthCancellation(t *testing.T) {
	calls := installTestGH(t)
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if _, err := newGHClient(ctx, "."); !errors.Is(err, context.Canceled) || calls() != "" {
		t.Fatal("an already canceled request must not run gh")
	}
	t.Setenv("GH_HOST", "blocked.example")
	ctx, cancel = context.WithTimeout(t.Context(), 250*time.Millisecond)
	defer cancel()
	if _, err := newGHClient(ctx, "."); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatal("caller deadline was reported as missing authentication")
	}
}

func TestGHAuthPinnedPath(t *testing.T) {
	calls := installTestGH(t)
	gh, err := exec.LookPath("gh")
	if err != nil {
		t.Fatal(err)
	}
	// A usable gh on PATH must not mask a broken operator pin.
	for _, pin := range []string{filepath.Base(gh), filepath.Join(t.TempDir(), "missing"), filepath.Dir(gh)} {
		t.Setenv("GORTEX_GH_PATH", pin)
		if Available(t.Context()) || calls() != "" {
			t.Fatal("invalid pin fell back to PATH")
		}
	}

	// Simulate a dotfiles checkout or Homebrew prefix with a bin/gh symlink.
	prefix := t.TempDir()
	bin := filepath.Join(prefix, "bin")
	for _, dir := range []string{bin, filepath.Join(prefix, ".git")} {
		if err := os.Mkdir(dir, 0o700); err != nil {
			t.Fatal(err)
		}
	}
	pin := filepath.Join(bin, filepath.Base(gh))
	target := pin
	if runtime.GOOS != "windows" {
		target = filepath.Join(prefix, "Cellar", "gh", "bin", "gh")
		if err := os.MkdirAll(filepath.Dir(target), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink(target, pin); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.Rename(gh, target); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", bin)
	t.Setenv("GORTEX_GH_PATH", "")
	if Available(t.Context()) || calls() != "" {
		t.Fatal("PATH discovery trusted a checkout-local gh")
	}
	t.Setenv("GORTEX_GH_PATH", pin)
	t.Setenv("PATH", t.TempDir())
	t.Setenv("GORTEX_USE_GH_AUTH", "")
	if Available(t.Context()) || calls() != "" {
		t.Fatal("pin enabled GitHub CLI authentication without opt-in")
	}
	t.Setenv("GORTEX_USE_GH_AUTH", "1")
	if !Available(t.Context()) || calls() != "github.com\n" {
		t.Fatal("trusted gh under a Git prefix was not used")
	}
}

func TestGHAuthUnsafeTargets(t *testing.T) {
	calls := installTestGH(t)
	for _, api := range []string{"http://ghe.example/api/v3", "https://user:pass@ghe.example", "ghe.example/api/v3", "https://%zz", "https:///api/v3", "https://ghe.example?x=1", "https://other.github.com", "https://github.com:8443", "https://api.tenant.ghe.com"} {
		t.Setenv("GITHUB_API_URL", api)
		if Available(t.Context()) {
			t.Error("unsafe API URL accepted")
		}
	}
	t.Setenv("GITHUB_API_URL", "")
	for _, host := range []string{"-h", "corp.example/other", "corp.example:99999", "corp.example:", "bad host", "x@y.example", "ghe.example#x"} {
		t.Setenv("GH_HOST", host)
		if Available(t.Context()) {
			t.Error("unsafe GH_HOST accepted")
		}
	}
	t.Setenv("GH_HOST", "")
	if err := os.WriteFile(filepath.Join(os.Getenv("PATH"), ".git"), []byte("gitdir: elsewhere"), 0o600); err != nil {
		t.Fatal(err)
	}
	if Available(t.Context()) || calls() != "" {
		t.Fatal("unsafe target or checkout executable reached gh")
	}
}
